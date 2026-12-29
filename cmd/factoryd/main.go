package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/acp"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cli"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/opencode"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/triage"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/github"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultShutdownTimeout    = 30 * time.Second
	defaultHTTPShutdownTO     = 10 * time.Second
	defaultInstallationIDEnv  = "FACTORYD_GITHUB_INSTALLATION_ID"
	defaultGitHubPATEnv       = "GITHUB_TOKEN"
	fallbackGitHubPATEnv      = "FACTORYD_GITHUB_TOKEN"
	defaultSandboxImageEnv    = "FACTORYD_DEFAULT_SANDBOX_IMAGE"
	defaultActivePollInterval = 10 * time.Second
	defaultIdlePollInterval   = 45 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cli := CLI{
		RunMigrate: runMigrate,
		RunDaemon:  runDaemon,
	}
	os.Exit(cli.Run(ctx, os.Args[1:]))
}

type daemonDeps struct {
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	runner agentruntime.CommandRunner
}

func defaultDaemonDeps() daemonDeps {
	return daemonDeps{
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
		runner: agentruntime.ExecCommandRunner{},
	}
}

func runMigrate(ctx context.Context, opts MigrateOptions) error {
	return runMigrateWithDeps(ctx, opts, defaultDaemonDeps())
}

func runMigrateWithDeps(ctx context.Context, opts MigrateOptions, deps daemonDeps) error {
	getenv, err := BuildEnvLookup(opts.EnvFile, deps.getenv)
	if err != nil {
		return err
	}
	cfg, err := loadDaemonConfigFile(opts.ConfigPath)
	if err != nil {
		return err
	}
	dsnEnv := strings.TrimSpace(cfg.Postgres.MigratorURLEnv)
	if dsnEnv == "" {
		return errors.New("postgres.migrator_url_env must not be empty")
	}
	migratorDSN := strings.TrimSpace(getenv(dsnEnv))
	if migratorDSN == "" {
		return fmt.Errorf("environment variable %s is required for migrate", dsnEnv)
	}
	return migrations.MigrateAll(ctx, migratorDSN)
}

func runDaemon(ctx context.Context, opts RunOptions) error {
	return runDaemonWithDeps(ctx, opts, defaultDaemonDeps())
}

func runDaemonWithDeps(ctx context.Context, opts RunOptions, deps daemonDeps) error {
	if ctx == nil {
		ctx = context.Background()
	}
	classifier := secretclassifier.New()
	logger, _, err := ops.NewLogger(deps.stderr, classifier, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	getenv, err := BuildEnvLookup(opts.EnvFile, deps.getenv)
	if err != nil {
		return err
	}
	cfg, err := loadDaemonConfigFile(opts.ConfigPath)
	if err != nil {
		return err
	}
	if opts.DryRun {
		return runDryRunDaemon(ctx, cfg, opts, deps, logger, classifier, getenv)
	}
	return runLiveDaemon(ctx, cfg, opts, deps, logger, classifier, getenv)
}

func loadDaemonConfigFile(cfgPath string) (config.DaemonConfig, error) {
	trimmed := strings.TrimSpace(cfgPath)
	if trimmed == "" {
		return config.DaemonConfig{}, errors.New("--config is required")
	}
	raw, err := readHostFile(trimmed)
	if err != nil {
		return config.DaemonConfig{}, fmt.Errorf("read daemon config %q: %w", trimmed, err)
	}
	cfg, err := config.ParseDaemonConfig(raw)
	if err != nil {
		return config.DaemonConfig{}, fmt.Errorf("parse daemon config %q: %w", trimmed, err)
	}
	return cfg, nil
}

func runDryRunDaemon(
	ctx context.Context,
	cfg config.DaemonConfig,
	opts RunOptions,
	deps daemonDeps,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
	getenv func(string) string,
) error {
	dataDir, cleanupDir, err := resolveDryRunDataDir(cfg.DataDir)
	if err != nil {
		return err
	}
	defer cleanupDir()

	opsState, budget, auditLog, err := initDryRunOpsStores(cfg, logger, classifier)
	if err != nil {
		return err
	}
	artifacts, err := archive.NewFSArtifactStore(filepath.Join(dataDir, "artifacts"))
	if err != nil {
		return fmt.Errorf("init dry-run artifact store: %w", err)
	}

	ff := initDryRunForge(cfg.EnrolledRepos)
	ag := agentfake.NewFakeAgentAdapter(agentfake.Config{})
	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{
		MaxActiveContainers: cfg.Concurrency.MaxActiveContainers,
		PerRepoMaxActive:    cfg.Concurrency.PerRepoMaxActive,
	})
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig: cfg,
		Backend:      backend,
		GitForge:     ff,
		WorkTracker:  ff,
		Adapters:     buildDryRunAdapterRegistry(ag),
		Budget:       budget,
		OpsState:     opsState,
		Artifacts:    artifacts,
		DryRun:       true,
		DataDir:      dataDir,
		Logger:       logger,
	})
	if err != nil {
		return fmt.Errorf("init dry-run factory service: %w", err)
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
		return err
	}

	opsSrv, err := buildOpsServer(cfg, getenv, opsState, svc, auditLog, svc, revStack.svc, budget, logger)
	if err != nil {
		return err
	}

	logger.InfoContext(ctx, "factoryd starting in dry-run mode",
		"data_dir", dataDir,
		"ops_listen_addr", cfg.Ops.ListenAddr,
		"enrolled_repos", len(enabledEnrolledRepos(cfg.EnrolledRepos)),
		"review_store_mode", revStack.storeMode,
	)
	emitStartupJSON(deps.stdout, opts.JSON, "dry_run", cfg.Ops.ListenAddr)

	return serveDryRunUntilStop(ctx, opsSrv, svc, opsState, logger)
}

func resolveDryRunDataDir(configured string) (string, func(), error) {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		clean := filepath.Clean(trimmed)
		if err := os.MkdirAll(filepath.Join(clean, "artifacts"), 0o750); err != nil {
			return "", nil, fmt.Errorf("create dry-run data_dir: %w", err)
		}
		return clean, func() {}, nil
	}
	tmp, err := os.MkdirTemp("", "factoryd-dryrun-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp dry-run data_dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	return tmp, cleanup, nil
}

