package archive_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var sharedPG struct {
	hostPort    string
	adminDSN    string
	migratorDSN string
	factoryDSN  string
	reviewDSN   string
	opsDSN      string
}

var testIDSeq atomic.Uint64

func TestMain(m *testing.M) {
	os.Exit(runWithSharedPostgres(m))
}

func runWithSharedPostgres(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	adminCred := localDevCred("postgres")
	pgContainer, err := postgres.Run(
		ctx,
		"postgres:17-alpine",
		postgres.WithDatabase("factory"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword(adminCred),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "start postgres:17-alpine container: %v\n", err)
		return 1
	}
	defer func() {
		if termErr := testcontainers.TerminateContainer(pgContainer); termErr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "terminate postgres container: %v\n", termErr)
		}
	}()

	endpoint, err := pgContainer.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "resolve postgres endpoint: %v\n", err)
		return 1
	}

	sharedPG.hostPort = endpoint
	sharedPG.adminDSN = buildRoleDSN(endpoint, "postgres", adminCred, "")
	sharedPG.migratorDSN = buildRoleDSN(endpoint, "migrator_role", localDevCred("migrator"), "")
	sharedPG.factoryDSN = buildRoleDSN(endpoint, durable.RoleFactory, localDevCred("factory"), durable.SchemaFactory)
	sharedPG.reviewDSN = buildRoleDSN(endpoint, durable.RoleReview, localDevCred("review"), durable.SchemaReview)
	sharedPG.opsDSN = buildRoleDSN(endpoint, durable.RoleOps, localDevCred("ops"), durable.SchemaOps)

	if err := bootstrapAndMigrate(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "bootstrap and migrate test database: %v\n", err)
		return 1
	}
	return m.Run()
}

func bootstrapAndMigrate(ctx context.Context) error {
	adminPool, err := pgxpool.New(ctx, sharedPG.adminDSN)
	if err != nil {
		return fmt.Errorf("open admin pool: %w", err)
	}
	defer adminPool.Close()

	if err := adminPool.Ping(ctx); err != nil {
		return fmt.Errorf("ping admin pool: %w", err)
	}
	if _, err := adminPool.Exec(ctx, migrations.BootstrapRolesSQL()); err != nil {
		return fmt.Errorf("execute BootstrapRolesSQL: %w", err)
	}
	if err := migrations.MigrateAll(ctx, sharedPG.migratorDSN); err != nil {
		return fmt.Errorf("run MigrateAll: %w", err)
	}
	return nil
}

func localDevCred(prefix string) string {
	return prefix + "_local_dev"
}

func buildRoleDSN(hostPort, user, cred, searchPath string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, cred),
		Host:     hostPort,
		Path:     "/factory",
		RawQuery: q.Encode(),
	}
	return u.String()
}

func uniqueID(prefix string) string {
	n := testIDSeq.Add(1)
	return fmt.Sprintf("%s-%d", prefix, n)
}

func openTestFactoryPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenFactoryPool(ctx, sharedPG.factoryDSN)
	if err != nil {
		t.Fatalf("OpenFactoryPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestReviewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenReviewPool(ctx, sharedPG.reviewDSN)
	if err != nil {
		t.Fatalf("OpenReviewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestOpsPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenOpsPool(ctx, sharedPG.opsDSN)
	if err != nil {
		t.Fatalf("OpenOpsPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type sampleJobArgs struct {
	Tag string `json:"tag"`
}

func (sampleJobArgs) Kind() string { return "archive_test_sample_job" }

type sampleWorker struct {
	river.WorkerDefaults[sampleJobArgs]
}

func (*sampleWorker) Work(context.Context, *river.Job[sampleJobArgs]) error { return nil }

func TestPostgresSessionCheckerExemptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	factoryPool := openTestFactoryPool(t)
	opsPool := openTestOpsPool(t)
	cleanFactoryAndOps(ctx, t, factoryPool, opsPool)

	sessionsDir := filepath.Join(t.TempDir(), "sessions")
	now := time.Now().UTC()

	activeRun, humanSess, humanRun, slotRun, runningStepRun, doneRun := seedPostgresSessionsFixture(
		ctx, t, factoryPool, opsPool, sessionsDir, now.Add(-200*time.Hour),
	)

	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention:   config.RetentionConfig{SessionsTTL: config.Duration(168 * time.Hour)},
		SessionsDir: sessionsDir,
		FactoryPool: factoryPool,
		OpsPool:     opsPool,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}

	pruned, err := gc.PruneSessions(ctx)
	if err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("PruneSessions = %d, want 1 (only completed run-done)", pruned)
	}

	assertDirExists(t, filepath.Join(sessionsDir, activeRun), true)
	assertDirExists(t, filepath.Join(sessionsDir, humanSess), true)
	assertDirExists(t, filepath.Join(sessionsDir, humanRun), true)
	assertDirExists(t, filepath.Join(sessionsDir, slotRun), true)
	assertDirExists(t, filepath.Join(sessionsDir, runningStepRun), true)
	assertDirExists(t, filepath.Join(sessionsDir, doneRun), false)
}

func seedPostgresSessionsFixture(
	ctx context.Context,
	t *testing.T,
	factoryPool, opsPool *pgxpool.Pool,
	sessionsDir string,
	oldAge time.Time,
) (activeRun, humanSess, humanRun, slotRun, runningStepRun, doneRun string) {
	t.Helper()
	taskStore := mustTaskStore(t, factoryPool)
	stepStore := mustStepStore(t, factoryPool)

	activeRun = seedActiveClaimTask(ctx, t, factoryPool, taskStore)
	humanRun, humanSess = seedNeedsHumanTask(ctx, t, taskStore, stepStore, sessionsDir)
	doneRun = seedCompletedTask(ctx, t, taskStore)
	slotRun = seedActiveSlotLease(ctx, t, opsPool)
	runningStepRun = seedRunningStep(ctx, t, stepStore)

	for _, name := range []string{activeRun, humanSess, humanRun, slotRun, runningStepRun, doneRun} {
		dir := filepath.Join(sessionsDir, name)
		mustMkdirAll(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "session.db"), []byte("data"), 0o600); err != nil {
			t.Fatalf("write session %s: %v", name, err)
		}
		setTreeMtime(t, dir, oldAge)
	}
	return activeRun, humanSess, humanRun, slotRun, runningStepRun, doneRun
}

func mustTaskStore(t *testing.T, pool *pgxpool.Pool) *durable.TaskStore {
	t.Helper()
	s, err := durable.NewTaskStore(pool)
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	return s
}

func mustStepStore(t *testing.T, pool *pgxpool.Pool) *durable.StepStore {
	t.Helper()
	s, err := durable.NewStepStore(pool)
	if err != nil {
		t.Fatalf("NewStepStore: %v", err)
	}
	return s
}

func seedActiveClaimTask(ctx context.Context, t *testing.T, factoryPool *pgxpool.Pool, taskStore *durable.TaskStore) string {
	t.Helper()
	insertHost, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		Schema:     durable.SchemaFactory,
		InsertOnly: true,
		TestOnly:   true,
	})
	if err != nil {
		t.Fatalf("NewRiverHost insert-only: %v", err)
	}
	activeRun := uniqueID("run-active")
	if _, err := taskStore.ClaimAndEnqueueTx(ctx, insertHost, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:      uniqueID("task-active"),
			Repo:        "org/active",
			IssueNumber: 10,
			Status:      workflow.StateWriting,
			PendingLane: workflow.OriginLaneWriter,
			OriginLane:  workflow.OriginLaneWriter,
			ClaimEpoch:  1,
			ActiveRunID: &activeRun,
		},
		ClaimID:     uniqueID("claim-active"),
		OwningPaths: []string{"pkg/a/**"},
		JobArgs:     sampleJobArgs{Tag: "active"},
		InsertOpts:  &river.InsertOpts{Queue: durable.QueueWriter},
	}); err != nil {
		t.Fatalf("ClaimAndEnqueueTx active: %v", err)
	}
	return activeRun
}

