package reviewengine

import (
	"slices"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestScoreChangeRisk(t *testing.T) {
	tests := []struct {
		name         string
		input        RiskInput
		wantTier     RiskTier
		wantMinScore int
		wantMaxScore int
		wantTriggers []string
	}{
		{
			name:         "minimal low risk change",
			input:        RiskInput{FilesChanged: []string{"pkg/util/str.go"}, DiffLines: 20},
			wantTier:     RiskTierLow,
			wantMinScore: 0,
			wantMaxScore: 24,
		},
		{
			name: "medium risk via diff size and exported API",
			input: RiskInput{
				FilesChanged:       []string{"pkg/a/a.go", "pkg/a/b.go"},
				DiffLines:          150,
				ExportedAPIChanges: true,
			},
			wantTier:     RiskTierMedium,
			wantMinScore: 30,
			wantMaxScore: 30,
			wantTriggers: []string{"diff_lines:gt_100", "exported_api_change"},
		},
		{
			name: "high risk sensitive path plus diff lines",
			input: RiskInput{
				FilesChanged: []string{"internal/auth/token.go"},
				DiffLines:    450,
			},
			wantTier:     RiskTierHigh,
			wantMinScore: 50,
			wantMaxScore: 50,
			wantTriggers: []string{"diff_lines:gt_400", "sensitive_path:internal/auth"},
		},
		{
			name: "critical risk schema migration plus sast plus mutation drop",
			input: RiskInput{
				FilesChanged:          []string{"internal/durable/migrations/0002.sql"},
				DiffLines:             50,
				SASTFindingsCount:     2,
				MutationEfficacyDelta: -12,
				TestWeakeningFlag:     true,
			},
			wantTier:     RiskTierCritical,
			wantMinScore: 85,
			wantMaxScore: 85,
			wantTriggers: []string{"mutation_efficacy_delta:-12", "sast_findings:2", "schema_migration", "test_weakening"},
		},
		{
			name: "score clamped at 100",
			input: RiskInput{
				FilesChanged: []string{
					"internal/auth/a.go", "internal/durable/migrations/1.sql", "go.mod",
					"f1.go", "f2.go", "f3.go", "f4.go", "f5.go", "f6.go", "f7.go",
					"f8.go", "f9.go", "f10.go", "f11.go", "f12.go",
				},
				DiffLines:                900,
				ExportedAPIChanges:       true,
				SASTFindingsCount:        3,
				CodeQualityFindingsCount: 2,
				MutationEfficacyDelta:    -15,
				TestWeakeningFlag:        true,
				UnlockedOutOfScopePaths:  []string{"pkg/other/x.go"},
			},
			wantTier:     RiskTierCritical,
			wantMinScore: 100,
			wantMaxScore: 100,
		},
		{
			name: "concern raises tier floor",
			input: RiskInput{
				FilesChanged: []string{"pkg/policy/rules.go"},
				DiffLines:    5,
				Concerns: []config.ReviewConcernConfig{
					{Name: "policy-floor", Paths: []string{"pkg/policy/**"}, MinSeverity: "critical"},
				},
			},
			wantTier:     RiskTierCritical,
			wantMinScore: 75,
			wantMaxScore: 100,
			wantTriggers: []string{"concern:policy-floor", "sensitive_path:pkg/policy"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ScoreChangeRisk(tc.input)
			if got.Tier != tc.wantTier {
				t.Fatalf("tier = %q, want %q (score=%d, triggers=%v)", got.Tier, tc.wantTier, got.Score, got.Triggers)
			}
			if got.Score < tc.wantMinScore || got.Score > tc.wantMaxScore {
				t.Fatalf("score = %d, want in [%d, %d]", got.Score, tc.wantMinScore, tc.wantMaxScore)
			}
			for _, tr := range tc.wantTriggers {
				if !slices.Contains(got.Triggers, tr) {
					t.Errorf("missing trigger %q in %v", tr, got.Triggers)
				}
			}
			// Determinism check: repeated calls produce identical output.
			got2 := ScoreChangeRisk(tc.input)
			if got2.Tier != got.Tier || got2.Score != got.Score || !slices.Equal(got2.Triggers, got.Triggers) {
				t.Fatalf("non-deterministic result: %+v vs %+v", got, got2)
			}
		})
	}
}

func TestSelectLenses(t *testing.T) {
	tests := []struct {
		name  string
		input RiskInput
		risk  RiskScore
		want  []Lens
	}{
		{
			name:  "skip LLM on low risk when configured",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go"}, SkipLLMOnLowRisk: true},
			risk:  RiskScore{Tier: RiskTierLow, Score: 5},
			want:  nil,
		},
		{
			name:  "single package low risk runs correctness only",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go"}},
			risk:  RiskScore{Tier: RiskTierLow, Score: 5},
			want:  []Lens{LensCorrectness},
		},
		{
			name:  "change fix on low risk adds test integrity",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go"}, ChangeLabel: "change:fix"},
			risk:  RiskScore{Tier: RiskTierLow, Score: 5},
			want:  []Lens{LensCorrectness, LensTestIntegrity},
		},
		{
			name:  "low risk with sensitive path adds security",
			input: RiskInput{FilesChanged: []string{"internal/auth/x.go"}},
			risk:  RiskScore{Tier: RiskTierLow, Score: 5},
			want:  []Lens{LensCorrectness, LensSecurity},
		},
		{
			name:  "low risk cross-package adds architecture",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go", "pkg/b/y.go"}},
			risk:  RiskScore{Tier: RiskTierLow, Score: 5},
			want:  []Lens{LensCorrectness, LensArchitecture},
		},
		{
			name:  "medium risk activates core 4 lenses",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go"}},
			risk:  RiskScore{Tier: RiskTierMedium, Score: 30},
			want:  []Lens{LensCorrectness, LensSecurity, LensArchitecture, LensTestIntegrity},
		},
		{
			name: "docs and dependency manifests activate all 6 lenses at medium+",
			input: RiskInput{
				FilesChanged:       []string{"pkg/a/x.go", "docs/architecture/review-and-intake.md", "go.mod"},
				ExportedAPIChanges: true,
			},
			risk: RiskScore{Tier: RiskTierHigh, Score: 60},
			want: AllLenses(),
		},
		{
			name:  "unlocked out-of-scope owning paths activates architecture",
			input: RiskInput{FilesChanged: []string{"pkg/a/x.go"}, UnlockedOutOfScopePaths: []string{"pkg/other/z.go"}},
			risk:  RiskScore{Tier: RiskTierLow, Score: 10},
			want:  []Lens{LensCorrectness, LensArchitecture},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectLenses(tc.input, tc.risk)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("SelectLenses() = %v, want %v", got, tc.want)
			}
		})
	}
}
