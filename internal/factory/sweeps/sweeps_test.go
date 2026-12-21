package sweeps_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type fakeSweepTaskStore struct {
	mu          sync.Mutex
	tasks       map[string]durable.Task
	claims      map[string]durable.TaskClaim
	epochErrIDs map[string]bool
	transitions int
}

func newFakeSweepTaskStore(tasks ...durable.Task) *fakeSweepTaskStore {
	m := make(map[string]durable.Task, len(tasks))
	for _, tk := range tasks {
		m[tk.TaskID] = tk
	}
	return &fakeSweepTaskStore{
		tasks:       m,
		claims:      make(map[string]durable.TaskClaim),
		epochErrIDs: make(map[string]bool),
	}
}

func (f *fakeSweepTaskStore) GetTask(_ context.Context, taskID string) (durable.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tk, ok := f.tasks[taskID]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	return cloneTask(tk), nil
}

func (f *fakeSweepTaskStore) ListBlockedTasks(_ context.Context) ([]durable.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []durable.Task
	for _, tk := range f.tasks {
		if tk.Status == workflow.StateBlocked {
			out = append(out, cloneTask(tk))
		}
	}
	return out, nil
}

func (f *fakeSweepTaskStore) ListTasksWithOpenPR(_ context.Context) ([]durable.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []durable.Task
	for _, tk := range f.tasks {
		if tk.PRNumber != nil {
			out = append(out, cloneTask(tk))
		}
	}
	return out, nil
}

