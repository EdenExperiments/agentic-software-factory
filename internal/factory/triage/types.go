// Package triage implements the $0.05 1-shot Pre-Write Ambiguity Triage Gate
// and opt-in lightweight Spec Enrichment using pkg/core.LLMCompletionPort and
// pkg/agentspecs prompt builders.
package triage

import (
	"errors"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// DefaultMaxCostUSD is the default hard per-call cost ceiling for 1-shot pre-write triage.
	DefaultMaxCostUSD = 0.05

	// DefaultMaxTokens bounds output size for standard ambiguity triage completions.
	DefaultMaxTokens = 1024

	// DefaultLightweightMaxTokens bounds output size for lightweight spec enrichment completions.
	DefaultLightweightMaxTokens = 2048

	// DefaultTimeout bounds a single pre-write triage LLM call.
	DefaultTimeout = 45 * time.Second

	// DefaultModelAlias is the default model alias when none is configured.
	DefaultModelAlias = "fast"
)

// Decision is the triage gate outcome.
type Decision string

const (
	// DecisionProceed allows the task to advance to writing after post-triage checks.
	DecisionProceed Decision = "proceed"
	// DecisionNeedsHumanInput pauses the episode cleanly in needs_human_input.
	DecisionNeedsHumanInput Decision = "needs_human_input"
)

// Risk tiers recognized by triage prompts and approval policy.
const (
	RiskLow      = "low"
	RiskMedium   = "medium"
	RiskHigh     = "high"
	RiskCritical = "critical"
)

// Sentinel errors returned by the triage gate (wrapped with workflow.WorkflowError where applicable).
var (
	ErrInvalidRequest           = errors.New("triage: invalid request")
	ErrLightweightWithoutTriage = errors.New("triage: lightweight mode requires pre-write triage enabled")
	ErrBudgetExceeded           = errors.New("triage: cost cap exceeded")
	ErrLLMFailed                = errors.New("triage: llm completion failed")
	ErrMalformedResponse        = errors.New("triage: malformed structured json response")
	ErrProtectedPathViolation   = errors.New("triage: enriched owning_paths violates protected paths")
	ErrInvalidContract          = errors.New("triage: invalid enriched contract")
)

// Config configures a triage Gate instance.
type Config struct {
	// MaxCostUSD caps spend for a single 1-shot triage call. Values <= 0 default to
	// DefaultMaxCostUSD ($0.05); values > DefaultMaxCostUSD are clamped to DefaultMaxCostUSD.
	MaxCostUSD float64
	// DefaultModelAlias is used when Request.ModelAlias is empty.
	DefaultModelAlias string
	// MaxTokens overrides DefaultMaxTokens for non-lightweight triage calls.
	MaxTokens int
	// LightweightMaxTokens overrides DefaultLightweightMaxTokens for lightweight enrichment.
	LightweightMaxTokens int
	// Timeout overrides DefaultTimeout per triage LLM call.
	Timeout time.Duration
	// Enabled mirrors execution.pre_write_triage.enabled when unset on Request.
	Enabled *bool
}

// ConfigFromRepoConfig builds a triage Gate Config from a repository's /factory.yml config.
func ConfigFromRepoConfig(cfg config.RepoConfig) Config {
	enabled := cfg.Execution.PreWriteTriage.Enabled
	return Config{
		MaxCostUSD:        DefaultMaxCostUSD,
		DefaultModelAlias: strings.TrimSpace(cfg.Execution.PreWriteTriage.Model),
		Timeout:           DefaultTimeout,
		Enabled:           &enabled,
	}
}

// Request provides inputs for a single Pre-Write Ambiguity Triage or lightweight
// Spec Enrichment evaluation.
type Request struct {
	// Mode selects the issue contract mode: "form" (default), "strict", or "lightweight".
	Mode string
	// Enabled overrides Config.Enabled when non-nil.
	Enabled *bool
	// ModelAlias overrides Config.DefaultModelAlias (typically resolved via factoryd.yaml).
	ModelAlias string
	// RiskFloor is the configured execution.pre_write_triage.risk_floor value.
	RiskFloor string
	// EstimatedRiskTier is the caller's deterministic pre-triage risk tier (low|medium|high|critical).
	// In lightweight mode, the effective risk tier cannot be downgraded below this floor.
	EstimatedRiskTier string
	// AllowedChangeLabels lists repo-allowed change:* labels for prompt grounding.
	AllowedChangeLabels []string
	// ProtectedPaths lists extra repo-configured protected path patterns merged with
	// config.DefaultProtectedPaths() when validating lightweight enriched owning_paths.
	ProtectedPaths []string
	// Task holds the parsed task spec and untrusted issue/comment payload.
	Task agentspecs.TaskSpec
	// RepoMap holds code-intelligence context produced by internal/codeintel.ExtractRepoMap.
	RepoMap agentspecs.RepoMap
	// Skills lists candidate portable SKILL.md docs to filter into the static prefix.
	Skills       []agentspecs.SkillDoc
	SkillInclude []string
	SkillExclude []string
	// ApprovedSnapshotHash is the task's previously approved proposal snapshot hash, if any.
	// When non-empty and matching the current issue/proposal snapshot hash, triage is skipped.
	ApprovedSnapshotHash string
	// IssueSnapshotHash optionally supplies workflow.SnapshotHash(title, body).
	// If empty, it is computed directly from Task.Title and Task.Body.
	IssueSnapshotHash string
	// MaxCostUSD optionally lowers the per-call cap further (never raises above Gate's ceiling).
	MaxCostUSD float64
	// RemainingBudgetUSD optionally limits triage spend to the task's remaining budget.
	RemainingBudgetUSD *float64
	// Metadata forwarded to pkg/core.LLMCompletionRequest for metering and tracing.
	RunID        string
	RepoFullName string
	TaskKey      string
	Pool         core.BudgetPool
	ClaimEpoch   int64
}

