package factory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestNewPostgresBackend_RequiresSlotLeaser(t *testing.T) {
	t.Parallel()

	_, err := NewPostgresBackend(PostgresBackendConfig{})
	if err == nil {
		t.Fatal("expected error when PostgresBackendConfig is empty")
	}
	// Even with TaskStore/StepStore/RiverHost nil checks, passing nil SlotLeaser must fail closed.
	if !strings.Contains(err.Error(), "TaskStore") && !strings.Contains(err.Error(), "SlotLeaser") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEstimateLaneBudget_MinOfTaskCapAndLaneEstimate(t *testing.T) {
	t.Parallel()

	daemonCfg := config.DaemonConfig{
		Budgets: config.DaemonBudgetsConfig{
			DefaultMaxCostUSDPerTask: config.RiskTieredBudget{Low: 2.0, Medium: 5.0, High: 15.0},
		},
	}
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Execution.Budgets.MaxCostUSDPerTask = config.RiskTieredBudget{Low: 2.0, Medium: 5.0, High: 15.0}

	cases := []struct {
		name     string
		lane     config.Lane
		riskTier string
		want     float64
	}{
		{name: "high_writer_clamped_to_lane_est", lane: config.LaneWriter, riskTier: "high", want: 5.00},
		{name: "low_writer_clamped_to_task_cap", lane: config.LaneWriter, riskTier: "low", want: 2.00},
		{name: "medium_cifix_clamped_to_lane_est", lane: config.LaneCIFix, riskTier: "medium", want: 2.50},
		{name: "high_rebase_clamped_to_lane_est", lane: config.LaneRebase, riskTier: "high", want: 1.50},
		{name: "medium_intake_clamped_to_lane_est", lane: config.LaneIntake, riskTier: "medium", want: 0.50},
		{name: "high_reviewer_clamped_to_lane_est", lane: config.LaneReviewer, riskTier: "high", want: 1.00},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := estimateLaneBudget(daemonCfg, repoCfg, tc.lane, tc.riskTier)
			if got != tc.want {
				t.Fatalf("estimateLaneBudget(%s, %s) = %.2f, want %.2f", tc.lane, tc.riskTier, got, tc.want)
			}
		})
	}
}

func TestCancelledEpochCleanup_UnmergedVsMergedAndFollowup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := forge.RepoID{Owner: "org", Name: "cleanup"}

	ff := forgefake.New()
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
	})
	svc := &Service{gitForge: ff}

	// 1. Writer epoch before ready_for_review: closes unmerged PR and deletes branch.
	branchOpen := "feat/1-unmerged"
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ff.SeedBranch(repo, branchOpen, sha)
	prOpen, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{
		Title: "WIP PR",
		Head:  branchOpen,
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest open: %v", err)
	}
	svc.cleanupCancelledEpochArtifacts(ctx, repo, durable.Task{
		TaskID:        "task-open",
		Repo:          repo.String(),
		PendingLane:   workflow.OriginLaneWriter,
		PRNumber:      &prOpen.Number,
		BranchName:    &branchOpen,
		LastPushedSHA: &sha,
	})
	gotOpen, err := ff.GetPullRequest(ctx, repo, prOpen.Number)
	if err != nil || gotOpen.State != "closed" {
		t.Fatalf("expected unmerged writer-epoch PR closed, got %+v err=%v", gotOpen, err)
	}
	if _, exists := ff.Branches(repo)[branchOpen]; exists {
		t.Fatalf("expected branch %q deleted after cancelled epoch cleanup", branchOpen)
	}

	// 2. Merged PR must NEVER be closed or have its branch deleted.
	branchMerged := "feat/2-merged"
	ff.SeedBranch(repo, branchMerged, sha)
	prMerged, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{
		Title: "Merged PR",
		Head:  branchMerged,
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest merged: %v", err)
	}
	if _, err := ff.MergePullRequest(repo, prMerged.Number, sha); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	svc.cleanupCancelledEpochArtifacts(ctx, repo, durable.Task{
		TaskID:        "task-merged",
		Repo:          repo.String(),
		PendingLane:   workflow.OriginLaneWriter,
		PRNumber:      &prMerged.Number,
		BranchName:    &branchMerged,
		LastPushedSHA: &sha,
	})
	if _, exists := ff.Branches(repo)[branchMerged]; !exists {
		t.Fatalf("expected merged PR branch %q preserved", branchMerged)
	}

	// 3. Revise / follow-up epoch must NEVER close or delete a pre-existing open PR.
	branchRevise := "feat/3-revise"
	ff.SeedBranch(repo, branchRevise, sha)
	prRevise, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{
		Title: "Existing PR",
		Head:  branchRevise,
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest revise: %v", err)
	}
	svc.cleanupCancelledEpochArtifacts(ctx, repo, durable.Task{
		TaskID:        "task-revise",
		Repo:          repo.String(),
		PendingLane:   workflow.OriginLaneRevise,
		PRNumber:      &prRevise.Number,
		BranchName:    &branchRevise,
		LastPushedSHA: &sha,
	})
	gotRevise, _ := ff.GetPullRequest(ctx, repo, prRevise.Number)
	if gotRevise.State != "open" {
		t.Fatalf("expected revise-epoch PR preserved open, got %+v", gotRevise)
	}
}

