package workflow

import (
	"errors"
	"reflect"
	"testing"
)

func TestErrorTaxonomy(t *testing.T) {
	t.Parallel()

	infra := NewWorkflowError(ErrorClassTransientInfra, "gh_502", "upstream 502", nil)
	gate := NewWorkflowError(ErrorClassDeterministicGate, "lint_fail", "golangci-lint failed", nil)
	policy := NewWorkflowError(ErrorClassTerminalPolicy, "toctou_edit", "body edited after ready", nil)

	if !ShouldRetryWithoutConsumingTier0(infra) {
		t.Fatal("expected transient_infra to retry without consuming tier0")
	}
	if !ConsumesTier0Retry(gate) {
		t.Fatal("expected deterministic_gate to consume tier0 retry")
	}
	if !IsTerminalPolicy(policy) {
		t.Fatal("expected terminal_policy to halt immediately")
	}
	if ClassifyError(errors.New("unclassified")) != ErrorClassTerminalPolicy {
		t.Fatal("expected unclassified error to fail-closed as terminal_policy")
	}
	if ClassifyError(nil) != "" {
		t.Fatal("expected nil error to have empty class")
	}
	if !errors.Is(infra, &WorkflowError{Class: ErrorClassTransientInfra}) {
		t.Fatal("expected errors.Is to match WorkflowError class")
	}
	if errors.Is(infra, &WorkflowError{Class: ErrorClassTransientInfra, Code: "other"}) {
		t.Fatal("expected errors.Is not to match different code")
	}
}

func TestWorkflowError_FormattingAndNil(t *testing.T) {
	t.Parallel()

	plain := NewWorkflowError(ErrorClassTransientInfra, "code", "msg", nil)
	if plain.Error() == "" || plain.Unwrap() != nil {
		t.Fatal("unexpected plain Error() or Unwrap()")
	}
	wrapped := NewWorkflowError(ErrorClassTransientInfra, "wrap", "msg", errors.New("root"))
	if wrapped.Error() == "" || wrapped.Unwrap() == nil {
		t.Fatal("expected wrapped Error() and Unwrap() to be non-empty")
	}
	var nilErr *WorkflowError
	if nilErr.Error() != "" || nilErr.Unwrap() != nil {
		t.Fatal("expected nil WorkflowError Error()/Unwrap() to be empty/nil")
	}
}

func TestStateMachine_All18StatesCovered(t *testing.T) {
	t.Parallel()

	if len(AllStates) != 18 {
		t.Fatalf("len(AllStates) = %d, want 18", len(AllStates))
	}
	activeCount := 0
	for _, s := range AllStates {
		if IsActiveEpisode(s) {
			activeCount++
		}
	}
	if activeCount != 9 {
		t.Fatalf("active episode state count = %d, want 9", activeCount)
	}
}

