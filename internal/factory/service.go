package factory

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/triage"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultBotLogin    = "factory-bot[bot]"
	statusMarker       = "<!-- factory-status:v1 -->"
	configErrorMarker  = "<!-- factory-config-error:v1 -->"
	defaultGitTimeout  = 2 * time.Minute
	defaultPreflight   = 0.50
	defaultLaneTimeout = 15 * time.Minute
)

var (
	_ ingress.EventSink          = (*Service)(nil)
	_ ingress.SlashCommandSink   = (*Service)(nil)
	_ ingress.BlockedTaskWakeup  = (*Service)(nil)
	_ ingress.TrackerStateReader = (*Service)(nil)
	_ core.FactoryMetricsReader  = (*Service)(nil)
)

// TokenProvider returns a short-lived GitHub App installation token or PAT for host git I/O.
type TokenProvider func(ctx context.Context) (string, error)

// RepoTokenProvider returns a repo-scoped GitHub App installation token or PAT for host git I/O.
type RepoTokenProvider func(ctx context.Context, repo forge.RepoID) (string, error)

// ServiceConfig configures the Tier-2 Factory Service orchestrator.
type ServiceConfig struct {
	DaemonConfig      config.DaemonConfig
	DefaultRepoConfig config.RepoConfig
	Backend           Backend
	GitForge          forge.GitForgePort
	WorkTracker       forge.WorkTrackerPort
	Agent             agentruntime.AgentExecutionPort
	Adapters          map[config.AdapterType]agentruntime.AgentExecutionPort
	Budget            core.BudgetPort
	OpsState          core.OpsStatePort
	Artifacts         core.ArtifactStorePort
	DockerRunner      *agentruntime.DockerRunner
	GateRunner        gate.GateCommandRunner
	GatePipeline      *gate.Pipeline
	AutoFixExecutor   agentruntime.ScratchCommandExecutor
	GitPusher         GitPusher
	TokenProvider     TokenProvider
	RepoTokenProvider RepoTokenProvider
	LLMTokenRegistry  *llmproxy.RunTokenRegistry
	LLMProxyWriterURL string
	LLMCompletion     core.LLMCompletionPort
	ReviewPort        reviewengine.ReviewServicePort
	PrePushReviewer   *factoryreview.Coordinator
	TriageGate        *triage.Gate
	TrustedAppLogins  []string
	BotLogin          string
	DryRun            bool
	DataDir           string
	GoModCacheDir     string
	GoCacheSeedDir    string
	GoCacheManager    *cache.GoCacheManager
	GoCacheToolchain  string
	Notifier          *WebhookNotifier
	CommandAuditor    SlashCommandAuditor
	Logger            *slog.Logger
	Clock             core.Clock
	IDGen             core.IDGen

	EvidenceSigningKey     ed25519.PrivateKey
	EvidenceSigningKeyPath string
	RequireSignedEvidence  bool
}

// Service orchestrates Task intake, 10-step dispatch gating, durable River episodes,
// Tier-0/0.5 verification, idempotent git push & PR creation, and factory metrics.
type Service struct {
	daemonCfg        config.DaemonConfig
	defaultRepoCfg   config.RepoConfig
	backend          Backend
	gitForge         forge.GitForgePort
	workTracker      forge.WorkTrackerPort
	adapters         *agentruntime.AdapterRegistry
	budget           core.BudgetPort
	opsState         core.OpsStatePort
	artifacts        core.ArtifactStorePort
	gatePipeline     *gate.Pipeline
	autoFixRunner    *agentruntime.AutoFixerRunner
	gitPusher        GitPusher
	gitAuthFn        TokenProvider
	repoGitAuthFn    RepoTokenProvider
	llmRegistry      *llmproxy.RunTokenRegistry
	llmProxyURL      string
	llmCompletion    core.LLMCompletionPort
	reviewPort       reviewengine.ReviewServicePort
	prePushReviewer  *factoryreview.Coordinator
	triageGate       *triage.Gate
	trustedApps      map[string]struct{}
	botLogin         string
	dryRun           bool
	dataDir          string
	goModCacheDir    string
	goCacheSeedDir   string
	goCacheManager   *cache.GoCacheManager
	goCacheToolchain string
	notifier         *WebhookNotifier
	commandAuditor   SlashCommandAuditor
	evidenceKey      ed25519.PrivateKey
	evidenceKID      string
	logger           *slog.Logger
	clock            core.Clock
	idGen            core.IDGen
	metrics          *MetricsTracker
}

