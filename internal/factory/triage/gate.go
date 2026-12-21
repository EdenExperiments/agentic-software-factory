package triage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const costFloatEpsilon = 1e-9

// Gate executes the $0.05 1-shot Pre-Write Ambiguity Triage Gate and opt-in
// lightweight Spec Enrichment via pkg/core.LLMCompletionPort.
type Gate struct {
	llm core.LLMCompletionPort
	cfg Config
}

// NewGate constructs a triage Gate with safe defaults and a hard $0.05 per-call ceiling.
func NewGate(llm core.LLMCompletionPort, cfg Config) (*Gate, error) {
	if llm == nil {
		return nil, fmt.Errorf("%w: llm completion port must not be nil", ErrInvalidRequest)
	}
	if cfg.MaxCostUSD < 0 || math.IsNaN(cfg.MaxCostUSD) || math.IsInf(cfg.MaxCostUSD, 0) {
		return nil, fmt.Errorf("%w: max_cost_usd must be finite and non-negative", ErrInvalidRequest)
	}
	if cfg.MaxCostUSD == 0 || cfg.MaxCostUSD > DefaultMaxCostUSD {
		cfg.MaxCostUSD = DefaultMaxCostUSD
	}
	cfg.DefaultModelAlias = strings.TrimSpace(cfg.DefaultModelAlias)
	if cfg.DefaultModelAlias == "" {
		cfg.DefaultModelAlias = DefaultModelAlias
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.LightweightMaxTokens <= 0 {
		cfg.LightweightMaxTokens = DefaultLightweightMaxTokens
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Gate{llm: llm, cfg: cfg}, nil
}

// Evaluate runs Pre-Write Ambiguity Triage (mode=form|strict) or opt-in
// lightweight Spec Enrichment (mode=lightweight). Non-lightweight modes never
// synthesize owning_paths or acceptance criteria.
func (g *Gate) Evaluate(ctx context.Context, req Request) (Result, error) {
	mode, issueHash, skip, budgetCap, err := g.prepareEvaluation(req)
	if err != nil {
		return Result{Decision: DecisionNeedsHumanInput, Mode: mode, IssueSnapshotHash: issueHash}, err
	}
	if skip != nil {
		return *skip, nil
	}

	promptReq := agentspecs.TriagePromptRequest{
		Lane:                config.LaneWriter,
		Tier:                agentspecs.ModelTierFast,
		Mode:                mode,
		RiskFloor:           req.RiskFloor,
		AllowedChangeLabels: req.AllowedChangeLabels,
		Task:                req.Task,
		RepoMap:             req.RepoMap,
		Skills:              req.Skills,
		SkillInclude:        req.SkillInclude,
		SkillExclude:        req.SkillExclude,
	}

	if mode == agentspecs.TriageModeLightweight {
		return g.evaluateLightweight(ctx, req, promptReq, issueHash, budgetCap)
	}
	return g.evaluatePreWrite(ctx, req, promptReq, mode, issueHash, budgetCap)
}

func (g *Gate) prepareEvaluation(req Request) (mode, issueHash string, skip *Result, budgetCap float64, err error) {
	if g == nil || g.llm == nil {
		return "", "", nil, 0, fmt.Errorf("%w: gate is not initialized", ErrInvalidRequest)
	}
	mode = normalizeMode(req.Mode)
	if !isSupportedMode(mode) {
		return mode, "", nil, 0, workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_invalid_mode",
			fmt.Sprintf("unsupported issue_contract.mode %q", req.Mode), ErrInvalidRequest)
	}
	enabled := g.effectiveEnabled(req)
	if mode == agentspecs.TriageModeLightweight && !enabled {
		return mode, "", nil, 0, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "triage_lightweight_disabled",
			ErrLightweightWithoutTriage.Error(), ErrLightweightWithoutTriage)
	}
	issueHash = strings.TrimSpace(req.IssueSnapshotHash)
	if issueHash == "" {
		issueHash = workflow.SnapshotHash(req.Task.Title, req.Task.Body)
	}
	if approved := strings.TrimSpace(req.ApprovedSnapshotHash); approved != "" && approved == issueHash {
		return mode, issueHash, &Result{
			Decision:          DecisionProceed,
			Mode:              mode,
			Skipped:           true,
			SkipReason:        "approved_snapshot_match",
			IssueSnapshotHash: issueHash,
		}, 0, nil
	}
	if !enabled {
		return mode, issueHash, &Result{
			Decision:          DecisionProceed,
			Mode:              mode,
			Skipped:           true,
			SkipReason:        "triage_disabled",
			IssueSnapshotHash: issueHash,
		}, 0, nil
	}
	budgetCap, err = g.resolveBudgetCap(req)
	if err != nil {
		return mode, issueHash, nil, 0, err
	}
	return mode, issueHash, nil, budgetCap, nil
}

