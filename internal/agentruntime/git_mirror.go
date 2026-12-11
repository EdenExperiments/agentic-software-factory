// Package agentruntime implements host-side hardened git mirrors, workspace
// provisioning, bundle ingestion, auto-fixers, deterministic commit staging,
// askpass credential handling, and agent execution runtimes.
package agentruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultGitCommandTimeout = 2 * time.Minute
	factoryBaseRef           = "refs/factory/base"
)

// HardenedGitFlags returns the mandatory leading git CLI flags enforced on all
// host-side git invocations to neutralize repo-local hooks, symlinks, and fsmonitor.
func HardenedGitFlags() []string {
	return []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	}
}

// HardenedGitEnv builds a sanitized process environment for host git commands,
// stripping ambient git overrides and pinning GIT_CONFIG_NOSYSTEM=1 and
// GIT_CONFIG_GLOBAL=/dev/null.
func HardenedGitEnv(extraEnv ...string) []string {
	return buildGitEnv(false, extraEnv...)
}

var strippedGitEnvPrefixes = []string{
	"GIT_CONFIG=",
	"GIT_CONFIG_NOSYSTEM=",
	"GIT_CONFIG_GLOBAL=",
	"GIT_CONFIG_PARAMETERS=",
	"GIT_CONFIG_COUNT=",
	"GIT_CONFIG_KEY_",
	"GIT_CONFIG_VALUE_",
	"GIT_ASKPASS=",
	"SSH_ASKPASS=",
	"GIT_SSH=",
	"GIT_SSH_COMMAND=",
	"GIT_TERMINAL_PROMPT=",
	"GIT_AUTHOR_NAME=",
	"GIT_AUTHOR_EMAIL=",
	"GIT_AUTHOR_DATE=",
	"GIT_COMMITTER_NAME=",
	"GIT_COMMITTER_EMAIL=",
	"GIT_COMMITTER_DATE=",
	"GIT_DIR=",
	"GIT_WORK_TREE=",
	"GIT_COMMON_DIR=",
	"GIT_INDEX_FILE=",
	"GIT_OBJECT_DIRECTORY=",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES=",
	"GIT_EXEC_PATH=",
	"GIT_TEMPLATE_DIR=",
	"GIT_ATTR_SOURCE=",
	"GIT_REPLACE_REF_BASE=",
	"GIT_GRAFT_FILE=",
}

func buildGitEnv(allowInternalConfig bool, extraEnv ...string) []string {
	baseEnv := os.Environ()
	out := make([]string, 0, len(baseEnv)+len(extraEnv)+4)
	for _, kv := range baseEnv {
		if hasAnyPrefix(kv, strippedGitEnvPrefixes) {
			continue
		}
		out = append(out, kv)
	}

	out = append(out, "GIT_TERMINAL_PROMPT=0", "LC_MESSAGES=C")
	for _, kv := range extraEnv {
		if shouldIncludeExtraEnv(kv, allowInternalConfig) {
			out = append(out, kv)
		}
	}

	// Enforce system/global config isolation unconditionally at the end.
	out = append(out, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	return out
}

func shouldIncludeExtraEnv(kv string, allowInternalConfig bool) bool {
	if kv == "" || strings.ContainsRune(kv, '\x00') {
		return false
	}
	if strings.HasPrefix(kv, "GIT_CONFIG_NOSYSTEM=") || strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") {
		return false
	}
	if allowInternalConfig {
		return true
	}
	return !hasAnyPrefix(kv, []string{
		"GIT_CONFIG_PARAMETERS=",
		"GIT_CONFIG_COUNT=",
		"GIT_CONFIG_KEY_",
		"GIT_CONFIG_VALUE_",
	})
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

type gitExecOpts struct {
	Dir                 string
	Env                 []string
	ExtraConfigs        []string
	Args                []string
	Stdin               io.Reader
	Timeout             time.Duration
	AllowInternalConfig bool
	RedactValues        []string
}

func runHardenedGit(ctx context.Context, opts gitExecOpts) ([]byte, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultGitCommandTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// First 6 args MUST remain literal "-c core.hooksPath=/dev/null -c core.symlinks=false -c core.fsmonitor=false"
	// to satisfy Semgrep rule go-hardened-git-flags-reminder on every git invocation.
	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, opts.ExtraConfigs...)
	cmd.Args = append(cmd.Args, opts.Args...)
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	cmd.Env = buildGitEnv(opts.AllowInternalConfig, opts.Env...)
	if opts.Stdin != nil {
		cmd.Stdin = opts.Stdin
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		redactedErr := redactGitText(stderrBuf.String(), opts.RedactValues)
		subcmd := "git"
		if len(opts.Args) > 0 {
			subcmd = "git " + opts.Args[0]
		}
		if redactedErr == "" {
			return stdoutBuf.Bytes(), stderrBuf.Bytes(), fmt.Errorf("%s failed: %w", subcmd, err)
		}
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), fmt.Errorf("%s failed: %s: %w", subcmd, redactedErr, err)
	}
	return stdoutBuf.Bytes(), stderrBuf.Bytes(), nil
}

