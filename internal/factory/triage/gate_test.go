package triage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type fakeLLM struct {
	calls    []core.LLMCompletionRequest
	response core.LLMCompletionResponse
	err      error
}

func (f *fakeLLM) CompleteJSON(_ context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return f.response, f.err
	}
	return f.response, nil
}

func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }

func baseRequest(mode string) Request {
	return Request{
		Mode:                mode,
		AllowedChangeLabels: []string{"change:feat", "change:fix"},
		Task: agentspecs.TaskSpec{
			IssueNumber: 42,
			Title:       "Add bounded retry jitter",
			Body:        "Implement deterministic jitter for retries in internal/factory/triage.",
			ChangeType:  "feat",
			ChangeLabel: "change:feat",
		},
		RepoMap: agentspecs.RepoMap{
			BaseSHA:      "abc123def456",
			LanguagePack: "go",
			Directories:  []string{"internal/factory/triage", "pkg/core/workflow"},
		},
		RunID:        "run-1",
		RepoFullName: "owner/repo",
		TaskKey:      "owner/repo#42",
		ClaimEpoch:   1,
	}
}

func TestNewGateValidationAndClamping(t *testing.T) {
	t.Parallel()

	llm := &fakeLLM{}
	tests := []struct {
		name    string
		llm     core.LLMCompletionPort
		cfg     Config
		wantErr bool
		wantCap float64
	}{
		{name: "nil_llm", llm: nil, cfg: Config{}, wantErr: true},
		{name: "negative_cost", llm: llm, cfg: Config{MaxCostUSD: -0.01}, wantErr: true},
		{name: "nan_cost", llm: llm, cfg: Config{MaxCostUSD: math.NaN()}, wantErr: true},
		{name: "inf_cost", llm: llm, cfg: Config{MaxCostUSD: math.Inf(1)}, wantErr: true},
		{name: "default_cap", llm: llm, cfg: Config{}, wantCap: DefaultMaxCostUSD},
		{name: "lower_custom_cap", llm: llm, cfg: Config{MaxCostUSD: 0.02}, wantCap: 0.02},
		{name: "higher_cap_clamped", llm: llm, cfg: Config{MaxCostUSD: 0.50}, wantCap: DefaultMaxCostUSD},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g, err := NewGate(tc.llm, tc.cfg)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("err = %v, want ErrInvalidRequest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if g.cfg.MaxCostUSD != tc.wantCap {
				t.Fatalf("MaxCostUSD = %v, want %v", g.cfg.MaxCostUSD, tc.wantCap)
			}
			if g.cfg.DefaultModelAlias != DefaultModelAlias {
				t.Fatalf("DefaultModelAlias = %q, want %q", g.cfg.DefaultModelAlias, DefaultModelAlias)
			}
		})
	}
}

