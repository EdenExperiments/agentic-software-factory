package agentruntime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type spyScratchExecutor struct {
	fn func(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error)
}

func (s spyScratchExecutor) Run(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error) {
	return s.fn(ctx, workDir, args)
}

func TestAutoFixerRunner_FormatsAndAppliesToPristine(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)

	runner := NewAutoFixerRunner(nil)
	noopRes, err := runner.Run(t.Context(), AutoFixerRequest{
		Enabled:  false,
		RepoDir:  pristineDir,
		BaseSHA:  baseSHA,
		Commands: []string{"gofmt -w ."},
	})
	if err != nil || noopRes.Applied || noopRes.SkippedOnSyntaxError {
		t.Fatalf("disabled AutoFixerRunner = (%+v, %v), want zero no-op", noopRes, err)
	}

	unformatted := "package testrepo\nfunc   BadFormat(  a int )   int{return a+1}\n"
	commitTestRepoFile(t, wsDir, "badfmt.go", unformatted, "feat: unformatted file")
	bundlePath := filepath.Join(t.TempDir(), "fmt.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")

	ingestRes, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil {
		t.Fatalf("IngestBundle: %v", err)
	}

	fixRes, err := runner.Run(t.Context(), AutoFixerRequest{
		Enabled:  true,
		RepoDir:  pristineDir,
		BaseSHA:  baseSHA,
		HeadRef:  "HEAD",
		Commands: []string{"gofmt -w ."},
	})
	if err != nil {
		t.Fatalf("AutoFixerRunner.Run: %v", err)
	}
	assertFormattedPristineResult(t, pristineDir, ingestRes.FetchHeadSHA, fixRes)
}

func assertFormattedPristineResult(t *testing.T, pristineDir, oldSHA string, fixRes AutoFixerResult) {
	t.Helper()
	if !fixRes.Applied || fixRes.SkippedOnSyntaxError || fixRes.ResultSHA == oldSHA {
		t.Fatalf("unexpected AutoFixerResult: %+v", fixRes)
	}
	if len(fixRes.ChangedFiles) != 1 || fixRes.ChangedFiles[0] != "badfmt.go" {
		t.Fatalf("ChangedFiles = %v, want [badfmt.go]", fixRes.ChangedFiles)
	}
	formattedData, err := ReadRepoFileSafe(pristineDir, "badfmt.go")
	if err != nil {
		t.Fatalf("ReadRepoFileSafe: %v", err)
	}
	wantFormatted := "package testrepo\n\nfunc BadFormat(a int) int { return a + 1 }\n"
	if string(formattedData) != wantFormatted {
		t.Fatalf("formatted file =\n%s\nwant:\n%s", string(formattedData), wantFormatted)
	}
}

func TestAutoFixerRunner_SyntaxErrorFallsThroughToVerify(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)

	brokenGo := "package testrepo\n\nfunc Broken( {\n"
	commitTestRepoFile(t, wsDir, "broken.go", brokenGo, "wip: broken syntax")
	bundlePath := filepath.Join(t.TempDir(), "broken.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")

	ingestRes, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil {
		t.Fatalf("IngestBundle: %v", err)
	}

	runner := NewAutoFixerRunner(nil)
	fixRes, err := runner.Run(t.Context(), AutoFixerRequest{
		Enabled:  true,
		RepoDir:  pristineDir,
		BaseSHA:  baseSHA,
		HeadRef:  "HEAD",
		Commands: []string{"gofmt -w ."},
	})
	if err != nil {
		t.Fatalf("expected nil error on syntax-error fallthrough, got %v", err)
	}
	if fixRes.Applied || !fixRes.SkippedOnSyntaxError {
		t.Fatalf("expected Applied=false SkippedOnSyntaxError=true, got %+v", fixRes)
	}
	if fixRes.ResultSHA != ingestRes.FetchHeadSHA || fixRes.FailedCommand != "gofmt -w ." {
		t.Fatalf("unexpected fallthrough result: %+v (want ResultSHA=%s)", fixRes, ingestRes.FetchHeadSHA)
	}
	if strings.TrimSpace(fixRes.Output) == "" {
		t.Fatalf("expected compiler/formatter diagnostic output")
	}
	if curHead := strings.TrimSpace(runTestGit(t, pristineDir, nil, "rev-parse", "HEAD")); curHead != ingestRes.FetchHeadSHA {
		t.Fatalf("pristine clone HEAD mutated on syntax-error fallthrough: %s != %s", curHead, ingestRes.FetchHeadSHA)
	}
}

func TestAutoFixerRunner_ReadOnlyBaseConfigsAndValidation(t *testing.T) {
	t.Parallel()

	pristineDir, baseSHA := setupTamperedConfigPristineEnv(t)

	var observedBaseCfg string
	var observedPerm os.FileMode
	var evilCfgExists bool
	runner := NewAutoFixerRunner(spyScratchExecutor{
		fn: func(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error) {
			observedBaseCfg = readFileInDirSafe(t, workDir, ".golangci.yml")
			info, statErr := os.Stat(filepath.Join(workDir, ".golangci.yml"))
			if statErr != nil {
				return ScratchCommandResult{}, statErr
			}
			observedPerm = info.Mode().Perm()
			_, evilStat := os.Stat(filepath.Join(workDir, ".evilrc"))
			evilCfgExists = evilStat == nil
			return LocalScratchExecutor{}.Run(ctx, workDir, args)
		},
	})

	fixRes, err := runner.Run(t.Context(), AutoFixerRequest{
		Enabled:     true,
		RepoDir:     pristineDir,
		BaseSHA:     baseSHA,
		HeadRef:     "HEAD",
		Commands:    []string{"gofmt -w ."},
		ConfigPaths: []string{".golangci.yml", ".evilrc"},
	})
	if err != nil || !fixRes.Applied {
		t.Fatalf("AutoFixerRunner.Run = (%+v, %v), want Applied=true", fixRes, err)
	}
	if observedBaseCfg != "version: \"2\"\n# base\n" || observedPerm != 0o400 || evilCfgExists {
		t.Fatalf("scratch config check failed: cfg=%q perm=%04o evilExists=%v", observedBaseCfg, observedPerm, evilCfgExists)
	}

	assertAutoFixerCommandValidation(t, runner, pristineDir, baseSHA)
}

