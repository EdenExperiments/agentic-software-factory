package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type smokeSentinelJobArgs struct{}

func (smokeSentinelJobArgs) Kind() string { return "smoke_unregistered_sentinel_kind" }

type smokeSentinelWorker struct {
	river.WorkerDefaults[smokeSentinelJobArgs]
}

func (*smokeSentinelWorker) Work(context.Context, *river.Job[smokeSentinelJobArgs]) error {
	return nil
}

func newSmokeRiverDeps(t *testing.T, cfg config.DaemonConfig, dirs dataDirs) (*durable.SlotLeaseManager, *agentruntime.DockerRunner, *cache.GoCacheManager) {
	t.Helper()
	pool := newLazyTestPool(t)
	slotLeaser, err := durable.NewSlotLeaseManager(pool, durable.SlotLeaseConfig{
		DaemonBootID:        "boot-smoke-1",
		MaxActiveContainers: cfg.Concurrency.MaxActiveContainers,
		PerRepoMaxActive:    cfg.Concurrency.PerRepoMaxActive,
	})
	if err != nil {
		t.Fatalf("NewSlotLeaseManager: %v", err)
	}
	dockerRunner, err := agentruntime.NewDockerRunner(&fakeDockerCmdRunner{}, agentruntime.DockerRunnerConfig{
		TempRootDir: dirs.root,
	})
	if err != nil {
		t.Fatalf("NewDockerRunner: %v", err)
	}
	cacheMgr, err := cache.NewGoCacheManager(cache.ManagerConfig{RootDir: dirs.cache})
	if err != nil {
		t.Fatalf("NewGoCacheManager: %v", err)
	}
	return slotLeaser, dockerRunner, cacheMgr
}

func assertAllSixFactoryWorkersRegistered(t *testing.T, workers *river.Workers) {
	t.Helper()
	assertFactoryRiverWorkersRegistered(t, workers)
	if err := river.AddWorkerSafely(workers, &sweeps.OrphanContainerReapWorker{}); err == nil {
		t.Fatal("expected factory_sweep_orphan_containers worker to already be registered before NewRiverHost")
	}
	// Anti-tautology check: an unrelated sentinel worker kind must register cleanly.
	if err := river.AddWorkerSafely(workers, &smokeSentinelWorker{}); err != nil {
		t.Fatalf("expected unregistered sentinel worker to register cleanly, got: %v", err)
	}
}

