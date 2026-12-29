package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/cache"
	"github.com/EdenExperiments/agentic-software-factory/internal/codeintel"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/triage"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/evidence"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

// EpisodeJobKind is the River job kind for factory execution episodes.
const EpisodeJobKind = "factory_episode"

// EpisodeJobArgs holds durable coordinates for a short River execution episode.
type EpisodeJobArgs struct {
	TaskID             string              `json:"task_id"`
	Repo               string              `json:"repo"`
	IssueNumber        int64               `json:"issue_number"`
	ClaimID            string              `json:"claim_id"`
	ClaimEpoch         int64               `json:"claim_epoch"`
	Lane               workflow.OriginLane `json:"lane"`
	Round              int                 `json:"round"`
	SnapshotHash       string              `json:"snapshot_hash"`
	OwningPaths        []string            `json:"owning_paths,omitempty"`
	ConfigSnapshotJSON json.RawMessage     `json:"config_snapshot_json,omitempty"`
}

// Kind implements river.JobArgs.
func (EpisodeJobArgs) Kind() string { return EpisodeJobKind }

// InsertOpts configures default River job retry and queue settings for transient_infra retries.
func (EpisodeJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 5,
	}
}

// EpisodeWorker executes EpisodeJobArgs jobs fetched by RiverHost.
type EpisodeWorker struct {
	river.WorkerDefaults[EpisodeJobArgs]
	svc *Service
}

// Work implements river.Worker[EpisodeJobArgs].
func (w *EpisodeWorker) Work(ctx context.Context, job *river.Job[EpisodeJobArgs]) error {
	if w == nil || w.svc == nil {
		return errors.New("episode worker service is nil")
	}
	err := w.svc.RunEpisode(ctx, job.Args)
	if err == nil {
		return nil
	}
	if workflow.ShouldRetryWithoutConsumingTier0(err) {
		return err
	}
	return river.JobCancel(err)
}

type episodeState struct {
	args              EpisodeJobArgs
	repo              forge.RepoID
	task              durable.Task
	repoMeta          forge.Repository
	repoCfg           config.RepoConfig
	issue             forge.Issue
	contract          *workflow.TaskContract
	riskTier          string
	modelTier         agentspecs.ModelTier
	modelRef          string
	adapterType       config.AdapterType
	adapter           agentruntime.AgentExecutionPort
	escalated         bool
	reservationID     string
	episodeResRunID   string
	currentRunID      string
	taskCapUSD        float64
	repoCapUSD        float64
	globalCapUSD      float64
	cacheLease        *cache.VolumeLease
	totalUsage        core.LLMUsage
	startedAt         time.Time
	laneTimeout       time.Duration
	lastGate          gate.GateReport
	lastArtifact      episodeArtifactPayload
	failureNote       string
	attemptsRun       int
	promptHash        string
	runCreds          []string
	reviewRounds      int
	lastVerdict       *reviewengine.ReviewVerdict
	reviewUsage       core.LLMUsage
	priorFindings     []reviewengine.Finding
	prevReviewHeadSHA string
}

type episodeArtifactPayload struct {
	BundleIngested  bool              `json:"bundle_ingested"`
	GateReport      gate.GateReport   `json:"gate_report"`
	Usage           core.LLMUsage     `json:"usage"`
	Watchdog        *watchdogSnapshot `json:"watchdog,omitempty"`
	Cancelled       bool              `json:"cancelled,omitempty"`
	NeedsHumanInput string            `json:"needs_human_input,omitempty"`
	InfraError      string            `json:"infra_error,omitempty"`
	PolicyError     string            `json:"policy_error,omitempty"`
	HeadSHA         string            `json:"head_sha,omitempty"`
	BaseSHA         string            `json:"base_sha,omitempty"`
	PristineDir     string            `json:"pristine_dir,omitempty"`
	PromptHash      string            `json:"prompt_hash,omitempty"`
	AddedTests      []string          `json:"added_tests,omitempty"`

	BundleDigest string                 `json:"bundle_digest,omitempty"`
	SkillDigests []evidence.SkillDigest `json:"skill_digests,omitempty"`
}

type watchdogSnapshot struct {
	Triggered    bool                        `json:"triggered"`
	Reason       agentruntime.WatchdogReason `json:"reason,omitempty"`
	Action       agentruntime.WatchdogAction `json:"action,omitempty"`
	ThreatRuleID string                      `json:"threat_rule_id,omitempty"`
	Summary      string                      `json:"summary,omitempty"`
}

type episodeCompletionMeta struct {
	Usage           core.LLMUsage     `json:"usage"`
	Watchdog        *watchdogSnapshot `json:"watchdog,omitempty"`
	Cancelled       bool              `json:"cancelled,omitempty"`
	NeedsHumanInput string            `json:"needs_human_input,omitempty"`
	PolicyError     string            `json:"policy_error,omitempty"`
	InfraError      string            `json:"infra_error,omitempty"`
	RunCred         string            `json:"-"`
}

type episodeWorkspaceMeta struct {
	BaseSHA        string `json:"base_sha"`
	HeadSHA        string `json:"head_sha,omitempty"`
	PristineDir    string `json:"pristine_dir"`
	OutputDir      string `json:"output_dir"`
	Prompt         string `json:"prompt"`
	StaticPref     string `json:"static_prefix"`
	PromptHash     string `json:"prompt_hash"`
	CacheKey       string `json:"cache_key"`
	GoModCacheDir  string `json:"go_mod_cache_dir,omitempty"`
	GoCacheSeedDir string `json:"go_cache_seed_dir,omitempty"`
	GoCacheDir     string `json:"go_cache_dir,omitempty"`

	SkillDigests []evidence.SkillDigest `json:"skill_digests,omitempty"`
}

type episodeRunSecretRegistrar interface {
	RegisterRunSecret(runID, name, literal string) error
}

type simpleReattacher interface {
	Reattach(ctx context.Context, handle agentruntime.RunHandle) error
}

type openCodeReattacher interface {
	Reattach(ctx context.Context, handle agentruntime.RunHandle, serverAuth string) error
}

// RunEpisode executes a single bounded factory episode with dual-slot leasing,
// 15s heartbeats, pre-write triage, step-memoized execution, watchdog, Tier-0 gate,
// 3-class taxonomy handling, and idempotent push/PR publication.
func (s *Service) RunEpisode(ctx context.Context, args EpisodeJobArgs) error {
	if err := ctx.Err(); err != nil {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "episode_ctx_cancelled", "episode context cancelled before start", err)
	}
	st, skip, err := s.initEpisodeState(ctx, args)
	if err != nil || skip {
		return err
	}
	defer s.cleanupEpisodeDeferred(st)

	adapterType, adapter, err := s.ResolveAdapterForLane(st.repoCfg, config.Lane(st.args.Lane))
	if err != nil {
		return s.handleTerminalEpisodeError(ctx, st, err)
	}
	st.adapterType = adapterType
	st.adapter = adapter

	if done, triageErr := s.runPreWriteTriageStage(ctx, st); triageErr != nil || done {
		return triageErr
	}

	stopSlotHB, err := s.acquireEpisodeSlotAndHeartbeat(ctx, st)
	if err != nil {
		return err
	}
	defer stopSlotHB()

	stopBudgetHB, err := s.reserveEpisodeBudgetAndHeartbeat(ctx, st)
	if err != nil {
		return s.handleTerminalEpisodeError(ctx, st, err)
	}
	defer stopBudgetHB()

	return s.executeEpisodeAttempts(ctx, st)
}

func (s *Service) initEpisodeState(ctx context.Context, args EpisodeJobArgs) (*episodeState, bool, error) {
	repo, err := forge.ParseRepoID(args.Repo)
	if err != nil {
		return nil, false, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "episode_invalid_repo", "invalid repository id", err)
	}
	task, err := s.backend.GetTask(ctx, args.TaskID)
	if err != nil {
		return nil, false, err
	}
	if task.ClaimEpoch != args.ClaimEpoch {
		return nil, true, nil
	}
	if task.Status == workflow.StateCancelling || task.Status == workflow.StateCancelled {
		s.finishCancelledEpisode(ctx, repo, task, args.ClaimID)
		return nil, true, nil
	}

	repoMeta, err := s.gitForge.GetRepository(ctx, repo)
	if err != nil {
		return nil, false, classifyForgeError(err, "get repository metadata")
	}
	defaultBranch := strings.TrimSpace(repoMeta.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	repoCfg, err := s.resolveEpisodeRepoConfig(ctx, repo, defaultBranch, args.ConfigSnapshotJSON)
	if err != nil {
		return nil, false, err
	}
	issue, err := s.workTracker.GetIssue(ctx, repo, args.IssueNumber)
	if err != nil {
		return nil, false, classifyForgeError(err, "get issue")
	}
	contract, err := workflow.ParseTaskContract(issue.Body, issue.Labels, workflow.ContractOptionsFromConfig(repoCfg.IssueContract))
	if err != nil {
		return nil, false, err
	}

	lane := config.Lane(args.Lane)
	if !config.IsValidLane(lane) {
		lane = config.LaneWriter
	}
	riskTier := estimateIssueRiskTier(contract)
	modelTier := resolveModelTierForTask(repoCfg, contract, riskTier)
	modelRef := resolveLaneModelRef(s.daemonCfg, repoCfg, lane, string(modelTier), true)
	laneTimeout := resolveLaneTimeout(repoCfg, lane)

	return &episodeState{
		args:        args,
		repo:        repo,
		task:        task,
		repoMeta:    repoMeta,
		repoCfg:     repoCfg,
		issue:       issue,
		contract:    contract,
		riskTier:    riskTier,
		modelTier:   modelTier,
		modelRef:    modelRef,
		startedAt:   s.clock.Now().UTC(),
		laneTimeout: laneTimeout,
	}, false, nil
}

func (s *Service) resolveEpisodeRepoConfig(ctx context.Context, repo forge.RepoID, defaultBranch string, snapshotJSON json.RawMessage) (config.RepoConfig, error) {
	if len(snapshotJSON) > 0 {
		snapCfg, err := config.UnmarshalRepoConfigSnapshot(snapshotJSON)
		if err != nil {
			return config.RepoConfig{}, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "episode_invalid_config_snapshot", "immutable /factory.yml claim snapshot failed verification", err)
		}
		return snapCfg, nil
	}
	rawYML, err := s.loadDefaultBranchFactoryYML(ctx, repo, defaultBranch)
	if err != nil {
		return config.RepoConfig{}, classifyForgeError(err, "load factory.yml")
	}
	return s.previewRepoConfig(repo.String(), rawYML), nil
}

func (s *Service) cleanupEpisodeDeferred(st *episodeState) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.tryWakeQueuedTasks(cleanupCtx, st.repo)
}

