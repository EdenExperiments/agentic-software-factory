package factory_test

import (
	"context"
	"errors"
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

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var sharedPG struct {
	adminDSN    string
	migratorDSN string
	factoryDSN  string
	opsDSN      string
}

var pgSeq atomic.Int64

func TestMain(m *testing.M) {
	os.Exit(runFactoryTestsWithPostgres(m))
}

func runFactoryTestsWithPostgres(m *testing.M) int {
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

	sharedPG.adminDSN = buildPGDSN(endpoint, "postgres", adminCred, "")
	sharedPG.migratorDSN = buildPGDSN(endpoint, "migrator_role", localDevCred("migrator"), "")
	sharedPG.factoryDSN = buildPGDSN(endpoint, durable.RoleFactory, localDevCred("factory"), durable.SchemaFactory)
	sharedPG.opsDSN = buildPGDSN(endpoint, durable.RoleOps, localDevCred("ops"), durable.SchemaOps)

	if err := bootstrapFactoryTestDB(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "bootstrap test db: %v\n", err)
		return 1
	}
	return m.Run()
}

func bootstrapFactoryTestDB(ctx context.Context) error {
	adminPool, err := pgxpool.New(ctx, sharedPG.adminDSN)
	if err != nil {
		return err
	}
	defer adminPool.Close()

	if _, err := adminPool.Exec(ctx, migrations.BootstrapRolesSQL()); err != nil {
		return err
	}
	return migrations.MigrateAll(ctx, sharedPG.migratorDSN)
}

func buildPGDSN(hostPort, user, cred, searchPath string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	return (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, cred),
		Host:     hostPort,
		Path:     "/factory",
		RawQuery: q.Encode(),
	}).String()
}

type pgE2EEnv struct {
	factoryPool *pgxpool.Pool
	opsPool     *pgxpool.Pool
	taskStore   *durable.TaskStore
	stepStore   *durable.StepStore
	slotLeaser  *durable.SlotLeaseManager
	riverHost   *durable.RiverHost
	backend     *factory.PostgresBackend
	budget      *ops.PostgresBudgetStore
	opsState    *ops.PostgresOpsStateStore
	forge       *forgefake.FakeForge
	agent       *agentfake.FakeAgentAdapter
	svc         *factory.Service
	repo        forge.RepoID
	remoteDir   string
	dataDir     string
}

func localDevCred(role string) string {
	return role + "_local_dev"
}

type pgStoresBundle struct {
	factoryPool *pgxpool.Pool
	opsPool     *pgxpool.Pool
	taskStore   *durable.TaskStore
	stepStore   *durable.StepStore
	slotLeaser  *durable.SlotLeaseManager
	budget      *ops.PostgresBudgetStore
	opsState    *ops.PostgresOpsStateStore
}

func initPGPoolsAndStores(ctx context.Context, t *testing.T) pgStoresBundle {
	t.Helper()
	factoryPool, err := durable.OpenFactoryPool(ctx, sharedPG.factoryDSN)
	if err != nil {
		t.Fatalf("OpenFactoryPool: %v", err)
	}
	t.Cleanup(factoryPool.Close)

	opsPool, err := durable.OpenOpsPool(ctx, sharedPG.opsDSN)
	if err != nil {
		t.Fatalf("OpenOpsPool: %v", err)
	}
	t.Cleanup(opsPool.Close)

	resetPostgresTestTables(ctx, t, factoryPool, opsPool)

	taskStore, err := durable.NewTaskStore(factoryPool)
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	stepStore, err := durable.NewStepStore(factoryPool)
	if err != nil {
		t.Fatalf("NewStepStore: %v", err)
	}
	slotLeaser, err := durable.NewSlotLeaseManager(opsPool, durable.SlotLeaseConfig{
		DaemonBootID:        fmt.Sprintf("boot-%d", pgSeq.Add(1)),
		MaxActiveContainers: 2,
		PerRepoMaxActive:    2,
	})
	if err != nil {
		t.Fatalf("NewSlotLeaseManager: %v", err)
	}
	budget, err := ops.NewPostgresBudgetStore(opsPool, ops.BudgetConfig{
		DefaultTaskCapUSD:        10.0,
		DefaultRepoDailyCapUSD:   50.0,
		DefaultGlobalDailyCapUSD: 100.0,
	})
	if err != nil {
		t.Fatalf("NewPostgresBudgetStore: %v", err)
	}
	opsState, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{
		BootID: "boot-pg-e2e",
	})
	if err != nil {
		t.Fatalf("NewPostgresOpsStateStore: %v", err)
	}
	t.Cleanup(func() { _ = opsState.Close() })

	return pgStoresBundle{
		factoryPool: factoryPool,
		opsPool:     opsPool,
		taskStore:   taskStore,
		stepStore:   stepStore,
		slotLeaser:  slotLeaser,
		budget:      budget,
		opsState:    opsState,
	}
}