type episodeHandlerSetter interface {
	setEpisodeHandler(fn func(context.Context, EpisodeJobArgs) error)
}

// NewService validates cfg and constructs a ready-to-run Factory Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if err := validateRequiredServiceDeps(cfg); err != nil {
		return nil, err
	}

	clk := resolveServiceClock(cfg.Clock)
	idGen := resolveServiceIDGen(cfg.IDGen)
	dataDir, err := resolveServiceDataDir(cfg)
	if err != nil {
		return nil, err
	}
	artifacts, err := resolveServiceArtifacts(cfg.Artifacts, dataDir)
	if err != nil {
		return nil, err
	}
	pipeline, err := resolveServiceGatePipeline(cfg)
	if err != nil {
		return nil, err
	}
	notifier, err := resolveServiceNotifier(cfg, clk)
	if err != nil {
		return nil, err
	}
	evidenceKey, evidenceKID, err := resolveEvidenceSigner(cfg)
	if err != nil {
		return nil, err
	}

	defaultRepo := resolveServiceDefaultRepoConfig(cfg.DefaultRepoConfig)
	adapters, err := resolveServiceAdapters(cfg, defaultRepo)
	if err != nil {
		return nil, err
	}
	pusher := resolveServiceGitPusher(cfg)
	botLogin := resolveServiceBotLogin(cfg.BotLogin)
	prePushReviewer, err := resolveServicePrePushReviewer(cfg)
	if err != nil {
		return nil, err
	}

	svc := &Service{
		daemonCfg:        cfg.DaemonConfig,
		defaultRepoCfg:   defaultRepo,
		backend:          cfg.Backend,
		gitForge:         cfg.GitForge,
		workTracker:      cfg.WorkTracker,
		adapters:         adapters,
		budget:           cfg.Budget,
		opsState:         cfg.OpsState,
		artifacts:        artifacts,
		gatePipeline:     pipeline,
		autoFixRunner:    agentruntime.NewAutoFixerRunner(cfg.AutoFixExecutor),
		gitPusher:        pusher,
		gitAuthFn:        cfg.TokenProvider,
		repoGitAuthFn:    cfg.RepoTokenProvider,
		llmRegistry:      cfg.LLMTokenRegistry,
		llmProxyURL:      resolveWriterProxyURL(cfg),
		llmCompletion:    cfg.LLMCompletion,
		reviewPort:       cfg.ReviewPort,
		prePushReviewer:  prePushReviewer,
		triageGate:       cfg.TriageGate,
		trustedApps:      buildTrustedAppSet(botLogin, cfg.TrustedAppLogins),
		botLogin:         botLogin,
		dryRun:           cfg.DryRun,
		dataDir:          dataDir,
		goModCacheDir:    strings.TrimSpace(cfg.GoModCacheDir),
		goCacheSeedDir:   strings.TrimSpace(cfg.GoCacheSeedDir),
		goCacheManager:   cfg.GoCacheManager,
		goCacheToolchain: strings.TrimSpace(cfg.GoCacheToolchain),
		notifier:         notifier,
		commandAuditor:   cfg.CommandAuditor,
		evidenceKey:      evidenceKey,
		evidenceKID:      evidenceKID,
		logger:           cfg.Logger,
		clock:            clk,
		idGen:            idGen,
		metrics:          NewMetricsTracker(),
	}

	if setter, ok := cfg.Backend.(episodeHandlerSetter); ok {
		setter.setEpisodeHandler(svc.RunEpisode)
	}
	return svc, nil
}

