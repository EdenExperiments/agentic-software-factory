package gate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type recordedCommand struct {
	Spec GateCommandSpec
}

type fakeGateRunner struct {
	mu       sync.Mutex
	calls    []recordedCommand
	handlers map[string]func(GateCommandSpec) (GateCommandResult, error)
	fallback func(GateCommandSpec) (GateCommandResult, error)
}

func newFakeGateRunner() *fakeGateRunner {
	return &fakeGateRunner{
		handlers: make(map[string]func(GateCommandSpec) (GateCommandResult, error)),
	}
}

func (f *fakeGateRunner) onStep(step string, fn func(GateCommandSpec) (GateCommandResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[step] = fn
}

func (f *fakeGateRunner) Run(_ context.Context, spec GateCommandSpec) (GateCommandResult, error) {
	f.mu.Lock()
	specCopy := spec
	specCopy.Command = slicesClone(spec.Command)
	specCopy.BaseConfigMounts = append([]BaseConfigMount(nil), spec.BaseConfigMounts...)
	specCopy.Env = cloneEnvMap(spec.Env)
	f.calls = append(f.calls, recordedCommand{Spec: specCopy})
	fn := f.handlers[spec.StepName]
	fb := f.fallback
	f.mu.Unlock()

	if fn != nil {
		return fn(specCopy)
	}
	if fb != nil {
		return fb(specCopy)
	}
	return GateCommandResult{ExitCode: 0}, nil
}

func (f *fakeGateRunner) stepNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.Spec.StepName)
	}
	return out
}

func (f *fakeGateRunner) findCall(stepName string) (GateCommandSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Spec.StepName == stepName {
			return c.Spec, true
		}
	}
	return GateCommandSpec{}, false
}

func initTestRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runTestGit(t, dir, "init")
	runTestGit(t, dir, "config", "user.name", "Test User")
	runTestGit(t, dir, "config", "user.email", "test@example.com")
	writeTestFiles(t, dir, files)
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "commit", "--allow-empty", "-m", "chore: initial commit")
	baseSHA := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	return dir, baseSHA
}

func commitTestChanges(t *testing.T, dir, msg string, writes map[string]string, deletes ...string) string {
	t.Helper()
	writeTestFiles(t, dir, writes)
	for _, rel := range deletes {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", rel, err)
		}
	}
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "commit", "--allow-empty", "-m", msg)
	return strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
}

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git")
	cmd.Args = append(cmd.Args, "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "core.fsmonitor=false")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv(
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func testRepoConfig() config.RepoConfig {
	cfg := config.DefaultRepoConfig()
	cfg.Sandbox.Image = "ghcr.io/your-org/factory-sandbox-go@sha256:" + strings.Repeat("a", 64)
	return cfg
}

type fakeDockerCmdRunner struct {
	mu     sync.Mutex
	calls  [][]string
	execFn func(args []string) ([]byte, []byte, int, error)
}

func (f *fakeDockerCmdRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.mu.Unlock()
	if len(args) > 0 && args[0] == "info" {
		return []byte(`{"OperatingSystem":"Ubuntu 24.04","OSType":"linux","Driver":"overlay2"}`), nil
	}
	return nil, nil
}

func (f *fakeDockerCmdRunner) RunSplit(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	f.mu.Lock()
	full := append([]string{name}, args...)
	f.calls = append(f.calls, full)
	fn := f.execFn
	f.mu.Unlock()
	if fn != nil {
		return fn(full)
	}
	return []byte("ok\n"), nil, 0, nil
}

func (f *fakeDockerCmdRunner) lastRunArgs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var runArgs []string
	for _, call := range f.calls {
		if len(call) > 1 && call[1] == "run" {
			runArgs = call
		}
	}
	return runArgs
}

func extractMountSource(args []string, dstSubstring string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "type=bind,src=") && strings.Contains(a, dstSubstring) {
			srcPart := strings.TrimPrefix(a, "type=bind,src=")
			src, _, _ := strings.Cut(srcPart, ",")
			return src
		}
	}
	return ""
}

