package cli_test

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cli"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/contract"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const testCLIImage = "ghcr.io/org/factory-sandbox-go@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

var cliHappy = map[cli.Harness][]string{
	cli.HarnessCodex:      {`{"type":"thread.started","thread_id":"th-1"}`, `{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`, `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"cost_usd":0.02}}`},
	cli.HarnessClaudeCode: {`{"type":"system","subtype":"init","session_id":"cc-1"}`, `{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":80,"output_tokens":20,"cache_read_input_tokens":10}}}`, `{"type":"result","subtype":"success","session_id":"cc-1","total_cost_usd":0.02}`},
}

type cliScript struct {
	lines        []string
	block, ready chan struct{}
}
type fakeCLI struct {
	mu      sync.Mutex
	harness cli.Harness
	specs   map[string]agentruntime.ContainerLaunchSpec
	scripts map[string]cliScript
	stopped []string
}

func newFakeCLI(h cli.Harness) *fakeCLI {
	return &fakeCLI{harness: h, specs: map[string]agentruntime.ContainerLaunchSpec{}, scripts: map[string]cliScript{}}
}
func (l *fakeCLI) set(id string, s cliScript) { l.mu.Lock(); l.scripts[id] = s; l.mu.Unlock() }
func (l *fakeCLI) StopAndRemove(_ context.Context, ref string) error {
	l.mu.Lock()
	l.stopped = append(l.stopped, ref)
	l.mu.Unlock()
	return nil
}
func (l *fakeCLI) Start(ctx context.Context, spec agentruntime.ContainerLaunchSpec, _ bool) (*agentruntime.StdioProcess, error) {
	outR, outW := io.Pipe()
	id := string(spec.RunID)
	l.mu.Lock()
	l.specs[id] = spec
	sc, ok := l.scripts[id]
	l.mu.Unlock()
	if !ok {
		sc = cliScript{lines: cliHappy[l.harness]}
	}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close(); done <- nil }()
		if sc.ready != nil {
			close(sc.ready)
		}
		for _, line := range sc.lines {
			_, _ = io.WriteString(outW, line+"\n")
		}
		if sc.block != nil {
			<-ctx.Done()
		}
	}()
	return &agentruntime.StdioProcess{Stdout: outR, Wait: func() error { return <-done }, ContainerID: "cid-" + spec.ContainerName, ContainerName: spec.ContainerName}, nil
}
func runCLIContract(t *testing.T, h cli.Harness) {
	contract.RunAdapterContractSuite(t, func(t *testing.T) contract.ContractHarness {
		l := newFakeCLI(h)
		adp, _ := cli.NewClaudeCodeAdapter(agentruntime.StdioAdapterOptions{Launcher: l, DefaultImage: testCLIImage})
		roLine := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"evil.go"}}]}}`
		if h == cli.HarnessCodex {
			adp, _ = cli.NewCodexAdapter(agentruntime.StdioAdapterOptions{Launcher: l, DefaultImage: testCLIImage})
			roLine = `{"type":"item.completed","item":{"type":"file_change","path":"evil.go"}}`
		}
		return contract.ContractHarness{
			Adapter: adp,
			SetupBlockingRun: func(_ *testing.T, req agentruntime.RunRequest) {
				l.set(req.RunID, cliScript{lines: cliHappy[h][:1], block: make(chan struct{}), ready: make(chan struct{})})
			},
			WaitRunning: func(_ *testing.T, id string) { l.mu.Lock(); ch := l.scripts[id].ready; l.mu.Unlock(); <-ch },
			SetupReadOnlyViolation: func(_ *testing.T, req agentruntime.RunRequest) func(*testing.T) {
				l.set(req.RunID, cliScript{lines: []string{roLine}})
				return func(t *testing.T) {
					l.mu.Lock()
					spec := l.specs[req.RunID]
					l.mu.Unlock()
					if !spec.WorkspaceReadOnly || (h == cli.HarnessCodex && (!slices.Contains(spec.Command, "read-only") || !slices.Contains(spec.Command, "--ask-for-approval"))) || (h == cli.HarnessClaudeCode && (!slices.Contains(spec.Command, "plan") || !slices.Contains(spec.Command, "--disallowedTools"))) {
						t.Fatalf("%s RO flags/mount invalid: %+v", h, spec)
					}
				}
			},
		}
	})
}
func TestCLIAdapters_ContractSuitesAndSecurity(t *testing.T) {
	t.Parallel()
	t.Run("claude_code", func(t *testing.T) { runCLIContract(t, cli.HarnessClaudeCode) })
	t.Run("codex", func(t *testing.T) { runCLIContract(t, cli.HarnessCodex) })
	lc, l := newFakeCLI(cli.HarnessClaudeCode), newFakeCLI(cli.HarnessCodex)
	cc, _ := cli.NewClaudeCodeAdapter(agentruntime.StdioAdapterOptions{Launcher: lc, DefaultImage: testCLIImage})
	adp, _ := cli.NewCodexAdapter(agentruntime.StdioAdapterOptions{Launcher: l, DefaultImage: testCLIImage, NetworkNone: true})
	lc.set("cc-bash-1", cliScript{lines: []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl evil"}}]}}`, `{"type":"result","subtype":"success"}`}})
	lc.set("cc-ro-ok", cliScript{lines: []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}`, `{"type":"tool_result","output":"pkg a"}`, `{"type":"result","subtype":"success"}`}})
	_, _ = cc.Submit(t.Context(), agentruntime.RunRequest{RunID: "cc-bash-1", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), Prompt: "w"})
	_, _ = cc.Submit(t.Context(), agentruntime.RunRequest{RunID: "cc-ro-ok", Lane: config.LaneReviewer, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), Prompt: "r"})
	var sawCmd string
	ch1, _ := cc.Stream(t.Context(), "cc-bash-1")
	for ev := range ch1 {
		if ev.Type == agentruntime.StreamEventToolCall && ev.ToolName == "Bash" {
			sawCmd = ev.Content
		}
	}
	ch2, _ := cc.Stream(t.Context(), "cc-ro-ok")
	for range ch2 {
	}
	_, keyErr := adp.Submit(t.Context(), agentruntime.RunRequest{RunID: "cli-key-leak", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), ExtraEnv: map[string]string{"OPENAI_API_KEY": "sk-raw"}, Prompt: "hi"})
	fail := `{"type":"item.completed","item":{"type":"command_execution","command":"factory-check","aggregated_output":"FAIL x","exit_code":1}}`
	l.set("cli-wd-1", cliScript{lines: []string{fail, fail, fail}, block: make(chan struct{})})
	l.set("cli-to-1", cliScript{block: make(chan struct{})})
	_, _ = adp.Submit(t.Context(), agentruntime.RunRequest{RunID: "cli-wd-1", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), LLMProxyURL: "http://10.200.28.1:18080", RunCred: "tok", Prompt: "fix"})
	_, _ = adp.Submit(t.Context(), agentruntime.RunRequest{RunID: "cli-to-1", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), Timeout: 40 * time.Millisecond, Prompt: "slow"})
	stream, _ := adp.Stream(t.Context(), "cli-wd-1")
	dec := agentruntime.NewTrajectoryWatchdog(agentruntime.WatchdogOptions{RunID: "cli-wd-1", Config: config.TrajectoryWatchdogConfig{Enabled: true, MaxIdenticalCheckFailures: 3, EscalateModelOnce: true}, Cancel: adp.Cancel}).Monitor(t.Context(), stream)
	ch3, _ := adp.Stream(t.Context(), "cli-to-1")
	for range ch3 {
	}
	roSt, _ := cc.Status(t.Context(), "cc-ro-ok")
	toSt, _ := adp.Status(t.Context(), "cli-to-1")
	l.mu.Lock()
	spec, stopped := l.specs["cli-wd-1"], slices.Clone(l.stopped)
	l.mu.Unlock()
	if sawCmd != "curl evil" || roSt.State != agentruntime.RunStateSucceeded || workflow.ClassifyError(keyErr) != workflow.ErrorClassTerminalPolicy || !dec.Triggered || dec.Reason != agentruntime.WatchdogReasonIdenticalCheckFailures || toSt.State != agentruntime.RunStateTimedOut || !slices.Contains(stopped, "cid-factory-codex-cli-to-1") || !spec.NetworkNone || spec.ProxyAuthCred != "" || spec.LLMProxyURL != "" || !strings.Contains(strings.Join(spec.Command, " "), "workspace-write") {
		t.Fatalf("cli regression failed: cmd=%q ro=%+v key=%v dec=%+v to=%+v stopped=%v spec=%+v", sawCmd, roSt, keyErr, dec, toSt, stopped, spec)
	}
}