func (f *fakeSweepTaskStore) TransitionTaskCAS(_ context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tk, ok := f.tasks[taskID]
	if !ok {
		return durable.Task{}, durable.ErrTaskNotFound
	}
	if f.epochErrIDs[taskID] || tk.ClaimEpoch != expectedEpoch {
		actual := tk.ClaimEpoch
		return durable.Task{}, &durable.ClaimEpochMismatchError{
			TaskID:        taskID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	applyTaskUpdate(&tk, update)
	f.tasks[taskID] = tk
	f.transitions++
	return cloneTask(tk), nil
}

func (f *fakeSweepTaskStore) ListActiveClaims(_ context.Context, repo string) ([]durable.TaskClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []durable.TaskClaim
	for _, c := range f.claims {
		if c.Repo == repo && c.Status == durable.ClaimStatusActive {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeSweepTaskStore) CompleteClaimCAS(_ context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.claims[claimID]
	if !ok {
		return durable.TaskClaim{}, durable.ErrClaimNotFound
	}
	if c.ClaimEpoch != expectedEpoch {
		actual := c.ClaimEpoch
		return durable.TaskClaim{}, &durable.ClaimEpochMismatchError{
			ClaimID:       claimID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	if c.Status != durable.ClaimStatusActive {
		return durable.TaskClaim{}, durable.ErrClaimNotActive
	}
	c.Status = durable.ClaimStatusCompleted
	f.claims[claimID] = c
	return c, nil
}

func applyTaskUpdate(tk *durable.Task, u durable.TaskUpdate) {
	if u.Status != nil {
		tk.Status = *u.Status
	}
	if u.PendingLane != nil {
		tk.PendingLane = *u.PendingLane
	}
	if u.OriginLane != nil {
		tk.OriginLane = *u.OriginLane
	}
	if u.NextClaimEpoch != nil {
		tk.ClaimEpoch = *u.NextClaimEpoch
	}
	if u.BlockedByIssues != nil {
		cp := make([]string, len(*u.BlockedByIssues))
		copy(cp, *u.BlockedByIssues)
		tk.BlockedByIssues = cp
	}
	if u.PRNumber != nil {
		v := *u.PRNumber
		tk.PRNumber = &v
	}
	if u.BranchName != nil {
		v := *u.BranchName
		tk.BranchName = &v
	}
	if u.BaseBranch != nil {
		v := *u.BaseBranch
		tk.BaseBranch = &v
	}
	if u.LastPushedSHA != nil {
		v := *u.LastPushedSHA
		tk.LastPushedSHA = &v
	}
	if u.ClearPendingPushSHA {
		tk.PendingPushSHA = nil
	} else if u.PendingPushSHA != nil {
		v := *u.PendingPushSHA
		tk.PendingPushSHA = &v
	}
	if u.ClearActiveRunID {
		tk.ActiveRunID = nil
	} else if u.ActiveRunID != nil {
		v := *u.ActiveRunID
		tk.ActiveRunID = &v
	}
	if u.LastEventAt != nil {
		ts := *u.LastEventAt
		tk.LastEventAt = &ts
	}
}

func cloneTask(tk durable.Task) durable.Task {
	if tk.BlockedByIssues != nil {
		cp := make([]string, len(tk.BlockedByIssues))
		copy(cp, tk.BlockedByIssues)
		tk.BlockedByIssues = cp
	}
	return tk
}

type fakeBlockerChecker struct {
	resolved map[string]bool
	errs     map[string]error
}

func (f fakeBlockerChecker) IsBlockerResolved(_ context.Context, ref string) (bool, error) {
	if err, ok := f.errs[ref]; ok {
		return false, err
	}
	return f.resolved[ref], nil
}

type fakeRequeuer struct {
	unblocked []string
}

func (f *fakeRequeuer) OnTaskUnblocked(_ context.Context, task durable.Task) error {
	f.unblocked = append(f.unblocked, task.TaskID)
	return nil
}

func TestBlockedTaskSweeper(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	store := newFakeSweepTaskStore(
		durable.Task{
			TaskID:          "t-unblock",
			Repo:            "org/repo",
			IssueNumber:     1,
			Status:          workflow.StateBlocked,
			OriginLane:      workflow.OriginLaneWriter,
			PendingLane:     workflow.OriginLaneWriter,
			ClaimEpoch:      2,
			BlockedByIssues: []string{"org/repo#10", "org/repo#11", "org/repo#10"},
			CreatedAt:       base,
		},
		durable.Task{
			TaskID:          "t-partial",
			Repo:            "org/repo",
			IssueNumber:     2,
			Status:          workflow.StateBlocked,
			OriginLane:      workflow.OriginLaneWriter,
			PendingLane:     workflow.OriginLaneWriter,
			ClaimEpoch:      1,
			BlockedByIssues: []string{"org/repo#10", "org/repo#12"},
			CreatedAt:       base.Add(time.Minute),
		},
		durable.Task{
			TaskID:          "t-error",
			Repo:            "org/repo",
			IssueNumber:     3,
			Status:          workflow.StateBlocked,
			OriginLane:      workflow.OriginLaneWriter,
			PendingLane:     workflow.OriginLaneWriter,
			ClaimEpoch:      1,
			BlockedByIssues: []string{"org/repo#99"},
			CreatedAt:       base.Add(2 * time.Minute),
		},
		durable.Task{
			TaskID:          "t-epoch-race",
			Repo:            "org/repo",
			IssueNumber:     4,
			Status:          workflow.StateBlocked,
			OriginLane:      workflow.OriginLaneWriter,
			PendingLane:     workflow.OriginLaneWriter,
			ClaimEpoch:      1,
			BlockedByIssues: []string{"org/repo#10"},
			CreatedAt:       base.Add(3 * time.Minute),
		},
	)
	store.epochErrIDs["t-epoch-race"] = true

	requeuer := &fakeRequeuer{}
	sweeper, err := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{
		Tasks: store,
		Blockers: fakeBlockerChecker{
			resolved: map[string]bool{
				"org/repo#10": true,
				"org/repo#11": true,
				"org/repo#12": false,
			},
			errs: map[string]error{
				"org/repo#99": errors.New("github 502"),
			},
		},
		Requeuer: requeuer,
	})
	if err != nil {
		t.Fatalf("NewBlockedTaskSweeper: %v", err)
	}

	report, err := sweeper.Run(context.Background())
	if err == nil {
		t.Fatalf("expected error from failing blocker lookup")
	}
	if report.Evaluated != 4 || report.StillBlocked != 2 || report.PrunedBlockers != 1 || report.SkippedEpochMismatch != 1 || report.Errors != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.UnblockedTaskIDs) != 1 || report.UnblockedTaskIDs[0] != "t-unblock" {
		t.Fatalf("unexpected unblocked: %v", report.UnblockedTaskIDs)
	}
	if len(requeuer.unblocked) != 1 || requeuer.unblocked[0] != "t-unblock" {
		t.Fatalf("expected requeuer notified for t-unblock, got %v", requeuer.unblocked)
	}

	unblocked, _ := store.GetTask(context.Background(), "t-unblock")
	if unblocked.Status != workflow.StateQueued || len(unblocked.BlockedByIssues) != 0 {
		t.Fatalf("expected queued with empty blockers, got status=%s blockers=%v", unblocked.Status, unblocked.BlockedByIssues)
	}
	partial, _ := store.GetTask(context.Background(), "t-partial")
	if partial.Status != workflow.StateBlocked || len(partial.BlockedByIssues) != 1 || partial.BlockedByIssues[0] != "org/repo#12" {
		t.Fatalf("expected partial shrunk blockers, got status=%s blockers=%v", partial.Status, partial.BlockedByIssues)
	}
	// Fail-closed: error task remains blocked.
	errTask, _ := store.GetTask(context.Background(), "t-error")
	if errTask.Status != workflow.StateBlocked {
		t.Fatalf("expected t-error to remain blocked, got %s", errTask.Status)
	}

	// Idempotency check on second pass with blocker error cleared.
	sweeper2, _ := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{
		Tasks:    store,
		Blockers: fakeBlockerChecker{resolved: map[string]bool{"org/repo#10": true, "org/repo#12": false, "org/repo#99": false}},
	})
	delete(store.epochErrIDs, "t-epoch-race")
	report2, err := sweeper2.Run(context.Background())
	if err != nil {
		t.Fatalf("second sweep error: %v", err)
	}
	if len(report2.UnblockedTaskIDs) != 1 || report2.UnblockedTaskIDs[0] != "t-epoch-race" {
		t.Fatalf("expected only t-epoch-race unblocked on retry, got %+v", report2)
	}
	report3, err := sweeper2.Run(context.Background())
	if err != nil {
		t.Fatalf("third sweep error: %v", err)
	}
	if len(report3.UnblockedTaskIDs) != 0 || report3.PrunedBlockers != 0 {
		t.Fatalf("expected idempotent no-op third sweep, got %+v", report3)
	}
}

type fakePRChecker struct {
	statuses map[int64]sweeps.PRMergeStatus
	errs     map[int64]error
}

func (f fakePRChecker) CheckPullRequestStatus(_ context.Context, _ string, prNumber int64) (sweeps.PRMergeStatus, error) {
	if err, ok := f.errs[prNumber]; ok {
		return sweeps.PRMergeStatus{}, err
	}
	return f.statuses[prNumber], nil
}

type fakeWaker struct {
	woken []int64
}

func (f *fakeWaker) WakeBlockedBy(_ context.Context, _ string, prNumber int64) error {
	f.woken = append(f.woken, prNumber)
	return nil
}

func TestMissedMergeSweeper(t *testing.T) {
	pr1, pr2, pr3, pr4 := int64(101), int64(102), int64(103), int64(104)
	runID := "org/repo#2:e1:r1:writer:a1"
	mergedAt := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)

	store := newFakeSweepTaskStore(
		durable.Task{TaskID: "t-ready-merged", Repo: "org/repo", IssueNumber: 1, PRNumber: &pr1, Status: workflow.StateReadyForReview, ClaimEpoch: 1},
		durable.Task{TaskID: "t-active-merged", Repo: "org/repo", IssueNumber: 2, PRNumber: &pr2, Status: workflow.StateCIFix, ActiveRunID: &runID, ClaimEpoch: 3},
		durable.Task{TaskID: "t-open", Repo: "org/repo", IssueNumber: 3, PRNumber: &pr3, Status: workflow.StateReadyForReview, ClaimEpoch: 1},
		durable.Task{TaskID: "t-done", Repo: "org/repo", IssueNumber: 4, PRNumber: &pr4, Status: workflow.StateCompleted, ClaimEpoch: 1},
	)
	store.claims["c-active"] = durable.TaskClaim{
		ClaimID:     "c-active",
		Repo:        "org/repo",
		IssueNumber: 2,
		ClaimEpoch:  3,
		Status:      durable.ClaimStatusActive,
	}

	waker := &fakeWaker{}
	sweeper, err := sweeps.NewMissedMergeSweeper(sweeps.MissedMergeSweepConfig{
		Tasks: store,
		PRChecker: fakePRChecker{
			statuses: map[int64]sweeps.PRMergeStatus{
				101: {PRNumber: 101, Merged: true, Closed: true, MergeCommitSHA: strings.Repeat("a", 40), MergedAt: mergedAt},
				102: {PRNumber: 102, Merged: true, Closed: true, MergeCommitSHA: strings.Repeat("b", 40), MergedAt: mergedAt},
				103: {PRNumber: 103, Merged: false, Closed: false},
			},
		},
		Claims:       store,
		BlockerWaker: waker,
	})
	if err != nil {
		t.Fatalf("NewMissedMergeSweeper: %v", err)
	}

	report, err := sweeper.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Evaluated != 3 || report.StillOpen != 1 || report.SkippedAlreadyDone != 1 || report.ClaimsCompleted != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.ReconciledTaskIDs) != 2 {
		t.Fatalf("expected 2 reconciled tasks, got %v", report.ReconciledTaskIDs)
	}
	if len(waker.woken) != 2 {
		t.Fatalf("expected 2 blocker wakeups, got %v", waker.woken)
	}

	t1, _ := store.GetTask(context.Background(), "t-ready-merged")
	t2, _ := store.GetTask(context.Background(), "t-active-merged")
	if t1.Status != workflow.StateCompleted || t2.Status != workflow.StateCompleted {
		t.Fatalf("expected both completed, got %s and %s", t1.Status, t2.Status)
	}
	if t2.ActiveRunID != nil {
		t.Fatalf("expected ActiveRunID cleared on reconciled active task")
	}
	if store.claims["c-active"].Status != durable.ClaimStatusCompleted {
		t.Fatalf("expected active claim completed, got %s", store.claims["c-active"].Status)
	}

	// Second pass is idempotent.
	report2, err := sweeper.Run(context.Background())
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(report2.ReconciledTaskIDs) != 0 || report2.SkippedAlreadyDone != 3 {
		t.Fatalf("expected idempotent second pass, got %+v", report2)
	}
}

type fakeLeaseStore struct {
	mu      sync.Mutex
	leases  map[string]durable.SlotLease
	now     time.Time
	swept   int
	sweepFn func(currentBootID string) error
}

func (f *fakeLeaseStore) ListStaleBootLeases(_ context.Context, currentBootID string) ([]durable.SlotLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []durable.SlotLease
	for _, l := range f.leases {
		if l.DaemonBootID != currentBootID || !l.ExpiresAt.After(f.now) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeLeaseStore) SweepStaleBootLeases(_ context.Context, currentBootID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sweepFn != nil {
		if err := f.sweepFn(currentBootID); err != nil {
			return 0, err
		}
	}
	var count int64
	for k, l := range f.leases {
		if l.DaemonBootID != currentBootID || !l.ExpiresAt.After(f.now) {
			delete(f.leases, k)
			count += 2
		}
	}
	f.swept++
	return count, nil
}

func (f *fakeLeaseStore) VerifyRunBootID(_ context.Context, runID, expectedBootID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.leases[runID]
	if !ok || !l.ExpiresAt.After(f.now) {
		return durable.ErrLeaseNotFound
	}
	if l.DaemonBootID != expectedBootID {
		return &durable.BootIDMismatchError{
			RunID:          runID,
			ExpectedBootID: expectedBootID,
			ActualBootIDs:  []string{l.DaemonBootID},
		}
	}
	return nil
}

type fakeContainerReaper struct {
	containers []sweeps.ManagedContainer
	stopped    []string
	failIDs    map[string]error
}

func (f *fakeContainerReaper) ListManagedContainers(_ context.Context) ([]sweeps.ManagedContainer, error) {
	return f.containers, nil
}

func (f *fakeContainerReaper) StopAndRemove(_ context.Context, ref string) error {
	if err, ok := f.failIDs[ref]; ok {
		return err
	}
	f.stopped = append(f.stopped, ref)
	return nil
}

func TestOrphanContainerReaper(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	leases := &fakeLeaseStore{
		now: now,
		leases: map[string]durable.SlotLease{
			"run-stale-boot": {RunID: "run-stale-boot", DaemonBootID: "boot-old", ExpiresAt: now.Add(time.Minute)},
			"run-expired":    {RunID: "run-expired", DaemonBootID: "boot-cur", ExpiresAt: now.Add(-time.Second)},
			"run-live":       {RunID: "run-live", DaemonBootID: "boot-cur", ExpiresAt: now.Add(time.Minute)},
		},
	}
	containers := &fakeContainerReaper{
		containers: []sweeps.ManagedContainer{
			{ContainerID: "c-stale", RunID: "run-stale-boot", CreatedAt: now.Add(-time.Minute), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-expired", RunID: "run-expired", CreatedAt: now.Add(-time.Minute), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-live", RunID: "run-live", CreatedAt: now.Add(-10 * time.Minute), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-unleased-old", RunID: "run-ghost", CreatedAt: now.Add(-10 * time.Minute), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-unleased-fresh", RunID: "run-starting", CreatedAt: now.Add(-time.Minute), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-boot-mismatch", RunID: "run-gone-lease", BootID: "boot-old", CreatedAt: now.Add(-time.Second), Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			{ContainerID: "c-unmanaged", RunID: "run-stale-boot", Labels: map[string]string{}},
		},
	}

	reaper, err := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
		CurrentBootID:     "boot-cur",
		Leases:            leases,
		Containers:        containers,
		OrphanGracePeriod: 5 * time.Minute,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOrphanContainerReaper: %v", err)
	}

	report, err := reaper.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.StaleLeasesFound != 2 || report.StaleLeasesSwept != 4 || report.SkippedUnmanaged != 1 || report.ContainersProtected != 2 {
		t.Fatalf("unexpected report: %+v", report)
	}
	wantStopped := []string{"c-boot-mismatch", "c-expired", "c-stale", "c-unleased-old"}
	if len(containers.stopped) != len(wantStopped) {
		t.Fatalf("stopped=%v want=%v", containers.stopped, wantStopped)
	}
	for i := range wantStopped {
		if containers.stopped[i] != wantStopped[i] {
			t.Fatalf("stopped[%d]=%s want=%s", i, containers.stopped[i], wantStopped[i])
		}
	}
	if _, ok := leases.leases["run-live"]; !ok {
		t.Fatalf("live lease must remain intact")
	}

	// Stop error preserves stale leases by default.
	leases2 := &fakeLeaseStore{
		now: now,
		leases: map[string]durable.SlotLease{
			"run-stale": {RunID: "run-stale", DaemonBootID: "boot-old", ExpiresAt: now.Add(time.Minute)},
		},
	}
	reaperFail, _ := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
		CurrentBootID: "boot-cur",
		Leases:        leases2,
		Containers: &fakeContainerReaper{
			containers: []sweeps.ManagedContainer{
				{ContainerID: "c-fail", RunID: "run-stale", Labels: map[string]string{sweeps.LabelFactoryManaged: "true"}},
			},
			failIDs: map[string]error{"c-fail": errors.New("docker rm failed")},
		},
		Now: func() time.Time { return now },
	})
	repFail, err := reaperFail.Run(context.Background())
	if err == nil || !repFail.SweepSkippedOnFailure || leases2.swept != 0 {
		t.Fatalf("expected sweep skipped on container stop error, got rep=%+v err=%v swept=%d", repFail, err, leases2.swept)
	}
}

