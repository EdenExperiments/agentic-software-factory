package durable_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type taskJobArgs struct {
	TaskID string `json:"task_id"`
	Epoch  int64  `json:"epoch"`
}

func (taskJobArgs) Kind() string { return "durable_test_task_episode" }

type failingInserter struct {
	err error
}

func (f failingInserter) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, f.err
}

func newTestTaskStore(t *testing.T) (*durable.TaskStore, *pgxpool.Pool, *durable.RiverHost) {
	t.Helper()
	pool := openTestFactoryPool(t)
	store, err := durable.NewTaskStore(pool)
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	host, err := durable.NewRiverHost(pool, durable.RiverHostConfig{
		Schema:     durable.SchemaFactory,
		InsertOnly: true,
		TestOnly:   true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost insert-only: %v", err)
	}
	return store, pool, host
}

func TestTaskStoreValidationAndCRUD(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := durable.NewTaskStore(nil); err == nil {
		t.Fatal("expected error for nil pool")
	}

	store, _, _ := newTestTaskStore(t)
	verifyTaskValidationErrors(ctx, t, store)

	repo := "org/" + uniqueID("crud-repo")
	taskID := uniqueID("task-crud")
	persisted, err := store.UpsertTask(ctx, durable.Task{
		TaskID:              taskID,
		Repo:                repo,
		IssueNumber:         17,
		SynthesizedSpecJSON: json.RawMessage(`{"goal":"add feature"}`),
	})
	if err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	assertDefaultTaskFields(t, persisted)

	byID, err := store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	byIssue, err := store.GetTaskByIssue(ctx, repo, 17)
	if err != nil {
		t.Fatalf("GetTaskByIssue: %v", err)
	}
	if byID.TaskID != taskID || byIssue.TaskID != taskID || len(byIssue.SynthesizedSpecJSON) == 0 {
		t.Fatalf("mismatched GetTask/GetTaskByIssue: byID=%+v byIssue=%+v", byID, byIssue)
	}
}

func verifyTaskValidationErrors(ctx context.Context, t *testing.T, store *durable.TaskStore) {
	t.Helper()
	badTasks := []durable.Task{
		{Repo: "org/r", IssueNumber: 1},
		{TaskID: "t1", IssueNumber: 1},
		{TaskID: "t1", Repo: "org/r", IssueNumber: 0},
	}
	for _, tk := range badTasks {
		if _, err := store.UpsertTask(ctx, tk); err == nil {
			t.Fatalf("expected UpsertTask validation error for %+v", tk)
		}
	}
	if _, err := store.GetTask(ctx, "   "); err == nil {
		t.Fatal("expected error for empty GetTask id")
	}
	if _, err := store.GetTask(ctx, uniqueID("missing-task")); !errors.Is(err, durable.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
	if _, err := store.GetTaskByIssue(ctx, "org/missing", 999999); !errors.Is(err, durable.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
}

func assertDefaultTaskFields(t *testing.T, persisted durable.Task) {
	t.Helper()
	if persisted.Status != workflow.StateAwaitingReady ||
		persisted.PendingLane != workflow.OriginLaneWriter ||
		persisted.OriginLane != workflow.OriginLaneWriter {
		t.Fatalf("unexpected defaults: %+v", persisted)
	}
}

func TestTransitionTaskCASAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, _, _ := newTestTaskStore(t)
	repo := "org/" + uniqueID("cas-repo")
	taskID := uniqueID("task-cas")

	if _, err := store.UpsertTask(ctx, durable.Task{
		TaskID:      taskID,
		Repo:        repo,
		IssueNumber: 5,
		Status:      workflow.StateQueued,
		ClaimEpoch:  0,
	}); err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}
	if _, err := store.TransitionTaskCAS(ctx, uniqueID("missing"), 0, durable.TaskUpdate{}); !errors.Is(err, durable.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}

	verifyTaskCASFields(ctx, t, store, taskID, repo)
	verifyTaskCASStaleEpoch(ctx, t, store, taskID)
	verifyTaskCASConcurrency(ctx, t, store, taskID)
}

func verifyTaskCASFields(ctx context.Context, t *testing.T, store *durable.TaskStore, taskID, repo string) {
	t.Helper()
	prNum := int64(105)
	prNode := "PR_node_105"
	branch := "factory/issue-5"
	base := "main"
	pushSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	runID := uniqueID("run-cas")
	nextEpoch := int64(1)
	nextStatus := workflow.StateWriting
	evtTime := time.Now().UTC().Truncate(time.Microsecond)
	retries := 2
	blockers := []string{repo + "#1"}
	pendingRevise := true

	updated, err := store.TransitionTaskCAS(ctx, taskID, 0, durable.TaskUpdate{
		Status:          &nextStatus,
		NextClaimEpoch:  &nextEpoch,
		BlockedByIssues: &blockers,
		PRNumber:        &prNum,
		PRNodeID:        &prNode,
		BranchName:      &branch,
		BaseBranch:      &base,
		PendingPushSHA:  &pushSHA,
		ActiveRunID:     &runID,
		PendingRevise:   &pendingRevise,
		LastEventAt:     &evtTime,
		Tier0Retries:    &retries,
	})
	if err != nil {
		t.Fatalf("TransitionTaskCAS epoch 0->1: %v", err)
	}
	assertUpdatedCASFields(t, updated, pushSHA, runID)

	emptyBlockers := []string{}
	cleared, err := store.TransitionTaskCAS(ctx, taskID, 1, durable.TaskUpdate{
		LastPushedSHA:       &pushSHA,
		ClearPendingPushSHA: true,
		ClearActiveRunID:    true,
		BlockedByIssues:     &emptyBlockers,
	})
	if err != nil {
		t.Fatalf("TransitionTaskCAS clear fields: %v", err)
	}
	if cleared.PendingPushSHA != nil || cleared.ActiveRunID != nil || len(cleared.BlockedByIssues) != 0 {
		t.Fatalf("expected cleared fields, got %+v", cleared)
	}
}

func assertUpdatedCASFields(t *testing.T, updated durable.Task, pushSHA, runID string) {
	t.Helper()
	if updated.ClaimEpoch != 1 || updated.Status != workflow.StateWriting || updated.PRNumber == nil || *updated.PRNumber != 105 {
		t.Fatalf("unexpected updated task: %+v", updated)
	}
	if updated.PendingPushSHA == nil || *updated.PendingPushSHA != pushSHA {
		t.Fatalf("expected pending_push_sha %q, got %v", pushSHA, updated.PendingPushSHA)
	}
	if updated.ActiveRunID == nil || *updated.ActiveRunID != runID {
		t.Fatalf("expected active_run_id %q, got %v", runID, updated.ActiveRunID)
	}
}

func verifyTaskCASStaleEpoch(ctx context.Context, t *testing.T, store *durable.TaskStore, taskID string) {
	t.Helper()
	nextStatus := workflow.StateWriting
	_, staleErr := store.TransitionTaskCAS(ctx, taskID, 0, durable.TaskUpdate{Status: &nextStatus})
	if !errors.Is(staleErr, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch, got %v", staleErr)
	}
	var mismatch *durable.ClaimEpochMismatchError
	if !errors.As(staleErr, &mismatch) {
		t.Fatalf("expected *ClaimEpochMismatchError, got %T", staleErr)
	}
	if mismatch.ExpectedEpoch != 0 || mismatch.ActualEpoch == nil || *mismatch.ActualEpoch != 1 {
		t.Fatalf("unexpected ClaimEpochMismatchError details: %#v", mismatch)
	}
}

func verifyTaskCASConcurrency(ctx context.Context, t *testing.T, store *durable.TaskStore, taskID string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			e2 := int64(2)
			_, errs[idx] = store.TransitionTaskCAS(ctx, taskID, 1, durable.TaskUpdate{NextClaimEpoch: &e2})
		}(i)
	}
	wg.Wait()

	successes, mismatches := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			successes++
		case errors.Is(e, durable.ErrClaimEpochMismatch):
			mismatches++
		default:
			t.Fatalf("unexpected concurrent CAS error: %v", e)
		}
	}
	if successes != 1 || mismatches != 1 {
		t.Fatalf("expected 1 success and 1 ErrClaimEpochMismatch, got successes=%d mismatches=%d", successes, mismatches)
	}
}