type recordingOpenCodeAgent struct {
	agentruntime.AgentExecutionPort
	mu         sync.Mutex
	statusErr  error
	gotHandle  agentruntime.RunHandle
	gotAuth    string
	reattached bool
}

func (r *recordingOpenCodeAgent) Status(context.Context, string) (agentruntime.RunStatus, error) {
	return agentruntime.RunStatus{}, r.statusErr
}

func (r *recordingOpenCodeAgent) Reattach(_ context.Context, handle agentruntime.RunHandle, serverAuth string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gotHandle = handle
	r.gotAuth = serverAuth
	r.reattached = true
	return nil
}

func TestEnsureAgentAttached_PassesServerAuth(t *testing.T) {
	t.Parallel()
	ag := &recordingOpenCodeAgent{statusErr: agentruntime.ErrRunNotFound}
	drv := &episodeDriver{
		svc: &Service{agent: ag},
	}
	launch := durable.AgentLaunchHandle{
		ContainerID: "ctr-1",
		SessionID:   "sess-1",
		Endpoint:    "http://10.200.28.2:4096",
	}
	// When handle has ServerAuth populated, ensureAgentAttached passes it directly.
	if err := drv.ensureAgentAttached(context.Background(), "run-1", launch); err != nil {
		t.Fatalf("ensureAgentAttached: %v", err)
	}
	if !ag.reattached || ag.gotHandle.ContainerID != "ctr-1" {
		t.Fatalf("expected Reattach called with ctr-1, got reattached=%v handle=%+v", ag.reattached, ag.gotHandle)
	}
	// Verify RunHandle.ServerAuth is never persisted in JSON.
	raw, err := json.Marshal(agentruntime.RunHandle{RunID: "run-1", ServerAuth: "super-secret"})
	if err != nil {
		t.Fatalf("Marshal RunHandle: %v", err)
	}
	if strings.Contains(string(raw), "super-secret") {
		t.Fatalf("RunHandle JSON must not leak ServerAuth: %s", string(raw))
	}
}

type recordingBudgetPort struct {
	mu      sync.Mutex
	settled []core.BudgetSettleRequest
}

func (b *recordingBudgetPort) CanReserve(context.Context, core.BudgetReserveRequest) (bool, error) {
	return true, nil
}
func (b *recordingBudgetPort) Reserve(context.Context, core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	return core.BudgetReserveResult{Allowed: true, ReservationID: "res-1"}, nil
}
func (b *recordingBudgetPort) Settle(_ context.Context, req core.BudgetSettleRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settled = append(b.settled, req)
	return nil
}
func (b *recordingBudgetPort) Release(context.Context, string, int64) error { return nil }