func (s *Service) resolveGitToken(ctx context.Context, repo forge.RepoID) (string, bool, error) {
	if s.repoGitAuthFn != nil && strings.TrimSpace(repo.Owner) != "" && strings.TrimSpace(repo.Name) != "" {
		tok, err := s.repoGitAuthFn(ctx, repo)
		return tok, true, err
	}
	if s.gitAuthFn == nil {
		return "", false, nil
	}
	tok, err := s.gitAuthFn(ctx)
	return tok, true, err
}

func resolveServiceDefaultRepoConfig(cfg config.RepoConfig) config.RepoConfig {
	if cfg.Version == 0 {
		return config.DefaultRepoConfig()
	}
	return cfg
}

func resolveServiceGitPusher(cfg ServiceConfig) GitPusher {
	if cfg.GitPusher != nil {
		return cfg.GitPusher
	}
	if cfg.DryRun {
		return NewDryRunGitPusher(cfg.GitForge)
	}
	if cfg.RepoTokenProvider != nil {
		return NewRepoAskPassGitPusher(cfg.RepoTokenProvider, cfg.TokenProvider)
	}
	return NewAskPassGitPusher(cfg.TokenProvider)
}

func resolveServiceBotLogin(raw string) string {
	botLogin := strings.TrimSpace(raw)
	if botLogin == "" {
		return defaultBotLogin
	}
	return botLogin
}

func resolveServicePrePushReviewer(cfg ServiceConfig) (*factoryreview.Coordinator, error) {
	if cfg.PrePushReviewer != nil || cfg.ReviewPort == nil {
		return cfg.PrePushReviewer, nil
	}
	reviewer, err := factoryreview.NewCoordinator(factoryreview.CoordinatorConfig{
		Port: cfg.ReviewPort,
	})
	if err != nil {
		return nil, fmt.Errorf("init pre-push reviewer: %w", err)
	}
	return reviewer, nil
}

func resolveServiceAdapters(cfg ServiceConfig, defaultRepo config.RepoConfig) (*agentruntime.AdapterRegistry, error) {
	if len(cfg.Adapters) > 0 {
		return agentruntime.NewAdapterRegistry(cfg.Adapters)
	}
	def := defaultRepo.Execution.DefaultAdapter
	if strings.TrimSpace(string(def)) == "" {
		def = config.AdapterOpenCode
	}
	return agentruntime.NewAdapterRegistry(map[config.AdapterType]agentruntime.AgentExecutionPort{def: cfg.Agent})
}
func (s *Service) ResolveAdapterForLane(repoCfg config.RepoConfig, lane config.Lane) (config.AdapterType, agentruntime.AgentExecutionPort, error) {
	if s == nil || s.adapters == nil {
		return "", nil, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "adapter_not_registered", "adapter registry not initialized", agentruntime.ErrAdapterNotRegistered)
	}
	return s.adapters.ResolveForLane(repoCfg.Execution, lane)
}

func validateRequiredServiceDeps(cfg ServiceConfig) error {
	switch {
	case cfg.Backend == nil:
		return errors.New("factory service: Backend is required")
	case cfg.GitForge == nil:
		return errors.New("factory service: GitForge is required")
	case cfg.WorkTracker == nil:
		return errors.New("factory service: WorkTracker is required")
	case cfg.Agent == nil && len(cfg.Adapters) == 0:
		return errors.New("factory service: AgentExecutionPort or Adapters registry is required")
	case cfg.Budget == nil:
		return errors.New("factory service: BudgetPort is required")
	case cfg.OpsState == nil:
		return errors.New("factory service: OpsStatePort is required")
	default:
		return nil
	}
}

