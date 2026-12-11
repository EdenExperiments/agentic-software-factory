// Package fake provides a deterministic, thread-safe in-memory FakeForge
// implementing all four internal/forge ports for unit tests, dry-run execution,
// and ingress poller integration tests.
package fake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

// Operation identifies a FakeForge port operation for call counting and fault injection.
type Operation string

const (
	OpGetRepository                   Operation = "GetRepository"
	OpGetUserPermission               Operation = "GetUserPermission"
	OpGetFileContent                  Operation = "GetFileContent"
	OpListOpenPullRequestsConditional Operation = "ListOpenPullRequestsConditional"
	OpGetPullRequest                  Operation = "GetPullRequest"
	OpFindOpenPullRequestByHead       Operation = "FindOpenPullRequestByHead"
	OpCreatePullRequest               Operation = "CreatePullRequest"
	OpUpdatePullRequest               Operation = "UpdatePullRequest"
	OpMarkPRReadyForReview            Operation = "MarkPRReadyForReview"
	OpClosePullRequest                Operation = "ClosePullRequest"
	OpDeleteBranch                    Operation = "DeleteBranch"
	OpListPRReviews                   Operation = "ListPRReviews"
	OpListPRReviewCommentsConditional Operation = "ListPRReviewCommentsConditional"
	OpSubmitPRReview                  Operation = "SubmitPRReview"
	OpGetPRDiff                       Operation = "GetPRDiff"
	OpListCheckRuns                   Operation = "ListCheckRuns"
	OpUpsertCheckRun                  Operation = "UpsertCheckRun"
	OpListCommitStatuses              Operation = "ListCommitStatuses"
	OpCreateCommitStatus              Operation = "CreateCommitStatus"
	OpResolveCoAuthor                 Operation = "ResolveCoAuthor"
	OpListIssuesConditional           Operation = "ListIssuesConditional"
	OpListIssueCommentsConditional    Operation = "ListIssueCommentsConditional"
	OpGetIssue                        Operation = "GetIssue"
	OpCreateIssue                     Operation = "CreateIssue"
	OpCloseIssue                      Operation = "CloseIssue"
	OpListIssueComments               Operation = "ListIssueComments"
	OpUpsertMarkerComment             Operation = "UpsertMarkerComment"
	OpAddLabels                       Operation = "AddLabels"
	OpRemoveLabel                     Operation = "RemoveLabel"
	OpListIssueTimeline               Operation = "ListIssueTimeline"
	OpListBlockedBy                   Operation = "ListBlockedBy"
	OpListDependabotAlertsConditional Operation = "ListDependabotAlertsConditional"
	OpListCodeQualityAlerts           Operation = "ListCodeQualityAlerts"
)

var (
	// ErrNotFound indicates the requested forge resource does not exist (404).
	ErrNotFound = errors.New("forge resource not found")
	// ErrUnprocessableEntity indicates semantic or validation rejection (422).
	ErrUnprocessableEntity = errors.New("forge unprocessable entity")
	// ErrDuplicateOpenPR indicates an open PR already exists for the same head branch (422).
	ErrDuplicateOpenPR = errors.New("pull request already exists for head branch")
	// ErrInvalidInlineComment indicates an inline PR review comment line failed validation (422).
	ErrInvalidInlineComment = errors.New("inline review comment line could not be resolved")
	// ErrRateLimited indicates rate-limit throttling (429).
	ErrRateLimited = errors.New("forge rate limited")
	// ErrTransient indicates a transient upstream/server failure (5xx/429).
	ErrTransient = errors.New("forge transient failure")
)

// APIError simulates an HTTP/GraphQL forge error response with status code and optional Retry-After.
type APIError struct {
	StatusCode      int
	Code            string
	Message         string
	RetryAfterDelay time.Duration
	Cause           error
}

// NewAPIError constructs an *APIError with the given HTTP status code and message.
func NewAPIError(statusCode int, message string) *APIError {
	return &APIError{
		StatusCode: statusCode,
		Message:    message,
	}
}

// Error formats the APIError with its HTTP status code and message.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("forge api error (status %d): %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("forge api error (status %d)", e.StatusCode)
}