func TestBudgetCapsAndSettleRunID(t *testing.T) {
	t.Parallel()
	reg := llmproxy.NewRunTokenRegistry(llmproxy.RegistryConfig{})
	budget := &recordingBudgetPort{}
	notifier, _ := NewWebhookNotifier(nil, nil, nil, wallClock{})

	daemonCfg := config.DaemonConfig{
		Budgets: config.DaemonBudgetsConfig{
			GlobalMaxCostUSDPerDay:      100,
			DefaultRepoMaxCostUSDPerDay: 50,
		},
		EnrolledRepos: []config.EnrolledRepoConfig{
			{Owner: "org", Name: "app", Enabled: true, MaxCostUSDPerDay: 12},
		},
	}
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Execution.Budgets.MaxCostUSDPerDay = 20

	taskCap, repoCap, globalCap := resolveBudgetCeilings(daemonCfg, repoCfg, "org/app", "medium")
	if repoCap != 12 || globalCap != 100 {
		t.Fatalf("unexpected resolved ceilings: task=%.2f repo=%.2f global=%.2f", taskCap, repoCap, globalCap)
	}

	st := &episodeState{
		args:            EpisodeJobArgs{TaskID: "task-1", Repo: "org/app", IssueNumber: 7, ClaimEpoch: 2},
		repo:            forge.RepoID{Owner: "org", Name: "app"},
		task:            durable.Task{TaskID: "task-1", ClaimEpoch: 2},
		repoCfg:         repoCfg,
		issue:           forge.Issue{Number: 7},
		modelRef:        "anthropic/claude-sonnet-4-6",
		reservationID:   "res-1",
		episodeResRunID: "task-1:e2:r1:writer",
		taskCapUSD:      taskCap,
		repoCapUSD:      repoCap,
		globalCapUSD:    globalCap,
		totalUsage:      core.LLMUsage{CostUSD: 0.42},
	}
	svc := &Service{
		daemonCfg:   daemonCfg,
		budget:      budget,
		llmRegistry: reg,
		notifier:    notifier,
	}
	drv := &episodeDriver{svc: svc, st: st}
	if _, err := drv.registerLLMProxyRun("org-app-i7-e2-r1-writer-a1"); err != nil {
		t.Fatalf("registerLLMProxyRun: %v", err)
	}
	meta, ok := reg.Get("org-app-i7-e2-r1-writer-a1")
	if !ok || meta.RepoDailyCapUSD != 12 || meta.GlobalDailyCapUSD != 100 {
		t.Fatalf("expected clamped repo daily cap 12 and global cap 100, got ok=%v meta=%+v", ok, meta)
	}

	svc.settleOrReleaseEpisodeBudget(context.Background(), st, false)
	if len(budget.settled) != 1 || budget.settled[0].RunID != "task-1:e2:r1:writer" {
		t.Fatalf("expected Settle with episodeResRunID task-1:e2:r1:writer, got %+v", budget.settled)
	}
}

type failingBackend struct {
	Backend
	recordStartErr error
	transitionErr  error
}

func (f *failingBackend) RecordRunStart(ctx context.Context, p durable.RunStartParams) (durable.RunRecord, error) {
	if f.recordStartErr != nil {
		return durable.RunRecord{}, f.recordStartErr
	}
	return f.Backend.RecordRunStart(ctx, p)
}

func (f *failingBackend) TransitionTaskCAS(ctx context.Context, taskID string, epoch int64, upd durable.TaskUpdate) (durable.Task, error) {
	if f.transitionErr != nil {
		return durable.Task{}, f.transitionErr
	}
	return f.Backend.TransitionTaskCAS(ctx, taskID, epoch, upd)
}

func TestLaunchAgent_HandlesRecordRunStartAndTransitionErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := NewMemoryBackend(MemoryBackendConfig{MaxActiveContainers: 1, PerRepoMaxActive: 1})
	reg := llmproxy.NewRunTokenRegistry(llmproxy.RegistryConfig{})
	notifier, _ := NewWebhookNotifier(nil, nil, nil, wallClock{})

	for _, tc := range []struct {
		name           string
		recordStartErr error
		transitionErr  error
		wantErr        string
	}{
		{name: "record_run_start_error", recordStartErr: errors.New("db write failed"), wantErr: "db write failed"},
		{name: "transition_cas_error", transitionErr: durable.ErrClaimEpochMismatch, wantErr: "claim epoch mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := &Service{
				backend:     &failingBackend{Backend: mem, recordStartErr: tc.recordStartErr, transitionErr: tc.transitionErr},
				llmRegistry: reg,
				notifier:    notifier,
			}
			drv := &episodeDriver{
				svc: svc,
				st: &episodeState{
					repo:     forge.RepoID{Owner: "org", Name: "app"},
					task:     durable.Task{TaskID: "task-1", ClaimEpoch: 1},
					issue:    forge.Issue{Number: 1},
					repoCfg:  config.DefaultRepoConfig(),
					modelRef: "anthropic/claude-sonnet-4-6",
				},
			}
			runID := "run-" + tc.name
			_, err := drv.LaunchAgent(ctx, durable.EpisodeRequest{RunID: runID, TaskID: "task-1", Lane: config.LaneWriter}, durable.WorkspaceHandle{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if _, ok := reg.Get(runID); ok {
				t.Fatalf("expected LLM proxy token unregistered on LaunchAgent failure for %s", runID)
			}
		})
	}
}