func initDryRunOpsStores(
	cfg config.DaemonConfig,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
) (*ops.MemoryOpsStateStore, *ops.MemoryBudgetStore, *ops.MemoryAuditLogStore, error) {
	opsState, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{
		InitialState: core.DaemonStateRunning,
		Logger:       logger,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init dry-run ops state: %w", err)
	}
	budget, err := ops.NewMemoryBudgetStore(budgetConfigFromDaemon(cfg))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init dry-run budget store: %w", err)
	}
	auditLog := ops.NewMemoryAuditLogStore(nil, classifier)
	return opsState, budget, auditLog, nil
}

func initDryRunForge(enrolled []config.EnrolledRepoConfig) *forgefake.FakeForge {
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	for _, repo := range enabledEnrolledRepos(enrolled) {
		ff.SeedRepository(forge.Repository{
			ID:            repo,
			FullName:      repo.String(),
			DefaultBranch: "main",
			Visibility:    forge.VisibilityPrivate,
			Private:       true,
		})
	}
	return ff
}

func serveDryRunUntilStop(
	ctx context.Context,
	opsSrv *ops.Server,
	svc *factory.Service,
	opsState core.OpsStatePort,
	logger *slog.Logger,
) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	opsErrCh := make(chan error, 1)
	go func() { opsErrCh <- opsSrv.ListenAndServe(runCtx) }()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-opsErrCh:
		if err != nil {
			runErr = fmt.Errorf("ops server exited: %w", err)
		}
		cancel()
	}

	drainCtx, drainCancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer drainCancel()

	_ = opsState.SetState(drainCtx, core.DaemonStateDraining, "daemon shutdown")
	if err := svc.StopAndDrain(drainCtx); err != nil {
		logger.Warn("dry-run service drain failed", "error", err)
	}
	cancel()
	if err := <-opsErrCh; err != nil && runErr == nil {
		runErr = fmt.Errorf("ops server shutdown: %w", err)
	}
	logger.Info("factoryd dry-run stopped cleanly")
	return runErr
}

type livePools struct {
	factory *pgxpool.Pool
	ops     *pgxpool.Pool
	review  *pgxpool.Pool
}

func (p *livePools) close() {
	if p == nil {
		return
	}
	if p.review != nil {
		p.review.Close()
	}
	if p.ops != nil {
		p.ops.Close()
	}
	if p.factory != nil {
		p.factory.Close()
	}
}

func openLivePools(ctx context.Context, cfg config.DaemonConfig, getenv func(string) string) (*livePools, error) {
	factoryDSN, err := requireEnvDSN("postgres.factory_url_env", cfg.Postgres.FactoryURLEnv, getenv)
	if err != nil {
		return nil, err
	}
	opsDSN, err := requireEnvDSN("postgres.ops_url_env", cfg.Postgres.OpsURLEnv, getenv)
	if err != nil {
		return nil, err
	}

	factoryPool, err := durable.OpenFactoryPool(ctx, factoryDSN)
	if err != nil {
		return nil, fmt.Errorf("open factory pool: %w", err)
	}
	opsPool, err := durable.OpenOpsPool(ctx, opsDSN)
	if err != nil {
		factoryPool.Close()
		return nil, fmt.Errorf("open ops pool: %w", err)
	}

	pools := &livePools{factory: factoryPool, ops: opsPool}
	if revEnv := strings.TrimSpace(cfg.Postgres.ReviewURLEnv); revEnv != "" {
		if revDSN := strings.TrimSpace(getenv(revEnv)); revDSN != "" {
			revPool, revErr := durable.OpenReviewPool(ctx, revDSN)
			if revErr != nil {
				pools.close()
				return nil, fmt.Errorf("open review pool: %w", revErr)
			}
			pools.review = revPool
		}
	}
	return pools, nil
}

func requireEnvDSN(fieldName, envKey string, getenv func(string) string) (string, error) {
	key := strings.TrimSpace(envKey)
	if key == "" {
		return "", fmt.Errorf("%s must not be empty", fieldName)
	}
	val := strings.TrimSpace(getenv(key))
	if val == "" {
		return "", fmt.Errorf("environment variable %s (%s) is required", key, fieldName)
	}
	return val, nil
}

type dataDirs struct {
	root      string
	artifacts string
	clones    string
	sessions  string
	cache     string
}

func prepareLiveDataDirs(configured string) (dataDirs, error) {
	root := strings.TrimSpace(configured)
	if root == "" {
		return dataDirs{}, errors.New("data_dir must not be empty in live mode")
	}
	dirs := dataDirs{
		root:      filepath.Clean(root),
		artifacts: filepath.Join(filepath.Clean(root), "artifacts"),
		clones:    filepath.Join(filepath.Clean(root), "clones"),
		sessions:  filepath.Join(filepath.Clean(root), "sessions"),
		cache:     filepath.Join(filepath.Clean(root), "cache"),
	}
	for _, dir := range []string{dirs.root, dirs.artifacts, dirs.clones, dirs.sessions, dirs.cache} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return dataDirs{}, fmt.Errorf("ensure data dir %q: %w", dir, err)
		}
	}
	return dirs, nil
}