func (g *Gate) effectiveEnabled(req Request) bool {
	if req.Enabled != nil {
		return *req.Enabled
	}
	if g.cfg.Enabled != nil {
		return *g.cfg.Enabled
	}
	return true
}

func (g *Gate) resolveBudgetCap(req Request) (float64, error) {
	capUSD := g.cfg.MaxCostUSD
	if req.MaxCostUSD < 0 || math.IsNaN(req.MaxCostUSD) || math.IsInf(req.MaxCostUSD, 0) {
		return 0, workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_invalid_budget",
			"request max_cost_usd must be finite and non-negative", ErrInvalidRequest)
	}
	if req.MaxCostUSD > 0 && req.MaxCostUSD < capUSD {
		capUSD = req.MaxCostUSD
	}
	if req.RemainingBudgetUSD != nil {
		rem := *req.RemainingBudgetUSD
		if math.IsNaN(rem) || math.IsInf(rem, 0) || rem <= 0 {
			return 0, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "triage_budget_exceeded",
				fmt.Sprintf("remaining task budget %.6f USD is insufficient for pre-write triage", rem), ErrBudgetExceeded)
		}
		if rem < capUSD {
			capUSD = rem
		}
	}
	return capUSD, nil
}

func (g *Gate) evaluatePreWrite(
	ctx context.Context,
	req Request,
	promptReq agentspecs.TriagePromptRequest,
	mode, issueHash string,
	budgetCap float64,
) (Result, error) {
	rendered, err := agentspecs.BuildPreWriteTriagePrompt(promptReq)
	if err != nil {
		return Result{Decision: DecisionNeedsHumanInput, Mode: mode, IssueSnapshotHash: issueHash},
			workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_prompt_build_error", err.Error(), err)
	}

	resp, err := g.invokeLLM(ctx, req, rendered, g.cfg.MaxTokens)
	res := baseResultFromResponse(mode, issueHash, rendered, resp)
	if err != nil {
		return res, err
	}
	if costErr := checkCostCap(resp.Usage.CostUSD, budgetCap); costErr != nil {
		return res, costErr
	}

	parsed, err := decodePreWriteTriageResponse(resp.RawJSON)
	if err != nil {
		return res, workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_malformed_response", err.Error(), err)
	}

	res.Decision = Decision(strings.ToLower(strings.TrimSpace(*parsed.Decision)))
	res.Summary = strings.TrimSpace(*parsed.Summary)
	res.AmbiguityReasons = normalizeUniqueTrimmed(parsed.AmbiguityReasons)
	res.ClarifyingQuestions = normalizeUniqueTrimmed(parsed.ClarifyingQuestions)
	res.PredictedPaths = normalizeUniqueSortedPaths(parsed.PredictedPaths)
	res.RiskTier, _ = normalizeRiskTier(*parsed.RiskTier)
	res.RiskReasons = normalizeUniqueTrimmed(parsed.RiskReasons)

	if res.Decision == DecisionNeedsHumanInput {
		res.ClarificationSummary = formatPreWriteClarificationSummary(res.Summary, res.AmbiguityReasons, res.ClarifyingQuestions)
	}
	return res, nil
}