func setupPostgresE2EEnv(t *testing.T, workersFn func(*factory.Service, *river.Workers)) *pgE2EEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stores := initPGPoolsAndStores(ctx, t)
	factoryPool, opsPool := stores.factoryPool, stores.opsPool
	taskStore, stepStore, slotLeaser := stores.taskStore, stores.stepStore, stores.slotLeaser
	budget, opsState := stores.budget, stores.opsState

	workers := river.NewWorkers()
	host, err := durable.NewRiverHost(factoryPool, durable.RiverHostConfig{
		Schema:            durable.SchemaFactory,
		Workers:           workers,
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 30 * time.Millisecond,
		TestOnly:          true,
		Concurrency: config.ConcurrencyConfig{
			Lanes: map[config.Lane]int{
				config.LaneWriter: 2,
				config.LaneRevise: 1,
				config.LaneCIFix:  1,
				config.LaneRebase: 1,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRiverHost: %v", err)
	}

	backend, err := factory.NewPostgresBackend(factory.PostgresBackendConfig{
		FactoryPool: factoryPool,
		TaskStore:   taskStore,
		StepStore:   stepStore,
		SlotLeaser:  slotLeaser,
		RiverHost:   host,
	})
	if err != nil {
		t.Fatalf("NewPostgresBackend: %v", err)
	}

	remoteDir, _ := initTestRemoteRepo(t)
	repo := forge.RepoID{Owner: "org", Name: fmt.Sprintf("pgdemo-%d", pgSeq.Add(1))}
	dataDir := t.TempDir()

	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
		CloneURL:      remoteDir,
	})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	ff.SeedCoAuthor(forge.CoAuthor{ID: 77, Login: "alice", Name: "Alice Dev", Email: "77+alice@users.noreply.github.com"})

	ag := agentfake.NewFakeAgentAdapter(agentfake.Config{})
	artifacts, err := archive.NewFSArtifactStore(filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}

	svc := buildPGService(t, dataDir, repo, backend, ff, ag, budget, opsState, artifacts)
	if workersFn != nil {
		workersFn(svc, workers)
	} else if err := svc.RegisterWorkers(workers); err != nil {
		t.Fatalf("RegisterWorkers: %v", err)
	}

	riverCtx, riverCancel := context.WithCancel(context.Background())
	if err := host.Start(riverCtx); err != nil {
		riverCancel()
		t.Fatalf("RiverHost.Start: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		riverCancel()
		_ = host.StopAndDrain(stopCtx)
	})

	return &pgE2EEnv{
		factoryPool: factoryPool,
		opsPool:     opsPool,
		taskStore:   taskStore,
		stepStore:   stepStore,
		slotLeaser:  slotLeaser,
		riverHost:   host,
		backend:     backend,
		budget:      budget,
		opsState:    opsState,
		forge:       ff,
		agent:       ag,
		svc:         svc,
		repo:        repo,
		remoteDir:   remoteDir,
		dataDir:     dataDir,
	}
}

