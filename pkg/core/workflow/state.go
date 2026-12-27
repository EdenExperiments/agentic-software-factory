package workflow

import "fmt"

// State represents one of the 18 durable task lifecycle states in docs/architecture/domain-and-config.md §4.
type State string

const (
	StateAwaitingReady   State = "awaiting_ready"
	StateBlocked         State = "blocked"
	StateQueued          State = "queued"
	StateNeedsHumanInput State = "needs_human_input"
	StateReadyForReview  State = "ready_for_review"
	StateFailed          State = "failed"
	StateCancelled       State = "cancelled"
	StateNeedsAttention  State = "needs_attention"
	StateCompleted       State = "completed"
	StatePreWriteTriage  State = "pre_write_triage"
	StateWriting         State = "writing"
	StateTier0Gate       State = "tier0_gate"
	StateReviewing       State = "reviewing"
	StateSendBack        State = "send_back"
	StateRevising        State = "revising"
	StateCIFix           State = "ci_fix"
	StateRebasing        State = "rebasing"
	StateCancelling      State = "cancelling"
)

// AllStates lists all 18 workflow states in canonical order.
var AllStates = []State{
	StateAwaitingReady,
	StateBlocked,
	StateQueued,
	StateNeedsHumanInput,
	StateReadyForReview,
	StateFailed,
	StateCancelled,
	StateNeedsAttention,
	StateCompleted,
	StatePreWriteTriage,
	StateWriting,
	StateTier0Gate,
	StateReviewing,
	StateSendBack,
	StateRevising,
	StateCIFix,
	StateRebasing,
	StateCancelling,
}

// OriginLane identifies the execution lane that originated or is scheduled for a task episode.
type OriginLane string

const (
	OriginLaneWriter     OriginLane = "writer"
	OriginLaneRevise     OriginLane = "revise"
	OriginLaneCIFix      OriginLane = "ci_fix"
	OriginLaneRebase     OriginLane = "rebase"
	OriginLaneAutoRebase OriginLane = "auto_rebase"
)

// Event represents a state machine trigger.
type Event string

const (
	EventReadyAppliedGatePassed      Event = "ready_applied_gate_passed"
	EventReadyAppliedBlocked         Event = "ready_applied_blocked"
	EventBlockersResolvedGatePassed  Event = "blockers_resolved_gate_passed"
	EventReadyRemoved                Event = "ready_removed"
	EventStopRequested               Event = "stop_requested"
	EventCapacityReserved            Event = "capacity_reserved"
	EventTriageNeedsHuman            Event = "triage_needs_human"
	EventTriageOwningPathsOverlap    Event = "triage_owning_paths_overlap"
	EventTriagePassed                Event = "triage_passed"
	EventTerminalPolicyOrBudget      Event = "terminal_policy_or_budget"
	EventBundleIngested              Event = "bundle_ingested"
	EventAgentAmbiguityEscalation    Event = "agent_ambiguity_escalation"
	EventTier0FailedRetriesLeft      Event = "tier0_failed_retries_left"
	EventTier0FailedRetriesExhausted Event = "tier0_failed_retries_exhausted"
	EventTier0Passed                 Event = "tier0_passed"
	EventAutoRebaseLeaseRejected     Event = "auto_rebase_lease_rejected"
	EventReviewSendBack              Event = "review_send_back"
	EventSendBackDispatch            Event = "send_back_dispatch"
	EventReviewApproved              Event = "review_approved"
	EventReviewNonConvergence        Event = "review_non_convergence"
	EventRetriesExhausted            Event = "retries_exhausted"
	EventContainerStopped            Event = "container_stopped"
	EventHumanRepliedOrApproved      Event = "human_replied_or_approved"
	EventPRFollowupTriggered         Event = "pr_followup_triggered"
	EventPRMergedAndClosed           Event = "pr_merged_and_closed"
	EventPRClosedUnmerged            Event = "pr_closed_unmerged"
	EventHumanTriagedReady           Event = "human_triaged_ready"
	EventRetryOrRebaseCommand        Event = "retry_or_rebase_command"
)

