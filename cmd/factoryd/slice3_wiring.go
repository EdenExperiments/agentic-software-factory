package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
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
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type reviewStack struct {
	svc       *reviewservice.Service
	riverHost *durable.RiverHost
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
}

// buildReviewServiceStack constructs the Tier-2 reviewservice (Postgres-backed
// review_role + review.river_* host when ReviewPool is present, or in-memory
// store for dry-run / single-DB dev mode). cmd/factoryd is the sole composition
// root allowed to import both internal/factory and internal/reviewservice.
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

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:                   store,
		LLM:                     in.LLM,
		Forge:                   in.Forge,
		Tracker:                 in.Tracker,
		Budget:                  in.Budget,
		Redactor:                in.Redactor,
		Logger:                  in.Logger,
		AllowPublicRepos:        in.DaemonCfg.GitHub.AllowPublicRepos,
		PathARuntime:            in.DaemonCfg.Sandbox.PathARuntime,
		UseCommitStatusFallback: in.UseCommitStatusFallback,
		MaxCostUSDPerDay:        in.DaemonCfg.Budgets.DefaultRepoMaxCostUSDPerDay,
		ReservationTTL:          in.DaemonCfg.Budgets.ReservationTTL.Std(),
	})
	if err != nil {
		return nil, fmt.Errorf("init review service: %w", err)
	}

	var reviewHost *durable.RiverHost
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
	}

	return &reviewStack{
		svc:       svc,
		riverHost: reviewHost,
		storeMode: storeMode,
	}, nil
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

type sweepsStackInput struct {
	BootID        string
	EnrolledRepos []forge.RepoID
	FactoryPool   *pgxpool.Pool
	Backend       factory.Backend
	SlotLeaser    *durable.SlotLeaseManager
	DockerRunner  *agentruntime.DockerRunner
	GitForge      forge.GitForgePort
	WorkTracker   forge.WorkTrackerPort
	FactorySvc    *factory.Service
	BlockerWaker  *factoryBlockerWaker
	TokenProvider func(ctx context.Context) (string, error)
}

// buildSweepsSuite builds the Task 3.5a recovery sweep suite (blocked-dependency,
// missed-merge, orphan-container reaper, and $0 host auto-rebase) ready to
// register on the factory.river_* RiverHost.
func buildSweepsSuite(in sweepsStackInput) (*sweeps.Suite, error) {
	var cfg sweeps.SuiteConfig

	taskAdapter := &sweepTaskAdapter{
		pool:    in.FactoryPool,
		backend: in.Backend,
		repos:   in.EnrolledRepos,
	}
	if in.Backend != nil && in.GitForge != nil {
		blocked, err := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{
			Tasks:    taskAdapter,
			Blockers: &forgeBlockerChecker{gitForge: in.GitForge, tracker: in.WorkTracker},
			Labels:   &trackerLabelSyncer{tracker: in.WorkTracker},
		})
		if err != nil {
			return nil, fmt.Errorf("init blocked task sweeper: %w", err)
		}
		cfg.Blocked = blocked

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
			return nil, fmt.Errorf("init missed merge sweeper: %w", err)
		}
		cfg.MissedMerge = merged
	}

	if in.SlotLeaser != nil && in.DockerRunner != nil && strings.TrimSpace(in.BootID) != "" {
		reaperAdapter, err := sweeps.NewDockerRunnerReaper(in.DockerRunner)
		if err != nil {
			return nil, fmt.Errorf("init docker runner reaper adapter: %w", err)
		}
		orphanReaper, err := sweeps.NewOrphanContainerReaper(sweeps.ContainerReaperConfig{
			CurrentBootID: in.BootID,
			Leases:        in.SlotLeaser,
			Containers:    reaperAdapter,
		})
		if err != nil {
			return nil, fmt.Errorf("init orphan container reaper: %w", err)
		}
		cfg.OrphanReaper = orphanReaper
	}

	if in.Backend != nil {
		rebaseRunner := sweeps.NewLocalGitRebaseRunner(in.TokenProvider, nil)
		rebaser, err := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
			Tasks:  in.Backend,
			Runner: rebaseRunner,
			Labels: &trackerLabelSyncer{tracker: in.WorkTracker},
		})
		if err != nil {
			return nil, fmt.Errorf("init auto-rebaser: %w", err)
		}
		cfg.AutoRebaser = rebaser
	}

	return sweeps.NewSuite(cfg)
}

func registerSweepsOnWorkers(suite *sweeps.Suite, workers *river.Workers) ([]*river.PeriodicJob, error) {
	if suite == nil {
		return nil, nil
	}
	return suite.RegisterWorkers(workers)
}

func buildOrphanReaperAndRebaseSuite(
	bootID string,
	slotLeaser *durable.SlotLeaseManager,
	dockerRunner *agentruntime.DockerRunner,
	tracker forge.WorkTrackerPort,
	tokenProvider func(ctx context.Context) (string, error),
	backendHolder *atomic.Pointer[factory.PostgresBackend],
) (*sweeps.Suite, error) {
	var cfg sweeps.SuiteConfig
	if slotLeaser != nil && dockerRunner != nil && strings.TrimSpace(bootID) != "" {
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
		cfg.OrphanReaper = orphanReaper
	}
	rebaseRunner := sweeps.NewLocalGitRebaseRunner(tokenProvider, nil)
	rebaser, err := sweeps.NewAutoRebaser(sweeps.AutoRebaserConfig{
		Tasks:  &lateBackendAdapter{holder: backendHolder},
		Runner: rebaseRunner,
		Labels: &trackerLabelSyncer{tracker: tracker},
	})
	if err != nil {
		return nil, fmt.Errorf("init auto-rebaser: %w", err)
	}
	cfg.AutoRebaser = rebaser
	return sweeps.NewSuite(cfg)
}

func buildTaskSweepsSuite(
	taskAdapter *sweepTaskAdapter,
	backendHolder *atomic.Pointer[factory.PostgresBackend],
	gitForge forge.GitForgePort,
	tracker forge.WorkTrackerPort,
	waker *factoryBlockerWaker,
) (*sweeps.Suite, error) {
	blocked, err := sweeps.NewBlockedTaskSweeper(sweeps.BlockedSweepConfig{
		Tasks:    taskAdapter,
		Blockers: &forgeBlockerChecker{gitForge: gitForge, tracker: tracker},
		Labels:   &trackerLabelSyncer{tracker: tracker},
	})
	if err != nil {
		return nil, fmt.Errorf("init blocked task sweeper: %w", err)
	}
	merged, err := sweeps.NewMissedMergeSweeper(sweeps.MissedMergeSweepConfig{
		Tasks:        taskAdapter,
		PRChecker:    &forgePRStatusChecker{gitForge: gitForge},
		Claims:       &lateBackendAdapter{holder: backendHolder},
		BlockerWaker: waker,
		Labels:       &trackerLabelSyncer{tracker: tracker},
	})
	if err != nil {
		return nil, fmt.Errorf("init missed merge sweeper: %w", err)
	}
	return sweeps.NewSuite(sweeps.SuiteConfig{
		Blocked:     blocked,
		MissedMerge: merged,
	})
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
	backend factory.Backend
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
	return svc.WakeBlockedBy(ctx, repo, prNumber, ingress.EventPROpenedOrSynced)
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