func TestAutoRebaser_RealGitScenarios(t *testing.T) {
	ctx := context.Background()
	commitTime := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	t.Run("clean rebase pushes with force-with-lease", func(t *testing.T) {
		remote, work, branchSHA, _ := setupRebaseRepos(t, false)
		branch := "factory/issue-1"
		store := newFakeSweepTaskStore(durable.Task{
			TaskID:        "t-rebase-clean",
			Repo:          "org/repo",
			IssueNumber:   1,
			Status:        workflow.StateReadyForReview,
			ClaimEpoch:    2,
			LastPushedSHA: &branchSHA,
		})
		rebaser, err := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
			Tasks: store,
			Git:   sweeps.NewLocalGitRebaseRunner(nil, nil),
		})
		if err != nil {
			t.Fatalf("NewAutoRebaser: %v", err)
		}
		res, err := rebaser.Rebase(ctx, sweeps.RebaseRequest{
			TaskID:        "t-rebase-clean",
			Repo:          "org/repo",
			RepoDir:       work,
			RemoteURL:     "file://" + remote,
			Branch:        branch,
			BaseBranch:    "main",
			LastPushedSHA: branchSHA,
			ExpectedEpoch: 2,
			CommitTime:    commitTime,
		})
		if err != nil {
			t.Fatalf("Rebase: %v", err)
		}
		if res.Outcome != sweeps.AutoRebasePushed || res.NewHeadSHA == "" || res.NewHeadSHA == branchSHA {
			t.Fatalf("expected pushed with new SHA, got %+v", res)
		}
		gotRemote, exists, err := agentruntime.LsRemoteBranchSHA(ctx, work, "file://"+remote, branch, "")
		if err != nil || !exists || gotRemote != res.NewHeadSHA {
			t.Fatalf("remote branch mismatch: got=%s exists=%v err=%v want=%s", gotRemote, exists, err, res.NewHeadSHA)
		}
		tk, _ := store.GetTask(ctx, "t-rebase-clean")
		if tk.LastPushedSHA == nil || *tk.LastPushedSHA != res.NewHeadSHA {
			t.Fatalf("expected task LastPushedSHA updated to %s, got %v", res.NewHeadSHA, tk.LastPushedSHA)
		}
	})

	t.Run("merge conflict aborts cleanly without force-push", func(t *testing.T) {
		remote, work, branchSHA, _ := setupRebaseRepos(t, true)
		branch := "factory/issue-1"
		store := newFakeSweepTaskStore(durable.Task{
			TaskID:        "t-rebase-conflict",
			Repo:          "org/repo",
			IssueNumber:   1,
			Status:        workflow.StateReadyForReview,
			ClaimEpoch:    1,
			LastPushedSHA: &branchSHA,
		})
		rebaser, _ := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
			Tasks: store,
			Git:   sweeps.NewLocalGitRebaseRunner(nil, nil),
		})
		res, err := rebaser.Rebase(ctx, sweeps.RebaseRequest{
			TaskID:        "t-rebase-conflict",
			Repo:          "org/repo",
			RepoDir:       work,
			RemoteURL:     "file://" + remote,
			Branch:        branch,
			BaseBranch:    "main",
			LastPushedSHA: branchSHA,
			ExpectedEpoch: 1,
		})
		if err != nil {
			t.Fatalf("expected nil err on clean conflict abort, got %v", err)
		}
		if res.Outcome != sweeps.AutoRebaseAbortedConflict || !res.NeedsAttention || len(res.ConflictFiles) == 0 {
			t.Fatalf("unexpected conflict result: %+v", res)
		}
		// Remote branch MUST remain untouched.
		gotRemote, _, _ := agentruntime.LsRemoteBranchSHA(ctx, work, "file://"+remote, branch, "")
		if gotRemote != branchSHA {
			t.Fatalf("remote branch was modified on conflict: got %s want %s", gotRemote, branchSHA)
		}
		tk, _ := store.GetTask(ctx, "t-rebase-conflict")
		if tk.Status != workflow.StateNeedsAttention {
			t.Fatalf("expected needs_attention, got %s", tk.Status)
		}
	})

	t.Run("remote HEAD moved aborts cleanly without force-push", func(t *testing.T) {
		remote, work, branchSHA, staleSHA := setupRebaseRepos(t, false)
		branch := "factory/issue-1"
		store := newFakeSweepTaskStore(durable.Task{
			TaskID:        "t-rebase-moved",
			Repo:          "org/repo",
			IssueNumber:   1,
			Status:        workflow.StateReadyForReview,
			ClaimEpoch:    1,
			LastPushedSHA: &staleSHA,
		})
		rebaser, _ := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
			Tasks: store,
			Git:   sweeps.NewLocalGitRebaseRunner(nil, nil),
		})
		res, err := rebaser.Rebase(ctx, sweeps.RebaseRequest{
			TaskID:        "t-rebase-moved",
			Repo:          "org/repo",
			RepoDir:       work,
			RemoteURL:     "file://" + remote,
			Branch:        branch,
			BaseBranch:    "main",
			LastPushedSHA: staleSHA,
			ExpectedEpoch: 1,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != sweeps.AutoRebaseAbortedRemoteMoved || res.ObservedSHA != branchSHA || !res.NeedsAttention {
			t.Fatalf("unexpected moved result: %+v", res)
		}
		gotRemote, _, _ := agentruntime.LsRemoteBranchSHA(ctx, work, "file://"+remote, branch, "")
		if gotRemote != branchSHA {
			t.Fatalf("remote branch was overwritten: got %s want %s", gotRemote, branchSHA)
		}
	})
}

