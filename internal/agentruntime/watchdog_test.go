package agentruntime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestTrajectoryWatchdog_DisabledDrainsWithoutTripping(t *testing.T) {
	t.Parallel()

	var cancelled atomic.Int32
	wd := NewTrajectoryWatchdog(WatchdogOptions{
		RunID: "run-disabled-1",
		Config: config.TrajectoryWatchdogConfig{
			Enabled: false,
		},
		MaxTokensPerRun: 1000,
		MaxCostUSD:      1.0,
		Cancel: func(_ context.Context, _ string) error {
			cancelled.Add(1)
			return nil
		},
	})

	ch := make(chan StreamEvent, 16)
	for i := 0; i < 5; i++ {
		ch <- StreamEvent{
			Type:          StreamEventCheckResult,
			RunID:         "run-disabled-1",
			CheckExitCode: 1,
			CheckHash:     "same-hash",
		}
		ch <- StreamEvent{
			Type:  StreamEventUsage,
			RunID: "run-disabled-1",
			Usage: &UsageReport{
				Usage: core.LLMUsage{InputTokens: 500, CostUSD: 0.50},
			},
		}
	}
	close(ch)

	dec := wd.Monitor(t.Context(), ch)
	if dec.Triggered || dec.Action != WatchdogActionNone || cancelled.Load() != 0 {
		t.Fatalf("expected disabled watchdog not to trip, got %+v (cancelled=%d)", dec, cancelled.Load())
	}
}

func TestTrajectoryWatchdog_IdenticalCheckFailures(t *testing.T) {
	t.Parallel()

	var cancelCalls atomic.Int32
	var cancelledRun atomic.Value
	wd := NewTrajectoryWatchdog(WatchdogOptions{
		RunID: "run-check-loop",
		Config: config.TrajectoryWatchdogConfig{
			Enabled:                   true,
			MaxIdenticalCheckFailures: 3,
			EscalateModelOnce:         true,
		},
		CurrentTier: "standard",
		Cancel: func(_ context.Context, runID string) error {
			cancelCalls.Add(1)
			cancelledRun.Store(runID)
			return nil
		},
	})

	ch := make(chan StreamEvent, 16)
	// Empty hash and passing check do not accumulate failures; passing check resets prior streak.
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: ""}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 0, CheckHash: "hash-pass"}

	// Now 2x hash-a + 1x hash-b should NOT trip yet, then 3rd hash-a trips.
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-b"}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"}
	ch <- StreamEvent{Type: StreamEventFileEdit, FilePath: "foo.go"}
	ch <- StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"}
	close(ch)

	dec := wd.Monitor(t.Context(), ch)
	if !dec.Triggered || dec.Reason != WatchdogReasonIdenticalCheckFailures {
		t.Fatalf("expected identical_check_failures trip, got %+v", dec)
	}
	if dec.Action != WatchdogActionEscalateModel {
		t.Fatalf("expected WatchdogActionEscalateModel, got %q", dec.Action)
	}
	if dec.CheckHash != "hash-a" || dec.CheckFailureCount != 3 {
		t.Fatalf("unexpected check metadata: %+v", dec)
	}
	if cancelCalls.Load() != 1 || cancelledRun.Load() != "run-check-loop" {
		t.Fatalf("expected 1 cancel for run-check-loop, got count=%d run=%v", cancelCalls.Load(), cancelledRun.Load())
	}
	if !strings.Contains(dec.Summary, "hash=hash-a") {
		t.Fatalf("expected summary to mention hash-a, got %q", dec.Summary)
	}

	// Subsequent Observe after trip must remain idempotent and never invoke Cancel again.
	again, tripped := wd.Observe(t.Context(), StreamEvent{Type: StreamEventCheckResult, CheckExitCode: 1, CheckHash: "hash-a"})
	if !tripped || again.Reason != dec.Reason || cancelCalls.Load() != 1 {
		t.Fatalf("expected idempotent post-trip Observe, got (%+v, %v, cancels=%d)", again, tripped, cancelCalls.Load())
	}
}