func runLiveDaemon(
	ctx context.Context,
	cfg config.DaemonConfig,
	opts RunOptions,
	deps daemonDeps,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
	getenv func(string) string,
) error {
	dirs, err := prepareLiveDataDirs(cfg.DataDir)
	if err != nil {
		return err
	}
	pools, err := openLivePools(ctx, cfg, getenv)
	if err != nil {
		return err
	}
	defer pools.close()

	bootID, opsDeps, err := initLiveBootAndOps(ctx, cfg, pools.ops, logger, classifier)
	if err != nil {
		return err
	}
	defer func() { _ = opsDeps.opsState.Close() }()

	llmDeps, err := initLiveLLMDeps(ctx, cfg, opts.ConfigPath, opsDeps.budget, logger, classifier, getenv)
	if err != nil {
		return err
	}
	defer llmDeps.stopReload()

	rtDeps, err := initLiveRuntimeDeps(ctx, cfg, deps.runner, dirs, llmDeps.tokenReg, getenv)
	if err != nil {
		return err
	}
	if err := llmDeps.proxy.Start(ctx); err != nil {
		return fmt.Errorf("start llm proxy: %w", err)
	}
	defer shutdownProxyGracefully(llmDeps.proxy)

	stack, err := initLiveFactoryStack(ctx, cfg, dirs, pools, opsDeps, llmDeps, rtDeps, bootID, classifier, getenv, logger)
	if err != nil {
		return err
	}
	servers, err := initLiveServers(cfg, getenv, opsDeps, stack, logger)
	if err != nil {
		stopFactoryStackHosts(stack)
		return err
	}

	reviewHost, reviewMode := liveReviewHostAndMode(stack)
	logger.InfoContext(ctx, "factoryd live daemon started",
		"boot_id", bootID,
		"data_dir", dirs.root,
		"ops_listen_addr", cfg.Ops.ListenAddr,
		"llm_transport_mode", cfg.LLMProxy.EffectiveTransportMode(),
		"sandbox_provider", rtDeps.sandboxProvider.ProviderType(),
		"writer_proxy_addr", llmDeps.proxy.WriterAddr(),
		"untrusted_proxy_addr", llmDeps.proxy.UntrustedAddr(),
		"writer_sandbox_url", llmDeps.proxy.WriterSandboxURL(),
		"untrusted_sandbox_url", llmDeps.proxy.UntrustedSandboxURL(),
		"enrolled_repos", len(enabledEnrolledRepos(cfg.EnrolledRepos)),
		"webhook_enabled", servers.webhook != nil,
		"review_store_mode", reviewMode,
		"review_river_enabled", reviewHost != nil,
	)
	emitStartupJSON(deps.stdout, opts.JSON, "live", cfg.Ops.ListenAddr)

	return superviseLiveServers(ctx, servers.ops, servers.poller, servers.webhook, stack.riverHost, reviewHost, opsDeps.opsState, logger)
}

func initLiveBootAndOps(
	ctx context.Context,
	cfg config.DaemonConfig,
	opsPool *pgxpool.Pool,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
) (string, *liveOpsDeps, error) {
	bootID, err := generateBootID()
	if err != nil {
		return "", nil, err
	}
	opsDeps, err := initLiveOpsDeps(ctx, cfg, opsPool, bootID, logger, classifier)
	if err != nil {
		return "", nil, err
	}
	if _, err := opsDeps.slotLeaser.SweepStaleBootLeases(ctx, bootID); err != nil {
		_ = opsDeps.opsState.Close()
		return "", nil, fmt.Errorf("sweep stale boot leases: %w", err)
	}
	return bootID, opsDeps, nil
}

func stopFactoryStackHosts(stack *liveFactoryStack) {
	if stack == nil {
		return
	}
	if stack.riverHost != nil {
		_ = stack.riverHost.StopAndCancel(context.Background())
	}
	if stack.reviewStack != nil && stack.reviewStack.riverHost != nil {
		_ = stack.reviewStack.riverHost.StopAndCancel(context.Background())
	}
}

func liveReviewHostAndMode(stack *liveFactoryStack) (*durable.RiverHost, string) {
	if stack == nil || stack.reviewStack == nil {
		return nil, "none"
	}
	return stack.reviewStack.riverHost, stack.reviewStack.storeMode
}

func shutdownProxyGracefully(proxy *llmproxy.DualBridgeProxy) {
	shutCtx, cancel := context.WithTimeout(context.Background(), defaultHTTPShutdownTO)
	defer cancel()
	_ = proxy.Shutdown(shutCtx)
}

type liveFactoryStack struct {
	ghClient    *github.Client
	riverHost   *durable.RiverHost
	svc         *factory.Service
	reviewStack *reviewStack
}

type liveReviewAndTriageDeps struct {
	reviewStack     *reviewStack
	prePushReviewer *factoryreview.Coordinator
	triageGate      *triage.Gate
}

func initLiveReviewAndTriageDeps(
	cfg config.DaemonConfig,
	pools *livePools,
	opsDeps *liveOpsDeps,
	llmDeps *liveLLMDeps,
	ghClient *github.Client,
	classifier *secretclassifier.Classifier,
	logger *slog.Logger,
) (*liveReviewAndTriageDeps, error) {
	revStack, err := buildReviewServiceStack(reviewStackInput{
		DaemonCfg:               cfg,
		ReviewPool:              pools.review,
		LLM:                     llmDeps.directClient,
		Forge:                   ghClient,
		Tracker:                 ghClient,
		Budget:                  opsDeps.budget,
		Redactor:                classifier,
		Logger:                  logger,
		UseCommitStatusFallback: strings.EqualFold(cfg.GitHub.AuthMode, string(github.AuthModePAT)),
	})
	if err != nil {
		return nil, err
	}
	prePushReviewer, err := buildPrePushReviewer(revStack.svc)
	if err != nil {
		return nil, err
	}
	triageGate, err := buildTriageGate(llmDeps.directClient)
	if err != nil {
		return nil, err
	}
	return &liveReviewAndTriageDeps{
		reviewStack:     revStack,
		prePushReviewer: prePushReviewer,
		triageGate:      triageGate,
	}, nil
}

func startLiveRiverHosts(ctx context.Context, factoryHost, reviewHost *durable.RiverHost) error {
	if err := factoryHost.Start(ctx); err != nil {
		return fmt.Errorf("start river host: %w", err)
	}
	if reviewHost != nil {
		if err := reviewHost.Start(ctx); err != nil {
			_ = factoryHost.StopAndCancel(context.Background())
			return fmt.Errorf("start review river host: %w", err)
		}
	}
	return nil
}