func TestAutoRebaser_StaleEpochAndLeaseRace(t *testing.T) {
	sha := strings.Repeat("c", 40)
	store := newFakeSweepTaskStore(durable.Task{
		TaskID:        "t-1",
		Repo:          "org/repo",
		Status:        workflow.StateReadyForReview,
		ClaimEpoch:    5,
		LastPushedSHA: &sha,
	})
	rebaser, _ := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
		Tasks: store,
		Git: &stubRebaseRunner{
			remoteSHA: sha,
			exists:    true,
			rebaseRes: sweeps.RebaseResult{NewHeadSHA: strings.Repeat("d", 40)},
			pushErr:   sweeps.ErrLeaseMismatch,
		},
	})

	// Stale epoch skipped before touching remote.
	resStale, err := rebaser.Rebase(context.Background(), sweeps.RebaseRequest{
		TaskID: "t-1", Repo: "org/repo", Branch: "b", BaseBranch: "main", LastPushedSHA: sha, ExpectedEpoch: 4,
	})
	if err != nil || resStale.Outcome != sweeps.AutoRebaseSkippedStaleEpoch {
		t.Fatalf("expected skipped_stale_epoch, got %+v err=%v", resStale, err)
	}

	// Push-time lease mismatch aborts cleanly.
	resRace, err := rebaser.Rebase(context.Background(), sweeps.RebaseRequest{
		TaskID: "t-1", Repo: "org/repo", Branch: "b", BaseBranch: "main", LastPushedSHA: sha, ExpectedEpoch: 5,
	})
	if err != nil || resRace.Outcome != sweeps.AutoRebaseAbortedLeaseRejected || !resRace.NeedsAttention {
		t.Fatalf("expected aborted_lease_rejected, got %+v err=%v", resRace, err)
	}
}

