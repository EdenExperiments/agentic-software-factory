package reviewengine

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestIdempotencyKeys(t *testing.T) {
	if got := PathAIdempotencyKey("owner/repo", 42, "a1b2c3d"); got != "owner/repo#42@a1b2c3d" {
		t.Fatalf("PathAIdempotencyKey = %q", got)
	}
	if got := PathBIdempotencyKey("owner/repo", 42, "a1b2c3d", 1); got != "owner/repo#42@a1b2c3d:r1" {
		t.Fatalf("PathBIdempotencyKey = %q", got)
	}
	if got := PathBIdempotencyKey("owner/repo", 42, "a1b2c3d", 0); got != "owner/repo#42@a1b2c3d:r1" {
		t.Fatalf("PathBIdempotencyKey(round=0) = %q, want :r1", got)
	}
	if _, err := FormatIdempotencyKey("", 1, "abc", 1); err == nil {
		t.Fatal("expected error for empty repo")
	}
	if _, err := FormatIdempotencyKey("o/r", 0, "abc", 1); err == nil {
		t.Fatal("expected error for non-positive ref number")
	}
	if _, err := FormatIdempotencyKey("o/r", 1, "", 1); err == nil {
		t.Fatal("expected error for empty sha")
	}
	if _, err := FormatIdempotencyKey("o/r", 1, "abc", -1); err == nil {
		t.Fatal("expected error for negative round")
	}
}

func TestSeverityFloorsAndDecision(t *testing.T) {
	concerns := []config.ReviewConcernConfig{
		{Name: "auth-floor", Paths: []string{"internal/auth/**"}, MinSeverity: "high"},
		{Name: "cannot-lower", Paths: []string{"internal/crypto/**"}, MinSeverity: "low"},
	}

	tests := []struct {
		name         string
		findings     []Finding
		sendBack     Severity
		wantOverall  Severity
		wantDecision Decision
	}{
		{
			name:         "no findings approves",
			findings:     nil,
			sendBack:     SeverityLow,
			wantOverall:  SeverityNone,
			wantDecision: DecisionApprove,
		},
		{
			name: "low finding below high threshold approves",
			findings: []Finding{
				{ID: "F-01", FindingType: FindingTypeDefect, Fingerprint: "fp1", Lens: LensCorrectness, Severity: SeverityLow, File: "pkg/util.go", Line: 10, Title: "minor"},
			},
			sendBack:     SeverityHigh,
			wantOverall:  SeverityLow,
			wantDecision: DecisionApprove,
		},
		{
			name: "breaks_ac floors severity at high and sends back",
			findings: []Finding{
				{ID: "F-01", FindingType: FindingTypeDefect, Fingerprint: "fp1", Lens: LensCorrectness, Severity: SeverityLow, BreaksAC: true, ACID: "AC-1", File: "pkg/util.go", Line: 10, Title: "misses AC-1"},
			},
			sendBack:     SeverityHigh,
			wantOverall:  SeverityHigh,
			wantDecision: DecisionSendBack,
		},
		{
			name: "review concern raises severity floor",
			findings: []Finding{
				{ID: "F-01", FindingType: FindingTypeDefect, Fingerprint: "fp1", Lens: LensSecurity, Severity: SeverityLow, File: "internal/auth/tok.go", Line: 10, Title: "weak check"},
			},
			sendBack:     SeverityHigh,
			wantOverall:  SeverityHigh,
			wantDecision: DecisionSendBack,
		},
		{
			name: "review concern never lowers severity",
			findings: []Finding{
				{ID: "F-01", FindingType: FindingTypeDefect, Fingerprint: "fp1", Lens: LensSecurity, Severity: SeverityCritical, File: "internal/crypto/key.go", Line: 5, Title: "critical leak"},
			},
			sendBack:     SeverityCritical,
			wantOverall:  SeverityCritical,
			wantDecision: DecisionSendBack,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			overall := ComputeOverallSeverity(tc.findings, concerns)
			if overall != tc.wantOverall {
				t.Fatalf("overall = %q, want %q", overall, tc.wantOverall)
			}
			dec := ComputeDecision(overall, tc.sendBack)
			if dec != tc.wantDecision {
				t.Fatalf("decision = %q, want %q", dec, tc.wantDecision)
			}
		})
	}
}

func TestResolveCriticModel(t *testing.T) {
	tests := []struct {
		name       string
		writer     string
		primary    string
		alt        string
		configured map[string]bool
		wantModel  string
		wantSame   bool
	}{
		{
			name:       "single provider mode uses same family",
			writer:     "anthropic/claude-sonnet-4-6",
			primary:    "anthropic/claude-sonnet-4-6",
			alt:        "openai/gpt-5.2",
			configured: map[string]bool{"anthropic": true},
			wantModel:  "anthropic/claude-sonnet-4-6",
			wantSame:   true,
		},
		{
			name:       "second provider configured activates cross-family critic",
			writer:     "anthropic/claude-sonnet-4-6",
			primary:    "anthropic/claude-sonnet-4-6",
			alt:        "openai/gpt-5.2",
			configured: map[string]bool{"anthropic": true, "openai": true},
			wantModel:  "openai/gpt-5.2",
			wantSame:   false,
		},
		{
			name:       "empty configured map infers cross-family from model refs",
			writer:     "anthropic/claude-sonnet-4-6",
			primary:    "anthropic/claude-sonnet-4-6",
			alt:        "openai/gpt-5.2",
			configured: nil,
			wantModel:  "openai/gpt-5.2",
			wantSame:   false,
		},
		{
			name:       "fallback to writer when critic providers unavailable",
			writer:     "anthropic/claude-sonnet-4-6",
			primary:    "google/gemini-2.5-flash",
			alt:        "openai/gpt-5.2",
			configured: map[string]bool{"anthropic": true},
			wantModel:  "anthropic/claude-sonnet-4-6",
			wantSame:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, same := ResolveCriticModel(tc.writer, tc.primary, tc.alt, tc.configured)
			if model != tc.wantModel || same != tc.wantSame {
				t.Fatalf("got (%q, %v), want (%q, %v)", model, same, tc.wantModel, tc.wantSame)
			}
		})
	}
}

