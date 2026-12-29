package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/acp"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/contract"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const testImage = "ghcr.io/org/factory-sandbox-go@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type acpBeh struct {
	block, ready chan struct{}
	roKind       string
	checks       int
}
type fakeACP struct {
	mu      sync.Mutex
	specs   map[string]agentruntime.ContainerLaunchSpec
	inter   map[string]bool
	behs    map[string]*acpBeh
	granted map[string]bool
	loaded  []string
}
type stubUsage struct{ rep agentruntime.UsageReport }

func (s stubUsage) GetRunUsage(_ context.Context, _ string) (agentruntime.UsageReport, bool, error) {
	return s.rep, true, nil
}
func (l *fakeACP) set(id string, b *acpBeh)                        { l.mu.Lock(); l.behs[id] = b; l.mu.Unlock() }
func (l *fakeACP) StopAndRemove(_ context.Context, _ string) error { return nil }
func (l *fakeACP) Start(ctx context.Context, spec agentruntime.ContainerLaunchSpec, interactive bool) (*agentruntime.StdioProcess, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	id := string(spec.RunID)
	l.mu.Lock()
	l.specs[id], l.inter[id] = spec, interactive
	beh := l.behs[id]
	l.mu.Unlock()
	if beh == nil {
		beh = &acpBeh{}
	}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close(); _ = inR.Close(); done <- nil }()
		sc, say := bufio.NewScanner(inR), func(s string) { _, _ = io.WriteString(outW, s+"\n") }
		for sc.Scan() {
			var m struct {
				ID     json.RawMessage
				Method string
				Params struct{ SessionID string }
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			switch m.Method {
			case "initialize":
				say(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}`, m.ID))
			case "session/load":
				l.mu.Lock()
				l.loaded = append(l.loaded, m.Params.SessionID)
				l.mu.Unlock()
				say(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q}}`, m.ID, m.Params.SessionID))
			case "session/new":
				say(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp-sess-%s"}}`, m.ID, id))
			case "session/prompt":
				if beh.ready != nil {
					close(beh.ready)
				}
				if beh.roKind != "" {
					say(fmt.Sprintf(`{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"toolCall":{"kind":%q},"options":[{"optionId":"reject_once","kind":"reject_once"}]}}`, beh.roKind))
					if sc.Scan() {
						var rep struct{ Result struct{ Granted bool } }
						_ = json.Unmarshal(sc.Bytes(), &rep)
						l.mu.Lock()
						l.granted[id] = rep.Result.Granted
						l.mu.Unlock()
					}
					return
				}
				for range beh.checks {
					say(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","tool":"bash","command":"factory-check","output":"FAIL","exitCode":1}}}`)
				}
				if beh.block != nil {
					<-ctx.Done()
					return
				}
				say(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"ok"}}}}`)
				say(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":40,"outputTokens":12,"costUsd":0.01}}}`, m.ID))
			}
		}
	}()
	return &agentruntime.StdioProcess{Stdin: inW, Stdout: outR, Wait: func() error { return <-done }, ContainerID: "cid-" + spec.ContainerName, ContainerName: spec.ContainerName}, nil
}

func TestAcpAdapter_ContractAndPolicies(t *testing.T) {
	t.Parallel()
	newL := func() *fakeACP {
		return &fakeACP{specs: map[string]agentruntime.ContainerLaunchSpec{}, inter: map[string]bool{}, behs: map[string]*acpBeh{}, granted: map[string]bool{}}
	}
	contract.RunAdapterContractSuite(t, func(t *testing.T) contract.ContractHarness {
		l := newL()
		adp, _ := acp.NewAdapter(agentruntime.StdioAdapterOptions{Launcher: l, DefaultImage: testImage})
		return contract.ContractHarness{
			Adapter: adp,
			SetupBlockingRun: func(_ *testing.T, r agentruntime.RunRequest) {
				l.set(r.RunID, &acpBeh{block: make(chan struct{}), ready: make(chan struct{})})
			},
			WaitRunning: func(_ *testing.T, id string) { l.mu.Lock(); ch := l.behs[id].ready; l.mu.Unlock(); <-ch },
			SetupReadOnlyViolation: func(_ *testing.T, r agentruntime.RunRequest) func(*testing.T) {
				l.set(r.RunID, &acpBeh{roKind: "edit"})
				return func(t *testing.T) {
					l.mu.Lock()
					defer l.mu.Unlock()
					if !l.specs[r.RunID].WorkspaceReadOnly || !l.inter[r.RunID] || l.granted[r.RunID] {
						t.Fatalf("expected RO+interactive+denied")
					}
				}
			},
		}
	})
	l := newL()
	adp, _ := acp.NewAdapter(agentruntime.StdioAdapterOptions{Launcher: l, UsageReader: stubUsage{agentruntime.UsageReport{Usage: core.LLMUsage{InputTokens: 99, OutputTokens: 11, CostUSD: 0.25}}}, DefaultImage: testImage})
	for _, kind := range []string{"delete", "move", "execute"} {
		id := "acp-ro-" + kind
		l.set(id, &acpBeh{roKind: kind})
		_, _ = adp.Submit(t.Context(), agentruntime.RunRequest{RunID: id, Lane: config.LaneReviewer, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), Prompt: "r"})
		ch, _ := adp.Stream(t.Context(), id)
		for range ch {
		}
		if st, _ := adp.Status(t.Context(), id); st.State != agentruntime.RunStateFailed || !strings.Contains(st.Error, "readonly_policy_violation") {
			t.Fatalf("%s: %+v", kind, st)
		}
	}
	sessDir := t.TempDir()
	l.set("acp-wd-1", &acpBeh{checks: 3, block: make(chan struct{})})
	_, _ = adp.Submit(t.Context(), agentruntime.RunRequest{RunID: "acp-wd-1", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), SessionDir: sessDir, Prompt: "f"})
	stream, _ := adp.Stream(t.Context(), "acp-wd-1")
	dec := agentruntime.NewTrajectoryWatchdog(agentruntime.WatchdogOptions{RunID: "acp-wd-1", Config: config.TrajectoryWatchdogConfig{Enabled: true, MaxIdenticalCheckFailures: 3, EscalateModelOnce: true}, Cancel: adp.Cancel}).Monitor(t.Context(), stream)
	_, _ = adp.Submit(t.Context(), agentruntime.RunRequest{RunID: "acp-res-2", Lane: config.LaneWriter, Scope: agentruntime.RunScopeWriter, WorkspaceDir: t.TempDir(), SessionDir: sessDir, ResumeSession: true, Prompt: "r"})
	s2, _ := adp.Stream(t.Context(), "acp-res-2")
	for range s2 {
	}
	if u, err := adp.GetUsage(t.Context(), "acp-res-2"); !dec.Triggered || dec.Reason != agentruntime.WatchdogReasonIdenticalCheckFailures || err != nil || !u.Authoritative || u.TotalTokens != 110 || len(l.loaded) != 1 || l.loaded[0] != "acp-sess-acp-wd-1" {
		t.Fatalf("watchdog/resume/usage=(%+v,%+v,%v,loaded=%v)", dec, u, err, l.loaded)
	}
}
