package reviewservice_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/codeintel"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

type stubEngine struct {
	calls   atomic.Int32
	verdict reviewengine.ReviewVerdict
	err     error
	lastReq reviewengine.ReviewRequest
	mu      sync.Mutex
}

func (e *stubEngine) Review(_ context.Context, req reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	e.calls.Add(1)
	e.mu.Lock()
	e.lastReq = req
	e.mu.Unlock()
	if e.err != nil {
		return reviewengine.ReviewVerdict{}, e.err
	}
	v := e.verdict
	if v.SchemaVersion == "" {
		v.SchemaVersion = reviewengine.SchemaVersion
	}
	if v.Mode == "" {
		v.Mode = req.Mode
	}
	return v, nil
}

type stubBudget struct {
	mu       sync.Mutex
	allowed  bool
	reason   string
	reserved []core.BudgetReserveRequest
	settled  []core.BudgetSettleRequest
	released []string
}

func (b *stubBudget) CanReserve(_ context.Context, _ core.BudgetReserveRequest) (bool, error) {
	return b.allowed, nil
}

func (b *stubBudget) Reserve(_ context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved = append(b.reserved, req)
	return core.BudgetReserveResult{ReservationID: "res-" + req.RunID, Allowed: b.allowed, Reason: b.reason}, nil
}

func (b *stubBudget) Settle(_ context.Context, req core.BudgetSettleRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settled = append(b.settled, req)
	return nil
}

func (b *stubBudget) Release(_ context.Context, reservationID string, _ int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = append(b.released, reservationID)
	return nil
}

type stubTestRunner struct {
	called atomic.Bool
	result reviewservice.PathATestResult
}

func (r *stubTestRunner) RunTier0Tests(_ context.Context, _ reviewservice.PathATestRequest) (reviewservice.PathATestResult, error) {
	r.called.Store(true)
	return r.result, nil
}

func sampleVerdict(mode reviewengine.ReviewMode, decision reviewengine.Decision, sev reviewengine.Severity, cost float64) reviewengine.ReviewVerdict {
	return reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		Mode:            mode,
		Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierHigh, Score: 70, Triggers: []string{"auth"}},
		OverallSeverity: sev,
		Decision:        decision,
		SameFamily:      true,
		LensesRun:       []reviewengine.Lens{reviewengine.LensCorrectness, reviewengine.LensSecurity},
		Findings: []reviewengine.Finding{
			{
				ID:          "F-01",
				FindingType: reviewengine.FindingTypeDefect,
				Fingerprint: "sec-hmac:internal/auth/token.go",
				Lens:        reviewengine.LensSecurity,
				Severity:    reviewengine.SeverityHigh,
				File:        "internal/auth/token.go",
				Line:        13,
				Title:       "Missing hmac.Equal",
				Evidence:    "compareBytes used instead of hmac.Equal",
			},
			{
				ID:          "F-02",
				FindingType: reviewengine.FindingTypeOmission,
				Fingerprint: "doc-adr:docs/arch.md",
				Lens:        reviewengine.LensDocsADRFreshness,
				Severity:    reviewengine.SeverityLow,
				File:        "docs/arch.md",
				Line:        0,
				Title:       "Missing doc update",
				Evidence:    "API changed without doc update",
			},
		},
		Usage: reviewengine.UsageSummary{InputTokens: 2000, CachedTokens: 8000, OutputTokens: 500, CostUSD: cost},
	}
}

