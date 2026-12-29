// Package reviewservice implements the Tier-2 local Review Service supporting
// both Path B (in-process ReviewServicePort calls from factory) and Path A
// (non-factory PR reviews backed by review.river_* queues, trust_policy
// enforcement, neutral Check Runs with Commit Status fallback, inline PR review
// 422 fallback, idempotent <!-- factory-review:v1 --> comments, and feedback
// rating persistence under review_role).
package reviewservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	// ReviewMarker is the canonical HTML marker used for idempotent Path A PR comments.
	ReviewMarker = "<!-- factory-review:v1 -->"
	// DefaultCheckRunName is the default GitHub Check Run name for Path A reviews.
	DefaultCheckRunName = "factory-review"
	// DefaultCommitStatusContext is the default Commit Status context in PAT/fallback mode.
	DefaultCommitStatusContext = "factory-review"
	// DefaultMaxReviewsPerHour bounds Path A reviews per repository per hour when unconfigured.
	DefaultMaxReviewsPerHour = 10
	// DefaultMaxCostUSDPerDay bounds Path A USD spend per repository per UTC day when unconfigured.
	DefaultMaxCostUSDPerDay = 10.0
	// DefaultPathAReservationUSD is the pre-flight budget hold for a Path A PR review.
	DefaultPathAReservationUSD = 1.00
	// DefaultPathBReservationUSD is the pre-flight budget hold for a Path B local review.
	DefaultPathBReservationUSD = 1.00
	// DefaultReservationTTL is the budget hold TTL for review runs.
	DefaultReservationTTL = 15 * time.Minute
	// DefaultPathAModel is the default model alias used for Path A reviews.
	DefaultPathAModel = "standard"
	// DefaultGroundingLineTolerance is the default line tolerance for $0 grounding verification.
	DefaultGroundingLineTolerance = 3
	// DefaultPathARuntime is the fail-closed default runtime for Path A untrusted test execution.
	DefaultPathARuntime = "docker"
	// DefaultOptInLabel is the label required when trust_policy is "label_opt_in".
	DefaultOptInLabel = "factory:review"
	// LabelChangesRequested is applied on PAT self-review fallback when changes are requested.
	LabelChangesRequested = "factory:changes-requested"
	// LabelReviewApproved is applied on PAT self-review fallback when review approves.
	LabelReviewApproved = "factory:review-approved"
	// PathAReviewJobKind is the canonical River job kind stored in review.river_job.
	PathAReviewJobKind = "review.path_a_pr"
)

var (
	// ErrPublicRepoDisabled is returned when a public repo is reviewed while allow_public_repos is false.
	ErrPublicRepoDisabled = errors.New("reviewservice: public repository reviews are disabled (allow_public_repos=false)")
	// ErrTrustPolicyDenied is returned when a Path A PR fails trust_policy authorization.
	ErrTrustPolicyDenied = errors.New("reviewservice: trust_policy denied external PR review")
	// ErrFactoryAuthoredPR is returned when Path A encounters a Factory-authored PR (loop prevention).
	ErrFactoryAuthoredPR = errors.New("reviewservice: skipping factory-authored PR")
	// ErrPathATestsDisabled is returned when Path A test execution is requested while disabled.
	ErrPathATestsDisabled = errors.New("reviewservice: Path A test execution is disabled by default")
	// ErrPathATestsUnsafeRuntime is returned when Path A test execution is configured on unsafe docker runtime.
	ErrPathATestsUnsafeRuntime = errors.New("reviewservice: Path A test execution requires non-docker sandbox runtime (e.g. runsc)")
	// ErrHourlyLimitExceeded is returned when a repo exceeds its hourly Path A review cap.
	ErrHourlyLimitExceeded = errors.New("reviewservice: hourly Path A review limit exceeded")
	// ErrDailyBudgetExceeded is returned when a repo exceeds its daily Path A USD cap.
	ErrDailyBudgetExceeded = errors.New("reviewservice: daily Path A review budget exceeded")
	// ErrDuplicateReview is returned when a review with the same idempotency_key already exists.
	ErrDuplicateReview = errors.New("reviewservice: review already recorded for idempotency key")
	// ErrNotFound is returned when a requested review record does not exist.
	ErrNotFound = errors.New("reviewservice: record not found")
	// ErrStoreRequired is returned when a Service is constructed without a Store.
	ErrStoreRequired = errors.New("reviewservice: store is required")
	// ErrInvalidRequest is returned when a review or feedback request is missing required fields.
	ErrInvalidRequest = errors.New("reviewservice: invalid request")
)

// PathATestRunner executes optional Path A Tier-0 verification commands inside an
// isolated sandbox (only invoked when explicitly enabled AND runtime != "docker").
type PathATestRunner interface {
	RunTier0Tests(ctx context.Context, req PathATestRequest) (PathATestResult, error)
}

// PathATestRequest carries parameters for an opt-in isolated Path A test run.
type PathATestRequest struct {
	Repo    forge.RepoID
	PRNum   int64
	BaseSHA string
	HeadSHA string
	RunID   string
}