func setupTamperedConfigPristineEnv(t *testing.T) (string, string) {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runTestGit(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")
	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runTestGit(t, seedDir, nil, "init", "--initial-branch=main")
	commitTestRepoFile(t, seedDir, ".golangci.yml", "version: \"2\"\n# base\n", "add base lint cfg")
	baseSHA := commitTestRepoFile(t, seedDir, "main.go", "package main\n\nfunc main() {}\n", "add main")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}
	wsDir := filepath.Join(t.TempDir(), "ws")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{MirrorDir: mirrorDir, TargetDir: wsDir, BaseSHA: baseSHA}); err != nil {
		t.Fatalf("ProvisionWorkspace ws: %v", err)
	}
	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{MirrorDir: mirrorDir, TargetDir: pristineDir, BaseSHA: baseSHA}); err != nil {
		t.Fatalf("ProvisionWorkspace pristine: %v", err)
	}

	commitTestRepoFile(t, wsDir, ".golangci.yml", "tampered: true\n", "tamper lint cfg")
	commitTestRepoFile(t, wsDir, ".evilrc", "evil: true\n", "add evil cfg")
	commitTestRepoFile(t, wsDir, "main.go", "package main\nfunc   main( ) {}\n", "edit main")
	bundlePath := filepath.Join(t.TempDir(), "tamper.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")
	if _, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	}); err != nil {
		t.Fatalf("IngestBundle: %v", err)
	}
	return pristineDir, baseSHA
}

func assertAutoFixerCommandValidation(t *testing.T, runner *AutoFixerRunner, pristineDir, baseSHA string) {
	t.Helper()
	if _, err := runner.Run(t.Context(), AutoFixerRequest{
		Enabled:  true,
		RepoDir:  pristineDir,
		BaseSHA:  baseSHA,
		Commands: []string{"gofmt -w . && id"},
	}); err == nil {
		t.Fatalf("expected shell operator rejection")
	}
	if _, err := (LocalScratchExecutor{}).Run(t.Context(), pristineDir, []string{"sh", "-c", "id"}); err == nil {
		t.Fatalf("expected LocalScratchExecutor to reject non-gofmt binary")
	}
}

func TestExitWrapperScriptSpec_DirtyTreeAutoCommitAndBundleExport(t *testing.T) {
	t.Parallel()

	assertExitWrapperSpecDefaults(t)

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)
	outDir := filepath.Join(t.TempDir(), "output")
	spec := ExitWrapperScriptSpec(wsDir, outDir, factoryBaseRef)
	scriptPath := filepath.Join(t.TempDir(), "exit-wrapper.sh")
	if err := os.WriteFile(scriptPath, []byte(spec.Script()), 0o600); err != nil {
		t.Fatalf("write exit wrapper script: %v", err)
	}

	writeTestRepoFile(t, wsDir, "dirty_new.go", "package testrepo\n\nfunc Dirty() int { return 7 }\n")
	writeTestRepoFile(t, wsDir, "calc.go", "package testrepo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n// dirty\n")

	cmd := exec.CommandContext(t.Context(), "bash")
	cmd.Args = append(cmd.Args, scriptPath)
	cmd.Env = HardenedGitEnv(spec.Env()...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("exit wrapper execution failed: %v\n%s", err, string(out))
	}

	res, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      spec.BundlePath(),
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil || res.NewObjectCount == 0 {
		t.Fatalf("IngestBundle from exit-wrapper dirty tree = (%+v, %v)", res, err)
	}
	dirtyData, err := ReadRepoFileSafe(pristineDir, "dirty_new.go")
	if err != nil || !strings.Contains(string(dirtyData), "func Dirty()") {
		t.Fatalf("dirty file not recovered from bundle: (%q, %v)", dirtyData, err)
	}
}

func assertExitWrapperSpecDefaults(t *testing.T) {
	t.Helper()
	def := ExitWrapperScriptSpec("", "", "")
	if def.WorkspaceDir != "/workspace" || def.OutputDir != "/output" || def.BaseRef != "refs/factory/base" {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if def.BundlePath() != "/output/run.bundle" || def.PatchPath() != "/output/run.patch" {
		t.Fatalf("unexpected paths: bundle=%s patch=%s", def.BundlePath(), def.PatchPath())
	}
	if wrapped := def.WrapCommand([]string{"opencode", "serve"}); strings.Join(wrapped, " ") != "/usr/local/bin/factory-exit-wrapper opencode serve" {
		t.Fatalf("WrapCommand = %v", wrapped)
	}
	if len(def.Env()) != 3 {
		t.Fatalf("unexpected Env len: %v", def.Env())
	}
}