func TestPreWriteTriage_FormDefaultAndOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		mode          string
		rawJSON       string
		costUSD       float64
		wantDecision  Decision
		wantRisk      string
		wantPaths     []string
		wantQuestions []string
		wantSummary   bool
	}{
		{
			name: "empty_mode_defaults_to_form_proceed",
			mode: "",
			rawJSON: `{
				"decision": "proceed",
				"ambiguity_reasons": [],
				"clarifying_questions": [],
				"predicted_paths": ["./internal/factory/triage/", "internal/factory/triage/**", "pkg/core/workflow/contract.go"],
				"risk_tier": "low",
				"risk_reasons": ["scoped helper change"],
				"summary": "Spec is clear and bounded."
			}`,
			costUSD:      0.012,
			wantDecision: DecisionProceed,
			wantRisk:     RiskLow,
			wantPaths:    []string{"internal/factory/triage/**", "pkg/core/workflow/contract.go"},
		},
		{
			name: "strict_mode_needs_human_input",
			mode: agentspecs.TriageModeStrict,
			rawJSON: `{
				"decision": "needs_human_input",
				"ambiguity_reasons": ["AC-1 says works as expected"],
				"clarifying_questions": ["What exact HTTP status code is expected on timeout?", "Should retries cap at 3?"],
				"predicted_paths": ["internal/factory/triage/gate.go"],
				"risk_tier": "medium",
				"risk_reasons": ["unclear failure behavior"],
				"summary": "Acceptance criteria are not testable."
			}`,
			costUSD:       0.05,
			wantDecision:  DecisionNeedsHumanInput,
			wantRisk:      RiskMedium,
			wantPaths:     []string{"internal/factory/triage/gate.go"},
			wantQuestions: []string{"What exact HTTP status code is expected on timeout?", "Should retries cap at 3?"},
			wantSummary:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeLLM{
				response: core.LLMCompletionResponse{
					RawJSON:  json.RawMessage(tc.rawJSON),
					Model:    "anthropic/claude-haiku-4-5",
					Provider: "anthropic",
					Usage:    core.LLMUsage{InputTokens: 900, OutputTokens: 120, CostUSD: tc.costUSD},
				},
			}
			gate, err := NewGate(fake, Config{})
			if err != nil {
				t.Fatalf("NewGate error: %v", err)
			}
			res, err := gate.Evaluate(context.Background(), baseRequest(tc.mode))
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if len(fake.calls) != 1 {
				t.Fatalf("expected 1 LLM call, got %d", len(fake.calls))
			}
			call := fake.calls[0]
			if string(call.JSONSchema) != string(agentspecs.PreWriteTriageJSONSchema()) {
				t.Fatalf("non-lightweight mode must use PreWriteTriageJSONSchema")
			}
			if !call.EnablePromptCache || call.CacheKey == "" || call.Pool != core.BudgetPoolFactory {
				t.Fatalf("unexpected call metadata: %+v", call)
			}
			if res.EnrichedContract != nil || len(res.LockedOwningPaths) != 0 || res.RequiresApproval {
				t.Fatalf("non-lightweight mode must never silently enrich: %+v", res)
			}
			wantMode := tc.mode
			if wantMode == "" {
				wantMode = agentspecs.TriageModeForm
			}
			if res.Mode != wantMode {
				t.Fatalf("Mode = %q, want %q", res.Mode, wantMode)
			}
			if res.Decision != tc.wantDecision || res.RiskTier != tc.wantRisk {
				t.Fatalf("Decision/Risk = (%q, %q), want (%q, %q)", res.Decision, res.RiskTier, tc.wantDecision, tc.wantRisk)
			}
			if !reflect.DeepEqual(res.PredictedPaths, tc.wantPaths) {
				t.Fatalf("PredictedPaths = %v, want %v", res.PredictedPaths, tc.wantPaths)
			}
			if !reflect.DeepEqual(res.ClarifyingQuestions, tc.wantQuestions) {
				t.Fatalf("ClarifyingQuestions = %v, want %v", res.ClarifyingQuestions, tc.wantQuestions)
			}
			if res.Usage.CostUSD != tc.costUSD {
				t.Fatalf("Usage.CostUSD = %v, want %v", res.Usage.CostUSD, tc.costUSD)
			}
			if tc.wantSummary && !strings.Contains(res.ClarificationSummary, "Please clarify:") {
				t.Fatalf("expected ClarificationSummary with questions, got %q", res.ClarificationSummary)
			}
		})
	}
}

func TestBudgetCapEnforcement(t *testing.T) {
	t.Parallel()

	proceedJSON := `{
		"decision": "proceed",
		"ambiguity_reasons": [],
		"clarifying_questions": [],
		"predicted_paths": ["internal/factory/triage/gate.go"],
		"risk_tier": "low",
		"risk_reasons": [],
		"summary": "Clear spec."
	}`

	tests := []struct {
		name      string
		gateCfg   Config
		reqMax    float64
		remaining *float64
		costUSD   float64
		wantErr   error
		wantCalls int
	}{
		{
			name:      "default_0_05_exact_allowed",
			costUSD:   0.05,
			wantCalls: 1,
		},
		{
			name:      "default_0_05_exceeded",
			costUSD:   0.0501,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 1,
		},
		{
			name:      "clamped_high_gate_cfg_still_caps_at_0_05",
			gateCfg:   Config{MaxCostUSD: 1.00},
			costUSD:   0.06,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 1,
		},
		{
			name:      "request_lower_cap_enforced",
			reqMax:    0.02,
			costUSD:   0.025,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 1,
		},
		{
			name:      "remaining_budget_zero_fails_before_llm",
			remaining: floatPtr(0),
			costUSD:   0.01,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 0,
		},
		{
			name:      "remaining_budget_lowers_effective_cap",
			remaining: floatPtr(0.03),
			costUSD:   0.035,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 1,
		},
		{
			name:      "negative_cost_rejected",
			costUSD:   -0.01,
			wantErr:   ErrBudgetExceeded,
			wantCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeLLM{
				response: core.LLMCompletionResponse{
					RawJSON: json.RawMessage(proceedJSON),
					Usage:   core.LLMUsage{CostUSD: tc.costUSD},
				},
			}
			gate, err := NewGate(fake, tc.gateCfg)
			if err != nil {
				t.Fatalf("NewGate error: %v", err)
			}
			req := baseRequest(agentspecs.TriageModeForm)
			req.MaxCostUSD = tc.reqMax
			req.RemainingBudgetUSD = tc.remaining

			res, err := gate.Evaluate(context.Background(), req)
			if len(fake.calls) != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", len(fake.calls), tc.wantCalls)
			}
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			var wfErr *workflow.WorkflowError
			if !errors.As(err, &wfErr) || wfErr.Class != workflow.ErrorClassTerminalPolicy {
				t.Fatalf("expected terminal_policy WorkflowError, got %T %v", err, err)
			}
			if res.Decision != DecisionNeedsHumanInput {
				t.Fatalf("fail-safe Decision = %q, want %q", res.Decision, DecisionNeedsHumanInput)
			}
			if tc.wantCalls == 1 && res.Usage.CostUSD != tc.costUSD {
				t.Fatalf("expected actual spend %v preserved on error, got %v", tc.costUSD, res.Usage.CostUSD)
			}
		})
	}
}

func TestMalformedJSONAndLLMErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      string
		rawJSON   string
		llmErr    error
		wantErr   error
		wantClass workflow.ErrorClass
	}{
		{
			name:      "llm_transport_error",
			mode:      agentspecs.TriageModeForm,
			llmErr:    errors.New("529 overloaded"),
			wantErr:   ErrLLMFailed,
			wantClass: workflow.ErrorClassTransientInfra,
		},
		{
			name:      "empty_json",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   "",
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "non_object_json",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `["proceed"]`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "trailing_garbage",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `{"decision":"proceed","ambiguity_reasons":[],"clarifying_questions":[],"predicted_paths":[],"risk_tier":"low","risk_reasons":[],"summary":"ok"} trailing`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "form_mode_rejects_injected_enrichment_fields",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `{"decision":"proceed","ambiguity_reasons":[],"clarifying_questions":[],"predicted_paths":[],"risk_tier":"low","risk_reasons":[],"summary":"ok","owning_paths":["pkg/a/**"]}`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "missing_required_array_field",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `{"decision":"proceed","ambiguity_reasons":[],"clarifying_questions":[],"risk_tier":"low","risk_reasons":[],"summary":"ok"}`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "invalid_decision_enum",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `{"decision":"ship_it","ambiguity_reasons":[],"clarifying_questions":[],"predicted_paths":[],"risk_tier":"low","risk_reasons":[],"summary":"ok"}`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "invalid_risk_tier_enum",
			mode:      agentspecs.TriageModeLightweight,
			rawJSON:   `{"decision":"proceed","owning_paths":["internal/a/**"],"acceptance_criteria":[{"id":"AC-1","text":"works"}],"verify":["go test ./..."],"out_of_scope":["docs"],"risk_tier":"extreme","risk_reasons":[],"clarifying_questions":[],"summary":"ok"}`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "empty_summary",
			mode:      agentspecs.TriageModeForm,
			rawJSON:   `{"decision":"proceed","ambiguity_reasons":[],"clarifying_questions":[],"predicted_paths":[],"risk_tier":"low","risk_reasons":[],"summary":"   "}`,
			wantErr:   ErrMalformedResponse,
			wantClass: workflow.ErrorClassDeterministicGate,
		},
		{
			name:      "lightweight_disabled_fails_closed",
			mode:      agentspecs.TriageModeLightweight,
			wantErr:   ErrLightweightWithoutTriage,
			wantClass: workflow.ErrorClassTerminalPolicy,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeLLM{
				err: tc.llmErr,
				response: core.LLMCompletionResponse{
					RawJSON: json.RawMessage(tc.rawJSON),
					Usage:   core.LLMUsage{CostUSD: 0.01},
				},
			}
			gate, err := NewGate(fake, Config{})
			if err != nil {
				t.Fatalf("NewGate error: %v", err)
			}
			req := baseRequest(tc.mode)
			if tc.name == "lightweight_disabled_fails_closed" {
				req.Enabled = boolPtr(false)
			}

			res, err := gate.Evaluate(context.Background(), req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			var wfErr *workflow.WorkflowError
			if !errors.As(err, &wfErr) || wfErr.Class != tc.wantClass {
				t.Fatalf("WorkflowError class = %v, want %v", wfErr, tc.wantClass)
			}
			if res.Decision != DecisionNeedsHumanInput {
				t.Fatalf("fail-safe Decision = %q, want %q", res.Decision, DecisionNeedsHumanInput)
			}
		})
	}
}

