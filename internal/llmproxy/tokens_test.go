package llmproxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("rng failure")
}

func TestRunTokenRegistryGenerationBridgeIsolationAndClassifier(t *testing.T) {
	classifier := secretclassifier.New()
	fixedNow := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	reg := NewRunTokenRegistry(RegistryConfig{
		Clock:      core.FixedClock{Time: fixedNow},
		Classifier: classifier,
	})

	writerCred := mustRegisterRun(t, reg, RunSpec{
		RunID:         "org/repo#1:e1:r1:writer:a1",
		RepoFullName:  "org/repo",
		TaskKey:       "org/repo#1",
		Pool:          core.BudgetPoolFactory,
		ReservationID: "res-writer-1",
		ClaimEpoch:    1,
		Provider:      metering.ProviderAnthropic,
		Models:        []string{"anthropic/claude-sonnet-4-6"},
		Bridge:        BridgeWriter,
		MaxCostUSD:    5.00,
	})
	if len(writerCred) < 40 || !strings.HasPrefix(writerCred, runCredentialPrefix) {
		t.Fatalf("unexpected generated credential format/length: len=%d", len(writerCred))
	}

	untrustedCred := mustRegisterRun(t, reg, RunSpec{
		RunID:         "org/repo#pr-7:e1:r1:pr_review:a1",
		RepoFullName:  "org/repo",
		TaskKey:       "org/repo#pr-7",
		Pool:          core.BudgetPoolReviewExternal,
		ReservationID: "res-untrusted-1",
		ClaimEpoch:    1,
		Provider:      metering.ProviderOpenAI,
		Models:        []string{"openai/gpt-5.2"},
		Bridge:        BridgeUntrusted,
	})
	if writerCred == untrustedCred {
		t.Fatal("expected distinct random credentials per run")
	}

	// Secret classifier literal registration scrubs generated credentials.
	redacted := classifier.Redact("leak " + writerCred + " and " + untrustedCred)
	if strings.Contains(redacted, writerCred) || strings.Contains(redacted, untrustedCred) {
		t.Fatalf("expected classifier to redact registered credentials, got %q", redacted)
	}

	assertBridgeIsolationAndAuthErrors(t, reg, writerCred, untrustedCred)
	assertInvalidCredentialsRejected(t, reg, writerCred)
}

func mustRegisterRun(t *testing.T, reg *RunTokenRegistry, spec RunSpec) string {
	t.Helper()
	cred, err := reg.Register(spec)
	if err != nil {
		t.Fatalf("Register %s: %v", spec.RunID, err)
	}
	return cred
}

func assertBridgeIsolationAndAuthErrors(t *testing.T, reg *RunTokenRegistry, writerCred, untrustedCred string) {
	t.Helper()
	meta, err := reg.Authenticate(BridgeWriter, writerCred)
	if err != nil {
		t.Fatalf("Authenticate writer on writer bridge failed: %v", err)
	}
	if meta.RunID != "org/repo#1:e1:r1:writer:a1" || meta.ReservationID != "res-writer-1" || meta.Pool != core.BudgetPoolFactory {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if _, err := reg.Authenticate(BridgeUntrusted, writerCred); !errors.Is(err, ErrBridgeMismatch) || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrBridgeMismatch/ErrUnauthorized for writer cred on untrusted bridge, got %v", err)
	}
	if _, err := reg.Authenticate(BridgeWriter, untrustedCred); !errors.Is(err, ErrBridgeMismatch) || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrBridgeMismatch/ErrUnauthorized for untrusted cred on writer bridge, got %v", err)
	}
	if _, err := reg.Authenticate(BridgeUntrusted, untrustedCred); err != nil {
		t.Fatalf("Authenticate untrusted on untrusted bridge failed: %v", err)
	}
}

func assertInvalidCredentialsRejected(t *testing.T, reg *RunTokenRegistry, writerCred string) {
	t.Helper()
	tampered := writerCred[:len(writerCred)-1] + "X"
	if tampered == writerCred {
		tampered = writerCred[:len(writerCred)-1] + "Y"
	}
	if _, err := reg.Authenticate(BridgeWriter, tampered); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on tampered credential, got %v", err)
	}
	if _, err := reg.Authenticate(BridgeWriter, ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on empty credential, got %v", err)
	}
}