func seedNeedsHumanTask(
	ctx context.Context,
	t *testing.T,
	taskStore *durable.TaskStore,
	stepStore *durable.StepStore,
	sessionsDir string,
) (humanRun, humanSess string) {
	t.Helper()
	humanTask := uniqueID("task-human")
	humanRun = uniqueID("run-human")
	humanSess = "human-opencode-vol"

	if _, err := taskStore.UpsertTask(ctx, durable.Task{
		TaskID:      humanTask,
		Repo:        "org/human",
		IssueNumber: 20,
		Status:      workflow.StateNeedsHumanInput,
		ClaimEpoch:  1,
	}); err != nil {
		t.Fatalf("UpsertTask human: %v", err)
	}
	if _, err := taskStore.RecordRunStart(ctx, durable.RunStartParams{
		RunID:   humanRun,
		TaskID:  humanTask,
		Lane:    "writer",
		Adapter: "opencode",
		Status:  "needs_human_input",
	}); err != nil {
		t.Fatalf("RecordRunStart human: %v", err)
	}
	if _, err := stepStore.CompleteStep(ctx, humanRun, durable.StepPrepareWorkspace, durable.WorkspaceHandle{
		WorkDir:    "/tmp/ws",
		SessionDir: filepath.Join(sessionsDir, humanSess),
	}); err != nil {
		t.Fatalf("CompleteStep human: %v", err)
	}
	return humanRun, humanSess
}

func seedCompletedTask(ctx context.Context, t *testing.T, taskStore *durable.TaskStore) string {
	t.Helper()
	doneTask := uniqueID("task-done")
	doneRun := uniqueID("run-done")
	if _, err := taskStore.UpsertTask(ctx, durable.Task{
		TaskID:      doneTask,
		Repo:        "org/done",
		IssueNumber: 30,
		Status:      workflow.StateCompleted,
		ClaimEpoch:  2,
	}); err != nil {
		t.Fatalf("UpsertTask done: %v", err)
	}
	if _, err := taskStore.RecordRunStart(ctx, durable.RunStartParams{
		RunID:   doneRun,
		TaskID:  doneTask,
		Lane:    "writer",
		Adapter: "opencode",
		Status:  "completed",
	}); err != nil {
		t.Fatalf("RecordRunStart done: %v", err)
	}
	return doneRun
}

func seedActiveSlotLease(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool) string {
	t.Helper()
	leaseMgr, err := durable.NewSlotLeaseManager(opsPool, durable.SlotLeaseConfig{
		DaemonBootID:        uniqueID("boot"),
		MaxActiveContainers: 4,
		PerRepoMaxActive:    2,
	})
	if err != nil {
		t.Fatalf("NewSlotLeaseManager: %v", err)
	}
	slotRun := uniqueID("run-slot")
	if _, err := leaseMgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{
		RunID: slotRun,
		Repo:  "org/slot",
		Lane:  config.LaneWriter,
		TTL:   5 * time.Minute,
	}); err != nil {
		t.Fatalf("AcquireDualSlot: %v", err)
	}
	return slotRun
}

func seedRunningStep(ctx context.Context, t *testing.T, stepStore *durable.StepStore) string {
	t.Helper()
	runningStepRun := uniqueID("run-step-running")
	if _, err := stepStore.BeginStep(ctx, runningStepRun, durable.StepLaunchAgent); err != nil {
		t.Fatalf("BeginStep: %v", err)
	}
	return runningStepRun
}

type seededRiverJobs struct {
	fCompletedOld   int64
	fCancelledOld   int64
	fDiscardedOld   int64
	fCompletedFresh int64
	fScheduledOld   int64
	rCompletedOld   int64
	rCompletedFresh int64
}