func (s *Service) runPreWriteTriageStage(ctx context.Context, st *episodeState) (bool, error) {
	if st.task.Status != workflow.StatePreWriteTriage {
		return false, nil
	}
	if stop, err := s.runPreWriteTriageCheck(ctx, st); stop || err != nil {
		return stop, err
	}
	return s.advancePastPreWriteTriage(ctx, st)
}

func (s *Service) runPreWriteTriageCheck(ctx context.Context, st *episodeState) (bool, error) {
	if isTriageSnapshotApproved(st) {
		return false, nil
	}
	clarifyMsg, pauseForHuman, err := s.evaluatePreWriteTriageDecision(ctx, st)
	if err != nil {
		return true, s.handleEpisodeClassifiedError(ctx, st, err)
	}
	if pauseForHuman {
		return true, s.pauseEpisodeForHumanInput(ctx, st, clarifyMsg)
	}
	return false, nil
}

func isTriageSnapshotApproved(st *episodeState) bool {
	return st.task.TriageApprovedSnapshotHash != nil && *st.task.TriageApprovedSnapshotHash == st.args.SnapshotHash
}

func (s *Service) evaluatePreWriteTriageDecision(ctx context.Context, st *episodeState) (string, bool, error) {
	if s.triageGate != nil {
		return s.evaluatePreWriteTriageGate(ctx, st)
	}
	if s.llmCompletion != nil && shouldRunLegacyPreWriteTriageLLM(st) {
		return s.evaluatePreWriteTriageLLM(ctx, st)
	}
	return "", false, nil
}

func shouldRunLegacyPreWriteTriageLLM(st *episodeState) bool {
	return st.repoCfg.IssueContract.Mode == "lightweight" ||
		riskMeetsFloor(st.riskTier, st.repoCfg.Execution.PreWriteTriage.RiskFloor)
}

func (s *Service) advancePastPreWriteTriage(ctx context.Context, st *episodeState) (bool, error) {
	tr, err := workflow.Transition(st.task.Status, workflow.EventTriagePassed, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return true, err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status: &tr.To,
	})
	if err != nil {
		return true, err
	}
	st.task = updated
	return false, nil
}

func (s *Service) evaluatePreWriteTriageLLM(ctx context.Context, st *episodeState) (string, bool, error) {
	model := resolveModelRef(s.daemonCfg, st.repoCfg.Execution.PreWriteTriage.Model)
	resp, err := s.llmCompletion.CompleteJSON(ctx, core.LLMCompletionRequest{
		ModelAlias:   model,
		SystemPrompt: "Assess task specification clarity. Return JSON {needs_human: bool, reason: string}.",
		UserPrompt:   agentspecs.FenceUntrusted("issue_body", st.issue.Body),
		RunID:        st.args.TaskID,
		RepoFullName: st.args.Repo,
		TaskKey:      fmt.Sprintf("%s#%d", st.args.Repo, st.args.IssueNumber),
		Pool:         core.BudgetPoolFactory,
		ClaimEpoch:   st.task.ClaimEpoch,
	})
	if err != nil {
		return "", false, err
	}
	s.metrics.RecordUsage(resp.Usage)
	st.totalUsage = addUsage(st.totalUsage, resp.Usage)

	var verdict struct {
		NeedsHuman bool   `json:"needs_human"`
		Reason     string `json:"reason"`
	}
	if uErr := json.Unmarshal(resp.RawJSON, &verdict); uErr == nil && verdict.NeedsHuman {
		return verdict.Reason, true, nil
	}
	if st.repoCfg.IssueContract.Mode == "lightweight" && !strings.EqualFold(st.riskTier, "low") {
		return "Lightweight task requires `/factory approve` before execution.", true, nil
	}
	return "", false, nil
}

func (s *Service) evaluatePreWriteTriageGate(ctx context.Context, st *episodeState) (string, bool, error) {
	enabled := st.repoCfg.Execution.PreWriteTriage.Enabled
	res, err := s.triageGate.Evaluate(ctx, triage.Request{
		RepoFullName:         st.args.Repo,
		TaskKey:              fmt.Sprintf("%s#%d", st.args.Repo, st.args.IssueNumber),
		RunID:                st.args.TaskID,
		ClaimEpoch:           st.task.ClaimEpoch,
		Mode:                 st.repoCfg.IssueContract.Mode,
		Enabled:              &enabled,
		RiskFloor:            st.repoCfg.Execution.PreWriteTriage.RiskFloor,
		EstimatedRiskTier:    st.riskTier,
		IssueSnapshotHash:    st.args.SnapshotHash,
		ApprovedSnapshotHash: stringValue(st.task.TriageApprovedSnapshotHash),
		ModelAlias:           resolveModelRef(s.daemonCfg, st.repoCfg.Execution.PreWriteTriage.Model),
		ProtectedPaths:       st.repoCfg.Quality.ProtectedPaths,
		Task:                 agentspecs.TaskSpecFromContract(int(st.issue.Number), st.issue.Title, st.issue.Body, st.contract, nil),
	})
	s.metrics.RecordUsage(res.Usage)
	st.totalUsage = addUsage(st.totalUsage, res.Usage)
	if err != nil {
		return "", false, err
	}
	if res.Decision == triage.DecisionNeedsHumanInput {
		return res.ClarificationSummary, true, nil
	}
	return "", false, nil
}

func (s *Service) pauseEpisodeForHumanInput(ctx context.Context, st *episodeState, msg string) error {
	ev := workflow.EventTriageNeedsHuman
	if st.task.Status == workflow.StateWriting {
		ev = workflow.EventAgentAmbiguityEscalation
	}
	tr, err := workflow.Transition(st.task.Status, ev, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status:           &tr.To,
		ClearActiveRunID: true,
	})
	if err != nil {
		return err
	}
	st.task = updated
	st.releaseCacheLease()
	s.settleOrReleaseEpisodeBudget(ctx, st, true)
	if st.args.ClaimID != "" {
		_, _ = s.backend.CompleteClaimCAS(ctx, st.args.ClaimID, st.task.ClaimEpoch)
	}
	s.syncIssueLabels(ctx, st.repo, st.issue.Number, tr.AddLabels, tr.RemoveLabels)
	req := ClarificationRequest{Reason: strings.TrimSpace(msg)}
	s.persistClarificationArtifact(ctx, st, req)
	_, _ = s.workTracker.UpsertMarkerComment(ctx, st.repo, st.issue.Number, statusMarker, FormatClarificationComment(req))
	s.logInfo(ctx, "episode paused for human input",
		"task_id", st.task.TaskID,
		"repo", st.args.Repo,
		"issue", st.issue.Number,
		"claim_epoch", st.task.ClaimEpoch,
		"from_state", string(tr.From),
		"to_state", string(tr.To),
	)
	return nil
}

func (s *Service) acquireEpisodeSlotAndHeartbeat(ctx context.Context, st *episodeState) (func(), error) {
	slotRunID := st.args.ClaimID
	if slotRunID == "" {
		slotRunID = st.task.TaskID
	}
	ttl := durable.DefaultSlotLeaseTTL
	_, err := s.backend.AcquireDualSlot(ctx, durable.SlotAcquireRequest{
		RunID:               slotRunID,
		Repo:                st.args.Repo,
		Lane:                config.Lane(st.args.Lane),
		TTL:                 ttl,
		MaxActiveContainers: s.daemonCfg.Concurrency.MaxActiveContainers,
		PerRepoMaxActive:    s.daemonCfg.Concurrency.PerRepoMaxActive,
	})
	if err != nil {
		return func() {}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "slot_acquire_failed", "failed to acquire container slot", err)
	}

	hbCtx, cancelHB := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(durable.DefaultSlotHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = s.backend.RenewLease(hbCtx, slotRunID, ttl)
			}
		}
	}()

	return func() {
		cancelHB()
		wg.Wait()
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer relCancel()
		_ = s.backend.ReleaseRunLeases(relCtx, slotRunID)
	}, nil
}

func (s *Service) reserveEpisodeBudgetAndHeartbeat(ctx context.Context, st *episodeState) (func(), error) {
	taskCap, repoCap, globalCap := resolveBudgetCeilings(s.daemonCfg, st.repoCfg, st.args.Repo, st.riskTier)
	st.taskCapUSD = taskCap
	st.repoCapUSD = repoCap
	st.globalCapUSD = globalCap
	amount := estimateLaneBudget(s.daemonCfg, st.repoCfg, config.Lane(st.args.Lane), st.riskTier)
	if amount <= 0 {
		amount = defaultPreflight
	}
	ttl := s.daemonCfg.Budgets.ReservationTTL.Std()
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}

	episodeResRunID := fmt.Sprintf("%s:e%d:r%d:%s", st.args.TaskID, st.task.ClaimEpoch, max(1, st.args.Round), st.args.Lane)
	st.episodeResRunID = episodeResRunID
	res, err := s.budget.Reserve(ctx, core.BudgetReserveRequest{
		RunID:             episodeResRunID,
		RepoFullName:      st.args.Repo,
		TaskKey:           fmt.Sprintf("%s#%d", st.args.Repo, st.args.IssueNumber),
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        st.task.ClaimEpoch,
		AmountUSD:         amount,
		TaskCapUSD:        taskCap,
		RepoDailyCapUSD:   repoCap,
		GlobalDailyCapUSD: globalCap,
		TTL:               ttl,
	})
	if err != nil {
		return func() {}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "budget_reserve_failed", "budget reserve RPC failed", err)
	}
	if !res.Allowed {
		return func() {}, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "budget_exhausted", "budget cap reached: "+res.Reason, nil)
	}
	st.reservationID = res.ReservationID
	s.maybeNotify80PctBudget(ctx, st, taskCap, res.RemainingUSD)

	renewer, canRenew := s.budget.(core.BudgetLeaseRenewer)
	if !canRenew {
		return func() {}, nil
	}

	hbCtx, cancelHB := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(durable.DefaultSlotHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = renewer.Renew(hbCtx, st.reservationID, st.task.ClaimEpoch, ttl)
			}
		}
	}()

	return func() {
		cancelHB()
		wg.Wait()
	}, nil
}

func (s *Service) maybeNotify80PctBudget(ctx context.Context, st *episodeState, taskCap, remainingUSD float64) {
	if taskCap <= 0 || remainingUSD <= 0 {
		return
	}
	if remainingUSD <= taskCap*0.20 {
		dedupKey := fmt.Sprintf("budget80:%s:%d:%s", st.args.Repo, st.args.IssueNumber, s.clock.Now().UTC().Format("2006-01-02"))
		_ = s.notifier.NotifyOnce(ctx, dedupKey, Notification{
			Event:   NotifyEventBudget80Pct,
			Repo:    st.args.Repo,
			TaskID:  st.args.TaskID,
			Issue:   st.args.IssueNumber,
			Title:   fmt.Sprintf("Budget >= 80%% used for %s#%d", st.args.Repo, st.args.IssueNumber),
			Message: fmt.Sprintf("Remaining budget $%.2f of $%.2f task cap", remainingUSD, taskCap),
		})
	}
}