func resolveServiceClock(clk core.Clock) core.Clock {
	if clk != nil {
		return clk
	}
	return wallClock{}
}

func resolveServiceIDGen(idGen core.IDGen) core.IDGen {
	if idGen != nil {
		return idGen
	}
	return randomIDGen{prefix: "fac"}
}

func resolveServiceDataDir(cfg ServiceConfig) (string, error) {
	dataDir := strings.TrimSpace(cfg.DataDir)
	if dataDir == "" {
		dataDir = strings.TrimSpace(cfg.DaemonConfig.DataDir)
	}
	if dataDir == "" && cfg.DryRun {
		tmp, err := os.MkdirTemp("", "factory-dryrun-*")
		if err != nil {
			return "", fmt.Errorf("create dry-run data_dir: %w", err)
		}
		return tmp, nil
	}
	if dataDir == "" {
		return "", errors.New("factory service: DataDir or DaemonConfig.DataDir is required")
	}
	return filepath.Clean(dataDir), nil
}

func resolveServiceArtifacts(existing core.ArtifactStorePort, dataDir string) (core.ArtifactStorePort, error) {
	if existing != nil {
		return existing, nil
	}
	return archive.NewFSArtifactStore(filepath.Join(dataDir, "artifacts"))
}

func resolveServiceGatePipeline(cfg ServiceConfig) (*gate.Pipeline, error) {
	if cfg.GatePipeline != nil {
		return cfg.GatePipeline, nil
	}
	if cfg.GateRunner != nil {
		return gate.NewPipeline(cfg.GateRunner), nil
	}
	if cfg.DockerRunner != nil {
		drGate, err := gate.NewDockerGateRunner(cfg.DockerRunner, gate.DockerGateConfig{
			DefaultGoModCacheDir:  strings.TrimSpace(cfg.GoModCacheDir),
			DefaultGoCacheSeedDir: strings.TrimSpace(cfg.GoCacheSeedDir),
		})
		if err != nil {
			return nil, fmt.Errorf("create docker gate runner: %w", err)
		}
		return gate.NewPipeline(drGate), nil
	}
	if cfg.DryRun {
		return gate.NewPipeline(dryRunGateRunner{}), nil
	}
	return nil, errors.New("factory service: live mode requires DockerRunner, GateRunner, or GatePipeline")
}

func resolveServiceNotifier(cfg ServiceConfig, clk core.Clock) (*WebhookNotifier, error) {
	if cfg.Notifier != nil {
		return cfg.Notifier, nil
	}
	return NewWebhookNotifier(cfg.DaemonConfig.Notifications.Webhooks, nil, secretclassifier.New(), clk)
}

func resolveWriterProxyURL(cfg ServiceConfig) string {
	if u := strings.TrimSpace(cfg.LLMProxyWriterURL); u != "" {
		return u
	}
	if addr := strings.TrimSpace(cfg.DaemonConfig.LLMProxy.WriterListenAddr); addr != "" {
		if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
			return addr
		}
		return "http://" + addr
	}
	return agentruntime.DefaultWriterLLMProxyURL
}

func buildTrustedAppSet(botLogin string, extra []string) map[string]struct{} {
	set := map[string]struct{}{
		strings.ToLower(strings.TrimSpace(defaultBotLogin)): {},
	}
	if b := strings.ToLower(strings.TrimSpace(botLogin)); b != "" {
		set[b] = struct{}{}
	}
	for _, login := range extra {
		if norm := strings.ToLower(strings.TrimSpace(login)); norm != "" {
			set[norm] = struct{}{}
		}
	}
	return set
}

// RegisterWorkers registers EpisodeWorker onto workers for River queue execution.
func (s *Service) RegisterWorkers(workers *river.Workers) error {
	if s == nil {
		return errors.New("factory service is nil")
	}
	if workers == nil {
		return errors.New("river workers must not be nil")
	}
	river.AddWorker(workers, &EpisodeWorker{svc: s})
	return nil
}