func TestStateMachine_Transitions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		from           State
		event          Event
		ctx            TransitionContext
		wantTo         State
		wantEpoch      int64
		wantOrigin     OriginLane
		wantEndEpisode bool
		wantAdd        []string
		wantRemove     []string
	}{
		{
			name:   "awaiting_ready_to_blocked",
			from:   StateAwaitingReady,
			event:  EventReadyAppliedBlocked,
			ctx:    TransitionContext{ClaimEpoch: 1},
			wantTo: StateBlocked, wantEpoch: 1, wantEndEpisode: true,
		},
		{
			name:   "awaiting_ready_to_queued",
			from:   StateAwaitingReady,
			event:  EventReadyAppliedGatePassed,
			ctx:    TransitionContext{ClaimEpoch: 1},
			wantTo: StateQueued, wantEpoch: 1,
		},
		{
			name:   "queued_to_pre_write_triage_writer",
			from:   StateQueued,
			event:  EventCapacityReserved,
			ctx:    TransitionContext{ClaimEpoch: 1, PendingLane: OriginLaneWriter},
			wantTo: StatePreWriteTriage, wantEpoch: 1, wantOrigin: OriginLaneWriter,
			wantAdd: []string{LabelInProgress},
		},
		{
			name:   "queued_to_tier0_clean_auto_rebase_bypass",
			from:   StateQueued,
			event:  EventCapacityReserved,
			ctx:    TransitionContext{ClaimEpoch: 2, PendingLane: OriginLaneAutoRebase, AutoRebaseClean: true},
			wantTo: StateTier0Gate, wantEpoch: 2, wantOrigin: OriginLaneAutoRebase,
			wantAdd: []string{LabelInProgress},
		},
		{
			name:   "queued_to_rebasing_dirty_auto_rebase",
			from:   StateQueued,
			event:  EventCapacityReserved,
			ctx:    TransitionContext{ClaimEpoch: 2, PendingLane: OriginLaneAutoRebase, AutoRebaseClean: false},
			wantTo: StateRebasing, wantEpoch: 2, wantOrigin: OriginLaneAutoRebase,
			wantAdd: []string{LabelInProgress},
		},
		{
			name:   "pre_write_triage_overlap_returns_to_queued_and_ends_episode",
			from:   StatePreWriteTriage,
			event:  EventTriageOwningPathsOverlap,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter},
			wantTo: StateQueued, wantEpoch: 1, wantOrigin: OriginLaneWriter, wantEndEpisode: true,
			wantRemove: []string{LabelInProgress},
		},
		{
			name:   "tier0_retry_routes_to_origin_revise",
			from:   StateTier0Gate,
			event:  EventTier0FailedRetriesLeft,
			ctx:    TransitionContext{ClaimEpoch: 2, OriginLane: OriginLaneRevise},
			wantTo: StateRevising, wantEpoch: 2, wantOrigin: OriginLaneRevise,
		},
		{
			name:   "tier0_retry_auto_rebase_routes_to_ci_fix",
			from:   StateTier0Gate,
			event:  EventTier0FailedRetriesLeft,
			ctx:    TransitionContext{ClaimEpoch: 2, OriginLane: OriginLaneAutoRebase},
			wantTo: StateCIFix, wantEpoch: 2, wantOrigin: OriginLaneAutoRebase,
		},
		{
			name:   "tier0_exhausted_no_pr_fails",
			from:   StateTier0Gate,
			event:  EventTier0FailedRetriesExhausted,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter, HasOpenPR: false},
			wantTo: StateFailed, wantEpoch: 1, wantOrigin: OriginLaneWriter, wantEndEpisode: true,
			wantRemove: []string{LabelInProgress, LabelReady},
		},
		{
			name:   "tier0_exhausted_with_pr_needs_attention",
			from:   StateTier0Gate,
			event:  EventTier0FailedRetriesExhausted,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneCIFix, HasOpenPR: true},
			wantTo: StateNeedsAttention, wantEpoch: 1, wantOrigin: OriginLaneCIFix, wantEndEpisode: true,
			wantAdd:    []string{LabelNeedsAttention},
			wantRemove: []string{LabelInProgress, LabelReady},
		},
		{
			name:   "reviewing_approved_to_ready_for_review",
			from:   StateReviewing,
			event:  EventReviewApproved,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter},
			wantTo: StateReadyForReview, wantEpoch: 1, wantOrigin: OriginLaneWriter, wantEndEpisode: true,
			wantAdd:    []string{LabelReadyForReview},
			wantRemove: []string{LabelInProgress},
		},
		{
			name:   "reviewing_approved_with_pending_revise_routes_to_queued",
			from:   StateReviewing,
			event:  EventReviewApproved,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter, PendingRevise: true},
			wantTo: StateQueued, wantEpoch: 1, wantOrigin: OriginLaneWriter, wantEndEpisode: true,
			wantRemove: []string{LabelInProgress},
		},
		{
			name:   "needs_human_input_resume_increments_epoch",
			from:   StateNeedsHumanInput,
			event:  EventHumanRepliedOrApproved,
			ctx:    TransitionContext{ClaimEpoch: 1},
			wantTo: StateQueued, wantEpoch: 2,
			wantRemove: []string{LabelNeedsClarification},
		},
		{
			name:   "ready_for_review_followup_increments_epoch",
			from:   StateReadyForReview,
			event:  EventPRFollowupTriggered,
			ctx:    TransitionContext{ClaimEpoch: 2, PendingLane: OriginLaneRevise},
			wantTo: StateQueued, wantEpoch: 3,
			wantRemove: []string{LabelReadyForReview},
		},
		{
			name:   "ready_for_review_to_completed",
			from:   StateReadyForReview,
			event:  EventPRMergedAndClosed,
			ctx:    TransitionContext{ClaimEpoch: 3},
			wantTo: StateCompleted, wantEpoch: 3, wantEndEpisode: true,
			wantRemove: []string{LabelReadyForReview},
		},
		{
			name:   "active_writing_to_cancelling",
			from:   StateWriting,
			event:  EventStopRequested,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter},
			wantTo: StateCancelling, wantEpoch: 1, wantOrigin: OriginLaneWriter,
		},
		{
			name:   "cancelling_to_cancelled",
			from:   StateCancelling,
			event:  EventContainerStopped,
			ctx:    TransitionContext{ClaimEpoch: 1, OriginLane: OriginLaneWriter},
			wantTo: StateCancelled, wantEpoch: 1, wantOrigin: OriginLaneWriter, wantEndEpisode: true,
			wantRemove: []string{LabelInProgress, LabelReady},
		},
		{
			name:   "needs_attention_retry_increments_epoch",
			from:   StateNeedsAttention,
			event:  EventRetryOrRebaseCommand,
			ctx:    TransitionContext{ClaimEpoch: 4, PendingLane: OriginLaneRebase},
			wantTo: StateQueued, wantEpoch: 5,
			wantRemove: []string{LabelNeedsAttention},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := Transition(tc.from, tc.event, tc.ctx)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.To != tc.wantTo {
				t.Errorf("To = %q, want %q", res.To, tc.wantTo)
			}
			if res.NextClaimEpoch != tc.wantEpoch {
				t.Errorf("NextClaimEpoch = %d, want %d", res.NextClaimEpoch, tc.wantEpoch)
			}
			if res.OriginLane != tc.wantOrigin {
				t.Errorf("OriginLane = %q, want %q", res.OriginLane, tc.wantOrigin)
			}
			if res.EndRiverEpisode != tc.wantEndEpisode {
				t.Errorf("EndRiverEpisode = %v, want %v", res.EndRiverEpisode, tc.wantEndEpisode)
			}
			if !reflect.DeepEqual(res.AddLabels, tc.wantAdd) {
				t.Errorf("AddLabels = %v, want %v", res.AddLabels, tc.wantAdd)
			}
			if !reflect.DeepEqual(res.RemoveLabels, tc.wantRemove) {
				t.Errorf("RemoveLabels = %v, want %v", res.RemoveLabels, tc.wantRemove)
			}
		})
	}
}

func TestStateMachine_InvalidTransitions(t *testing.T) {
	t.Parallel()

	if _, err := Transition(StateCompleted, EventStopRequested, TransitionContext{}); err == nil {
		t.Fatal("expected error transitioning out of completed")
	}
	if _, err := Transition(StateSendBack, EventSendBackDispatch, TransitionContext{OriginLane: OriginLaneCIFix}); err == nil {
		t.Fatal("expected error for send_back with ci_fix origin")
	}
}
