package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/triage"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type reviewStack struct {
	svc       *reviewservice.Service
	riverHost *durable.RiverHost
	enqueuer  reviewservice.PathAEnqueuer
	storeMode string
}

type reviewStackInput struct {
	DaemonCfg               config.DaemonConfig
	ReviewPool              *pgxpool.Pool
	LLM                     core.LLMCompletionPort
	Forge                   forge.GitForgePort
	Tracker                 forge.WorkTrackerPort
	Budget                  core.BudgetPort
	Redactor                *secretclassifier.Classifier
	Logger                  *slog.Logger
	UseCommitStatusFallback bool
	FactoryBotLogins        []string
	PathAEnqueuer           reviewservice.PathAEnqueuer
}

// buildReviewServiceStack constructs the Tier-2 reviewservice (Postgres-backed
// review_role + review.river_* host and RiverPathAEnqueuer when ReviewPool is
// present, or in-memory store for dry-run / single-DB dev mode). cmd/factoryd
// is the sole composition root allowed to import both internal/factory and
// internal/reviewservice.
func buildReviewServiceStack(in reviewStackInput) (*reviewStack, error) {
	var (
		store     reviewservice.Store
		storeMode string
	)
	if in.ReviewPool != nil {
		pgStore, err := reviewservice.NewPostgresStore(in.ReviewPool)
		if err != nil {
			return nil, fmt.Errorf("init postgres review store: %w", err)
		}
		store = pgStore
		storeMode = "postgres"
	} else {
		store = reviewservice.NewMemoryStore()
		storeMode = "memory"
	}

	botLogins := in.FactoryBotLogins
	if len(botLogins) == 0 {
		botLogins = []string{"factory-bot[bot]"}
	}

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:                   store,
		LLM:                     in.LLM,
		Forge:                   in.Forge,
		Tracker:                 in.Tracker,
		Budget:                  in.Budget,
		Enqueuer:                in.PathAEnqueuer,
		Redactor:                in.Redactor,
		Logger:                  in.Logger,
		AllowPublicRepos:        in.DaemonCfg.GitHub.AllowPublicRepos,
		PathARuntime:            in.DaemonCfg.Sandbox.PathARuntime,
		UseCommitStatusFallback: in.UseCommitStatusFallback,
		FactoryBotLogins:        botLogins,
		MaxCostUSDPerDay:        in.DaemonCfg.Budgets.DefaultRepoMaxCostUSDPerDay,
		ReservationTTL:          in.DaemonCfg.Budgets.ReservationTTL.Std(),
	})
	if err != nil {
		return nil, fmt.Errorf("init review service: %w", err)
	}

	var (
		reviewHost *durable.RiverHost
		enqueuer   = in.PathAEnqueuer
	)
	if in.ReviewPool != nil {
		host, err := reviewservice.NewReviewRiverHost(in.ReviewPool, durable.RiverHostConfig{
			Schema:      durable.SchemaReview,
			Concurrency: in.DaemonCfg.Concurrency,
			Logger:      in.Logger,
		}, svc)
		if err != nil {
			return nil, fmt.Errorf("init review river host: %w", err)
		}
		reviewHost = host
		if enqueuer == nil {
			riverEnq, err := reviewservice.NewRiverPathAEnqueuer(host)
			if err != nil {
				return nil, fmt.Errorf("init river Path A enqueuer: %w", err)
			}
			enqueuer = riverEnq
			svc.SetEnqueuer(enqueuer)
		}
	}

	return &reviewStack{
		svc:       svc,
		riverHost: reviewHost,
		enqueuer:  enqueuer,
		storeMode: storeMode,
	}, nil
}

type fanOutEventSink struct {
	factorySink    ingress.EventSink
	factoryTracker ingress.TrackerStateReader
	reviewSink     ingress.EventSink
}