func TestWiringSmoke_PrepareFactoryRiverWorkersAndLateEpisodeDelegation(t *testing.T) {
	t.Parallel()

	cfg := testDaemonConfig(t)
	dirs, err := prepareLiveDataDirs(cfg.DataDir)
	if err != nil {
		t.Fatalf("prepareLiveDataDirs: %v", err)
	}
	pool := newLazyTestPool(t)
	slotLeaser, dockerRunner, cacheMgr := newSmokeRiverDeps(t, cfg, dirs)
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	blockerWaker := &factoryBlockerWaker{}
	var backendHolder atomic.Pointer[factory.PostgresBackend]

	bundle, err := prepareFactoryRiverWorkers(factoryRiverWorkersInput{
		DaemonCfg:     cfg,
		Dirs:          dirs,
		Pools:         &livePools{factory: pool},
		SlotLeaser:    slotLeaser,
		CacheMgr:      cacheMgr,
		DockerRunner:  dockerRunner,
		GitForge:      ff,
		WorkTracker:   ff,
		BootID:        "boot-smoke-1",
		Getenv:        func(string) string { return "" },
		BlockerWaker:  blockerWaker,
		BackendHolder: &backendHolder,
	})
	if err != nil {
		t.Fatalf("prepareFactoryRiverWorkers: %v", err)
	}
	if len(bundle.periodicJobs) != 4 {
		t.Fatalf("periodicJobs = %d, want 4 (retention_gc + blocked + missed_merge + orphan_containers)", len(bundle.periodicJobs))
	}

	assertAllSixFactoryWorkersRegistered(t, bundle.workers)

	host, err := durable.NewRiverHost(pool, durable.RiverHostConfig{
		Schema:       durable.SchemaFactory,
		Concurrency:  cfg.Concurrency,
		Workers:      bundle.workers,
		PeriodicJobs: bundle.periodicJobs,
		Logger:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil || host == nil || host.Schema() != durable.SchemaFactory {
		t.Fatalf("durable.NewRiverHost: host=%v err=%v", host, err)
	}

	verifyLateEpisodeWorkerDelegation(t, cfg, bundle.episodeWorker)
}

func verifyLateEpisodeWorkerDelegation(t *testing.T, cfg config.DaemonConfig, worker *lateEpisodeWorker) {
	t.Helper()
	ctx := context.Background()

	var nilWorker *lateEpisodeWorker
	if err := nilWorker.Work(ctx, &river.Job[factory.EpisodeJobArgs]{}); err == nil {
		t.Fatal("expected nil lateEpisodeWorker to fail closed")
	}
	unboundJob := &river.Job[factory.EpisodeJobArgs]{
		Args: factory.EpisodeJobArgs{TaskID: "task-unbound", Repo: "your-org/your-repo", IssueNumber: 1, ClaimEpoch: 1},
	}
	if err := worker.Work(ctx, unboundJob); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("expected unbound lateEpisodeWorker to fail closed with not-initialized, got: %v", err)
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	opsState, budget, _, err := initDryRunOpsStores(cfg, logger, secretclassifier.New())
	if err != nil {
		t.Fatalf("initDryRunOpsStores: %v", err)
	}
	repo := forge.RepoID{Owner: "your-org", Name: "your-repo"}
	ff := initDryRunForge(cfg.EnrolledRepos)
	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{SyncDispatch: true})
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig: cfg,
		Backend:      backend,
		GitForge:     ff,
		WorkTracker:  ff,
		Agent:        agentfake.NewFakeAgentAdapter(agentfake.Config{}),
		Budget:       budget,
		OpsState:     opsState,
		DryRun:       true,
		DataDir:      cfg.DataDir,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService: %v", err)
	}

	// Seed a cancelling task so RunEpisode exercises finishCancelledEpisode -> StateCancelled.
	seeded, err := backend.UpsertTask(ctx, durable.Task{
		TaskID:      "task-cancel-smoke",
		Repo:        repo.String(),
		IssueNumber: 7,
		Status:      workflow.StateCancelling,
		OriginLane:  workflow.OriginLaneWriter,
		PendingLane: workflow.OriginLaneWriter,
		ClaimEpoch:  1,
	})
	if err != nil {
		t.Fatalf("UpsertTask: %v", err)
	}

	worker.SetService(svc)
	cancelJob := &river.Job[factory.EpisodeJobArgs]{
		Args: factory.EpisodeJobArgs{
			TaskID:      seeded.TaskID,
			Repo:        repo.String(),
			IssueNumber: 7,
			ClaimEpoch:  1,
		},
	}
	if err := worker.Work(ctx, cancelJob); err != nil {
		t.Fatalf("bound lateEpisodeWorker.Work on cancelling task: %v", err)
	}
	after, err := backend.GetTask(ctx, seeded.TaskID)
	if err != nil {
		t.Fatalf("GetTask after delegation: %v", err)
	}
	if after.Status != workflow.StateCancelled {
		t.Fatalf("task status after delegated RunEpisode = %q, want %q", after.Status, workflow.StateCancelled)
	}

	// Missing task triggers non-retryable error wrapped in river.JobCancel.
	missingErr := worker.Work(ctx, unboundJob)
	var jobCancelErr *rivertype.JobCancelError
	if !errors.As(missingErr, &jobCancelErr) {
		t.Fatalf("expected non-retryable RunEpisode error to wrap as JobCancelError, got: %v", missingErr)
	}
}

