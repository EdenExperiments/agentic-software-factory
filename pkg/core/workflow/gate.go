package workflow

import (
	"context"
	"crypto/subtle"
	"fmt"
	"math"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// RepoVisibility represents a GitHub repository's visibility setting.
type RepoVisibility string

const (
	RepoVisibilityPrivate  RepoVisibility = "private"
	RepoVisibilityInternal RepoVisibility = "internal"
	RepoVisibilityPublic   RepoVisibility = "public"
)

// ActorPermission represents a GitHub collaborator's repository permission level.
type ActorPermission string

const (
	ActorPermissionAdmin    ActorPermission = "admin"
	ActorPermissionMaintain ActorPermission = "maintain"
	ActorPermissionWrite    ActorPermission = "write"
	ActorPermissionTriage   ActorPermission = "triage"
	ActorPermissionRead     ActorPermission = "read"
	ActorPermissionNone     ActorPermission = "none"
)

// HasWriteAccess reports whether the permission is >= write (rejecting triage/read/none).
func (p ActorPermission) HasWriteAccess() bool {
	switch p {
	case ActorPermissionAdmin, ActorPermissionMaintain, ActorPermissionWrite:
		return true
	case ActorPermissionTriage, ActorPermissionRead, ActorPermissionNone:
		return false
	default:
		return false
	}
}

// GateIssue describes the GitHub issue being evaluated by the 10-step Dispatch Gate.
type GateIssue struct {
	Number int
	Title  string
	Body   string
	Labels []string

	AuthorLogin      string
	AuthorPermission ActorPermission
	AuthorUntrusted  bool
}

// GateBlocker describes a native GitHub `blocked by` dependency's current state.
type GateBlocker struct {
	Repo        string
	IssueNumber int
	Closed      bool
	TaskState   State
	HasOpenPR   bool
}

// ActiveClaim represents an active task claim holding owning_paths locks in the same repo.
type ActiveClaim struct {
	TaskID      string
	OwningPaths []string
}

// LabelActorEvent records who applied a gate-relevant label on the issue timeline.
type LabelActorEvent struct {
	Label        string
	ActorLogin   string
	Permission   ActorPermission
	IsFactoryApp bool
}

// IntakeProvenance describes Dependabot / automated intake verification state.
type IntakeProvenance struct {
	HasActiveRecord bool
	RecordID        string
}

// TOCTOUHook performs additional fail-closed TOCTOU checks (e.g., Task 6.3a public-repo
// GraphQL userContentEdits + renamed timeline verification).
type TOCTOUHook func(ctx context.Context, input DispatchGateInput, snapshotHash string) error

// DispatchGateInput bundles all inputs and pure ports required by EvaluateDispatchGate.
type DispatchGateInput struct {
	RepoOwner            string
	RepoName             string
	RepoVisibility       RepoVisibility
	DaemonConfig         config.DaemonConfig
	RepoConfig           config.RepoConfig
	RawFactoryYML        []byte
	OpsState             core.OpsStatePort
	Budget               core.BudgetPort
	RunID                string
	ClaimEpoch           int64
	RiskTier             string // "low" | "medium" | "high"
	LaneEstimateUSD      float64
	Issue                GateIssue
	Blockers             []GateBlocker
	ActiveClaims         []ActiveClaim
	LabelActors          []LabelActorEvent
	TaintSources         []TaintSource
	PrivilegedActions    []PrivilegedAction
	PrivilegedApprovals  []PrivilegedApproval
	ExpectedSnapshotHash string
	TOCTOUHook           TOCTOUHook
	Intake               IntakeProvenance
}

// DispatchGateResult contains the outcome of EvaluateDispatchGate.
type DispatchGateResult struct {
	Allowed       bool
	Blocked       bool
	QueuedOverlap bool
	FailedStep    int
	Contract      *TaskContract
	SnapshotHash  string
	RepoConfig    config.RepoConfig
	Taint         TaintContext
}

// EvaluateDispatchGate runs the ordered 10-step fail-closed dispatch gate from
// docs/architecture/domain-and-config.md §5.
func EvaluateDispatchGate(ctx context.Context, in DispatchGateInput) (DispatchGateResult, error) {
	res := DispatchGateResult{RepoConfig: in.RepoConfig}

	if err := step1RepoEnrolledAndVisibility(in); err != nil {
		res.FailedStep = 1
		return res, err
	}
	if err := step2DaemonRunning(ctx, in); err != nil {
		res.FailedStep = 2
		return res, err
	}
	if err := step3BudgetAvailable(ctx, in); err != nil {
		res.FailedStep = 3
		return res, err
	}
	if err := step4ReadyAndHoldLabels(in.Issue.Labels); err != nil {
		res.FailedStep = 4
		return res, err
	}
	contract, err := step5TaskContract(in)
	if err != nil {
		res.FailedStep = 5
		return res, err
	}
	res.Contract = contract

	if err := step6BlockersMet(in); err != nil {
		res.FailedStep = 6
		res.Blocked = true
		return res, err
	}
	if err := step7OwningPathsDisjoint(in, contract); err != nil {
		res.FailedStep = 7
		res.QueuedOverlap = true
		return res, err
	}
	parsedCfg, err := step8RepoConfigValid(in)
	if err != nil {
		res.FailedStep = 8
		return res, err
	}
	res.RepoConfig = parsedCfg

	snapHash, taintCtx, err := step9TrustedActorsAndTOCTOU(ctx, in, res.RepoConfig)
	res.Taint = taintCtx
	if err != nil {
		res.FailedStep = 9
		return res, err
	}
	res.SnapshotHash = snapHash

	if err := step10IntakeProvenance(in, res.RepoConfig); err != nil {
		res.FailedStep = 10
		return res, err
	}

	res.Allowed = true
	return res, nil
}

func step1RepoEnrolledAndVisibility(in DispatchGateInput) error {
	if in.RepoVisibility == RepoVisibilityPublic && !in.DaemonConfig.GitHub.AllowPublicRepos {
		return NewWorkflowError(
			ErrorClassTerminalPolicy,
			"gate_public_repo_disallowed",
			"public repositories are rejected while github.allow_public_repos is false",
			nil,
		)
	}
	for _, repo := range in.DaemonConfig.EnrolledRepos {
		if strings.EqualFold(repo.Owner, in.RepoOwner) && strings.EqualFold(repo.Name, in.RepoName) {
			if !repo.Enabled {
				return NewWorkflowError(ErrorClassTerminalPolicy, "gate_repo_disabled", "repository is enrolled but disabled", nil)
			}
			return nil
		}
	}
	return NewWorkflowError(ErrorClassTerminalPolicy, "gate_repo_not_enrolled", "repository is not enrolled in factoryd.yaml", nil)
}

func step2DaemonRunning(ctx context.Context, in DispatchGateInput) error {
	if in.OpsState == nil {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_ops_state_missing", "OpsStatePort is required", nil)
	}
	state, err := in.OpsState.State(ctx)
	if err != nil {
		return NewWorkflowError(ErrorClassTransientInfra, "gate_ops_state_error", "failed to read daemon state", err)
	}
	if state != core.DaemonStateRunning {
		return NewWorkflowError(ErrorClassDeterministicGate, "gate_daemon_not_running", fmt.Sprintf("daemon state is %q, expected running", state), nil)
	}
	return nil
}

func step3BudgetAvailable(ctx context.Context, in DispatchGateInput) error {
	if in.Budget == nil {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_budget_port_missing", "BudgetPort is required", nil)
	}
	taskCap := selectRiskTieredCap(in.DaemonConfig.Budgets.DefaultMaxCostUSDPerTask, in.RiskTier)
	if repoTaskCap := selectRiskTieredCap(in.RepoConfig.Execution.Budgets.MaxCostUSDPerTask, in.RiskTier); repoTaskCap > 0 && repoTaskCap < taskCap {
		taskCap = repoTaskCap
	}
	amount := taskCap
	if in.LaneEstimateUSD > 0 && (amount == 0 || in.LaneEstimateUSD < amount) {
		amount = in.LaneEstimateUSD
	}
	repoCap := in.DaemonConfig.Budgets.DefaultRepoMaxCostUSDPerDay
	if in.RepoConfig.Execution.Budgets.MaxCostUSDPerDay > 0 && in.RepoConfig.Execution.Budgets.MaxCostUSDPerDay < repoCap {
		repoCap = in.RepoConfig.Execution.Budgets.MaxCostUSDPerDay
	}

	ok, err := in.Budget.CanReserve(ctx, core.BudgetReserveRequest{
		RunID:             in.RunID,
		RepoFullName:      in.RepoOwner + "/" + in.RepoName,
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        in.ClaimEpoch,
		AmountUSD:         amount,
		TaskCapUSD:        taskCap,
		RepoDailyCapUSD:   repoCap,
		GlobalDailyCapUSD: in.DaemonConfig.Budgets.GlobalMaxCostUSDPerDay,
		TTL:               in.DaemonConfig.Budgets.ReservationTTL.Std(),
	})
	if err != nil {
		return NewWorkflowError(ErrorClassTransientInfra, "gate_budget_check_error", "failed to check budget availability", err)
	}
	if !ok {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_budget_exhausted", "budget ceiling reached; cannot reserve", nil)
	}
	return nil
}

func selectRiskTieredCap(b config.RiskTieredBudget, tier string) float64 {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "low":
		return b.Low
	case "high":
		return b.High
	default:
		if b.Medium > 0 {
			return b.Medium
		}
		return math.Max(b.Low, 0)
	}
}