// SynthesizedSpec is the canonical JSON-serializable enrichment proposal emitted
// in lightweight mode and bound to ProposalSnapshotHash for /factory approve.
type SynthesizedSpec struct {
	SchemaVersion      string                         `json:"schema_version"`
	BaseSHA            string                         `json:"base_sha,omitempty"`
	IssueSnapshotHash  string                         `json:"issue_snapshot_hash"`
	ChangeLabel        string                         `json:"change_label,omitempty"`
	ChangeType         string                         `json:"change_type,omitempty"`
	Summary            string                         `json:"summary"`
	OwningPaths        []string                       `json:"owning_paths"`
	AcceptanceCriteria []workflow.AcceptanceCriterion `json:"acceptance_criteria"`
	Verify             []string                       `json:"verify"`
	OutOfScope         []string                       `json:"out_of_scope"`
	RiskTier           string                         `json:"risk_tier"`
	RiskReasons        []string                       `json:"risk_reasons,omitempty"`
}

// Result describes the outcome of a Pre-Write Ambiguity Triage or lightweight
// Spec Enrichment evaluation.
type Result struct {
	Decision             Decision               `json:"decision"`
	Mode                 string                 `json:"mode"`
	Skipped              bool                   `json:"skipped,omitempty"`
	SkipReason           string                 `json:"skip_reason,omitempty"`
	RequiresApproval     bool                   `json:"requires_approval,omitempty"`
	Summary              string                 `json:"summary,omitempty"`
	AmbiguityReasons     []string               `json:"ambiguity_reasons,omitempty"`
	ClarifyingQuestions  []string               `json:"clarifying_questions,omitempty"`
	ClarificationSummary string                 `json:"clarification_summary,omitempty"`
	PredictedPaths       []string               `json:"predicted_paths,omitempty"`
	RiskTier             string                 `json:"risk_tier,omitempty"`
	RiskReasons          []string               `json:"risk_reasons,omitempty"`
	EnrichedContract     *workflow.TaskContract `json:"enriched_contract,omitempty"`
	LockedOwningPaths    []string               `json:"locked_owning_paths,omitempty"`
	RejectedPaths        []string               `json:"rejected_paths,omitempty"`
	ProposalSnapshotHash string                 `json:"proposal_snapshot_hash,omitempty"`
	SynthesizedSpecJSON  []byte                 `json:"synthesized_spec_json,omitempty"`
	IssueSnapshotHash    string                 `json:"issue_snapshot_hash,omitempty"`
	PromptHash           string                 `json:"prompt_hash,omitempty"`
	CacheKey             string                 `json:"cache_key,omitempty"`
	Model                string                 `json:"model,omitempty"`
	Provider             string                 `json:"provider,omitempty"`
	CacheApplied         bool                   `json:"cache_applied,omitempty"`
	Usage                core.LLMUsage          `json:"usage"`
}

// ClaimOverlap identifies an active claim whose locked owning_paths intersect the
// proposed post-triage owning_paths.
type ClaimOverlap struct {
	TaskID string
	Pairs  []workflow.PathOverlap
}

// ShouldRun reports whether Pre-Write Triage should run for the given contract mode,
// risk tier, configured risk floor, enabled flag, and prior approval state.
// Form mode remains default when mode is empty; lightweight mode requires enabled=true.
func ShouldRun(mode, riskTier, riskFloor string, enabled, approved bool) bool {
	if approved {
		return false
	}
	if !enabled {
		return false
	}
	normMode := normalizeMode(mode)
	if normMode == agentspecs.TriageModeLightweight {
		return true
	}
	return riskAtLeast(riskTier, riskFloor)
}

// CheckActiveClaimOverlap checks whether proposed owning_paths intersect any other
// task's active claim, reusing workflow.OwningPathsOverlap.
func CheckActiveClaimOverlap(proposed []string, active []workflow.ActiveClaim, excludeTaskID string) (bool, []ClaimOverlap) {
	var overlaps []ClaimOverlap
	for _, claim := range active {
		if excludeTaskID != "" && claim.TaskID == excludeTaskID {
			continue
		}
		if hit, pairs := workflow.OwningPathsOverlap(proposed, claim.OwningPaths); hit {
			overlaps = append(overlaps, ClaimOverlap{
				TaskID: claim.TaskID,
				Pairs:  pairs,
			})
		}
	}
	return len(overlaps) > 0, overlaps
}