func (s *Service) executeEpisodeAttempts(ctx context.Context, st *episodeState) error {
	maxTier0 := max(0, st.repoCfg.Quality.MaxTier0Retries)
	for {
		if err := s.checkEpisodeCancelled(ctx, st); err != nil {
			return err
		}

		attempt := st.task.Tier0Retries + 1
		st.attemptsRun = attempt
		runID, sessionScope := s.formatAttemptCoords(st, attempt)
		st.currentRunID = runID

		driver := &episodeDriver{
			svc:          s,
			st:           st,
			adapterType:  st.adapterType,
			adapter:      st.adapter,
			attempt:      attempt,
			sessionScope: sessionScope,
			resume:       attempt > 1 && !st.escalated,
		}
		epReq := durable.EpisodeRequest{
			RunID:       runID,
			TaskID:      st.task.TaskID,
			Repo:        st.task.Repo,
			IssueNumber: st.task.IssueNumber,
			ClaimEpoch:  st.task.ClaimEpoch,
			Lane:        config.Lane(st.args.Lane),
		}

		artRes, err := s.backend.ExecuteEpisode(ctx, driver, epReq)
		st.releaseCacheLease()
		if err != nil {
			return s.handleEpisodeClassifiedError(ctx, st, err)
		}

		done, loopErr := s.processAttemptArtifacts(ctx, st, artRes, maxTier0)
		if done {
			return loopErr
		}
	}
}

func (st *episodeState) releaseCacheLease() {
	if st.cacheLease != nil {
		_ = st.cacheLease.Release()
		st.cacheLease = nil
	}
}

func (s *Service) formatAttemptCoords(st *episodeState, attempt int) (runID, sessionScope string) {
	round := max(1, st.args.Round)
	lane := config.Lane(st.args.Lane)
	if !config.IsValidLane(lane) {
		lane = config.LaneWriter
	}
	scope, err := agentruntime.FormatSessionScope(st.args.Repo, st.args.IssueNumber, int(st.task.ClaimEpoch), round, lane)
	if err != nil {
		scope = agentruntime.CanonicalRunID(fmt.Sprintf("sess-%d-e%d-r%d", st.args.IssueNumber, st.task.ClaimEpoch, round))
	}
	id, err := agentruntime.FormatCanonicalRunID(st.args.Repo, st.args.IssueNumber, int(st.task.ClaimEpoch), round, lane, attempt)
	if err != nil {
		id = agentruntime.CanonicalRunID(fmt.Sprintf("%s-a%d", scope, attempt))
	}
	if st.escalated {
		return id.String() + "-esc", scope.String() + "-esc"
	}
	return id.String(), scope.String()
}

func (s *Service) checkEpisodeCancelled(ctx context.Context, st *episodeState) error {
	fresh, err := s.backend.GetTask(ctx, st.task.TaskID)
	if err != nil {
		return err
	}
	st.task = fresh
	if fresh.ClaimEpoch != st.args.ClaimEpoch {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "claim_epoch_superseded", "claim_epoch superseded", nil)
	}
	if fresh.Status == workflow.StateCancelling || fresh.Status == workflow.StateCancelled {
		s.settleOrReleaseEpisodeBudget(ctx, st, true)
		s.finishCancelledEpisode(ctx, st.repo, fresh, st.args.ClaimID)
		return errors.New("episode cancelled")
	}
	return nil
}

func (s *Service) processAttemptArtifacts(
	ctx context.Context,
	st *episodeState,
	artRes durable.EpisodeArtifactResult,
	maxTier0 int,
) (bool, error) {
	var payload episodeArtifactPayload
	if len(artRes.Metadata) > 0 {
		_ = json.Unmarshal(artRes.Metadata, &payload)
	}
	st.lastArtifact = payload
	st.lastGate = payload.GateReport
	if payload.PromptHash != "" {
		st.promptHash = payload.PromptHash
	}
	st.totalUsage = addUsage(st.totalUsage, payload.Usage)

	if payload.Cancelled {
		s.settleOrReleaseEpisodeBudget(ctx, st, true)
		s.finishCancelledEpisode(ctx, st.repo, st.task, st.args.ClaimID)
		return true, nil
	}
	if payload.NeedsHumanInput != "" {
		return true, s.pauseEpisodeForHumanInput(ctx, st, payload.NeedsHumanInput)
	}
	if payload.InfraError != "" {
		return true, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_transient_infra", payload.InfraError, nil)
	}
	if payload.PolicyError != "" {
		return true, s.handleTerminalEpisodeError(ctx, st, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "agent_terminal_policy", payload.PolicyError, nil))
	}
	if payload.Watchdog != nil && payload.Watchdog.Triggered {
		return s.handleWatchdogDecision(ctx, st, payload.Watchdog)
	}

	return s.transitionAndRouteTier0(ctx, st, payload, maxTier0)
}

func (s *Service) handleWatchdogDecision(ctx context.Context, st *episodeState, wd *watchdogSnapshot) (bool, error) {
	if wd.Action == agentruntime.WatchdogActionTerminatePolicy {
		code := "behavioral_threat_detected"
		if id := strings.TrimSpace(wd.ThreatRuleID); id != "" {
			code = "behavioral_threat_" + strings.ToLower(strings.ReplaceAll(id, "-", "_"))
		}
		return true, s.handleTerminalEpisodeError(ctx, st, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, code, wd.Summary, nil))
	}
	if wd.Action == agentruntime.WatchdogActionEscalateModel && !st.escalated {
		st.escalated = true
		st.modelTier = agentspecs.ModelTierFrontier
		st.modelRef = resolveModelRef(s.daemonCfg, string(agentspecs.ModelTierFrontier))
		st.failureNote = "TrajectoryWatchdog escalated to frontier: " + wd.Summary
		return false, nil
	}
	return true, s.pauseEpisodeForHumanInput(ctx, st, "Trajectory watchdog paused run: "+wd.Summary)
}

func (s *Service) transitionAndRouteTier0(
	ctx context.Context,
	st *episodeState,
	payload episodeArtifactPayload,
	maxTier0 int,
) (bool, error) {
	trGate, err := workflow.Transition(st.task.Status, workflow.EventBundleIngested, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return true, err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status: &trGate.To,
	})
	if err != nil {
		return true, err
	}
	st.task = updated

	switch payload.GateReport.Verdict {
	case gate.VerdictPassed:
		if s.prePushReviewer != nil && st.repoCfg.Review.Enabled {
			return s.runPrePushReviewAndRoute(ctx, st, payload)
		}
		return true, s.publishConvergedEpisode(ctx, st, payload)
	case gate.VerdictDeterministicGate:
		return s.handleTier0DeterministicFailure(ctx, st, payload.GateReport, maxTier0)
	case gate.VerdictTerminalPolicy:
		return true, s.handleTerminalEpisodeError(ctx, st, payload.GateReport.Err())
	default:
		return true, s.handleTerminalEpisodeError(ctx, st, payload.GateReport.Err())
	}
}

func (s *Service) runPrePushReviewAndRoute(
	ctx context.Context,
	st *episodeState,
	payload episodeArtifactPayload,
) (bool, error) {
	if err := s.transitionTier0Passed(ctx, st); err != nil {
		return true, err
	}
	round := st.reviewRounds + 1
	res, err := s.prePushReviewer.ReviewRound(ctx, factoryreview.RoundRequest{
		RepoFullName:     st.repo.String(),
		IssueNumber:      int(st.issue.Number),
		PRNumber:         intValuePtr(st.task.PRNumber),
		RepoDir:          payload.PristineDir,
		BaseSHA:          payload.BaseSHA,
		PrevHeadSHA:      st.prevReviewHeadSHA,
		HeadSHA:          payload.HeadSHA,
		Round:            round,
		ClaimEpoch:       st.task.ClaimEpoch,
		RunID:            st.currentRunID,
		TaskContractText: st.issue.Body,
		OwningPaths:      st.contract.OwningPaths,
		ChangeLabel:      st.contract.ChangeLabel,
		Gate:             payload.GateReport,
		ReviewConfig:     st.repoCfg.Review,
		WriterModel:      st.modelRef,
		LensModel:        resolveLaneModelRef(s.daemonCfg, st.repoCfg, config.LaneReviewer, "standard", false),
		CriticModel:      resolveLaneModelRef(s.daemonCfg, st.repoCfg, config.LaneCritic, "critic", false),
		PriorFindings:    st.priorFindings,
	})
	if err != nil {
		return true, s.handleEpisodeClassifiedError(ctx, st, err)
	}

	verdictCopy := res.Verdict
	st.lastVerdict = &verdictCopy
	st.reviewRounds = res.Round
	st.prevReviewHeadSHA = payload.HeadSHA
	st.priorFindings = reviewengine.CloneFindings(res.Verdict.Findings)
	st.reviewUsage = addUsage(st.reviewUsage, core.LLMUsage{
		InputTokens:      res.Verdict.Usage.InputTokens,
		OutputTokens:     res.Verdict.Usage.OutputTokens,
		CacheReadTokens:  res.Verdict.Usage.CachedTokens,
		CacheWriteTokens: res.Verdict.Usage.CacheWriteTokens,
		CostUSD:          res.Verdict.Usage.CostUSD,
	})

	if updated, casErr := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		ReviewRounds: &st.reviewRounds,
	}); casErr == nil {
		st.task = updated
	}

	switch res.Outcome {
	case factoryreview.OutcomeApproved:
		return true, s.publishConvergedEpisode(ctx, st, payload)
	case factoryreview.OutcomeSendBack:
		return s.handleReviewSendBack(ctx, st, res)
	case factoryreview.OutcomeNeedsAttention:
		return true, s.publishDraftNeedsAttentionEpisode(ctx, st, payload, res)
	default:
		return true, s.publishDraftNeedsAttentionEpisode(ctx, st, payload, res)
	}
}

func (s *Service) handleReviewSendBack(ctx context.Context, st *episodeState, res factoryreview.RoundResult) (bool, error) {
	trBack, err := workflow.Transition(st.task.Status, workflow.EventReviewSendBack, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return true, err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status: &trBack.To,
	})
	if err != nil {
		return true, err
	}
	st.task = updated

	trDispatch, err := workflow.Transition(st.task.Status, workflow.EventSendBackDispatch, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return true, err
	}
	updated, err = s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status: &trDispatch.To,
	})
	if err != nil {
		return true, err
	}
	st.task = updated
	st.failureNote = res.FeedbackSummary
	return false, nil
}