// StopAndDrain waits for any in-memory async episodes to complete cleanly.
func (s *Service) StopAndDrain(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if waiter, ok := s.backend.(interface{ WaitDrained(context.Context) error }); ok {
		return waiter.WaitDrained(ctx)
	}
	return nil
}

func (s *Service) nextID(prefix string) string {
	if s.idGen != nil {
		if id := strings.TrimSpace(s.idGen.NextID()); id != "" {
			return prefix + "-" + id
		}
	}
	return randomIDGen{prefix: prefix}.NextID()
}

func (s *Service) isTrustedApp(login string) bool {
	_, ok := s.trustedApps[strings.ToLower(strings.TrimSpace(login))]
	return ok
}

func (s *Service) isBotActor(user forge.User) bool {
	login := strings.ToLower(strings.TrimSpace(user.Login))
	if login == "" {
		return false
	}
	return s.isTrustedApp(login)
}

func (s *Service) logInfo(ctx context.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.InfoContext(ctx, msg, args...)
	}
}

func (s *Service) logWarn(ctx context.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.WarnContext(ctx, msg, args...)
	}
}

func (s *Service) logError(ctx context.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.ErrorContext(ctx, msg, args...)
	}
}

// dryRunGateRunner simulates sandboxed verification commands when running in --dry-run
// without Docker, while still executing host diff/policy/protected-path/test-integrity/secret-scan checks.
type dryRunGateRunner struct{}

func (dryRunGateRunner) Run(ctx context.Context, spec gate.GateCommandSpec) (gate.GateCommandResult, error) {
	if err := ctx.Err(); err != nil {
		return gate.GateCommandResult{}, err
	}
	if spec.StepName == "red_to_green_run" {
		return gate.GateCommandResult{ExitCode: 1, Stderr: "dry-run simulated failing test on base_sha"}, nil
	}
	return gate.GateCommandResult{ExitCode: 0, Stdout: "dry-run simulated pass: " + strings.Join(spec.Command, " ")}, nil
}

func resolveModelTierForTask(repoCfg config.RepoConfig, contract *workflow.TaskContract, riskTier string) agentspecs.ModelTier {
	if !repoCfg.Execution.ModelRouting.Enabled {
		return normalizeTierFallback(repoCfg.Execution.DefaultModel, agentspecs.ModelTierStandard)
	}
	changeLabel := ""
	fileCount := 0
	if contract != nil {
		changeLabel = contract.ChangeLabel
		fileCount = len(contract.OwningPaths)
	}
	switch {
	case strings.EqualFold(riskTier, "high") || strings.EqualFold(riskTier, "critical"):
		return normalizeTierFallback(repoCfg.Execution.ModelRouting.HighRiskSecurity, agentspecs.ModelTierFrontier)
	case strings.EqualFold(changeLabel, "change:docs") || (strings.EqualFold(riskTier, "low") && fileCount <= 1):
		return normalizeTierFallback(repoCfg.Execution.ModelRouting.TrivialDocsDeps, agentspecs.ModelTierFast)
	default:
		return normalizeTierFallback(repoCfg.Execution.ModelRouting.Standard, agentspecs.ModelTierStandard)
	}
}

func normalizeTierFallback(raw string, def agentspecs.ModelTier) agentspecs.ModelTier {
	norm := agentspecs.NormalizeModelTier(raw)
	if agentspecs.IsValidModelTier(norm) {
		return norm
	}
	return def
}

func resolveModelRef(daemonCfg config.DaemonConfig, aliasOrTier string) string {
	key := strings.TrimSpace(aliasOrTier)
	if key == "" {
		key = string(agentspecs.ModelTierStandard)
	}
	if mapped, ok := daemonCfg.Models.Aliases[key]; ok && strings.TrimSpace(mapped) != "" {
		return strings.TrimSpace(mapped)
	}
	return key
}