func TestTrajectoryWatchdog_CacheReadExclusion(t *testing.T) {
	t.Parallel()

	// Huge CacheReadTokens (90% of MaxTokensPerRun) with <= 50% uncached tokens must NOT trip.
	var cancelled atomic.Int32
	wdSafe := NewTrajectoryWatchdog(WatchdogOptions{
		RunID: "run-cache-hit",
		Config: config.TrajectoryWatchdogConfig{
			Enabled:               true,
			MaxZeroEditTokenRatio: 0.50,
		},
		MaxTokensPerRun: 1000,
		MinGraceTurns:   3,
		Cancel: func(_ context.Context, _ string) error {
			cancelled.Add(1)
			return nil
		},
	})
	for i := 0; i < 5; i++ {
		_, tripped := wdSafe.Observe(t.Context(), StreamEvent{
			Type: StreamEventUsage,
			Usage: &UsageReport{
				Usage: core.LLMUsage{
					InputTokens:      40,
					CacheWriteTokens: 20,
					OutputTokens:     20,
					CacheReadTokens:  180, // 5 * 180 = 900 (90%!)
				},
			},
		})
		if tripped {
			t.Fatalf("did not expect trip when only CacheReadTokens are high")
		}
	}
	snap := wdSafe.Decision()
	gotCacheRead, gotUncached := snap.CacheReadTokens, snap.UncachedTokens
	if gotCacheRead != 900 || gotUncached != 400 || cancelled.Load() != 0 {
		t.Fatalf("unexpected cache-hit snapshot: %+v", snap)
	}
}

func TestTrajectoryWatchdog_ZeroEditUncachedTokenBurn(t *testing.T) {
	t.Parallel()

	var cancelled atomic.Int32
	wdTrip := NewTrajectoryWatchdog(WatchdogOptions{
		RunID: "run-zero-edit-burn",
		Config: config.TrajectoryWatchdogConfig{
			Enabled:               true,
			MaxZeroEditTokenRatio: 0.50,
			EscalateModelOnce:     true,
		},
		MaxTokensPerRun: 1000,
		MinGraceTurns:   3,
		CurrentTier:     "fast",
		Cancel: func(_ context.Context, _ string) error {
			cancelled.Add(1)
			return nil
		},
	})

	for turn := 1; turn <= 3; turn++ {
		dec, tripped := wdTrip.Observe(t.Context(), StreamEvent{
			Type: StreamEventUsage,
			Usage: &UsageReport{
				Usage: core.LLMUsage{InputTokens: 150, CacheWriteTokens: 40, OutputTokens: 10},
			},
		})
		if tripped || dec.Triggered {
			t.Fatalf("turn %d within MinGraceTurns=3 must not trip, got %+v", turn, dec)
		}
	}

	dec, tripped := wdTrip.Observe(t.Context(), StreamEvent{
		Type:  StreamEventUsage,
		Usage: &UsageReport{Usage: core.LLMUsage{InputTokens: 10}},
	})
	if !tripped || dec.Reason != WatchdogReasonZeroEditTokenBurn || dec.Action != WatchdogActionEscalateModel {
		t.Fatalf("expected zero_edit_token_burn escalate_model on turn 4, got (%+v, %v)", dec, tripped)
	}
	gotTripUncached := dec.UncachedTokens
	if gotTripUncached != 610 || dec.UncachedRatio < 0.609 || dec.UncachedRatio > 0.611 {
		t.Fatalf("unexpected UncachedTokens/UncachedRatio: %+v", dec)
	}
	if cancelled.Load() != 1 {
		t.Fatalf("expected 1 cancel call, got %d", cancelled.Load())
	}

	assertFileEditSuppressesZeroEditBurn(t)
}

func assertFileEditSuppressesZeroEditBurn(t *testing.T) {
	t.Helper()
	wdEdited := NewTrajectoryWatchdog(WatchdogOptions{
		RunID:           "run-with-edit",
		Config:          config.TrajectoryWatchdogConfig{Enabled: true, MaxZeroEditTokenRatio: 0.50},
		MaxTokensPerRun: 1000,
		MinGraceTurns:   3,
	})
	_, _ = wdEdited.Observe(t.Context(), StreamEvent{Type: StreamEventFileEdit, FilePath: "pkg/a.go"})
	for turn := 1; turn <= 5; turn++ {
		_, tripped := wdEdited.Observe(t.Context(), StreamEvent{
			Type:  StreamEventUsage,
			Usage: &UsageReport{Usage: core.LLMUsage{InputTokens: 250}},
		})
		if tripped {
			t.Fatalf("did not expect zero-edit burn trip after StreamEventFileEdit")
		}
	}
}