func TestService_PathB_IdempotencyBudgetAndMetrics(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	store := reviewservice.NewMemoryStore()
	eng := &stubEngine{verdict: sampleVerdict(reviewengine.ReviewModeTaskContract, reviewengine.DecisionSendBack, reviewengine.SeverityHigh, 0.25)}
	budget := &stubBudget{allowed: true}

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:  store,
		Engine: eng,
		Budget: budget,
		Clock:  core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	req := reviewengine.ReviewRequest{
		RepoFullName: "acme/app",
		IssueNumber:  42,
		BaseSHA:      "base111",
		HeadSHA:      "head222",
		Round:        1,
		ClaimEpoch:   3,
		Mode:         reviewengine.ReviewModeTaskContract,
	}

	v1, err := svc.Review(ctx, req)
	if err != nil {
		t.Fatalf("Review #1: %v", err)
	}
	wantKey := "acme/app#42@head222:r1"
	if v1.IdempotencyKey != wantKey {
		t.Fatalf("IdempotencyKey=%q, want %q", v1.IdempotencyKey, wantKey)
	}
	if len(budget.reserved) != 1 || len(budget.settled) != 1 || budget.settled[0].ActualUSD != 0.25 {
		t.Fatalf("unexpected budget calls: reserved=%+v settled=%+v", budget.reserved, budget.settled)
	}

	// Second call with identical key returns persisted verdict without re-running engine or budget.
	v2, err := svc.Review(ctx, req)
	if err != nil {
		t.Fatalf("Review #2: %v", err)
	}
	if v2.IdempotencyKey != wantKey || eng.calls.Load() != 1 || len(budget.reserved) != 1 {
		t.Fatalf("expected idempotent reuse: calls=%d reserved=%d key=%q", eng.calls.Load(), len(budget.reserved), v2.IdempotencyKey)
	}

	// Verify metrics snapshot.
	metrics, err := svc.ReadReviewMetrics(ctx)
	if err != nil {
		t.Fatalf("ReadReviewMetrics: %v", err)
	}
	if metrics.TotalReviews != 1 || metrics.SendBacks != 1 || metrics.TotalSpendUSD != 0.25 || metrics.CacheHitRate != 0.8 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
}

func TestService_PathA_EndToEndFeedbackAndTestGate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "acme", Name: "app"}
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Private:       true,
		Visibility:    forge.VisibilityPrivate,
	})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	ff.SetUserPermission(repo, "external", forge.PermissionRead)
	ff.SeedPullRequest(repo, forge.PullRequest{
		Number:  55,
		Title:   "Refactor verify",
		State:   "open",
		HeadRef: "feat/verify",
		HeadSHA: "sha55head",
		BaseRef: "main",
		BaseSHA: "sha55base",
		Author:  forge.User{Login: "alice"},
	})
	ff.SeedPRDiff(repo, 55, sampleUnifiedDiff)

	store := reviewservice.NewMemoryStore()
	eng := &stubEngine{verdict: sampleVerdict(reviewengine.ReviewModePROnly, reviewengine.DecisionSendBack, reviewengine.SeverityHigh, 0.30)}
	runner := &stubTestRunner{result: reviewservice.PathATestResult{Passed: true, SARIF: `{"runs":[]}`}}

	repoCfg := config.DefaultRepoConfig()
	repoCfg.Review.ExternalPRs.Enabled = true
	repoCfg.Review.ExternalPRs.TrustPolicy = "collaborators_only"

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:             store,
		Engine:            eng,
		Forge:             ff,
		Tracker:           ff,
		TestRunner:        runner,
		Clock:             core.FixedClock{Time: now},
		DefaultRepoConfig: repoCfg,
		AllowPublicRepos:  false,
		PathARuntime:      "docker",
		AllowPathATests:   false,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Default-OFF Path A test execution must block RunTests=true.
	if _, err := svc.ReviewPathA(ctx, reviewservice.PathAReviewRequest{Repo: repo, PRNumber: 55, RunTests: true}); !errors.Is(err, reviewservice.ErrPathATestsDisabled) {
		t.Fatalf("expected ErrPathATestsDisabled, got %v", err)
	}
	if runner.called.Load() {
		t.Fatalf("test runner must not execute when disabled")
	}

	// Normal Path A execution (static/LLM only).
	res, err := svc.ReviewPathA(ctx, reviewservice.PathAReviewRequest{Repo: repo, PRNumber: 55})
	if err != nil {
		t.Fatalf("ReviewPathA: %v", err)
	}
	if res.ReusedExisting || res.Skipped || res.Publish.CheckRunConclusion != "neutral" {
		t.Fatalf("unexpected Path A result: %+v", res)
	}
	if res.Publish.InlineCommentsPosted != 1 || res.Publish.FoldedFindingsCount != 1 {
		t.Fatalf("unexpected publish counts: %+v", res.Publish)
	}

	// Idempotent second call reuses persisted verdict without re-calling engine.
	res2, err := svc.ReviewPathA(ctx, reviewservice.PathAReviewRequest{Repo: repo, PRNumber: 55})
	if err != nil || !res2.ReusedExisting || eng.calls.Load() != 1 {
		t.Fatalf("expected idempotent reuse, got reused=%v calls=%d err=%v", res2.ReusedExisting, eng.calls.Load(), err)
	}

	// Ingest review-rating: comment linking F-01 to stored finding_id (deduped on retry).
	commentBody := "Looks mostly right.\nreview-rating: F-01 useful\nreview-rating: false_positive doc-adr:docs/arch.md"
	saved, err := svc.IngestFeedbackComment(ctx, repo, 55, "sha55head", "alice", "comment-900", commentBody)
	if err != nil {
		t.Fatalf("IngestFeedbackComment: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("expected 2 saved ratings, got %d (%+v)", len(saved), saved)
	}
	if saved[0].FindingID == nil || saved[0].Rating != "useful" {
		t.Fatalf("expected F-01 linked useful rating, got %+v", saved[0])
	}
	if saved[1].FindingID == nil || saved[1].Rating != "false_positive" {
		t.Fatalf("expected fingerprint linked false_positive rating, got %+v", saved[1])
	}

	dup, err := svc.IngestFeedbackComment(ctx, repo, 55, "sha55head", "alice", "comment-900", commentBody)
	if err != nil || len(dup) != 0 {
		t.Fatalf("expected 0 duplicate ratings on replay, got %d (err=%v)", len(dup), err)
	}
}

