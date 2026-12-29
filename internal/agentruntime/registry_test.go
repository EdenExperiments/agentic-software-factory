package agentruntime_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type stubDockerCmdRunner struct{}

func (stubDockerCmdRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "info" {
		return []byte(`{"OSType":"linux","OperatingSystem":"Ubuntu 24.04","Driver":"overlay2"}`), nil
	}
	return nil, nil
}

func TestAdapterRegistry_AndDockerStdioLauncher(t *testing.T) {
	t.Parallel()
	oc := agentfake.NewFakeAgentAdapter(agentfake.Config{})
	for _, bad := range []map[config.AdapterType]agentruntime.AgentExecutionPort{nil, {config.AdapterLLMDirect: oc}, {config.AdapterACP: nil}} {
		if _, err := agentruntime.NewAdapterRegistry(bad); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
	in := map[config.AdapterType]agentruntime.AgentExecutionPort{config.AdapterOpenCode: oc}
	reg, err := agentruntime.NewAdapterRegistry(in)
	delete(in, config.AdapterOpenCode)
	_, _, err2 := reg.ResolveForLane(config.ExecutionConfig{DefaultAdapter: config.AdapterOpenCode}, config.LaneIntake)
	_, _, unregErr := reg.ResolveForLane(config.ExecutionConfig{DefaultAdapter: config.AdapterCodex}, config.LaneRebase)
	if err != nil || err2 != nil || !errors.Is(unregErr, agentruntime.ErrAdapterNotRegistered) || workflow.ClassifyError(unregErr) != workflow.ErrorClassTerminalPolicy || !errors.Is(reg.CancelRun(t.Context(), "missing"), agentruntime.ErrRunNotFound) {
		t.Fatalf("registry checks failed: %v / %v / %v", err, err2, unregErr)
	}
	runner, _ := agentruntime.NewDockerRunner(stubDockerCmdRunner{}, agentruntime.DockerRunnerConfig{DefaultUser: "1000:1000"})
	launcher, _ := agentruntime.NewDockerStdioLauncher(runner)
	img, ws := "ghcr.io/org/factory-sandbox-go@sha256:"+strings.Repeat("a", 64), t.TempDir()
	args, _, err1 := launcher.BuildArgs(t.Context(), agentruntime.ContainerLaunchSpec{RunID: "acp-ro-1", Scope: agentruntime.RunScopeWriter, Image: img, WorkspaceDir: ws, WorkspaceReadOnly: true, ProxyAuthCred: "tok", Command: []string{"opencode", "acp"}}, true)
	argsNet, _, err2 := launcher.BuildArgs(t.Context(), agentruntime.ContainerLaunchSpec{RunID: "cli-net-1", Scope: agentruntime.RunScopeWriter, Image: img, WorkspaceDir: ws, NetworkNone: true, Command: []string{"codex", "exec"}}, false)
	scBig, scSmall := agentruntime.NewNDJSONScanner(strings.NewReader(strings.Repeat("x", 128<<10)+"\n"), 0), agentruntime.NewNDJSONScanner(strings.NewReader("0123456789\n"), 5)
	if err1 != nil || !slices.Contains(args, "--pull=never") || !slices.Contains(args, "-i") || slices.Contains(args, "-t") || !slices.Contains(args, "type=bind,src="+ws+",dst=/workspace,readonly") || err2 != nil || slices.Contains(argsNet, "-i") || !slices.Contains(argsNet, "none") || workflow.ClassifyError(agentruntime.ValidateExtraEnvNoSecrets(map[string]string{"ANTHROPIC_API_KEY": "sk-raw"})) != workflow.ErrorClassTerminalPolicy || !scBig.Scan() || len(scBig.Bytes()) != 128<<10 || scBig.Err() != nil || scSmall.Scan() || scSmall.Err() == nil {
		t.Fatalf("stdio/scanner checks failed: (%v,%v) (%v,%v)", err1, args, err2, argsNet)
	}
}
