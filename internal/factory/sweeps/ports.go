// Package sweeps implements Task 3.5a (River periodic recovery sweeps for
// blocked dependencies, missed merges, orphan containers, and $0 host auto-rebase)
// and Task 3.5b (optional host SSH/GPG commit signing and the kill-9 crash matrix
// chaos test suite).
package sweeps

import (
	"context"
	"errors"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
)

// ErrLeaseMismatch indicates a push was aborted because the remote branch ref
// no longer matched the expected last_pushed_sha lease.
var ErrLeaseMismatch = errors.New("auto-rebase force-with-lease mismatch")

// ErrRebaseConflict indicates a local git rebase stopped on merge conflicts and
// was aborted cleanly without invoking an LLM or force-pushing.
var ErrRebaseConflict = errors.New("auto-rebase encountered merge conflict")

// BlockedTaskStore reads blocked tasks and applies claim_epoch CAS transitions.
type BlockedTaskStore interface {
	ListBlockedTasks(ctx context.Context) ([]durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
}

// BlockerStatusChecker reports whether a canonical blocker ref ("owner/repo#number")
// has been resolved (issue closed or PR merged/closed).
type BlockerStatusChecker interface {
	IsBlockerResolved(ctx context.Context, blockerRef string) (bool, error)
}

// TaskRequeuer notifies the orchestrator/queue after a blocked task transitions to queued.
type TaskRequeuer interface {
	OnTaskUnblocked(ctx context.Context, task durable.Task) error
}

// OpenPRTaskStore reads tasks associated with open/active PRs and applies CAS updates.
type OpenPRTaskStore interface {
	ListTasksWithOpenPR(ctx context.Context) ([]durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
}

// PRMergeStatus describes the forge state of a pull request during missed-merge sweeps.
type PRMergeStatus struct {
	PRNumber       int64
	Merged         bool
	Closed         bool
	MergeCommitSHA string
	BaseBranch     string
	HeadSHA        string
	MergedAt       time.Time
}

// MergedPRChecker queries the forge for the authoritative merge status of a PR.
type MergedPRChecker interface {
	CheckPullRequestStatus(ctx context.Context, repo string, prNumber int64) (PRMergeStatus, error)
}

// ClaimFinalizer transitions an active task claim when reconciling an out-of-band merge.
type ClaimFinalizer interface {
	ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error)
	CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
}

// BlockerWaker wakes blocked tasks referencing a newly reconciled merged PR.
type BlockerWaker interface {
	WakeBlockedBy(ctx context.Context, repo string, prNumber int64) error
}

// LabelSyncer applies workflow label deltas to an issue on the forge.
type LabelSyncer interface {
	SyncLabels(ctx context.Context, repo string, issueNumber int64, add, remove []string) error
}

// StaleLeaseStore inspects and sweeps stale daemon_boot_id / expired slot leases.
// *durable.SlotLeaseManager satisfies this interface directly.
type StaleLeaseStore interface {
	ListStaleBootLeases(ctx context.Context, currentBootID string) ([]durable.SlotLease, error)
	SweepStaleBootLeases(ctx context.Context, currentBootID string) (int64, error)
	VerifyRunBootID(ctx context.Context, runID, expectedBootID string) error
}

// ManagedContainer summarizes a factory-managed sandbox container discovered during reaping.
type ManagedContainer struct {
	ContainerID   string
	ContainerName string
	RunID         string
	BootID        string
	State         string
	CreatedAt     time.Time
	Labels        map[string]string
}

// ContainerReaper lists and forcibly stops/removes factory-managed containers.
type ContainerReaper interface {
	ListManagedContainers(ctx context.Context) ([]ManagedContainer, error)
	StopAndRemove(ctx context.Context, containerRef string) error
}

// ActiveRunChecker reports whether a run_id is still actively executing under the
// current daemon instance (used to protect containers without a slot lease yet).
type ActiveRunChecker interface {
	IsRunActive(ctx context.Context, runID string) (bool, error)
}

// RebaseRequest configures a $0 host auto-rebase attempt for an open PR branch.
type RebaseRequest struct {
	TaskID        string
	Repo          string
	RepoDir       string
	RemoteURL     string
	Branch        string
	BaseBranch    string
	LastPushedSHA string
	ExpectedEpoch int64
	CommitTime    time.Time
}

// RebaseResult captures the outcome of a local rebase operation prior to push.
type RebaseResult struct {
	NewHeadSHA    string
	BaseSHA       string
	UpToDate      bool
	Conflict      bool
	ConflictFiles []string
}

// PushLeaseRequest configures a guarded --force-with-lease push.
type PushLeaseRequest struct {
	Repo              string
	RepoDir           string
	RemoteURL         string
	Branch            string
	ExpectedRemoteSHA string
	NewHeadSHA        string
}

// GitRebaseRunner performs host-side remote inspection, local rebase, and leased push.
type GitRebaseRunner interface {
	RemoteBranchSHA(ctx context.Context, req RebaseRequest) (sha string, exists bool, err error)
	RebaseOntoBase(ctx context.Context, req RebaseRequest) (RebaseResult, error)
	PushWithLease(ctx context.Context, req PushLeaseRequest) error
}

// TaskClaimStepStore aggregates durable task, claim, and run_step operations
// used across recovery sweeps and chaos verification.
type TaskClaimStepStore interface {
	GetTask(ctx context.Context, taskID string) (durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
	CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
	FailClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
	GetStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error)
	BeginStep(ctx context.Context, runID, stepName string) (durable.StepRecord, error)
	CompleteStep(ctx context.Context, runID, stepName string, output any) (durable.StepRecord, error)
	FailStep(ctx context.Context, runID, stepName, errMsg string) (durable.StepRecord, error)
}
