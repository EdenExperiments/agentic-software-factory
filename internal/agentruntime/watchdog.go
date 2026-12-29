package agentruntime

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	// DefaultWatchdogMaxIdenticalCheckFailures is the default consecutive/repeated
	// failing factory-check hash threshold before TrajectoryWatchdog aborts a run.
	DefaultWatchdogMaxIdenticalCheckFailures = 3
	// DefaultWatchdogMaxZeroEditTokenRatio is the default uncached token / cost
	// burn ceiling allowed with zero file edits after MinGraceTurns.
	DefaultWatchdogMaxZeroEditTokenRatio = 0.50
	// DefaultWatchdogMinGraceTurns is the default minimum number of LLM usage turns
	// graced before zero-edit burn detection can abort a run.
	DefaultWatchdogMinGraceTurns = 3
)

// WatchdogReason identifies why TrajectoryWatchdog aborted an agent run.
type WatchdogReason string

const zeroEditPrefix = "zero_edit_"

const (
	WatchdogReasonNone                   WatchdogReason = ""
	WatchdogReasonIdenticalCheckFailures WatchdogReason = "identical_check_failures"
	WatchdogReasonZeroEditTokenBurn      WatchdogReason = WatchdogReason(zeroEditPrefix + "token_burn")
	WatchdogReasonZeroEditCostBurn       WatchdogReason = WatchdogReason(zeroEditPrefix + "cost_burn")
	WatchdogReasonThreatDetected         WatchdogReason = "behavioral_threat_detected"
)

// WatchdogAction specifies the deterministic host escalation action after a trip.
type WatchdogAction string

const (
	WatchdogActionNone            WatchdogAction = "none"
	WatchdogActionEscalateModel   WatchdogAction = "escalate_model"
	WatchdogActionNeedsHumanInput WatchdogAction = "needs_human_input"
	WatchdogActionTerminatePolicy WatchdogAction = "terminate_policy"
)

// WatchdogCancelFunc aborts an in-flight agent run when TrajectoryWatchdog trips.
type WatchdogCancelFunc func(ctx context.Context, runID string) error

// WatchdogOptions configures host-side $0 TrajectoryWatchdog detection and actions.
type WatchdogOptions struct {
	RunID            string
	Config           config.TrajectoryWatchdogConfig
	MaxTokensPerRun  int64
	MaxCostUSD       float64
	MinGraceTurns    int
	CurrentTier      string
	AlreadyEscalated bool
	Cancel           WatchdogCancelFunc
}

// WatchdogDecision is the deterministic outcome emitted by TrajectoryWatchdog.
type WatchdogDecision struct {
	Triggered         bool           `json:"triggered"`
	Reason            WatchdogReason `json:"reason,omitempty"`
	Action            WatchdogAction `json:"action"`
	Threat            *ThreatMatch   `json:"threat,omitempty"`
	CheckHash         string         `json:"check_hash,omitempty"`
	CheckFailureCount int            `json:"check_failure_count,omitempty"`
	UncachedTokens    int64          `json:"uncached_tokens,omitempty"`
	CacheReadTokens   int64          `json:"cache_read_tokens,omitempty"`
	UncachedRatio     float64        `json:"uncached_ratio,omitempty"`
	CostUSD           float64        `json:"cost_usd,omitempty"`
	CostRatio         float64        `json:"cost_ratio,omitempty"`
	TurnCount         int            `json:"turn_count,omitempty"`
	FileEditCount     int            `json:"file_edit_count,omitempty"`
	EventsObserved    int            `json:"events_observed,omitempty"`
	Summary           string         `json:"summary,omitempty"`
	CancelErr         error          `json:"-"`
}

// TrajectoryWatchdog monitors a StreamEvent channel on the host at $0 cost to
// abort runs stuck in identical factory-check failures or burning >50% uncached
// tokens / USD budget with zero file edits.
type TrajectoryWatchdog struct {
	opts                 WatchdogOptions
	maxIdenticalFailures int
	maxZeroEditRatio     float64
	minGraceTurns        int

	mu              sync.Mutex
	tripped         bool
	decision        WatchdogDecision
	checkFailures   map[string]int
	fileEditCount   int
	turnCount       int
	eventsObserved  int
	uncachedTokens  int64
	cacheReadTokens int64
	totalCostUSD    float64
}

