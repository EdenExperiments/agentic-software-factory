package agentruntime

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const testNativeLinuxDockerInfo = `{"Name":"wsl2-ubuntu-systemd","OSType":"linux","OperatingSystem":"Ubuntu 24.04.1 LTS","KernelVersion":"5.15.167.4-microsoft-standard-WSL2","Driver":"overlay2","DriverStatus":[],"Plugins":{"Network":["bridge","host","null"]}}`

func newTestAutoFixerDockerRunner(t *testing.T, fake *splitFakeDockerRunner) *DockerRunner {
	t.Helper()
	fake.runHandler = func(_ context.Context, _ string, args []string) ([]byte, error) {
		if len(args) > 0 && args[0] == "info" {
			return []byte(testNativeLinuxDockerInfo), nil
		}
		return nil, nil
	}
	return mustNewTestDockerRunner(t, fake, DockerRunnerConfig{
		DefaultUser: "1000:1000",
	})
}

func TestDockerScratchExecutor_Validation(t *testing.T) {
	t.Parallel()

	dr := newTestAutoFixerDockerRunner(t, &splitFakeDockerRunner{})
	if _, err := NewDockerScratchExecutor(nil, DockerScratchExecutorConfig{Image: testPinnedSandboxImage}); err == nil {
		t.Fatal("expected error for nil DockerRunner")
	}
	for _, img := range []string{"", "golang:1.27.5", "ghcr.io/org/img:latest"} {
		if _, err := NewDockerScratchExecutor(dr, DockerScratchExecutorConfig{Image: img}); err == nil {
			t.Fatalf("expected error for unpinned/empty image %q", img)
		}
	}
	for _, badBin := range []string{"", " ", "-flag", "/usr/bin/gofmt", `bin\bad`, "sh -c"} {
		if _, err := NewDockerScratchExecutor(dr, DockerScratchExecutorConfig{
			Image:           testPinnedSandboxImage,
			AllowedBinaries: []string{badBin},
		}); err == nil {
			t.Fatalf("expected error for invalid allowed binary %q", badBin)
		}
	}
}

func TestDockerScratchExecutor_RunHardenedFlagsAndNonZeroExit(t *testing.T) {
	t.Parallel()

	fake := &splitFakeDockerRunner{}
	dr := newTestAutoFixerDockerRunner(t, fake)
	goModDir := t.TempDir()
	goCacheDir := t.TempDir()

	exec, err := NewDockerScratchExecutor(dr, DockerScratchExecutorConfig{
		Image:         testPinnedSandboxImage,
		GoModCacheDir: goModDir,
		GoCacheDir:    goCacheDir,
		Timeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDockerScratchExecutor: %v", err)
	}

	scratchDir := t.TempDir()
	fake.splitHandler = func(_ context.Context, name string, args []string) ([]byte, []byte, int, error) {
		if name == "docker" && len(args) > 0 && args[0] == "info" {
			return []byte(testNativeLinuxDockerInfo), nil, 0, nil
		}
		return []byte("formatted"), []byte(""), 0, nil
	}

	res, err := exec.Run(t.Context(), scratchDir, []string{"gofmt", "-w", "."})
	if err != nil || res.ExitCode != 0 || res.Stdout != "formatted" {
		t.Fatalf("Run = (%+v, %v), want exit 0 formatted", res, err)
	}

	assertDockerAutoFixerFlags(t, findDockerRunArgs(t, fake.Calls()), scratchDir, goModDir, goCacheDir)
	assertDockerAutoFixerNonZeroAndDisallowed(t, fake, exec, scratchDir)
}

func findDockerRunArgs(t *testing.T, calls []recordedDockerCall) []string {
	t.Helper()
	for _, c := range calls {
		if c.Name == "docker" && len(c.Args) > 0 && c.Args[0] == "run" {
			return c.Args
		}
	}
	t.Fatal("expected docker run invocation")
	return nil
}

func assertDockerAutoFixerNonZeroAndDisallowed(t *testing.T, fake *splitFakeDockerRunner, exec *DockerScratchExecutor, scratchDir string) {
	t.Helper()
	fake.splitHandler = func(_ context.Context, _ string, _ []string) ([]byte, []byte, int, error) {
		return nil, []byte("broken.go:3:14: expected ')'"), 2, nil
	}
	synRes, err := exec.Run(t.Context(), scratchDir, []string{"gofmt", "-w", "."})
	if err != nil {
		t.Fatalf("expected nil error on formatter non-zero exit, got %v", err)
	}
	if synRes.ExitCode != 2 || !strings.Contains(synRes.Stderr, "expected ')'") {
		t.Fatalf("unexpected syntax-error result: %+v", synRes)
	}

	_, err = exec.Run(t.Context(), scratchDir, []string{"sh", "-c", "id"})
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy for disallowed binary, got %v", err)
	}
}

func assertDockerAutoFixerFlags(t *testing.T, args []string, scratchDir, goModDir, goCacheDir string) {
	t.Helper()
	absScratch, err := filepath.Abs(filepath.Clean(scratchDir))
	if err != nil {
		t.Fatalf("abs scratch: %v", err)
	}
	for _, required := range []string{"--rm", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges:true"} {
		if !slices.Contains(args, required) {
			t.Fatalf("missing required hardening flag %q in %v", required, args)
		}
	}
	assertFlagPair(t, args, "--network", "none")
	assertFlagPair(t, args, "--user", "1000:1000")
	assertFlagPair(t, args, "--workdir", DefaultWorkspaceMountPath)
	assertContainsFlag(t, args, "--label", "factory.component=autofixer")
	assertContainsFlag(t, args, "--mount", "type=bind,src="+absScratch+",dst="+DefaultWorkspaceMountPath)
	assertContainsFlag(t, args, "--mount", "type=bind,src="+goModDir+",dst="+DefaultGoModCacheMountPath+",readonly")
	assertContainsFlag(t, args, "--mount", "type=bind,src="+goCacheDir+",dst="+DefaultGoCacheMountPath+",readonly")
	assertContainsFlag(t, args, "-e", "GOWORK=off")
	assertContainsFlag(t, args, "-e", "GOTOOLCHAIN=local")
	for _, a := range args {
		if strings.Contains(a, "LLM_PROXY") || strings.Contains(a, "ANTHROPIC_API_KEY") || strings.Contains(a, "FACTORY_RUN_TOKEN") {
			t.Fatalf("auto_fixer container must not receive proxy/credential env %q", a)
		}
	}
	tail := args[len(args)-4:]
	wantTail := []string{testPinnedSandboxImage, "gofmt", "-w", "."}
	if !slices.Equal(tail, wantTail) {
		t.Fatalf("command tail = %v, want %v", tail, wantTail)
	}
}
