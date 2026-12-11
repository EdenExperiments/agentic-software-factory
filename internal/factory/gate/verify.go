package gate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// EvaluateStep5VerifyAndRedToGreen runs Step 5: repo verify command, Go -race -shuffle=on -count=2
// on changed packages, and $0 Red-to-Green reproduction on change:fix tasks.
func EvaluateStep5VerifyAndRedToGreen(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
) (RedToGreenStatus, StepOutcome, error) {
	cfg := effectiveQualityConfig(req.Config)
	var status RedToGreenStatus

	if !IsGoLanguagePack(pack) {
		return runNonGoVerify(ctx, runner, req, diff, cfg, pack)
	}
	if runner == nil {
		return status, StepOutcome{}, errors.New("gate command runner is required for step 5")
	}

	if outcome, err := runGoVerify(ctx, runner, req, diff, cfg); err != nil || outcome != nil {
		if err != nil {
			return status, StepOutcome{}, err
		}
		return status, *outcome, nil
	}

	if outcome, err := runGoRaceFlake(ctx, runner, req, diff, cfg); err != nil || outcome != nil {
		if err != nil {
			return status, StepOutcome{}, err
		}
		return status, *outcome, nil
	}

	r2gStatus, r2gOutcome, err := runRedToGreenOnFix(ctx, runner, req, diff, cfg)
	if err != nil {
		return r2gStatus, StepOutcome{}, err
	}
	if r2gOutcome != nil {
		return r2gStatus, *r2gOutcome, nil
	}

	return r2gStatus, StepOutcome{
		Step:   5,
		Name:   "verify_tests",
		Status: StepPassed,
	}, nil
}

func runNonGoVerify(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
	pack string,
) (RedToGreenStatus, StepOutcome, error) {
	verifyTmpl := strings.TrimSpace(cfg.Commands.Verify)
	if verifyTmpl == "" || isDefaultGoTestCommand(verifyTmpl) {
		return RedToGreenStatus{}, StepOutcome{
			Step:    5,
			Name:    "verify_tests",
			Status:  StepSkipped,
			Message: fmt.Sprintf("skipped Go test verification for language pack %q", pack),
		}, nil
	}
	if runner == nil {
		return RedToGreenStatus{}, StepOutcome{}, errors.New("gate command runner is required for step 5")
	}
	args, err := expandCommandTemplate(verifyTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ExistingChangedFiles,
	})
	if err != nil {
		return RedToGreenStatus{}, *failStep(5, "verify_tests", VerdictTerminalPolicy, "gate_invalid_verify_command", err.Error()), nil
	}
	res, err := runner.Run(ctx, newGateCommandSpec("verify", req, args, nil))
	if err != nil {
		return RedToGreenStatus{}, StepOutcome{}, err
	}
	if res.ExitCode != 0 {
		combined := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		return RedToGreenStatus{}, *failStep(5, "verify_tests", VerdictDeterministicGate, "gate_verify_failed",
			redactReportText("verify failed:\n"+combined, req.SecretLiterals)), nil
	}
	return RedToGreenStatus{}, StepOutcome{
		Step:   5,
		Name:   "verify_tests",
		Status: StepPassed,
	}, nil
}

func isDefaultGoTestCommand(cmd string) bool {
	fields := strings.Fields(strings.TrimSpace(cmd))
	return len(fields) >= 2 && fields[0] == "go" && fields[1] == "test"
}

func runGoVerify(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
) (*StepOutcome, error) {
	verifyTmpl := strings.TrimSpace(cfg.Commands.Verify)
	if verifyTmpl == "" {
		return nil, nil
	}
	args, err := expandCommandTemplate(verifyTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ChangedGoFiles,
	})
	if err != nil {
		return failStep(5, "verify_tests", VerdictTerminalPolicy, "gate_invalid_verify_command", err.Error()), nil
	}
	res, err := runner.Run(ctx, newGateCommandSpec("verify", req, args, nil))
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		combined := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		return failStep(5, "verify_tests", VerdictDeterministicGate, "gate_verify_failed",
			redactReportText("verify failed:\n"+combined, req.SecretLiterals)), nil
	}
	return nil, nil
}