func (g *Gate) evaluateLightweight(
	ctx context.Context,
	req Request,
	promptReq agentspecs.TriagePromptRequest,
	issueHash string,
	budgetCap float64,
) (Result, error) {
	rendered, err := agentspecs.BuildLightweightSpecEnrichmentPrompt(promptReq)
	if err != nil {
		return Result{Decision: DecisionNeedsHumanInput, Mode: agentspecs.TriageModeLightweight, IssueSnapshotHash: issueHash},
			workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_prompt_build_error", err.Error(), err)
	}

	resp, err := g.invokeLLM(ctx, req, rendered, g.cfg.LightweightMaxTokens)
	res := baseResultFromResponse(agentspecs.TriageModeLightweight, issueHash, rendered, resp)
	if err != nil {
		return res, err
	}
	if costErr := checkCostCap(resp.Usage.CostUSD, budgetCap); costErr != nil {
		return res, costErr
	}

	parsed, err := decodeLightweightResponse(resp.RawJSON)
	if err != nil {
		return res, workflow.NewWorkflowError(workflow.ErrorClassDeterministicGate, "triage_malformed_response", err.Error(), err)
	}

	llmRisk, _ := normalizeRiskTier(*parsed.RiskTier)
	effectiveRisk := llmRisk
	if reqRisk, ok := normalizeRiskTier(req.EstimatedRiskTier); ok {
		effectiveRisk = maxRiskTier(llmRisk, reqRisk)
	}

	res.Summary = strings.TrimSpace(*parsed.Summary)
	res.RiskTier = effectiveRisk
	res.RiskReasons = normalizeUniqueTrimmed(parsed.RiskReasons)
	res.ClarifyingQuestions = normalizeUniqueTrimmed(parsed.ClarifyingQuestions)

	if strings.ToLower(strings.TrimSpace(*parsed.Decision)) == string(DecisionNeedsHumanInput) {
		res.Decision = DecisionNeedsHumanInput
		res.ClarificationSummary = formatPreWriteClarificationSummary(res.Summary, res.RiskReasons, res.ClarifyingQuestions)
		return res, nil
	}

	contract, spec, specJSON, snapshotHash, rejected, err := validateAndNormalizeEnrichedSpec(parsed, req, issueHash, effectiveRisk)
	if err != nil {
		res.RejectedPaths = rejected
		code := "triage_invalid_contract"
		class := workflow.ErrorClassDeterministicGate
		if isProtectedPathErr(err) {
			code = "triage_protected_path_violation"
			class = workflow.ErrorClassTerminalPolicy
		}
		return res, workflow.NewWorkflowError(class, code, err.Error(), err)
	}

	res.EnrichedContract = contract
	res.SynthesizedSpecJSON = specJSON
	res.ProposalSnapshotHash = snapshotHash
	res.PredictedPaths = slices.Clone(contract.OwningPaths)

	if effectiveRisk == RiskLow {
		res.Decision = DecisionProceed
		res.RequiresApproval = false
		res.LockedOwningPaths = slices.Clone(contract.OwningPaths)
		return res, nil
	}

	// medium+ lightweight tasks hold for explicit collaborator /factory approve.
	res.Decision = DecisionNeedsHumanInput
	res.RequiresApproval = true
	res.LockedOwningPaths = nil
	res.ClarificationSummary = formatProposalClarificationSummary(spec, snapshotHash, res.ClarifyingQuestions)
	return res, nil
}

func (g *Gate) invokeLLM(
	ctx context.Context,
	req Request,
	rendered agentspecs.TriageRenderedPrompt,
	maxTokens int,
) (core.LLMCompletionResponse, error) {
	modelAlias := strings.TrimSpace(req.ModelAlias)
	if modelAlias == "" {
		modelAlias = g.cfg.DefaultModelAlias
	}
	pool := req.Pool
	if pool == "" {
		pool = core.BudgetPoolFactory
	}
	resp, err := g.llm.CompleteJSON(ctx, core.LLMCompletionRequest{
		ModelAlias:        modelAlias,
		SystemPrompt:      rendered.SystemPrompt,
		StaticPrefix:      rendered.StaticPrefix,
		UserPrompt:        rendered.DynamicPayload,
		JSONSchema:        rendered.JSONSchema,
		CacheKey:          rendered.CacheKey,
		EnablePromptCache: true,
		RunID:             req.RunID,
		RepoFullName:      req.RepoFullName,
		TaskKey:           req.TaskKey,
		Pool:              pool,
		ClaimEpoch:        req.ClaimEpoch,
		MaxTokens:         maxTokens,
		Temperature:       0,
		Timeout:           g.cfg.Timeout,
	})
	if err != nil {
		return resp, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "triage_llm_error",
			fmt.Sprintf("%s: %v", ErrLLMFailed.Error(), err), fmt.Errorf("%w: %w", ErrLLMFailed, err))
	}
	return resp, nil
}

func baseResultFromResponse(
	mode, issueHash string,
	rendered agentspecs.TriageRenderedPrompt,
	resp core.LLMCompletionResponse,
) Result {
	return Result{
		Decision:          DecisionNeedsHumanInput,
		Mode:              mode,
		IssueSnapshotHash: issueHash,
		PromptHash:        rendered.PromptHash,
		CacheKey:          rendered.CacheKey,
		Model:             resp.Model,
		Provider:          resp.Provider,
		CacheApplied:      resp.CacheApplied,
		Usage:             resp.Usage,
	}
}

func checkCostCap(costUSD, budgetCap float64) error {
	if math.IsNaN(costUSD) || math.IsInf(costUSD, 0) || costUSD < 0 {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "triage_budget_exceeded",
			fmt.Sprintf("invalid triage cost_usd %v", costUSD), ErrBudgetExceeded)
	}
	if costUSD > budgetCap+costFloatEpsilon {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "triage_budget_exceeded",
			fmt.Sprintf("triage cost $%.4f exceeded per-call cap $%.4f", costUSD, budgetCap), ErrBudgetExceeded)
	}
	return nil
}

func isProtectedPathErr(err error) bool {
	return errors.Is(err, ErrProtectedPathViolation)
}