func buildPGService(
	t *testing.T,
	dataDir string,
	repo forge.RepoID,
	backend *factory.PostgresBackend,
	ff *forgefake.FakeForge,
	ag *agentfake.FakeAgentAdapter,
	budget *ops.PostgresBudgetStore,
	opsState *ops.PostgresOpsStateStore,
	artifacts *archive.FSArtifactStore,
) *factory.Service {
	t.Helper()
	daemonCfg := config.DaemonConfig{
		Version: 1,
		DataDir: dataDir,
		GitHub:  config.GitHubConfig{AuthMode: "pat", AllowPublicRepos: false},
		Models: config.ModelsConfig{
			Aliases: map[string]string{
				"fast":     "anthropic/claude-haiku-4-5",
				"standard": "anthropic/claude-sonnet-4-6",
				"frontier": "anthropic/claude-opus-4-6",
			},
		},
		Budgets: config.DaemonBudgetsConfig{
			GlobalMaxCostUSDPerDay:      100,
			DefaultRepoMaxCostUSDPerDay: 50,
			DefaultMaxCostUSDPerTask:    config.RiskTieredBudget{Low: 4, Medium: 10, High: 15},
			ReservationTTL:              config.Duration(30 * time.Minute),
		},
		Concurrency: config.ConcurrencyConfig{
			MaxActiveContainers: 2,
			PerRepoMaxActive:    2,
			Lanes:               map[config.Lane]int{config.LaneWriter: 2},
		},
		Sandbox: config.DaemonSandboxConfig{
			WriterRuntime:        "docker",
			PathARuntime:         "runsc",
			AllowedImagePrefixes: []string{"ghcr.io/org/"},
			RequireDigestPinning: true,
		},
		EnrolledRepos: []config.EnrolledRepoConfig{{Owner: repo.Owner, Name: repo.Name, Enabled: true}},
	}
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Sandbox.Image = "ghcr.io/org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig:      daemonCfg,
		DefaultRepoConfig: repoCfg,
		Backend:           backend,
		GitForge:          ff,
		WorkTracker:       ff,
		Agent:             ag,
		Budget:            budget,
		OpsState:          opsState,
		Artifacts:         artifacts,
		GateRunner:        noopGateRunner{},
		GitPusher:         factory.NewAskPassGitPusher(nil),
		DataDir:           dataDir,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func resetPostgresTestTables(ctx context.Context, t *testing.T, factoryPool, opsPool *pgxpool.Pool) {
	t.Helper()
	for _, stmt := range []string{
		`DELETE FROM factory.run_steps`,
		`DELETE FROM factory.runs`,
		`DELETE FROM factory.task_claims`,
		`DELETE FROM factory.tasks`,
		`DELETE FROM factory.river_job`,
	} {
		if _, err := factoryPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("cleanup factory table (%s): %v", stmt, err)
		}
	}
	for _, stmt := range []string{
		`DELETE FROM ops.budget_ledger`,
		`DELETE FROM ops.slot_leases`,
		`UPDATE ops.daemon_state SET state = 'running' WHERE id = 1`,
	} {
		if _, err := opsPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("cleanup ops table (%s): %v", stmt, err)
		}
	}
}

func TestPostgresE2E_FullDirectModeLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := setupPostgresE2EEnv(t, nil)
	env.agent.Enqueue(happyBundleScript(
		"pkg/calc/sub.go", "package calc\n\nfunc Sub(a, b int) int { return a - b }\n",
		"pkg/calc/sub_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {\n\tif Sub(5, 2) != 3 { t.Fatal(\"bad\") }\n}\n",
	))

	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: PG E2E Sub", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	if err := env.svc.Emit(ctx, ingress.DomainEvent{
		Type:        ingress.EventIssueLabeled,
		Repo:        env.repo,
		IssueNumber: iss.Number,
		Label:       workflow.LabelReady,
	}); err != nil {
		t.Fatalf("Emit: %v", err)
	}

	task := waitForPGTaskStatus(t, env, env.repo.String(), iss.Number, workflow.StateReadyForReview)
	if task.PRNumber == nil || task.LastPushedSHA == nil || task.PendingPushSHA != nil {
		t.Fatalf("unexpected task publish state in postgres: %+v", task)
	}

	verifyPGDatabaseState(ctx, t, env, iss.Number, task)
}