// PathATestResult captures the output of an opt-in isolated Path A test run.
type PathATestResult struct {
	Passed   bool
	SARIF    string
	Summary  string
	ExitCode int
}

// PathAEnqueuer enqueues durable Path A review jobs onto review.river_*.
type PathAEnqueuer interface {
	EnqueuePathAReview(ctx context.Context, req PathAReviewRequest) (int64, error)
}

// SnapshotReaderFactory constructs a FileSnapshotReader for a Path A PR review.
type SnapshotReaderFactory func(ctx context.Context, req PathAReviewRequest, pr forge.PullRequest) (reviewengine.FileSnapshotReader, error)

// PRReviewRecord mirrors a row in review.pr_reviews (0001_slice2_core.sql).
type PRReviewRecord struct {
	ReviewID        string
	IdempotencyKey  string
	Repo            string
	IssueNumber     *int64
	PRNumber        *int64
	HeadSHA         string
	OverallSeverity string
	Decision        string
	CreatedAt       time.Time
}

// VerdictRecord mirrors a row in review.verdicts (0002_slice3_review.sql).
type VerdictRecord struct {
	VerdictID        string
	ReviewID         string
	IdempotencyKey   string
	Repo             string
	IssueNumber      *int64
	PRNumber         *int64
	Mode             string
	BaseSHA          string
	HeadSHA          string
	RiskTier         string
	RiskScore        int
	OverallSeverity  string
	Decision         string
	SameFamily       bool
	LensesRun        []string
	CostUSD          float64
	InputTokens      int64
	CachedTokens     int64
	CacheWriteTokens int64
	OutputTokens     int64
	PromptHash       string
	PayloadJSON      json.RawMessage
	CreatedAt        time.Time
}

// FindingRecord mirrors a row in review.findings (0002_slice3_review.sql).
// IsOmission is derived from FindingType == "omission" (GENERATED ALWAYS AS STORED in Postgres).
type FindingRecord struct {
	FindingID       string
	VerdictID       string
	ExternalID      string
	Fingerprint     string
	Lens            string
	Severity        string
	FindingType     string
	IsOmission      bool
	BreaksAC        bool
	ACID            string
	File            string
	Line            int
	Title           string
	Message         string
	Evidence        string
	SuggestedFix    string
	Grounded        bool
	GroundingStatus string
	CreatedAt       time.Time
}

// FeedbackRatingRecord mirrors a row in review.feedback_ratings (0002_slice3_review.sql).
type FeedbackRatingRecord struct {
	RatingID       string
	ReviewID       string
	VerdictID      *string
	FindingID      *string
	IdempotencyKey string
	Fingerprint    string
	Rating         string
	Rater          string
	CommentRef     string
	CommentBody    string
	CreatedAt      time.Time
}

// Store defines least-privilege persistence for the review schema (review_role).
type Store interface {
	GetPRReviewByKey(ctx context.Context, idempotencyKey string) (PRReviewRecord, bool, error)
	SaveReviewBundle(ctx context.Context, review PRReviewRecord, verdict VerdictRecord, findings []FindingRecord) (created bool, err error)
	GetVerdictByKey(ctx context.Context, idempotencyKey string) (VerdictRecord, bool, error)
	ListFindingsByVerdict(ctx context.Context, verdictID string) ([]FindingRecord, error)
	SaveFeedbackRating(ctx context.Context, rec FeedbackRatingRecord) (created bool, err error)
	ListFeedbackRatingsByReview(ctx context.Context, reviewID string) ([]FeedbackRatingRecord, error)
	CountReviewsSince(ctx context.Context, repo string, since time.Time) (int64, error)
	SumSpendSince(ctx context.Context, repo string, since time.Time) (float64, error)
	ReadReviewMetrics(ctx context.Context) (core.ReviewMetricsSnapshot, error)
}

// PathAReviewRequest carries inputs for reviewing a non-factory PR (Path A).
type PathAReviewRequest struct {
	Repo                forge.RepoID           `json:"repo"`
	PRNumber            int64                  `json:"pr_number"`
	HeadSHA             string                 `json:"head_sha,omitempty"`
	BaseSHA             string                 `json:"base_sha,omitempty"`
	TriggerActor        string                 `json:"trigger_actor,omitempty"`
	Diff                string                 `json:"diff,omitempty"`
	TouchedFiles        []string               `json:"touched_files,omitempty"`
	TouchedFileContents map[string]string      `json:"touched_file_contents,omitempty"`
	TouchedSymbols      []string               `json:"touched_symbols,omitempty"`
	SkillsText          string                 `json:"skills_text,omitempty"`
	AgentsMD            string                 `json:"agents_md,omitempty"`
	RepoMap             string                 `json:"repo_map,omitempty"`
	Tier0SARIF          string                 `json:"tier0_sarif,omitempty"`
	UntrustedComments   []string               `json:"untrusted_comments,omitempty"`
	RiskInput           reviewengine.RiskInput `json:"risk_input,omitempty"`
	RepoConfig          *config.RepoConfig     `json:"repo_config,omitempty"`
	RunTests            bool                   `json:"run_tests,omitempty"`
	RunID               string                 `json:"run_id,omitempty"`
	WriterModel         string                 `json:"writer_model,omitempty"`
	LensModel           string                 `json:"lens_model,omitempty"`
	CriticModel         string                 `json:"critic_model,omitempty"`
	CriticAltModel      string                 `json:"critic_alt_model,omitempty"`
	ConfiguredProviders map[string]bool        `json:"configured_providers,omitempty"`
	PromptHash          string                 `json:"prompt_hash,omitempty"`
}