type stubRebaseRunner struct {
	remoteSHA string
	exists    bool
	rebaseRes sweeps.RebaseResult
	pushErr   error
}

func (s *stubRebaseRunner) RemoteBranchSHA(_ context.Context, _ sweeps.RebaseRequest) (string, bool, error) {
	return s.remoteSHA, s.exists, nil
}
func (s *stubRebaseRunner) RebaseOntoBase(_ context.Context, _ sweeps.RebaseRequest) (sweeps.RebaseResult, error) {
	return s.rebaseRes, nil
}
func (s *stubRebaseRunner) PushWithLease(_ context.Context, _ sweeps.PushLeaseRequest) error {
	return s.pushErr
}

func TestSweepSuiteRegistration(t *testing.T) {
	store := newFakeSweepTaskStore()
	blocked, _ := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{Tasks: store, Blockers: fakeBlockerChecker{}})
	merged, _ := sweeps.NewMissedMergeSweeper(sweeps.MissedMergeSweepConfig{Tasks: store, PRChecker: fakePRChecker{}})
	reaper, _ := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
		CurrentBootID: "b1", Leases: &fakeLeaseStore{leases: map[string]durable.SlotLease{}}, Containers: &fakeContainerReaper{},
	})
	rebaser, _ := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{Tasks: store, Git: &stubRebaseRunner{}})

	suite, err := sweeps.NewSuite(sweeps.SuiteConfig{
		Blocked:      blocked,
		MissedMerge:  merged,
		OrphanReaper: reaper,
		AutoRebaser:  rebaser,
	})
	if err != nil {
		t.Fatalf("NewSuite: %v", err)
	}
	workers := river.NewWorkers()
	jobs, err := suite.RegisterWorkers(workers)
	if err != nil {
		t.Fatalf("RegisterWorkers: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("expected 3 periodic sweep jobs, got %d", len(jobs))
	}
	if opts := (sweeps.AutoRebaseSweepJobArgs{}).InsertOpts(); opts.Queue != durable.QueueRebase {
		t.Fatalf("expected lane_rebase queue, got %q", opts.Queue)
	}
}