func TestPostgresRiverJobPrunerAndPeriodicWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	factoryPool := openTestFactoryPool(t)
	reviewPool := openTestReviewPool(t)
	opsPool := openTestOpsPool(t)
	cleanFactoryAndOps(ctx, t, factoryPool, opsPool)
	clearSchemaRiverJobs(ctx, t, reviewPool, durable.SchemaReview)

	baseNow := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	jobs := seedPeriodicRiverJobs(ctx, t, factoryPool, reviewPool, baseNow)

	baseDir := t.TempDir()
	cachePruner, releaseActiveCache := seedPeriodicDiskState(ctx, t, factoryPool, baseDir, baseNow)
	defer releaseActiveCache()

	containerPruner := &stubContainerPruner{pruned: 2}
	gc := mustPeriodicRetentionGC(t, baseDir, factoryPool, reviewPool, cachePruner, containerPruner, baseNow)
	host := startPeriodicGCHost(ctx, t, factoryPool, gc)

	waitCondition(t, 10*time.Second, func() bool {
		calls, _ := containerPruner.snapshot()
		return calls > 0 &&
			!riverJobExists(ctx, factoryPool, durable.SchemaFactory, jobs.fCompletedOld) &&
			!riverJobExists(ctx, reviewPool, durable.SchemaReview, jobs.rCompletedOld)
	})

	assertSeededRiverJobsAfterGC(ctx, t, factoryPool, reviewPool, jobs)
	assertPeriodicDiskAfterGC(t, baseDir)
	calls, cutoff := containerPruner.snapshot()
	wantCutoff := baseNow.Add(-archive.DefaultContainersTTL)
	if calls < 1 || !cutoff.Equal(wantCutoff) {
		t.Fatalf("containerPruner calls=%d cutoff=%v, want >=1 and %v", calls, cutoff, wantCutoff)
	}

	if _, err := gc.RegisterOnHost(host, archive.PeriodicGCConfig{
		Interval:   2 * time.Hour,
		JobID:      uniqueID("dynamic-gc"),
		RunOnStart: false,
	}); err != nil {
		t.Fatalf("RegisterOnHost: %v", err)
	}
}

func seedPeriodicRiverJobs(ctx context.Context, t *testing.T, factoryPool, reviewPool *pgxpool.Pool, baseNow time.Time) seededRiverJobs {
	t.Helper()
	oldFinalized := baseNow.Add(-800 * time.Hour)
	freshFinalized := baseNow.Add(-2 * time.Hour)
	return seededRiverJobs{
		fCompletedOld:   insertTestRiverJob(ctx, t, factoryPool, durable.SchemaFactory, "completed", &oldFinalized),
		fCancelledOld:   insertTestRiverJob(ctx, t, factoryPool, durable.SchemaFactory, "cancelled", &oldFinalized),
		fDiscardedOld:   insertTestRiverJob(ctx, t, factoryPool, durable.SchemaFactory, "discarded", &oldFinalized),
		fCompletedFresh: insertTestRiverJob(ctx, t, factoryPool, durable.SchemaFactory, "completed", &freshFinalized),
		fScheduledOld:   insertTestRiverJob(ctx, t, factoryPool, durable.SchemaFactory, "scheduled", nil),
		rCompletedOld:   insertTestRiverJob(ctx, t, reviewPool, durable.SchemaReview, "completed", &oldFinalized),
		rCompletedFresh: insertTestRiverJob(ctx, t, reviewPool, durable.SchemaReview, "completed", &freshFinalized),
	}
}

func seedPeriodicDiskState(
	ctx context.Context,
	t *testing.T,
	factoryPool *pgxpool.Pool,
	baseDir string,
	baseNow time.Time,
) (*archive.FSCacheVolumePruner, func()) {
	t.Helper()
	artifactsDir := filepath.Join(baseDir, "artifacts")
	clonesDir := filepath.Join(baseDir, "clones")
	sessionsDir := filepath.Join(baseDir, "sessions")
	cacheDir := filepath.Join(baseDir, "caches")

	store, err := archive.NewFSArtifactStore(artifactsDir)
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}
	writeArtifactWithAge(t, store, "org/repo", "run-old", "manifest.json", baseNow.Add(-800*time.Hour))
	writeArtifactWithAge(t, store, "org/repo", "run-new", "manifest.json", baseNow.Add(-1*time.Hour))

	makeCloneDir(t, filepath.Join(clonesDir, "clone-old"), true, baseNow.Add(-48*time.Hour))
	makeCloneDir(t, filepath.Join(clonesDir, "clone-new"), true, baseNow.Add(-1*time.Hour))

	taskStore := mustTaskStore(t, factoryPool)
	if _, err := taskStore.UpsertTask(ctx, durable.Task{
		TaskID:      "task-keep-human",
		Repo:        "org/repo",
		IssueNumber: 99,
		Status:      workflow.StateNeedsHumanInput,
		ClaimEpoch:  1,
	}); err != nil {
		t.Fatalf("UpsertTask human: %v", err)
	}
	for _, sName := range []string{"task-keep-human", "expired-session"} {
		dir := filepath.Join(sessionsDir, sName)
		mustMkdirAll(t, dir)
		setTreeMtime(t, dir, baseNow.Add(-200*time.Hour))
	}

	cacheClock := newControllableClock(baseNow.Add(-200 * time.Hour))
	cachePruner, err := archive.NewFSCacheVolumePruner(cacheDir, archive.WithCacheClock(cacheClock.Now))
	if err != nil {
		t.Fatalf("NewFSCacheVolumePruner: %v", err)
	}
	if err := cachePruner.WithReadLease(ctx, "cache-old", func(r *os.Root) error {
		return r.WriteFile("mod.zip", []byte("old"), 0o600)
	}); err != nil {
		t.Fatalf("WithReadLease cache-old: %v", err)
	}
	releaseActiveCache, err := cachePruner.Acquire("cache-active")
	if err != nil {
		t.Fatalf("Acquire cache-active: %v", err)
	}
	mustMkdirAll(t, filepath.Join(cacheDir, "cache-active"))
	cacheClock.Advance(200 * time.Hour)
	return cachePruner, releaseActiveCache
}