func TestDockerGateRunner_EnforcesHardenedOneShotSpec(t *testing.T) {
	t.Parallel()

	repoDir := t.TempDir()
	goModCache := t.TempDir()
	goCacheSeed := t.TempDir()
	if err := os.WriteFile(filepath.Join(goCacheSeed, "seed.obj"), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(t.TempDir(), ".golangci.yml")
	if err := os.WriteFile(cfgFile, []byte("version: \"2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var seenSeededDir string
	fakeCmd := &fakeDockerCmdRunner{
		execFn: func(args []string) ([]byte, []byte, int, error) {
			seenSeededDir = extractMountSource(args, "dst=/tmp/gocache")
			if seenSeededDir == "" {
				return nil, []byte("missing gocache mount"), 1, nil
			}
			if _, err := os.Stat(filepath.Join(seenSeededDir, "seed.obj")); err != nil {
				return nil, []byte(err.Error()), 1, nil
			}
			return []byte("passed"), nil, 0, nil
		},
	}

	dr, err := agentruntime.NewDockerRunner(fakeCmd, agentruntime.DockerRunnerConfig{DefaultUser: "1000:1000"})
	if err != nil {
		t.Fatal(err)
	}
	gateRunner, err := NewDockerGateRunner(dr, DockerGateConfig{
		DefaultImage:          "ghcr.io/your-org/factory-sandbox-go@sha256:" + strings.Repeat("b", 64),
		DefaultGoModCacheDir:  goModCache,
		DefaultGoCacheSeedDir: goCacheSeed,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := gateRunner.Run(t.Context(), GateCommandSpec{
		StepName: "lint",
		RunID:    "repo#42:e1",
		RepoDir:  repoDir,
		Command:  []string{"golangci-lint", "run"},
		BaseConfigMounts: []BaseConfigMount{
			{RelPath: ".golangci.yml", HostPath: cfgFile, ContainerPath: "/workspace/.golangci.yml"},
		},
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "passed" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}

	assertDockerArgsHardened(t, fakeCmd.lastRunArgs(), seenSeededDir, goCacheSeed)
}

func assertDockerArgsHardened(t *testing.T, runArgs []string, seenSeededDir, goCacheSeed string) {
	t.Helper()
	joined := strings.Join(runArgs, " ")
	for _, reqFlag := range []string{
		"--network none",
		"dst=/workspace,readonly",
		"dst=/go/pkg/mod,readonly",
		"dst=/workspace/.golangci.yml,readonly",
		"-e GOWORK=off",
		"-e GOTOOLCHAIN=local",
		"dst=/tmp/gocache",
	} {
		if !strings.Contains(joined, reqFlag) {
			t.Fatalf("missing %q in docker run args: %s", reqFlag, joined)
		}
	}
	if seenSeededDir == "" || seenSeededDir == goCacheSeed {
		t.Fatalf("expected ephemeral seeded GOCACHE copy, got %q", seenSeededDir)
	}
	if _, statErr := os.Stat(seenSeededDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected ephemeral GOCACHE %q to be cleaned up, stat err=%v", seenSeededDir, statErr)
	}
}

func TestDockerGateRunner_ErrorClassification(t *testing.T) {
	t.Parallel()

	fakeCmd := &fakeDockerCmdRunner{
		execFn: func([]string) ([]byte, []byte, int, error) {
			return nil, []byte("docker daemon crashed"), -1, errors.New("exit status 125")
		},
	}
	dr, err := agentruntime.NewDockerRunner(fakeCmd, agentruntime.DockerRunnerConfig{DefaultUser: "1000:1000"})
	if err != nil {
		t.Fatal(err)
	}
	gateRunner, err := NewDockerGateRunner(dr, DockerGateConfig{
		DefaultImage: "ghcr.io/your-org/factory-sandbox-go@sha256:" + strings.Repeat("c", 64),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, runErr := gateRunner.Run(t.Context(), GateCommandSpec{
		StepName: "verify",
		RepoDir:  t.TempDir(),
		Command:  []string{"go", "test", "./..."},
	})
	if workflow.ClassifyError(runErr) != workflow.ErrorClassTransientInfra {
		t.Fatalf("expected transient_infra for docker launch error, got %v (%v)", workflow.ClassifyError(runErr), runErr)
	}

	_, pinErr := gateRunner.Run(t.Context(), GateCommandSpec{
		StepName: "verify",
		RepoDir:  t.TempDir(),
		Image:    "ghcr.io/your-org/factory-sandbox-go:latest",
		Command:  []string{"go", "test", "./..."},
	})
	if workflow.ClassifyError(pinErr) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy for unpinned image, got %v (%v)", workflow.ClassifyError(pinErr), pinErr)
	}
}

func TestPipeline_FullHappyPath(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":        "module example.com/app\n\ngo 1.27.5\n",
		".golangci.yml": "version: \"2\"\nlinters:\n  default: all\n",
		"pkg/calc/calc.go": `package calc

func Add(a, b int) int { return a + b }
`,
		"pkg/calc/calc_test.go": `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("bad add")
	}
}
`,
	})

	headSHA := commitTestChanges(t, dir, "feat: add Sub", map[string]string{
		"pkg/calc/calc.go": `package calc

func Add(a, b int) int { return a + b }
func Sub(a, b int) int { return a - b }
`,
		"pkg/calc/calc_test.go": `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("bad add")
	}
}

func TestSub(t *testing.T) {
	if Sub(5, 2) != 3 {
		t.Fatal("bad sub")
	}
}
`,
	})

	runner := newHappyFakeRunner(t)
	req := GateRequest{
		RunID:       "run-happy-1",
		RepoDir:     dir,
		BaseSHA:     baseSHA,
		HeadSHA:     headSHA,
		ChangeLabel: "change:feat",
		RiskTier:    "medium",
		OwningPaths: []string{"pkg/calc/**"},
		Config:      testRepoConfig(),
		Clock:       func() time.Time { return time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC) },
	}

	report, err := NewPipeline(runner).Run(t.Context(), req)
	if err != nil {
		t.Fatalf("Pipeline.Run error: %v", err)
	}
	assertHappyGateReport(t, report, runner)
}

func newHappyFakeRunner(t *testing.T) *fakeGateRunner {
	t.Helper()
	runner := newFakeGateRunner()
	runner.onStep("sast", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{
			ExitCode: 0,
			Stdout:   `{"runs":[{"tool":{"driver":{"name":"semgrep"}},"results":[{"ruleId":"go-info-note","level":"warning","message":{"text":"advisory"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"pkg/calc/calc.go"},"region":{"startLine":4}}}]}]}]}`,
		}, nil
	})
	runner.onStep("mutation", func(spec GateCommandSpec) (GateCommandResult, error) {
		if !slices.Contains(spec.Command, "./pkg/calc") {
			t.Fatalf("expected gremlins to target ./pkg/calc, got %v", spec.Command)
		}
		return GateCommandResult{
			ExitCode: 0,
			Stdout:   "Killed: 8, Lived: 1, Timed out: 0, Not covered: 0\nTest efficacy: 88.89%\n",
		}, nil
	})
	return runner
}

func assertHappyGateReport(t *testing.T, report GateReport, runner *fakeGateRunner) {
	t.Helper()
	if !report.Passed || report.Verdict != VerdictPassed || report.Err() != nil {
		t.Fatalf("expected pass, got %+v", report)
	}
	if report.Diff.LanguagePack != LanguagePackGo {
		t.Fatalf("expected language pack go, got %q", report.Diff.LanguagePack)
	}
	if report.SAST.TotalResults != 1 || report.SAST.WarningCount != 1 || report.SAST.ErrorCount != 0 {
		t.Fatalf("unexpected SARIF summary: %+v", report.SAST)
	}
	assertHappyMutationAndLint(t, report, runner)
}

func assertHappyMutationAndLint(t *testing.T, report GateReport, runner *fakeGateRunner) {
	t.Helper()
	if !report.Mutation.Evaluated || !report.Mutation.Passed || report.Mutation.KilledMutants != 8 {
		t.Fatalf("unexpected mutation report: %+v", report.Mutation)
	}
	lintSpec, ok := runner.findCall("lint")
	if !ok || lintSpec.Env["GOWORK"] != "off" {
		t.Fatalf("unexpected lint spec: ok=%v spec=%+v", ok, lintSpec)
	}
	if !hasBaseMount(lintSpec.BaseConfigMounts, ".golangci.yml", "/workspace/.golangci.yml") {
		t.Fatalf("missing base-SHA .golangci.yml mount in %+v", lintSpec.BaseConfigMounts)
	}
	wantSteps := []string{"gofmt", "lint", "verify", "race_flake", "dead_code", "sast", "mutation"}
	if !slices.Equal(runner.stepNames(), wantSteps) {
		t.Fatalf("step commands = %v, want %v", runner.stepNames(), wantSteps)
	}
}

func hasBaseMount(mounts []BaseConfigMount, rel, containerTarget string) bool {
	for _, m := range mounts {
		if m.RelPath == rel && m.ContainerPath == containerTarget {
			return true
		}
	}
	return false
}

func TestPipeline_LanguagePackAutoDetectAndNonGoSkip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		marker   string
		content  string
		changed  string
		wantPack string
	}{
		{name: "node", marker: "package.json", content: `{"name":"web"}`, changed: "src/app.ts", wantPack: LanguagePackNode},
		{name: "python", marker: "pyproject.toml", content: "[project]\nname='x'\n", changed: "app.py", wantPack: LanguagePackPython},
		{name: "rust", marker: "Cargo.toml", content: "[package]\nname='x'\n", changed: "src/lib.rs", wantPack: LanguagePackRust},
		{name: "generic", marker: "README.md", content: "# hi\n", changed: "docs.txt", wantPack: LanguagePackGeneric},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA := initTestRepo(t, map[string]string{tc.marker: tc.content})
			headSHA := commitTestChanges(t, dir, "feat: edit", map[string]string{tc.changed: "hello\n"})

			runner := newFakeGateRunner()
			report, err := NewPipeline(runner).Run(t.Context(), GateRequest{
				RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, RiskTier: "high", Config: testRepoConfig(),
			})
			if err != nil || !report.Passed || report.Diff.LanguagePack != tc.wantPack {
				t.Fatalf("unexpected result: report=%+v err=%v", report, err)
			}
			if !slices.Equal(runner.stepNames(), []string{"sast"}) {
				t.Fatalf("expected only sast for non-Go pack, got %v", runner.stepNames())
			}
		})
	}
}

