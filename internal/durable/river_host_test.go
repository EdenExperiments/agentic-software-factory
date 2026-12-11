package durable_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type drainJobArgs struct {
	TaskID string `json:"task_id"`
}

func (drainJobArgs) Kind() string { return "durable_drain_test_job" }

type drainWorker struct {
	river.WorkerDefaults[drainJobArgs]
	started  chan string
	release  chan struct{}
	finished *atomic.Int64
}

func (w *drainWorker) Work(_ context.Context, job *river.Job[drainJobArgs]) error {
	w.started <- job.Args.TaskID
	<-w.release
	w.finished.Add(1)
	return nil
}

type periodicSweepArgs struct {
	Tag string `json:"tag"`
}

func (periodicSweepArgs) Kind() string { return "durable_periodic_sweep_job" }

type periodicSweepWorker struct {
	river.WorkerDefaults[periodicSweepArgs]
	seen chan string
}

func (w *periodicSweepWorker) Work(_ context.Context, job *river.Job[periodicSweepArgs]) error {
	w.seen <- job.Args.Tag
	return nil
}

type reviewLaneArgs struct {
	PRNumber int64 `json:"pr_number"`
}

func (reviewLaneArgs) Kind() string { return "durable_review_lane_job" }

type reviewLaneWorker struct {
	river.WorkerDefaults[reviewLaneArgs]
	seen chan int64
}

func (w *reviewLaneWorker) Work(_ context.Context, job *river.Job[reviewLaneArgs]) error {
	w.seen <- job.Args.PRNumber
	return nil
}

func clearSchemaRiverJobs(ctx context.Context, t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `DELETE FROM `+schema+`.river_job`); err != nil {
		t.Fatalf("clear %s.river_job: %v", schema, err)
	}
}

func TestRiverHostValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := durable.NewRiverHost(nil, durable.RiverHostConfig{}); err == nil {
		t.Fatal("expected error for nil pool")
	}

	factoryPool := openTestFactoryPool(t)
	if _, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{Schema: durable.SchemaOps}); err == nil {
		t.Fatal("expected error for invalid River schema ops")
	}

	pJob := river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return periodicSweepArgs{Tag: "x"}, nil },
		nil,
	)
	if _, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		InsertOnly:   true,
		PeriodicJobs: []*river.PeriodicJob{pJob},
	}); err == nil {
		t.Fatal("expected error when PeriodicJobs set on insert-only host")
	}

	verifyInsertOnlyErrors(ctx, t, factoryPool, pJob)
}

func verifyInsertOnlyErrors(ctx context.Context, t *testing.T, factoryPool *pgxpool.Pool, pJob *river.PeriodicJob) {
	t.Helper()
	insertHost, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		InsertOnly: true,
		TestOnly:   true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost insert-only: %v", err)
	}
	if insertHost.Schema() != durable.SchemaFactory || insertHost.Client() == nil {
		t.Fatalf("unexpected insertHost metadata: schema=%q client=%v", insertHost.Schema(), insertHost.Client())
	}
	if err := insertHost.Start(ctx); err == nil {
		t.Fatal("expected error starting insert-only host")
	}
	if _, err := insertHost.RegisterPeriodicJob(nil); err == nil {
		t.Fatal("expected error registering nil periodic job")
	}
	if _, err := insertHost.RegisterPeriodicJob(pJob); err == nil {
		t.Fatal("expected error registering periodic job on insert-only host")
	}
	if _, err := insertHost.Insert(ctx, nil, nil); err == nil {
		t.Fatal("expected error inserting nil args")
	}
	if _, err := insertHost.InsertTx(ctx, nil, drainJobArgs{TaskID: "t"}, nil); err == nil {
		t.Fatal("expected error inserting with nil tx")
	}

	tx, err := factoryPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := insertHost.InsertTx(ctx, tx, nil, nil); err == nil {
		t.Fatal("expected error inserting nil args in tx")
	}
	if _, err := insertHost.InsertLaneTx(ctx, tx, config.Lane("invalid"), drainJobArgs{TaskID: "t"}, nil); err == nil {
		t.Fatal("expected error inserting onto unknown lane")
	}
}