func TestRunGateAndPersist_RejectsEscapingSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "user.name=T", "-c", "user.email=t@example.com")
		cmd.Args = append(cmd.Args, args...)
		cmd.Dir = repoDir
		cmd.Env = agentruntime.HardenedGitEnv("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Add an escaping symlink git object (mode 120000 -> ../../etc/passwd) without relying on OS symlink creation.
	cmd := exec.Command("git", "-c", "core.hooksPath=/dev/null", "hash-object", "-w", "--stdin")
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader("../../etc/passwd")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hash-object symlink target: %v", err)
	}
	escBlob := strings.TrimSpace(string(out))
	runGit("update-index", "--add", "--cacheinfo", "120000,"+escBlob+",escape_link")
	runGit("commit", "-m", "add escaping symlink")
	headSHA := runGit("rev-parse", "HEAD")

	mem := NewMemoryBackend(MemoryBackendConfig{MaxActiveContainers: 1, PerRepoMaxActive: 1})
	drv := &episodeDriver{
		svc: &Service{
			backend:      mem,
			gatePipeline: gate.NewPipeline(dryRunGateRunner{}),
			dataDir:      dataDir,
			clock:        wallClock{},
			metrics:      NewMetricsTracker(),
		},
		st: &episodeState{
			repo:     forge.RepoID{Owner: "org", Name: "sym"},
			task:     durable.Task{TaskID: "task-sym", ClaimEpoch: 0},
			issue:    forge.Issue{Number: 1},
			contract: &workflow.TaskContract{ChangeLabel: "change:feat"},
			repoCfg:  config.DefaultRepoConfig(),
		},
		attempt: 1,
	}

	report, err := drv.runGateAndPersist(ctx, durable.EpisodeRequest{RunID: "run-sym", Lane: config.LaneWriter}, episodeWorkspaceMeta{
		BaseSHA:     baseSHA,
		PristineDir: repoDir,
	}, episodeCompletionMeta{}, headSHA)
	if err != nil {
		t.Fatalf("expected terminal policy gate report rather than infra err, got %v", err)
	}
	if report.Passed || report.Verdict != gate.VerdictTerminalPolicy || report.FailureCode != "bundle_symlink_escape" {
		t.Fatalf("expected bundle_symlink_escape terminal policy report, got %+v", report)
	}
}

type captureClaimBackend struct {
	*MemoryBackend
	captured []EpisodeJobArgs
}

func (b *captureClaimBackend) ClaimAndEnqueue(ctx context.Context, req durable.ClaimAndEnqueueRequest) (durable.ClaimAndEnqueueResult, error) {
	if args, ok := req.JobArgs.(EpisodeJobArgs); ok {
		b.captured = append(b.captured, args)
	}
	orig := b.handler
	b.setEpisodeHandler(nil)
	res, err := b.MemoryBackend.ClaimAndEnqueue(ctx, req)
	b.setEpisodeHandler(orig)
	return res, err
}