// NewTrajectoryWatchdog creates a configured TrajectoryWatchdog with canonical defaults.
func NewTrajectoryWatchdog(opts WatchdogOptions) *TrajectoryWatchdog {
	maxFail := opts.Config.MaxIdenticalCheckFailures
	if maxFail <= 0 {
		maxFail = DefaultWatchdogMaxIdenticalCheckFailures
	}
	maxRatio := opts.Config.MaxZeroEditTokenRatio
	if maxRatio <= 0 || math.IsNaN(maxRatio) || math.IsInf(maxRatio, 0) {
		maxRatio = DefaultWatchdogMaxZeroEditTokenRatio
	}
	graceTurns := opts.MinGraceTurns
	if graceTurns <= 0 {
		graceTurns = DefaultWatchdogMinGraceTurns
	}
	return &TrajectoryWatchdog{
		opts:                 opts,
		maxIdenticalFailures: maxFail,
		maxZeroEditRatio:     maxRatio,
		minGraceTurns:        graceTurns,
		checkFailures:        make(map[string]int),
		decision: WatchdogDecision{
			Action: WatchdogActionNone,
		},
	}
}

// Monitor consumes events from the agent stream until either the watchdog trips,
// events closes, or ctx is cancelled, returning the final WatchdogDecision.
func (w *TrajectoryWatchdog) Monitor(ctx context.Context, events <-chan StreamEvent) WatchdogDecision {
	if ctx == nil {
		ctx = context.Background()
	}
	if events == nil {
		return w.Decision()
	}
	for {
		select {
		case <-ctx.Done():
			return w.Decision()
		case ev, ok := <-events:
			if !ok {
				return w.Decision()
			}
			if decision, tripped := w.Observe(ctx, ev); tripped {
				return decision
			}
		}
	}
}

// Observe evaluates a single StreamEvent against watchdog invariants. If the
// watchdog trips, it invokes Cancel once (if configured) and returns (decision, true).
func (w *TrajectoryWatchdog) Observe(ctx context.Context, ev StreamEvent) (WatchdogDecision, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	if w.tripped {
		dec := w.decision
		w.mu.Unlock()
		return dec, true
	}
	if w.opts.RunID != "" && ev.RunID != "" && ev.RunID != w.opts.RunID {
		dec := w.currentSnapshotLocked()
		w.mu.Unlock()
		return dec, false
	}

	w.eventsObserved++
	tripDecision, shouldTrip := w.applyEventLocked(ev)
	if !shouldTrip {
		dec := w.currentSnapshotLocked()
		w.mu.Unlock()
		return dec, false
	}

	w.tripped = true
	w.decision = tripDecision
	cancelFn := w.opts.Cancel
	runID := w.opts.RunID
	if runID == "" {
		runID = ev.RunID
	}
	w.mu.Unlock()

	if cancelFn != nil {
		if err := cancelFn(ctx, runID); err != nil {
			w.mu.Lock()
			w.decision.CancelErr = err
			tripDecision = w.decision
			w.mu.Unlock()
		}
	}
	return tripDecision, true
}

// Decision returns a thread-safe snapshot of the current or triggered WatchdogDecision.
func (w *TrajectoryWatchdog) Decision() WatchdogDecision {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tripped {
		return w.decision
	}
	return w.currentSnapshotLocked()
}

func (w *TrajectoryWatchdog) applyEventLocked(ev StreamEvent) (WatchdogDecision, bool) {
	if match, hit := EvaluateStreamThreat(ev); hit {
		return w.buildThreatTripDecisionLocked(match), true
	}
	switch ev.Type {
	case StreamEventFileEdit:
		w.fileEditCount++
	case StreamEventCheckResult:
		if dec, tripped := w.observeCheckLocked(ev); tripped {
			return dec, true
		}
	case StreamEventCompleted:
		if w.turnCount == 0 && ev.Usage != nil {
			w.recordUsageLocked(ev.Usage)
		}
		return WatchdogDecision{}, false
	case StreamEventStatus, StreamEventOutput, StreamEventToolCall, StreamEventToolResult, StreamEventUsage, StreamEventError:
	default:
	}
	if ev.Usage != nil {
		return w.observeUsageLocked(ev.Usage)
	}
	return WatchdogDecision{}, false
}