func TestRiverHostEnqueueExecuteAndStopAndDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	factoryPool := openTestFactoryPool(t)
	clearSchemaRiverJobs(ctx, t, factoryPool, durable.SchemaFactory)

	store, err := durable.NewTaskStore(factoryPool)
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}

	startedCh := make(chan string, 1)
	releaseCh := make(chan struct{})
	var finished atomic.Int64
	host := startDrainWorkerHost(ctx, t, factoryPool, startedCh, releaseCh, &finished)

	taskID := uniqueID("task-drain")
	claimRes, err := store.ClaimAndEnqueueTx(ctx, host, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      taskID,
			Repo:        "org/" + uniqueID("drain-repo"),
			IssueNumber: 12,
			Status:      workflow.StateWriting,
			PendingLane: workflow.OriginLaneWriter,
			OriginLane:  workflow.OriginLaneWriter,
			ClaimEpoch:  0,
		},
		ClaimID:     uniqueID("claim-drain"),
		OwningPaths: []string{"internal/durable/**"},
		JobArgs:     drainJobArgs{TaskID: taskID},
		InsertOpts:  &river.InsertOpts{Queue: durable.QueueWriter},
	})
	if err != nil {
		t.Fatalf("ClaimAndEnqueueTx: %v", err)
	}
	if claimRes.RiverJobID <= 0 {
		t.Fatalf("expected positive river job ID, got %d", claimRes.RiverJobID)
	}

	awaitChanValue(t, "worker start", startedCh, taskID)
	assertDrainWaitsUntilRelease(t, host, releaseCh, &finished)
}

func startDrainWorkerHost(
	ctx context.Context,
	t *testing.T,
	pool *pgxpool.Pool,
	started chan string,
	release chan struct{},
	finished *atomic.Int64,
) *durable.RiverHost {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, &drainWorker{started: started, release: release, finished: finished})

	host, err := durable.NewRiverHost(pool, durable.RiverHostConfig{
		Schema:            durable.SchemaFactory,
		Workers:           workers,
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 40 * time.Millisecond,
		TestOnly:          true,
		Concurrency:       config.ConcurrencyConfig{Lanes: map[config.Lane]int{config.LaneWriter: 2}},
	})
	if err != nil {
		t.Fatalf("NewRiverHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("RiverHost.Start: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = host.StopAndCancel(stopCtx)
	})
	return host
}

func assertDrainWaitsUntilRelease(t *testing.T, host *durable.RiverHost, releaseCh chan struct{}, finished *atomic.Int64) {
	t.Helper()
	drainDone := make(chan error, 1)
	go func() {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer drainCancel()
		drainDone <- host.StopAndDrain(drainCtx)
	}()

	select {
	case err := <-drainDone:
		t.Fatalf("StopAndDrain returned early before active job completed: err=%v", err)
	case <-time.After(80 * time.Millisecond):
	}
	if finished.Load() != 0 {
		t.Fatalf("expected finished=0 while blocked, got %d", finished.Load())
	}

	close(releaseCh)

	select {
	case err := <-drainDone:
		if err != nil {
			t.Fatalf("StopAndDrain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StopAndDrain")
	}

	select {
	case <-host.Stopped():
	case <-time.After(2 * time.Second):
		t.Fatal("expected host.Stopped() channel closed after StopAndDrain")
	}
	if finished.Load() != 1 {
		t.Fatalf("expected finished=1 after StopAndDrain, got %d", finished.Load())
	}
}

func awaitChanValue[T comparable](t *testing.T, label string, ch <-chan T, want T) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("%s got %v, want %v", label, got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestRiverHostPeriodicJobsAndReviewSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	verifyPeriodicJobs(ctx, t)
	verifyReviewSchemaHost(ctx, t)
}

func verifyPeriodicJobs(ctx context.Context, t *testing.T) {
	t.Helper()
	factoryPool := openTestFactoryPool(t)
	clearSchemaRiverJobs(ctx, t, factoryPool, durable.SchemaFactory)

	seenPeriodic := make(chan string, 4)
	factoryWorkers := river.NewWorkers()
	river.AddWorker(factoryWorkers, &periodicSweepWorker{seen: seenPeriodic})

	startupJob := river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) {
			return periodicSweepArgs{Tag: "startup"}, &river.InsertOpts{Queue: durable.QueueIntake}
		},
		&river.PeriodicJobOpts{ID: uniqueID("periodic-startup"), RunOnStart: true},
	)

	factoryHost, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		Schema:            durable.SchemaFactory,
		Workers:           factoryWorkers,
		PeriodicJobs:      []*river.PeriodicJob{startupJob},
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 40 * time.Millisecond,
		TestOnly:          true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost periodic: %v", err)
	}
	if err := factoryHost.Start(ctx); err != nil {
		t.Fatalf("factoryHost.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = factoryHost.StopAndDrain(stopCtx)
	}()

	awaitChanValue(t, "startup periodic job", seenPeriodic, "startup")

	if _, err := factoryHost.RegisterPeriodicJob(river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) {
			return periodicSweepArgs{Tag: "dynamic"}, &river.InsertOpts{Queue: durable.QueueIntake}
		},
		&river.PeriodicJobOpts{ID: uniqueID("periodic-dynamic"), RunOnStart: true},
	)); err != nil {
		t.Fatalf("RegisterPeriodicJob: %v", err)
	}

	awaitChanValue(t, "dynamic periodic job", seenPeriodic, "dynamic")
}