func mustPeriodicRetentionGC(
	t *testing.T,
	baseDir string,
	factoryPool, reviewPool *pgxpool.Pool,
	cachePruner *archive.FSCacheVolumePruner,
	containerPruner archive.ContainerPruner,
	baseNow time.Time,
) *archive.RetentionGC {
	t.Helper()
	gc, err := archive.NewRetentionGC(archive.RetentionGCConfig{
		Retention: config.RetentionConfig{
			ArtifactsTTL:          config.Duration(720 * time.Hour),
			ClonesTTL:             config.Duration(24 * time.Hour),
			SessionsTTL:           config.Duration(168 * time.Hour),
			RiverJobsTTL:          config.Duration(720 * time.Hour),
			UnusedCacheVolumesTTL: config.Duration(168 * time.Hour),
		},
		ArtifactsDir:      filepath.Join(baseDir, "artifacts"),
		ClonesDir:         filepath.Join(baseDir, "clones"),
		SessionsDir:       filepath.Join(baseDir, "sessions"),
		FactoryPool:       factoryPool,
		ReviewPool:        reviewPool,
		CacheVolumePruner: cachePruner,
		ContainerPruner:   containerPruner,
		ContainersTTL:     archive.DefaultContainersTTL,
		Now:               func() time.Time { return baseNow },
	})
	if err != nil {
		t.Fatalf("NewRetentionGC: %v", err)
	}
	return gc
}

func startPeriodicGCHost(ctx context.Context, t *testing.T, factoryPool *pgxpool.Pool, gc *archive.RetentionGC) *durable.RiverHost {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, &sampleWorker{})
	periodicJob, err := archive.RegisterRetentionGC(workers, gc, archive.PeriodicGCConfig{
		Interval:   time.Hour,
		Queue:      durable.QueueIntake,
		JobID:      uniqueID("periodic-gc"),
		RunOnStart: true,
	})
	if err != nil {
		t.Fatalf("RegisterRetentionGC: %v", err)
	}
	host, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		Schema:            durable.SchemaFactory,
		Workers:           workers,
		PeriodicJobs:      []*river.PeriodicJob{periodicJob},
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 30 * time.Millisecond,
		TestOnly:          true,
		Concurrency:       config.ConcurrencyConfig{Lanes: map[config.Lane]int{config.LaneIntake: 2}},
	})
	if err != nil {
		t.Fatalf("NewRiverHost: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("RiverHost.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = host.StopAndDrain(stopCtx)
	})
	return host
}

func assertSeededRiverJobsAfterGC(ctx context.Context, t *testing.T, factoryPool, reviewPool *pgxpool.Pool, jobs seededRiverJobs) {
	t.Helper()
	if riverJobExists(ctx, factoryPool, durable.SchemaFactory, jobs.fCancelledOld) {
		t.Fatal("expected old cancelled factory job to be pruned")
	}
	if riverJobExists(ctx, factoryPool, durable.SchemaFactory, jobs.fDiscardedOld) {
		t.Fatal("expected old discarded factory job to be pruned")
	}
	if !riverJobExists(ctx, factoryPool, durable.SchemaFactory, jobs.fCompletedFresh) {
		t.Fatal("expected fresh completed factory job to be preserved")
	}
	if !riverJobExists(ctx, factoryPool, durable.SchemaFactory, jobs.fScheduledOld) {
		t.Fatal("expected scheduled factory job to be preserved")
	}
	if !riverJobExists(ctx, reviewPool, durable.SchemaReview, jobs.rCompletedFresh) {
		t.Fatal("expected fresh completed review job to be preserved")
	}
}