func TestSnapshotAdaptersAndPromptContext(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# Agents\nPure rules."), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sample\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "mathutil"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "mathutil", "add.go"), []byte("package mathutil\n\n// Add sums two ints.\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatalf("write add.go: %v", err)
	}

	rootReader, err := codeintel.OpenRootTreeReader(dir)
	if err != nil {
		t.Fatalf("OpenRootTreeReader: %v", err)
	}
	adapter := &reviewservice.TreeReaderSnapshotAdapter{Head: rootReader}
	data, err := adapter.ReadFile(ctx, reviewengine.RefHEAD, "pkg/mathutil/add.go")
	if err != nil || len(data) == 0 {
		t.Fatalf("ReadFile valid: len=%d err=%v", len(data), err)
	}
	if _, err := adapter.ReadFile(ctx, reviewengine.RefHEAD, "../escape.go"); err == nil {
		t.Fatalf("expected traversal rejection")
	}

	pc, err := reviewservice.BuildPromptContext(ctx, rootReader, "base-sha", []string{"pkg/mathutil/**"})
	if err != nil {
		t.Fatalf("BuildPromptContext: %v", err)
	}
	if pc.AgentsMD == "" || pc.PromptHash == "" || pc.Summary == "" {
		t.Fatalf("expected populated PromptContext, got %+v", pc)
	}

	// Ensure raw JSON verdict decode/round-trip works for ForgeSnapshotReader path checks.
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID:            forge.RepoID{Owner: "acme", Name: "app"},
		FullName:      "acme/app",
		DefaultBranch: "main",
		Private:       true,
		Visibility:    forge.VisibilityPrivate,
	})
	fReader := &reviewservice.ForgeSnapshotReader{
		Forge:   ff,
		Repo:    forge.RepoID{Owner: "acme", Name: "app"},
		HeadSHA: "h1",
		BaseSHA: "b1",
	}
	if _, err := fReader.ReadFile(ctx, "HEAD", "../../etc/passwd"); err == nil {
		t.Fatalf("expected traversal rejection on ForgeSnapshotReader")
	}

	// Ensure PathAReviewJobArgs JSON round-trip preserves fields.
	args := reviewservice.PathAReviewJobArgs{Request: reviewservice.PathAReviewRequest{
		Repo:     forge.RepoID{Owner: "acme", Name: "app"},
		PRNumber: 9,
		HeadSHA:  "abc",
	}}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	var decoded reviewservice.PathAReviewJobArgs
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	if decoded.Request.PRNumber != 9 || decoded.Request.HeadSHA != "abc" {
		t.Fatalf("unexpected decoded args: %+v", decoded)
	}
}