func buildIngressEventSink(factorySvc *factory.Service, extraReviewSinks ...ingress.EventSink) ingress.EventSink {
	var reviewSink ingress.EventSink
	for _, s := range extraReviewSinks {
		if s != nil {
			reviewSink = s
			break
		}
	}
	if reviewSink == nil {
		if factorySvc == nil {
			return nil
		}
		return factorySvc
	}
	if factorySvc == nil {
		return &fanOutEventSink{reviewSink: reviewSink}
	}
	return &fanOutEventSink{factorySink: factorySvc, factoryTracker: factorySvc, reviewSink: reviewSink}
}

func (f *fanOutEventSink) Emit(ctx context.Context, event ingress.DomainEvent) error {
	var err1, err2 error
	if f.factorySink != nil {
		err1 = f.factorySink.Emit(ctx, event)
	}
	if f.reviewSink != nil {
		if forward, fwdErr := f.shouldForwardToReview(ctx, event); fwdErr != nil {
			return errors.Join(err1, fwdErr)
		} else if forward {
			err2 = f.reviewSink.Emit(ctx, event)
		}
	}
	return errors.Join(err1, err2)
}

func (f *fanOutEventSink) shouldForwardToReview(ctx context.Context, event ingress.DomainEvent) (bool, error) {
	if event.Type == ingress.EventIssueCommentCreated || event.Type == ingress.EventIssueCommentEdited || event.Type == ingress.EventPullRequestReviewCommentAdded || event.Type == ingress.EventPullRequestReviewSubmitted {
		return true, nil
	}
	if event.Type != ingress.EventPullRequestOpened && event.Type != ingress.EventPullRequestSynchronize && event.Type != ingress.EventPullRequestLabeled {
		return false, nil
	}
	if f.factoryTracker != nil && event.PRNumber > 0 {
		tracked, err := f.factoryTracker.IsTrackedPR(ctx, event.Repo, event.PRNumber)
		if err != nil {
			return false, fmt.Errorf("check tracked PR %s#%d: %w", event.Repo.String(), event.PRNumber, err)
		}
		return !tracked, nil
	}
	return true, nil
}

// buildPrePushReviewer constructs the factory/review pre-push Path B coordinator
// wired purely through pkg/reviewengine.ReviewServicePort.
func buildPrePushReviewer(port reviewengine.ReviewServicePort) (*factoryreview.Coordinator, error) {
	if port == nil {
		return nil, nil
	}
	coord, err := factoryreview.NewCoordinator(factoryreview.CoordinatorConfig{
		Port: port,
	})
	if err != nil {
		return nil, fmt.Errorf("init pre-push reviewer: %w", err)
	}
	return coord, nil
}

// buildTriageGate constructs the optional $0.05 Pre-Write Ambiguity Triage Gate
// when an LLMCompletionPort is configured.
func buildTriageGate(llm core.LLMCompletionPort) (*triage.Gate, error) {
	if llm == nil {
		return nil, nil
	}
	g, err := triage.NewGate(llm, triage.Config{})
	if err != nil {
		return nil, fmt.Errorf("init pre-write triage gate: %w", err)
	}
	return g, nil
}

const defaultGPGKeyIDEnv = "FACTORYD_GPG_KEY_ID"

type sweepBackend interface {
	GetTask(ctx context.Context, taskID string) (durable.Task, error)
	ListTrackedTasksWithPR(ctx context.Context, repo string) ([]durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
	ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error)
	CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error)
}

type sweepsStackInput struct {
	BootID        string
	EnrolledRepos []forge.RepoID
	FactoryPool   *pgxpool.Pool
	Backend       sweepBackend
	SlotLeaser    *durable.SlotLeaseManager
	DockerRunner  *agentruntime.DockerRunner
	GitForge      forge.GitForgePort
	WorkTracker   forge.WorkTrackerPort
	FactorySvc    *factory.Service
	BlockerWaker  *factoryBlockerWaker
	TokenProvider func(ctx context.Context) (string, error)
	RepoToken     factory.RepoTokenProvider
	CommitSigning config.CommitSigningConfig
	Getenv        func(string) string
}