// Unwrap returns the wrapped cause if present.
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is supports matching sentinel errors (ErrNotFound, ErrUnprocessableEntity, ErrRateLimited, ErrTransient).
func (e *APIError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch target {
	case ErrNotFound:
		return e.StatusCode == 404
	case ErrUnprocessableEntity:
		return e.StatusCode == 422
	case ErrRateLimited:
		return e.StatusCode == 429
	case ErrTransient:
		return e.StatusCode == 429 || e.StatusCode >= 500
	default:
		return false
	}
}

// RetryAfter implements retry-delay inspection for rate-limit and 5xx backoff callers.
func (e *APIError) RetryAfter() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfterDelay
}

// IsStatus reports whether err (or any wrapped error) is an *APIError with the given status code.
func IsStatus(err error, code int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == code
}

// StatusCode extracts the HTTP status code from err if it wraps an *APIError.
func StatusCode(err error) (int, bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return 0, false
	}
	return apiErr.StatusCode, true
}

func newNotFoundError(resource string) error {
	return &APIError{
		StatusCode: 404,
		Code:       "not_found",
		Message:    resource + " not found",
		Cause:      ErrNotFound,
	}
}

func newDuplicatePRError(head string) error {
	return &APIError{
		StatusCode: 422,
		Code:       "duplicate_pull_request",
		Message:    fmt.Sprintf("A pull request already exists for %s", head),
		Cause:      ErrDuplicateOpenPR,
	}
}

func newInvalidInlineError(path string, line int, reason string) error {
	return &APIError{
		StatusCode: 422,
		Code:       "invalid_inline_comment",
		Message:    fmt.Sprintf("Line could not be resolved (%s:%d): %s", path, line, reason),
		Cause:      ErrInvalidInlineComment,
	}
}

func newValidationError(msg string) error {
	return &APIError{
		StatusCode: 422,
		Code:       "validation_failed",
		Message:    msg,
		Cause:      ErrUnprocessableEntity,
	}
}

// FaultHookFunc allows tests to dynamically intercept or fail operations on FakeForge.
type FaultHookFunc func(ctx context.Context, op Operation, repo forge.RepoID) error

type faultManager struct {
	mu         sync.Mutex
	callCounts map[Operation]int
	queued     map[Operation][]error
	hooks      map[Operation]FaultHookFunc
	globalHook FaultHookFunc
}

func newFaultManager() *faultManager {
	return &faultManager{
		callCounts: make(map[Operation]int),
		queued:     make(map[Operation][]error),
		hooks:      make(map[Operation]FaultHookFunc),
	}
}

func (m *faultManager) begin(ctx context.Context, op Operation, repo forge.RepoID) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	m.callCounts[op]++
	var queuedErr error
	if q := m.queued[op]; len(q) > 0 {
		queuedErr = q[0]
		if len(q) == 1 {
			delete(m.queued, op)
		} else {
			m.queued[op] = q[1:]
		}
	}
	gHook := m.globalHook
	opHook := m.hooks[op]
	m.mu.Unlock()

	if queuedErr != nil {
		return queuedErr
	}
	if gHook != nil {
		if err := gHook(ctx, op, repo); err != nil {
			return err
		}
	}
	if opHook != nil {
		if err := opHook(ctx, op, repo); err != nil {
			return err
		}
	}
	return nil
}

func (m *faultManager) inject(op Operation, errs ...error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queued[op] = append(m.queued[op], errs...)
}

func (m *faultManager) setHook(op Operation, fn FaultHookFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		delete(m.hooks, op)
		return
	}
	m.hooks[op] = fn
}

func (m *faultManager) setGlobalHook(fn FaultHookFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.globalHook = fn
}

func (m *faultManager) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.queued)
	clear(m.hooks)
	m.globalHook = nil
}

func (m *faultManager) calls(op Operation) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callCounts[op]
}

func (m *faultManager) resetCalls() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.callCounts)
}

type inline422Rule struct {
	repoKey  string
	prNumber int64
	path     string
	line     int
	oneShot  bool
}

func (r inline422Rule) matches(repoKey string, prNumber int64, cm forge.InlineComment) bool {
	if r.repoKey != "" && r.repoKey != repoKey {
		return false
	}
	if r.prNumber > 0 && r.prNumber != prNumber {
		return false
	}
	if r.path != "" && r.path != strings.TrimPrefix(strings.TrimSpace(cm.Path), "/") {
		return false
	}
	if r.line > 0 && r.line != cm.Line {
		return false
	}
	return true
}
