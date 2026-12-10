// Package forge defines split forge port interfaces and normalized domain types
// shared across GitHub adapters, in-memory fakes, ingress, and orchestrators.
package forge

import (
	"fmt"
	"strings"
	"time"
)

// RepoID identifies a repository by owner and name.
type RepoID struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

// String returns the canonical "owner/name" representation.
func (r RepoID) String() string {
	if r.Owner == "" && r.Name == "" {
		return ""
	}
	return r.Owner + "/" + r.Name
}

// ParseRepoID parses a canonical "owner/name" repository identifier.
func ParseRepoID(fullName string) (RepoID, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(fullName), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return RepoID{}, fmt.Errorf("invalid repository id %q: expected owner/name", fullName)
	}
	return RepoID{Owner: owner, Name: name}, nil
}

// Visibility describes repository visibility on the forge.
type Visibility string

const (
	VisibilityPublic   Visibility = "public"
	VisibilityPrivate  Visibility = "private"
	VisibilityInternal Visibility = "internal"
)

// Repository holds normalized repository metadata.
type Repository struct {
	ID            RepoID     `json:"id"`
	FullName      string     `json:"full_name"`
	DefaultBranch string     `json:"default_branch"`
	Private       bool       `json:"private"`
	Visibility    Visibility `json:"visibility"`
	Archived      bool       `json:"archived"`
	CloneURL      string     `json:"clone_url,omitempty"`
}

// User represents a forge user or bot account.
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type,omitempty"`
	Email string `json:"email,omitempty"`
}

// PermissionLevel represents a collaborator's permission level on a repository.
type PermissionLevel string

const (
	PermissionNone     PermissionLevel = "none"
	PermissionRead     PermissionLevel = "read"
	PermissionTriage   PermissionLevel = "triage"
	PermissionWrite    PermissionLevel = "write"
	PermissionMaintain PermissionLevel = "maintain"
	PermissionAdmin    PermissionLevel = "admin"
)

// HasWriteAccess reports whether the permission level grants write or higher access.
// PermissionTriage, PermissionRead, and PermissionNone are explicitly rejected.
func (p PermissionLevel) HasWriteAccess() bool {
	switch p {
	case PermissionWrite, PermissionMaintain, PermissionAdmin:
		return true
	case PermissionTriage, PermissionRead, PermissionNone:
		return false
	default:
		return false
	}
}

// Issue represents a normalized forge issue (or PR item returned by issues endpoints).
type Issue struct {
	ID            int64      `json:"id"`
	NodeID        string     `json:"node_id,omitempty"`
	Number        int64      `json:"number"`
	Title         string     `json:"title"`
	Body          string     `json:"body"`
	State         string     `json:"state"`
	Author        User       `json:"user"`
	Labels        []string   `json:"labels,omitempty"`
	Assignees     []User     `json:"assignees,omitempty"`
	IsPullRequest bool       `json:"is_pull_request,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	ClosedAt      *time.Time `json:"closed_at,omitempty"`
	HTMLURL       string     `json:"html_url,omitempty"`
}

// PullRequest represents a normalized forge pull request.
type PullRequest struct {
	ID             int64      `json:"id"`
	NodeID         string     `json:"node_id,omitempty"`
	Number         int64      `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	State          string     `json:"state"`
	Draft          bool       `json:"draft"`
	Merged         bool       `json:"merged"`
	MergeCommitSHA string     `json:"merge_commit_sha,omitempty"`
	Mergeable      *bool      `json:"mergeable,omitempty"`
	MergeableState string     `json:"mergeable_state,omitempty"`
	HeadRef        string     `json:"head_ref"`
	HeadSHA        string     `json:"head_sha"`
	HeadRepo       string     `json:"head_repo,omitempty"`
	BaseRef        string     `json:"base_ref"`
	BaseSHA        string     `json:"base_sha,omitempty"`
	Author         User       `json:"user"`
	Labels         []string   `json:"labels,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	HTMLURL        string     `json:"html_url,omitempty"`
}

// Comment represents an issue comment or pull request review comment.
type Comment struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id,omitempty"`
	IssueNumber int64     `json:"issue_number,omitempty"`
	PRNumber    int64     `json:"pr_number,omitempty"`
	Author      User      `json:"user"`
	Body        string    `json:"body"`
	Path        string    `json:"path,omitempty"`
	Line        int       `json:"line,omitempty"`
	Side        string    `json:"side,omitempty"`
	CommitID    string    `json:"commit_id,omitempty"`
	InReplyTo   int64     `json:"in_reply_to_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	HTMLURL     string    `json:"html_url,omitempty"`
}

// Review represents a pull request review submission.
type Review struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id,omitempty"`
	PRNumber    int64     `json:"pr_number,omitempty"`
	Author      User      `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id,omitempty"`
	SubmittedAt time.Time `json:"submitted_at"`
	HTMLURL     string    `json:"html_url,omitempty"`
}