func initLiveFactoryStack(
	ctx context.Context,
	cfg config.DaemonConfig,
	dirs dataDirs,
	pools *livePools,
	opsDeps *liveOpsDeps,
	llmDeps *liveLLMDeps,
	rtDeps *liveRuntimeDeps,
	bootID string,
	classifier *secretclassifier.Classifier,
	getenv func(string) string,
	logger *slog.Logger,
) (*liveFactoryStack, error) {
	ghClient, ghAuth, err := buildGitHubClient(cfg, getenv)
	if err != nil {
		return nil, err
	}
	artifacts, err := archive.NewFSArtifactStore(dirs.artifacts)
	if err != nil {
		return nil, fmt.Errorf("init artifact store: %w", err)
	}
	revDeps, err := initLiveReviewAndTriageDeps(cfg, pools, opsDeps, llmDeps, ghClient, classifier, logger)
	if err != nil {
		return nil, err
	}
	var repoTokenFn factory.RepoTokenProvider
	if rtp, ok := ghAuth.(github.RepoTokenProvider); ok {
		repoTokenFn = func(ctx context.Context, repo forge.RepoID) (string, error) {
			tok, _, err := rtp.TokenForRepo(ctx, repo)
			return tok, err
		}
	}
	blockerWaker := &factoryBlockerWaker{}
	var backendHolder atomic.Pointer[factory.PostgresBackend]
	// Register retention GC, sweeps, and the late-bound factory_episode worker
	// BEFORE durable.NewRiverHost so River snapshots every worker cleanly.
	workerBundle, err := prepareFactoryRiverWorkers(factoryRiverWorkersInput{
		DaemonCfg:     cfg,
		Dirs:          dirs,
		Pools:         pools,
		SlotLeaser:    opsDeps.slotLeaser,
		CacheMgr:      rtDeps.cacheMgr,
		DockerRunner:  rtDeps.dockerRunner,
		GitForge:      ghClient,
		WorkTracker:   ghClient,
		TokenProvider: ghAuth.Token,
		RepoToken:     repoTokenFn,
		BootID:        bootID,
		Getenv:        getenv,
		BlockerWaker:  blockerWaker,
		BackendHolder: &backendHolder,
	})
	if err != nil {
		return nil, err
	}

	riverHost, err := durable.NewRiverHost(pools.factory, durable.RiverHostConfig{
		Schema:       durable.SchemaFactory,
		Concurrency:  cfg.Concurrency,
		Workers:      workerBundle.workers,
		PeriodicJobs: workerBundle.periodicJobs,
		Logger:       logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init river host: %w", err)
	}
	backend, err := factory.NewPostgresBackend(factory.PostgresBackendConfig{
		FactoryPool: pools.factory,
		SlotLeaser:  opsDeps.slotLeaser,
		RiverHost:   riverHost,
	})
	if err != nil {
		return nil, fmt.Errorf("init postgres backend: %w", err)
	}
	backendHolder.Store(backend)

	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig:      cfg,
		Backend:           backend,
		GitForge:          ghClient,
		WorkTracker:       ghClient,
		Adapters:          rtDeps.adapters,
		Budget:            opsDeps.budget,
		OpsState:          opsDeps.opsState,
		Artifacts:         artifacts,
		DockerRunner:      rtDeps.dockerRunner,
		AutoFixExecutor:   rtDeps.autoFixExec,
		TokenProvider:     ghAuth.Token,
		RepoTokenProvider: repoTokenFn,
		LLMTokenRegistry:  llmDeps.tokenReg,
		LLMProxyWriterURL: llmDeps.proxy.WriterSandboxURL(),
		LLMCompletion:     llmDeps.directClient,
		ReviewPort:        revDeps.reviewStack.svc,
		PrePushReviewer:   revDeps.prePushReviewer,
		TriageGate:        revDeps.triageGate,
		GoCacheManager:    rtDeps.cacheMgr,
		DataDir:           dirs.root,
		Logger:            logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init factory service: %w", err)
	}
	blockerWaker.SetService(svc)
	workerBundle.episodeWorker.SetService(svc)
	if err := startLiveRiverHosts(ctx, riverHost, revDeps.reviewStack.riverHost); err != nil {
		return nil, err
	}
	return &liveFactoryStack{ghClient: ghClient, riverHost: riverHost, svc: svc, reviewStack: revDeps.reviewStack}, nil
}

type liveServers struct {
	poller  *ingress.Poller
	webhook *http.Server
	ops     *ops.Server
}

func initLiveServers(
	cfg config.DaemonConfig,
	getenv func(string) string,
	opsDeps *liveOpsDeps,
	stack *liveFactoryStack,
	logger *slog.Logger,
) (*liveServers, error) {
	var pollerClient ingress.ForgePollerClient
	if stack.ghClient != nil {
		pollerClient = stack.ghClient
	}
	var reviewSink ingress.EventSink
	var revMetrics core.ReviewMetricsReader
	if stack.reviewStack != nil && stack.reviewStack.svc != nil {
		reviewSink = stack.reviewStack.svc
		revMetrics = stack.reviewStack.svc
	}
	poller, err := buildIngressPoller(cfg, pollerClient, opsDeps, stack.svc, logger, reviewSink)
	if err != nil {
		return nil, err
	}
	webhookSrv, err := buildOptionalWebhookServer(cfg, getenv, opsDeps, stack.svc, reviewSink)
	if err != nil {
		return nil, err
	}
	opsSrv, err := buildOpsServer(cfg, getenv, opsDeps.opsState, stack.riverHost, opsDeps.auditLog, stack.svc, revMetrics, opsDeps.budget, logger)
	if err != nil {
		return nil, err
	}
	return &liveServers{poller: poller, webhook: webhookSrv, ops: opsSrv}, nil
}

type liveOpsDeps struct {
	opsState        *ops.PostgresOpsStateStore
	budget          *ops.PostgresBudgetStore
	auditLog        *ops.PostgresAuditLogStore
	etagCache       *ops.PostgresETagCacheStore
	webhookDedup    *ops.PostgresWebhookDedupStore
	processedEvents *ops.PostgresProcessedEventStore
	slotLeaser      *durable.SlotLeaseManager
}

func initLiveOpsDeps(
	ctx context.Context,
	cfg config.DaemonConfig,
	opsPool *pgxpool.Pool,
	bootID string,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
) (*liveOpsDeps, error) {
	opsState, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{
		BootID: bootID,
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init postgres ops state: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = opsState.Close()
		}
	}()

	budget, err := ops.NewPostgresBudgetStore(opsPool, budgetConfigFromDaemon(cfg))
	if err != nil {
		return nil, fmt.Errorf("init postgres budget store: %w", err)
	}
	auditLog, err := ops.NewPostgresAuditLogStore(opsPool, classifier)
	if err != nil {
		return nil, fmt.Errorf("init postgres audit log: %w", err)
	}
	etagCache, err := ops.NewPostgresETagCacheStore(opsPool, nil)
	if err != nil {
		return nil, fmt.Errorf("init etag cache store: %w", err)
	}
	webhookDedup, err := ops.NewPostgresWebhookDedupStore(opsPool, nil)
	if err != nil {
		return nil, fmt.Errorf("init webhook dedup store: %w", err)
	}
	processedEvents, err := ops.NewPostgresProcessedEventStore(opsPool, nil)
	if err != nil {
		return nil, fmt.Errorf("init processed event store: %w", err)
	}
	slotLeaser, err := durable.NewSlotLeaseManager(opsPool, durable.SlotLeaseConfig{
		DaemonBootID:        bootID,
		MaxActiveContainers: cfg.Concurrency.MaxActiveContainers,
		PerRepoMaxActive:    cfg.Concurrency.PerRepoMaxActive,
	})
	if err != nil {
		return nil, fmt.Errorf("init slot lease manager: %w", err)
	}
	success = true
	return &liveOpsDeps{
		opsState:        opsState,
		budget:          budget,
		auditLog:        auditLog,
		etagCache:       etagCache,
		webhookDedup:    webhookDedup,
		processedEvents: processedEvents,
		slotLeaser:      slotLeaser,
	}, nil
}