func TestLightweightSpecEnrichment_RiskLockAndApprovalSemantics(t *testing.T) {
	t.Parallel()

	makeLightweightJSON := func(decision, risk string, paths []string) string {
		b, err := json.Marshal(map[string]any{
			"decision":     decision,
			"owning_paths": paths,
			"acceptance_criteria": []map[string]string{
				{"id": "AC-2", "text": "Returns ErrBudgetExceeded when cost exceeds $0.05."},
				{"id": "AC-1", "text": "Normalizes and sorts owning_paths deterministically."},
			},
			"verify":               []string{"go test -race ./internal/factory/triage/..."},
			"out_of_scope":         []string{"No changes to internal/factory/episode.go"},
			"risk_tier":            risk,
			"risk_reasons":         []string{"touches triage policy"},
			"clarifying_questions": []string{},
			"summary":              "Implement bounded triage gate.",
		})
		if err != nil {
			t.Fatalf("marshal fixture: %v", err)
		}
		return string(b)
	}

	tests := []struct {
		name              string
		llmDecision       string
		llmRisk           string
		estimatedRisk     string
		paths             []string
		wantDecision      Decision
		wantEffective     string
		wantApproval      bool
		wantLocked        []string
		wantHasContract   bool
		wantSummarySubstr string
	}{
		{
			name:            "low_risk_auto_proceeds_with_locked_paths",
			llmDecision:     "proceed",
			llmRisk:         RiskLow,
			estimatedRisk:   RiskLow,
			paths:           []string{"./internal/factory/triage/", "internal/factory/triage/**"},
			wantDecision:    DecisionProceed,
			wantEffective:   RiskLow,
			wantApproval:    false,
			wantLocked:      []string{"internal/factory/triage/**"},
			wantHasContract: true,
		},
		{
			name:              "medium_risk_holds_for_factory_approve",
			llmDecision:       "proceed",
			llmRisk:           RiskMedium,
			paths:             []string{"internal/factory/triage/**"},
			wantDecision:      DecisionNeedsHumanInput,
			wantEffective:     RiskMedium,
			wantApproval:      true,
			wantLocked:        nil,
			wantHasContract:   true,
			wantSummarySubstr: "/factory approve",
		},
		{
			name:              "high_risk_holds_for_factory_approve",
			llmDecision:       "proceed",
			llmRisk:           RiskHigh,
			paths:             []string{"internal/auth/**"},
			wantDecision:      DecisionNeedsHumanInput,
			wantEffective:     RiskHigh,
			wantApproval:      true,
			wantLocked:        nil,
			wantHasContract:   true,
			wantSummarySubstr: "risk_tier=high",
		},
		{
			name:              "estimated_medium_floor_prevents_llm_downgrade_to_low",
			llmDecision:       "proceed",
			llmRisk:           RiskLow,
			estimatedRisk:     RiskMedium,
			paths:             []string{"internal/factory/triage/**"},
			wantDecision:      DecisionNeedsHumanInput,
			wantEffective:     RiskMedium,
			wantApproval:      true,
			wantLocked:        nil,
			wantHasContract:   true,
			wantSummarySubstr: "/factory approve",
		},
		{
			name:            "llm_needs_human_input_pauses_without_contract",
			llmDecision:     "needs_human_input",
			llmRisk:         RiskMedium,
			paths:           []string{},
			wantDecision:    DecisionNeedsHumanInput,
			wantEffective:   RiskMedium,
			wantApproval:    false,
			wantLocked:      nil,
			wantHasContract: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeLLM{
				response: core.LLMCompletionResponse{
					RawJSON: json.RawMessage(makeLightweightJSON(tc.llmDecision, tc.llmRisk, tc.paths)),
					Usage:   core.LLMUsage{InputTokens: 1200, OutputTokens: 250, CostUSD: 0.03},
				},
			}
			gate, err := NewGate(fake, Config{})
			if err != nil {
				t.Fatalf("NewGate error: %v", err)
			}
			req := baseRequest(agentspecs.TriageModeLightweight)
			req.EstimatedRiskTier = tc.estimatedRisk

			res, err := gate.Evaluate(context.Background(), req)
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if string(fake.calls[0].JSONSchema) != string(agentspecs.LightweightSpecEnrichmentJSONSchema()) {
				t.Fatalf("lightweight mode must use LightweightSpecEnrichmentJSONSchema")
			}
			if res.Decision != tc.wantDecision || res.RiskTier != tc.wantEffective || res.RequiresApproval != tc.wantApproval {
				t.Fatalf("got decision=%q risk=%q approval=%v, want (%q, %q, %v)",
					res.Decision, res.RiskTier, res.RequiresApproval, tc.wantDecision, tc.wantEffective, tc.wantApproval)
			}
			if !reflect.DeepEqual(res.LockedOwningPaths, tc.wantLocked) {
				t.Fatalf("LockedOwningPaths = %v, want %v", res.LockedOwningPaths, tc.wantLocked)
			}
			if tc.wantHasContract {
				if res.EnrichedContract == nil || len(res.SynthesizedSpecJSON) == 0 || res.ProposalSnapshotHash == "" {
					t.Fatalf("expected enriched contract, JSON, and snapshot hash: %+v", res)
				}
				if res.EnrichedContract.AcceptanceCriteria[0].ID != "AC-1" || res.EnrichedContract.AcceptanceCriteria[1].ID != "AC-2" {
					t.Fatalf("expected numerically sorted ACs, got %+v", res.EnrichedContract.AcceptanceCriteria)
				}
			} else if res.EnrichedContract != nil {
				t.Fatalf("expected nil EnrichedContract, got %+v", res.EnrichedContract)
			}
			if tc.wantSummarySubstr != "" {
				if !strings.Contains(res.ClarificationSummary, tc.wantSummarySubstr) || !strings.Contains(res.ClarificationSummary, res.ProposalSnapshotHash) {
					t.Fatalf("ClarificationSummary missing %q or snapshot hash: %s", tc.wantSummarySubstr, res.ClarificationSummary)
				}
			}
		})
	}
}