func verifyPGDatabaseState(ctx context.Context, t *testing.T, env *pgE2EEnv, issueNum int64, task durable.Task) {
	t.Helper()
	runID, err := agentruntime.FormatCanonicalRunID(env.repo.String(), issueNum, int(task.ClaimEpoch), 1, config.LaneWriter, 1)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID: %v", err)
	}
	for _, stepName := range []string{
		durable.StepPrepareWorkspace,
		durable.StepLaunchAgent,
		durable.StepAwaitCompletion,
		durable.StepCollectBundleAndArchive,
	} {
		rec, err := env.stepStore.GetStep(ctx, runID.String(), stepName)
		if err != nil || rec.Status != durable.StepStatusCompleted {
			t.Fatalf("expected step %s completed in factory.run_steps, got %+v err=%v", stepName, rec, err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	var claimStatus string
	var claimErr error
	for time.Now().Before(deadline) {
		claimErr = env.factoryPool.QueryRow(ctx, `SELECT status FROM factory.task_claims WHERE repo=$1 AND issue_number=$2`, env.repo.String(), issueNum).Scan(&claimStatus)
		if claimErr == nil && claimStatus == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if claimErr != nil || claimStatus != "completed" {
		t.Fatalf("expected claim status completed, got %q err=%v", claimStatus, claimErr)
	}

	var slotCount int
	var slotErr error
	for time.Now().Before(deadline) {
		slotErr = env.opsPool.QueryRow(ctx, `SELECT COUNT(*) FROM ops.slot_leases`).Scan(&slotCount)
		if slotErr == nil && slotCount == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if slotErr != nil || slotCount != 0 {
		t.Fatalf("expected 0 remaining slot leases, got %d err=%v", slotCount, slotErr)
	}

	bSnap, err := env.budget.ReadBudgetMetrics(ctx)
	for time.Now().Before(deadline) && (err != nil || bSnap.StatusCounts["settled"] != 1 || bSnap.ActiveReservations != 0) {
		time.Sleep(20 * time.Millisecond)
		bSnap, err = env.budget.ReadBudgetMetrics(ctx)
	}
	if err != nil {
		t.Fatalf("ReadBudgetMetrics: %v", err)
	}
	if bSnap.StatusCounts["settled"] != 1 || bSnap.ActiveReservations != 0 {
		t.Fatalf("expected 1 settled budget ledger row and 0 active, got %+v", bSnap)
	}
}

func TestPostgresE2E_ReattachRecoveryAndClaimEpochCAS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Register a no-op River worker so RiverHost starts without auto-running the simulated crash job.
	env := setupPostgresE2EEnv(t, func(_ *factory.Service, workers *river.Workers) {
		river.AddWorker(workers, &noopEpisodeWorker{})
	})

	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Crash reattach", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	runID, err := agentruntime.FormatCanonicalRunID(env.repo.String(), iss.Number, 0, 1, config.LaneWriter, 1)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID: %v", err)
	}
	scopeID, _ := agentruntime.FormatSessionScope(env.repo.String(), iss.Number, 0, 1, config.LaneWriter)

	taskID := "task-reattach-e2e"
	claimID := "claim-reattach-e2e"
	branch := workflow.BuildBranchName(int(iss.Number), "feat", iss.Title)
	baseBranch := "main"
	runStr := runID.String()
	snap := workflow.SnapshotHash(iss.Title, iss.Body)

	if _, err := env.backend.ClaimAndEnqueue(ctx, durable.ClaimAndEnqueueRequest{
		Task: durable.Task{
			TaskID:            taskID,
			Repo:              env.repo.String(),
			IssueNumber:       iss.Number,
			Status:            workflow.StateWriting,
			PendingLane:       workflow.OriginLaneWriter,
			OriginLane:        workflow.OriginLaneWriter,
			ClaimEpoch:        0,
			BranchName:        &branch,
			BaseBranch:        &baseBranch,
			ActiveRunID:       &runStr,
			IssueSnapshotHash: &snap,
		},
		ClaimID:     claimID,
		OwningPaths: []string{"pkg/calc/**"},
		JobArgs: factory.EpisodeJobArgs{
			TaskID:       taskID,
			Repo:         env.repo.String(),
			IssueNumber:  iss.Number,
			ClaimID:      claimID,
			ClaimEpoch:   0,
			Lane:         workflow.OriginLaneWriter,
			Round:        1,
			SnapshotHash: snap,
		},
	}); err != nil {
		t.Fatalf("ClaimAndEnqueue: %v", err)
	}

	blockCh := seedCrashedRunCheckpoints(ctx, t, env, iss.Number, taskID, runStr, scopeID.String())

	// Unblock agent and recover via RunEpisode (must NOT call Submit a second time!).
	close(blockCh)
	if err := env.svc.RunEpisode(ctx, factory.EpisodeJobArgs{
		TaskID:       taskID,
		Repo:         env.repo.String(),
		IssueNumber:  iss.Number,
		ClaimID:      claimID,
		ClaimEpoch:   0,
		Lane:         workflow.OriginLaneWriter,
		Round:        1,
		SnapshotHash: snap,
	}); err != nil {
		t.Fatalf("recovered RunEpisode: %v", err)
	}

	if got := len(env.agent.SubmittedRequests()); got != 1 {
		t.Fatalf("expected exactly 1 Submit call after crash recovery (no duplicate container), got %d", got)
	}
	recoveredTask, err := env.backend.GetTask(ctx, taskID)
	if err != nil || recoveredTask.Status != workflow.StateReadyForReview || recoveredTask.PRNumber == nil {
		t.Fatalf("expected recovered task ready_for_review, got %+v err=%v", recoveredTask, err)
	}

	// Verify stale claim_epoch CAS is rejected cleanly.
	stFailed := workflow.StateFailed
	if _, err := env.backend.TransitionTaskCAS(ctx, taskID, 99, durable.TaskUpdate{Status: &stFailed}); !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch on stale epoch update, got %v", err)
	}
}