type liveLLMDeps struct {
	tokenReg     *llmproxy.RunTokenRegistry
	pricing      *metering.PricingTable
	proxy        *llmproxy.DualBridgeProxy
	directClient *llmproxy.DirectCompletionClient
	stopReload   func()
}

func initLiveLLMDeps(
	ctx context.Context,
	cfg config.DaemonConfig,
	cfgPath string,
	budget core.BudgetPort,
	logger *slog.Logger,
	classifier *secretclassifier.Classifier,
	getenv func(string) string,
) (*liveLLMDeps, error) {
	pricing, err := metering.NewPricingTable(cfg.Models.PricingUSDPer1M)
	if err != nil {
		return nil, fmt.Errorf("init pricing table: %w", err)
	}
	providers, err := llmproxy.ProvidersFromDaemonConfig(cfg.LLMProxy, getenv)
	if err != nil {
		return nil, fmt.Errorf("resolve llm providers: %w", err)
	}
	tokenReg := llmproxy.NewRunTokenRegistry(llmproxy.RegistryConfig{Classifier: classifier})
	proxy, err := llmproxy.NewDualBridgeProxy(llmproxy.DualBridgeProxyConfig{
		TransportMode:       cfg.LLMProxy.EffectiveTransportMode(),
		HostGatewayHost:     cfg.LLMProxy.EffectiveHostGatewayHost(),
		WriterListenAddr:    cfg.LLMProxy.WriterListenAddr,
		UntrustedListenAddr: cfg.LLMProxy.UntrustedListenAddr,
		AllowedEndpoints:    cfg.LLMProxy.AllowedEndpoints,
		Providers:           providers,
		Registry:            tokenReg,
		Pricing:             pricing,
		Budget:              budget,
		LeaseTTL:            cfg.Budgets.ReservationTTL.Std(),
		Logger:              logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init dual bridge proxy: %w", err)
	}
	directClient, err := llmproxy.NewDirectCompletionClient(llmproxy.DirectCompletionConfig{
		Providers:         providers,
		Models:            cfg.Models,
		Pricing:           pricing,
		Budget:            budget,
		DefaultPool:       core.BudgetPoolFactory,
		TaskCapUSD:        cfg.Budgets.DefaultMaxCostUSDPerTask.Medium,
		RepoDailyCapUSD:   cfg.Budgets.DefaultRepoMaxCostUSDPerDay,
		GlobalDailyCapUSD: cfg.Budgets.GlobalMaxCostUSDPerDay,
		LeaseTTL:          cfg.Budgets.ReservationTTL.Std(),
	})
	if err != nil {
		return nil, fmt.Errorf("init direct completion client: %w", err)
	}
	stopReload := startPricingReloadLoop(ctx, pricing, cfg.Models.PricingFile, cfgPath, logger)
	return &liveLLMDeps{
		tokenReg:     tokenReg,
		pricing:      pricing,
		proxy:        proxy,
		directClient: directClient,
		stopReload:   stopReload,
	}, nil
}

func startPricingReloadLoop(
	ctx context.Context,
	pricing *metering.PricingTable,
	pricingFile string,
	cfgPath string,
	logger *slog.Logger,
) func() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sigCh:
				reloadPricing(pricing, pricingFile, cfgPath, logger)
			}
		}
	}()
	return func() {
		signal.Stop(sigCh)
		<-doneCh
	}
}

func reloadPricing(pricing *metering.PricingTable, pricingFile, cfgPath string, logger *slog.Logger) {
	if trimmed := strings.TrimSpace(pricingFile); trimmed != "" {
		clean := filepath.Clean(trimmed)
		if err := pricing.ReloadFromFile(filepath.Dir(clean), filepath.Base(clean)); err != nil {
			logger.Warn("pricing reload from file failed; retaining previous table", "pricing_file", clean, "error", err)
			return
		}
		logger.Info("pricing table reloaded from file", "pricing_file", clean, "models", len(pricing.Models()))
		return
	}
	newCfg, err := loadDaemonConfigFile(cfgPath)
	if err != nil {
		logger.Warn("pricing reload from daemon config failed; retaining previous table", "error", err)
		return
	}
	if err := pricing.Reload(newCfg.Models.PricingUSDPer1M); err != nil {
		logger.Warn("pricing reload validation failed; retaining previous table", "error", err)
		return
	}
	logger.Info("pricing table reloaded from daemon config", "models", len(pricing.Models()))
}

type liveRuntimeDeps struct {
	sandboxProvider agentruntime.SandboxProvider
	dockerRunner    *agentruntime.DockerRunner
	cacheMgr        *cache.GoCacheManager
	autoFixExec     agentruntime.ScratchCommandExecutor
	adapters        map[config.AdapterType]agentruntime.AgentExecutionPort
}