func TestStep4_DetectsAddedSuppressionDirectives(t *testing.T) {
	t.Parallel()

	directives := []struct {
		file string
		line string
		want string
	}{
		{"a.go", "//nolint:errcheck", "//nolint"},
		{"b.go", "// #nosec G101", "#nosec"},
		{"c.js", "// eslint-disable-next-line", "eslint-disable"},
		{"d.go", "// nosemgrep: rule-id", "nosemgrep"},
		{"e.go", "//go:build ignore", "//go:build"},
		{"f.go", "//go:build false", "//go:build"},
		{"g.go", "//go:build !linux", "//go:build"},
		{"h.py", "x = 1  # noqa: E501", "noqa"},
		{"i.py", "import os  # ruff: noqa: F401", "noqa"},
		{"j.ts", "// @ts-ignore", "@ts-ignore"},
		{"k.ts", "// @ts-expect-error", "@ts-expect-error"},
		{"l.ts", "// @ts-nocheck", "@ts-nocheck"},
		{"m.rs", "#[allow(dead_code)]", "#[allow(...)]"},
	}
	for _, tc := range directives {
		dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
		headSHA := commitTestChanges(t, dir, "feat: add suppression", map[string]string{tc.file: tc.line + "\n"})
		report, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
			RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
		})
		if err != nil || report.Verdict != VerdictDeterministicGate || report.FailureCode != "gate_suppression_directive_added" {
			t.Fatalf("%s (%s): expected suppression gate failure, got %+v err=%v", tc.file, tc.line, report, err)
		}
		if len(report.Suppressions) != 1 || report.Suppressions[0].Directive != tc.want {
			t.Fatalf("%s: got suppressions %+v, want %q", tc.file, report.Suppressions, tc.want)
		}
	}
}