// Canonical label constants owned by the workflow state machine.
const (
	LabelReady              = "factory:ready"
	LabelInProgress         = "factory:in-progress"
	LabelReadyForReview     = "factory:ready-for-review"
	LabelNeedsClarification = "factory:needs-clarification"
	LabelNeedsAttention     = "factory:needs-attention"
	LabelPaused             = "factory:paused"
	LabelAutoDispatched     = "factory:auto-dispatched"
	LabelDependabot         = "factory:dependabot"
	LabelAllowGateChange    = "factory:allow-gate-change"
	LabelAllowNewDeps       = "factory:allow-new-deps"
)

// TransitionContext provides the runtime metadata needed to resolve conditional transitions.
type TransitionContext struct {
	ClaimEpoch          int64
	PendingLane         OriginLane
	OriginLane          OriginLane
	AutoRebaseClean     bool
	HasOpenPR           bool
	PendingRevise       bool
	NeedsRetargetRebase bool
}

// TransitionResult describes the deterministic outcome of a valid state transition.
type TransitionResult struct {
	From            State
	To              State
	NextClaimEpoch  int64
	OriginLane      OriginLane
	PendingLane     OriginLane
	EndRiverEpisode bool
	AddLabels       []string
	RemoveLabels    []string
}

// IsActiveEpisode reports whether s is inside the active_episode composite state.
func IsActiveEpisode(s State) bool {
	switch s {
	case StatePreWriteTriage,
		StateWriting,
		StateTier0Gate,
		StateReviewing,
		StateSendBack,
		StateRevising,
		StateCIFix,
		StateRebasing,
		StateCancelling:
		return true
	case StateAwaitingReady,
		StateBlocked,
		StateQueued,
		StateNeedsHumanInput,
		StateReadyForReview,
		StateFailed,
		StateCancelled,
		StateNeedsAttention,
		StateCompleted:
		return false
	default:
		return false
	}
}

// IsWaitOrTerminal reports whether a River episode must terminate upon entering s.
func IsWaitOrTerminal(s State) bool {
	switch s {
	case StateBlocked,
		StateNeedsHumanInput,
		StateReadyForReview,
		StateNeedsAttention,
		StateFailed,
		StateCancelled,
		StateCompleted:
		return true
	case StateAwaitingReady,
		StateQueued,
		StatePreWriteTriage,
		StateWriting,
		StateTier0Gate,
		StateReviewing,
		StateSendBack,
		StateRevising,
		StateCIFix,
		StateRebasing,
		StateCancelling:
		return false
	default:
		return false
	}
}

type transitionKey struct {
	from  State
	event Event
}

type transitionHandler func(from State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error)

