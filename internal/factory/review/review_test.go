package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

type fakeReviewPort struct {
	calls    []reviewengine.ReviewRequest
	verdicts []reviewengine.ReviewVerdict
	errs     []error
}

func (f *fakeReviewPort) Review(_ context.Context, req reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	idx := len(f.calls)
	f.calls = append(f.calls, req)
	if idx < len(f.errs) && f.errs[idx] != nil {
		return reviewengine.ReviewVerdict{}, f.errs[idx]
	}
	if idx < len(f.verdicts) {
		return f.verdicts[idx], nil
	}
	return approveVerdict("org/app#42@head:r1", reviewengine.RiskTierLow, 15), nil
}

func approveVerdict(key string, tier reviewengine.RiskTier, score int) reviewengine.ReviewVerdict {
	return reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		IdempotencyKey:  key,
		Mode:            reviewengine.ReviewModeTaskContract,
		Risk:            reviewengine.RiskScore{Tier: tier, Score: score, Triggers: []string{"baseline"}},
		OverallSeverity: reviewengine.SeverityNone,
		Decision:        reviewengine.DecisionApprove,
		SameFamily:      false,
		LensesRun:       []reviewengine.Lens{reviewengine.LensCorrectness},
		Findings:        []reviewengine.Finding{},
		Usage: reviewengine.UsageSummary{
			InputTokens:  1200,
			CachedTokens: 800,
			OutputTokens: 200,
			CostUSD:      0.04,
		},
	}
}

func sendBackVerdict(key string, findings ...reviewengine.Finding) reviewengine.ReviewVerdict {
	return reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		IdempotencyKey:  key,
		Mode:            reviewengine.ReviewModeTaskContract,
		Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierHigh, Score: 72, Triggers: []string{"sensitive_path:internal/auth/token.go"}},
		OverallSeverity: reviewengine.SeverityHigh,
		Decision:        reviewengine.DecisionSendBack,
		SameFamily:      true,
		LensesRun:       []reviewengine.Lens{reviewengine.LensCorrectness, reviewengine.LensSecurity},
		Findings:        findings,
		Usage: reviewengine.UsageSummary{
			InputTokens:  2000,
			CachedTokens: 1500,
			OutputTokens: 400,
			CostUSD:      0.09,
		},
	}
}