func TestStep4_AllowsPositiveGoBuildTag(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	headSHA := commitTestChanges(t, dir, "feat: positive build tag", map[string]string{
		"linux.go": "//go:build linux\n\npackage main\n",
	})
	report, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || !report.Passed {
		t.Fatalf("expected positive //go:build linux to pass, got report=%+v err=%v", report, err)
	}
}

func TestStep4_GofmtAndBaseSHAValidation(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":        "module example.com/app\n\ngo 1.27.5\n",
		".golangci.yml": "version: \"2\"\n# base\n",
		"pkg/a/a.go":    "package a\n",
	})
	headSHA := commitTestChanges(t, dir, "feat: edit", map[string]string{
		"pkg/a/a.go": "package a\nfunc F(){}\n",
	})

	runner := newFakeGateRunner()
	runner.onStep("gofmt", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 0, Stdout: "pkg/a/a.go\n"}, nil
	})
	report, err := NewPipeline(runner).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || report.Verdict != VerdictDeterministicGate || report.FailureCode != "gate_gofmt_unclean" {
		t.Fatalf("expected gofmt failure, got report=%+v err=%v", report, err)
	}
	if !slices.Equal(runner.stepNames(), []string{"gofmt"}) {
		t.Fatalf("expected short-circuit after gofmt, got %v", runner.stepNames())
	}

	headDelSHA := commitTestChanges(t, dir, "chore: remove lint cfg", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc F() {}\n",
	}, ".golangci.yml")

	runner2 := newFakeGateRunner()
	var seenBaseCfgContent string
	runner2.onStep("lint", func(spec GateCommandSpec) (GateCommandResult, error) {
		seenBaseCfgContent = readMountedBaseConfig(spec.BaseConfigMounts, ".golangci.yml")
		if !slices.Contains(spec.Command, BaseConfigContainerDir+"/.golangci.yml") {
			t.Fatalf("expected --config %s/.golangci.yml, got %v", BaseConfigContainerDir, spec.Command)
		}
		return GateCommandResult{ExitCode: 1, Stdout: "pkg/a/a.go:3:1: lint err"}, nil
	})

	report2, err := NewPipeline(runner2).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headDelSHA, HasAllowGateChange: true, Config: testRepoConfig(),
	})
	if err != nil || report2.Verdict != VerdictDeterministicGate || report2.FailureCode != "gate_lint_failed" {
		t.Fatalf("expected lint failure, got report=%+v err=%v", report2, err)
	}
	if !strings.Contains(seenBaseCfgContent, "# base") {
		t.Fatalf("expected base_sha .golangci.yml content, got %q", seenBaseCfgContent)
	}
}