func step4ReadyAndHoldLabels(labels []string) error {
	hasReady := false
	for _, raw := range labels {
		lbl := strings.ToLower(strings.TrimSpace(raw))
		if lbl == LabelReady {
			hasReady = true
			continue
		}
		if isHoldOrTerminalLabel(lbl) {
			return NewWorkflowError(ErrorClassDeterministicGate, "gate_hold_label_present", fmt.Sprintf("blocking label %q is present", raw), nil)
		}
	}
	if !hasReady {
		return NewWorkflowError(ErrorClassDeterministicGate, "gate_missing_ready_label", "factory:ready label is required", nil)
	}
	return nil
}

func isHoldOrTerminalLabel(lbl string) bool {
	switch lbl {
	case LabelInProgress, LabelReadyForReview, LabelNeedsClarification, LabelNeedsAttention, LabelPaused:
		return true
	default:
		return false
	}
}

func step5TaskContract(in DispatchGateInput) (*TaskContract, error) {
	opts := ContractOptionsFromConfig(in.RepoConfig.IssueContract)
	if normalizeContractMode(opts.Mode) == ContractModeLightweight && !in.RepoConfig.Execution.PreWriteTriage.Enabled {
		return nil, NewWorkflowError(
			ErrorClassTerminalPolicy,
			"gate_lightweight_without_triage",
			"issue_contract.mode=lightweight requires execution.pre_write_triage.enabled=true",
			nil,
		)
	}
	return ParseTaskContract(in.Issue.Body, in.Issue.Labels, opts)
}