func TestCoordinator_ReviewRound_TableDriven(t *testing.T) {
	t.Parallel()

	findingHMAC := reviewengine.Finding{
		ID:           "F-01",
		FindingType:  reviewengine.FindingTypeDefect,
		Fingerprint:  "sec-hmac:internal/auth/token.go",
		Lens:         reviewengine.LensSecurity,
		Severity:     reviewengine.SeverityHigh,
		File:         "internal/auth/token.go",
		Line:         42,
		Title:        "Missing constant-time comparison",
		Evidence:     "uses bytes.Equal",
		SuggestedFix: "use hmac.Equal",
		Symbol:       "VerifyToken",
	}
	findingRenamedFP := findingHMAC
	findingRenamedFP.ID = "F-02"
	findingRenamedFP.Fingerprint = "sec-hmac-renamed:internal/auth/token.go"

	findingDistinct := reviewengine.Finding{
		ID:           "F-03",
		FindingType:  reviewengine.FindingTypeDefect,
		Fingerprint:  "corr-nil:internal/auth/session.go",
		Lens:         reviewengine.LensCorrectness,
		Severity:     reviewengine.SeverityHigh,
		File:         "internal/auth/session.go",
		Line:         19,
		Title:        "Nil dereference on empty session",
		SuggestedFix: "check session != nil",
		Symbol:       "LoadSession",
	}

	tests := []struct {
		name             string
		round            int
		baseSHA          string
		prevHeadSHA      string
		headSHA          string
		maxRounds        int
		prior            []reviewengine.Finding
		verdict          reviewengine.ReviewVerdict
		wantOutcome      Outcome
		wantIncremental  bool
		wantDiffFrom     string
		wantReadyToPush  bool
		wantMarkDraft    bool
		wantNonConverged bool
		wantMaxReached   bool
		wantAddLabels    []string
	}{
		{
			name:            "round 1 approve clears push and ready PR",
			round:           1,
			baseSHA:         "base111",
			headSHA:         "head111",
			maxRounds:       3,
			verdict:         approveVerdict("org/app#42@head111:r1", reviewengine.RiskTierLow, 18),
			wantOutcome:     OutcomeApproved,
			wantIncremental: false,
			wantDiffFrom:    "base111",
			wantReadyToPush: true,
			wantMarkDraft:   false,
		},
		{
			name:            "round 1 send back returns actionable feedback",
			round:           1,
			baseSHA:         "base111",
			headSHA:         "head111",
			maxRounds:       3,
			verdict:         sendBackVerdict("org/app#42@head111:r1", findingHMAC),
			wantOutcome:     OutcomeSendBack,
			wantIncremental: false,
			wantDiffFrom:    "base111",
			wantReadyToPush: false,
			wantMarkDraft:   false,
		},
		{
			name:            "round 2 incremental approve narrows diff to prev_head..head",
			round:           2,
			baseSHA:         "base111",
			prevHeadSHA:     "head111",
			headSHA:         "head222",
			maxRounds:       3,
			prior:           []reviewengine.Finding{findingHMAC},
			verdict:         approveVerdict("org/app#42@head222:r2", reviewengine.RiskTierMedium, 35),
			wantOutcome:     OutcomeApproved,
			wantIncremental: true,
			wantDiffFrom:    "head111",
			wantReadyToPush: true,
			wantMarkDraft:   false,
		},
		{
			name:             "round 2 exact repeated fingerprint halts as non-converged Draft PR",
			round:            2,
			baseSHA:          "base111",
			prevHeadSHA:      "head111",
			headSHA:          "head222",
			maxRounds:        3,
			prior:            []reviewengine.Finding{findingHMAC},
			verdict:          sendBackVerdict("org/app#42@head222:r2", findingHMAC),
			wantOutcome:      OutcomeNeedsAttention,
			wantIncremental:  true,
			wantDiffFrom:     "head111",
			wantReadyToPush:  false,
			wantMarkDraft:    true,
			wantNonConverged: true,
			wantAddLabels:    []string{workflow.LabelNeedsAttention},
		},
		{
			name:             "round 2 canonical key match halts even when fingerprint changed",
			round:            2,
			baseSHA:          "base111",
			prevHeadSHA:      "head111",
			headSHA:          "head222",
			maxRounds:        3,
			prior:            []reviewengine.Finding{findingHMAC},
			verdict:          sendBackVerdict("org/app#42@head222:r2", findingRenamedFP),
			wantOutcome:      OutcomeNeedsAttention,
			wantIncremental:  true,
			wantDiffFrom:     "head111",
			wantReadyToPush:  false,
			wantMarkDraft:    true,
			wantNonConverged: true,
			wantAddLabels:    []string{workflow.LabelNeedsAttention},
		},
		{
			name:            "max rounds reached with distinct finding halts as Draft PR",
			round:           3,
			baseSHA:         "base111",
			prevHeadSHA:     "head222",
			headSHA:         "head333",
			maxRounds:       3,
			prior:           []reviewengine.Finding{findingHMAC},
			verdict:         sendBackVerdict("org/app#42@head333:r3", findingDistinct),
			wantOutcome:     OutcomeNeedsAttention,
			wantIncremental: true,
			wantDiffFrom:    "head222",
			wantReadyToPush: false,
			wantMarkDraft:   true,
			wantMaxReached:  true,
			wantAddLabels:   []string{workflow.LabelNeedsAttention},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			port := &fakeReviewPort{verdicts: []reviewengine.ReviewVerdict{tc.verdict}}
			var gotFrom, gotTo string
			coord, err := NewCoordinator(CoordinatorConfig{
				Port: port,
				DiffFn: func(_ context.Context, _, fromSHA, toSHA string) (string, []string, error) {
					gotFrom, gotTo = fromSHA, toSHA
					return "diff --git a/x.go b/x.go\n+ok\n", []string{"internal/auth/token.go"}, nil
				},
				SnapshotFn: func(_ context.Context, _, _ string, touched []string) (map[string]string, error) {
					return map[string]string{touched[0]: "package auth\n"}, nil
				},
			})
			if err != nil {
				t.Fatalf("NewCoordinator: %v", err)
			}

			res, err := coord.ReviewRound(context.Background(), RoundRequest{
				RepoFullName:  "org/app",
				IssueNumber:   42,
				BaseSHA:       tc.baseSHA,
				PrevHeadSHA:   tc.prevHeadSHA,
				HeadSHA:       tc.headSHA,
				Round:         tc.round,
				OwningPaths:   []string{"internal/auth/**"},
				ReviewConfig:  config.ReviewConfig{Enabled: true, MaxRounds: tc.maxRounds},
				PriorFindings: tc.prior,
			})
			if err != nil {
				t.Fatalf("ReviewRound: %v", err)
			}
			if res.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q", res.Outcome, tc.wantOutcome)
			}
			if res.Incremental != tc.wantIncremental || gotFrom != tc.wantDiffFrom || gotTo != tc.headSHA {
				t.Fatalf("diff range = (%s..%s, inc=%v), want (%s..%s, inc=%v)",
					gotFrom, gotTo, res.Incremental, tc.wantDiffFrom, tc.headSHA, tc.wantIncremental)
			}
			if res.ReadyToPush != tc.wantReadyToPush || res.MarkDraft != tc.wantMarkDraft {
				t.Fatalf("ready=%v draft=%v, want ready=%v draft=%v",
					res.ReadyToPush, res.MarkDraft, tc.wantReadyToPush, tc.wantMarkDraft)
			}
			if res.NonConverged != tc.wantNonConverged || res.MaxRoundsReached != tc.wantMaxReached {
				t.Fatalf("nonConverged=%v maxReached=%v, want (%v, %v)",
					res.NonConverged, res.MaxRoundsReached, tc.wantNonConverged, tc.wantMaxReached)
			}
			if !slices.Equal(res.AddLabels, tc.wantAddLabels) {
				t.Fatalf("addLabels = %v, want %v", res.AddLabels, tc.wantAddLabels)
			}
			if len(port.calls) != 1 {
				t.Fatalf("expected 1 port call, got %d", len(port.calls))
			}
			call := port.calls[0]
			if call.Mode != reviewengine.ReviewModeTaskContract || call.Publish != reviewengine.PublishModeCallerManaged {
				t.Fatalf("unexpected mode/publish: %s/%s", call.Mode, call.Publish)
			}
			if tc.wantIncremental && call.PrevHeadSHA != tc.prevHeadSHA {
				t.Fatalf("expected PrevHeadSHA %q forwarded on round >= 2, got %q", tc.prevHeadSHA, call.PrevHeadSHA)
			}
			if tc.wantOutcome == OutcomeSendBack && !strings.Contains(res.FeedbackSummary, findingHMAC.Fingerprint) {
				t.Fatalf("expected send_back feedback to contain fingerprint %q, got %s", findingHMAC.Fingerprint, res.FeedbackSummary)
			}
		})
	}
}