func seedCrashedRunCheckpoints(
	ctx context.Context,
	t *testing.T,
	env *pgE2EEnv,
	issueNum int64,
	taskID, runStr, scopeStr string,
) chan struct{} {
	t.Helper()
	// Provision workspace & submit initial agent run, then checkpoint prepareWorkspace + launchAgent (simulating SIGKILL before awaitCompletion).
	wsDir := filepath.Join(env.dataDir, "work", runStr)
	pristineDir := filepath.Join(env.dataDir, "pristine", runStr)
	outputDir := filepath.Join(env.dataDir, "output", runStr)
	sessionDir := filepath.Join(env.dataDir, "sessions", scopeStr)
	for _, d := range []string{outputDir, sessionDir} {
		_ = os.MkdirAll(d, 0o750)
	}
	mirrorDir := filepath.Join(env.dataDir, "mirrors", env.repo.Owner, env.repo.Name+".git")
	_ = agentruntime.EnsureBareMirror(ctx, mirrorDir, env.remoteDir, nil)
	baseOut := runTestGit(t, mirrorDir, "rev-parse", "refs/heads/main")
	baseSHA := trimNL(baseOut)
	_, _ = agentruntime.ProvisionWorkspace(ctx, agentruntime.ProvisionReq{MirrorDir: mirrorDir, TargetDir: wsDir, BaseSHA: baseSHA})
	_, _ = agentruntime.ProvisionWorkspace(ctx, agentruntime.ProvisionReq{MirrorDir: mirrorDir, TargetDir: pristineDir, BaseSHA: baseSHA})

	blockCh := make(chan struct{})
	script := happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n")
	script.BlockCh = blockCh
	env.agent.Enqueue(script)

	handle, err := env.agent.Submit(ctx, agentruntime.RunRequest{
		RunID:        runStr,
		SessionScope: scopeStr,
		RepoFullName: env.repo.String(),
		TaskID:       taskID,
		IssueNumber:  issueNum,
		ClaimEpoch:   0,
		Round:        1,
		Attempt:      1,
		Lane:         config.LaneWriter,
		Scope:        agentruntime.RunScopeWriter,
		Model:        "anthropic/claude-sonnet-4-6",
		WorkspaceDir: wsDir,
		OutputDir:    outputDir,
		SessionDir:   sessionDir,
		Prompt:       "test",
	})
	if err != nil {
		t.Fatalf("initial Submit: %v", err)
	}

	wsMetaJSON := fmt.Sprintf(`{"base_sha":%q,"pristine_dir":%q,"output_dir":%q,"prompt_hash":"abc123"}`, baseSHA, pristineDir, outputDir)
	if _, err := env.stepStore.CompleteStep(ctx, runStr, durable.StepPrepareWorkspace, durable.WorkspaceHandle{
		WorkDir:    wsDir,
		MirrorPath: mirrorDir,
		BaseSHA:    baseSHA,
		SessionDir: sessionDir,
		Metadata:   []byte(wsMetaJSON),
	}); err != nil {
		t.Fatalf("CompleteStep prepareWorkspace: %v", err)
	}
	if _, err := env.stepStore.CompleteStep(ctx, runStr, durable.StepLaunchAgent, durable.AgentLaunchHandle{
		ContainerID: handle.ContainerID,
		SessionID:   handle.SessionID,
		Endpoint:    handle.Endpoint,
	}); err != nil {
		t.Fatalf("CompleteStep launchAgent: %v", err)
	}
	return blockCh
}