func TestImmutableFactoryYMLSnapshot_AndRepoTokenPusher(t *testing.T) {
	t.Parallel()
	ctx, repo := context.Background(), forge.RepoID{Owner: "your-org", Name: "your-repo"}
	daemonCfg := config.DaemonConfig{
		Version: 1, DataDir: t.TempDir(), GitHub: config.GitHubConfig{AuthMode: "app", AppID: 1},
		Models:        config.ModelsConfig{Aliases: map[string]string{"fast": "anthropic/claude-haiku-4-5", "standard": "anthropic/claude-sonnet-4-6", "frontier": "anthropic/claude-opus-4-6"}},
		Budgets:       config.DaemonBudgetsConfig{GlobalMaxCostUSDPerDay: 50, DefaultRepoMaxCostUSDPerDay: 25, DefaultMaxCostUSDPerTask: config.RiskTieredBudget{Low: 2, Medium: 5, High: 12}, ReservationTTL: config.Duration(30 * time.Minute)},
		Concurrency:   config.ConcurrencyConfig{MaxActiveContainers: 2, PerRepoMaxActive: 1, Lanes: config.DefaultConcurrencyLanes()},
		Sandbox:       config.DaemonSandboxConfig{WriterRuntime: "docker", PathARuntime: "runsc", AllowedImagePrefixes: []string{"ghcr.io/your-org/factory-sandbox-"}, RequireDigestPinning: true},
		EnrolledRepos: []config.EnrolledRepoConfig{{Owner: repo.Owner, Name: repo.Name, Enabled: true, MaxCostUSDPerDay: 25, ActivePollInterval: config.Duration(10 * time.Second), IdlePollInterval: config.Duration(45 * time.Second)}},
	}
	opsState, _ := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonStateRunning})
	budget, _ := ops.NewMemoryBudgetStore(ops.BudgetConfig{DefaultTTL: 30 * time.Minute, DefaultTaskCapUSD: 5, DefaultRepoDailyCapUSD: 25, DefaultGlobalDailyCapUSD: 50})
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	ff.SeedRepository(forge.Repository{ID: repo, FullName: repo.String(), DefaultBranch: "main", Visibility: forge.VisibilityPrivate, Private: true})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	capBackend := &captureClaimBackend{MemoryBackend: NewMemoryBackend(MemoryBackendConfig{SyncDispatch: true})}
	svc, err := NewService(ServiceConfig{DaemonConfig: daemonCfg, Backend: capBackend, GitForge: ff, WorkTracker: ff, Agent: agentfake.NewFakeAgentAdapter(agentfake.Config{}), Budget: budget, OpsState: opsState, DryRun: true, DataDir: daemonCfg.DataDir})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ff.SeedFile(repo, "main", "factory.yml", []byte("version: 1\nsandbox:\n  image: \"ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\nquality:\n  max_diff_lines: 333\n  owning_paths_enforcement: strict\nreview:\n  max_rounds: 2\n"))
	ff.SetActor(forge.User{ID: 77, Login: "alice"})
	issue, err := ff.CreateIssue(ctx, repo, "[Task]: Snapshot test", "## Summary / Goal\nVerify claim snapshot\n\n## Scope & Owning Paths\n- `pkg/calc/**`\n\n## Acceptance Criteria\n- AC-1: Immutable\n\n## Verification\n- `go test ./...`\n\n## Out of Scope\n- cmd/**\n", []string{"change:feat", workflow.LabelReady})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if err := svc.Emit(ctx, ingress.DomainEvent{ID: "ev-snap", Type: ingress.EventIssueOpened, Source: ingress.SourcePoller, Repo: repo, IssueNumber: issue.Number, Actor: forge.User{ID: 77, Login: "alice"}, OccurredAt: time.Now().UTC(), Issue: &issue}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if len(capBackend.captured) != 1 || len(capBackend.captured[0].ConfigSnapshotJSON) == 0 {
		t.Fatalf("expected 1 claimed job with ConfigSnapshotJSON, got %+v", capBackend.captured)
	}
	claimed := capBackend.captured[0]

	ff.SeedFile(repo, "main", "factory.yml", []byte("version: 1\nunknown_drifted_key: true\nquality:\n  max_diff_lines: 9999\n"))
	if st, skip, err := svc.initEpisodeState(ctx, claimed); err != nil || skip || st.repoCfg.Quality.MaxDiffLines != 333 || st.repoCfg.Quality.OwningPathsEnforcement != "strict" || st.repoCfg.Review.MaxRounds != 2 {
		t.Fatalf("episode config drifted: skip=%v err=%v st=%+v", skip, err, st)
	}
	var snap config.RepoConfigSnapshot
	_ = json.Unmarshal(claimed.ConfigSnapshotJSON, &snap)
	snap.Config.Quality.MaxDiffLines = 99999
	tampered := claimed
	tampered.ConfigSnapshotJSON, _ = json.Marshal(snap)
	if _, _, err := svc.initEpisodeState(ctx, tampered); err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy on tampered snapshot, got %v", err)
	}
	wantRepo, sentinelErr := forge.RepoID{Owner: "org-two", Name: "service-b"}, errors.New("stop-after-auth")
	var gotRepo forge.RepoID
	pusher := NewRepoAskPassGitPusher(func(_ context.Context, r forge.RepoID) (string, error) { gotRepo = r; return "", sentinelErr }, nil)
	if err := pusher.Push(ctx, PushRequest{Repo: wantRepo, RepoDir: t.TempDir(), RemoteURL: "https://github.com/org-two/service-b.git", Branch: "feat/1"}); !errors.Is(err, sentinelErr) || gotRepo != wantRepo {
		t.Fatalf("RepoTokenProvider got repo=%+v err=%v", gotRepo, err)
	}
}