func initSmokeBareRepo(t *testing.T) string {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runSmokeGit(t, "", "init", "--bare", remoteDir)
	runSmokeGit(t, "", "init", seedDir)

	files := map[string]string{
		"go.mod":                "module example.com/smoke\n\ngo 1.24\n",
		"pkg/calc/calc.go":      "package calc\n\n// Add sums a and b.\nfunc Add(a, b int) int { return a + b }\n",
		"pkg/calc/calc_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n",
		"pkg/other/other.go":    "package other\n\n// Ping returns ok.\nfunc Ping() string { return \"ok\" }\n",
	}
	for rel, content := range files {
		dst := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runSmokeGit(t, seedDir, "add", "-A")
	runSmokeGit(t, seedDir, "commit", "-m", "chore: initial smoke repo")
	runSmokeGit(t, seedDir, "branch", "-M", "main")
	runSmokeGit(t, seedDir, "push", remoteDir, "main:refs/heads/main")
	return remoteDir
}

func runSmokeGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
		"-c", "user.name=Smoke Test",
		"-c", "user.email=smoke@example.com",
	)
	cmd.Args = append(cmd.Args, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = agentruntime.HardenedGitEnv(
		"GIT_AUTHOR_NAME=Smoke Test",
		"GIT_AUTHOR_EMAIL=smoke@example.com",
		"GIT_COMMITTER_NAME=Smoke Test",
		"GIT_COMMITTER_EMAIL=smoke@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func smokeIssueBody(owningPath, blockedBy string) string {
	b := "## Summary / Goal\nImplement smoke helper\n\n## Scope & Owning Paths\n- `" + owningPath + "`\n\n## Acceptance Criteria\n- AC-1: Passes unit test\n\n## Verification\n- `go test ./pkg/...`\n\n## Out of Scope\n- cmd/**\n"
	if blockedBy != "" {
		b += "\n## Blocked By\n- " + blockedBy + "\n"
	}
	return b
}

func smokeBundleRun(filePath, content, testPath, testContent string) agentfake.ScriptedRun {
	return agentfake.ScriptedRun{
		Events: []agentruntime.StreamEvent{
			{Type: agentruntime.StreamEventFileEdit, FilePath: filePath},
			{
				Type: agentruntime.StreamEventUsage,
				Usage: &agentruntime.UsageReport{
					Usage: core.LLMUsage{InputTokens: 200, OutputTokens: 50, CostUSD: 0.01},
				},
			},
		},
		Files: map[string]string{
			filePath: content,
			testPath: testContent,
		},
		CommitMessage: "feat: smoke helper",
		CreateBundle:  true,
		FinalState:    agentruntime.RunStateSucceeded,
	}
}

type smokeEnv struct {
	cfg     config.DaemonConfig
	repo    forge.RepoID
	ff      *forgefake.FakeForge
	agent   *agentfake.FakeAgentAdapter
	backend *factory.MemoryBackend
	ops     *ops.MemoryOpsStateStore
	svc     *factory.Service
	logger  *slog.Logger
	logBuf  *bytes.Buffer
}

type smokeGateRunner struct{}

func (smokeGateRunner) Run(_ context.Context, spec gate.GateCommandSpec) (gate.GateCommandResult, error) {
	if spec.StepName == "red_to_green_run" {
		return gate.GateCommandResult{ExitCode: 1, Stderr: "fails on base"}, nil
	}
	return gate.GateCommandResult{ExitCode: 0}, nil
}

func newSmokeEndToEndEnv(t *testing.T) *smokeEnv {
	t.Helper()
	cfg := testDaemonConfig(t)
	cfg.Models.Aliases["fast"] = "anthropic/claude-sonnet-4-6"
	cfg.Models.Aliases["frontier"] = "anthropic/claude-sonnet-4-6"
	repo := forge.RepoID{Owner: "your-org", Name: "your-repo"}
	remoteDir := initSmokeBareRepo(t)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	opsState, budget, _, err := initDryRunOpsStores(cfg, logger, secretclassifier.New())
	if err != nil {
		t.Fatalf("initDryRunOpsStores: %v", err)
	}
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
	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{
		MaxActiveContainers: 2,
		PerRepoMaxActive:    2,
		SyncDispatch:        true,
	})
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Sandbox.Image = "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig:      cfg,
		DefaultRepoConfig: repoCfg,
		Backend:           backend,
		GitForge:          ff,
		WorkTracker:       ff,
		Agent:             ag,
		Budget:            budget,
		OpsState:          opsState,
		GateRunner:        smokeGateRunner{},
		DryRun:            true,
		DataDir:           cfg.DataDir,
		Logger:            logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService: %v", err)
	}
	return &smokeEnv{
		cfg:     cfg,
		repo:    repo,
		ff:      ff,
		agent:   ag,
		backend: backend,
		ops:     opsState,
		svc:     svc,
		logger:  logger,
		logBuf:  &logBuf,
	}
}

