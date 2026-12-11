package agentruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultAutoFixerTimeout     = 60 * time.Second
	defaultExitWrapperBinary    = "/usr/local/bin/factory-exit-wrapper"
	defaultExitWrapperWorkspace = "/workspace"
	defaultExitWrapperOutput    = "/output"
	defaultBundleFilename       = "run.bundle"
	defaultPatchFilename        = "run.patch"
)

// ScratchCommandResult captures the outcome of running an isolated formatter command.
type ScratchCommandResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// ScratchCommandExecutor executes a single parsed formatter command inside an
// isolated scratch working directory (e.g. a --network=none container in production
// or a safe local runner in tests). Non-zero exit codes must be returned in
// ScratchCommandResult with err == nil so syntax errors fall through to verify.
type ScratchCommandExecutor interface {
	Run(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error)
}

// LocalScratchExecutor runs allowlisted deterministic host formatters (currently gofmt)
// inside an isolated scratch directory without shell interpolation.
type LocalScratchExecutor struct{}

// Run executes an allowlisted formatter command without invoking a shell.
func (LocalScratchExecutor) Run(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error) {
	if len(args) == 0 {
		return ScratchCommandResult{}, errors.New("auto_fixer command must not be empty")
	}
	var cmd *exec.Cmd
	switch args[0] {
	case "gofmt":
		cmd = exec.CommandContext(ctx, "gofmt")
		cmd.Args = append(cmd.Args, args[1:]...)
	default:
		return ScratchCommandResult{}, fmt.Errorf("local scratch executor does not allow binary %q", args[0])
	}
	cmd.Dir = workDir
	cmd.Env = HardenedGitEnv()

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	if err == nil {
		return ScratchCommandResult{
			ExitCode: 0,
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
		}, nil
	}
	if ctx.Err() != nil {
		return ScratchCommandResult{}, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return ScratchCommandResult{
			ExitCode: exitErr.ExitCode(),
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
		}, nil
	}
	return ScratchCommandResult{}, fmt.Errorf("execute %s: %w", args[0], err)
}

// AutoFixerRequest configures isolated scratch formatting after bundle ingestion.
type AutoFixerRequest struct {
	Enabled     bool
	RepoDir     string
	BaseSHA     string
	HeadRef     string
	Commands    []string
	ConfigPaths []string
	Timeout     time.Duration
}

// AutoFixerResult reports whether formatting changes were produced and applied,
// or cleanly skipped when the formatter exited non-zero (e.g. Go syntax error).
type AutoFixerResult struct {
	Applied              bool
	SkippedOnSyntaxError bool
	Patch                []byte
	ChangedFiles         []string
	ResultSHA            string
	FailedCommand        string
	Output               string
}

// AutoFixerRunner runs deterministic formatters in an isolated scratch clone with
// core.symlinks=false and :ro configs copied from BaseSHA, exporting a diff patch
// back into the pristine host clone only when all formatters succeed.
type AutoFixerRunner struct {
	executor ScratchCommandExecutor
}

// NewAutoFixerRunner returns an AutoFixerRunner using executor (defaulting to
// LocalScratchExecutor when nil).
func NewAutoFixerRunner(executor ScratchCommandExecutor) *AutoFixerRunner {
	if executor == nil {
		executor = LocalScratchExecutor{}
	}
	return &AutoFixerRunner{executor: executor}
}