// CheckRun represents a GitHub-style check run on a commit.
type CheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	HeadSHA     string     `json:"head_sha"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	Title       string     `json:"title,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	DetailsURL  string     `json:"details_url,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// CommitStatus represents a legacy commit status on a commit SHA.
type CommitStatus struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"`
	Context     string    `json:"context"`
	Description string    `json:"description,omitempty"`
	TargetURL   string    `json:"target_url,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// TimelineEvent represents an issue or pull request timeline event.
type TimelineEvent struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	Actor     User      `json:"actor"`
	Label     string    `json:"label,omitempty"`
	CommitID  string    `json:"commit_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// BlockerRef identifies a blocking issue reference, supporting cross-repo blockers.
type BlockerRef struct {
	Repo        RepoID `json:"repo"`
	IssueNumber int64  `json:"issue_number"`
	State       string `json:"state,omitempty"`
	Title       string `json:"title,omitempty"`
}

// CoAuthor represents a resolved co-author identity for git trailers.
type CoAuthor struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// ConditionalRequest carries ETag and high-water cursor state for conditional polling.
type ConditionalRequest struct {
	ETag        string     `json:"etag,omitempty"`
	HighWaterAt *time.Time `json:"high_water_at,omitempty"`
}

// ConditionalResponse wraps a conditional poll result with updated ETag and poll interval hints.
type ConditionalResponse[T any] struct {
	Items        []T        `json:"items,omitempty"`
	NotModified  bool       `json:"not_modified"`
	ETag         string     `json:"etag,omitempty"`
	PollInterval int        `json:"poll_interval_seconds,omitempty"`
	MaxUpdatedAt *time.Time `json:"max_updated_at,omitempty"`
}

// CreatePRInput defines parameters for creating a pull request.
type CreatePRInput struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft"`
}

// InlineComment defines a line-anchored pull request review comment.
type InlineComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"`
	Body string `json:"body"`
}

// PRReviewInput defines parameters for submitting a pull request review.
type PRReviewInput struct {
	CommitID string          `json:"commit_id,omitempty"`
	Event    string          `json:"event"`
	Body     string          `json:"body"`
	Comments []InlineComment `json:"comments,omitempty"`
}

// CheckRunInput defines parameters for creating or updating a check run.
type CheckRunInput struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Text       string `json:"text,omitempty"`
	DetailsURL string `json:"details_url,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
}

// CommitStatusInput defines parameters for creating a commit status.
type CommitStatusInput struct {
	SHA         string `json:"sha"`
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description,omitempty"`
	TargetURL   string `json:"target_url,omitempty"`
}

// DependabotAlert represents a normalized Dependabot security alert.
type DependabotAlert struct {
	Number          int64     `json:"number"`
	State           string    `json:"state"`
	Severity        string    `json:"severity"`
	Ecosystem       string    `json:"ecosystem"`
	PackageName     string    `json:"package_name"`
	ManifestPath    string    `json:"manifest_path"`
	CVE             string    `json:"cve,omitempty"`
	GHSA            string    `json:"ghsa,omitempty"`
	Summary         string    `json:"summary,omitempty"`
	VulnerableRange string    `json:"vulnerable_range,omitempty"`
	PatchedVersion  string    `json:"patched_version,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	HTMLURL         string    `json:"html_url,omitempty"`
}

// CodeQualityAlert represents a normalized code scanning / code quality alert.
type CodeQualityAlert struct {
	Number      int64     `json:"number"`
	RuleID      string    `json:"rule_id"`
	Severity    string    `json:"severity"`
	State       string    `json:"state"`
	ToolName    string    `json:"tool_name,omitempty"`
	Description string    `json:"description,omitempty"`
	FilePath    string    `json:"file_path,omitempty"`
	StartLine   int       `json:"start_line,omitempty"`
	EndLine     int       `json:"end_line,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	HTMLURL     string    `json:"html_url,omitempty"`
}