func TestWiringSmoke_IngressPollerSweepsAndCommitSignerEndToEnd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	env := newSmokeEndToEndEnv(t)

	// Phase 1: buildIngressPoller -> PollRepoOnce dispatches blocked issue, then wakes on parent close.
	prNum := verifyIngressPollerDispatchAndWakeup(ctx, t, env)

	// Phase 2: buildCommitSigner + buildSweepsSuite + buildTaskSweepers reconcile missed merge & wake downstream task.
	verifySweepsAndCommitSignerWakeup(ctx, t, env, prNum)
}

func verifyIngressPollerDispatchAndWakeup(ctx context.Context, t *testing.T, env *smokeEnv) int64 {
	t.Helper()
	poller, err := buildIngressPoller(env.cfg, env.ff, &liveOpsDeps{}, env.svc, env.logger)
	if err != nil {
		t.Fatalf("buildIngressPoller: %v", err)
	}

	env.ff.SetActor(forge.User{ID: 77, Login: "alice"})
	parent, err := env.ff.CreateIssue(ctx, env.repo, "[Task]: Parent blocker", "Parent body", nil)
	if err != nil {
		t.Fatalf("CreateIssue(parent): %v", err)
	}
	child, err := env.ff.CreateIssue(ctx, env.repo, "[Task]: Add Sub helper", smokeIssueBody("pkg/calc/**", "#1"), []string{"change:feat", workflow.LabelReady})
	if err != nil {
		t.Fatalf("CreateIssue(child): %v", err)
	}
	env.ff.SetActor(forge.User{ID: 42001, Login: "factory-bot[bot]", Type: "Bot"})
	env.ff.SeedBlockedBy(
		forge.BlockerRef{Repo: env.repo, IssueNumber: child.Number},
		forge.BlockerRef{Repo: env.repo, IssueNumber: parent.Number},
	)

	if _, err := poller.PollRepoOnce(ctx, env.repo); err != nil {
		t.Fatalf("PollRepoOnce (blocked phase): %v", err)
	}
	blockedTask, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), child.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue(child) after first poll: %v", err)
	}
	if blockedTask.Status != workflow.StateBlocked {
		t.Fatalf("child task status after first poll = %q, want %q", blockedTask.Status, workflow.StateBlocked)
	}

	env.agent.Enqueue(smokeBundleRun(
		"pkg/calc/calc.go",
		"package calc\n\n// Add sums a and b.\nfunc Add(a, b int) int { return a + b }\n\n// Sub subtracts b from a.\nfunc Sub(a, b int) int { return a - b }\n",
		"pkg/calc/calc_test.go",
		"package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\nfunc TestSub(t *testing.T) { if Sub(5, 2) != 3 { t.Fatal(\"bad\") } }\n",
	))

	// Close parent issue with a bumped timestamp so conditional poll sees the state transition.
	closedParent := parent
	closedParent.State = "closed"
	closedParent.UpdatedAt = parent.UpdatedAt.Add(5 * time.Second)
	env.ff.SeedIssue(env.repo, closedParent)

	if _, err := poller.PollRepoOnce(ctx, env.repo); err != nil {
		t.Fatalf("PollRepoOnce (wake-up phase): %v", err)
	}
	wokenTask, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), child.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue(child) after parent close poll: %v", err)
	}
	if wokenTask.Status != workflow.StateReadyForReview || wokenTask.PRNumber == nil || *wokenTask.PRNumber <= 0 {
		cmts, _ := env.ff.ListIssueComments(ctx, env.repo, child.Number)
		t.Fatalf("expected woken child task in ready_for_review with PR, got status=%q pr=%v comments=%+v logs=%s", wokenTask.Status, wokenTask.PRNumber, cmts, env.logBuf.String())
	}
	return *wokenTask.PRNumber
}