func initLiveRuntimeDeps(
	ctx context.Context,
	cfg config.DaemonConfig,
	cmdRunner agentruntime.CommandRunner,
	dirs dataDirs,
	tokenReg *llmproxy.RunTokenRegistry,
	getenv func(string) string,
) (*liveRuntimeDeps, error) {
	bridgeCfg, err := agentruntime.BridgeConfigFromLLMProxy(cfg.LLMProxy)
	if err != nil {
		return nil, fmt.Errorf("build bridge config: %w", err)
	}
	_, _, writerURL, untrustedURL, err := llmproxy.ResolveProxyTransport(cfg.LLMProxy)
	if err != nil {
		return nil, fmt.Errorf("resolve llm proxy transport: %w", err)
	}
	provider, err := agentruntime.NewSandboxProvider(agentruntime.SandboxProviderDocker, cmdRunner, agentruntime.DockerRunnerConfig{
		TransportMode:               cfg.LLMProxy.EffectiveTransportMode(),
		HostGatewayHost:             cfg.LLMProxy.EffectiveHostGatewayHost(),
		Bridges:                     bridgeCfg,
		WriterLLMProxyURL:           writerURL,
		UntrustedLLMProxyURL:        untrustedURL,
		WriterRuntime:               cfg.Sandbox.WriterRuntime,
		PathARuntime:                cfg.Sandbox.PathARuntime,
		RequireIsolatedPathARuntime: cfg.GitHub.AllowPublicRepos,
		AllowedImagePrefixes:        cfg.Sandbox.AllowedImagePrefixes,
		TempRootDir:                 dirs.root,
	})
	if err != nil {
		return nil, fmt.Errorf("init sandbox provider: %w", err)
	}
	if _, err := provider.ReconcileBridges(ctx); err != nil {
		return nil, fmt.Errorf("reconcile dual --internal bridges: %w", err)
	}
	dockerRunner, ok := provider.(*agentruntime.DockerRunner)
	if !ok {
		return nil, fmt.Errorf("unsupported sandbox provider type %q", provider.ProviderType())
	}
	cacheMgr, err := cache.NewGoCacheManager(cache.ManagerConfig{RootDir: dirs.cache})
	if err != nil {
		return nil, fmt.Errorf("init go cache manager: %w", err)
	}

	defaultImage := strings.TrimSpace(getenv(defaultSandboxImageEnv))
	var autoFixExec agentruntime.ScratchCommandExecutor
	if defaultImage != "" {
		af, afErr := agentruntime.NewDockerScratchExecutor(dockerRunner, agentruntime.DockerScratchExecutorConfig{
			Image:   defaultImage,
			Runtime: cfg.Sandbox.WriterRuntime,
		})
		if afErr != nil {
			return nil, fmt.Errorf("init docker scratch executor: %w", afErr)
		}
		autoFixExec = af
	}

	adapters, err := buildLiveAdapterRegistry(dockerRunner, &registryUsageReader{registry: tokenReg}, defaultImage)
	if err != nil {
		return nil, err
	}
	return &liveRuntimeDeps{
		sandboxProvider: provider,
		dockerRunner:    dockerRunner,
		cacheMgr:        cacheMgr,
		autoFixExec:     autoFixExec,
		adapters:        adapters,
	}, nil
}

func buildLiveAdapterRegistry(dockerRunner *agentruntime.DockerRunner, usageReader agentruntime.AuthoritativeUsageReader, defaultImage string) (map[config.AdapterType]agentruntime.AgentExecutionPort, error) {
	ocAdapter, err1 := opencode.NewAdapter(opencode.AdapterConfig{Launcher: dockerRunner, ServerAuthReader: dockerRunner, UsageReader: usageReader, DefaultImage: defaultImage})
	stdioLauncher, err2 := agentruntime.NewDockerStdioLauncher(dockerRunner)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("init adapter runtime: %w", err)
	}
	opts := agentruntime.StdioAdapterOptions{Launcher: stdioLauncher, UsageReader: usageReader, DefaultImage: defaultImage}
	acpAdp, err3 := acp.NewAdapter(opts)
	claudeAdp, err4 := cli.NewClaudeCodeAdapter(opts)
	codexAdp, err5 := cli.NewCodexAdapter(opts)
	if err := errors.Join(err3, err4, err5); err != nil {
		return nil, fmt.Errorf("init stdio adapters: %w", err)
	}
	return map[config.AdapterType]agentruntime.AgentExecutionPort{
		config.AdapterOpenCode: ocAdapter, config.AdapterACP: acpAdp,
		config.AdapterClaudeCode: claudeAdp, config.AdapterCodex: codexAdp,
	}, nil
}

func buildDryRunAdapterRegistry(ag agentruntime.AgentExecutionPort) map[config.AdapterType]agentruntime.AgentExecutionPort {
	return map[config.AdapterType]agentruntime.AgentExecutionPort{
		config.AdapterOpenCode: ag, config.AdapterACP: ag, config.AdapterClaudeCode: ag, config.AdapterCodex: ag,
	}
}

func initAndRegisterRetentionGC(
	cfg config.DaemonConfig,
	dirs dataDirs,
	pools *livePools,
	cacheMgr *cache.GoCacheManager,
	dockerRunner *agentruntime.DockerRunner,
	workers *river.Workers,
) (*river.PeriodicJob, error) {
	gcCfg := archive.RetentionGCConfig{
		Retention:       cfg.Retention,
		ContainersTTL:   archive.DefaultContainersTTL,
		ArtifactsDir:    dirs.artifacts,
		ClonesDir:       dirs.clones,
		SessionsDir:     dirs.sessions,
		ContainerPruner: &dockerContainerPruner{runner: dockerRunner},
	}
	if pools != nil {
		gcCfg.FactoryPool = pools.factory
		gcCfg.ReviewPool = pools.review
		gcCfg.OpsPool = pools.ops
	}
	if cacheMgr != nil {
		gcCfg.CacheVolumePruner = cacheMgr
	}
	retentionGC, err := archive.NewRetentionGC(gcCfg)
	if err != nil {
		return nil, fmt.Errorf("init retention gc: %w", err)
	}
	gcJob, err := archive.RegisterRetentionGC(workers, retentionGC, archive.PeriodicGCConfig{
		Interval: archive.DefaultGCInterval,
	})
	if err != nil {
		return nil, fmt.Errorf("register retention gc: %w", err)
	}
	return gcJob, nil
}

func buildGitHubClient(cfg config.DaemonConfig, getenv func(string) string) (*github.Client, github.TokenProvider, error) {
	auth, err := buildGitHubAuth(cfg.GitHub, cfg.EnrolledRepos, getenv)
	if err != nil {
		return nil, nil, err
	}
	client, err := github.NewClient(github.ClientConfig{Auth: auth})
	if err != nil {
		return nil, nil, fmt.Errorf("init github client: %w", err)
	}
	return client, auth, nil
}