// buildSweepsSuite builds the Task 3.5a recovery sweep suite (blocked-dependency,
// missed-merge, orphan-container reaper, and $0 host auto-rebase) ready to
// register on the factory.river_* RiverHost.
func buildSweepsSuite(in sweepsStackInput) (*sweeps.Suite, error) {
	var cfg sweeps.SuiteConfig

	if in.Backend != nil && in.GitForge != nil {
		blocked, merged, err := buildTaskSweepers(in)
		if err != nil {
			return nil, err
		}
		cfg.Blocked = blocked
		cfg.MissedMerge = merged
	}

	reaper, err := buildOrphanReaper(in.BootID, in.SlotLeaser, in.DockerRunner)
	if err != nil {
		return nil, err
	}
	cfg.OrphanReaper = reaper

	if in.Backend != nil {
		cs, err := buildCommitSigner(in.CommitSigning, in.Getenv)
		if err != nil {
			return nil, fmt.Errorf("init commit signer: %w", err)
		}
		rebaseRunner := sweeps.NewLocalGitRebaseRunner(in.TokenProvider, cs)
		if in.RepoToken != nil {
			rebaseRunner = sweeps.NewRepoLocalGitRebaseRunner(in.RepoToken, in.TokenProvider, cs)
		}
		rebaser, rebErr := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
			Tasks:  in.Backend,
			Git:    rebaseRunner,
			Labels: &trackerLabelSyncer{tracker: in.WorkTracker},
		})
		if rebErr != nil {
			return nil, fmt.Errorf("init auto-rebaser: %w", rebErr)
		}
		cfg.AutoRebaser = rebaser
	}

	return sweeps.NewSuite(cfg)
}

func buildTaskSweepers(in sweepsStackInput) (*sweeps.BlockedTaskSweeper, *sweeps.MissedMergeSweeper, error) {
	taskAdapter := &sweepTaskAdapter{
		pool:    in.FactoryPool,
		backend: in.Backend,
		repos:   in.EnrolledRepos,
	}
	blocked, err := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{
		Tasks:    taskAdapter,
		Blockers: &forgeBlockerChecker{gitForge: in.GitForge, tracker: in.WorkTracker},
		Labels:   &trackerLabelSyncer{tracker: in.WorkTracker},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("init blocked task sweeper: %w", err)
	}

	waker := in.BlockerWaker
	if waker == nil {
		waker = &factoryBlockerWaker{}
	}
	if in.FactorySvc != nil {
		waker.SetService(in.FactorySvc)
	}
	merged, err := sweeps.NewMissedMergeSweeper(sweeps.MissedMergeSweepConfig{
		Tasks:        taskAdapter,
		PRChecker:    &forgePRStatusChecker{gitForge: in.GitForge},
		Claims:       in.Backend,
		BlockerWaker: waker,
		Labels:       &trackerLabelSyncer{tracker: in.WorkTracker},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("init missed merge sweeper: %w", err)
	}
	return blocked, merged, nil
}

func buildOrphanReaper(
	bootID string,
	slotLeaser *durable.SlotLeaseManager,
	dockerRunner *agentruntime.DockerRunner,
) (*sweeps.OrphanContainerReaper, error) {
	if slotLeaser == nil || dockerRunner == nil || strings.TrimSpace(bootID) == "" {
		return nil, nil
	}
	reaperAdapter, err := sweeps.NewDockerRunnerReaper(dockerRunner)
	if err != nil {
		return nil, fmt.Errorf("init docker runner reaper adapter: %w", err)
	}
	orphanReaper, err := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
		CurrentBootID: bootID,
		Leases:        slotLeaser,
		Containers:    reaperAdapter,
	})
	if err != nil {
		return nil, fmt.Errorf("init orphan container reaper: %w", err)
	}
	return orphanReaper, nil
}