func readMountedBaseConfig(mounts []BaseConfigMount, rel string) string {
	for _, m := range mounts {
		if m.ContainerPath == BaseConfigContainerDir {
			root, openErr := os.OpenRoot(m.HostPath)
			if openErr != nil {
				return ""
			}
			defer func() { _ = root.Close() }()
			data, err := root.ReadFile(rel)
			if err == nil {
				return string(data)
			}
		}
	}
	return ""
}

func TestStep6_DeadcodeAndSemgrepSARIF(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go": "package a\n",
	})
	headSHA := commitTestChanges(t, dir, "feat: add func", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc unused() {}\n",
	})

	runner1 := newFakeGateRunner()
	runner1.onStep("dead_code", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 0, Stdout: "pkg/a/a.go:3:6: unreachable func: unused\n"}, nil
	})
	rep1, err := NewPipeline(runner1).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || rep1.Verdict != VerdictDeterministicGate || rep1.FailureCode != "gate_deadcode_failed" {
		t.Fatalf("expected deadcode failure, got %+v err=%v", rep1, err)
	}

	runner2 := newFakeGateRunner()
	runner2.onStep("sast", func(spec GateCommandSpec) (GateCommandResult, error) {
		if !slices.Contains(spec.Command, "pkg/a/a.go") {
			t.Fatalf("expected semgrep to scan pkg/a/a.go, got %v", spec.Command)
		}
		return GateCommandResult{
			ExitCode: 0,
			Stdout:   `{"runs":[{"tool":{"driver":{"name":"semgrep"}},"results":[{"ruleId":"go-exec-shell-interpolation","level":"error","message":{"text":"avoid sh -c"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"pkg/a/a.go"},"region":{"startLine":3}}}]}]}]}`,
		}, nil
	})
	rep2, err := NewPipeline(runner2).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || rep2.Verdict != VerdictDeterministicGate || rep2.FailureCode != "gate_sast_failed" {
		t.Fatalf("expected sast failure, got %+v err=%v", rep2, err)
	}
	if rep2.SAST.ErrorCount != 1 || rep2.SAST.Findings[0].RuleID != "go-exec-shell-interpolation" {
		t.Fatalf("unexpected SARIF summary: %+v", rep2.SAST)
	}
}

func TestStep7_MutationSkipsAndFloor(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/core/c.go":   "package core\n\nfunc F() int { return 1 }\n",
		"internal/i/i.go": "package i\n\nfunc G() int { return 1 }\n",
	})
	headPkg := commitTestChanges(t, dir, "feat: change pkg", map[string]string{
		"pkg/core/c.go": "package core\n\nfunc F() int { return 2 }\n",
	})

	repLow, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headPkg, RiskTier: "low", Config: testRepoConfig(),
	})
	if err != nil || !repLow.Passed || repLow.Mutation.Evaluated || repLow.Mutation.SkippedReason != "low_risk" {
		t.Fatalf("expected low_risk skip, got %+v err=%v", repLow.Mutation, err)
	}

	headInternal := commitTestChanges(t, dir, "feat: internal only", map[string]string{
		"internal/i/i.go": "package i\n\nfunc G() int { return 2 }\n",
	})
	repNoPkg, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: headPkg, HeadSHA: headInternal, RiskTier: "high", Config: testRepoConfig(),
	})
	if err != nil || !repNoPkg.Passed || repNoPkg.Mutation.SkippedReason != "no_tier0_pkg_changes" {
		t.Fatalf("expected no_tier0_pkg_changes skip, got %+v err=%v", repNoPkg.Mutation, err)
	}
}