func waitForPGTaskStatus(
	t *testing.T,
	env *pgE2EEnv,
	repo string,
	issueNum int64,
	want workflow.State,
) durable.Task {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		task, err := env.backend.GetTaskByIssue(context.Background(), repo, issueNum)
		if err == nil && task.Status == want {
			return task
		}
		time.Sleep(30 * time.Millisecond)
	}
	task, err := env.backend.GetTaskByIssue(context.Background(), repo, issueNum)
	rows, qErr := env.factoryPool.Query(context.Background(), `SELECT id, kind, queue, state::text, attempt, scheduled_at, now(), COALESCE(errors::text, '') FROM factory.river_job ORDER BY id`)
	if qErr != nil {
		t.Logf("query factory.river_job error: %v", qErr)
	} else {
		defer rows.Close()
		count := 0
		for rows.Next() {
			count++
			var id int64
			var kind, queue, state, errs string
			var attempt int
			var schedAt, dbNow time.Time
			if scanErr := rows.Scan(&id, &kind, &queue, &state, &attempt, &schedAt, &dbNow, &errs); scanErr == nil {
				t.Logf("river_job id=%d kind=%s queue=%s state=%s attempt=%d sched=%s now=%s errors=%s", id, kind, queue, state, attempt, schedAt, dbNow, errs)
			} else {
				t.Logf("scan river_job error: %v", scanErr)
			}
		}
		t.Logf("total factory.river_job rows: %d", count)
	}
	t.Fatalf("timed out waiting for postgres task %s#%d status=%s (last=%s, err=%v)", repo, issueNum, want, task.Status, err)
	return durable.Task{}
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

type noopEpisodeWorker struct {
	river.WorkerDefaults[factory.EpisodeJobArgs]
}

func (*noopEpisodeWorker) Work(context.Context, *river.Job[factory.EpisodeJobArgs]) error {
	return nil
}