func TestLightweightProtectedPathAndContractRejection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		paths          []string
		extraProtected []string
		acs            []map[string]string
		verify         []string
		outOfScope     []string
		wantErr        error
		wantRejected   string
	}{
		{name: "exact_github_workflow", paths: []string{".github/workflows/ci.yml"}, wantErr: ErrProtectedPathViolation, wantRejected: ".github/workflows/ci.yml"},
		{name: "github_dir_glob", paths: []string{".github/**"}, wantErr: ErrProtectedPathViolation, wantRejected: ".github/**"},
		{name: "agents_parent_glob_bypass", paths: []string{".agents/**"}, wantErr: ErrProtectedPathViolation, wantRejected: ".agents/**"},
		{name: "skills_subdir", paths: []string{"skills/my-skill/SKILL.md"}, wantErr: ErrProtectedPathViolation, wantRejected: "skills/my-skill/SKILL.md"},
		{name: "agents_md", paths: []string{"AGENTS.md"}, wantErr: ErrProtectedPathViolation, wantRejected: "AGENTS.md"},
		{name: "factory_yml", paths: []string{"factory.yml"}, wantErr: ErrProtectedPathViolation, wantRejected: "factory.yml"},
		{name: "normalized_traversal_to_makefile", paths: []string{"pkg/../Makefile"}, wantErr: ErrProtectedPathViolation, wantRejected: "Makefile"},
		{name: "semgrep_dir_wildcard", paths: []string{".semgrep/rules.yml"}, wantErr: ErrProtectedPathViolation, wantRejected: ".semgrep/rules.yml"},
		{name: "env_file", paths: []string{".env.production"}, wantErr: ErrProtectedPathViolation, wantRejected: ".env.production"},
		{name: "nested_build_rs", paths: []string{"crates/foo/build.rs"}, wantErr: ErrProtectedPathViolation, wantRejected: "crates/foo/build.rs"},
		{name: "unbounded_glob_starstar", paths: []string{"**"}, wantErr: ErrProtectedPathViolation, wantRejected: "**"},
		{name: "unbounded_glob_star", paths: []string{"*"}, wantErr: ErrProtectedPathViolation, wantRejected: "*"},
		{name: "root_yml_glob_hits_factory_yml", paths: []string{"*.yml"}, wantErr: ErrProtectedPathViolation, wantRejected: "*.yml"},
		{name: "repo_custom_protected_path", paths: []string{"deploy/prod.yaml"}, extraProtected: []string{"deploy/**"}, wantErr: ErrProtectedPathViolation, wantRejected: "deploy/prod.yaml"},
		{name: "empty_owning_paths", paths: []string{}, wantErr: ErrInvalidContract},
		{name: "escaping_relative_path", paths: []string{"../etc/passwd"}, wantErr: ErrInvalidContract},
		{name: "empty_acceptance_criteria", paths: []string{"internal/a/**"}, acs: []map[string]string{}, wantErr: ErrInvalidContract},
		{name: "invalid_ac_id", paths: []string{"internal/a/**"}, acs: []map[string]string{{"id": "REQ-1", "text": "valid"}}, wantErr: ErrInvalidContract},
		{name: "duplicate_ac_id", paths: []string{"internal/a/**"}, acs: []map[string]string{{"id": "AC-1", "text": "one"}, {"id": "ac-1", "text": "two"}}, wantErr: ErrInvalidContract},
		{name: "empty_ac_text", paths: []string{"internal/a/**"}, acs: []map[string]string{{"id": "AC-1", "text": "   "}}, wantErr: ErrInvalidContract},
		{name: "empty_verify", paths: []string{"internal/a/**"}, verify: []string{}, wantErr: ErrInvalidContract},
		{name: "empty_out_of_scope", paths: []string{"internal/a/**"}, outOfScope: []string{}, wantErr: ErrInvalidContract},
		{name: "allowed_package_glob_not_falsely_blocked_by_build_rs", paths: []string{"pkg/core/**"}, wantErr: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acs := tc.acs
			if acs == nil {
				acs = []map[string]string{{"id": "AC-1", "text": "Compiles and passes tests."}}
			}
			verify := tc.verify
			if verify == nil {
				verify = []string{"go test ./..."}
			}
			oos := tc.outOfScope
			if oos == nil {
				oos = []string{"unrelated packages"}
			}
			raw, err := json.Marshal(map[string]any{
				"decision":             "proceed",
				"owning_paths":         tc.paths,
				"acceptance_criteria":  acs,
				"verify":               verify,
				"out_of_scope":         oos,
				"risk_tier":            RiskLow,
				"risk_reasons":         []string{},
				"clarifying_questions": []string{},
				"summary":              "Test contract.",
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			fake := &fakeLLM{response: core.LLMCompletionResponse{RawJSON: raw, Usage: core.LLMUsage{CostUSD: 0.01}}}
			gate, err := NewGate(fake, Config{})
			if err != nil {
				t.Fatalf("NewGate error: %v", err)
			}
			req := baseRequest(agentspecs.TriageModeLightweight)
			req.ProtectedPaths = tc.extraProtected

			res, err := gate.Evaluate(context.Background(), req)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if res.Decision != DecisionProceed {
					t.Fatalf("Decision = %q, want proceed", res.Decision)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if res.Decision != DecisionNeedsHumanInput || len(res.LockedOwningPaths) != 0 {
				t.Fatalf("rejected proposal must fail safe without locking paths: %+v", res)
			}
			if tc.wantRejected != "" && !reflect.DeepEqual(res.RejectedPaths, []string{tc.wantRejected}) {
				t.Fatalf("RejectedPaths = %v, want [%s]", res.RejectedPaths, tc.wantRejected)
			}
		})
	}
}

func TestSnapshotHashDeterminismAndApprovedSkip(t *testing.T) {
	t.Parallel()

	issueHash := workflow.SnapshotHash("Title", "Body")
	c1 := &workflow.TaskContract{
		Mode:        workflow.ContractModeLightweight,
		ChangeLabel: "change:feat",
		ChangeType:  "feat",
		Summary:     "Add retry helper",
		OwningPaths: []string{"pkg/b/**", "./internal/a/"},
		AcceptanceCriteria: []workflow.AcceptanceCriterion{
			{ID: "AC-2", Text: "Second"},
			{ID: "AC-1", Text: "First"},
		},
		Verification: []string{"go vet ./...", "go test ./..."},
		OutOfScope:   []string{"cmd/factoryd", "docs/"},
	}
	c2 := &workflow.TaskContract{
		Mode:        workflow.ContractModeLightweight,
		ChangeLabel: "change:feat",
		ChangeType:  "feat",
		Summary:     "Add retry helper",
		OwningPaths: []string{"internal/a/**", "pkg/b/**"},
		AcceptanceCriteria: []workflow.AcceptanceCriterion{
			{ID: "ac-1", Text: "First"},
			{ID: "AC-2", Text: "Second"},
		},
		Verification: []string{"go test ./...", "go vet ./..."},
		OutOfScope:   []string{"docs/", "cmd/factoryd"},
	}

	h1, err := EnrichedSpecSnapshotHash(issueHash, "abc123", c1, RiskMedium)
	if err != nil {
		t.Fatalf("h1 error: %v", err)
	}
	h2, err := EnrichedSpecSnapshotHash(issueHash, "abc123", c2, RiskMedium)
	if err != nil {
		t.Fatalf("h2 error: %v", err)
	}
	if h1 != h2 {
		t.Fatalf("expected deterministic hash regardless of input order: %s != %s", h1, h2)
	}

	hDiffBase, err := EnrichedSpecSnapshotHash(issueHash, "def456", c1, RiskMedium)
	if err != nil || hDiffBase == h1 {
		t.Fatalf("changing baseSHA must change snapshot hash")
	}
	hDiffRisk, err := EnrichedSpecSnapshotHash(issueHash, "abc123", c1, RiskHigh)
	if err != nil || hDiffRisk == h1 {
		t.Fatalf("changing riskTier must change snapshot hash")
	}
	hDiffIssue, err := EnrichedSpecSnapshotHash(workflow.SnapshotHash("Title", "Edited body"), "abc123", c1, RiskMedium)
	if err != nil || hDiffIssue == h1 {
		t.Fatalf("changing issue snapshot must change snapshot hash")
	}

	// Matching ApprovedSnapshotHash skips LLM invocation completely.
	fake := &fakeLLM{}
	gate, err := NewGate(fake, Config{})
	if err != nil {
		t.Fatalf("NewGate error: %v", err)
	}
	req := baseRequest(agentspecs.TriageModeLightweight)
	req.ApprovedSnapshotHash = workflow.SnapshotHash(req.Task.Title, req.Task.Body)

	res, err := gate.Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("Evaluate error: %v", err)
	}
	if !res.Skipped || res.Decision != DecisionProceed || len(fake.calls) != 0 {
		t.Fatalf("expected zero-call approved skip, got res=%+v calls=%d", res, len(fake.calls))
	}
}