func step6BlockersMet(in DispatchGateInput) error {
	var openBlockers []GateBlocker
	for _, b := range in.Blockers {
		if !b.Closed {
			openBlockers = append(openBlockers, b)
		}
	}
	if len(openBlockers) == 0 {
		return nil
	}
	if strings.EqualFold(in.RepoConfig.Branching.Mode, "stacked") && len(openBlockers) == 1 {
		parent := openBlockers[0]
		if parent.TaskState == StateReadyForReview && parent.HasOpenPR {
			return nil
		}
	}
	return NewWorkflowError(
		ErrorClassDeterministicGate,
		"gate_open_blockers",
		fmt.Sprintf("task has %d unresolved blocker(s)", len(openBlockers)),
		nil,
	)
}

func step7OwningPathsDisjoint(in DispatchGateInput, contract *TaskContract) error {
	if in.DaemonConfig.Concurrency.PerRepoMaxActive <= 1 {
		return nil
	}
	if contract == nil || len(contract.OwningPaths) == 0 {
		return nil
	}
	for _, claim := range in.ActiveClaims {
		if overlap, pairs := OwningPathsOverlap(contract.OwningPaths, claim.OwningPaths); overlap {
			return NewWorkflowError(
				ErrorClassDeterministicGate,
				"gate_owning_paths_overlap",
				fmt.Sprintf("owning_paths overlap active claim %s (%s <-> %s)", claim.TaskID, pairs[0].Left, pairs[0].Right),
				nil,
			)
		}
	}
	return nil
}

func step8RepoConfigValid(in DispatchGateInput) (config.RepoConfig, error) {
	cfg := in.RepoConfig
	if len(in.RawFactoryYML) > 0 {
		parsed, err := config.ParseRepoConfig(in.RawFactoryYML)
		if err != nil {
			return cfg, NewWorkflowError(ErrorClassDeterministicGate, "gate_invalid_factory_yml", "invalid /factory.yml", err)
		}
		clamped, err := config.ClampRepoConfig(in.DaemonConfig, in.RepoOwner+"/"+in.RepoName, parsed)
		if err != nil {
			return cfg, NewWorkflowError(ErrorClassTerminalPolicy, "gate_clamped_factory_yml_violation", "clamped /factory.yml failed policy check", err)
		}
		return clamped, nil
	}
	if err := validateSandboxImagePolicy(cfg.Sandbox.Image, in.DaemonConfig.Sandbox); err != nil {
		return cfg, err
	}
	if cfg.Review.ExternalPRs.RunTier0Tests {
		rt := strings.ToLower(strings.TrimSpace(in.DaemonConfig.Sandbox.PathARuntime))
		if rt != "runsc" && rt != "rootless" {
			return cfg, NewWorkflowError(
				ErrorClassTerminalPolicy,
				"gate_unsafe_path_a_runtime",
				fmt.Sprintf("review.external_prs.run_tier0_tests requires path_a_runtime runsc or rootless, got %q", in.DaemonConfig.Sandbox.PathARuntime),
				nil,
			)
		}
	}
	return cfg, nil
}