func intValuePtr(p *int64) int {
	if p == nil {
		return 0
	}
	return int(*p)
}

func (s *Service) handleTier0DeterministicFailure(
	ctx context.Context,
	st *episodeState,
	report gate.GateReport,
	maxTier0 int,
) (bool, error) {
	nextRetries := st.task.Tier0Retries + 1
	if nextRetries <= maxTier0 {
		trRetry, err := workflow.Transition(st.task.Status, workflow.EventTier0FailedRetriesLeft, workflow.TransitionContext{
			ClaimEpoch:  st.task.ClaimEpoch,
			OriginLane:  st.task.OriginLane,
			PendingLane: st.task.PendingLane,
		})
		if err != nil {
			return true, err
		}
		updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
			Status:       &trRetry.To,
			Tier0Retries: &nextRetries,
		})
		if err != nil {
			return true, err
		}
		st.task = updated
		st.failureNote = fmt.Sprintf("Tier-0 step %d (%s) failed: %s", report.FailedStep, report.FailureCode, report.FailureMessage)
		return false, nil
	}

	return true, s.exhaustTier0Retries(ctx, st, report, nextRetries)
}

func (s *Service) exhaustTier0Retries(
	ctx context.Context,
	st *episodeState,
	report gate.GateReport,
	nextRetries int,
) error {
	trEx, err := workflow.Transition(st.task.Status, workflow.EventTier0FailedRetriesExhausted, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
		HasOpenPR:   st.task.PRNumber != nil,
	})
	if err != nil {
		return err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status:           &trEx.To,
		Tier0Retries:     &nextRetries,
		ClearActiveRunID: true,
	})
	if err != nil {
		return err
	}
	st.task = updated
	s.settleOrReleaseEpisodeBudget(ctx, st, false)
	_, _ = s.backend.FailClaimCAS(ctx, st.args.ClaimID, st.task.ClaimEpoch)
	s.syncIssueLabels(ctx, st.repo, st.issue.Number, trEx.AddLabels, trEx.RemoveLabels)

	note := fmt.Sprintf("%s\n**Tier-0 retries exhausted (`%s`):** %s", statusMarker, report.FailureCode, report.FailureMessage)
	_, _ = s.workTracker.UpsertMarkerComment(ctx, st.repo, st.issue.Number, statusMarker, note)

	evType := NotifyEventFailed
	if trEx.To == workflow.StateNeedsAttention {
		evType = NotifyEventNeedsAttention
	}
	s.logWarn(ctx, "tier0 retries exhausted", "task_id", st.task.TaskID, "repo", st.args.Repo, "issue", st.issue.Number, "code", report.FailureCode)
	_ = s.notifier.Notify(ctx, Notification{
		Event:   evType,
		Repo:    st.args.Repo,
		TaskID:  st.task.TaskID,
		Issue:   st.issue.Number,
		Title:   fmt.Sprintf("Tier-0 gate exhausted for %s#%d", st.args.Repo, st.issue.Number),
		Message: report.FailureMessage,
	})
	return nil
}

func (s *Service) handleEpisodeClassifiedError(ctx context.Context, st *episodeState, err error) error {
	if workflow.ShouldRetryWithoutConsumingTier0(err) {
		return err
	}
	return s.handleTerminalEpisodeError(ctx, st, err)
}

func (s *Service) handleTerminalEpisodeError(ctx context.Context, st *episodeState, err error) error {
	tr, trErr := workflow.Transition(st.task.Status, workflow.EventTerminalPolicyOrBudget, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if trErr == nil {
		if updated, casErr := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
			Status:           &tr.To,
			ClearActiveRunID: true,
		}); casErr == nil {
			st.task = updated
		}
		s.syncIssueLabels(ctx, st.repo, st.issue.Number, tr.AddLabels, tr.RemoveLabels)
	}
	if st.reservationID != "" {
		_ = s.budget.Release(ctx, st.reservationID, st.task.ClaimEpoch)
	}
	_, _ = s.backend.FailClaimCAS(ctx, st.args.ClaimID, st.task.ClaimEpoch)

	msg := "terminal policy violation"
	if err != nil {
		msg = err.Error()
	}
	s.logError(ctx, "episode halted on terminal policy", "task_id", st.task.TaskID, "repo", st.args.Repo, "issue", st.issue.Number, "err", msg)
	body := fmt.Sprintf("%s\n**Halted (`terminal_policy`):** %s", statusMarker, msg)
	_, _ = s.workTracker.UpsertMarkerComment(ctx, st.repo, st.issue.Number, statusMarker, body)

	_ = s.notifier.Notify(ctx, Notification{
		Event:   NotifyEventFailed,
		Repo:    st.args.Repo,
		TaskID:  st.task.TaskID,
		Issue:   st.issue.Number,
		Title:   fmt.Sprintf("Task failed (terminal_policy) for %s#%d", st.args.Repo, st.issue.Number),
		Message: msg,
	})
	return nil
}

func (s *Service) finishCancelledEpisode(ctx context.Context, repo forge.RepoID, task durable.Task, claimID string) {
	if fresh, err := s.backend.GetTask(ctx, task.TaskID); err == nil {
		if fresh.ClaimEpoch != task.ClaimEpoch {
			return
		}
		task = fresh
	}
	if task.Status == workflow.StateCancelling {
		tr, err := workflow.Transition(task.Status, workflow.EventContainerStopped, workflow.TransitionContext{
			ClaimEpoch:  task.ClaimEpoch,
			OriginLane:  task.OriginLane,
			PendingLane: task.PendingLane,
		})
		if err == nil {
			if updated, casErr := s.backend.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
				Status:           &tr.To,
				ClearActiveRunID: true,
			}); casErr == nil {
				task = updated
			}
			s.cleanupCancelledEpochArtifacts(ctx, repo, task)
			s.syncIssueLabels(ctx, repo, task.IssueNumber, tr.AddLabels, tr.RemoveLabels)
		}
	}
	if claimID != "" {
		_, _ = s.backend.CancelClaimCAS(ctx, claimID, task.ClaimEpoch)
	}
}

func (s *Service) cleanupCancelledEpochArtifacts(ctx context.Context, repo forge.RepoID, task durable.Task) {
	if task.InitialReadySHA != nil {
		return
	}
	if task.PendingLane != "" && task.PendingLane != workflow.OriginLaneWriter {
		return
	}

	branch := stringValue(task.BranchName)
	pr, resolvedBranch := s.findCancelledEpochPR(ctx, repo, task, branch)
	if pr != nil && pr.Merged {
		return
	}
	s.closeUnmergedCancelledPR(ctx, repo, task.TaskID, pr)

	hasPushedRef := pr != nil || task.LastPushedSHA != nil || task.PendingPushSHA != nil
	if resolvedBranch != "" && hasPushedRef {
		if err := s.gitForge.DeleteBranch(ctx, repo, resolvedBranch); err != nil && !isForgeNotFound(err) {
			s.logWarn(ctx, "failed to delete branch during cancelled-epoch cleanup", "task_id", task.TaskID, "repo", repo.String(), "branch", resolvedBranch, "err", err)
		}
	}
}

func (s *Service) findCancelledEpochPR(
	ctx context.Context,
	repo forge.RepoID,
	task durable.Task,
	branch string,
) (*forge.PullRequest, string) {
	if task.PRNumber != nil {
		fetched, err := s.gitForge.GetPullRequest(ctx, repo, *task.PRNumber)
		if err == nil {
			if branch == "" {
				branch = strings.TrimSpace(fetched.HeadRef)
			}
			return &fetched, branch
		}
		if !isForgeNotFound(err) {
			s.logWarn(ctx, "failed to inspect PR during cancelled-epoch cleanup", "task_id", task.TaskID, "repo", repo.String(), "pr", *task.PRNumber, "err", err)
		}
		return nil, branch
	}
	if branch == "" || (task.LastPushedSHA == nil && task.PendingPushSHA == nil) {
		return nil, branch
	}
	found, err := s.gitForge.FindOpenPullRequestByHead(ctx, repo, repo.Owner+":"+branch)
	if err != nil && !isForgeNotFound(err) {
		s.logWarn(ctx, "failed to look up PR by head during cancelled-epoch cleanup", "task_id", task.TaskID, "repo", repo.String(), "branch", branch, "err", err)
	}
	return found, branch
}

func (s *Service) closeUnmergedCancelledPR(ctx context.Context, repo forge.RepoID, taskID string, pr *forge.PullRequest) {
	if pr == nil || pr.Merged || !strings.EqualFold(pr.State, "open") {
		return
	}
	if err := s.gitForge.ClosePullRequest(ctx, repo, pr.Number); err != nil && !isForgeNotFound(err) {
		s.logWarn(ctx, "failed to close PR during cancelled-epoch cleanup", "task_id", taskID, "repo", repo.String(), "pr", pr.Number, "err", err)
	}
}

func (s *Service) settleOrReleaseEpisodeBudget(ctx context.Context, st *episodeState, releaseIfZero bool) {
	if st.reservationID == "" {
		return
	}
	actualUSD := st.totalUsage.CostUSD + st.reviewUsage.CostUSD
	if releaseIfZero && actualUSD <= 0 {
		_ = s.budget.Release(ctx, st.reservationID, st.task.ClaimEpoch)
		return
	}
	resRunID := st.episodeResRunID
	if resRunID == "" {
		resRunID = st.args.TaskID
	}
	_ = s.budget.Settle(ctx, core.BudgetSettleRequest{
		ReservationID: st.reservationID,
		RunID:         resRunID,
		ClaimEpoch:    st.task.ClaimEpoch,
		ActualUSD:     actualUSD,
	})
}

// episodeDriver implements durable.AgentEpisodeDriver for re-entrant factory.run_steps execution.
type episodeDriver struct {
	svc          *Service
	st           *episodeState
	adapterType  config.AdapterType
	adapter      agentruntime.AgentExecutionPort
	attempt      int
	sessionScope string
	resume       bool
	mu           sync.Mutex
	runCred      string
}

func (d *episodeDriver) SupportsReattach() bool {
	return d.adapter.Capabilities().SupportsReattach
}