func setupRebaseRepos(t *testing.T, conflict bool) (remoteDir, workDir, branchSHA, baseSHA string) {
	t.Helper()
	tmp := t.TempDir()
	remoteDir = filepath.Join(tmp, "remote.git")
	workDir = filepath.Join(tmp, "work")
	seedDir := filepath.Join(tmp, "seed")

	mustGit(t, tmp, "init", "--bare", "--initial-branch=main", remoteDir)
	mustGit(t, tmp, "clone", "file://"+remoteDir, seedDir)
	mustGit(t, seedDir, "config", "user.name", "Test")
	mustGit(t, seedDir, "config", "user.email", "test@example.com")

	writeFile(t, filepath.Join(seedDir, "shared.txt"), []byte("line1\n"), 0o644)
	mustGit(t, seedDir, "add", "shared.txt")
	mustGit(t, seedDir, "commit", "-m", "initial")
	mustGit(t, seedDir, "push", "origin", "main")
	baseSHA = strings.TrimSpace(mustGit(t, seedDir, "rev-parse", "HEAD"))

	mustGit(t, seedDir, "checkout", "-b", "factory/issue-1")
	if conflict {
		writeFile(t, filepath.Join(seedDir, "shared.txt"), []byte("branch-edit\n"), 0o644)
		mustGit(t, seedDir, "add", "shared.txt")
	} else {
		writeFile(t, filepath.Join(seedDir, "feature.txt"), []byte("feature\n"), 0o644)
		mustGit(t, seedDir, "add", "feature.txt")
	}
	mustGit(t, seedDir, "commit", "-m", "feature commit")
	mustGit(t, seedDir, "push", "origin", "factory/issue-1")
	branchSHA = strings.TrimSpace(mustGit(t, seedDir, "rev-parse", "HEAD"))

	// Advance main on remote.
	mustGit(t, seedDir, "checkout", "main")
	if conflict {
		writeFile(t, filepath.Join(seedDir, "shared.txt"), []byte("main-edit\n"), 0o644)
		mustGit(t, seedDir, "add", "shared.txt")
	} else {
		writeFile(t, filepath.Join(seedDir, "main.txt"), []byte("main-update\n"), 0o644)
		mustGit(t, seedDir, "add", "main.txt")
	}
	mustGit(t, seedDir, "commit", "-m", "main advance")
	mustGit(t, seedDir, "push", "origin", "main")

	mustGit(t, tmp, "clone", "--branch", "factory/issue-1", "file://"+remoteDir, workDir)
	mustGit(t, workDir, "config", "user.name", "Factory Bot")
	mustGit(t, workDir, "config", "user.email", "factory-bot@users.noreply.github.com")
	return remoteDir, workDir, branchSHA, baseSHA
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "core.fsmonitor=false")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v\nstderr: %s", args, err, stderr.String())
	}
	return stdout.String()
}