func TestClaimAndEnqueueTxAtomicityAndOwningPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, pool, host := newTestTaskStore(t)
	repo := "org/" + uniqueID("claim-repo")
	task1ID := uniqueID("task-1")
	claim1ID := uniqueID("claim-1")

	res1 := verifyClaimSuccess(ctx, t, store, pool, host, repo, task1ID, claim1ID)
	verifyClaimOwningPathsConflict(ctx, t, store, pool, host, repo, claim1ID)
	claim2ID := verifyClaimDisjointAndDuplicateRollback(ctx, t, store, pool, host, repo, task1ID, res1.RiverJobID)
	verifyClaimInsertFailureRollback(ctx, t, store, repo)
	verifyClaimResumeAndCAS(ctx, t, store, pool, host, repo, task1ID, claim1ID, claim2ID)
}

func verifyClaimSuccess(
	ctx context.Context,
	t *testing.T,
	store *durable.TaskStore,
	pool *pgxpool.Pool,
	host *durable.RiverHost,
	repo, task1ID, claim1ID string,
) durable.ClaimAndEnqueueResult {
	t.Helper()
	run1ID := uniqueID("run-1")
	res1, err := store.ClaimAndEnqueueTx(ctx, host, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task1ID,
			Repo:        repo,
			IssueNumber: 1,
			Status:      workflow.StatePreWriteTriage,
			PendingLane: workflow.OriginLaneWriter,
			OriginLane:  workflow.OriginLaneWriter,
			ClaimEpoch:  0,
			ActiveRunID: &run1ID,
		},
		ClaimID:     claim1ID,
		OwningPaths: []string{"pkg/core/**"},
		JobArgs:     taskJobArgs{TaskID: task1ID, Epoch: 0},
		InsertOpts:  &river.InsertOpts{Queue: durable.QueueWriter},
	})
	if err != nil {
		t.Fatalf("ClaimAndEnqueueTx #1: %v", err)
	}
	if res1.RiverJobID <= 0 || res1.Claim.RiverJobID != res1.RiverJobID {
		t.Fatalf("expected persisted river_job_id, got res=%+v", res1)
	}

	var queueName, kind string
	if err := pool.QueryRow(ctx, `SELECT queue, kind FROM factory.river_job WHERE id = $1`, res1.RiverJobID).Scan(&queueName, &kind); err != nil {
		t.Fatalf("query inserted river_job: %v", err)
	}
	if queueName != durable.QueueWriter || kind != "durable_test_task_episode" {
		t.Fatalf("unexpected river_job row: queue=%q kind=%q", queueName, kind)
	}
	return res1
}