func verifySweepsAndCommitSignerWakeup(ctx context.Context, t *testing.T, env *smokeEnv, mergedPRNum int64) {
	t.Helper()
	sshKeyPath := filepath.Join(t.TempDir(), "signing_key.pub")
	if err := os.WriteFile(sshKeyPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISmokeSigningTestKey factory-bot@test\n"), 0o600); err != nil {
		t.Fatalf("write ssh signing pubkey: %v", err)
	}
	signingCfg := config.CommitSigningConfig{Enabled: true, Format: "ssh", KeyPath: sshKeyPath}
	signer, err := buildCommitSigner(signingCfg, nil)
	if err != nil {
		t.Fatalf("buildCommitSigner(ssh): %v", err)
	}
	if !signer.Enabled() || signer.Mode() != sweeps.SigningModeSSH || !slices.Contains(signer.GitConfigArgs(), "gpg.format=ssh") {
		t.Fatalf("unexpected SSH commit signer state: mode=%s enabled=%v args=%v", signer.Mode(), signer.Enabled(), signer.GitConfigArgs())
	}

	dirs, err := prepareLiveDataDirs(env.cfg.DataDir)
	if err != nil {
		t.Fatalf("prepareLiveDataDirs: %v", err)
	}
	slotLeaser, dockerRunner, _ := newSmokeRiverDeps(t, env.cfg, dirs)
	waker := &factoryBlockerWaker{}
	waker.SetService(env.svc)

	sweepIn := sweepsStackInput{
		BootID:        "boot-smoke-1",
		EnrolledRepos: []forge.RepoID{env.repo},
		Backend:       env.backend,
		SlotLeaser:    slotLeaser,
		DockerRunner:  dockerRunner,
		GitForge:      env.ff,
		WorkTracker:   env.ff,
		FactorySvc:    env.svc,
		BlockerWaker:  waker,
		CommitSigning: signingCfg,
	}
	suite, err := buildSweepsSuite(sweepIn)
	if err != nil {
		t.Fatalf("buildSweepsSuite: %v", err)
	}
	workers := river.NewWorkers()
	jobs, err := registerSweepsOnWorkers(suite, workers)
	if err != nil {
		t.Fatalf("registerSweepsOnWorkers: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("sweep periodic jobs = %d, want 3 (blocked + missed_merge + orphan_containers)", len(jobs))
	}

	// Create downstream issue #3 blocked on mergedPRNum and persist its blocked task.
	env.ff.SetActor(forge.User{ID: 77, Login: "alice"})
	downstream, err := env.ff.CreateIssue(ctx, env.repo, "[Task]: Downstream after PR merge", smokeIssueBody("pkg/other/**", "#"+jsonInt(mergedPRNum)), []string{"change:feat", workflow.LabelReady})
	if err != nil {
		t.Fatalf("CreateIssue(downstream): %v", err)
	}
	env.ff.SetActor(forge.User{ID: 42001, Login: "factory-bot[bot]", Type: "Bot"})
	if _, err := env.backend.UpsertTask(ctx, durable.Task{
		TaskID:          "task-downstream-blocked",
		Repo:            env.repo.String(),
		IssueNumber:     downstream.Number,
		Status:          workflow.StateBlocked,
		OriginLane:      workflow.OriginLaneWriter,
		PendingLane:     workflow.OriginLaneWriter,
		ClaimEpoch:      1,
		BlockedByIssues: []string{env.repo.String() + "#" + jsonInt(mergedPRNum)},
	}); err != nil {
		t.Fatalf("UpsertTask(downstream): %v", err)
	}

	env.agent.Enqueue(smokeBundleRun(
		"pkg/other/other.go",
		"package other\n\n// Ping returns pong.\nfunc Ping() string { return \"pong\" }\n",
		"pkg/other/other_test.go",
		"package other\n\nimport \"testing\"\n\nfunc TestPing(t *testing.T) { if Ping() != \"pong\" { t.Fatal(\"bad\") } }\n",
	))

	// Merge the PR directly on FakeForge (simulating a missed webhook) and run the wired MissedMergeSweeper.
	if _, err := env.ff.MergePullRequest(env.repo, mergedPRNum, "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	_, missedMerge, err := buildTaskSweepers(sweepIn)
	if err != nil {
		t.Fatalf("buildTaskSweepers: %v", err)
	}
	report, err := missedMerge.Run(ctx)
	if err != nil {
		t.Fatalf("MissedMergeSweeper.Run: %v", err)
	}
	if len(report.ReconciledTaskIDs) != 1 {
		t.Fatalf("expected 1 reconciled task from missed-merge sweep, got report=%+v", report)
	}

	completedParent, err := env.backend.GetTaskByPR(ctx, env.repo.String(), mergedPRNum)
	if err != nil || completedParent.Status != workflow.StateCompleted {
		t.Fatalf("expected merged PR task in completed state, got status=%q err=%v", completedParent.Status, err)
	}
	wokenDownstream, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), downstream.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue(downstream): %v", err)
	}
	if wokenDownstream.Status == workflow.StateBlocked {
		t.Fatalf("expected downstream blocked task to wake up after missed-merge sweep, still blocked: %+v", wokenDownstream)
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func doSmokeHTTP(h http.Handler, method, path, host, origin, auth string, body []byte) *httptest.ResponseRecorder {
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, r)
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWiringSmoke_OpsServerHostOriginAuthAndPauseStatus(t *testing.T) {
	t.Parallel()

	cfg := testDaemonConfig(t)
	cfg.Ops.ListenAddr = "127.0.0.1:8080"
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	classifier := secretclassifier.New()

	opsState, budget, auditLog, err := initDryRunOpsStores(cfg, logger, classifier)
	if err != nil {
		t.Fatalf("initDryRunOpsStores: %v", err)
	}
	ff := initDryRunForge(cfg.EnrolledRepos)
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig: cfg,
		Backend:      factory.NewMemoryBackend(factory.MemoryBackendConfig{}),
		GitForge:     ff,
		WorkTracker:  ff,
		Agent:        agentfake.NewFakeAgentAdapter(agentfake.Config{}),
		Budget:       budget,
		OpsState:     opsState,
		DryRun:       true,
		DataDir:      cfg.DataDir,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService: %v", err)
	}
	revStack, err := buildReviewServiceStack(reviewStackInput{
		DaemonCfg: cfg,
		Forge:     ff,
		Tracker:   ff,
		Budget:    budget,
		Redactor:  classifier,
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("buildReviewServiceStack: %v", err)
	}

	// Empty env token forces loopback ephemeral MutationToken() generation in ops.NewServer.
	opsSrv, err := buildOpsServer(cfg, func(string) string { return "" }, opsState, svc, auditLog, svc, revStack.svc, budget, logger)
	if err != nil {
		t.Fatalf("buildOpsServer: %v", err)
	}
	token := opsSrv.MutationToken()
	if token == "" {
		t.Fatal("expected non-empty ephemeral MutationToken from ops.NewServer")
	}

	h := opsSrv.Handler()

	// 1. Spoofed Host rejected with 403 even with valid Bearer token.
	if rec := doSmokeHTTP(h, http.MethodPost, "/api/ops/pause", "evil.example.com:8080", "", "Bearer "+token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("spoofed Host status = %d, want 403", rec.Code)
	}
	// 2. Cross-site Origin rejected with 403 even on loopback with valid Bearer token.
	if rec := doSmokeHTTP(h, http.MethodPost, "/api/ops/pause", "127.0.0.1:8080", "https://evil.example.com", "Bearer "+token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site Origin status = %d, want 403", rec.Code)
	}
	// 3. Unauthenticated loopback POST /api/ops/pause rejected with 401.
	if rec := doSmokeHTTP(h, http.MethodPost, "/api/ops/pause", "127.0.0.1:8080", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pause status = %d, want 401", rec.Code)
	}
	// 4. Authenticated loopback POST /api/ops/pause with MutationToken accepted with 200.
	pauseRec := doSmokeHTTP(h, http.MethodPost, "/api/ops/pause", "127.0.0.1:8080", "", "Bearer "+token, []byte(`{"actor":"smoke","reason":"verify pause"}`))
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("authenticated pause status = %d, want 200 (body=%s)", pauseRec.Code, pauseRec.Body.String())
	}
	// 5. Loopback GET /api/ops/status reflects paused state and wired metrics snapshots.
	statusRec := doSmokeHTTP(h, http.MethodGet, "/api/ops/status", "127.0.0.1:8080", "", "", nil)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /api/ops/status = %d, want 200 (body=%s)", statusRec.Code, statusRec.Body.String())
	}
	var status ops.StatusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
	if status.State != core.DaemonStatePaused {
		t.Fatalf("status.State = %q, want %q", status.State, core.DaemonStatePaused)
	}
	if status.Factory == nil || status.Review == nil || status.Budget == nil {
		t.Fatalf("expected wired Factory, Review, and Budget metrics in status response: %+v", status)
	}
}

