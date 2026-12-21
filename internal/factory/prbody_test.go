package factory

import (
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestComputeDeterministicRisk(t *testing.T) {
	t.Parallel()

	low := ComputeDeterministicRisk(gate.DiffSummary{
		ChangedFiles:      []string{"docs/guide.md"},
		FilesChangedCount: 1,
		TotalDiffLines:    20,
	}, []string{"docs/**"}, "change:docs")
	if low.Tier != "low" || low.Score >= 30 {
		t.Fatalf("expected low risk for small docs change, got %+v", low)
	}

	high := ComputeDeterministicRisk(gate.DiffSummary{
		ChangedFiles:         []string{"internal/auth/token.go", "migrations/0002.sql", "pkg/core/workflow/state.go"},
		FilesChangedCount:    12,
		TotalDiffLines:       600,
		ChangedTier0Packages: []string{"./pkg/core/workflow"},
	}, []string{"internal/auth/**"}, "change:feat")
	if high.Tier != "critical" && high.Tier != "high" {
		t.Fatalf("expected high/critical risk, got %+v", high)
	}
	joinedTriggers := strings.Join(high.Triggers, ",")
	if !strings.Contains(joinedTriggers, "schema_or_migration:migrations/0002.sql") ||
		!strings.Contains(joinedTriggers, "sensitive_path:internal/auth/token.go") ||
		!strings.Contains(joinedTriggers, "out_of_scope_files:") {
		t.Fatalf("expected migration, sensitive_path, and out_of_scope triggers, got %v", high.Triggers)
	}
}

func TestBuildPRBody_FullSlice2SectionsAndRedaction(t *testing.T) {
	t.Parallel()

	secretToken := "ghp_" + "1234567890abcdef" + "1234567890abcdef1234"
	customCred := "factory-run-cred-xyz987654321"

	body := BuildPRBody(PRBodyInput{
		TaskID:      "task-42",
		RunID:       "org-app-i42-e0-r1-writer-a1",
		Repo:        "org/app",
		IssueNumber: 42,
		IssueTitle:  "Fix auth timing & add helper",
		Branch:      "fix/42-auth-timing",
		BaseBranch:  "main",
		BaseSHA:     "1111111111111111111111111111111111111111",
		HeadSHA:     "2222222222222222222222222222222222222222",
		Contract: &workflow.TaskContract{
			ChangeLabel: "change:fix",
			ChangeType:  "fix",
			OwningPaths: []string{"internal/auth/**"},
			AcceptanceCriteria: []workflow.AcceptanceCriterion{
				{ID: "AC-1", Text: "Use constant-time comparison"},
				{ID: "AC-2", Text: "Keep " + secretToken + " redacted"},
			},
			Verification: []string{"go test ./internal/auth/..."},
		},
		Gate: gate.GateReport{
			Verdict: gate.VerdictPassed,
			Steps: []gate.StepOutcome{
				{Step: 1, Name: "diff_policy", Status: gate.StepPassed},
				{Step: 5, Name: "verify_tests", Status: gate.StepPassed},
			},
			Diff: gate.DiffSummary{
				ChangedFiles:         []string{"internal/auth/verify.go", "internal/auth/verify_test.go", "pkg/extra/helper.go"},
				ExistingChangedFiles: []string{"internal/auth/verify.go", "internal/auth/verify_test.go", "pkg/extra/helper.go"},
				FilesChangedCount:    3,
				AddedLines:           42,
				DeletedLines:         7,
				TotalDiffLines:       49,
				RawDiff:              "+func TestConstantTimeVerify(t *testing.T) {}\n",
			},
			OwningPaths: gate.OwningPathsResult{
				UnlockedOutOfScopeFiles: []string{"pkg/extra/helper.go"},
			},
			OutOfScopeCallouts: []string{"Unlocked out-of-scope edit: pkg/extra/helper.go"},
			TestChangeCallouts: []string{"Factory-Test-Change: Updated legacy fixture " + customCred},
			RedToGreen: gate.RedToGreenStatus{
				Evaluated:          true,
				RedToGreenVerified: true,
			},
			Mutation: gate.MutationReport{
				Evaluated:     true,
				KilledMutants: 8,
				TotalMutants:  10,
				Efficacy:      80.0,
				MinEfficacy:   75,
			},
		},
		Usage: core.LLMUsage{
			InputTokens:      1000,
			OutputTokens:     400,
			CacheReadTokens:  7000,
			CacheWriteTokens: 2000,
			CostUSD:          0.1234,
		},
		Model:          "anthropic/claude-sonnet-4-6",
		ModelTier:      "standard",
		Attempts:       2,
		PromptHash:     "abcdef0123456789",
		SecretLiterals: []string{customCred},
	})

	for _, want := range []string{
		"Closes #42",
		"## 1. AC Verification Matrix",
		"`TestConstantTimeVerify`",
		"## 2. Risk Badge & Triggers",
		"## 3. Tamper-Proof Tier-0 / Tier-0.5 Receipt",
		"Verified Red→Green Reproduction",
		"Out-of-Scope `owning_paths` Callouts",
		"pkg/extra/helper.go",
		"`Factory-Test-Change:` Callouts",
		"80.0% efficacy (8 killed / 10 total, min 75%)",
		"## 4. Review & Cost Receipt",
		"attempts=`2`",
		"hit=`70.0%`",
		"cache_write_ratio=`0.20`",
		"$0.1234",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("PR body missing expected fragment %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, secretToken) || strings.Contains(body, customCred) {
		t.Fatalf("PR body leaked raw secret:\n%s", body)
	}
}