func redactGitText(raw string, literals []string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	classifier := secretclassifier.New()
	for idx, lit := range literals {
		if strings.TrimSpace(lit) != "" {
			classifier.RegisterLiteral(fmt.Sprintf("git_cred_%d", idx), lit)
		}
	}
	return classifier.Redact(trimmed)
}

func redactValuesFromEnv(env []string) []string {
	var vals []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "FACTORY_GIT_TOKEN="); ok && strings.TrimSpace(v) != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

// EnsureBareMirror initializes or refreshes a host-managed bare mirror at
// mirrorDir from remoteURL with uploadpack.allowReachableSHA1InWant=true and gc.auto=0.
func EnsureBareMirror(ctx context.Context, mirrorDir, remoteURL string, askpassEnv []string) error {
	cleanMirror, err := cleanRequiredDirPath(mirrorDir, "mirror directory")
	if err != nil {
		return err
	}
	if err := validateRemoteURL(remoteURL); err != nil {
		return err
	}

	if err := ensureBareRepoInitialized(ctx, cleanMirror); err != nil {
		return err
	}

	// Enforce required mirror settings on every call.
	for _, kv := range [][2]string{
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"gc.auto", "0"},
	} {
		if _, _, err := runHardenedGit(ctx, gitExecOpts{
			Dir:  cleanMirror,
			Args: []string{"config", "--local", kv[0], kv[1]},
		}); err != nil {
			return fmt.Errorf("configure bare mirror %s: %w", kv[0], err)
		}
	}

	redactVals := redactValuesFromEnv(askpassEnv)
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:          cleanMirror,
		Env:          askpassEnv,
		ExtraConfigs: []string{"-c", "gc.auto=0", "-c", "credential.helper="},
		RedactValues: redactVals,
		Args: []string{
			"fetch", "--prune", "--force", "--",
			remoteURL,
			"+refs/heads/*:refs/heads/*",
			"+refs/tags/*:refs/tags/*",
			"+refs/pull/*/head:refs/pull/*/head",
		},
	}); err != nil {
		return fmt.Errorf("fetch bare mirror: %w", err)
	}

	syncBareMirrorDefaultHead(ctx, cleanMirror, remoteURL, askpassEnv)
	return nil
}

func ensureBareRepoInitialized(ctx context.Context, mirrorDir string) error {
	headPath := filepath.Join(mirrorDir, "HEAD")
	objectsPath := filepath.Join(mirrorDir, "objects")
	if fileExists(headPath) && dirExists(objectsPath) {
		return nil
	}
	if err := os.MkdirAll(mirrorDir, 0o750); err != nil {
		return fmt.Errorf("create mirror directory: %w", err)
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  mirrorDir,
		Args: []string{"init", "--bare"},
	}); err != nil {
		return fmt.Errorf("init bare mirror: %w", err)
	}
	return nil
}

func syncBareMirrorDefaultHead(ctx context.Context, mirrorDir, remoteURL string, askpassEnv []string) {
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:          mirrorDir,
		Env:          askpassEnv,
		ExtraConfigs: []string{"-c", "credential.helper="},
		RedactValues: redactValuesFromEnv(askpassEnv),
		Args:         []string{"ls-remote", "--symref", "--", remoteURL, "HEAD"},
	})
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "ref: ") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "ref: "))
		if len(fields) >= 2 && fields[1] == "HEAD" && validateGitRef(fields[0]) == nil {
			_, _, _ = runHardenedGit(ctx, gitExecOpts{
				Dir:  mirrorDir,
				Args: []string{"symbolic-ref", "HEAD", fields[0]},
			})
			return
		}
	}
}