func runGoRaceFlake(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
) (*StepOutcome, error) {
	raceTmpl := strings.TrimSpace(cfg.Commands.RaceFlake)
	if raceTmpl == "" || len(diff.ChangedGoPackages) == 0 {
		return nil, nil
	}
	args, err := expandCommandTemplate(raceTmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedGoPackages,
		ChangedFiles: diff.ChangedGoFiles,
	})
	if err != nil {
		return failStep(5, "verify_tests", VerdictTerminalPolicy, "gate_invalid_race_command", err.Error()), nil
	}
	res, err := runner.Run(ctx, newGateCommandSpec("race_flake", req, args, nil))
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		combined := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
		return failStep(5, "verify_tests", VerdictDeterministicGate, "gate_race_flake_failed",
			redactReportText("race_flake failed:\n"+combined, req.SecretLiterals)), nil
	}
	return nil, nil
}

func runRedToGreenOnFix(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	cfg config.QualityConfig,
) (RedToGreenStatus, *StepOutcome, error) {
	if !cfg.RedToGreenOnFix || !isChangeFixLabel(req.ChangeLabel) {
		return RedToGreenStatus{}, nil, nil
	}
	changedTests := collectChangedGoTests(diff.ExistingChangedFiles)
	if len(changedTests) == 0 {
		return RedToGreenStatus{}, nil, nil
	}

	status := RedToGreenStatus{
		Evaluated:        true,
		ChangedTestFiles: changedTests,
	}
	baseDir, cleanup, err := prepareBaseCheckoutWithTestHunks(ctx, req.RepoDir, diff.BaseSHA, diff.HeadSHA, changedTests)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return status, nil, fmt.Errorf("prepare red-to-green base checkout: %w", err)
	}

	testPkgs := packagesForFiles(changedTests)
	compileArgs := append([]string{"go", "test", "-c", "-o", "/dev/null"}, testPkgs...)
	compileSpec := newBaseCheckoutCommandSpec("red_to_green_compile", req, baseDir, compileArgs)
	compileRes, err := runner.Run(ctx, compileSpec)
	if err != nil {
		return status, nil, err
	}
	if compileRes.ExitCode != 0 {
		status.CompileErrorAdvisory = true
		status.Diagnostics = redactReportText(strings.TrimSpace(compileRes.Stdout+"\n"+compileRes.Stderr), req.SecretLiterals)
		return status, nil, nil
	}

	runArgs := append([]string{"go", "test", "-count=1"}, testPkgs...)
	runSpec := newBaseCheckoutCommandSpec("red_to_green_run", req, baseDir, runArgs)
	runRes, err := runner.Run(ctx, runSpec)
	if err != nil {
		return status, nil, err
	}
	if runRes.ExitCode == 0 {
		status.AlreadyPassingOnBase = true
		status.Diagnostics = redactReportText(strings.TrimSpace(runRes.Stdout+"\n"+runRes.Stderr), req.SecretLiterals)
		return status, failStep(5, "verify_tests", VerdictDeterministicGate, "gate_red_to_green_passed_on_base",
			fmt.Sprintf("regression test(s) %s already pass on base_sha %s; change:fix tests must fail on base_sha and pass on HEAD",
				strings.Join(changedTests, ", "), diff.BaseSHA)), nil
	}

	status.RedToGreenVerified = true
	status.Diagnostics = redactReportText(strings.TrimSpace(runRes.Stdout+"\n"+runRes.Stderr), req.SecretLiterals)
	return status, nil, nil
}

func isChangeFixLabel(label string) bool {
	norm := strings.ToLower(strings.TrimSpace(label))
	return norm == "change:fix" || norm == "fix"
}