func (w *TrajectoryWatchdog) observeCheckLocked(ev StreamEvent) (WatchdogDecision, bool) {
	if ev.CheckExitCode == 0 {
		clear(w.checkFailures)
		return WatchdogDecision{}, false
	}
	hash := strings.TrimSpace(ev.CheckHash)
	if hash == "" {
		return WatchdogDecision{}, false
	}
	w.checkFailures[hash]++
	count := w.checkFailures[hash]
	if !w.opts.Config.Enabled || count < w.maxIdenticalFailures {
		return WatchdogDecision{}, false
	}
	dec := w.buildTripDecisionLocked(WatchdogReasonIdenticalCheckFailures, hash, count)
	return dec, true
}

func (w *TrajectoryWatchdog) observeUsageLocked(usage *UsageReport) (WatchdogDecision, bool) {
	w.turnCount++
	w.recordUsageLocked(usage)
	if !w.opts.Config.Enabled || w.fileEditCount > 0 || w.turnCount <= w.minGraceTurns {
		return WatchdogDecision{}, false
	}

	uncachedRatio, costRatio := w.currentRatiosLocked()
	if w.opts.MaxTokensPerRun > 0 && uncachedRatio > w.maxZeroEditRatio {
		return w.buildTripDecisionLocked(WatchdogReasonZeroEditTokenBurn, "", 0), true
	}
	if w.opts.MaxCostUSD > 0 && costRatio > w.maxZeroEditRatio {
		return w.buildTripDecisionLocked(WatchdogReasonZeroEditCostBurn, "", 0), true
	}
	return WatchdogDecision{}, false
}

func (w *TrajectoryWatchdog) recordUsageLocked(usage *UsageReport) {
	if usage == nil {
		return
	}
	u := usage.Usage
	w.uncachedTokens += nonNegInt64(u.InputTokens) + nonNegInt64(u.CacheWriteTokens) + nonNegInt64(u.OutputTokens)
	w.cacheReadTokens += nonNegInt64(u.CacheReadTokens)
	if u.CostUSD > 0 && !math.IsNaN(u.CostUSD) && !math.IsInf(u.CostUSD, 0) {
		w.totalCostUSD += u.CostUSD
	}
}

func (w *TrajectoryWatchdog) currentRatiosLocked() (float64, float64) {
	var uncachedRatio, costRatio float64
	if w.opts.MaxTokensPerRun > 0 {
		uncachedRatio = float64(w.uncachedTokens) / float64(w.opts.MaxTokensPerRun)
	}
	if w.opts.MaxCostUSD > 0 {
		costRatio = w.totalCostUSD / w.opts.MaxCostUSD
	}
	return uncachedRatio, costRatio
}

func (w *TrajectoryWatchdog) currentSnapshotLocked() WatchdogDecision {
	uncachedRatio, costRatio := w.currentRatiosLocked()
	return WatchdogDecision{
		Triggered:       false,
		Reason:          WatchdogReasonNone,
		Action:          WatchdogActionNone,
		UncachedTokens:  w.uncachedTokens,
		CacheReadTokens: w.cacheReadTokens,
		UncachedRatio:   uncachedRatio,
		CostUSD:         w.totalCostUSD,
		CostRatio:       costRatio,
		TurnCount:       w.turnCount,
		FileEditCount:   w.fileEditCount,
		EventsObserved:  w.eventsObserved,
	}
}