// ProvisionReq configures shallow workspace or pristine host clone provisioning
// from a host bare mirror.
type ProvisionReq struct {
	MirrorDir  string
	TargetDir  string
	BaseSHA    string
	HeadSHA    string
	OldBaseSHA string
}

// ProvisionResult describes the provisioned workspace or pristine host clone.
type ProvisionResult struct {
	TargetDir     string
	BaseSHA       string
	CheckedOutSHA string
	FetchDepth    int
}

// ProvisionWorkspace initializes TargetDir as an isolated shallow git clone from
// MirrorDir, checking out BaseSHA (or HeadSHA with ancestor depth for open-PR lanes),
// setting refs/factory/base to BaseSHA, and stripping any origin remote/config.
func ProvisionWorkspace(ctx context.Context, req ProvisionReq) (ProvisionResult, error) {
	cleanMirror, err := cleanRequiredDirPath(req.MirrorDir, "mirror directory")
	if err != nil {
		return ProvisionResult{}, err
	}
	cleanTarget, err := cleanRequiredDirPath(req.TargetDir, "target directory")
	if err != nil {
		return ProvisionResult{}, err
	}
	if err := validateProvisionSHAs(req); err != nil {
		return ProvisionResult{}, err
	}
	if err := ensureFreshGitTargetDir(cleanTarget); err != nil {
		return ProvisionResult{}, err
	}
	if err := verifyMirrorCommitsExist(ctx, cleanMirror, req); err != nil {
		return ProvisionResult{}, err
	}

	mirrorURL := (&url.URL{Scheme: "file", Path: cleanMirror}).String()
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanTarget,
		Args: []string{"init"},
	}); err != nil {
		return ProvisionResult{}, fmt.Errorf("init workspace: %w", err)
	}

	checkedOut, depth, err := fetchProvisionCommits(ctx, cleanMirror, cleanTarget, mirrorURL, req)
	if err != nil {
		return ProvisionResult{}, err
	}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanTarget,
		Args: []string{"checkout", "--detach", checkedOut},
	}); err != nil {
		return ProvisionResult{}, fmt.Errorf("detached checkout %s: %w", checkedOut, err)
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanTarget,
		Args: []string{"update-ref", factoryBaseRef, req.BaseSHA},
	}); err != nil {
		return ProvisionResult{}, fmt.Errorf("pin %s: %w", factoryBaseRef, err)
	}

	stripOriginAndFetchHead(ctx, cleanTarget)
	return ProvisionResult{
		TargetDir:     cleanTarget,
		BaseSHA:       req.BaseSHA,
		CheckedOutSHA: checkedOut,
		FetchDepth:    depth,
	}, nil
}

func validateProvisionSHAs(req ProvisionReq) error {
	if err := validateGitSHA(req.BaseSHA); err != nil {
		return fmt.Errorf("invalid base_sha: %w", err)
	}
	if req.HeadSHA != "" {
		if err := validateGitSHA(req.HeadSHA); err != nil {
			return fmt.Errorf("invalid head_sha: %w", err)
		}
	}
	if req.OldBaseSHA != "" {
		if err := validateGitSHA(req.OldBaseSHA); err != nil {
			return fmt.Errorf("invalid old_base_sha: %w", err)
		}
	}
	return nil
}

func verifyMirrorCommitsExist(ctx context.Context, mirrorDir string, req ProvisionReq) error {
	for _, pair := range [][2]string{
		{"base_sha", req.BaseSHA},
		{"head_sha", req.HeadSHA},
		{"old_base_sha", req.OldBaseSHA},
	} {
		if pair[1] == "" {
			continue
		}
		if err := ensureCommitExists(ctx, mirrorDir, pair[1]); err != nil {
			return fmt.Errorf("mirror missing %s (%s): %w", pair[0], pair[1], err)
		}
	}
	return nil
}