func TestWiringSmoke_PerLaneAdapterRegistryAndCrossVendorRouting(t *testing.T) {
	t.Parallel()
	cfg := testDaemonConfig(t)
	dirs, _ := prepareLiveDataDirs(cfg.DataDir)
	_, dockerRunner, _ := newSmokeRiverDeps(t, cfg, dirs)
	img := "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	adapters, err := buildLiveAdapterRegistry(dockerRunner, nil, img)
	if err != nil {
		t.Fatalf("buildLiveAdapterRegistry: %v", err)
	}
	for _, want := range []struct {
		typ      config.AdapterType
		reattach bool
	}{{config.AdapterOpenCode, true}, {config.AdapterACP, false}, {config.AdapterClaudeCode, false}, {config.AdapterCodex, false}} {
		if a := adapters[want.typ]; a == nil || !a.Capabilities().SupportsStreaming || !a.Capabilities().SupportsROPolicy || a.Capabilities().SupportsReattach != want.reattach {
			t.Fatalf("adapter %q missing or bad capabilities", want.typ)
		}
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	opsState, budget, _, _ := initDryRunOpsStores(cfg, logger, secretclassifier.New())
	ff := initDryRunForge(cfg.EnrolledRepos)
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig: cfg, Backend: factory.NewMemoryBackend(factory.MemoryBackendConfig{}), GitForge: ff, WorkTracker: ff,
		Adapters: adapters, Budget: budget, OpsState: opsState, DockerRunner: dockerRunner, DataDir: dirs.root, Logger: logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService: %v", err)
	}
	rc := config.DefaultRepoConfig()
	wTO := rc.Execution.Lanes[config.LaneWriter].Timeout
	for lane, at := range map[config.Lane]config.AdapterType{config.LaneWriter: config.AdapterClaudeCode, config.LaneReviewer: config.AdapterCodex, config.LanePRReview: config.AdapterACP} {
		rc.Execution.Lanes[lane] = config.LaneExecutionConfig{Adapter: at, Model: "standard", Timeout: wTO}
		if typ, p, err := svc.ResolveAdapterForLane(rc, lane); err != nil || typ != at || p != adapters[at] {
			t.Fatalf("lane %s = (%q, %v, %v)", lane, typ, p, err)
		}
	}
	rc.Execution.Lanes[config.LaneRebase] = config.LaneExecutionConfig{Adapter: config.AdapterAntigravity, Model: "fast", Timeout: wTO}
	if _, _, err := svc.ResolveAdapterForLane(rc, config.LaneRebase); !errors.Is(err, agentruntime.ErrAdapterNotRegistered) {
		t.Fatalf("expected ErrAdapterNotRegistered, got %v", err)
	}
}