func TestHelpers_ShouldRunConfigAndOverlap(t *testing.T) {
	t.Parallel()

	repoCfg := config.DefaultRepoConfig()
	gCfg := ConfigFromRepoConfig(repoCfg)
	if gCfg.MaxCostUSD != DefaultMaxCostUSD || gCfg.DefaultModelAlias != "fast" || gCfg.Enabled == nil || !*gCfg.Enabled {
		t.Fatalf("unexpected ConfigFromRepoConfig: %+v", gCfg)
	}

	if ShouldRun("form", RiskLow, RiskMedium, true, false) {
		t.Fatal("form low-risk below medium floor should not run")
	}
	if !ShouldRun("", RiskMedium, RiskMedium, true, false) {
		t.Fatal("default form medium-risk should run")
	}
	if !ShouldRun("lightweight", RiskLow, RiskHigh, true, false) {
		t.Fatal("lightweight mode should always run when enabled and unapproved")
	}
	if ShouldRun("lightweight", RiskHigh, RiskLow, true, true) {
		t.Fatal("approved task should not re-run triage")
	}
	if ShouldRun("lightweight", RiskHigh, RiskLow, false, false) {
		t.Fatal("disabled triage should return false from ShouldRun")
	}

	hit, overlaps := CheckActiveClaimOverlap(
		[]string{"internal/factory/triage/**"},
		[]workflow.ActiveClaim{
			{TaskID: "self", OwningPaths: []string{"internal/factory/triage/**"}},
			{TaskID: "other", OwningPaths: []string{"internal/factory/**"}},
			{TaskID: "unrelated", OwningPaths: []string{"pkg/core/**"}},
		},
		"self",
	)
	if !hit || len(overlaps) != 1 || overlaps[0].TaskID != "other" {
		t.Fatalf("unexpected overlap result: hit=%v overlaps=%+v", hit, overlaps)
	}
}