func fetchProvisionCommits(
	ctx context.Context,
	mirrorDir, targetDir, mirrorURL string,
	req ProvisionReq,
) (string, int, error) {
	if req.HeadSHA == "" {
		if err := fetchShallowFromLocal(ctx, targetDir, mirrorURL, req.BaseSHA, 1); err != nil {
			return "", 0, err
		}
		return req.BaseSHA, 1, nil
	}

	if req.OldBaseSHA == "" && isCommitAncestor(ctx, mirrorDir, req.BaseSHA, req.HeadSHA) {
		dist, err := revListCount(ctx, mirrorDir, req.BaseSHA+".."+req.HeadSHA)
		if err != nil {
			return "", 0, err
		}
		depth := dist + 1
		if err := fetchShallowFromLocal(ctx, targetDir, mirrorURL, req.HeadSHA, depth); err != nil {
			return "", 0, err
		}
		if err := ensureCommitExists(ctx, targetDir, req.BaseSHA); err != nil {
			if fetchErr := fetchShallowFromLocal(ctx, targetDir, mirrorURL, req.BaseSHA, 1); fetchErr != nil {
				return "", 0, fetchErr
			}
		}
		return req.HeadSHA, depth, nil
	}

	return fetchDivergedProvisionCommits(ctx, mirrorDir, targetDir, mirrorURL, req)
}

func fetchDivergedProvisionCommits(
	ctx context.Context,
	mirrorDir, targetDir, mirrorURL string,
	req ProvisionReq,
) (string, int, error) {
	anchor := req.BaseSHA
	if req.OldBaseSHA != "" {
		anchor = req.OldBaseSHA
	}
	mb, hasMB := findMergeBase(ctx, mirrorDir, anchor, req.HeadSHA)
	headDepth := 1
	if hasMB {
		headDist, err := revListCount(ctx, mirrorDir, mb+".."+req.HeadSHA)
		if err != nil {
			return "", 0, err
		}
		headDepth = headDist + 1
	}

	baseDepth, err := computeDivergedBaseDepth(ctx, mirrorDir, req.BaseSHA, req.HeadSHA, mb, hasMB)
	if err != nil {
		return "", 0, err
	}

	if err := fetchShallowFromLocal(ctx, targetDir, mirrorURL, req.HeadSHA, headDepth); err != nil {
		return "", 0, err
	}
	if err := fetchShallowFromLocal(ctx, targetDir, mirrorURL, req.BaseSHA, baseDepth); err != nil {
		return "", 0, err
	}
	return req.HeadSHA, max(headDepth, baseDepth), nil
}

func computeDivergedBaseDepth(
	ctx context.Context,
	mirrorDir, baseSHA, headSHA, mb string,
	hasMB bool,
) (int, error) {
	baseAnchor := ""
	if hasMB && isCommitAncestor(ctx, mirrorDir, mb, baseSHA) {
		baseAnchor = mb
	} else if mbBase, ok := findMergeBase(ctx, mirrorDir, baseSHA, headSHA); ok {
		baseAnchor = mbBase
	}
	if baseAnchor == "" {
		return 1, nil
	}
	baseDist, err := revListCount(ctx, mirrorDir, baseAnchor+".."+baseSHA)
	if err != nil {
		return 0, err
	}
	return baseDist + 1, nil
}

func fetchShallowFromLocal(ctx context.Context, targetDir, mirrorURL, sha string, depth int) error {
	if depth < 1 {
		depth = 1
	}
	_, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir: targetDir,
		ExtraConfigs: []string{
			"-c", "gc.auto=0",
			"-c", "protocol.allow=never",
			"-c", "protocol.file.allow=always",
		},
		AllowInternalConfig: true,
		Env: []string{
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=uploadpack.allowReachableSHA1InWant",
			"GIT_CONFIG_VALUE_0=true",
		},
		Args: []string{"fetch", "--no-tags", "--depth=" + strconv.Itoa(depth), "--", mirrorURL, sha},
	})
	if err != nil {
		return fmt.Errorf("fetch %s (depth=%d): %w", sha, depth, err)
	}
	return nil
}

func stripOriginAndFetchHead(ctx context.Context, repoDir string) {
	_, _, _ = runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"remote", "remove", "origin"},
	})
	_, _, _ = runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"config", "--local", "--remove-section", "remote.origin"},
	})
	_ = os.Remove(filepath.Join(repoDir, ".git", "FETCH_HEAD"))
}