func verifyClaimOwningPathsConflict(
	ctx context.Context,
	t *testing.T,
	store *durable.TaskStore,
	pool *pgxpool.Pool,
	host *durable.RiverHost,
	repo, conflictingClaimID string,
) {
	t.Helper()
	task2ID := uniqueID("task-conflict")
	claim2ID := uniqueID("claim-conflict")
	_, conflictErr := store.ClaimAndEnqueueTx(ctx, host, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task2ID,
			Repo:        repo,
			IssueNumber: 2,
			Status:      workflow.StateQueued,
			ClaimEpoch:  0,
		},
		ClaimID:     claim2ID,
		OwningPaths: []string{"./pkg/core/workflow/state.go"},
		JobArgs:     taskJobArgs{TaskID: task2ID, Epoch: 0},
		InsertOpts:  &river.InsertOpts{Queue: durable.QueueWriter},
	})
	if !errors.Is(conflictErr, durable.ErrOwningPathsConflict) {
		t.Fatalf("expected ErrOwningPathsConflict, got %v", conflictErr)
	}
	var opErr *durable.OwningPathsConflictError
	if !errors.As(conflictErr, &opErr) || opErr.ConflictingClaimID != conflictingClaimID || len(opErr.Overlaps) == 0 {
		t.Fatalf("unexpected OwningPathsConflictError: %#v", opErr)
	}
	if _, err := store.GetTask(ctx, task2ID); !errors.Is(err, durable.ErrTaskNotFound) {
		t.Fatalf("expected task2 rolled back, got %v", err)
	}
	if _, err := store.GetClaim(ctx, claim2ID); !errors.Is(err, durable.ErrClaimNotFound) {
		t.Fatalf("expected claim2 rolled back, got %v", err)
	}
	if cnt := countTaskJobs(ctx, t, pool, task2ID); cnt != 0 {
		t.Fatalf("expected 0 river_job rows for rolled back task2, got %d", cnt)
	}
}