func (d *episodeDriver) PrepareWorkspace(ctx context.Context, req durable.EpisodeRequest) (durable.WorkspaceHandle, error) {
	mirrorDir := filepath.Join(d.svc.dataDir, "mirrors", d.st.repo.Owner, d.st.repo.Name+".git")
	baseSHA, headSHA, err := d.prepareMirrorAndSHAs(ctx, mirrorDir)
	if err != nil {
		return durable.WorkspaceHandle{}, err
	}

	workDir := filepath.Join(d.svc.dataDir, "work", req.RunID)
	pristineDir := filepath.Join(d.svc.dataDir, "pristine", req.RunID)
	outputDir := filepath.Join(d.svc.dataDir, "output", req.RunID)
	sessionDir := filepath.Join(d.svc.dataDir, "sessions", d.sessionScope)
	for _, dir := range []string{outputDir, sessionDir} {
		if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
			return durable.WorkspaceHandle{}, fmt.Errorf("create run dir %s: %w", dir, mkErr)
		}
	}

	if _, err := agentruntime.ProvisionWorkspace(ctx, agentruntime.ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: workDir,
		BaseSHA:   baseSHA,
		HeadSHA:   headSHA,
	}); err != nil {
		return durable.WorkspaceHandle{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "provision_workdir_failed", "failed to provision agent workspace", err)
	}
	if _, err := agentruntime.ProvisionWorkspace(ctx, agentruntime.ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   baseSHA,
		HeadSHA:   headSHA,
	}); err != nil {
		return durable.WorkspaceHandle{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "provision_pristine_failed", "failed to provision pristine clone", err)
	}

	goModCacheDir, goCacheSeedDir, goCacheDir, err := d.prepareRunGoCache(ctx, req.RunID, pristineDir, baseSHA, headSHA)
	if err != nil {
		return durable.WorkspaceHandle{}, err
	}

	rendered, err := d.buildAndArchivePrompt(ctx, req, mirrorDir, pristineDir, baseSHA)
	if err != nil {
		d.st.releaseCacheLease()
		return durable.WorkspaceHandle{}, err
	}
	skillDigests := computeRepoSkillDigestsViaOpenRoot(pristineDir, rendered.IncludedSkills)

	metaBytes, err := json.Marshal(episodeWorkspaceMeta{
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		PristineDir:    pristineDir,
		OutputDir:      outputDir,
		Prompt:         rendered.FullPrompt,
		StaticPref:     rendered.StaticPrefix,
		PromptHash:     rendered.PromptHash,
		CacheKey:       rendered.CacheKey,
		SkillDigests:   skillDigests,
		GoModCacheDir:  goModCacheDir,
		GoCacheSeedDir: goCacheSeedDir,
		GoCacheDir:     goCacheDir,
	})
	if err != nil {
		d.st.releaseCacheLease()
		return durable.WorkspaceHandle{}, err
	}
	return durable.WorkspaceHandle{
		WorkDir:    workDir,
		MirrorPath: mirrorDir,
		BaseSHA:    baseSHA,
		SessionDir: sessionDir,
		Metadata:   metaBytes,
	}, nil
}

func (d *episodeDriver) prepareMirrorAndSHAs(ctx context.Context, mirrorDir string) (baseSHA, headSHA string, err error) {
	defaultBranch := strings.TrimSpace(d.st.repoMeta.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if err := d.syncBareMirrorIfNeeded(ctx, mirrorDir, defaultBranch); err != nil {
		return "", "", err
	}
	baseSHA, err = resolveMirrorBaseSHA(ctx, mirrorDir, defaultBranch)
	if err != nil {
		return "", "", err
	}
	headSHA = d.resolvePRHeadSHA(ctx)
	return baseSHA, headSHA, nil
}

func (d *episodeDriver) syncBareMirrorIfNeeded(ctx context.Context, mirrorDir, defaultBranch string) error {
	cloneURL := strings.TrimSpace(d.st.repoMeta.CloneURL)
	if cloneURL == "" {
		if d.svc.dryRun {
			return ensureDryRunMirror(ctx, mirrorDir, defaultBranch)
		}
		if _, statErr := os.Stat(filepath.Join(mirrorDir, "HEAD")); statErr != nil {
			return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "mirror_missing", "bare mirror missing and repo clone_url is empty", statErr)
		}
		return nil
	}
	tok, hasProvider, tokErr := d.svc.resolveGitToken(ctx, d.st.repo)
	if !hasProvider {
		if err := agentruntime.EnsureBareMirror(ctx, mirrorDir, cloneURL, nil); err != nil {
			return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "mirror_sync_failed", "failed to sync bare mirror", err)
		}
		return nil
	}
	if tokErr != nil {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "github_token_failed", "failed to resolve github token", tokErr)
	}
	if strings.TrimSpace(tok) == "" {
		if err := agentruntime.EnsureBareMirror(ctx, mirrorDir, cloneURL, nil); err != nil {
			return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "mirror_sync_failed", "failed to sync bare mirror", err)
		}
		return nil
	}
	err := agentruntime.RunWithAskPass(ctx, tok, func(env []string) error {
		return agentruntime.EnsureBareMirror(ctx, mirrorDir, cloneURL, env)
	})
	if err != nil {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "mirror_sync_failed", "failed to sync bare mirror", err)
	}
	return nil
}

func resolveMirrorBaseSHA(ctx context.Context, mirrorDir, defaultBranch string) (string, error) {
	baseOut, err := runFactoryGit(ctx, mirrorDir, nil, "rev-parse", "--verify", "refs/heads/"+defaultBranch+"^{commit}")
	if err != nil {
		baseOut, err = runFactoryGit(ctx, mirrorDir, nil, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return "", workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "resolve_base_sha_failed", "failed to resolve base SHA from mirror", err)
		}
	}
	return strings.TrimSpace(string(baseOut)), nil
}

func (d *episodeDriver) resolvePRHeadSHA(ctx context.Context) string {
	if d.st.task.PRNumber == nil {
		return ""
	}
	pr, prErr := d.svc.gitForge.GetPullRequest(ctx, d.st.repo, *d.st.task.PRNumber)
	if prErr == nil && strings.TrimSpace(pr.HeadSHA) != "" {
		return strings.TrimSpace(pr.HeadSHA)
	}
	if d.st.task.LastPushedSHA != nil {
		return strings.TrimSpace(*d.st.task.LastPushedSHA)
	}
	return ""
}

func (d *episodeDriver) prepareRunGoCache(ctx context.Context, runID, pristineDir, baseSHA, headSHA string) (goModCacheDir, goCacheSeedDir, goCacheDir string, err error) {
	if d.svc.goCacheManager != nil {
		return d.prepareManagedGoCache(ctx, runID, pristineDir, baseSHA, headSHA)
	}
	if d.svc.goCacheSeedDir == "" {
		return d.svc.goModCacheDir, "", "", nil
	}
	runGoCache := filepath.Join(d.svc.dataDir, "gocache", runID)
	if err := os.MkdirAll(runGoCache, 0o750); err != nil {
		return "", "", "", err
	}
	if _, _, err := cache.CopyTreeNormalized(d.svc.goCacheSeedDir, runGoCache); err != nil {
		return "", "", "", err
	}
	return d.svc.goModCacheDir, d.svc.goCacheSeedDir, runGoCache, nil
}

func (d *episodeDriver) prepareManagedGoCache(ctx context.Context, runID, pristineDir, baseSHA, headSHA string) (goModCacheDir, goCacheSeedDir, goCacheDir string, err error) {
	toolchain := d.svc.goCacheToolchain
	if toolchain == "" {
		toolchain = "go1.27"
	}
	key := cache.CacheKey{
		Toolchain: toolchain,
		Repo:      d.st.repo.String(),
	}
	runGoCache := filepath.Join(d.svc.dataDir, "gocache", runID)
	if err := os.MkdirAll(runGoCache, 0o750); err != nil {
		return "", "", "", err
	}
	mounts, lease, err := d.svc.goCacheManager.PrepareRunMounts(ctx, key, runGoCache)
	if errors.Is(err, cache.ErrBaselineNotFound) && headSHA == "" {
		if _, popErr := d.svc.goCacheManager.PopulateBaseline(ctx, cache.PopulateBaselineRequest{
			Key:       key,
			Trust:     cache.TrustTrustedDefaultBranch,
			SourceDir: pristineDir,
			BaseSHA:   baseSHA,
		}); popErr != nil {
			d.svc.logWarn(ctx, "phase-1 baseline cache populate failed; continuing without managed cache", "repo", d.st.repo.String(), "err", popErr)
			return d.svc.goModCacheDir, d.svc.goCacheSeedDir, "", nil
		}
		mounts, lease, err = d.svc.goCacheManager.PrepareRunMounts(ctx, key, runGoCache)
	}
	if err != nil {
		if errors.Is(err, cache.ErrBaselineNotFound) {
			return d.svc.goModCacheDir, d.svc.goCacheSeedDir, "", nil
		}
		return "", "", "", workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "gocache_prepare_failed", "failed to prepare managed Go cache mounts", err)
	}
	d.st.cacheLease = lease
	return lease.GoModCacheDir(), lease.GoCacheBaselineDir(), mounts.EphemeralGoCache.Source, nil
}

func (d *episodeDriver) buildAndArchivePrompt(
	ctx context.Context,
	req durable.EpisodeRequest,
	mirrorDir, pristineDir, baseSHA string,
) (agentspecs.RenderedPrompt, error) {
	repoMap, err := codeintel.ExtractRepoMap(ctx, codeintel.ExtractRequest{
		RootDir:       pristineDir,
		BaseSHA:       baseSHA,
		OwningPaths:   d.st.contract.OwningPaths,
		HistorySource: mirrorHistorySource{mirrorDir: mirrorDir, baseSHA: baseSHA},
	})
	if err != nil {
		return agentspecs.RenderedPrompt{}, fmt.Errorf("extract repo map: %w", err)
	}

	skills := loadRepoSkillsViaOpenRoot(pristineDir)
	comments := d.loadTrustedIssueComments(ctx)
	taskSpec := agentspecs.TaskSpecFromContract(int(d.st.issue.Number), d.st.issue.Title, d.st.issue.Body, d.st.contract, comments)

	retryCtx := d.buildRetryContext()
	rendered, err := agentspecs.BuildWriterPrompt(agentspecs.WriterPromptRequest{
		Lane:         config.Lane(d.st.args.Lane),
		Tier:         d.st.modelTier,
		Task:         taskSpec,
		RepoMap:      repoMap,
		Skills:       skills,
		SkillInclude: d.st.repoCfg.Skills.Include,
		SkillExclude: d.st.repoCfg.Skills.Exclude,
		Retry:        retryCtx,
	})
	if err != nil {
		return agentspecs.RenderedPrompt{}, err
	}

	if err := d.persistPromptArtifacts(ctx, req.RunID, baseSHA, rendered); err != nil {
		return agentspecs.RenderedPrompt{}, err
	}
	return rendered, nil
}