func (w *TrajectoryWatchdog) buildTripDecisionLocked(reason WatchdogReason, checkHash string, checkCount int) WatchdogDecision {
	action := resolveWatchdogAction(w.opts.Config, w.opts.AlreadyEscalated, w.opts.CurrentTier)
	uncachedRatio, costRatio := w.currentRatiosLocked()

	dec := WatchdogDecision{
		Triggered:         true,
		Reason:            reason,
		Action:            action,
		CheckHash:         checkHash,
		CheckFailureCount: checkCount,
		UncachedTokens:    w.uncachedTokens,
		CacheReadTokens:   w.cacheReadTokens,
		UncachedRatio:     uncachedRatio,
		CostUSD:           w.totalCostUSD,
		CostRatio:         costRatio,
		TurnCount:         w.turnCount,
		FileEditCount:     w.fileEditCount,
		EventsObserved:    w.eventsObserved,
	}
	dec.Summary = formatWatchdogSummary(w.opts.RunID, dec, w.opts.MaxTokensPerRun, w.opts.MaxCostUSD, w.maxZeroEditRatio)
	return dec
}

func (w *TrajectoryWatchdog) buildThreatTripDecisionLocked(match ThreatMatch) WatchdogDecision {
	uncachedRatio, costRatio := w.currentRatiosLocked()
	threatCopy := match
	dec := WatchdogDecision{
		Triggered:       true,
		Reason:          WatchdogReasonThreatDetected,
		Action:          WatchdogActionTerminatePolicy,
		Threat:          &threatCopy,
		UncachedTokens:  w.uncachedTokens,
		CacheReadTokens: w.cacheReadTokens,
		UncachedRatio:   uncachedRatio,
		CostUSD:         w.totalCostUSD,
		CostRatio:       costRatio,
		TurnCount:       w.turnCount,
		FileEditCount:   w.fileEditCount,
		EventsObserved:  w.eventsObserved,
	}
	dec.Summary = formatWatchdogSummary(w.opts.RunID, dec, w.opts.MaxTokensPerRun, w.opts.MaxCostUSD, w.maxZeroEditRatio)
	return dec
}

func resolveWatchdogAction(cfg config.TrajectoryWatchdogConfig, alreadyEscalated bool, currentTier string) WatchdogAction {
	tier := strings.ToLower(strings.TrimSpace(currentTier))
	if cfg.EscalateModelOnce && !alreadyEscalated && tier != "frontier" {
		return WatchdogActionEscalateModel
	}
	return WatchdogActionNeedsHumanInput
}

func formatWatchdogSummary(runID string, dec WatchdogDecision, maxTokens int64, maxCostUSD, maxRatio float64) string {
	target := strings.TrimSpace(runID)
	if target == "" {
		target = "run"
	}
	switch dec.Reason {
	case WatchdogReasonThreatDetected:
		if dec.Threat != nil {
			return fmt.Sprintf(
				"aborted %s on behavioral threat %s (%s): %s; action=%s",
				target, dec.Threat.RuleID, dec.Threat.Category, dec.Threat.Description, dec.Action,
			)
		}
		return fmt.Sprintf("aborted %s on behavioral threat; action=%s", target, dec.Action)
	case WatchdogReasonIdenticalCheckFailures:
		return fmt.Sprintf(
			"aborted %s after %d identical failing factory-check runs (hash=%s); action=%s",
			target, dec.CheckFailureCount, dec.CheckHash, dec.Action,
		)
	case WatchdogReasonZeroEditTokenBurn:
		return fmt.Sprintf(
			"aborted %s after %d turns with 0 file edits: uncached token ratio %.2f (%d/%d) > %.2f; action=%s",
			target, dec.TurnCount, dec.UncachedRatio, dec.UncachedTokens, maxTokens, maxRatio, dec.Action,
		)
	case WatchdogReasonZeroEditCostBurn:
		return fmt.Sprintf(
			"aborted %s after %d turns with 0 file edits: cost ratio %.2f ($%.4f/$%.4f) > %.2f; action=%s",
			target, dec.TurnCount, dec.CostRatio, dec.CostUSD, maxCostUSD, maxRatio, dec.Action,
		)
	case WatchdogReasonNone:
		return fmt.Sprintf("watchdog did not trigger for %s; action=%s", target, dec.Action)
	default:
		return fmt.Sprintf("watchdog triggered for %s; action=%s", target, dec.Action)
	}
}

func nonNegInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