// PublishResult summarizes the GitHub publishing actions performed for a Path A review.
type PublishResult struct {
	CheckRunID               int64
	CheckRunName             string
	CheckRunConclusion       string
	UsedCommitStatusFallback bool
	CommitStatusID           int64
	MarkerCommentID          int64
	ReviewID                 int64
	InlineCommentsPosted     int
	FoldedFindingsCount      int
	UsedInline422Fallback    bool
	UsedSelfReviewFallback   bool
	SelfReviewLabel          string
	SummaryBody              string
}

// PathAReviewResult captures the outcome of a Path A external PR review.
type PathAReviewResult struct {
	IdempotencyKey string
	Verdict        reviewengine.ReviewVerdict
	Publish        PublishResult
	TestResult     *PathATestResult
	ReusedExisting bool
	Skipped        bool
	SkipReason     string
	SkipErr        error
}

// ServiceConfig configures Service for both Path B and Path A reviews.
type ServiceConfig struct {
	// Store persists review.pr_reviews, review.verdicts, review.findings, and review.feedback_ratings.
	Store Store
	// Engine optionally overrides the review engine (primarily for unit tests or custom pipelines).
	Engine reviewengine.ReviewServicePort
	// LLM is used when constructing the default reviewengine.Engine.
	LLM core.LLMCompletionPort
	// Forge provides GitHub/forge PR, diff, check-run, commit-status, and permission operations.
	Forge forge.GitForgePort
	// Tracker provides idempotent marker comment upserts.
	Tracker forge.WorkTrackerPort
	// Budget enforces optional pre-flight reservations and settlements on review_external/factory pools.
	Budget core.BudgetPort
	// Enqueuer optionally submits Path A PR reviews to review.river_* queues.
	Enqueuer PathAEnqueuer
	// DefaultSnapshotReader supplies a fallback FileSnapshotReader for Path B
	// when Engine is nil and LLM is configured directly.
	DefaultSnapshotReader reviewengine.FileSnapshotReader
	// SnapshotReaderFactory constructs a FileSnapshotReader for Path A grounding verification.
	SnapshotReaderFactory SnapshotReaderFactory
	// TestRunner optionally executes isolated Path A Tier-0 tests when explicitly enabled.
	TestRunner PathATestRunner
	// Redactor scrubs secrets from all posted summaries, comments, and persisted text.
	Redactor *secretclassifier.Classifier
	// Clock supplies deterministic timestamps (defaults to UTC wall clock).
	Clock core.Clock
	// IDGen generates deterministic record IDs (defaults to atomic monotonic counter).
	IDGen core.IDGen
	// Logger receives structured audit logs.
	Logger *slog.Logger
	// AllowPublicRepos controls whether public repositories may be reviewed (default false, fail-closed).
	AllowPublicRepos bool
	// PathARuntime specifies the Path A container runtime (default "docker", refusing RunTier0Tests).
	PathARuntime string
	// AllowPathATests is the daemon-level latch allowing opt-in Path A test execution (default false).
	AllowPathATests bool
	// UseCommitStatusFallback forces Commit Status API instead of Check Runs (e.g., PAT mode).
	UseCommitStatusFallback bool
	// CheckRunName overrides DefaultCheckRunName.
	CheckRunName string
	// CommitStatusContext overrides DefaultCommitStatusContext.
	CommitStatusContext string
	// FactoryBotLogins lists bot logins authored by Factory itself for Path A loop prevention.
	FactoryBotLogins []string
	// DefaultRepoConfig supplies baseline RepoConfig when PathAReviewRequest.RepoConfig is nil.
	DefaultRepoConfig config.RepoConfig
	// MaxReviewsPerHour caps Path A reviews per repo per hour (clamped with repo config).
	MaxReviewsPerHour int
	// MaxCostUSDPerDay caps Path A spend per repo per UTC day (clamped with repo config).
	MaxCostUSDPerDay float64
	// ReservationUSD overrides default pre-flight budget holds when > 0.
	ReservationUSD float64
	// ReservationTTL overrides DefaultReservationTTL when > 0.
	ReservationTTL time.Duration
	// PrimerConfig tunes Lens-1 cache-primer stagger when using the default reviewengine.Engine.
	PrimerConfig reviewengine.PrimerConfig
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

type monotonicIDGen struct {
	prefix string
	seq    atomic.Uint64
}

func (g *monotonicIDGen) NextID() string {
	n := g.seq.Add(1)
	if g.prefix == "" {
		return fmt.Sprintf("rev-%d", n)
	}
	return fmt.Sprintf("%s-%d", g.prefix, n)
}

func ptrInt64(v int) *int64 {
	if v <= 0 {
		return nil
	}
	n := int64(v)
	return &n
}
