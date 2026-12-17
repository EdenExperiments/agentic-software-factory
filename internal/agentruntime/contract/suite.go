// Package contract defines the reusable AgentExecutionPort contract test suite
// executed against OpenCodeAdapter, FakeAgentAdapter, and future runtime adapters.
package contract

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const contractTimeout = 10 * time.Second

// ContractHarness supplies an AgentExecutionPort under test and optional
// adapter-specific hooks for blocking cancel, read-only violation injection,
// and crash-recovery reattach verification.
type ContractHarness struct {
	Adapter                agentruntime.AgentExecutionPort
	BaseRequest            func(t *testing.T, runID string, scope agentruntime.CanonicalRunScope) agentruntime.RunRequest
	SetupBlockingRun       func(t *testing.T, req agentruntime.RunRequest)
	WaitRunning            func(t *testing.T, runID string)
	SetupReadOnlyViolation func(t *testing.T, req agentruntime.RunRequest) (verifyRO func(t *testing.T))
	VerifyReattach         func(t *testing.T, handle agentruntime.RunHandle)
}

// RunAdapterContractSuite executes all 7 canonical AgentExecutionPort contract
// invariants against the adapter constructed by newHarness.
func RunAdapterContractSuite(t *testing.T, newHarness func(t *testing.T) ContractHarness) {
	t.Helper()
	if newHarness == nil {
		t.Fatal("contract suite requires non-nil newHarness")
	}

	t.Run("1_capabilities_invariants", func(t *testing.T) {
		runCapabilitiesInvariant(t, newHarness(t))
	})
	t.Run("2_submit_validation", func(t *testing.T) {
		runSubmitValidationInvariant(t, newHarness(t))
	})
	t.Run("3_happy_path_stream_status_usage_models", func(t *testing.T) {
		runHappyPathInvariant(t, newHarness(t))
	})
	t.Run("4_cancel_mid_run", func(t *testing.T) {
		runCancelMidRunInvariant(t, newHarness(t))
	})
	t.Run("5_unknown_run_id", func(t *testing.T) {
		runUnknownRunIDInvariant(t, newHarness(t))
	})
	t.Run("6_readonly_and_untrusted_policy", func(t *testing.T) {
		runReadOnlyPolicyInvariant(t, newHarness(t))
	})
	t.Run("7_reattach_flow", func(t *testing.T) {
		runReattachInvariant(t, newHarness(t))
	})
}

func defaultBaseRequest(t *testing.T, runID string, scope agentruntime.CanonicalRunScope) agentruntime.RunRequest {
	t.Helper()
	return agentruntime.RunRequest{
		RunID:        runID,
		RepoFullName: "org/repo",
		Lane:         config.LaneWriter,
		Scope:        scope,
		Model:        "anthropic/claude-sonnet-4-6",
		WorkspaceDir: t.TempDir(),
		OutputDir:    t.TempDir(),
		Prompt:       "implement task",
		Timeout:      contractTimeout,
	}
}

func makeContractRequest(t *testing.T, h ContractHarness, runID string, scope agentruntime.CanonicalRunScope) agentruntime.RunRequest {
	t.Helper()
	if h.BaseRequest != nil {
		return h.BaseRequest(t, runID, scope)
	}
	return defaultBaseRequest(t, runID, scope)
}

func runCapabilitiesInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	if h.Adapter == nil {
		t.Fatal("ContractHarness.Adapter must not be nil")
	}
	caps1 := h.Adapter.Capabilities()
	caps2 := h.Adapter.Capabilities()
	if caps1 != caps2 {
		t.Fatalf("Capabilities() must be deterministic: %+v vs %+v", caps1, caps2)
	}
	if !caps1.SupportsStreaming {
		t.Fatalf("expected SupportsStreaming=true on AgentExecutionPort, got %+v", caps1)
	}
}

func runSubmitValidationInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	invalidCases := []struct {
		name   string
		mutate func(*agentruntime.RunRequest)
		isErr  error
	}{
		{
			name:   "empty_run_id",
			mutate: func(r *agentruntime.RunRequest) { r.RunID = "" },
			isErr:  agentruntime.ErrInvalidRunID,
		},
		{
			name:   "slash_run_id",
			mutate: func(r *agentruntime.RunRequest) { r.RunID = "org/repo#1" },
			isErr:  agentruntime.ErrInvalidRunID,
		},
		{
			name:   "invalid_scope",
			mutate: func(r *agentruntime.RunRequest) { r.Scope = agentruntime.CanonicalRunScope("bogus") },
			isErr:  agentruntime.ErrInvalidRunScope,
		},
		{
			name:   "empty_workspace_dir",
			mutate: func(r *agentruntime.RunRequest) { r.WorkspaceDir = " " },
		},
	}

	for _, tc := range invalidCases {
		req := makeContractRequest(t, h, "contract-val-1", agentruntime.RunScopeWriter)
		tc.mutate(&req)
		_, err := h.Adapter.Submit(ctx, req)
		if err == nil {
			t.Fatalf("%s: expected Submit validation error, got nil", tc.name)
		}
		if tc.isErr != nil && !errors.Is(err, tc.isErr) {
			t.Fatalf("%s: expected %v, got %v", tc.name, tc.isErr, err)
		}
	}

	untrustedReg := makeContractRequest(t, h, "contract-val-regproxy", agentruntime.RunScopeUntrusted)
	untrustedReg.RegProxyURL = agentruntime.DefaultWriterRegProxyURL
	_, err := h.Adapter.Submit(ctx, untrustedReg)
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy for untrusted RegProxyURL, got %v", err)
	}
}

func runHappyPathInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	req := makeContractRequest(t, h, "contract-happy-1", agentruntime.RunScopeWriter)
	handle, err := h.Adapter.Submit(ctx, req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if handle.RunID != req.RunID || handle.Scope != req.Scope || handle.StartedAt.IsZero() {
		t.Fatalf("unexpected RunHandle: %+v", handle)
	}

	stream, err := h.Adapter.Stream(ctx, req.RunID)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	events := drainStreamEvents(ctx, t, stream)
	if len(events) == 0 || events[len(events)-1].Type != agentruntime.StreamEventCompleted {
		t.Fatalf("expected stream ending in completed event, got %+v", events)
	}

	assertHappyStatusUsageAndModels(ctx, t, h.Adapter, req.RunID)
}

func assertHappyStatusUsageAndModels(ctx context.Context, t *testing.T, adapter agentruntime.AgentExecutionPort, runID string) {
	t.Helper()
	st, err := adapter.Status(ctx, runID)
	if err != nil || st.State != agentruntime.RunStateSucceeded || st.RunID != runID {
		t.Fatalf("Status = (%+v, %v), want RunStateSucceeded", st, err)
	}
	usage, err := adapter.GetUsage(ctx, runID)
	if err != nil || usage.RunID != runID || usage.TotalTokens < 0 {
		t.Fatalf("GetUsage = (%+v, %v)", usage, err)
	}
	models, err := adapter.ListModels(ctx)
	if err != nil || len(models) == 0 || models[0].ID == "" {
		t.Fatalf("ListModels = (%+v, %v), want non-empty models", models, err)
	}
}

func runCancelMidRunInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	req := makeContractRequest(t, h, "contract-cancel-1", agentruntime.RunScopeWriter)
	if h.SetupBlockingRun != nil {
		h.SetupBlockingRun(t, req)
	}

	if _, err := h.Adapter.Submit(ctx, req); err != nil {
		t.Fatalf("Submit blocking run: %v", err)
	}
	stream, err := h.Adapter.Stream(ctx, req.RunID)
	if err != nil {
		t.Fatalf("Stream blocking run: %v", err)
	}
	if h.WaitRunning != nil {
		h.WaitRunning(t, req.RunID)
	}

	if err := h.Adapter.Cancel(ctx, req.RunID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	st, err := h.Adapter.Status(ctx, req.RunID)
	if err != nil || st.State != agentruntime.RunStateCancelled {
		t.Fatalf("Status after Cancel = (%+v, %v), want RunStateCancelled", st, err)
	}
	_ = drainStreamEvents(ctx, t, stream)
}

func runUnknownRunIDInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()
	const missing = "contract-unknown-run"

	if _, err := h.Adapter.Stream(ctx, missing); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Stream(unknown) err = %v, want ErrRunNotFound", err)
	}
	if _, err := h.Adapter.Status(ctx, missing); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Status(unknown) err = %v, want ErrRunNotFound", err)
	}
	if err := h.Adapter.Cancel(ctx, missing); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("Cancel(unknown) err = %v, want ErrRunNotFound", err)
	}
	if _, err := h.Adapter.GetUsage(ctx, missing); !errors.Is(err, agentruntime.ErrRunNotFound) {
		t.Fatalf("GetUsage(unknown) err = %v, want ErrRunNotFound", err)
	}
}

func runReadOnlyPolicyInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	if !h.Adapter.Capabilities().SupportsROPolicy {
		return
	}

	assertROEnforcedForRequest(t, h, "contract-ro-flag-1", agentruntime.RunScopeWriter, true)
	assertROEnforcedForRequest(t, h, "contract-ro-untrusted-1", agentruntime.RunScopeUntrusted, false)
}

func assertROEnforcedForRequest(
	t *testing.T,
	h ContractHarness,
	runID string,
	scope agentruntime.CanonicalRunScope,
	readOnly bool,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	req := makeContractRequest(t, h, runID, scope)
	req.ReadOnly = readOnly
	var verifyRO func(*testing.T)
	if h.SetupReadOnlyViolation != nil {
		verifyRO = h.SetupReadOnlyViolation(t, req)
	}

	_, submitErr := h.Adapter.Submit(ctx, req)
	if submitErr != nil {
		if workflow.ClassifyError(submitErr) != workflow.ErrorClassTerminalPolicy {
			t.Fatalf("%s: expected terminal_policy Submit error, got %v", runID, submitErr)
		}
		if verifyRO != nil {
			verifyRO(t)
		}
		return
	}

	stream, err := h.Adapter.Stream(ctx, runID)
	if err != nil {
		t.Fatalf("Stream(%s): %v", runID, err)
	}
	_ = drainStreamEvents(ctx, t, stream)
	st, err := h.Adapter.Status(ctx, runID)
	if err != nil || st.State != agentruntime.RunStateFailed {
		t.Fatalf("%s: expected RunStateFailed on RO policy violation, got (%+v, %v)", runID, st, err)
	}
	if verifyRO != nil {
		verifyRO(t)
	}
}

func runReattachInvariant(t *testing.T, h ContractHarness) {
	t.Helper()
	if !h.Adapter.Capabilities().SupportsReattach {
		return
	}
	if h.VerifyReattach == nil {
		t.Fatal("SupportsReattach=true requires ContractHarness.VerifyReattach")
	}

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()
	req := makeContractRequest(t, h, "contract-reattach-1", agentruntime.RunScopeWriter)
	if h.SetupBlockingRun != nil {
		h.SetupBlockingRun(t, req)
	}
	handle, err := h.Adapter.Submit(ctx, req)
	if err != nil {
		t.Fatalf("Submit for reattach: %v", err)
	}
	if h.WaitRunning != nil {
		h.WaitRunning(t, req.RunID)
	}
	h.VerifyReattach(t, handle)
	_ = h.Adapter.Cancel(ctx, req.RunID)
}

func drainStreamEvents(ctx context.Context, t *testing.T, stream <-chan agentruntime.StreamEvent) []agentruntime.StreamEvent {
	t.Helper()
	var events []agentruntime.StreamEvent
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out draining stream: %v (received %d events)", ctx.Err(), len(events))
		case ev, ok := <-stream:
			if !ok {
				return events
			}
			events = append(events, ev)
		}
	}
}