func (d *episodeDriver) buildRetryContext() agentspecs.RetryContext {
	if d.attempt <= 1 && d.st.failureNote == "" {
		return agentspecs.RetryContext{}
	}
	maxTier0 := max(0, d.st.repoCfg.Quality.MaxTier0Retries)
	remRetries := max(0, (maxTier0+1)-d.attempt)
	remUSD := max(0, d.st.taskCapUSD-d.st.totalUsage.CostUSD)
	elapsed := d.svc.clock.Now().UTC().Sub(d.st.startedAt)
	remTime := max(0, d.st.laneTimeout-elapsed)
	return agentspecs.RetryContext{
		Attempt:          d.attempt,
		MaxAttempts:      maxTier0 + 1,
		RemainingRetries: remRetries,
		RemainingUSD:     remUSD,
		RemainingTime:    remTime,
		FailuresSummary:  d.st.failureNote,
	}
}

func (d *episodeDriver) loadTrustedIssueComments(ctx context.Context) []agentspecs.TaskComment {
	rawComments, err := d.svc.workTracker.ListIssueComments(ctx, d.st.repo, d.st.issue.Number)
	if err != nil {
		return nil
	}
	permCache := make(map[string]forge.PermissionLevel)
	var out []agentspecs.TaskComment
	for _, cm := range rawComments {
		if d.svc.isBotActor(cm.Author) || isFactoryMarkerComment(cm.Body) {
			continue
		}
		perm, pErr := d.svc.lookupCachedPerm(ctx, d.st.repo, cm.Author.Login, permCache)
		if pErr != nil || !perm.HasWriteAccess() {
			continue
		}
		out = append(out, agentspecs.TaskComment{
			Author: cm.Author.Login,
			Body:   cm.Body,
		})
	}
	return out
}

func (d *episodeDriver) persistPromptArtifacts(ctx context.Context, runID, baseSHA string, rendered agentspecs.RenderedPrompt) error {
	if d.svc.artifacts == nil {
		return nil
	}
	snapPayload, _ := json.Marshal(map[string]any{
		"repo":          d.st.repo.String(),
		"issue_number":  d.st.issue.Number,
		"title":         d.st.issue.Title,
		"body":          d.st.issue.Body,
		"labels":        d.st.issue.Labels,
		"snapshot_hash": d.st.args.SnapshotHash,
		"captured_at":   d.svc.clock.Now().UTC(),
	})
	if err := d.svc.artifacts.WriteArtifact(ctx, d.st.repo.String(), runID, "issue-snapshot.json", snapPayload); err != nil {
		return err
	}
	manifestPayload, _ := json.Marshal(map[string]any{
		"task_id":          d.st.task.TaskID,
		"run_id":           runID,
		"claim_epoch":      d.st.task.ClaimEpoch,
		"lane":             d.st.args.Lane,
		"adapter":          d.adapterType,
		"model":            d.st.modelRef,
		"model_tier":       d.st.modelTier,
		"base_sha":         baseSHA,
		"prompt_hash":      rendered.PromptHash,
		"cache_key":        rendered.CacheKey,
		"included_skills":  rendered.IncludedSkills,
		"estimated_tokens": rendered.EstimatedTokens,
	})
	return d.svc.artifacts.WriteArtifact(ctx, d.st.repo.String(), runID, "manifest.json", manifestPayload)
}

func (d *episodeDriver) LaunchAgent(ctx context.Context, req durable.EpisodeRequest, ws durable.WorkspaceHandle) (durable.AgentLaunchHandle, error) {
	var meta episodeWorkspaceMeta
	if len(ws.Metadata) > 0 {
		_ = json.Unmarshal(ws.Metadata, &meta)
	}
	runCred, err := d.registerLLMProxyRun(req.RunID)
	if err != nil {
		return durable.AgentLaunchHandle{}, err
	}

	if _, err := d.svc.backend.RecordRunStart(ctx, durable.RunStartParams{
		RunID:   req.RunID,
		TaskID:  req.TaskID,
		Lane:    string(req.Lane),
		Adapter: string(d.adapterType),
		Model:   d.st.modelRef,
		Status:  "running",
	}); err != nil {
		d.unregisterLLMProxyRun(req.RunID)
		return durable.AgentLaunchHandle{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "record_run_start_failed", "failed to record run start", err)
	}
	runIDCopy := req.RunID
	updatedTask, err := d.svc.backend.TransitionTaskCAS(ctx, d.st.task.TaskID, d.st.task.ClaimEpoch, durable.TaskUpdate{
		ActiveRunID: &runIDCopy,
	})
	if err != nil {
		d.unregisterLLMProxyRun(req.RunID)
		return durable.AgentLaunchHandle{}, err
	}
	d.st.task = updatedTask

	goModCacheDir := meta.GoModCacheDir
	if goModCacheDir == "" {
		goModCacheDir = d.svc.goModCacheDir
	}

	handle, err := d.adapter.Submit(ctx, agentruntime.RunRequest{
		RunID:         req.RunID,
		SessionScope:  d.sessionScope,
		RepoFullName:  req.Repo,
		TaskID:        req.TaskID,
		IssueNumber:   req.IssueNumber,
		ClaimEpoch:    req.ClaimEpoch,
		Round:         max(1, d.st.args.Round),
		Attempt:       d.attempt,
		Lane:          req.Lane,
		Scope:         agentruntime.RunScopeForLane(req.Lane, false),
		ReadOnly:      req.Lane == config.LaneReviewer || req.Lane == config.LanePRReview,
		Model:         d.st.modelRef,
		Image:         d.st.repoCfg.Sandbox.Image,
		WorkspaceDir:  ws.WorkDir,
		OutputDir:     meta.OutputDir,
		SessionDir:    ws.SessionDir,
		GoModCacheDir: goModCacheDir,
		GoCacheDir:    meta.GoCacheDir,
		Prompt:        meta.Prompt,
		SystemPrompt:  meta.StaticPref,
		LLMProxyURL:   d.svc.llmProxyURL,
		RunCred:       runCred,
		AllowedModels: []string{d.st.modelRef},
		ResumeSession: d.resume,
		Timeout:       d.st.laneTimeout,
	})
	if err != nil {
		d.unregisterLLMProxyRun(req.RunID)
		return durable.AgentLaunchHandle{}, classifyAgentSubmitError(err)
	}

	handleBytes, _ := json.Marshal(handle)
	return durable.AgentLaunchHandle{
		ContainerID: handle.ContainerID,
		SessionID:   handle.SessionID,
		Endpoint:    handle.Endpoint,
		Metadata:    handleBytes,
	}, nil
}

func (d *episodeDriver) registerLLMProxyRun(runID string) (string, error) {
	if d.svc.llmRegistry == nil {
		return "", nil
	}
	provider := inferProviderForModel(d.st.modelRef)
	cred, err := d.svc.llmRegistry.Register(llmproxy.RunSpec{
		RunID:             runID,
		RepoFullName:      d.st.repo.String(),
		TaskKey:           fmt.Sprintf("%s#%d", d.st.repo.String(), d.st.issue.Number),
		Pool:              core.BudgetPoolFactory,
		ReservationID:     d.st.reservationID,
		ClaimEpoch:        d.st.task.ClaimEpoch,
		Provider:          provider,
		Models:            []string{d.st.modelRef},
		Bridge:            llmproxy.BridgeWriter,
		MaxCostUSD:        d.st.taskCapUSD,
		MaxTokens:         d.st.repoCfg.Execution.Budgets.MaxTokensPerRun,
		TaskCapUSD:        d.st.taskCapUSD,
		RepoDailyCapUSD:   d.st.repoCapUSD,
		GlobalDailyCapUSD: d.st.globalCapUSD,
	})
	if err != nil {
		if errors.Is(err, llmproxy.ErrRunExists) {
			d.svc.llmRegistry.Unregister(runID)
			return d.registerLLMProxyRun(runID)
		}
		return "", err
	}
	d.mu.Lock()
	d.runCred = cred
	d.st.runCreds = append(d.st.runCreds, cred)
	d.mu.Unlock()
	if reg, ok := d.svc.artifacts.(episodeRunSecretRegistrar); ok {
		_ = reg.RegisterRunSecret(runID, "llmproxy_run_token", cred)
	}
	d.svc.notifier.RegisterLiteral("llmproxy_run_token", cred)
	return cred, nil
}

func (d *episodeDriver) unregisterLLMProxyRun(runID string) {
	if d.svc.llmRegistry != nil {
		d.svc.llmRegistry.Unregister(runID)
	}
}

func (d *episodeDriver) AwaitCompletion(
	ctx context.Context,
	req durable.EpisodeRequest,
	_ durable.WorkspaceHandle,
	launch durable.AgentLaunchHandle,
) (durable.AgentCompletionResult, error) {
	defer d.unregisterLLMProxyRun(req.RunID)

	if err := d.ensureAgentAttached(ctx, req.RunID, launch); err != nil {
		return durable.AgentCompletionResult{}, err
	}

	watchdog := agentruntime.NewTrajectoryWatchdog(agentruntime.WatchdogOptions{
		RunID:            req.RunID,
		Config:           d.st.repoCfg.Execution.TrajectoryWatchdog,
		MaxTokensPerRun:  d.st.repoCfg.Execution.Budgets.MaxTokensPerRun,
		MaxCostUSD:       d.st.taskCapUSD,
		CurrentTier:      string(d.st.modelTier),
		AlreadyEscalated: d.st.escalated,
		Cancel: func(cctx context.Context, id string) error {
			if d.svc.llmRegistry != nil {
				d.svc.llmRegistry.RevokeRun(id, "trajectory watchdog tripped")
			}
			return d.adapter.Cancel(cctx, id)
		},
	})

	streamErr := d.streamAndWatchRun(ctx, req.RunID, watchdog)
	if streamErr != nil {
		return durable.AgentCompletionResult{}, streamErr
	}

	status, err := d.adapter.Status(ctx, req.RunID)
	if err != nil {
		return durable.AgentCompletionResult{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_status_failed", "failed to query agent status", err)
	}

	usage := d.collectRunUsage(ctx, req.RunID)
	_, _ = d.svc.backend.RecordRunFinish(ctx, req.RunID, string(status.State), usage.CostUSD)

	meta := buildCompletionMeta(status, usage, watchdog.Decision())
	metaBytes, _ := json.Marshal(meta)
	usageBytes, _ := json.Marshal(usage)

	return durable.AgentCompletionResult{
		ExitCode:   status.ExitCode,
		BundlePath: status.BundlePath,
		UsageJSON:  usageBytes,
		Metadata:   metaBytes,
	}, nil
}

func (d *episodeDriver) ensureAgentAttached(ctx context.Context, runID string, launch durable.AgentLaunchHandle) error {
	_, err := d.adapter.Status(ctx, runID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, agentruntime.ErrRunNotFound) {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_status_error", "failed to inspect agent status", err)
	}
	var handle agentruntime.RunHandle
	if len(launch.Metadata) > 0 {
		_ = json.Unmarshal(launch.Metadata, &handle)
	}
	if handle.RunID == "" {
		handle.RunID = runID
		handle.ContainerID = launch.ContainerID
		handle.SessionID = launch.SessionID
		handle.Endpoint = launch.Endpoint
	}
	if oc, ok := d.adapter.(openCodeReattacher); ok {
		if rErr := oc.Reattach(ctx, handle, handle.ServerAuth); rErr != nil {
			return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_reattach_failed", "failed to reattach opencode container", rErr)
		}
		return nil
	}
	if sr, ok := d.adapter.(simpleReattacher); ok {
		if rErr := sr.Reattach(ctx, handle); rErr != nil {
			return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_reattach_failed", "failed to reattach agent run", rErr)
		}
		return nil
	}
	return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_run_missing", "agent run missing and adapter does not support reattach", err)
}

func (d *episodeDriver) streamAndWatchRun(ctx context.Context, runID string, watchdog *agentruntime.TrajectoryWatchdog) error {
	events, err := d.adapter.Stream(ctx, runID)
	if err != nil {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_stream_failed", "failed to open agent event stream", err)
	}

	var sw io.WriteCloser
	if d.svc.artifacts != nil {
		w, wErr := d.svc.artifacts.OpenWriter(ctx, d.st.repo.String(), runID, "stream.jsonl")
		if wErr == nil {
			sw = w
			defer func() { _ = sw.Close() }()
		}
	}

	for {
		select {
		case <-ctx.Done():
			return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "episode_ctx_done", "episode cancelled while streaming agent", ctx.Err())
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			watchdog.Observe(ctx, ev)
			writeStreamEventLine(sw, agentruntime.SanitizeStreamEvent(ev))
		}
	}
}