func buildCommitSigner(cfg config.CommitSigningConfig, getenv func(string) string) (*sweeps.CommitSigner, error) {
	if !cfg.Enabled {
		return sweeps.NewCommitSigner(sweeps.SigningConfig{Mode: sweeps.SigningModeOff})
	}
	format := strings.ToLower(strings.TrimSpace(cfg.Format))
	switch format {
	case string(sweeps.SigningModeSSH):
		return sweeps.NewCommitSigner(sweeps.SigningConfig{
			Mode:    sweeps.SigningModeSSH,
			KeyPath: cfg.KeyPath,
		})
	case string(sweeps.SigningModeGPG):
		var gpgKeyID string
		if getenv != nil {
			gpgKeyID = strings.TrimSpace(getenv(defaultGPGKeyIDEnv))
		}
		keyPath := strings.TrimSpace(cfg.KeyPath)
		if gpgKeyID == "" && keyPath != "" && !strings.ContainsAny(keyPath, `/\`) {
			gpgKeyID = keyPath
			keyPath = ""
		}
		return sweeps.NewCommitSigner(sweeps.SigningConfig{
			Mode:     sweeps.SigningModeGPG,
			KeyPath:  keyPath,
			GPGKeyID: gpgKeyID,
		})
	default:
		return nil, fmt.Errorf("%w: unsupported commit_signing.format %q (expected ssh or gpg)", sweeps.ErrInvalidSigningConfig, cfg.Format)
	}
}

func registerSweepsOnWorkers(suite *sweeps.Suite, workers *river.Workers) ([]*river.PeriodicJob, error) {
	if suite == nil {
		return nil, nil
	}
	return suite.RegisterWorkers(workers)
}

// lateEpisodeWorker delegates River factory_episode jobs to a late-bound
// *factory.Service so the worker is registered in river.Workers BEFORE
// durable.NewRiverHost snapshots workersMap.
type lateEpisodeWorker struct {
	river.WorkerDefaults[factory.EpisodeJobArgs]
	svc atomic.Pointer[factory.Service]
}

func (w *lateEpisodeWorker) SetService(svc *factory.Service) {
	w.svc.Store(svc)
}

func (w *lateEpisodeWorker) Work(ctx context.Context, job *river.Job[factory.EpisodeJobArgs]) error {
	if w == nil {
		return errors.New("episode worker is nil")
	}
	svc := w.svc.Load()
	if svc == nil {
		return errors.New("episode worker service is not initialized")
	}
	err := svc.RunEpisode(ctx, job.Args)
	if err == nil {
		return nil
	}
	if workflow.ShouldRetryWithoutConsumingTier0(err) {
		return err
	}
	return river.JobCancel(err)
}

type factoryRiverWorkersInput struct {
	DaemonCfg     config.DaemonConfig
	Dirs          dataDirs
	Pools         *livePools
	SlotLeaser    *durable.SlotLeaseManager
	CacheMgr      *cache.GoCacheManager
	DockerRunner  *agentruntime.DockerRunner
	GitForge      forge.GitForgePort
	WorkTracker   forge.WorkTrackerPort
	TokenProvider func(ctx context.Context) (string, error)
	RepoToken     factory.RepoTokenProvider
	BootID        string
	Getenv        func(string) string
	BlockerWaker  *factoryBlockerWaker
	BackendHolder *atomic.Pointer[factory.PostgresBackend]
}

type factoryRiverWorkersBundle struct {
	workers       *river.Workers
	periodicJobs  []*river.PeriodicJob
	episodeWorker *lateEpisodeWorker
}

// prepareFactoryRiverWorkers registers retention GC, Task 3.5a recovery sweeps,
// and the late-bound factory_episode worker onto a fresh *river.Workers before
// durable.NewRiverHost snapshots worker metadata.
func prepareFactoryRiverWorkers(in factoryRiverWorkersInput) (*factoryRiverWorkersBundle, error) {
	workers := river.NewWorkers()
	gcJob, err := initAndRegisterRetentionGC(in.DaemonCfg, in.Dirs, in.Pools, in.CacheMgr, in.DockerRunner, workers)
	if err != nil {
		return nil, err
	}
	periodicJobs := []*river.PeriodicJob{gcJob}

	var factoryPool *pgxpool.Pool
	if in.Pools != nil {
		factoryPool = in.Pools.factory
	}
	sweepsSuite, err := buildSweepsSuite(sweepsStackInput{
		BootID:        in.BootID,
		EnrolledRepos: enabledEnrolledRepos(in.DaemonCfg.EnrolledRepos),
		FactoryPool:   factoryPool,
		Backend:       &lateBackendAdapter{holder: in.BackendHolder},
		SlotLeaser:    in.SlotLeaser,
		DockerRunner:  in.DockerRunner,
		GitForge:      in.GitForge,
		WorkTracker:   in.WorkTracker,
		BlockerWaker:  in.BlockerWaker,
		TokenProvider: in.TokenProvider,
		RepoToken:     in.RepoToken,
		CommitSigning: in.DaemonCfg.GitHub.CommitSigning,
		Getenv:        in.Getenv,
	})
	if err != nil {
		return nil, err
	}
	sweepJobs, err := registerSweepsOnWorkers(sweepsSuite, workers)
	if err != nil {
		return nil, fmt.Errorf("register sweeps workers: %w", err)
	}
	periodicJobs = append(periodicJobs, sweepJobs...)

	episodeWorker := &lateEpisodeWorker{}
	if err := river.AddWorkerSafely(workers, episodeWorker); err != nil {
		return nil, fmt.Errorf("register factory episode worker: %w", err)
	}

	return &factoryRiverWorkersBundle{
		workers:       workers,
		periodicJobs:  periodicJobs,
		episodeWorker: episodeWorker,
	}, nil
}

type lateBackendAdapter struct {
	holder *atomic.Pointer[factory.PostgresBackend]
}

func (l *lateBackendAdapter) backend() (factory.Backend, error) {
	if l == nil || l.holder == nil {
		return nil, fmt.Errorf("factory backend is not initialized")
	}
	b := l.holder.Load()
	if b == nil {
		return nil, fmt.Errorf("factory backend is not initialized")
	}
	return b, nil
}

func (l *lateBackendAdapter) GetTask(ctx context.Context, taskID string) (durable.Task, error) {
	b, err := l.backend()
	if err != nil {
		return durable.Task{}, err
	}
	return b.GetTask(ctx, taskID)
}

func (l *lateBackendAdapter) ListTrackedTasksWithPR(ctx context.Context, repo string) ([]durable.Task, error) {
	b, err := l.backend()
	if err != nil {
		return nil, err
	}
	return b.ListTrackedTasksWithPR(ctx, repo)
}

func (l *lateBackendAdapter) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	b, err := l.backend()
	if err != nil {
		return durable.Task{}, err
	}
	return b.TransitionTaskCAS(ctx, taskID, expectedEpoch, update)
}

func (l *lateBackendAdapter) ListActiveClaims(ctx context.Context, repo string) ([]durable.TaskClaim, error) {
	b, err := l.backend()
	if err != nil {
		return nil, err
	}
	return b.ListActiveClaims(ctx, repo)
}

func (l *lateBackendAdapter) CompleteClaimCAS(ctx context.Context, claimID string, expectedEpoch int64) (durable.TaskClaim, error) {
	b, err := l.backend()
	if err != nil {
		return durable.TaskClaim{}, err
	}
	return b.CompleteClaimCAS(ctx, claimID, expectedEpoch)
}

type sweepTaskAdapter struct {
	pool    *pgxpool.Pool
	backend sweepBackend
	repos   []forge.RepoID
}

func (a *sweepTaskAdapter) ListBlockedTasks(ctx context.Context) ([]durable.Task, error) {
	if a.pool == nil {
		return nil, nil
	}
	rows, err := a.pool.Query(ctx, `SELECT task_id FROM factory.tasks WHERE status = 'blocked' ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("query blocked tasks: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]durable.Task, 0, len(ids))
	for _, id := range ids {
		t, gErr := a.backend.GetTask(ctx, id)
		if gErr != nil {
			return nil, gErr
		}
		out = append(out, t)
	}
	return out, nil
}

func (a *sweepTaskAdapter) ListTasksWithOpenPR(ctx context.Context) ([]durable.Task, error) {
	var out []durable.Task
	for _, repo := range a.repos {
		tasks, err := a.backend.ListTrackedTasksWithPR(ctx, repo.String())
		if err != nil {
			return nil, err
		}
		out = append(out, tasks...)
	}
	return out, nil
}

func (a *sweepTaskAdapter) TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error) {
	return a.backend.TransitionTaskCAS(ctx, taskID, expectedEpoch, update)
}

type forgeBlockerChecker struct {
	gitForge forge.GitForgePort
	tracker  forge.WorkTrackerPort
}

func (c *forgeBlockerChecker) IsBlockerResolved(ctx context.Context, blockerRef string) (bool, error) {
	repoStr, numStr, ok := strings.Cut(strings.TrimSpace(blockerRef), "#")
	if !ok {
		return false, fmt.Errorf("invalid blocker ref %q", blockerRef)
	}
	repo, err := forge.ParseRepoID(repoStr)
	if err != nil {
		return false, err
	}
	num, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || num <= 0 {
		return false, fmt.Errorf("invalid blocker number in %q", blockerRef)
	}
	if c.tracker != nil {
		issue, iErr := c.tracker.GetIssue(ctx, repo, num)
		if iErr == nil {
			return strings.EqualFold(issue.State, "closed"), nil
		}
	}
	pr, prErr := c.gitForge.GetPullRequest(ctx, repo, num)
	if prErr != nil {
		return false, prErr
	}
	return pr.Merged || strings.EqualFold(pr.State, "closed"), nil
}

type forgePRStatusChecker struct {
	gitForge forge.GitForgePort
}

func (c *forgePRStatusChecker) CheckPullRequestStatus(ctx context.Context, repoStr string, prNumber int64) (sweeps.PRMergeStatus, error) {
	repo, err := forge.ParseRepoID(repoStr)
	if err != nil {
		return sweeps.PRMergeStatus{}, err
	}
	pr, err := c.gitForge.GetPullRequest(ctx, repo, prNumber)
	if err != nil {
		return sweeps.PRMergeStatus{}, err
	}
	return sweeps.PRMergeStatus{
		PRNumber:   pr.Number,
		Merged:     pr.Merged,
		Closed:     strings.EqualFold(pr.State, "closed"),
		BaseBranch: pr.BaseRef,
		HeadSHA:    pr.HeadSHA,
	}, nil
}

type factoryBlockerWaker struct {
	svc atomic.Pointer[factory.Service]
}

func (w *factoryBlockerWaker) SetService(svc *factory.Service) {
	w.svc.Store(svc)
}

func (w *factoryBlockerWaker) WakeBlockedBy(ctx context.Context, repoStr string, prNumber int64) error {
	svc := w.svc.Load()
	if svc == nil {
		return nil
	}
	repo, err := forge.ParseRepoID(repoStr)
	if err != nil {
		return err
	}
	return svc.WakeBlockedBy(ctx, repo, prNumber, ingress.EventPullRequestMerged)
}

type trackerLabelSyncer struct {
	tracker forge.WorkTrackerPort
}

func (s *trackerLabelSyncer) SyncLabels(ctx context.Context, repoStr string, issueNumber int64, add, remove []string) error {
	if s.tracker == nil {
		return nil
	}
	repo, err := forge.ParseRepoID(repoStr)
	if err != nil {
		return err
	}
	if len(add) > 0 {
		if err := s.tracker.AddLabels(ctx, repo, issueNumber, add); err != nil {
			return err
		}
	}
	for _, lbl := range remove {
		if err := s.tracker.RemoveLabel(ctx, repo, issueNumber, lbl); err != nil {
			return err
		}
	}
	return nil
}