// Run executes the configured auto_fixers in an isolated scratch workspace.
// If any formatter exits non-zero (for example due to a syntax error), Run returns
// AutoFixerResult{Applied: false, SkippedOnSyntaxError: true} and nil error so
// execution falls through to Tier-0 verify.
func (r *AutoFixerRunner) Run(ctx context.Context, req AutoFixerRequest) (AutoFixerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !req.Enabled || len(req.Commands) == 0 {
		return AutoFixerResult{}, nil
	}
	cleanRepo, headSHA, err := validateAutoFixerReq(ctx, req)
	if err != nil {
		return AutoFixerResult{}, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultAutoFixerTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	scratchDir, err := os.MkdirTemp("", "factory-autofix-*")
	if err != nil {
		return AutoFixerResult{}, fmt.Errorf("create autofix scratch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratchDir) }()

	if err := populateAutoFixScratch(runCtx, cleanRepo, scratchDir, req.BaseSHA, headSHA, req.ConfigPaths); err != nil {
		return AutoFixerResult{}, err
	}

	if skipped, ok := r.executeFormatterCommands(runCtx, scratchDir, headSHA, req.Commands); !ok {
		if skipped.err != nil {
			return AutoFixerResult{}, skipped.err
		}
		return skipped.result, nil
	}

	return applyScratchDiffToPristine(runCtx, cleanRepo, scratchDir, headSHA, req.ConfigPaths)
}

func validateAutoFixerReq(ctx context.Context, req AutoFixerRequest) (string, string, error) {
	cleanRepo, err := cleanRequiredDirPath(req.RepoDir, "repo directory")
	if err != nil {
		return "", "", err
	}
	if err := validateGitSHA(req.BaseSHA); err != nil {
		return "", "", fmt.Errorf("invalid base_sha: %w", err)
	}
	headRef := strings.TrimSpace(req.HeadRef)
	if headRef == "" {
		headRef = "HEAD"
	}
	headSHA, err := resolveCommitSHA(ctx, cleanRepo, headRef)
	if err != nil {
		return "", "", err
	}
	return cleanRepo, headSHA, nil
}

func populateAutoFixScratch(
	ctx context.Context,
	repoDir, scratchDir, baseSHA, headSHA string,
	configPaths []string,
) error {
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"init"},
	}); err != nil {
		return fmt.Errorf("init autofix scratch repo: %w", err)
	}

	repoURL := (&url.URL{Scheme: "file", Path: repoDir}).String()
	if err := fetchShallowFromLocal(ctx, scratchDir, repoURL, headSHA, 1); err != nil {
		return err
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"checkout", "--detach", headSHA},
	}); err != nil {
		return fmt.Errorf("checkout autofix scratch head: %w", err)
	}
	stripOriginAndFetchHead(ctx, scratchDir)

	if len(configPaths) == 0 {
		return nil
	}
	if err := applyReadOnlyBaseConfigs(ctx, repoDir, scratchDir, baseSHA, configPaths); err != nil {
		return err
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"add", "-A"},
	}); err != nil {
		return fmt.Errorf("stage scratch baseline: %w", err)
	}
	_, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir: scratchDir,
		Env: deterministicBotEnv(),
		Args: []string{
			"commit", "--no-verify", "--allow-empty", "-m", "autofix-baseline",
		},
	})
	if err != nil {
		return fmt.Errorf("commit scratch baseline: %w", err)
	}
	return lockConfigFilesReadOnly(scratchDir, configPaths)
}

func applyReadOnlyBaseConfigs(
	ctx context.Context,
	repoDir, scratchDir, baseSHA string,
	configPaths []string,
) error {
	for _, rawPath := range configPaths {
		rel, err := cleanScratchRelPath(rawPath)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(scratchDir, filepath.FromSlash(rel))
		_ = os.Chmod(targetPath, 0o600)

		content, _, showErr := runHardenedGit(ctx, gitExecOpts{
			Dir:  repoDir,
			Args: []string{"show", baseSHA + ":" + rel},
		})
		if showErr != nil {
			_ = os.RemoveAll(targetPath)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
			return fmt.Errorf("mkdir for config %s: %w", rel, err)
		}
		if err := os.WriteFile(targetPath, content, 0o600); err != nil {
			return fmt.Errorf("write base config %s: %w", rel, err)
		}
	}
	return nil
}

func lockConfigFilesReadOnly(scratchDir string, configPaths []string) error {
	for _, rawPath := range configPaths {
		rel, err := cleanScratchRelPath(rawPath)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(scratchDir, filepath.FromSlash(rel))
		if fileExists(targetPath) {
			if err := os.Chmod(targetPath, 0o400); err != nil {
				return fmt.Errorf("chmod ro config %s: %w", rel, err)
			}
		}
	}
	return nil
}

func cleanScratchRelPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("invalid config path %q", raw)
	}
	if strings.HasPrefix(trimmed, "/") || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("config path %q must be relative", raw)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
	if clean == "." || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", fmt.Errorf("config path %q escapes root", raw)
	}
	return clean, nil
}

type formatterExecOutcome struct {
	result AutoFixerResult
	err    error
}