func writeStreamEventLine(w io.Writer, ev agentruntime.StreamEvent) {
	if w == nil {
		return
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = w.Write(append(b, '\n'))
}

func (d *episodeDriver) collectRunUsage(ctx context.Context, runID string) core.LLMUsage {
	var usage core.LLMUsage
	if rep, err := d.adapter.GetUsage(ctx, runID); err == nil {
		usage = rep.Usage
	}
	if d.svc.llmRegistry != nil {
		if meta, ok := d.svc.llmRegistry.Get(runID); ok && meta.TotalUsage.CostUSD > usage.CostUSD {
			usage = meta.TotalUsage
		}
	}
	d.svc.metrics.RecordUsage(usage)
	return usage
}

func buildCompletionMeta(status agentruntime.RunStatus, usage core.LLMUsage, dec agentruntime.WatchdogDecision) episodeCompletionMeta {
	meta := episodeCompletionMeta{Usage: usage}
	if dec.Triggered {
		snap := &watchdogSnapshot{
			Triggered: true,
			Reason:    dec.Reason,
			Action:    dec.Action,
			Summary:   dec.Summary,
		}
		if dec.Threat != nil {
			snap.ThreatRuleID = dec.Threat.RuleID
		}
		meta.Watchdog = snap
		return meta
	}
	switch status.State {
	case agentruntime.RunStateCancelled:
		meta.Cancelled = true
	case agentruntime.RunStateTimedOut:
		meta.InfraError = "agent execution timed out: " + status.Error
	case agentruntime.RunStateFailed:
		if msg, ok := extractNeedsHumanInput(status.Error); ok {
			meta.NeedsHumanInput = msg
			return meta
		}
		if strings.Contains(status.Error, string(workflow.ErrorClassTerminalPolicy)) ||
			strings.Contains(status.Error, "readonly_policy_violation") {
			meta.PolicyError = status.Error
		}
	case agentruntime.RunStateSucceeded:
		if msg, ok := extractNeedsHumanInput(status.Error); ok {
			meta.NeedsHumanInput = msg
		}
	case agentruntime.RunStatePending, agentruntime.RunStateStarting, agentruntime.RunStateRunning:
	}
	return meta
}

func (d *episodeDriver) CollectBundleAndArchive(
	ctx context.Context,
	req durable.EpisodeRequest,
	ws durable.WorkspaceHandle,
	completion durable.AgentCompletionResult,
) (durable.EpisodeArtifactResult, error) {
	var wsMeta episodeWorkspaceMeta
	if len(ws.Metadata) > 0 {
		_ = json.Unmarshal(ws.Metadata, &wsMeta)
	}
	var compMeta episodeCompletionMeta
	if len(completion.Metadata) > 0 {
		_ = json.Unmarshal(completion.Metadata, &compMeta)
	}

	if early, done := checkEarlyArtifactAbort(wsMeta, compMeta); done {
		return marshalArtifactResult("", "", early)
	}

	headSHA := resolveInitialArtifactHeadSHA(wsMeta)
	bundlePath := resolveBundlePath(completion.BundlePath, wsMeta.OutputDir)
	ingested, nextHeadSHA, earlyAbort, err := d.ingestAndAutoFixBundle(ctx, req.RunID, bundlePath, wsMeta, compMeta, headSHA)
	if err != nil {
		return durable.EpisodeArtifactResult{}, err
	}
	if earlyAbort != nil {
		return marshalArtifactResult(wsMeta.OutputDir, headSHA, *earlyAbort)
	}
	bundleDigest := evidence.ComputeSHA256Hex(nil)
	if ingested && bundlePath != "" {
		bundleDigest, err = computeFileSHA256ViaOpenRoot(bundlePath)
		if err != nil {
			return durable.EpisodeArtifactResult{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "bundle_digest_failed", "failed to hash git bundle", err)
		}
	}

	gateReport, err := d.runGateAndPersist(ctx, req, wsMeta, compMeta, nextHeadSHA)
	if err != nil {
		return durable.EpisodeArtifactResult{}, err
	}

	return marshalArtifactResult(wsMeta.OutputDir, nextHeadSHA, episodeArtifactPayload{
		BundleIngested: ingested,
		BundleDigest:   bundleDigest,
		SkillDigests:   wsMeta.SkillDigests,
		GateReport:     gateReport,
		Usage:          compMeta.Usage,
		BaseSHA:        wsMeta.BaseSHA,
		HeadSHA:        nextHeadSHA,
		PristineDir:    wsMeta.PristineDir,
		PromptHash:     wsMeta.PromptHash,
		AddedTests:     extractAddedTestNames(gateReport.Diff.RawDiff),
	})
}

func resolveInitialArtifactHeadSHA(wsMeta episodeWorkspaceMeta) string {
	if wsMeta.HeadSHA != "" {
		return wsMeta.HeadSHA
	}
	return wsMeta.BaseSHA
}

func resolveBundlePath(completionBundle, outputDir string) string {
	if p := strings.TrimSpace(completionBundle); p != "" {
		return p
	}
	if outputDir != "" {
		cand := filepath.Join(outputDir, "run.bundle")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

func (d *episodeDriver) ingestAndAutoFixBundle(
	ctx context.Context,
	runID, bundlePath string,
	wsMeta episodeWorkspaceMeta,
	compMeta episodeCompletionMeta,
	headSHA string,
) (bool, string, *episodeArtifactPayload, error) {
	if bundlePath == "" {
		return false, headSHA, nil, nil
	}
	ingestRes, err := agentruntime.IngestBundle(ctx, agentruntime.BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: wsMeta.PristineDir,
		BaseSHA:         wsMeta.BaseSHA,
		TargetRef:       "HEAD",
	})
	if err != nil {
		report := synthesizePolicyGateReport(err)
		d.persistGateArtifact(ctx, runID, report)
		return false, headSHA, &episodeArtifactPayload{
			GateReport:  report,
			Usage:       compMeta.Usage,
			PolicyError: err.Error(),
			BaseSHA:     wsMeta.BaseSHA,
			HeadSHA:     headSHA,
			PristineDir: wsMeta.PristineDir,
			PromptHash:  wsMeta.PromptHash,
		}, nil
	}
	nextHead := ingestRes.FetchHeadSHA

	fixRes, fixErr := d.svc.autoFixRunner.Run(ctx, agentruntime.AutoFixerRequest{
		Enabled:     d.st.repoCfg.Quality.AutoFixers.Enabled,
		RepoDir:     wsMeta.PristineDir,
		BaseSHA:     wsMeta.BaseSHA,
		HeadRef:     nextHead,
		Commands:    d.st.repoCfg.Quality.AutoFixers.Commands,
		ConfigPaths: []string{".golangci.yml", ".golangci.yaml", ".arch-lint.yml", ".go-arch-lint.yml"},
	})
	if fixErr != nil {
		return true, nextHead, nil, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "autofixer_exec_failed", "auto_fixers runner failed", fixErr)
	}
	if fixRes.Applied && fixRes.ResultSHA != "" {
		nextHead = fixRes.ResultSHA
	}
	return true, nextHead, nil, nil
}

func (d *episodeDriver) runGateAndPersist(
	ctx context.Context,
	req durable.EpisodeRequest,
	wsMeta episodeWorkspaceMeta,
	_ episodeCompletionMeta,
	headSHA string,
) (gate.GateReport, error) {
	activeClaims, err := d.svc.resolveOtherActiveClaims(ctx, d.st.repo.String(), d.st.issue.Number)
	if err != nil {
		return gate.GateReport{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "gate_claims_query_failed", "failed to load active claims for Tier-0", err)
	}

	gateRepoDir := wsMeta.PristineDir
	if wsMeta.PristineDir != "" {
		targetRef := headSHA
		if targetRef == "" {
			targetRef = wsMeta.BaseSHA
		}
		materializedDir := filepath.Join(d.svc.dataDir, "gate-work", req.RunID)
		if matErr := agentruntime.MaterializeReadOnlyWorktree(ctx, wsMeta.PristineDir, materializedDir, targetRef); matErr != nil {
			if workflow.ClassifyError(matErr) == workflow.ErrorClassTransientInfra {
				return gate.GateReport{}, matErr
			}
			var wfErr *workflow.WorkflowError
			if errors.As(matErr, &wfErr) {
				report := synthesizePolicyGateReport(matErr)
				d.svc.metrics.RecordTier0Outcome(d.attempt, false)
				d.persistGateArtifact(ctx, req.RunID, report)
				return report, nil
			}
			return gate.GateReport{}, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "materialize_gate_worktree_failed", "failed to materialize read-only worktree", matErr)
		}
		defer func() { _ = os.RemoveAll(materializedDir) }()
		gateRepoDir = materializedDir
	}

	goModCacheDir := wsMeta.GoModCacheDir
	if goModCacheDir == "" {
		goModCacheDir = d.svc.goModCacheDir
	}
	goCacheSeedDir := wsMeta.GoCacheSeedDir
	if goCacheSeedDir == "" {
		goCacheSeedDir = d.svc.goCacheSeedDir
	}

	taintCtx, approvals := d.resolveGateTaintAndApprovals(ctx)
	report, err := d.svc.gatePipeline.Run(ctx, gate.GateRequest{
		RunID:              req.RunID,
		RepoFullName:       d.st.repo.String(),
		TaskID:             d.st.task.TaskID,
		Lane:               req.Lane,
		RepoDir:            gateRepoDir,
		BaseSHA:            wsMeta.BaseSHA,
		HeadSHA:            headSHA,
		ChangeLabel:        d.st.contract.ChangeLabel,
		RiskTier:           d.st.riskTier,
		IsDependabotIntake: hasLabelFold(d.st.issue.Labels, workflow.LabelDependabot),
		HasAllowGateChange: hasLabelFold(d.st.issue.Labels, workflow.LabelAllowGateChange),
		Taint:              taintCtx,
		TaintApprovals:     approvals,
		OwningPaths:        d.st.contract.OwningPaths,
		ActiveClaims:       activeClaims,
		Config:             d.st.repoCfg,
		SandboxImage:       d.st.repoCfg.Sandbox.Image,
		GoModCacheDir:      goModCacheDir,
		GoCacheSeedDir:     goCacheSeedDir,
		GoCacheDir:         wsMeta.GoCacheDir,
		SecretLiterals:     slices.Clone(d.st.runCreds),
		Clock:              d.svc.clock.Now,
	})
	if err != nil {
		if workflow.ClassifyError(err) == workflow.ErrorClassTransientInfra {
			return gate.GateReport{}, err
		}
		report = synthesizePolicyGateReport(err)
	}
	d.svc.metrics.RecordTier0Outcome(d.attempt, report.Passed)
	d.persistGateArtifact(ctx, req.RunID, report)
	return report, nil
}