func TestTrajectoryWatchdog_ZeroEditCostBurnAndActionEscalationRules(t *testing.T) {
	t.Parallel()

	actionCases := []struct {
		name             string
		escalateOnce     bool
		alreadyEscalated bool
		currentTier      string
		wantAction       WatchdogAction
	}{
		{"standard first escalation", true, false, "standard", WatchdogActionEscalateModel},
		{"fast first escalation", true, false, "fast", WatchdogActionEscalateModel},
		{"already escalated routes to human", true, true, "standard", WatchdogActionNeedsHumanInput},
		{"frontier routes to human", true, false, "frontier", WatchdogActionNeedsHumanInput},
		{"frontier case-insensitive", true, false, "FRONTIER", WatchdogActionNeedsHumanInput},
		{"escalate disabled routes to human", false, false, "standard", WatchdogActionNeedsHumanInput},
	}

	for _, tc := range actionCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cancelErr := errors.New("cancel transport hiccup")
			wd := NewTrajectoryWatchdog(WatchdogOptions{
				RunID: "run-cost-burn",
				Config: config.TrajectoryWatchdogConfig{
					Enabled:               true,
					MaxZeroEditTokenRatio: 0.50,
					EscalateModelOnce:     tc.escalateOnce,
				},
				MaxCostUSD:       10.00,
				MinGraceTurns:    3,
				CurrentTier:      tc.currentTier,
				AlreadyEscalated: tc.alreadyEscalated,
				Cancel: func(_ context.Context, _ string) error {
					return cancelErr
				},
			})

			ch := make(chan StreamEvent, 5)
			// Foreign event should be ignored.
			ch <- StreamEvent{Type: StreamEventFileEdit, RunID: "other-run", FilePath: "other.go"}
			for i := 0; i < 4; i++ {
				ch <- StreamEvent{
					Type:  StreamEventUsage,
					RunID: "run-cost-burn",
					Usage: &UsageReport{
						Usage: core.LLMUsage{CostUSD: 1.50}, // 4 * 1.50 = 6.00 / 10.00 = 0.60 > 0.50
					},
				}
			}
			close(ch)

			dec := wd.Monitor(t.Context(), ch)
			if !dec.Triggered || dec.Reason != WatchdogReasonZeroEditCostBurn {
				t.Fatalf("expected zero_edit_cost_burn, got %+v", dec)
			}
			if dec.Action != tc.wantAction {
				t.Fatalf("Action = %q, want %q", dec.Action, tc.wantAction)
			}
			if !errors.Is(dec.CancelErr, cancelErr) {
				t.Fatalf("expected CancelErr=%v, got %v", cancelErr, dec.CancelErr)
			}
			if !strings.Contains(dec.Summary, "cost ratio") {
				t.Fatalf("expected cost ratio summary, got %q", dec.Summary)
			}
		})
	}
}

func TestTrajectoryWatchdog_ContextCancelAndCompletedSummaryUsage(t *testing.T) {
	t.Parallel()

	wd := NewTrajectoryWatchdog(WatchdogOptions{
		RunID:           "run-ctx",
		Config:          config.TrajectoryWatchdogConfig{Enabled: true},
		MaxTokensPerRun: 1000,
	})

	ctx, cancel := context.WithCancel(t.Context())
	ch := make(chan StreamEvent)
	done := make(chan WatchdogDecision, 1)
	go func() {
		done <- wd.Monitor(ctx, ch)
	}()
	cancel()
	dec := <-done
	if dec.Triggered || dec.Action != WatchdogActionNone {
		t.Fatalf("expected non-triggered decision on ctx cancel, got %+v", dec)
	}

	// Completed event with summary usage updates snapshot without tripping.
	wdDone := NewTrajectoryWatchdog(WatchdogOptions{
		RunID:           "run-done",
		Config:          config.TrajectoryWatchdogConfig{Enabled: true, MaxZeroEditTokenRatio: 0.10},
		MaxTokensPerRun: 1000,
		MinGraceTurns:   1,
	})
	decDone, tripped := wdDone.Observe(t.Context(), StreamEvent{
		Type:  StreamEventCompleted,
		Final: true,
		Usage: &UsageReport{Usage: core.LLMUsage{InputTokens: 900}},
	})
	gotDoneUncached := decDone.UncachedTokens
	if tripped || decDone.Triggered || gotDoneUncached != 900 {
		t.Fatalf("unexpected completed event behavior: (%+v, %v)", decDone, tripped)
	}
}