var transitionTable = map[transitionKey]transitionHandler{
	// awaiting_ready
	{StateAwaitingReady, EventReadyAppliedBlocked}:    fixedTarget(StateBlocked),
	{StateAwaitingReady, EventReadyAppliedGatePassed}: enterQueued(false),

	// blocked
	{StateBlocked, EventBlockersResolvedGatePassed}: enterQueued(false),
	{StateBlocked, EventReadyRemoved}:               fixedTarget(StateAwaitingReady),
	{StateBlocked, EventStopRequested}:              fixedTarget(StateCancelled),

	// queued
	{StateQueued, EventReadyRemoved}:     fixedTarget(StateAwaitingReady),
	{StateQueued, EventStopRequested}:    fixedTarget(StateCancelled),
	{StateQueued, EventCapacityReserved}: dispatchFromQueued,

	// pre_write_triage
	{StatePreWriteTriage, EventTriageNeedsHuman}:         fixedTarget(StateNeedsHumanInput),
	{StatePreWriteTriage, EventTriageOwningPathsOverlap}: enterQueued(false),
	{StatePreWriteTriage, EventTriagePassed}:             fixedTarget(StateWriting),
	{StatePreWriteTriage, EventTerminalPolicyOrBudget}:   fixedTarget(StateFailed),
	{StatePreWriteTriage, EventReadyRemoved}:             fixedTarget(StateCancelling),
	{StatePreWriteTriage, EventStopRequested}:            fixedTarget(StateCancelling),

	// writing
	{StateWriting, EventBundleIngested}:           fixedTarget(StateTier0Gate),
	{StateWriting, EventAgentAmbiguityEscalation}: fixedTarget(StateNeedsHumanInput),
	{StateWriting, EventTerminalPolicyOrBudget}:   fixedTarget(StateFailed),
	{StateWriting, EventReadyRemoved}:             fixedTarget(StateCancelling),
	{StateWriting, EventStopRequested}:            fixedTarget(StateCancelling),

	// tier0_gate
	{StateTier0Gate, EventTier0FailedRetriesLeft}:      routeTier0Retry,
	{StateTier0Gate, EventTier0FailedRetriesExhausted}: routeTier0Exhausted,
	{StateTier0Gate, EventTerminalPolicyOrBudget}:      fixedTarget(StateFailed),
	{StateTier0Gate, EventTier0Passed}:                 routeTier0Passed,
	{StateTier0Gate, EventAutoRebaseLeaseRejected}:     fixedTarget(StateNeedsAttention),
	{StateTier0Gate, EventReadyRemoved}:                fixedTarget(StateCancelling),
	{StateTier0Gate, EventStopRequested}:               fixedTarget(StateCancelling),

	// reviewing
	{StateReviewing, EventReviewSendBack}:         fixedTarget(StateSendBack),
	{StateReviewing, EventTerminalPolicyOrBudget}: fixedTarget(StateFailed),
	{StateReviewing, EventReviewApproved}:         routeReviewApproved,
	{StateReviewing, EventReviewNonConvergence}:   fixedTarget(StateNeedsAttention),
	{StateReviewing, EventReadyRemoved}:           fixedTarget(StateCancelling),
	{StateReviewing, EventStopRequested}:          fixedTarget(StateCancelling),

	// send_back
	{StateSendBack, EventSendBackDispatch}: routeSendBack,
	{StateSendBack, EventReadyRemoved}:     fixedTarget(StateCancelling),
	{StateSendBack, EventStopRequested}:    fixedTarget(StateCancelling),

	// revising
	{StateRevising, EventBundleIngested}:         fixedTarget(StateTier0Gate),
	{StateRevising, EventRetriesExhausted}:       fixedTarget(StateNeedsAttention),
	{StateRevising, EventTerminalPolicyOrBudget}: fixedTarget(StateFailed),
	{StateRevising, EventStopRequested}:          fixedTarget(StateCancelling),

	// ci_fix
	{StateCIFix, EventBundleIngested}:         fixedTarget(StateTier0Gate),
	{StateCIFix, EventRetriesExhausted}:       fixedTarget(StateNeedsAttention),
	{StateCIFix, EventTerminalPolicyOrBudget}: fixedTarget(StateFailed),
	{StateCIFix, EventStopRequested}:          fixedTarget(StateCancelling),

	// rebasing
	{StateRebasing, EventBundleIngested}:         fixedTarget(StateTier0Gate),
	{StateRebasing, EventRetriesExhausted}:       fixedTarget(StateNeedsAttention),
	{StateRebasing, EventTerminalPolicyOrBudget}: fixedTarget(StateFailed),
	{StateRebasing, EventStopRequested}:          fixedTarget(StateCancelling),

	// cancelling
	{StateCancelling, EventContainerStopped}: fixedTarget(StateCancelled),

	// needs_human_input
	{StateNeedsHumanInput, EventHumanRepliedOrApproved}: enterQueued(true),
	{StateNeedsHumanInput, EventReadyRemoved}:           fixedTarget(StateCancelled),
	{StateNeedsHumanInput, EventStopRequested}:          fixedTarget(StateCancelled),

	// ready_for_review
	{StateReadyForReview, EventPRFollowupTriggered}: enterQueuedFromContext,
	{StateReadyForReview, EventPRMergedAndClosed}:   fixedTarget(StateCompleted),
	{StateReadyForReview, EventPRClosedUnmerged}:    fixedTarget(StateAwaitingReady),

	// failed, cancelled, needs_attention
	{StateFailed, EventHumanTriagedReady}:            fixedTarget(StateAwaitingReady),
	{StateFailed, EventRetryOrRebaseCommand}:         enterQueuedFromContext,
	{StateCancelled, EventHumanTriagedReady}:         fixedTarget(StateAwaitingReady),
	{StateCancelled, EventRetryOrRebaseCommand}:      enterQueuedFromContext,
	{StateNeedsAttention, EventHumanTriagedReady}:    fixedTarget(StateAwaitingReady),
	{StateNeedsAttention, EventRetryOrRebaseCommand}: enterQueuedFromContext,
}