func TestDetectNonConvergence(t *testing.T) {
	prior := []Finding{
		{ID: "F-01", Fingerprint: "sec-hmac:internal/auth/token.go", Lens: LensSecurity, File: "internal/auth/token.go", Symbol: "VerifyHMAC"},
		{ID: "F-02", Fingerprint: "arch-layer:pkg/a/x.go", Lens: LensArchitecture, File: "pkg/a/x.go", Title: "forbidden import"},
	}

	currentNoOverlap := []Finding{
		{ID: "F-03", Fingerprint: "bug-nil:pkg/b/y.go", Lens: LensCorrectness, File: "pkg/b/y.go", Title: "nil deref"},
	}
	if matched, nc := DetectNonConvergence(prior, currentNoOverlap); nc || len(matched) != 0 {
		t.Fatalf("expected convergence, got matched=%v nc=%v", matched, nc)
	}

	currentCanonical := []Finding{
		{ID: "F-04", Fingerprint: "different-fp:internal/auth/token.go", Lens: LensSecurity, File: "./internal/auth/token.go", Symbol: "verifyhmac"},
	}
	matched, nc := DetectNonConvergence(prior, currentCanonical)
	if !nc || !slices.Equal(matched, []string{"sec-hmac:internal/auth/token.go"}) {
		t.Fatalf("expected canonical non-convergence match, got matched=%v nc=%v", matched, nc)
	}
}

func TestReviewVerdictJSONRoundTripAndValidation(t *testing.T) {
	v, err := BuildVerdict(VerdictInput{
		IdempotencyKey: PathBIdempotencyKey("owner/repo", 42, "a1b2c3d", 1),
		Mode:           ReviewModeTaskContract,
		Risk:           RiskScore{Tier: RiskTierHigh, Score: 74, Triggers: []string{"sensitive_path:internal/auth"}},
		SendBackLevel:  SeverityHigh,
		SameFamily:     false,
		LensesRun:      []Lens{LensCorrectness, LensSecurity},
		Findings: []Finding{
			{
				ID:           "F-01",
				FindingType:  FindingTypeDefect,
				Fingerprint:  "sec-hmac-bytes-equal:internal/auth/token.go",
				Lens:         LensSecurity,
				Severity:     SeverityHigh,
				BreaksAC:     false,
				ACID:         "",
				File:         "internal/auth/token.go",
				Line:         88,
				Title:        "Missing constant-time comparison on HMAC signature",
				Evidence:     "Uses bytes.Equal instead of hmac.Equal on webhook signature",
				SuggestedFix: "Replace bytes.Equal with hmac.Equal",
			},
		},
		Usage: UsageSummary{InputTokens: 18200, CachedTokens: 14100, CacheWriteTokens: 16000, OutputTokens: 2100, CostUSD: 0.14},
	})
	if err != nil {
		t.Fatalf("BuildVerdict failed: %v", err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	decoded, err := DecodeReviewVerdict(raw)
	if err != nil {
		t.Fatalf("DecodeReviewVerdict failed: %v", err)
	}
	if decoded.Decision != DecisionSendBack || decoded.OverallSeverity != SeverityHigh {
		t.Fatalf("unexpected decoded verdict: %+v", decoded)
	}

	// Reject unknown fields.
	unknownJSON := strings.Replace(string(raw), `"schema_version":"1"`, `"schema_version":"1","extra":true`, 1)
	if _, err := DecodeReviewVerdict([]byte(unknownJSON)); err == nil {
		t.Fatal("expected error for unknown JSON field")
	}

	// Reject trailing garbage and trailing JSON values.
	if _, err := DecodeReviewVerdict(append(append([]byte{}, raw...), []byte(" garbage")...)); err == nil {
		t.Fatal("expected error for trailing non-JSON garbage")
	}
	if _, err := DecodeReviewVerdict(append(append([]byte{}, raw...), []byte(" {}")...)); err == nil {
		t.Fatal("expected error for trailing JSON object")
	}

	// Reject breaks_ac without ac_id.
	bad := v
	bad.Findings = []Finding{{
		ID: "F-01", FindingType: FindingTypeDefect, Fingerprint: "fp", Lens: LensCorrectness,
		Severity: SeverityHigh, BreaksAC: true, File: "a.go", Line: 1, Title: "bad",
	}}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected validation error when breaks_ac=true and ac_id empty")
	}
}