func collectChangedGoTests(existingFiles []string) []string {
	var out []string
	for _, p := range existingFiles {
		if strings.HasSuffix(p, "_test.go") && !isIgnoredGoPath(p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func packagesForFiles(files []string) []string {
	seen := make(map[string]struct{}, len(files))
	var pkgs []string
	for _, f := range files {
		appendUniquePath(&pkgs, seen, goPackageForFile(f))
	}
	slices.Sort(pkgs)
	return pkgs
}

func prepareBaseCheckoutWithTestHunks(
	ctx context.Context,
	repoDir, baseSHA, headSHA string,
	testFiles []string,
) (string, func(), error) {
	diffArgs := append([]string{"diff", "--binary", "--no-renames", baseSHA, headSHA, "--"}, testFiles...)
	patchBytes, err := runHardenedGit(ctx, repoDir, nil, diffArgs...)
	if err != nil {
		return "", nil, fmt.Errorf("extract *_test.go diff: %w", err)
	}

	baseDir, err := os.MkdirTemp("", "factory-r2g-*")
	if err != nil {
		return "", nil, fmt.Errorf("create red-to-green temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(baseDir) }
	if err := setDirReadableViaParentRoot(baseDir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("chmod red-to-green temp dir: %w", err)
	}

	if err := checkoutShallowBase(ctx, repoDir, baseDir, baseSHA); err != nil {
		cleanup()
		return "", nil, err
	}

	if len(bytes.TrimSpace(patchBytes)) > 0 {
		if _, err := runHardenedGit(ctx, baseDir, bytes.NewReader(patchBytes), "apply", "--whitespace=nowarn", "-"); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("apply *_test.go patch onto base_sha: %w", err)
		}
	}
	return baseDir, cleanup, nil
}

const maxBaseTarEntryBytes = 32 << 20

func checkoutShallowBase(ctx context.Context, srcRepoDir, dstDir, baseSHA string) error {
	if _, err := agentruntime.ValidateTreeSymlinks(ctx, srcRepoDir, baseSHA); err != nil {
		return fmt.Errorf("validate base_sha symlinks: %w", err)
	}
	tarBytes, err := runHardenedGit(ctx, srcRepoDir, nil, "archive", "--format=tar", baseSHA)
	if err != nil {
		return fmt.Errorf("archive base_sha %s: %w", baseSHA, err)
	}
	root, err := os.OpenRoot(dstDir)
	if err != nil {
		return fmt.Errorf("open base checkout root: %w", err)
	}
	defer func() { _ = root.Close() }()

	return extractTarToRoot(root, tarBytes)
}

func extractTarToRoot(root *os.Root, tarBytes []byte) error {
	tr := tar.NewReader(bytes.NewReader(tarBytes))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read base archive entry: %w", err)
		}
		if err := extractSingleTarEntry(root, tr, hdr); err != nil {
			return err
		}
	}
}

func extractSingleTarEntry(root *os.Root, tr *tar.Reader, hdr *tar.Header) error {
	cleanRel := normalizeRepoPath(hdr.Name)
	if cleanRel == "" || hdr.Name == "pax_global_header" {
		return nil
	}
	relFS := filepath.FromSlash(cleanRel)
	switch hdr.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(relFS, cache.CacheDirPerm)
	case tar.TypeReg:
		return writeTarRegularFile(root, tr, relFS, hdr.Mode)
	case tar.TypeSymlink:
		if dir := path.Dir(cleanRel); dir != "." {
			if err := root.MkdirAll(filepath.FromSlash(dir), cache.CacheDirPerm); err != nil {
				return err
			}
		}
		return root.Symlink(hdr.Linkname, relFS)
	default:
		return nil
	}
}

func writeTarRegularFile(root *os.Root, tr *tar.Reader, relFS string, mode int64) error {
	if dir := filepath.Dir(relFS); dir != "." {
		if err := root.MkdirAll(dir, cache.CacheDirPerm); err != nil {
			return err
		}
	}
	data, err := io.ReadAll(io.LimitReader(tr, maxBaseTarEntryBytes+1))
	if err != nil {
		return fmt.Errorf("read archived file %s: %w", relFS, err)
	}
	if int64(len(data)) > maxBaseTarEntryBytes {
		return fmt.Errorf("archived file %s exceeds %d bytes", relFS, maxBaseTarEntryBytes)
	}
	perm := cache.CacheFilePerm
	if mode&0o100 != 0 {
		perm = cache.CacheExecFilePerm
	}
	return root.WriteFile(relFS, data, perm)
}

func newBaseCheckoutCommandSpec(stepName string, req GateRequest, baseDir string, args []string) GateCommandSpec {
	spec := newGateCommandSpec(stepName, req, args, nil)
	spec.RepoDir = baseDir
	spec.WorkDir = baseDir
	return spec
}