func assertPeriodicDiskAfterGC(t *testing.T, baseDir string) {
	t.Helper()
	assertDirExists(t, filepath.Join(baseDir, "artifacts/org/repo/run-old"), false)
	assertDirExists(t, filepath.Join(baseDir, "artifacts/org/repo/run-new"), true)
	assertDirExists(t, filepath.Join(baseDir, "clones/clone-old"), false)
	assertDirExists(t, filepath.Join(baseDir, "clones/clone-new"), true)
	assertDirExists(t, filepath.Join(baseDir, "sessions/task-keep-human"), true)
	assertDirExists(t, filepath.Join(baseDir, "sessions/expired-session"), false)
	assertDirExists(t, filepath.Join(baseDir, "caches/cache-old"), false)
	assertDirExists(t, filepath.Join(baseDir, "caches/cache-active"), true)
}

func cleanFactoryAndOps(ctx context.Context, t *testing.T, factoryPool, opsPool *pgxpool.Pool) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM factory.run_steps`,
		`DELETE FROM factory.runs`,
		`DELETE FROM factory.task_claims`,
		`DELETE FROM factory.tasks`,
		`DELETE FROM factory.river_job`,
	} {
		if _, err := factoryPool.Exec(ctx, q); err != nil {
			t.Fatalf("clean factory (%s): %v", q, err)
		}
	}
	if opsPool != nil {
		if _, err := opsPool.Exec(ctx, `DELETE FROM ops.slot_leases`); err != nil {
			t.Fatalf("clean ops.slot_leases: %v", err)
		}
	}
}

func clearSchemaRiverJobs(ctx context.Context, t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	var q string
	switch schema {
	case durable.SchemaFactory:
		q = `DELETE FROM factory.river_job`
	case durable.SchemaReview:
		q = `DELETE FROM review.river_job`
	default:
		t.Fatalf("unsupported schema %q", schema)
	}
	if _, err := pool.Exec(ctx, q); err != nil {
		t.Fatalf("clear %s.river_job: %v", schema, err)
	}
}

func insertTestRiverJob(
	ctx context.Context,
	t *testing.T,
	pool *pgxpool.Pool,
	schema string,
	state string,
	finalizedAt *time.Time,
) int64 {
	t.Helper()
	argsBytes, err := json.Marshal(sampleJobArgs{Tag: state})
	if err != nil {
		t.Fatalf("marshal job args: %v", err)
	}
	var q string
	switch schema {
	case durable.SchemaFactory:
		q = `INSERT INTO factory.river_job (kind, args, state, max_attempts, queue, finalized_at, created_at, scheduled_at)
			VALUES ($1, $2::jsonb, $3, 3, $4, $5, $6, $6) RETURNING id`
	case durable.SchemaReview:
		q = `INSERT INTO review.river_job (kind, args, state, max_attempts, queue, finalized_at, created_at, scheduled_at)
			VALUES ($1, $2::jsonb, $3, 3, $4, $5, $6, $6) RETURNING id`
	default:
		t.Fatalf("unsupported schema %q", schema)
	}
	ts := time.Now().UTC()
	if finalizedAt != nil {
		ts = *finalizedAt
	}
	var id int64
	if err := pool.QueryRow(ctx, q, sampleJobArgs{}.Kind(), string(argsBytes), state, durable.QueueIntake, finalizedAt, ts).Scan(&id); err != nil {
		t.Fatalf("insert %s.river_job (%s): %v", schema, state, err)
	}
	return id
}

func riverJobExists(ctx context.Context, pool *pgxpool.Pool, schema string, id int64) bool {
	var q string
	switch schema {
	case durable.SchemaFactory:
		q = `SELECT EXISTS (SELECT 1 FROM factory.river_job WHERE id = $1)`
	case durable.SchemaReview:
		q = `SELECT EXISTS (SELECT 1 FROM review.river_job WHERE id = $1)`
	default:
		return false
	}
	var exists bool
	if err := pool.QueryRow(ctx, q, id).Scan(&exists); err != nil {
		return false
	}
	return exists
}

func waitCondition(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}
