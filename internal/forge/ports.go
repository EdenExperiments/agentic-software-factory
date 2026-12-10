package forge

import "context"

// GitForgePort abstracts Git-hosting operations (repositories, PRs, reviews, checks, branches).
type GitForgePort interface {
	GetRepository(ctx context.Context, repo RepoID) (Repository, error)
	GetUserPermission(ctx context.Context, repo RepoID, username string) (PermissionLevel, error)
	GetFileContent(ctx context.Context, repo RepoID, path string, ref string) ([]byte, error)

	ListOpenPullRequestsConditional(ctx context.Context, repo RepoID, req ConditionalRequest) (ConditionalResponse[PullRequest], error)
	GetPullRequest(ctx context.Context, repo RepoID, number int64) (PullRequest, error)
	FindOpenPullRequestByHead(ctx context.Context, repo RepoID, head string) (*PullRequest, error)
	CreatePullRequest(ctx context.Context, repo RepoID, input CreatePRInput) (PullRequest, error)
	UpdatePullRequest(ctx context.Context, repo RepoID, number int64, title, body, base *string) (PullRequest, error)
	MarkPRReadyForReview(ctx context.Context, repo RepoID, number int64, nodeID string) error
	ClosePullRequest(ctx context.Context, repo RepoID, number int64) error
	DeleteBranch(ctx context.Context, repo RepoID, branch string) error

	ListPRReviews(ctx context.Context, repo RepoID, number int64) ([]Review, error)
	ListPRReviewCommentsConditional(ctx context.Context, repo RepoID, req ConditionalRequest) (ConditionalResponse[Comment], error)
	SubmitPRReview(ctx context.Context, repo RepoID, number int64, input PRReviewInput) (Review, error)
	GetPRDiff(ctx context.Context, repo RepoID, number int64) (string, error)

	ListCheckRuns(ctx context.Context, repo RepoID, ref string) ([]CheckRun, error)
	UpsertCheckRun(ctx context.Context, repo RepoID, input CheckRunInput) (CheckRun, error)
	ListCommitStatuses(ctx context.Context, repo RepoID, ref string) ([]CommitStatus, error)
	CreateCommitStatus(ctx context.Context, repo RepoID, input CommitStatusInput) (CommitStatus, error)

	ResolveCoAuthor(ctx context.Context, login string) (CoAuthor, error)
}

// WorkTrackerPort abstracts issue tracking, comments, labels, timeline events, and blocker graphs.
type WorkTrackerPort interface {
	ListIssuesConditional(ctx context.Context, repo RepoID, req ConditionalRequest) (ConditionalResponse[Issue], error)
	ListIssueCommentsConditional(ctx context.Context, repo RepoID, req ConditionalRequest) (ConditionalResponse[Comment], error)
	GetIssue(ctx context.Context, repo RepoID, number int64) (Issue, error)
	CreateIssue(ctx context.Context, repo RepoID, title, body string, labels []string) (Issue, error)
	CloseIssue(ctx context.Context, repo RepoID, number int64) error
	ListIssueComments(ctx context.Context, repo RepoID, number int64) ([]Comment, error)
	UpsertMarkerComment(ctx context.Context, repo RepoID, number int64, marker string, body string) (Comment, error)
	AddLabels(ctx context.Context, repo RepoID, number int64, labels []string) error
	RemoveLabel(ctx context.Context, repo RepoID, number int64, label string) error

	ListIssueTimeline(ctx context.Context, repo RepoID, number int64) ([]TimelineEvent, error)
	ListBlockedBy(ctx context.Context, repo RepoID, issues []BlockerRef) (map[BlockerRef][]BlockerRef, error)
}

// AlertSourcePort abstracts dependency vulnerability alert streams (e.g., Dependabot).
type AlertSourcePort interface {
	ListDependabotAlertsConditional(ctx context.Context, repo RepoID, req ConditionalRequest) (ConditionalResponse[DependabotAlert], error)
}

// CodeQualityPort abstracts code scanning / static analysis alert streams (e.g., CodeQL).
type CodeQualityPort interface {
	ListCodeQualityAlerts(ctx context.Context, repo RepoID, ref string) ([]CodeQualityAlert, error)
}