func (r *AutoFixerRunner) executeFormatterCommands(
	ctx context.Context,
	scratchDir, headSHA string,
	commands []string,
) (formatterExecOutcome, bool) {
	for _, rawCmd := range commands {
		args, err := splitFormatterCommand(rawCmd)
		if err != nil {
			return formatterExecOutcome{err: err}, false
		}
		execRes, err := r.executor.Run(ctx, scratchDir, args)
		if err != nil {
			return formatterExecOutcome{err: err}, false
		}
		if execRes.ExitCode != 0 {
			combined := strings.TrimSpace(execRes.Stdout + "\n" + execRes.Stderr)
			return formatterExecOutcome{
				result: AutoFixerResult{
					Applied:              false,
					SkippedOnSyntaxError: true,
					ResultSHA:            headSHA,
					FailedCommand:        rawCmd,
					Output:               redactGitText(combined, nil),
				},
			}, false
		}
	}
	return formatterExecOutcome{}, true
}

func applyScratchDiffToPristine(
	ctx context.Context,
	repoDir, scratchDir, headSHA string,
	configPaths []string,
) (AutoFixerResult, error) {
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"add", "-A"},
	}); err != nil {
		return AutoFixerResult{}, fmt.Errorf("stage scratch formatter changes: %w", err)
	}
	// Never propagate edits to :ro config paths back to the pristine clone.
	for _, rawPath := range configPaths {
		if rel, err := cleanScratchRelPath(rawPath); err == nil {
			_, _, _ = runHardenedGit(ctx, gitExecOpts{
				Dir:  scratchDir,
				Args: []string{"reset", "-q", "HEAD", "--", rel},
			})
		}
	}

	patchBytes, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"diff", "--cached", "--binary"},
	})
	if err != nil {
		return AutoFixerResult{}, fmt.Errorf("export scratch formatter diff: %w", err)
	}
	if len(bytes.TrimSpace(patchBytes)) == 0 {
		return AutoFixerResult{
			Applied:   false,
			ResultSHA: headSHA,
		}, nil
	}

	nameOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  scratchDir,
		Args: []string{"diff", "--cached", "--name-only", "-z"},
	})
	if err != nil {
		return AutoFixerResult{}, fmt.Errorf("list formatted files: %w", err)
	}
	changedFiles := parseNulStrings(nameOut)

	if err := ensurePristineHead(ctx, repoDir, headSHA); err != nil {
		return AutoFixerResult{}, err
	}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:   repoDir,
		Stdin: bytes.NewReader(patchBytes),
		Args:  []string{"apply", "--index", "-"},
	}); err != nil {
		return AutoFixerResult{}, fmt.Errorf("apply formatter patch to pristine clone: %w", err)
	}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Env:  deterministicBotEnv(),
		Args: []string{"commit", "--no-verify", "-m", "style: apply auto_fixers"},
	}); err != nil {
		return AutoFixerResult{}, fmt.Errorf("commit formatter patch on pristine clone: %w", err)
	}

	newSHA, err := resolveCommitSHA(ctx, repoDir, "HEAD")
	if err != nil {
		return AutoFixerResult{}, err
	}
	return AutoFixerResult{
		Applied:      true,
		Patch:        patchBytes,
		ChangedFiles: changedFiles,
		ResultSHA:    newSHA,
	}, nil
}

func ensurePristineHead(ctx context.Context, repoDir, headSHA string) error {
	curHead, headErr := resolveCommitSHA(ctx, repoDir, "HEAD")
	if headErr == nil && curHead == headSHA {
		return nil
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"checkout", "--detach", headSHA},
	}); err != nil {
		return fmt.Errorf("checkout head for formatter patch: %w", err)
	}
	return nil
}

func parseNulStrings(raw []byte) []string {
	var out []string
	for _, item := range bytes.Split(raw, []byte{0}) {
		if len(item) > 0 {
			out = append(out, string(item))
		}
	}
	return out
}

func deterministicBotEnv() []string {
	const fixedDate = "2026-01-01T00:00:00Z"
	return []string{
		"GIT_AUTHOR_NAME=" + DefaultBotName,
		"GIT_AUTHOR_EMAIL=" + DefaultBotEmail,
		"GIT_AUTHOR_DATE=" + fixedDate,
		"GIT_COMMITTER_NAME=" + DefaultBotName,
		"GIT_COMMITTER_EMAIL=" + DefaultBotEmail,
		"GIT_COMMITTER_DATE=" + fixedDate,
	}
}

