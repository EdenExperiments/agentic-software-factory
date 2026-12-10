// Package core defines pure Tier-0 domain types and cross-service port interfaces.
package core

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

// Clock provides the current time so Tier-0 domain logic remains deterministic.
type Clock interface {
	Now() time.Time
}

// FixedClock is a deterministic Clock implementation for unit tests and replay.
type FixedClock struct {
	Time time.Time
}

// Now returns the fixed timestamp.
func (c FixedClock) Now() time.Time {
	return c.Time
}

// IDGen generates unique identifiers without direct RNG or OS dependencies in Tier 0.
type IDGen interface {
	NextID() string
}

// DaemonState represents the operational lifecycle state of factoryd.
type DaemonState string

const (
	DaemonStateRunning  DaemonState = "running"
	DaemonStatePaused   DaemonState = "paused"
	DaemonStateDraining DaemonState = "draining"
)

// IsValid reports whether s is a recognized DaemonState.
func (s DaemonState) IsValid() bool {
	switch s {
	case DaemonStateRunning, DaemonStatePaused, DaemonStateDraining:
		return true
	default:
		return false
	}
}

// OpsStatePort exposes and updates the daemon's operational state.
type OpsStatePort interface {
	State(ctx context.Context) (DaemonState, error)
	SetState(ctx context.Context, state DaemonState, reason string) error
}

// BudgetPool identifies which budget partition a reservation or settlement targets.
type BudgetPool string

const (
	BudgetPoolFactory        BudgetPool = "factory"
	BudgetPoolReviewExternal BudgetPool = "review_external"
)

// IsValid reports whether p is a recognized BudgetPool.
func (p BudgetPool) IsValid() bool {
	switch p {
	case BudgetPoolFactory, BudgetPoolReviewExternal:
		return true
	default:
		return false
	}
}

// BudgetReserveRequest describes a pre-flight budget hold request.
type BudgetReserveRequest struct {
	RunID             string
	RepoFullName      string
	TaskKey           string
	Pool              BudgetPool
	ClaimEpoch        int64
	AmountUSD         float64
	TaskCapUSD        float64
	RepoDailyCapUSD   float64
	GlobalDailyCapUSD float64
	TTL               time.Duration
}

// BudgetReserveResult reports the outcome of a budget reservation attempt.
type BudgetReserveResult struct {
	ReservationID string
	Allowed       bool
	Reason        string
	RemainingUSD  float64
}

// BudgetSettleRequest finalizes a budget reservation with actual metered spend.
type BudgetSettleRequest struct {
	ReservationID string
	RunID         string
	ClaimEpoch    int64
	ActualUSD     float64
}

// BudgetPort manages atomic budget reservations, settlements, and releases.
type BudgetPort interface {
	CanReserve(ctx context.Context, req BudgetReserveRequest) (bool, error)
	Reserve(ctx context.Context, req BudgetReserveRequest) (BudgetReserveResult, error)
	Settle(ctx context.Context, req BudgetSettleRequest) error
	Release(ctx context.Context, reservationID string, claimEpoch int64) error
}

// BudgetLeaseRenewer extends the TTL of an active budget reservation during long runs.
type BudgetLeaseRenewer interface {
	Renew(ctx context.Context, reservationID string, claimEpoch int64, ttl time.Duration) error
}

// ArtifactStorePort persists and reads redacted per-run artifacts.
type ArtifactStorePort interface {
	WriteArtifact(ctx context.Context, repoFullName, runID, name string, data []byte) error
	OpenWriter(ctx context.Context, repoFullName, runID, name string) (io.WriteCloser, error)
	ReadArtifact(ctx context.Context, repoFullName, runID, name string) ([]byte, error)
	ListArtifacts(ctx context.Context, repoFullName, runID string) ([]string, error)
}

// LLMUsage records 4-bucket token accounting and metered USD cost for an LLM call.
type LLMUsage struct {
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// LLMCompletionRequest describes a single-shot structured JSON completion request.
type LLMCompletionRequest struct {
	ModelAlias        string          `json:"model_alias"`
	SystemPrompt      string          `json:"system_prompt"`
	StaticPrefix      string          `json:"static_prefix,omitempty"`
	UserPrompt        string          `json:"user_prompt"`
	JSONSchema        json.RawMessage `json:"json_schema,omitempty"`
	CacheKey          string          `json:"cache_key,omitempty"`
	EnablePromptCache bool            `json:"enable_prompt_cache,omitempty"`
	OnHeadersReady    func()          `json:"-"`
	RunID             string          `json:"run_id,omitempty"`
	RepoFullName      string          `json:"repo_full_name,omitempty"`
	TaskKey           string          `json:"task_key,omitempty"`
	Pool              BudgetPool      `json:"pool,omitempty"`
	ClaimEpoch        int64           `json:"claim_epoch,omitempty"`
	MaxTokens         int             `json:"max_tokens,omitempty"`
	Temperature       float64         `json:"temperature,omitempty"`
	Timeout           time.Duration   `json:"timeout,omitempty"`
}

// LLMCompletionResponse contains the structured JSON output and usage from an LLM call.
type LLMCompletionResponse struct {
	RawJSON      json.RawMessage `json:"raw_json"`
	Model        string          `json:"model"`
	Provider     string          `json:"provider,omitempty"`
	Usage        LLMUsage        `json:"usage"`
	FinishReason string          `json:"finish_reason"`
	CacheApplied bool            `json:"cache_applied,omitempty"`
	Aborted      bool            `json:"aborted,omitempty"`
}

// LLMCompletionPort executes single-shot structured JSON completions via llmproxy.
type LLMCompletionPort interface {
	CompleteJSON(ctx context.Context, req LLMCompletionRequest) (LLMCompletionResponse, error)
}

// FactoryMetricsSnapshot summarizes factory economics and queue metrics for Ops.
type FactoryMetricsSnapshot struct {
	ActiveRuns         int     `json:"active_runs"`
	QueuedTasks        int     `json:"queued_tasks"`
	BlockedTasks       int     `json:"blocked_tasks"`
	MergedPRs          int64   `json:"merged_prs"`
	ClosedUnmergedPRs  int64   `json:"closed_unmerged_prs"`
	TotalSpendUSD      float64 `json:"total_spend_usd"`
	FirstPassTier0Rate float64 `json:"first_pass_tier0_rate"`
	CacheHitRate       float64 `json:"cache_hit_rate"`
	CacheWriteRatio    float64 `json:"cache_write_ratio"`
}

// FactoryMetricsReader provides read-only factory metrics to internal/ops.
type FactoryMetricsReader interface {
	ReadFactoryMetrics(ctx context.Context) (FactoryMetricsSnapshot, error)
}

// ReviewMetricsSnapshot summarizes review service metrics for Ops and calibration.
type ReviewMetricsSnapshot struct {
	TotalReviews  int64   `json:"total_reviews"`
	SendBacks     int64   `json:"send_backs"`
	TotalSpendUSD float64 `json:"total_spend_usd"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
	AvgRounds     float64 `json:"avg_rounds"`
}

// ReviewMetricsReader provides read-only review metrics to internal/ops.
type ReviewMetricsReader interface {
	ReadReviewMetrics(ctx context.Context) (ReviewMetricsSnapshot, error)
}