func (d *episodeDriver) resolveGateTaintAndApprovals(ctx context.Context) (workflow.TaintContext, []workflow.PrivilegedApproval) {
	var sources []workflow.TaintSource
	author := strings.TrimSpace(d.st.issue.Author.Login)
	if author != "" && !d.svc.isTrustedApp(author) {
		perm, err := d.svc.gitForge.GetUserPermission(ctx, d.st.repo, author)
		if err != nil || !workflow.ActorPermission(perm).HasWriteAccess() {
			sources = append(sources, workflow.TaintSource{
				Kind:             workflow.TaintOutsideText,
				Origin:           "issue_body",
				AuthorLogin:      author,
				AuthorPermission: workflow.ActorPermission(perm),
				Untrusted:        true,
			})
		}
	}
	taintCtx := workflow.NewTaintContext(sources...)
	if !taintCtx.HasOutsideText() || !hasLabelFold(d.st.issue.Labels, workflow.LabelAllowGateChange) {
		return taintCtx, nil
	}
	actors, err := d.svc.resolveLabelActors(ctx, d.st.repo, d.st.issue.Number)
	if err != nil {
		return taintCtx, nil
	}
	var approvals []workflow.PrivilegedApproval
	for _, ev := range actors {
		if strings.EqualFold(strings.TrimSpace(ev.Label), workflow.LabelAllowGateChange) {
			approvals = append(approvals, workflow.PrivilegedApproval{
				Action:       workflow.PrivilegedActionAllowGateChange,
				ActorLogin:   ev.ActorLogin,
				Permission:   ev.Permission,
				IsFactoryApp: ev.IsFactoryApp,
			})
		}
	}
	return taintCtx, approvals
}

func (d *episodeDriver) persistGateArtifact(ctx context.Context, runID string, report gate.GateReport) {
	if d.svc.artifacts == nil {
		return
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return
	}
	_ = d.svc.artifacts.WriteArtifact(ctx, d.st.repo.String(), runID, "tier0-gate.json", data)
}

func checkEarlyArtifactAbort(wsMeta episodeWorkspaceMeta, compMeta episodeCompletionMeta) (episodeArtifactPayload, bool) {
	base := episodeArtifactPayload{
		Usage:       compMeta.Usage,
		BaseSHA:     wsMeta.BaseSHA,
		PristineDir: wsMeta.PristineDir,
		PromptHash:  wsMeta.PromptHash,
	}
	if compMeta.Cancelled {
		base.Cancelled = true
		return base, true
	}
	if compMeta.NeedsHumanInput != "" {
		base.NeedsHumanInput = compMeta.NeedsHumanInput
		return base, true
	}
	if compMeta.InfraError != "" {
		base.InfraError = compMeta.InfraError
		return base, true
	}
	if compMeta.PolicyError != "" {
		base.PolicyError = compMeta.PolicyError
		return base, true
	}
	if compMeta.Watchdog != nil && compMeta.Watchdog.Triggered {
		base.Watchdog = compMeta.Watchdog
		return base, true
	}
	return episodeArtifactPayload{}, false
}

func marshalArtifactResult(archiveDir, commitSHA string, payload episodeArtifactPayload) (durable.EpisodeArtifactResult, error) {
	metaBytes, err := json.Marshal(payload)
	if err != nil {
		return durable.EpisodeArtifactResult{}, err
	}
	return durable.EpisodeArtifactResult{
		ArchiveDir: archiveDir,
		CommitSHA:  commitSHA,
		Metadata:   metaBytes,
	}, nil
}

func synthesizePolicyGateReport(err error) gate.GateReport {
	code := "terminal_policy_error"
	var wfErr *workflow.WorkflowError
	if errors.As(err, &wfErr) && wfErr.Code != "" {
		code = wfErr.Code
	}
	msg := "terminal policy check failed"
	if err != nil {
		msg = err.Error()
	}
	return gate.GateReport{
		Passed:         false,
		Verdict:        gate.VerdictTerminalPolicy,
		ErrorClass:     workflow.ErrorClassTerminalPolicy,
		FailureCode:    code,
		FailureMessage: msg,
	}
}

func loadRepoSkillsViaOpenRoot(repoDir string) []agentspecs.SkillDoc {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	entries, err := fs.ReadDir(root.FS(), "skills")
	if err != nil {
		return nil
	}

	var skills []agentspecs.SkillDoc
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		rel := path.Join("skills", entry.Name(), "SKILL.md")
		raw, rErr := root.ReadFile(rel)
		if rErr != nil {
			continue
		}
		doc, pErr := agentspecs.ParseSkillMarkdown(string(raw))
		if pErr != nil {
			continue
		}
		skills = append(skills, doc)
	}
	return skills
}

type mirrorHistorySource struct {
	mirrorDir string
	baseSHA   string
}

func (m mirrorHistorySource) RecentCommits(ctx context.Context, limit int) ([]codeintel.CommitRecord, error) {
	if strings.TrimSpace(m.mirrorDir) == "" || strings.TrimSpace(m.baseSHA) == "" {
		return nil, nil
	}
	out, err := runFactoryGit(ctx, m.mirrorDir, nil,
		"log", "--no-merges", "--max-count="+strconv.Itoa(max(1, limit)),
		"--format=%H%x00%s", "--numstat", m.baseSHA,
	)
	if err != nil {
		return nil, nil
	}
	return codeintel.ParseGitLogNumstat(string(out))
}

func ensureDryRunMirror(ctx context.Context, mirrorDir, defaultBranch string) error {
	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(mirrorDir, 0o750); err != nil {
		return err
	}
	if _, err := runFactoryGit(ctx, mirrorDir, nil, "init", "--bare"); err != nil {
		return err
	}
	seedDir, err := os.MkdirTemp("", "factory-dryrun-seed-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(seedDir) }()

	if _, err := runFactoryGit(ctx, seedDir, nil, "init"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("# Dry-Run Repository\n"), 0o600); err != nil {
		return err
	}
	if _, err := runFactoryGit(ctx, seedDir, nil, "add", "-A"); err != nil {
		return err
	}
	botEnv := []string{
		"GIT_AUTHOR_NAME=Factory Bot",
		"GIT_AUTHOR_EMAIL=factory-bot@users.noreply.github.com",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=Factory Bot",
		"GIT_COMMITTER_EMAIL=factory-bot@users.noreply.github.com",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	}
	if _, err := runFactoryGit(ctx, seedDir, botEnv, "commit", "--no-verify", "-m", "chore: dry-run seed"); err != nil {
		return err
	}
	if _, err := runFactoryGit(ctx, seedDir, nil, "push", "--", mirrorDir, "HEAD:refs/heads/"+defaultBranch); err != nil {
		return err
	}
	_, _ = runFactoryGit(ctx, mirrorDir, nil, "config", "--local", "uploadpack.allowReachableSHA1InWant", "true")
	return nil
}

func inferProviderForModel(model string) metering.Provider {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(lower, "openai/") || strings.HasPrefix(lower, "gpt"):
		return metering.ProviderOpenAI
	case strings.HasPrefix(lower, "google/") || strings.HasPrefix(lower, "gemini"):
		return metering.ProviderGoogle
	default:
		return metering.ProviderAnthropic
	}
}

func resolveLaneModelRef(daemonCfg config.DaemonConfig, repoCfg config.RepoConfig, lane config.Lane, fallbackAlias string, respectRouting bool) string {
	if !respectRouting || lane != config.LaneWriter || !repoCfg.Execution.ModelRouting.Enabled {
		if lc, ok := repoCfg.Execution.Lanes[lane]; ok && strings.TrimSpace(lc.Model) != "" {
			return resolveModelRef(daemonCfg, lc.Model)
		}
	}
	return resolveModelRef(daemonCfg, fallbackAlias)
}

func resolveLaneTimeout(repoCfg config.RepoConfig, lane config.Lane) time.Duration {
	if lc, ok := repoCfg.Execution.Lanes[lane]; ok && lc.Timeout.Std() > 0 {
		return lc.Timeout.Std()
	}
	return defaultLaneTimeout
}

func riskMeetsFloor(risk, floor string) bool {
	return riskRank(risk) >= riskRank(floor)
}

func riskRank(r string) int {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	default:
		return 1
	}
}

func classifyForgeError(err error, op string) error {
	if err == nil {
		return nil
	}
	if code, ok := extractHTTPStatus(err); ok && (code == 429 || code >= 500) {
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "forge_transient_error", op, err)
	}
	return err
}

func classifyAgentSubmitError(err error) error {
	if workflow.ClassifyError(err) == workflow.ErrorClassTransientInfra {
		return err
	}
	var wfErr *workflow.WorkflowError
	if errors.As(err, &wfErr) {
		return wfErr
	}
	return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "agent_submit_failed", "failed to submit agent run", err)
}

func addUsage(a, b core.LLMUsage) core.LLMUsage {
	return core.LLMUsage{
		InputTokens:      a.InputTokens + b.InputTokens,
		OutputTokens:     a.OutputTokens + b.OutputTokens,
		CacheReadTokens:  a.CacheReadTokens + b.CacheReadTokens,
		CacheWriteTokens: a.CacheWriteTokens + b.CacheWriteTokens,
		CostUSD:          a.CostUSD + b.CostUSD,
	}
}
