package gate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestStep5_VerifyShortCircuitAndRaceFlake(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go":      "package a\n",
		"pkg/a/a_test.go": "package a\n",
	})
	headSHA := commitTestChanges(t, dir, "feat: add F", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc F() int { return 1 }\n",
	})

	rVerify := newFakeGateRunner()
	rVerify.onStep("verify", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 1, Stdout: "--- FAIL: TestBroken"}, nil
	})
	rep1, err := NewPipeline(rVerify).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || rep1.Verdict != VerdictDeterministicGate || rep1.FailureCode != "gate_verify_failed" {
		t.Fatalf("expected gate_verify_failed, got %+v err=%v", rep1, err)
	}
	if slices.Contains(rVerify.stepNames(), "race_flake") {
		t.Fatalf("expected short-circuit before race_flake, got %v", rVerify.stepNames())
	}

	rRace := newFakeGateRunner()
	rRace.onStep("race_flake", func(spec GateCommandSpec) (GateCommandResult, error) {
		want := []string{"go", "test", "-race", "-shuffle=on", "-count=2", "./pkg/a"}
		if spec.Env["GOWORK"] != "off" || !slices.Equal(spec.Command, want) {
			t.Fatalf("unexpected race_flake spec: %+v", spec)
		}
		return GateCommandResult{ExitCode: 1, Stderr: "WARNING: DATA RACE"}, nil
	})
	rep2, err := NewPipeline(rRace).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: testRepoConfig(),
	})
	if err != nil || rep2.Verdict != VerdictDeterministicGate || rep2.FailureCode != "gate_race_flake_failed" {
		t.Fatalf("expected gate_race_flake_failed, got %+v err=%v", rep2, err)
	}
}

func TestStep5_NonGoCustomVerifyRuns(t *testing.T) {
	t.Parallel()

	pyDir, pyBase := initTestRepo(t, map[string]string{"pyproject.toml": "[project]\nname='p'\n"})
	pyHead := commitTestChanges(t, pyDir, "feat: py", map[string]string{"app.py": "def f(): return 1\n"})

	cfg := testRepoConfig()
	cfg.Quality.Commands.Verify = "pytest -q"
	r := newFakeGateRunner()
	rep, err := NewPipeline(r).Run(t.Context(), GateRequest{
		RepoDir: pyDir, BaseSHA: pyBase, HeadSHA: pyHead, Config: cfg,
	})
	if err != nil || !rep.Passed {
		t.Fatalf("expected custom non-Go verify to pass, got %+v err=%v", rep, err)
	}
	spec, ok := r.findCall("verify")
	if !ok || !slices.Equal(spec.Command, []string{"pytest", "-q"}) {
		t.Fatalf("expected pytest -q call, got %+v (ok=%v)", spec, ok)
	}
}

func TestStep5_RedToGreenVerifiedRealGoCheckout(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/r2g\n\ngo 1.27.5\n",
		"pkg/bug/bug.go": `package bug

func Double(n int) int { return n }
`,
		"pkg/bug/bug_test.go": `package bug

import "testing"

func TestDouble(t *testing.T) {
	if Double(0) != 0 {
		t.Fatal("baseline")
	}
}
`,
	})
	headSHA := commitTestChanges(t, dir, "fix: double returns 2*n", map[string]string{
		"pkg/bug/bug.go": `package bug

func Double(n int) int { return n * 2 }
`,
		"pkg/bug/bug_test.go": `package bug

import "testing"

func TestDouble(t *testing.T) {
	if Double(0) != 0 {
		t.Fatal("baseline")
	}
}

func TestDoubleFix(t *testing.T) {
	if Double(3) != 6 {
		t.Fatalf("got %d, want 6", Double(3))
	}
}
`,
	})

	cfg := testRepoConfig()
	cfg.Quality.Commands.Lint = ""
	cfg.Quality.Commands.DeadCode = ""
	cfg.Quality.Commands.SAST = ""

	rep, err := NewPipeline(&localGoTestRunner{}).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:fix", RiskTier: "low", Config: cfg,
	})
	if err != nil || !rep.Passed {
		t.Fatalf("expected pass, got %+v err=%v", rep, err)
	}
	if !rep.RedToGreen.Evaluated || !rep.RedToGreen.RedToGreenVerified || rep.RedToGreen.CompileErrorAdvisory {
		t.Fatalf("expected RedToGreenVerified=true, got %+v", rep.RedToGreen)
	}
}