// Transition evaluates (from, event, ctx) against the exhaustive state machine table.
func Transition(from State, event Event, ctx TransitionContext) (TransitionResult, error) {
	handler, ok := transitionTable[transitionKey{from: from, event: event}]
	if !ok {
		return TransitionResult{}, NewWorkflowError(
			ErrorClassDeterministicGate,
			"invalid_state_transition",
			fmt.Sprintf("transition (%s, %s) is not permitted", from, event),
			nil,
		)
	}

	to, nextOrigin, nextPending, bumpEpoch, err := handler(from, ctx)
	if err != nil {
		return TransitionResult{}, err
	}

	nextEpoch := ctx.ClaimEpoch
	if bumpEpoch {
		nextEpoch++
	}

	endEpisode := IsWaitOrTerminal(to) || (IsActiveEpisode(from) && to == StateQueued)
	addLabels, removeLabels := computeLabelDeltas(from, to)

	return TransitionResult{
		From:            from,
		To:              to,
		NextClaimEpoch:  nextEpoch,
		OriginLane:      nextOrigin,
		PendingLane:     nextPending,
		EndRiverEpisode: endEpisode,
		AddLabels:       addLabels,
		RemoveLabels:    removeLabels,
	}, nil
}

func fixedTarget(to State) transitionHandler {
	return func(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
		return to, ctx.OriginLane, ctx.PendingLane, false, nil
	}
}

func enterQueued(bumpEpoch bool) transitionHandler {
	return func(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
		return StateQueued, ctx.OriginLane, OriginLaneWriter, bumpEpoch, nil
	}
}

func enterQueuedFromContext(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	pending := ctx.PendingLane
	if pending == "" {
		pending = OriginLaneWriter
	}
	return StateQueued, ctx.OriginLane, pending, true, nil
}

func dispatchFromQueued(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	lane := ctx.PendingLane
	if lane == "" {
		lane = OriginLaneWriter
	}
	switch lane {
	case OriginLaneWriter:
		return StatePreWriteTriage, lane, lane, false, nil
	case OriginLaneRevise:
		return StateRevising, lane, lane, false, nil
	case OriginLaneCIFix:
		return StateCIFix, lane, lane, false, nil
	case OriginLaneRebase:
		return StateRebasing, lane, lane, false, nil
	case OriginLaneAutoRebase:
		if ctx.AutoRebaseClean {
			return StateTier0Gate, lane, lane, false, nil
		}
		return StateRebasing, lane, lane, false, nil
	default:
		return "", "", "", false, NewWorkflowError(ErrorClassDeterministicGate, "invalid_pending_lane", fmt.Sprintf("unknown pending_lane %q", lane), nil)
	}
}

func routeTier0Retry(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	switch ctx.OriginLane {
	case OriginLaneWriter:
		return StateWriting, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneRevise:
		return StateRevising, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneCIFix, OriginLaneAutoRebase:
		return StateCIFix, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneRebase:
		return StateRebasing, ctx.OriginLane, ctx.PendingLane, false, nil
	default:
		return "", "", "", false, NewWorkflowError(ErrorClassDeterministicGate, "invalid_origin_lane", fmt.Sprintf("unknown origin_lane %q", ctx.OriginLane), nil)
	}
}