func splitFormatterCommand(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("auto_fixer command must not be empty")
	}
	forbidden := []string{"&&", "||", ";", "|", "`", "$(", ">", "<", "\n", "\r"}
	for _, op := range forbidden {
		if strings.Contains(trimmed, op) {
			return nil, fmt.Errorf("auto_fixer command %q contains forbidden shell operator %q", raw, op)
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return nil, errors.New("auto_fixer command must not be empty")
	}
	return fields, nil
}

// ExitWrapperSpec describes the container exit-wrapper configuration used to
// auto-commit dirty writer trees and export /output/run.bundle (or run.patch).
type ExitWrapperSpec struct {
	BinaryPath     string
	WorkspaceDir   string
	OutputDir      string
	BaseRef        string
	BundleFilename string
	PatchFilename  string
}

// ExitWrapperScriptSpec builds an ExitWrapperSpec with canonical defaults when
// any argument is left blank.
func ExitWrapperScriptSpec(workspaceDir, outputDir, baseRef string) ExitWrapperSpec {
	ws := strings.TrimSpace(workspaceDir)
	if ws == "" {
		ws = defaultExitWrapperWorkspace
	}
	out := strings.TrimSpace(outputDir)
	if out == "" {
		out = defaultExitWrapperOutput
	}
	base := strings.TrimSpace(baseRef)
	if base == "" {
		base = factoryBaseRef
	}
	return ExitWrapperSpec{
		BinaryPath:     defaultExitWrapperBinary,
		WorkspaceDir:   ws,
		OutputDir:      out,
		BaseRef:        base,
		BundleFilename: defaultBundleFilename,
		PatchFilename:  defaultPatchFilename,
	}
}

// Env returns the environment variables consumed by factory-exit-wrapper.
func (s ExitWrapperSpec) Env() []string {
	return []string{
		"FACTORY_WORKSPACE=" + s.WorkspaceDir,
		"FACTORY_OUTPUT=" + s.OutputDir,
		"FACTORY_BASE_REF=" + s.BaseRef,
	}
}

// BundlePath returns the full output path of the exported git bundle inside the container.
func (s ExitWrapperSpec) BundlePath() string {
	return strings.TrimRight(s.OutputDir, "/") + "/" + s.BundleFilename
}

// PatchPath returns the full output path of the fallback diff patch inside the container.
func (s ExitWrapperSpec) PatchPath() string {
	return strings.TrimRight(s.OutputDir, "/") + "/" + s.PatchFilename
}

// WrapCommand wraps cmd with the exit wrapper entrypoint so dirty working trees
// are always exported even when the wrapped agent command exits non-zero.
func (s ExitWrapperSpec) WrapCommand(cmd []string) []string {
	out := make([]string, 0, 1+len(cmd))
	out = append(out, s.BinaryPath)
	out = append(out, cmd...)
	return out
}

// Script returns the POSIX exit-wrapper script matching the sandbox image contract.
func (s ExitWrapperSpec) Script() string {
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
WORKSPACE_DIR="${FACTORY_WORKSPACE:-%s}"
OUTPUT_DIR="${FACTORY_OUTPUT:-%s}"
BASE_REF="${FACTORY_BASE_REF:-%s}"
cd "${WORKSPACE_DIR}"
mkdir -p "${OUTPUT_DIR}"
if [ -n "$(GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" status --porcelain)" ]; then
  GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" -c user.name="Factory Sandbox" -c user.email="factory-sandbox@localhost" add -A
  GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" -c user.name="Factory Sandbox" -c user.email="factory-sandbox@localhost" commit --no-verify -m "wip: auto-commit dirty tree before bundle export" >/dev/null
fi
if [ "$(GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" rev-list --count "${BASE_REF}..HEAD")" -gt 0 ]; then
  GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" bundle create "${OUTPUT_DIR}/%s" "${BASE_REF}..HEAD"
else
  GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" diff "${BASE_REF}" > "${OUTPUT_DIR}/%s"
fi
`, s.WorkspaceDir, s.OutputDir, s.BaseRef, s.BundleFilename, s.PatchFilename)
}