func verifyReviewSchemaHost(ctx context.Context, t *testing.T) {
	t.Helper()
	reviewPool := openTestReviewPool(t)
	clearSchemaRiverJobs(ctx, t, reviewPool, durable.SchemaReview)

	seenPR := make(chan int64, 1)
	reviewWorkers := river.NewWorkers()
	river.AddWorker(reviewWorkers, &reviewLaneWorker{seen: seenPR})

	reviewHost, err := durable.NewRiverHost(reviewPool, durable.RiverHostConfig{
		Schema:            durable.SchemaReview,
		Workers:           reviewWorkers,
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 40 * time.Millisecond,
		TestOnly:          true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost review schema: %v", err)
	}
	if err := reviewHost.Start(ctx); err != nil {
		t.Fatalf("reviewHost.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = reviewHost.StopAndDrain(stopCtx)
	}()

	tx, err := reviewPool.Begin(ctx)
	if err != nil {
		t.Fatalf("reviewPool.Begin: %v", err)
	}
	res, err := reviewHost.InsertLaneTx(ctx, tx, config.LanePRReview, reviewLaneArgs{PRNumber: 88}, nil)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("InsertLaneTx review: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit review tx: %v", err)
	}
	if res.Job.Queue != durable.QueuePRReview {
		t.Fatalf("expected queue %q, got %q", durable.QueuePRReview, res.Job.Queue)
	}

	awaitChanValue(t, "review schema job", seenPR, int64(88))
}

func TestRiverHostPreservesOldFinalizedJobsByDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	factoryPool := openTestFactoryPool(t)
	clearSchemaRiverJobs(ctx, t, factoryPool, durable.SchemaFactory)

	if _, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		CompletedJobRetentionPeriod: -2 * time.Second,
	}); err == nil {
		t.Fatal("expected error for invalid CompletedJobRetentionPeriod < -1")
	}

	oldFinalized := time.Now().UTC().Add(-800 * time.Hour)
	var oldCompletedID, oldCancelledID, oldDiscardedID int64
	for _, tc := range []struct {
		state string
		dst   *int64
	}{
		{state: "completed", dst: &oldCompletedID},
		{state: "cancelled", dst: &oldCancelledID},
		{state: "discarded", dst: &oldDiscardedID},
	} {
		if err := factoryPool.QueryRow(ctx, `
			INSERT INTO factory.river_job (kind, args, state, max_attempts, queue, finalized_at, created_at, scheduled_at)
			VALUES ('durable_periodic_sweep_job', '{"tag":"old"}'::jsonb, $1, 3, $2, $3, $3, $3)
			RETURNING id
		`, tc.state, durable.QueueIntake, oldFinalized).Scan(tc.dst); err != nil {
			t.Fatalf("insert old %s job: %v", tc.state, err)
		}
	}

	seenPeriodic := make(chan string, 2)
	workers := river.NewWorkers()
	river.AddWorker(workers, &periodicSweepWorker{seen: seenPeriodic})
	startupJob := river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) {
			return periodicSweepArgs{Tag: "cleaner-check"}, &river.InsertOpts{Queue: durable.QueueIntake}
		},
		&river.PeriodicJobOpts{ID: uniqueID("cleaner-check"), RunOnStart: true},
	)

	host, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		Schema:            durable.SchemaFactory,
		Workers:           workers,
		PeriodicJobs:      []*river.PeriodicJob{startupJob},
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 30 * time.Millisecond,
		TestOnly:          true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("RiverHost.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = host.StopAndDrain(stopCtx)
	}()

	awaitChanValue(t, "periodic job", seenPeriodic, "cleaner-check")
	// Allow River maintenance services to run an initial tick after startup.
	time.Sleep(150 * time.Millisecond)

	for _, tc := range []struct {
		label string
		id    int64
	}{
		{label: "completed", id: oldCompletedID},
		{label: "cancelled", id: oldCancelledID},
		{label: "discarded", id: oldDiscardedID},
	} {
		var exists bool
		if err := factoryPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM factory.river_job WHERE id = $1)`, tc.id).Scan(&exists); err != nil {
			t.Fatalf("check %s job existence: %v", tc.label, err)
		}
		if !exists {
			t.Fatalf("expected old %s job (id=%d) to be preserved by RiverHost when built-in JobCleaner is disabled", tc.label, tc.id)
		}
	}
}