func validateSandboxImagePolicy(image string, policy config.DaemonSandboxConfig) error {
	img := strings.TrimSpace(image)
	if img == "" {
		return nil
	}
	if policy.RequireDigestPinning && !strings.Contains(img, "@sha256:") {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_image_not_digest_pinned", "sandbox.image must be @sha256 digest-pinned", nil)
	}
	if len(policy.AllowedImagePrefixes) > 0 && !matchesAnyPrefix(img, policy.AllowedImagePrefixes) {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_image_prefix_disallowed", fmt.Sprintf("sandbox.image %q is not in allowed_image_prefixes", img), nil)
	}
	return nil
}

func matchesAnyPrefix(val string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(val, p) {
			return true
		}
	}
	return false
}

func step9TrustedActorsAndTOCTOU(ctx context.Context, in DispatchGateInput, cfg config.RepoConfig) (string, TaintContext, error) {
	taintCtx := collectDispatchTaintContext(in)
	if err := verifyTrustedLabelActors(in.Issue.Labels, in.LabelActors); err != nil {
		return "", taintCtx, err
	}
	actions := collectDispatchPrivilegedActions(in, cfg)
	approvals := collectDispatchPrivilegedApprovals(in)
	if err := CheckTaintedPrivilegedActions(taintCtx, actions, approvals); err != nil {
		return "", taintCtx, err
	}
	snapHash := SnapshotHash(in.Issue.Title, in.Issue.Body)
	if in.ExpectedSnapshotHash != "" {
		if subtle.ConstantTimeCompare([]byte(snapHash), []byte(in.ExpectedSnapshotHash)) != 1 {
			return "", taintCtx, NewWorkflowError(ErrorClassTerminalPolicy, "gate_toctou_snapshot_mismatch", "issue title/body modified since snapshot lock", nil)
		}
	}
	if in.TOCTOUHook != nil {
		if err := in.TOCTOUHook(ctx, in, snapHash); err != nil {
			return "", taintCtx, NewWorkflowError(ErrorClassTerminalPolicy, "gate_toctou_hook_failed", "TOCTOU verification hook failed", err)
		}
	}
	return snapHash, taintCtx, nil
}

func verifyTrustedLabelActors(issueLabels []string, actors []LabelActorEvent) error {
	actorByLabel := make(map[string]LabelActorEvent, len(actors))
	for _, ev := range actors {
		actorByLabel[strings.ToLower(strings.TrimSpace(ev.Label))] = ev
	}
	for _, raw := range issueLabels {
		lbl := strings.ToLower(strings.TrimSpace(raw))
		if !isPrivilegedLabel(lbl) {
			continue
		}
		ev, ok := actorByLabel[lbl]
		if !ok {
			return NewWorkflowError(ErrorClassTerminalPolicy, "gate_missing_label_provenance", fmt.Sprintf("no timeline actor found for privileged label %q", raw), nil)
		}
		if !ev.IsFactoryApp && !ev.Permission.HasWriteAccess() {
			return NewWorkflowError(ErrorClassTerminalPolicy, "gate_untrusted_label_actor", fmt.Sprintf("label %q applied by %q with insufficient permission %q", raw, ev.ActorLogin, ev.Permission), nil)
		}
	}
	return nil
}

func isPrivilegedLabel(lbl string) bool {
	if strings.HasPrefix(lbl, "change:") {
		return true
	}
	switch lbl {
	case LabelReady, LabelAllowGateChange, LabelAllowNewDeps:
		return true
	default:
		return false
	}
}

func step10IntakeProvenance(in DispatchGateInput, cfg config.RepoConfig) error {
	autoDispatched := false
	for _, raw := range in.Issue.Labels {
		if strings.EqualFold(strings.TrimSpace(raw), LabelAutoDispatched) {
			autoDispatched = true
			break
		}
	}
	if !autoDispatched {
		return nil
	}
	if !cfg.Intake.Dependabot.AutoDispatch {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_auto_dispatch_disabled", "factory:auto-dispatched rejected while intake.dependabot.auto_dispatch is false", nil)
	}
	if !in.Intake.HasActiveRecord {
		return NewWorkflowError(ErrorClassTerminalPolicy, "gate_missing_intake_record", "factory:auto-dispatched requires an active factory.intake_records entry", nil)
	}
	return nil
}