func verifyClaimDisjointAndDuplicateRollback(
	ctx context.Context,
	t *testing.T,
	store *durable.TaskStore,
	pool *pgxpool.Pool,
	host *durable.RiverHost,
	repo, task1ID string,
	firstJobID int64,
) string {
	t.Helper()
	task2ID := uniqueID("task-2")
	claim2ID := uniqueID("claim-2")
	res2, err := store.ClaimAndEnqueueTx(ctx, host, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task2ID,
			Repo:        repo,
			IssueNumber: 2,
			Status:      workflow.StatePreWriteTriage,
			ClaimEpoch:  0,
		},
		ClaimID:     claim2ID,
		OwningPaths: []string{"internal/forge/**"},
		JobArgs:     taskJobArgs{TaskID: task2ID, Epoch: 0},
		InsertOpts:  &river.InsertOpts{Queue: durable.QueueWriter},
	})
	if err != nil {
		t.Fatalf("ClaimAndEnqueueTx disjoint #2: %v", err)
	}
	if res2.RiverJobID == firstJobID || res2.Claim.ClaimID != claim2ID {
		t.Fatalf("unexpected claim2 result: %+v", res2)
	}

	_, dupErr := store.ClaimAndEnqueueTx(ctx, host, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task1ID,
			Repo:        repo,
			IssueNumber: 1,
			Status:      workflow.StateRevising,
			ClaimEpoch:  0,
		},
		ExpectedEpoch: ptrInt64(0),
		ClaimID:       uniqueID("claim-dup"),
		OwningPaths:   []string{},
		JobArgs:       taskJobArgs{TaskID: task1ID, Epoch: 99},
		InsertOpts:    &river.InsertOpts{Queue: durable.QueueRevise},
	})
	if dupErr == nil {
		t.Fatal("expected partial unique index error for duplicate active claim on same issue")
	}
	t1After, err := store.GetTask(ctx, task1ID)
	if err != nil {
		t.Fatalf("GetTask task1: %v", err)
	}
	if t1After.Status != workflow.StatePreWriteTriage {
		t.Fatalf("expected task1 status rolled back to %q, got %q", workflow.StatePreWriteTriage, t1After.Status)
	}
	if cnt := countJobsByEpoch(ctx, t, pool, task1ID, 99); cnt != 0 {
		t.Fatalf("expected river_job with epoch=99 rolled back, got count=%d", cnt)
	}
	return claim2ID
}

func verifyClaimInsertFailureRollback(ctx context.Context, t *testing.T, store *durable.TaskStore, repo string) {
	t.Helper()
	task3ID := uniqueID("task-3")
	_, insertFailErr := store.ClaimAndEnqueueTx(ctx, failingInserter{err: errors.New("boom insert")}, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task3ID,
			Repo:        repo,
			IssueNumber: 3,
			Status:      workflow.StateQueued,
		},
		ClaimID:     uniqueID("claim-3"),
		OwningPaths: []string{"docs/**"},
		JobArgs:     taskJobArgs{TaskID: task3ID, Epoch: 0},
	})
	if insertFailErr == nil {
		t.Fatal("expected error from failingInserter")
	}
	if _, err := store.GetTask(ctx, task3ID); !errors.Is(err, durable.ErrTaskNotFound) {
		t.Fatalf("expected task3 rolled back on InsertTx failure, got %v", err)
	}
}