func resolveBudgetCeilings(daemonCfg config.DaemonConfig, repoCfg config.RepoConfig, repoFullName, riskTier string) (taskCap, repoCap, globalCap float64) {
	taskCap = pickRiskTierBudget(daemonCfg.Budgets.DefaultMaxCostUSDPerTask, riskTier)
	repoTaskCap := pickRiskTierBudget(repoCfg.Execution.Budgets.MaxCostUSDPerTask, riskTier)
	if repoTaskCap > 0 && (taskCap == 0 || repoTaskCap < taskCap) {
		taskCap = repoTaskCap
	}

	repoCap = daemonCfg.Budgets.DefaultRepoMaxCostUSDPerDay
	for _, enrolled := range daemonCfg.EnrolledRepos {
		if strings.EqualFold(enrolled.Owner+"/"+enrolled.Name, repoFullName) && enrolled.MaxCostUSDPerDay > 0 {
			repoCap = enrolled.MaxCostUSDPerDay
			break
		}
	}
	if repoCfg.Execution.Budgets.MaxCostUSDPerDay > 0 && (repoCap == 0 || repoCfg.Execution.Budgets.MaxCostUSDPerDay < repoCap) {
		repoCap = repoCfg.Execution.Budgets.MaxCostUSDPerDay
	}

	globalCap = daemonCfg.Budgets.GlobalMaxCostUSDPerDay
	return taskCap, repoCap, globalCap
}

func pickRiskTierBudget(b config.RiskTieredBudget, riskTier string) float64 {
	switch strings.ToLower(strings.TrimSpace(riskTier)) {
	case "low":
		return b.Low
	case "high", "critical":
		return b.High
	default:
		if b.Medium > 0 {
			return b.Medium
		}
		return b.Low
	}
}

func estimateIssueRiskTier(contract *workflow.TaskContract) string {
	if contract == nil {
		return "medium"
	}
	if strings.EqualFold(contract.ChangeLabel, "change:docs") && len(contract.OwningPaths) <= 2 {
		return "low"
	}
	for _, pat := range contract.OwningPaths {
		lower := strings.ToLower(pat)
		if strings.Contains(lower, "auth") || strings.Contains(lower, "security") ||
			strings.Contains(lower, "migration") || strings.Contains(lower, "secret") {
			return "high"
		}
	}
	if len(contract.OwningPaths) > 4 {
		return "high"
	}
	return "medium"
}

func runFactoryGit(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultGitTimeout)
	defer cancel()

	// Literal leading hardened git flags satisfy Semgrep go-hardened-git-flags-reminder.
	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = agentruntime.HardenedGitEnv(env...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(secretclassifier.New().Redact(stderr.String()))
		if errText == "" {
			return stdout.Bytes(), err
		}
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, errText)
	}
	return stdout.Bytes(), nil
}

func isForgeNotFound(err error) bool {
	if err == nil {
		return false
	}
	if code, ok := extractHTTPStatus(err); ok && code == 404 {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

func isForge422(err error) bool {
	if err == nil {
		return false
	}
	code, ok := extractHTTPStatus(err)
	return ok && code == 422
}

type httpStatusError interface {
	StatusCode() int
}

func extractHTTPStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var stErr httpStatusError
	if errors.As(err, &stErr) {
		return stErr.StatusCode(), true
	}
	msg := err.Error()
	for _, pair := range []struct {
		sub  string
		code int
	}{
		{"status 404", 404},
		{"status 422", 422},
		{"status 429", 429},
		{"status 500", 500},
		{"status 502", 502},
		{"status 503", 503},
		{"status 504", 504},
	} {
		if strings.Contains(msg, pair.sub) {
			return pair.code, true
		}
	}
	return 0, false
}

func hasLabelFold(labels []string, target string) bool {
	for _, lbl := range labels {
		if strings.EqualFold(strings.TrimSpace(lbl), target) {
			return true
		}
	}
	return false
}