func buildGitHubAuth(ghCfg config.GitHubConfig, enrolled []config.EnrolledRepoConfig, getenv func(string) string) (github.TokenProvider, error) {
	switch strings.ToLower(strings.TrimSpace(ghCfg.AuthMode)) {
	case string(github.AuthModeApp):
		rawKey, err := readHostFile(ghCfg.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("read github app private key %q: %w", ghCfg.PrivateKeyPath, err)
		}
		privKey, err := github.ParseRSAPrivateKeyPEM(rawKey)
		if err != nil {
			return nil, fmt.Errorf("parse github app private key: %w", err)
		}
		var defaultInstID int64
		if instRaw := strings.TrimSpace(getenv(defaultInstallationIDEnv)); instRaw != "" {
			parsed, parseErr := strconv.ParseInt(instRaw, 10, 64)
			if parseErr != nil || parsed <= 0 {
				return nil, fmt.Errorf("%s must be a positive integer when set", defaultInstallationIDEnv)
			}
			defaultInstID = parsed
		}
		repoOverrides := make(map[string]int64, len(enrolled))
		for _, r := range enrolled {
			if r.InstallationID > 0 {
				repoOverrides[strings.TrimSpace(r.Owner)+"/"+strings.TrimSpace(r.Name)] = r.InstallationID
			}
		}
		return github.NewMultiOrgAppAuthProvider(github.MultiOrgAppAuthConfig{
			AppID: ghCfg.AppID, PrivateKey: privKey, DefaultInstallationID: defaultInstID, RepoInstallationIDs: repoOverrides, Clock: wallClock{},
		})
	case string(github.AuthModePAT):
		pat := strings.TrimSpace(getenv(defaultGitHubPATEnv))
		if pat == "" {
			pat = strings.TrimSpace(getenv(fallbackGitHubPATEnv))
		}
		return github.NewPATAuthProvider(github.PATConfig{
			PersonalAccessToken: pat,
			AllowPAT:            true,
		})
	default:
		return nil, fmt.Errorf("unsupported github.auth_mode %q", ghCfg.AuthMode)
	}
}

func buildIngressPoller(
	cfg config.DaemonConfig,
	client ingress.ForgePollerClient,
	opsDeps *liveOpsDeps,
	svc *factory.Service,
	logger *slog.Logger,
	reviewSinks ...ingress.EventSink,
) (*ingress.Poller, error) {
	pollerCfg := ingress.PollerConfig{
		Repos:              enabledEnrolledRepos(cfg.EnrolledRepos),
		RepoIntervals:      resolveRepoPollIntervals(cfg.EnrolledRepos),
		Client:             client,
		ActivePollInterval: defaultActivePollInterval,
		IdlePollInterval:   defaultIdlePollInterval,
		OnPollError: func(repo forge.RepoID, err error) {
			if logger != nil {
				logger.Warn("ingress poll error", "repo", repo.String(), "error", err)
			}
		},
	}
	if opsDeps != nil {
		if opsDeps.etagCache != nil {
			pollerCfg.ETagCache = opsDeps.etagCache
		}
		if opsDeps.processedEvents != nil {
			pollerCfg.ProcessedEvents = opsDeps.processedEvents
		}
	}
	pollerCfg.Sink = buildIngressEventSink(svc, reviewSinks...)
	if svc != nil {
		pollerCfg.Wakeup = svc
		pollerCfg.Tracker = svc
	}
	return ingress.NewPoller(pollerCfg)
}

func buildOptionalWebhookServer(
	cfg config.DaemonConfig,
	getenv func(string) string,
	opsDeps *liveOpsDeps,
	svc *factory.Service,
	reviewSinks ...ingress.EventSink,
) (*http.Server, error) {
	if !cfg.GitHub.Webhook.Enabled {
		return nil, nil
	}
	webhookKeyEnv := strings.TrimSpace(cfg.GitHub.Webhook.SecretEnv)
	if len(webhookKeyEnv) <= 0 {
		return nil, errors.New("github.webhook.secret_env must not be empty when webhook is enabled")
	}
	webhookKey := strings.TrimSpace(getenv(webhookKeyEnv))
	if len(webhookKey) <= 0 {
		return nil, fmt.Errorf("environment variable %s is required when github.webhook.enabled=true", webhookKeyEnv)
	}
	whCfg := ingress.WebhookHandlerConfig{
		Secret: webhookKey,
	}
	if opsDeps != nil {
		if opsDeps.webhookDedup != nil {
			whCfg.Dedup = opsDeps.webhookDedup
		}
		if opsDeps.processedEvents != nil {
			whCfg.ProcessedEvents = opsDeps.processedEvents
		}
	}
	whCfg.Sink = buildIngressEventSink(svc, reviewSinks...)
	if svc != nil {
		whCfg.Wakeup = svc
	}
	handler, err := ingress.NewWebhookHandler(whCfg)
	if err != nil {
		return nil, fmt.Errorf("init webhook handler: %w", err)
	}
	return ingress.NewWebhookServer(cfg.GitHub.Webhook.ListenAddr, handler), nil
}

func buildOpsServer(
	cfg config.DaemonConfig,
	getenv func(string) string,
	opsState core.OpsStatePort,
	drainer ops.Drainer,
	auditLog ops.AuditLogStore,
	factoryMetrics core.FactoryMetricsReader,
	reviewMetrics core.ReviewMetricsReader,
	budgetMetrics ops.BudgetMetricsReader,
	logger *slog.Logger,
) (*ops.Server, error) {
	var bearer string
	if envKey := strings.TrimSpace(cfg.Ops.BearerTokenEnv); envKey != "" {
		bearer = strings.TrimSpace(getenv(envKey))
	}
	srv, err := ops.NewServer(ops.ServerConfig{
		ListenAddr:     cfg.Ops.ListenAddr,
		BearerToken:    bearer,
		OpsState:       opsState,
		Drainer:        drainer,
		AuditLog:       auditLog,
		FactoryMetrics: factoryMetrics,
		ReviewMetrics:  reviewMetrics,
		BudgetMetrics:  budgetMetrics,
		Logger:         logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init ops server: %w", err)
	}
	return srv, nil
}

func superviseLiveServers(
	ctx context.Context,
	opsSrv *ops.Server,
	poller *ingress.Poller,
	webhookSrv *http.Server,
	riverHost *durable.RiverHost,
	reviewRiverHost *durable.RiverHost,
	opsState core.OpsStatePort,
	logger *slog.Logger,
) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	startSupervisedHTTPServers(runCtx, opsSrv, webhookSrv, &wg, errCh)

	pollCtx, cancelPoller := context.WithCancel(runCtx)
	var pollWG sync.WaitGroup
	startSupervisedPoller(pollCtx, poller, &pollWG, errCh)

	runErr := waitForShutdownSignal(ctx, errCh)

	logger.Info("factoryd shutting down gracefully")
	cancelPoller()
	pollWG.Wait()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer drainCancel()

	_ = opsState.SetState(drainCtx, core.DaemonStateDraining, "daemon shutdown")
	shutdownOptionalWebhookServer(drainCtx, webhookSrv)
	drainLiveRiverHost(drainCtx, reviewRiverHost, "review river host", logger, &runErr)
	drainLiveRiverHost(drainCtx, riverHost, "river host", logger, &runErr)

	cancel()
	wg.Wait()
	logger.Info("factoryd stopped cleanly")
	return runErr
}