func TestStep5_RedToGreenAlreadyPassingOnBase(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go":      "package a\n\nfunc F() int { return 1 }\n",
		"pkg/a/a_test.go": "package a\n",
	})
	headSHA := commitTestChanges(t, dir, "fix: add tautological test", map[string]string{
		"pkg/a/a.go":      "package a\n\nfunc F() int { return 2 }\n",
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n",
	})

	rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || rep.Verdict != VerdictDeterministicGate || rep.FailureCode != "gate_red_to_green_passed_on_base" {
		t.Fatalf("expected gate_red_to_green_passed_on_base, got %+v err=%v", rep, err)
	}
	if !rep.RedToGreen.AlreadyPassingOnBase || rep.RedToGreen.RedToGreenVerified {
		t.Fatalf("unexpected RedToGreen status: %+v", rep.RedToGreen)
	}
}

func TestStep5_RedToGreenCompileErrorAdvisory(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go":      "package a\n",
		"pkg/a/a_test.go": "package a\n",
	})
	headSHA := commitTestChanges(t, dir, "fix: new helper", map[string]string{
		"pkg/a/a.go":      "package a\n\nfunc NewFixHelper() bool { return true }\n",
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestNewFixHelper(t *testing.T) { if !NewFixHelper() { t.Fatal() } }\n",
	})

	r := newFakeGateRunner()
	r.onStep("red_to_green_compile", func(spec GateCommandSpec) (GateCommandResult, error) {
		if !slices.Contains(spec.Command, "-c") || !slices.Contains(spec.Command, "/dev/null") {
			t.Fatalf("expected go test -c -o /dev/null, got %v", spec.Command)
		}
		return GateCommandResult{ExitCode: 1, Stderr: "undefined: NewFixHelper"}, nil
	})
	r.onStep("red_to_green_run", func(GateCommandSpec) (GateCommandResult, error) {
		t.Fatal("red_to_green_run must not execute when compile check fails")
		return GateCommandResult{}, nil
	})

	rep, err := NewPipeline(r).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || !rep.Passed {
		t.Fatalf("expected advisory pass on compile error, got %+v err=%v", rep, err)
	}
	if !rep.RedToGreen.Evaluated || !rep.RedToGreen.CompileErrorAdvisory || rep.RedToGreen.RedToGreenVerified {
		t.Fatalf("expected CompileErrorAdvisory=true, got %+v", rep.RedToGreen)
	}
}

func TestStep5_RedToGreenSkipConditions(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go": "package a\n",
	})
	headWithTest := commitTestChanges(t, dir, "feat: test", map[string]string{
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
	})
	headNoTest := commitTestChanges(t, dir, "fix: code only", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc X() {}\n",
	})

	repFeat, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headWithTest, ChangeLabel: "change:feat", Config: testRepoConfig(),
	})
	if err != nil || !repFeat.Passed || repFeat.RedToGreen.Evaluated {
		t.Fatalf("expected feat to skip red-to-green, got %+v err=%v", repFeat.RedToGreen, err)
	}

	cfgDisabled := testRepoConfig()
	cfgDisabled.Quality.RedToGreenOnFix = false
	repDis, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headWithTest, ChangeLabel: "change:fix", Config: cfgDisabled,
	})
	if err != nil || !repDis.Passed || repDis.RedToGreen.Evaluated {
		t.Fatalf("expected disabled red-to-green skip, got %+v err=%v", repDis.RedToGreen, err)
	}

	repNoTest, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: headWithTest, HeadSHA: headNoTest, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || !repNoTest.Passed || repNoTest.RedToGreen.Evaluated {
		t.Fatalf("expected no-test skip, got %+v err=%v", repNoTest.RedToGreen, err)
	}
}

type localGoTestRunner struct{}

func (l *localGoTestRunner) Run(ctx context.Context, spec GateCommandSpec) (GateCommandResult, error) {
	if len(spec.Command) == 0 {
		return GateCommandResult{}, errors.New("empty command")
	}
	var cmd *exec.Cmd
	switch spec.Command[0] {
	case "gofmt":
		cmd = exec.CommandContext(ctx, "gofmt")
		cmd.Args = append(cmd.Args, spec.Command[1:]...)
	case "go":
		cmd = exec.CommandContext(ctx, "go")
		cmd.Args = append(cmd.Args, spec.Command[1:]...)
	default:
		return GateCommandResult{}, errors.New("unsupported binary in test runner: " + spec.Command[0])
	}
	cmd.Dir = spec.WorkDir
	if cmd.Dir == "" {
		cmd.Dir = spec.RepoDir
	}
	cmd.Env = append([]string{}, defaultTestEnv()...)
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return GateCommandResult{ExitCode: 0, Stdout: outBuf.String(), Stderr: errBuf.String()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return GateCommandResult{ExitCode: exitErr.ExitCode(), Stdout: outBuf.String(), Stderr: errBuf.String()}, nil
	}
	return GateCommandResult{}, err
}

func defaultTestEnv() []string {
	_ = config.DefaultRepoConfig
	return os.Environ()
}