func verifyClaimResumeAndCAS(
	ctx context.Context,
	t *testing.T,
	store *durable.TaskStore,
	pool *pgxpool.Pool,
	host *durable.RiverHost,
	repo, task1ID, claim1ID, claim2ID string,
) {
	t.Helper()
	if _, err := store.CompleteClaimCAS(ctx, claim1ID, 99); !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch on CompleteClaimCAS, got %v", err)
	}
	completedClaim, err := store.CompleteClaimCAS(ctx, claim1ID, 0)
	if err != nil {
		t.Fatalf("CompleteClaimCAS: %v", err)
	}
	if completedClaim.Status != durable.ClaimStatusCompleted {
		t.Fatalf("expected completed claim status, got %q", completedClaim.Status)
	}
	if _, err := store.CancelClaimCAS(ctx, claim1ID, 0); !errors.Is(err, durable.ErrClaimNotActive) {
		t.Fatalf("expected ErrClaimNotActive after completion, got %v", err)
	}

	claim1ResumeID := uniqueID("claim-1-e1")
	resumeReq := durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      task1ID,
			Repo:        repo,
			IssueNumber: 1,
			Status:      workflow.StateRevising,
			PendingLane: workflow.OriginLaneRevise,
			OriginLane:  workflow.OriginLaneRevise,
			ClaimEpoch:  1,
		},
		ExpectedEpoch: ptrInt64(5),
		ClaimID:       claim1ResumeID,
		OwningPaths:   []string{"pkg/core/**"},
		JobArgs:       taskJobArgs{TaskID: task1ID, Epoch: 1},
		InsertOpts:    &river.InsertOpts{Queue: durable.QueueRevise},
	}
	if _, err := store.ClaimAndEnqueueTx(ctx, host, resumeReq); !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch on stale resume, got %v", err)
	}

	resumeReq.ExpectedEpoch = ptrInt64(0)
	resumed, err := store.ClaimAndEnqueueTx(ctx, host, resumeReq)
	if err != nil {
		t.Fatalf("ClaimAndEnqueueTx resume epoch 0->1: %v", err)
	}
	if resumed.Task.ClaimEpoch != 1 || resumed.Claim.ClaimEpoch != 1 || resumed.RiverJobID <= 0 {
		t.Fatalf("unexpected resumed claim result: %+v", resumed)
	}

	verifyClaimTxTransitions(ctx, t, store, pool, claim1ResumeID, claim2ID)
}

func verifyClaimTxTransitions(ctx context.Context, t *testing.T, store *durable.TaskStore, pool *pgxpool.Pool, failClaimID, cancelClaimID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin tx: %v", err)
	}
	failedClaim, err := store.FailClaimCASTx(ctx, tx, failClaimID, 1)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("FailClaimCASTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit FailClaimCASTx: %v", err)
	}
	if failedClaim.Status != durable.ClaimStatusFailed {
		t.Fatalf("expected failed status, got %q", failedClaim.Status)
	}

	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin tx2: %v", err)
	}
	cancelledClaim, err := store.CancelClaimCASTx(ctx, tx2, cancelClaimID, 0)
	if err != nil {
		_ = tx2.Rollback(ctx)
		t.Fatalf("CancelClaimCASTx: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit CancelClaimCASTx: %v", err)
	}
	if cancelledClaim.Status != durable.ClaimStatusCancelled {
		t.Fatalf("expected cancelled status, got %q", cancelledClaim.Status)
	}
}

func TestListBlockedTasksByBlockerAndRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, _, _ := newTestTaskStore(t)
	taskID := verifyBlockedTaskLookup(ctx, t, store)
	verifyRunsTracking(ctx, t, store, taskID)
}