func startSupervisedHTTPServers(
	runCtx context.Context,
	opsSrv *ops.Server,
	webhookSrv *http.Server,
	wg *sync.WaitGroup,
	errCh chan<- error,
) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := opsSrv.ListenAndServe(runCtx); err != nil {
			errCh <- fmt.Errorf("ops server: %w", err)
		}
	}()

	if webhookSrv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := webhookSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("webhook server: %w", err)
			}
		}()
	}
}

func startSupervisedPoller(
	pollCtx context.Context,
	poller *ingress.Poller,
	pollWG *sync.WaitGroup,
	errCh chan<- error,
) {
	pollWG.Add(1)
	go func() {
		defer pollWG.Done()
		if err := poller.Run(pollCtx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("ingress poller: %w", err)
		}
	}()
}

func waitForShutdownSignal(ctx context.Context, errCh <-chan error) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

func shutdownOptionalWebhookServer(drainCtx context.Context, webhookSrv *http.Server) {
	if webhookSrv == nil {
		return
	}
	shutCtx, shutCancel := context.WithTimeout(drainCtx, defaultHTTPShutdownTO)
	_ = webhookSrv.Shutdown(shutCtx)
	shutCancel()
}

func drainLiveRiverHost(
	drainCtx context.Context,
	host *durable.RiverHost,
	name string,
	logger *slog.Logger,
	runErr *error,
) {
	if host == nil {
		return
	}
	if err := host.StopAndDrain(drainCtx); err != nil {
		logger.Warn(name+" drain error", "error", err)
		if *runErr == nil {
			*runErr = err
		}
	}
}

func budgetConfigFromDaemon(cfg config.DaemonConfig) ops.BudgetConfig {
	return ops.BudgetConfig{
		DefaultTTL:               cfg.Budgets.ReservationTTL.Std(),
		DefaultTaskCapUSD:        cfg.Budgets.DefaultMaxCostUSDPerTask.Medium,
		DefaultRepoDailyCapUSD:   cfg.Budgets.DefaultRepoMaxCostUSDPerDay,
		DefaultGlobalDailyCapUSD: cfg.Budgets.GlobalMaxCostUSDPerDay,
	}
}

func enabledEnrolledRepos(enrolled []config.EnrolledRepoConfig) []forge.RepoID {
	out := make([]forge.RepoID, 0, len(enrolled))
	for _, r := range enrolled {
		if !r.Enabled {
			continue
		}
		out = append(out, forge.RepoID{
			Owner: strings.TrimSpace(r.Owner),
			Name:  strings.TrimSpace(r.Name),
		})
	}
	return out
}

func resolveRepoPollIntervals(enrolled []config.EnrolledRepoConfig) map[forge.RepoID]ingress.RepoPollIntervals {
	out := make(map[forge.RepoID]ingress.RepoPollIntervals, len(enrolled))
	for _, r := range enrolled {
		if !r.Enabled {
			continue
		}
		active, idle := r.ActivePollInterval.Std(), r.IdlePollInterval.Std()
		if active <= 0 {
			active = defaultActivePollInterval
		}
		if idle <= 0 {
			idle = defaultIdlePollInterval
		}
		out[forge.RepoID{Owner: strings.TrimSpace(r.Owner), Name: strings.TrimSpace(r.Name)}] = ingress.RepoPollIntervals{Active: active, Idle: idle}
	}
	return out
}

func ensureHTTPURL(addr, fallback string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		trimmed = fallback
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return trimmed
	}
	return "http://" + trimmed
}

func emitStartupJSON(w io.Writer, enabled bool, mode, opsListenAddr string) {
	if !enabled || w == nil {
		return
	}
	_ = writeIndentedJSON(w, map[string]any{
		"ok":              true,
		"command":         "run",
		"mode":            mode,
		"ops_listen_addr": opsListenAddr,
	})
}

func generateBootID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate daemon boot_id: %w", err)
	}
	return "boot-" + hex.EncodeToString(buf), nil
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

type registryUsageReader struct {
	registry *llmproxy.RunTokenRegistry
}

func (r *registryUsageReader) GetRunUsage(_ context.Context, runID string) (agentruntime.UsageReport, bool, error) {
	if r == nil || r.registry == nil {
		return agentruntime.UsageReport{}, false, nil
	}
	meta, ok := r.registry.Get(runID)
	if !ok {
		return agentruntime.UsageReport{}, false, nil
	}
	return agentruntime.UsageReport{
		RunID:         meta.RunID,
		Provider:      string(meta.Provider),
		Usage:         meta.TotalUsage,
		TotalTokens:   meta.TotalTokens(),
		Authoritative: true,
		Source:        "llm_proxy",
	}, true, nil
}

type dockerContainerPruner struct {
	runner *agentruntime.DockerRunner
}

func (p *dockerContainerPruner) PruneExpiredContainers(ctx context.Context, cutoff time.Time) (int, error) {
	if p == nil || p.runner == nil {
		return 0, nil
	}
	containers, err := p.runner.ListManagedContainers(ctx)
	if err != nil {
		return 0, err
	}
	var pruned int
	var errs []error
	for _, c := range containers {
		if isContainerActive(c.State) || c.CreatedAt.IsZero() || !c.CreatedAt.Before(cutoff) {
			continue
		}
		if rmErr := p.runner.StopAndRemove(ctx, c.ContainerID); rmErr != nil {
			errs = append(errs, fmt.Errorf("prune container %s: %w", c.ContainerID, rmErr))
			continue
		}
		pruned++
	}
	return pruned, errors.Join(errs...)
}

func isContainerActive(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	return s == "running" || s == "restarting" || s == "paused"
}