func TestRunTokenRegistryValidationAndErrors(t *testing.T) {
	reg := NewRunTokenRegistry(RegistryConfig{})

	badSpecs := []struct {
		name string
		spec RunSpec
	}{
		{name: "empty run id", spec: RunSpec{Provider: metering.ProviderOpenAI, Bridge: BridgeWriter}},
		{name: "invalid provider", spec: RunSpec{RunID: "r1", Provider: metering.Provider("x"), Bridge: BridgeWriter}},
		{name: "invalid bridge", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: Bridge("other")}},
		{name: "invalid pool", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: BridgeWriter, Pool: core.BudgetPool("bad")}},
		{name: "negative max tokens", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: BridgeWriter, MaxTokens: -1}},
		{name: "negative max cost", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: BridgeWriter, MaxCostUSD: -0.1}},
		{name: "nan task cap", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: BridgeWriter, TaskCapUSD: math.NaN()}},
		{name: "inf preflight", spec: RunSpec{RunID: "r1", Provider: metering.ProviderOpenAI, Bridge: BridgeWriter, PreflightUSD: math.Inf(1)}},
	}

	for _, tc := range badSpecs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := reg.Register(tc.spec); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}

	if _, err := reg.Register(RunSpec{RunID: "dup", Provider: metering.ProviderAnthropic, Bridge: BridgeWriter}); err != nil {
		t.Fatalf("Register dup: %v", err)
	}
	if _, err := reg.Register(RunSpec{RunID: "dup", Provider: metering.ProviderAnthropic, Bridge: BridgeWriter}); !errors.Is(err, ErrRunExists) {
		t.Fatalf("expected ErrRunExists, got %v", err)
	}

	rngReg := NewRunTokenRegistry(RegistryConfig{RandReader: failingReader{}})
	if _, err := rngReg.Register(RunSpec{RunID: "r1", Provider: metering.ProviderAnthropic, Bridge: BridgeWriter}); err == nil {
		t.Fatal("expected error when crypto/rand fails")
	}
}

func TestRunTokenRegistryCancelAndRevocation(t *testing.T) {
	reg := NewRunTokenRegistry(RegistryConfig{})
	cred := mustRegisterRun(t, reg, RunSpec{
		RunID:    "run-cancel-1",
		Provider: metering.ProviderAnthropic,
		Models:   []string{"anthropic/claude-sonnet-4-6"},
		Bridge:   BridgeWriter,
	})

	assertActiveCancelLifecycle(t, reg, "run-cancel-1")
	assertRevokeRunCancelsAndBlocks(t, reg, "run-cancel-1", cred)

	reg.Unregister("run-cancel-1")
	if _, ok := reg.Get("run-cancel-1"); ok {
		t.Fatal("expected unregistered run removed")
	}
}

func assertActiveCancelLifecycle(t *testing.T, reg *RunTokenRegistry, runID string) {
	t.Helper()
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	id1, err := reg.RegisterCancel(runID, cancel1)
	if err != nil {
		t.Fatalf("RegisterCancel 1: %v", err)
	}
	id2, err := reg.RegisterCancel(runID, cancel2)
	if err != nil {
		t.Fatalf("RegisterCancel 2: %v", err)
	}

	meta, ok := reg.Get(runID)
	if !ok || meta.ActiveRequests != 2 {
		t.Fatalf("expected ActiveRequests=2, got ok=%v meta=%+v", ok, meta)
	}

	reg.UnregisterCancel(runID, id1)
	if n := reg.CancelActiveRequests(runID); n != 1 {
		t.Fatalf("CancelActiveRequests = %d, want 1", n)
	}
	if ctx1.Err() != nil {
		t.Fatal("unregistered ctx1 should not have been cancelled")
	}
	if !errors.Is(ctx2.Err(), context.Canceled) {
		t.Fatal("active ctx2 should have been cancelled")
	}
	_ = id2
}

