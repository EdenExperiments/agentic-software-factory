// Package ingress implements the single-owner 3+1 static-URL conditional GitHub
// poller and HMAC-SHA256 webhook handler.
package ingress

import (
	"context"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

// EventSource identifies whether an ingress DomainEvent originated from polling or webhooks.
type EventSource string

const (
	SourcePoller  EventSource = "poller"
	SourceWebhook EventSource = "webhook"
)

// EventType identifies a normalized ingress domain event.
type EventType string

const (
	EventIssueOpened                   EventType = "issue.opened"
	EventIssueEdited                   EventType = "issue.edited"
	EventIssueLabeled                  EventType = "issue.labeled"
	EventIssueUnlabeled                EventType = "issue.unlabeled"
	EventIssueClosed                   EventType = "issue.closed"
	EventIssueReopened                 EventType = "issue.reopened"
	EventIssueCommentCreated           EventType = "issue_comment.created"
	EventIssueCommentEdited            EventType = "issue_comment.edited"
	EventPullRequestOpened             EventType = "pull_request.opened"
	EventPullRequestSynchronize        EventType = "pull_request.synchronize"
	EventPullRequestLabeled            EventType = "pull_request.labeled"
	EventPullRequestUnlabeled          EventType = "pull_request.unlabeled"
	EventPullRequestReadyForReview     EventType = "pull_request.ready_for_review"
	EventPullRequestMerged             EventType = "pr.merged"
	EventPullRequestClosedUnmerged     EventType = "pr_closed_unmerged"
	EventPullRequestReviewSubmitted    EventType = "pull_request_review.submitted"
	EventPullRequestReviewCommentAdded EventType = "pull_request_review_comment.created"
	EventCheckRunCompleted             EventType = "check_run.completed"
	EventCommitStatusUpdated           EventType = "commit_status.updated"
	EventMergeableStateUpdated         EventType = "mergeable_state.updated"
	EventSlashCommand                  EventType = "slash_command"
)

// DomainEvent is the normalized event emitted by both the 3+1 conditional poller
// and the optional HMAC-SHA256 webhook handler.
type DomainEvent struct {
	ID                string              `json:"id"`
	Type              EventType           `json:"type"`
	Source            EventSource         `json:"source"`
	Repo              forge.RepoID        `json:"repo"`
	IssueNumber       int64               `json:"issue_number,omitempty"`
	PRNumber          int64               `json:"pr_number,omitempty"`
	DeliveryID        string              `json:"delivery_id,omitempty"`
	Actor             forge.User          `json:"actor"`
	Label             string              `json:"label,omitempty"`
	HeadSHA           string              `json:"head_sha,omitempty"`
	BaseRef           string              `json:"base_ref,omitempty"`
	Draft             bool                `json:"draft,omitempty"`
	MergeableState    string              `json:"mergeable_state,omitempty"`
	CheckName         string              `json:"check_name,omitempty"`
	CheckConclusion   string              `json:"check_conclusion,omitempty"`
	CommitStatusState string              `json:"commit_status_state,omitempty"`
	ReviewState       string              `json:"review_state,omitempty"`
	CommentID         int64               `json:"comment_id,omitempty"`
	CommentBody       string              `json:"comment_body,omitempty"`
	Command           *SlashCommand       `json:"command,omitempty"`
	OccurredAt        time.Time           `json:"occurred_at"`
	Issue             *forge.Issue        `json:"issue,omitempty"`
	PullRequest       *forge.PullRequest  `json:"pull_request,omitempty"`
	Comment           *forge.Comment      `json:"comment,omitempty"`
	Review            *forge.Review       `json:"review,omitempty"`
	CheckRun          *forge.CheckRun     `json:"check_run,omitempty"`
	CommitStatus      *forge.CommitStatus `json:"commit_status,omitempty"`
}

// EventSink receives normalized DomainEvents from ingress.
type EventSink interface {
	Emit(ctx context.Context, event DomainEvent) error
}

// BlockedTaskWakeup triggers immediate reverse lookup of tasks blocked on a closed issue or merged PR.
type BlockedTaskWakeup interface {
	WakeBlockedBy(ctx context.Context, repo forge.RepoID, number int64, reason EventType) error
}

// TrackedPR describes an active or tracked pull request monitored by Stream 3.
type TrackedPR struct {
	Repo            forge.RepoID
	Number          int64
	HeadSHA         string
	BaseRef         string
	MergeableState  string
	ChecksCompleted bool
	Active          bool
}

// TrackerStateReader provides read-only visibility into tracked PRs and blocked tasks.
type TrackerStateReader interface {
	IsTrackedPR(ctx context.Context, repo forge.RepoID, number int64) (bool, error)
	HasBlockedTasks(ctx context.Context, repo forge.RepoID) (bool, error)
	ListActivePRs(ctx context.Context, repo forge.RepoID) ([]TrackedPR, error)
}

// ETagCacheEntry stores the conditional polling cursor for a single static-URL stream.
type ETagCacheEntry struct {
	StreamKey           string     `json:"stream_key"`
	ETag                string     `json:"etag,omitempty"`
	HighWaterAt         *time.Time `json:"high_water_at,omitempty"`
	PollIntervalSeconds int        `json:"poll_interval_seconds"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// ETagCacheStore persists conditional ETag and high-water cursors (ops.etag_cache).
type ETagCacheStore interface {
	Get(ctx context.Context, streamKey string) (ETagCacheEntry, bool, error)
	Put(ctx context.Context, entry ETagCacheEntry) error
}

// ProcessedEventStore deduplicates events across tie-break pagination and webhook/poller overlap.
type ProcessedEventStore interface {
	MarkProcessed(ctx context.Context, eventKey string, source EventSource, expiresAt time.Time) (alreadyProcessed bool, err error)
}

// WebhookDedupStore deduplicates webhook deliveries by X-GitHub-Delivery ID (ops.webhook_deliveries).
type WebhookDedupStore interface {
	RecordDelivery(ctx context.Context, deliveryID string, eventType string, expiresAt time.Time) (duplicate bool, err error)
}

// ForgePollerClient defines the read-only GitHub forge operations required by the 3+1 poller.
type ForgePollerClient interface {
	ListIssuesConditional(ctx context.Context, repo forge.RepoID, req forge.ConditionalRequest) (forge.ConditionalResponse[forge.Issue], error)
	ListOpenPullRequestsConditional(ctx context.Context, repo forge.RepoID, req forge.ConditionalRequest) (forge.ConditionalResponse[forge.PullRequest], error)
	GetPullRequest(ctx context.Context, repo forge.RepoID, number int64) (forge.PullRequest, error)
	ListIssueCommentsConditional(ctx context.Context, repo forge.RepoID, req forge.ConditionalRequest) (forge.ConditionalResponse[forge.Comment], error)
	ListPRReviewCommentsConditional(ctx context.Context, repo forge.RepoID, req forge.ConditionalRequest) (forge.ConditionalResponse[forge.Comment], error)
	ListPRReviews(ctx context.Context, repo forge.RepoID, number int64) ([]forge.Review, error)
	ListCheckRuns(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CheckRun, error)
	ListCommitStatuses(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CommitStatus, error)
}

// RetryAfterError may be implemented by forge errors that carry a Retry-After duration.
type RetryAfterError interface {
	error
	RetryAfter() time.Duration
}

func isBlank(s string) bool {
	return len(strings.TrimSpace(s)) == 0
}