func routeTier0Exhausted(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	if ctx.HasOpenPR {
		return StateNeedsAttention, ctx.OriginLane, ctx.PendingLane, false, nil
	}
	return StateFailed, ctx.OriginLane, ctx.PendingLane, false, nil
}

func routeTier0Passed(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	switch ctx.OriginLane {
	case OriginLaneWriter, OriginLaneRevise:
		return StateReviewing, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneCIFix, OriginLaneRebase, OriginLaneAutoRebase:
		return routeReadyOrFollowup(ctx), ctx.OriginLane, ctx.PendingLane, false, nil
	default:
		return "", "", "", false, NewWorkflowError(ErrorClassDeterministicGate, "invalid_origin_lane", fmt.Sprintf("unknown origin_lane %q", ctx.OriginLane), nil)
	}
}

func routeReviewApproved(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	return routeReadyOrFollowup(ctx), ctx.OriginLane, ctx.PendingLane, false, nil
}

func routeReadyOrFollowup(ctx TransitionContext) State {
	if ctx.PendingRevise || ctx.NeedsRetargetRebase {
		return StateQueued
	}
	return StateReadyForReview
}

func routeSendBack(_ State, ctx TransitionContext) (State, OriginLane, OriginLane, bool, error) {
	switch ctx.OriginLane {
	case OriginLaneWriter:
		return StateWriting, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneRevise:
		return StateRevising, ctx.OriginLane, ctx.PendingLane, false, nil
	case OriginLaneCIFix, OriginLaneRebase, OriginLaneAutoRebase:
		return "", "", "", false, NewWorkflowError(ErrorClassDeterministicGate, "invalid_send_back_origin", fmt.Sprintf("send_back is invalid for origin_lane %q", ctx.OriginLane), nil)
	default:
		return "", "", "", false, NewWorkflowError(ErrorClassDeterministicGate, "invalid_origin_lane", fmt.Sprintf("unknown origin_lane %q", ctx.OriginLane), nil)
	}
}

func computeLabelDeltas(from, to State) (add, remove []string) {
	if from == StateQueued && IsActiveEpisode(to) {
		add = append(add, LabelInProgress)
	}
	if IsActiveEpisode(from) && !IsActiveEpisode(to) {
		remove = append(remove, LabelInProgress)
	}

	add = appendEnterLabels(add, to)
	remove = appendExitLabels(remove, from, to)
	return add, remove
}

func appendEnterLabels(add []string, to State) []string {
	switch to {
	case StateReadyForReview:
		return append(add, LabelReadyForReview)
	case StateNeedsHumanInput:
		return append(add, LabelNeedsClarification)
	case StateNeedsAttention:
		return append(add, LabelNeedsAttention)
	case StateAwaitingReady, StateBlocked, StateQueued, StateFailed, StateCancelled, StateCompleted,
		StatePreWriteTriage, StateWriting, StateTier0Gate, StateReviewing, StateSendBack,
		StateRevising, StateCIFix, StateRebasing, StateCancelling:
		return add
	default:
		return add
	}
}

func appendExitLabels(remove []string, from, to State) []string {
	if to == StateFailed || to == StateCancelled || to == StateNeedsAttention {
		remove = append(remove, LabelReady)
	}
	if exitLabel, ok := exitLabelToClear(from, to); ok {
		remove = append(remove, exitLabel)
	}
	return remove
}

func exitLabelToClear(from, to State) (string, bool) {
	switch from {
	case StateReadyForReview:
		return LabelReadyForReview, to == StateQueued || to == StateAwaitingReady || to == StateCompleted
	case StateNeedsHumanInput:
		return LabelNeedsClarification, to == StateQueued || to == StateCancelled
	case StateNeedsAttention:
		return LabelNeedsAttention, to == StateAwaitingReady || to == StateQueued
	case StateAwaitingReady, StateBlocked, StateQueued, StateFailed, StateCancelled, StateCompleted,
		StatePreWriteTriage, StateWriting, StateTier0Gate, StateReviewing, StateSendBack,
		StateRevising, StateCIFix, StateRebasing, StateCancelling:
		return "", false
	default:
		return "", false
	}
}