func TestService_PathA_EnabledWithRunsc(t *testing.T) {
	ctx := context.Background()
	repo := forge.RepoID{Owner: "acme", Name: "app"}
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID: repo, FullName: repo.String(), DefaultBranch: "main", Private: true, Visibility: forge.VisibilityPrivate,
	})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	ff.SeedPullRequest(repo, forge.PullRequest{
		Number: 88, State: "open", HeadRef: "feat/r", HeadSHA: "sha88", BaseRef: "main", Author: forge.User{Login: "alice"},
	})
	ff.SeedPRDiff(repo, 88, sampleUnifiedDiff)

	runner := &stubTestRunner{result: reviewservice.PathATestResult{Passed: true, SARIF: `{"version":"2.1.0"}`}}
	eng := &stubEngine{verdict: sampleVerdict(reviewengine.ReviewModePROnly, reviewengine.DecisionApprove, reviewengine.SeverityLow, 0.05)}
	cfg := config.DefaultRepoConfig()
	cfg.Review.ExternalPRs.Enabled = true
	cfg.Review.ExternalPRs.RunTier0Tests = true

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:             reviewservice.NewMemoryStore(),
		Engine:            eng,
		Forge:             ff,
		Tracker:           ff,
		TestRunner:        runner,
		DefaultRepoConfig: cfg,
		PathARuntime:      "runsc",
		AllowPathATests:   true,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	res, err := svc.ReviewPathA(ctx, reviewservice.PathAReviewRequest{Repo: repo, PRNumber: 88})
	if err != nil {
		t.Fatalf("ReviewPathA with runsc: %v", err)
	}
	if !runner.called.Load() || res.TestResult == nil || !res.TestResult.Passed {
		t.Fatalf("expected runsc test runner execution, got %+v", res.TestResult)
	}
	eng.mu.Lock()
	sarif := eng.lastReq.Tier0SARIF
	eng.mu.Unlock()
	if sarif != `{"version":"2.1.0"}` {
		t.Fatalf("expected SARIF passed to engine, got %q", sarif)
	}
}

type stubLLM struct {
	calls atomic.Int32
}

func (l *stubLLM) CompleteJSON(_ context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	l.calls.Add(1)
	if req.OnHeadersReady != nil {
		req.OnHeadersReady()
	}
	payload := `{"findings":[{"id":"F-01","finding_type":"defect","fingerprint":"sec:token.go","lens":"security","severity":"high","file":"internal/auth/token.go","line":2,"title":"Unsafe compare","evidence":"uses bytes.Equal","evidence_quote":"return bytes.Equal(sig, want)","suggested_fix":"use hmac.Equal"}]}`
	return core.LLMCompletionResponse{
		RawJSON: json.RawMessage(payload),
		Model:   "claude-sonnet",
		Usage:   core.LLMUsage{InputTokens: 500, CacheReadTokens: 1000, OutputTokens: 100, CostUSD: 0.04},
	}, nil
}

func TestService_PathB_DefaultEngineWithLLMAndSnapshotReader(t *testing.T) {
	ctx := context.Background()
	llm := &stubLLM{}
	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store: reviewservice.NewMemoryStore(),
		LLM:   llm,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Missing both TouchedFileContents and DefaultSnapshotReader fails closed clearly.
	_, err = svc.Review(ctx, reviewengine.ReviewRequest{
		RepoFullName: "acme/app",
		IssueNumber:  99,
		BaseSHA:      "base99",
		HeadSHA:      "head99",
		Round:        1,
		Mode:         reviewengine.ReviewModeTaskContract,
	})
	if !errors.Is(err, reviewservice.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest without snapshot reader, got %v", err)
	}

	// Providing TouchedFileContents wires MapSnapshotReader so $0 grounding succeeds.
	verdict, err := svc.Review(ctx, reviewengine.ReviewRequest{
		RepoFullName: "acme/app",
		IssueNumber:  99,
		BaseSHA:      "base99",
		HeadSHA:      "head99",
		Round:        1,
		Mode:         reviewengine.ReviewModeTaskContract,
		TouchedFiles: []string{"internal/auth/token.go"},
		TouchedFileContents: map[string]string{
			"internal/auth/token.go": "package auth\nfunc verify(sig, want []byte) bool { return bytes.Equal(sig, want) }\n",
		},
		ReviewConfig: config.DefaultRepoConfig().Review,
	})
	if err != nil {
		t.Fatalf("Review with default Engine + MapSnapshotReader: %v", err)
	}
	if llm.calls.Load() == 0 || len(verdict.Findings) != 1 || verdict.OverallSeverity != reviewengine.SeverityHigh {
		t.Fatalf("unexpected verdict from default engine: calls=%d verdict=%+v", llm.calls.Load(), verdict)
	}
}