func verifyBlockedTaskLookup(ctx context.Context, t *testing.T, store *durable.TaskStore) string {
	t.Helper()
	if _, err := store.ListBlockedTasksByBlocker(ctx, " "); err == nil {
		t.Fatal("expected error for empty blockerRef")
	}

	blockerA := "org/" + uniqueID("blocker") + "#10"
	blockerOther := "org/" + uniqueID("blocker") + "#100"
	repo := "org/" + uniqueID("blocked-repo")

	tBlocked1 := uniqueID("blk-1")
	tBlocked2 := uniqueID("blk-2")
	seed := []durable.Task{
		{TaskID: tBlocked1, Repo: repo, IssueNumber: 1, Status: workflow.StateBlocked, BlockedByIssues: []string{blockerA, blockerOther}},
		{TaskID: tBlocked2, Repo: repo, IssueNumber: 2, Status: workflow.StateBlocked, BlockedByIssues: []string{blockerA}},
		{TaskID: uniqueID("blk-queued"), Repo: repo, IssueNumber: 3, Status: workflow.StateQueued, BlockedByIssues: []string{blockerA}},
		{TaskID: uniqueID("blk-prefix"), Repo: repo, IssueNumber: 4, Status: workflow.StateBlocked, BlockedByIssues: []string{blockerOther}},
	}
	for _, tk := range seed {
		if _, err := store.UpsertTask(ctx, tk); err != nil {
			t.Fatalf("UpsertTask(%s): %v", tk.TaskID, err)
		}
	}

	found, err := store.ListBlockedTasksByBlocker(ctx, blockerA)
	if err != nil {
		t.Fatalf("ListBlockedTasksByBlocker: %v", err)
	}
	if len(found) != 2 {
		t.Fatalf("expected 2 blocked tasks for %q, got %d", blockerA, len(found))
	}
	ids := map[string]bool{found[0].TaskID: true, found[1].TaskID: true}
	if !ids[tBlocked1] || !ids[tBlocked2] {
		t.Fatalf("unexpected blocked tasks returned: %+v", found)
	}
	return tBlocked1
}

func verifyRunsTracking(ctx context.Context, t *testing.T, store *durable.TaskStore, taskID string) {
	t.Helper()
	runID := uniqueID("run-audit")
	started, err := store.RecordRunStart(ctx, durable.RunStartParams{
		RunID:   runID,
		TaskID:  taskID,
		Lane:    "writer",
		Adapter: "opencode",
		Model:   "anthropic/claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("RecordRunStart: %v", err)
	}
	if started.Status != "running" || started.EndedAt != nil {
		t.Fatalf("unexpected started run: %+v", started)
	}

	finished, err := store.RecordRunFinish(ctx, runID, "completed", 0.3425)
	if err != nil {
		t.Fatalf("RecordRunFinish: %v", err)
	}
	if finished.Status != "completed" || finished.EndedAt == nil || finished.CostUSD < 0.3424 || finished.CostUSD > 0.3426 {
		t.Fatalf("unexpected finished run: %+v", finished)
	}
	verifyRunsLookupAndErrors(ctx, t, store, runID)
}

func verifyRunsLookupAndErrors(ctx context.Context, t *testing.T, store *durable.TaskStore, runID string) {
	t.Helper()
	gotRun, err := store.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if gotRun.RunID != runID || gotRun.Status != "completed" {
		t.Fatalf("unexpected GetRun: %+v", gotRun)
	}
	if _, err := store.GetRun(ctx, uniqueID("missing-run")); !errors.Is(err, durable.ErrRunNotFound) {
		t.Fatalf("expected ErrRunNotFound, got %v", err)
	}
	if _, err := store.RecordRunFinish(ctx, uniqueID("missing-run"), "failed", 0); !errors.Is(err, durable.ErrRunNotFound) {
		t.Fatalf("expected ErrRunNotFound on RecordRunFinish, got %v", err)
	}
}

func countTaskJobs(ctx context.Context, t *testing.T, pool *pgxpool.Pool, taskID string) int {
	t.Helper()
	var cnt int
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM factory.river_job WHERE kind = 'durable_test_task_episode' AND args->>'task_id' = $1`,
		taskID,
	).Scan(&cnt)
	if err != nil {
		t.Fatalf("countTaskJobs: %v", err)
	}
	return cnt
}

func countJobsByEpoch(ctx context.Context, t *testing.T, pool *pgxpool.Pool, taskID string, epoch int64) int {
	t.Helper()
	var cnt int
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM factory.river_job WHERE kind = 'durable_test_task_episode' AND args->>'task_id' = $1 AND (args->>'epoch')::bigint = $2`,
		taskID, epoch,
	).Scan(&cnt)
	if err != nil {
		t.Fatalf("countJobsByEpoch: %v", err)
	}
	return cnt
}

func ptrInt64(v int64) *int64 {
	return &v
}