func TestCoordinator_Round1SendBackThenRound2IncrementalApprove(t *testing.T) {
	t.Parallel()

	f1 := reviewengine.Finding{
		ID:          "F-01",
		FindingType: reviewengine.FindingTypeDefect,
		Fingerprint: "corr-err:internal/svc/run.go",
		Lens:        reviewengine.LensCorrectness,
		Severity:    reviewengine.SeverityHigh,
		File:        "internal/svc/run.go",
		Line:        12,
		Title:       "Dropped error return",
		Symbol:      "Run",
	}
	port := &fakeReviewPort{
		verdicts: []reviewengine.ReviewVerdict{
			sendBackVerdict("org/app#7@sha1:r1", f1),
			approveVerdict("org/app#7@sha2:r2", reviewengine.RiskTierMedium, 32),
		},
	}
	var ranges []string
	coord, err := NewCoordinator(CoordinatorConfig{
		Port: port,
		DiffFn: func(_ context.Context, _, fromSHA, toSHA string) (string, []string, error) {
			ranges = append(ranges, fromSHA+".."+toSHA)
			return "diff " + fromSHA + ".." + toSHA, []string{"internal/svc/run.go"}, nil
		},
		SnapshotFn: func(_ context.Context, _, _ string, _ []string) (map[string]string, error) {
			return map[string]string{"internal/svc/run.go": "package svc\n"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}

	r1, err := coord.ReviewRound(context.Background(), RoundRequest{
		RepoFullName: "org/app",
		IssueNumber:  7,
		BaseSHA:      "base0",
		HeadSHA:      "sha1",
		Round:        1,
		ReviewConfig: config.ReviewConfig{Enabled: true, MaxRounds: 3},
	})
	if err != nil || r1.Outcome != OutcomeSendBack {
		t.Fatalf("round 1 failed: res=%+v err=%v", r1, err)
	}

	r2, err := coord.ReviewRound(context.Background(), RoundRequest{
		RepoFullName:  "org/app",
		IssueNumber:   7,
		BaseSHA:       "base0",
		PrevHeadSHA:   "sha1",
		HeadSHA:       "sha2",
		Round:         2,
		PriorFindings: r1.Verdict.Findings,
		ReviewConfig:  config.ReviewConfig{Enabled: true, MaxRounds: 3},
	})
	if err != nil || r2.Outcome != OutcomeApproved || !r2.ReadyToPush || !r2.Incremental {
		t.Fatalf("round 2 failed: res=%+v err=%v", r2, err)
	}
	if !slices.Equal(ranges, []string{"base0..sha1", "sha1..sha2"}) {
		t.Fatalf("unexpected diff ranges: %v", ranges)
	}
	if len(port.calls[1].PriorFindings) != 1 || port.calls[1].PriorFindings[0].Fingerprint != f1.Fingerprint {
		t.Fatalf("expected round 1 findings preserved in round 2 call, got %+v", port.calls[1].PriorFindings)
	}
}

func TestDefaultLocalDiffAndOpenRootSnapshots(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "core.fsmonitor=false"}, args...)...)
		cmd.Dir = repo
		cmd.Env = agentruntime.HardenedGitEnv(
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package p\nfunc A() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "--no-verify", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package p\nfunc A() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "--no-verify", "-m", "r1")
	r1SHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "b.go"), []byte("package p\nfunc B() int { return 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "b.go")
	runGit("commit", "--no-verify", "-m", "r2")
	r2SHA := runGit("rev-parse", "HEAD")

	// Add symlink pointing outside repo; openRoot reader must ignore it.
	if err := os.Symlink("/etc/passwd", filepath.Join(repo, "evil_link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	diffText, touched, err := defaultLocalDiff(context.Background(), repo, r1SHA, r2SHA)
	if err != nil {
		t.Fatalf("defaultLocalDiff: %v", err)
	}
	if !slices.Equal(touched, []string{"b.go"}) {
		t.Fatalf("incremental touched = %v, want [b.go]", touched)
	}
	if !strings.Contains(diffText, "func B()") || strings.Contains(diffText, "func A()") {
		t.Fatalf("expected only incremental b.go diff, got:\n%s", diffText)
	}

	snaps, err := readSnapshotsViaOpenRoot(context.Background(), repo, r2SHA, []string{"b.go", "../escape", "evil_link"})
	if err != nil {
		t.Fatalf("readSnapshotsViaOpenRoot: %v", err)
	}
	if len(snaps) != 1 || !strings.Contains(snaps["b.go"], "func B()") {
		t.Fatalf("unexpected snapshots map: %+v", snaps)
	}
	if baseSHA == r1SHA {
		t.Fatal("expected distinct SHAs")
	}
}

func TestRenderPRBody_Full2MinuteBodyOutOfScopeAndRedaction(t *testing.T) {
	t.Parallel()

	secretToken := "ghp_" + "1234567890abcdef" + "1234567890abcdef1234"
	customCred := "factory-run-cred-xyz123456789"
	verdict := sendBackVerdict("org/app#42@2222222:r2", reviewengine.Finding{
		ID:          "F-01",
		FindingType: reviewengine.FindingTypeDefect,
		Fingerprint: "sec-hmac:internal/auth/verify.go",
		Lens:        reviewengine.LensSecurity,
		Severity:    reviewengine.SeverityHigh,
		BreaksAC:    true,
		ACID:        "AC-1",
		File:        "internal/auth/verify.go",
		Line:        42,
		Title:       "Non-constant-time comparison leaking " + secretToken,
	})
	verdict.NonConverged = true
	verdict.RepeatedFingerprints = []string{"sec-hmac:internal/auth/verify.go"}

	body := RenderPRBody(PRBodyInput{
		TaskID:               "task-42",
		RunID:                "run-42",
		Repo:                 "org/app",
		IssueNumber:          42,
		IssueTitle:           "Fix HMAC verification",
		Branch:               "fix/42-hmac",
		BaseBranch:           "main",
		BaseSHA:              "1111111111111111111111111111111111111111",
		HeadSHA:              "2222222222222222222222222222222222222222",
		IsDraft:              true,
		NeedsAttentionReason: "repeated finding sec-hmac:internal/auth/verify.go",
		Contract: &workflow.TaskContract{
			ChangeLabel: "change:fix",
			OwningPaths: []string{"internal/auth/**"},
			AcceptanceCriteria: []workflow.AcceptanceCriterion{
				{ID: "AC-1", Text: "Use hmac.Equal"},
			},
			Verification: []string{"go test ./internal/auth/..."},
		},
		Gate: gate.GateReport{
			Verdict: gate.VerdictPassed,
			Diff: gate.DiffSummary{
				ChangedFiles:         []string{"internal/auth/verify.go", "pkg/extra/util.go"},
				ExistingChangedFiles: []string{"internal/auth/verify.go", "pkg/extra/util.go"},
				FilesChangedCount:    2,
				AddedLines:           18,
				DeletedLines:         4,
				TotalDiffLines:       22,
			},
			OwningPaths: gate.OwningPathsResult{
				UnlockedOutOfScopeFiles: []string{"pkg/extra/util.go"},
			},
			OutOfScopeCallouts: []string{"Unlocked out-of-scope edit: pkg/extra/util.go"},
			RedToGreen:         gate.RedToGreenStatus{Evaluated: true, RedToGreenVerified: true},
			Mutation:           gate.MutationReport{Evaluated: true, KilledMutants: 9, TotalMutants: 10, Efficacy: 90.0, MinEfficacy: 75},
		},
		Verdict: &verdict,
		WriterUsage: core.LLMUsage{
			InputTokens:      1000,
			OutputTokens:     400,
			CacheReadTokens:  7000,
			CacheWriteTokens: 2000,
			CostUSD:          0.11,
		},
		Model:          "anthropic/claude-sonnet-4-6",
		ModelTier:      "standard",
		Attempts:       2,
		ReviewRounds:   2,
		PromptHash:     "abcdef0123456789",
		SecretLiterals: []string{customCred},
	})

	for _, want := range []string{
		"Closes #42",
		"Draft PR (`factory:needs-attention`)",
		"## 1. AC Verification Matrix",
		"## 2. Risk Badge & Triggers",
		"score `72/100`",
		"## 3. Tamper-Proof Tier-0 / Tier-0.5 Receipt",
		"Verified Red→Green Reproduction",
		"Out-of-Scope `owning_paths` Callouts",
		"pkg/extra/util.go",
		"## 4. Review Verdict & Findings",
		"`NON_CONVERGED`",
		"`sec-hmac:internal/auth/verify.go`",
		"## 5. Cost Breakdown USD",
		"writer=`$0.1100`, review=`$0.0900`, total=`$0.2000`",
		"hit=`70.0%`",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("PR body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, secretToken) || strings.Contains(body, customCred) {
		t.Fatalf("PR body leaked raw secret:\n%s", body)
	}
}