func assertRevokeRunCancelsAndBlocks(t *testing.T, reg *RunTokenRegistry, runID, cred string) {
	t.Helper()
	ctx3, cancel3 := context.WithCancel(context.Background())
	if _, err := reg.RegisterCancel(runID, cancel3); err != nil {
		t.Fatalf("RegisterCancel 3: %v", err)
	}
	if n := reg.RevokeRun(runID, "budget_exhausted"); n != 1 {
		t.Fatalf("RevokeRun = %d, want 1", n)
	}
	if !errors.Is(ctx3.Err(), context.Canceled) {
		t.Fatal("ctx3 should be cancelled on RevokeRun")
	}
	if meta, err := reg.Authenticate(BridgeWriter, cred); !errors.Is(err, ErrRunRevoked) || meta.RevokeReason != "budget_exhausted" {
		t.Fatalf("expected ErrRunRevoked(budget_exhausted), got meta=%+v err=%v", meta, err)
	}

	ctx4, cancel4 := context.WithCancel(context.Background())
	if _, err := reg.RegisterCancel(runID, cancel4); !errors.Is(err, ErrRunRevoked) {
		t.Fatalf("expected ErrRunRevoked on RegisterCancel, got %v", err)
	}
	if !errors.Is(ctx4.Err(), context.Canceled) {
		t.Fatal("ctx4 should be immediately cancelled")
	}
}

func TestRunTokenRegistryConcurrentAccess(t *testing.T) {
	reg := NewRunTokenRegistry(RegistryConfig{})
	const workers = 8
	creds := make([]string, workers)
	for i := range workers {
		runID := fmt.Sprintf("concurrent-run-%d", i)
		creds[i] = mustRegisterRun(t, reg, RunSpec{
			RunID:    runID,
			Provider: metering.ProviderOpenAI,
			Models:   []string{"openai/gpt-5.2"},
			Bridge:   BridgeWriter,
		})
	}

	var cancelled atomic.Int64
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runConcurrentTokenWorker(t, reg, fmt.Sprintf("concurrent-run-%d", idx), creds[idx], &cancelled)
		}(i)
	}
	wg.Wait()

	assertConcurrentRunTotals(t, reg, workers, &cancelled)
}

func runConcurrentTokenWorker(t *testing.T, reg *RunTokenRegistry, runID, cred string, cancelled *atomic.Int64) {
	t.Helper()
	for step := range 30 {
		if _, err := reg.Authenticate(BridgeWriter, cred); err != nil {
			t.Errorf("Authenticate %s step %d: %v", runID, step, err)
		}
		_, cancel := context.WithCancel(context.Background())
		cid, err := reg.RegisterCancel(runID, func() {
			cancelled.Add(1)
			cancel()
		})
		if err != nil {
			t.Errorf("RegisterCancel %s: %v", runID, err)
			continue
		}
		_ = reg.RecordUsage(runID, UsageRecord{
			RequestID: fmt.Sprintf("%s-%d", runID, step),
			Model:     "openai/gpt-5.2",
			Provider:  metering.ProviderOpenAI,
			Usage:     core.LLMUsage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.001},
		})
		_, _ = reg.Get(runID)
		if step%5 == 0 {
			reg.CancelActiveRequests(runID)
		} else {
			reg.UnregisterCancel(runID, cid)
			cancel()
		}
	}
}

func assertConcurrentRunTotals(t *testing.T, reg *RunTokenRegistry, workers int, cancelled *atomic.Int64) {
	t.Helper()
	for i := range workers {
		runID := fmt.Sprintf("concurrent-run-%d", i)
		meta, ok := reg.Get(runID)
		gotIn := meta.TotalUsage.InputTokens
		if !ok || len(meta.UsageRecords) != 30 || gotIn != 300 {
			t.Fatalf("unexpected concurrent run summary for %s: ok=%v records=%d total=%+v", runID, ok, len(meta.UsageRecords), meta.TotalUsage)
		}
	}
	if cancelled.Load() <= 0 {
		t.Fatal("expected at least one CancelActiveRequests cancellation")
	}
}