func TestStep7_MutationMinMutantsAndEfficacyFailure(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":        "module example.com/app\n\ngo 1.27.5\n",
		"pkg/core/c.go": "package core\n\nfunc F() int { return 1 }\n",
	})
	headPkg := commitTestChanges(t, dir, "feat: change pkg", map[string]string{
		"pkg/core/c.go": "package core\n\nfunc F() int { return 2 }\n",
	})

	rMinMut := newFakeGateRunner()
	rMinMut.onStep("mutation", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 1, Stdout: "Killed: 1, Lived: 2\nTest efficacy: 33.33%\n"}, nil
	})
	repMinMut, err := NewPipeline(rMinMut).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headPkg, RiskTier: "high", Config: testRepoConfig(),
	})
	if err != nil || !repMinMut.Passed || !repMinMut.Mutation.Passed || repMinMut.Mutation.TotalMutants != 3 {
		t.Fatalf("expected min_mutants waiver pass, got %+v err=%v", repMinMut.Mutation, err)
	}

	rFail := newFakeGateRunner()
	rFail.onStep("mutation", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{
			ExitCode: 1,
			Stdout:   "Killed: 3, Lived: 7, Not covered: 1\nTest efficacy: 30.00%\nLIVED CONDITIONALS at pkg/core/c.go:3:1\n",
		}, nil
	})
	repFail, err := NewPipeline(rFail).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headPkg, RiskTier: "critical", Config: testRepoConfig(),
	})
	if err != nil || repFail.Verdict != VerdictDeterministicGate || repFail.FailureCode != "gate_mutation_efficacy_below_floor" {
		t.Fatalf("expected mutation failure, got %+v err=%v", repFail, err)
	}
	if len(repFail.Mutation.Survivors) != 1 || repFail.Mutation.Survivors[0].File != "pkg/core/c.go" {
		t.Fatalf("expected survivor parsed, got %+v", repFail.Mutation.Survivors)
	}
}

func TestStep9_PrePushSecretScan(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	syntheticPAT := strings.Join([]string{"ghp", "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"}, "_")
	headSHA := commitTestChanges(t, dir, "feat: config", map[string]string{
		"pkg/a/a.go": "package a\n\nconst k = \"" + syntheticPAT + "\"\n",
	})
	rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || rep.Verdict != VerdictTerminalPolicy || rep.FailureCode != "gate_secret_leak_detected" {
		t.Fatalf("expected terminal_policy on diff secret, got %+v err=%v", rep, err)
	}
	if strings.Contains(rep.FailureMessage, syntheticPAT) {
		t.Fatalf("FailureMessage leaked raw secret: %q", rep.FailureMessage)
	}

	dir2, base2 := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	ephemeralCred := strings.Join([]string{"ephemeral", "opencode", "pwd", "987654321"}, "_")
	head2 := commitTestChanges(t, dir2, "feat: add code\n\nDebug: "+ephemeralCred, map[string]string{"pkg/a/a.go": "package a\n"})
	rep2, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir2, BaseSHA: base2, HeadSHA: head2, SecretLiterals: []string{ephemeralCred}, Config: testRepoConfig(),
	})
	if err != nil || rep2.Verdict != VerdictTerminalPolicy || rep2.FailureCode != "gate_secret_leak_detected" {
		t.Fatalf("expected terminal_policy on commit message secret, got %+v err=%v", rep2, err)
	}

	dir3, base3 := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	head3 := commitTestChanges(t, dir3, "chore: update go.sum", map[string]string{
		"go.sum": "golang.org/x/mod v0.44.0 h1:hg0fDBZ88WVX4qybWUskhnZCKlW/QT+FsC6RL0a8DhQ=\n",
	})
	rep3, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir3, BaseSHA: base3, HeadSHA: head3, Config: testRepoConfig(),
	})
	if err != nil || !rep3.Passed {
		t.Fatalf("expected go.sum hash to pass secret scan, got %+v err=%v", rep3, err)
	}
}