// ReadRepoFileSafe reads relPath inside rootDir strictly via os.OpenRoot
// (RESOLVE_BENEATH) so symlinks or path traversals escaping rootDir are rejected.
func ReadRepoFileSafe(rootDir, relPath string) ([]byte, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("read repo file: root directory is required")
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, errors.New("read repo file: relative path is required")
	}
	if strings.ContainsRune(relPath, '\x00') || strings.Contains(relPath, "\\") {
		return nil, errors.New("read repo file: invalid characters in relative path")
	}
	if filepath.IsAbs(relPath) || strings.HasPrefix(relPath, "/") {
		return nil, fmt.Errorf("read repo file: absolute path %q disallowed", relPath)
	}

	cleanRel := filepath.Clean(filepath.FromSlash(relPath))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return nil, fmt.Errorf("read repo file: path %q escapes root", relPath)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(cleanRel)
	if err != nil {
		return nil, fmt.Errorf("read %s under root: %w", relPath, err)
	}
	return data, nil
}

func ensureFreshGitTargetDir(targetDir string) error {
	info, err := os.Stat(targetDir)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(targetDir, 0o750); mkErr != nil {
				return fmt.Errorf("create target directory: %w", mkErr)
			}
			return nil
		}
		return fmt.Errorf("stat target directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("target path %s is not a directory", targetDir)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return fmt.Errorf("read target directory: %w", err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("target directory %s must be empty", targetDir)
	}
	return nil
}

func cleanRequiredDirPath(raw, label string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("%s is required", label)
	}
	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	return abs, nil
}

func validateGitSHA(sha string) error {
	if len(sha) != 40 && len(sha) != 64 {
		return fmt.Errorf("expected 40 or 64 hex chars, got %d", len(sha))
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("invalid lowercase hex character in sha %q", sha)
		}
	}
	return nil
}

func validateGitRef(ref string) error {
	if ref == "" || strings.ContainsRune(ref, '\x00') {
		return errors.New("git ref is empty")
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") {
		return fmt.Errorf("git ref %q has invalid prefix", ref)
	}
	if strings.ContainsAny(ref, " \t\r\n\\~^:?*[") {
		return fmt.Errorf("git ref %q contains forbidden characters", ref)
	}
	if hasInvalidRefSyntax(ref) {
		return fmt.Errorf("git ref %q has invalid syntax", ref)
	}
	return nil
}

func hasInvalidRefSyntax(ref string) bool {
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") ||
		strings.Contains(ref, "@{") || strings.Contains(ref, "/.") {
		return true
	}
	return strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock")
}

func validateRemoteURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return errors.New("remote URL is required")
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("remote URL %q must not start with '-'", rawURL)
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return errors.New("remote URL must not contain newlines")
	}
	if idx := strings.Index(trimmed, "::"); idx >= 0 && !strings.Contains(trimmed[:idx], "/") {
		return fmt.Errorf("remote URL %q uses forbidden transport helper", rawURL)
	}
	return nil
}

func ensureCommitExists(ctx context.Context, repoDir, sha string) error {
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"cat-file", "-e", sha + "^{commit}"},
	}); err != nil {
		return err
	}
	return nil
}

func isCommitAncestor(ctx context.Context, repoDir, ancestor, descendant string) bool {
	_, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"merge-base", "--is-ancestor", ancestor, descendant},
	})
	return err == nil
}

func findMergeBase(ctx context.Context, repoDir, a, b string) (string, bool) {
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"merge-base", a, b},
	})
	if err != nil {
		return "", false
	}
	sha := strings.TrimSpace(string(out))
	if validateGitSHA(sha) != nil {
		return "", false
	}
	return sha, true
}

func revListCount(ctx context.Context, repoDir, revRange string) (int, error) {
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"rev-list", "--count", revRange},
	})
	if err != nil {
		return 0, fmt.Errorf("rev-list --count %s: %w", revRange, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse rev-list count %q: %w", string(out), err)
	}
	return n, nil
}

func resolveCommitSHA(ctx context.Context, repoDir, ref string) (string, error) {
	if err := validateGitRef(ref); err != nil {
		return "", err
	}
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"rev-parse", "--verify", ref + "^{commit}"},
	})
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", ref, err)
	}
	sha := strings.TrimSpace(string(out))
	if err := validateGitSHA(sha); err != nil {
		return "", fmt.Errorf("resolved invalid sha for %q: %w", ref, err)
	}
	return sha, nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func newTerminalPolicyError(code, msg string, cause error) error {
	return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, code, msg, cause)
}
