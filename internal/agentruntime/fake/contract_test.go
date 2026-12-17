package fake_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/contract"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
)

func TestFakeAgentAdapter_ContractSuite(t *testing.T) {
	t.Parallel()

	contract.RunAdapterContractSuite(t, newFakeContractHarness)
}

func newFakeContractHarness(t *testing.T) contract.ContractHarness {
	t.Helper()
	adapter := fake.NewFakeAgentAdapter(fake.Config{})
	blockChans := make(map[string]chan struct{})
	startedChans := make(map[string]chan struct{})

	return contract.ContractHarness{
		Adapter: adapter,
		SetupBlockingRun: func(_ *testing.T, req agentruntime.RunRequest) {
			blockCh := make(chan struct{})
			startedCh := make(chan struct{})
			blockChans[req.RunID] = blockCh
			startedChans[req.RunID] = startedCh
			adapter.SetScriptForRunID(req.RunID, fake.ScriptedRun{
				StartedCh:  startedCh,
				BlockCh:    blockCh,
				FinalState: agentruntime.RunStateSucceeded,
			})
		},
		WaitRunning: func(t *testing.T, runID string) {
			t.Helper()
			ch := startedChans[runID]
			if ch == nil {
				return
			}
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for fake run %s to start", runID)
			}
		},
		SetupReadOnlyViolation: func(_ *testing.T, req agentruntime.RunRequest) func(*testing.T) {
			adapter.SetScriptForRunID(req.RunID, fake.ScriptedRun{
				Files: map[string]string{"forbidden.txt": "must not be written"},
			})
			return func(t *testing.T) {
				t.Helper()
				if _, err := os.Stat(filepath.Join(req.WorkspaceDir, "forbidden.txt")); !os.IsNotExist(err) {
					t.Fatalf("expected forbidden.txt not created under RO enforcement, stat err=%v", err)
				}
			}
		},
		VerifyReattach: func(t *testing.T, handle agentruntime.RunHandle) {
			t.Helper()
			if err := adapter.Reattach(t.Context(), handle); err != nil {
				t.Fatalf("FakeAgentAdapter.Reattach: %v", err)
			}
			if got := adapter.ReattachCount(handle.RunID); got != 1 {
				t.Fatalf("ReattachCount = %d, want 1", got)
			}
			if blockCh := blockChans[handle.RunID]; blockCh != nil {
				close(blockCh)
			}
		},
	}
}
