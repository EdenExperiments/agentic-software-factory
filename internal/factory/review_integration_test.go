package factory

import (
	"context"
	"slices"
	"strings"
	"testing"

	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

type scriptedReviewPort struct {
	calls    []reviewengine.ReviewRequest
	verdicts []reviewengine.ReviewVerdict
}

func (s *scriptedReviewPort) Review(_ context.Context, req reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	idx := len(s.calls)
	s.calls = append(s.calls, req)
	return s.verdicts[idx], nil
}

func newReviewIntegrationEnv(t *testing.T, port reviewengine.ReviewServicePort) (*Service, *MemoryBackend, *forgefake.FakeForge, forge.RepoID) {
	t.Helper()
	repo := forge.RepoID{Owner: "org", Name: "app"}
	cfg := config.DefaultDaemonConfig()
	cfg.DataDir = t.TempDir()
	cfg.EnrolledRepos = []config.EnrolledRepoConfig{{Owner: "org", Name: "app", Enabled: true}}
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
	})
	ff.SeedIssue(forge.Issue{
		Number: 42,
		Title:  "[Task]: Fix token verify",
		Body: strings.Join([]string{
			"### Change Label",
			"change:fix",
			"### Owning Paths",
			"- internal/auth/**",
			"### Acceptance Criteria",
			"- AC-1: Use constant-time comparison",
			"### Verification",
			"- go test ./internal/auth/...",
		}, "\n"),
		State:  "open",
		Labels: []string{"change:fix", workflow.LabelReady},
		Author: forge.User{Login: "alice"},
	})
	opsState, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonStateRunning})
	if err != nil {
		t.Fatal(err)
	}
	budget, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{
		DefaultTaskCapUSD:        5.0,
		DefaultRepoDailyCapUSD:   20.0,
		DefaultGlobalDailyCapUSD: 50.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := NewMemoryBackend(MemoryBackendConfig{MaxActiveContainers: 2, PerRepoMaxActive: 2})
	coord, err := factoryreview.NewCoordinator(factoryreview.CoordinatorConfig{
		Port: port,
		DiffFn: func(_ context.Context, _, fromSHA, toSHA string) (string, []string, error) {
			return "diff " + fromSHA + ".." + toSHA, []string{"internal/auth/token.go"}, nil
		},
		SnapshotFn: func(_ context.Context, _, _ string, _ []string) (map[string]string, error) {
			return map[string]string{"internal/auth/token.go": "package auth\n"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{
		DaemonConfig:    cfg,
		Backend:         backend,
		GitForge:        ff,
		WorkTracker:     ff,
		Agent:           agentfake.NewFakeAgentAdapter(agentfake.Config{}),
		Budget:          budget,
		OpsState:        opsState,
		ReviewPort:      port,
		PrePushReviewer: coord,
		DryRun:          true,
		DataDir:         cfg.DataDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc, backend, ff, repo
}

func seedReviewingEpisodeState(t *testing.T, backend *MemoryBackend, repo forge.RepoID, maxRounds int) (*episodeState, episodeArtifactPayload) {
	t.Helper()
	ctx := context.Background()
	status := workflow.StateTier0Gate
	task, err := backend.CreateTask(ctx, durable.Task{
		TaskID:      "task-42",
		Repo:        repo.String(),
		IssueNumber: 42,
		Status:      status,
		OriginLane:  workflow.OriginLaneWriter,
		ClaimEpoch:  1,
	})
	if err != nil {
		t.Fatal(err)
	}
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Review.Enabled = true
	repoCfg.Review.MaxRounds = maxRounds
	st := &episodeState{
		args: EpisodeJobArgs{
			TaskID:      task.TaskID,
			Repo:        repo.String(),
			IssueNumber: 42,
			ClaimEpoch:  1,
			Lane:        workflow.OriginLaneWriter,
			Round:       1,
		},
		repo:      repo,
		task:      task,
		repoMeta:  forge.Repository{ID: repo, DefaultBranch: "main"},
		repoCfg:   repoCfg,
		issue:     forge.Issue{Number: 42, Title: "[Task]: Fix token verify", Body: "body", Author: forge.User{Login: "alice"}},
		contract:  &workflow.TaskContract{ChangeLabel: "change:fix", ChangeType: "fix", OwningPaths: []string{"internal/auth/**"}, AcceptanceCriteria: []workflow.AcceptanceCriterion{{ID: "AC-1", Text: "Use hmac.Equal"}}},
		modelRef:  "anthropic/claude-sonnet-4-6",
		modelTier: "standard",
		totalUsage: core.LLMUsage{
			InputTokens: 1000, OutputTokens: 300, CostUSD: 0.08,
		},
	}
	payload := episodeArtifactPayload{
		BaseSHA:     "1111111111111111111111111111111111111111",
		HeadSHA:     "2222222222222222222222222222222222222222",
		PristineDir: t.TempDir(),
		GateReport: gate.GateReport{
			Verdict: gate.VerdictPassed,
			Passed:  true,
			Diff: gate.DiffSummary{
				ChangedFiles:         []string{"internal/auth/token.go", "pkg/extra/helper.go"},
				ExistingChangedFiles: []string{"internal/auth/token.go", "pkg/extra/helper.go"},
				FilesChangedCount:    2,
				TotalDiffLines:       20,
			},
			OwningPaths:        gate.OwningPathsResult{UnlockedOutOfScopeFiles: []string{"pkg/extra/helper.go"}},
			OutOfScopeCallouts: []string{"Unlocked out-of-scope edit: pkg/extra/helper.go"},
		},
	}
	return st, payload
}

func TestFactoryPrePushReview_SendBackThenIncrementalApprove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	finding := reviewengine.Finding{
		ID: "F-01", FindingType: reviewengine.FindingTypeDefect, Fingerprint: "sec-hmac:internal/auth/token.go",
		Lens: reviewengine.LensSecurity, Severity: reviewengine.SeverityHigh,
		File: "internal/auth/token.go", Line: 10, Title: "Use hmac.Equal", Symbol: "Verify",
	}
	port := &scriptedReviewPort{
		verdicts: []reviewengine.ReviewVerdict{
			{
				SchemaVersion: reviewengine.SchemaVersion, IdempotencyKey: "org/app#42@head1:r1",
				Mode:            reviewengine.ReviewModeTaskContract,
				Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierHigh, Score: 70, Triggers: []string{"sensitive_path:internal/auth/token.go"}},
				OverallSeverity: reviewengine.SeverityHigh, Decision: reviewengine.DecisionSendBack,
				SameFamily: true, LensesRun: []reviewengine.Lens{reviewengine.LensSecurity},
				Findings: []reviewengine.Finding{finding}, Usage: reviewengine.UsageSummary{CostUSD: 0.05},
			},
			{
				SchemaVersion: reviewengine.SchemaVersion, IdempotencyKey: "org/app#42@head2:r2",
				Mode:            reviewengine.ReviewModeTaskContract,
				Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierMedium, Score: 35, Triggers: []string{"out_of_scope_files:1"}},
				OverallSeverity: reviewengine.SeverityNone, Decision: reviewengine.DecisionApprove,
				SameFamily: false, LensesRun: []reviewengine.Lens{reviewengine.LensCorrectness, reviewengine.LensSecurity},
				Findings: []reviewengine.Finding{}, Usage: reviewengine.UsageSummary{CostUSD: 0.03},
			},
		},
	}

	svc, backend, ff, repo := newReviewIntegrationEnv(t, port)
	st, payload := seedReviewingEpisodeState(t, backend, repo, 3)

	// Round 1: send_back returns done=false for Writer retry.
	done, err := svc.runPrePushReviewAndRoute(ctx, st, payload)
	if err != nil || done {
		t.Fatalf("round 1 expected (done=false, err=nil), got (%v, %v)", done, err)
	}
	if st.task.Status != workflow.StateWriting || st.reviewRounds != 1 || !strings.Contains(st.failureNote, finding.Fingerprint) {
		t.Fatalf("unexpected state after round 1: status=%s rounds=%d note=%q", st.task.Status, st.reviewRounds, st.failureNote)
	}

	// Simulate Writer retry reaching Tier-0 gate with new head SHA.
	st.task.Status = workflow.StateTier0Gate
	_, err = backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{Status: &st.task.Status})
	if err != nil {
		t.Fatal(err)
	}
	payload2 := payload
	payload2.HeadSHA = "3333333333333333333333333333333333333333"

	done, err = svc.runPrePushReviewAndRoute(ctx, st, payload2)
	if err != nil || !done {
		t.Fatalf("round 2 expected (done=true, err=nil), got (%v, %v)", done, err)
	}
	if port.calls[1].PrevHeadSHA != payload.HeadSHA {
		t.Fatalf("round 2 should use PrevHeadSHA=%s, got %s", payload.HeadSHA, port.calls[1].PrevHeadSHA)
	}
	pr, err := ff.GetPullRequest(ctx, repo, 1)
	if err != nil {
		t.Fatalf("expected Ready PR #1: %v", err)
	}
	if pr.Draft {
		t.Fatalf("expected converged PR #1 to be Ready, got Draft")
	}
	if !strings.Contains(pr.Body, "Out-of-Scope `owning_paths` Callouts") || !strings.Contains(pr.Body, "writer=`$0.0800`, review=`$0.0300`, total=`$0.1100`") {
		t.Fatalf("PR body missing expected review/cost/scope sections:\n%s", pr.Body)
	}
}

func TestFactoryPrePushReview_NonConvergenceCreatesDraftNeedsAttentionPR(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	finding := reviewengine.Finding{
		ID: "F-01", FindingType: reviewengine.FindingTypeDefect, Fingerprint: "sec-hmac:internal/auth/token.go",
		Lens: reviewengine.LensSecurity, Severity: reviewengine.SeverityHigh,
		File: "internal/auth/token.go", Line: 10, Title: "Use hmac.Equal", Symbol: "Verify",
	}
	sendBack := reviewengine.ReviewVerdict{
		SchemaVersion: reviewengine.SchemaVersion, IdempotencyKey: "org/app#42@h:r",
		Mode:            reviewengine.ReviewModeTaskContract,
		Risk:            reviewengine.RiskScore{Tier: reviewengine.RiskTierHigh, Score: 75, Triggers: []string{"sensitive_path:internal/auth/token.go"}},
		OverallSeverity: reviewengine.SeverityHigh, Decision: reviewengine.DecisionSendBack,
		SameFamily: true, LensesRun: []reviewengine.Lens{reviewengine.LensSecurity},
		Findings: []reviewengine.Finding{finding}, Usage: reviewengine.UsageSummary{CostUSD: 0.04},
	}
	port := &scriptedReviewPort{verdicts: []reviewengine.ReviewVerdict{sendBack, sendBack}}
	svc, backend, ff, repo := newReviewIntegrationEnv(t, port)
	st, payload := seedReviewingEpisodeState(t, backend, repo, 3)

	// Round 1: send_back.
	if done, err := svc.runPrePushReviewAndRoute(ctx, st, payload); err != nil || done {
		t.Fatalf("round 1 failed: done=%v err=%v", done, err)
	}
	st.task.Status = workflow.StateTier0Gate
	_, err := backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{Status: &st.task.Status})
	if err != nil {
		t.Fatal(err)
	}
	payload2 := payload
	payload2.HeadSHA = "4444444444444444444444444444444444444444"

	// Round 2: same finding repeats -> non-convergence -> Draft PR + factory:needs-attention.
	done, err := svc.runPrePushReviewAndRoute(ctx, st, payload2)
	if err != nil || !done {
		t.Fatalf("round 2 expected (done=true, err=nil), got (%v, %v)", done, err)
	}
	if st.task.Status != workflow.StateNeedsAttention {
		t.Fatalf("expected task status needs_attention, got %s", st.task.Status)
	}
	pr, err := ff.GetPullRequest(ctx, repo, 1)
	if err != nil {
		t.Fatalf("expected Draft PR #1: %v", err)
	}
	if !pr.Draft {
		t.Fatalf("expected non-converged PR #1 to remain Draft")
	}
	if !strings.Contains(pr.Body, "Draft PR (`factory:needs-attention`)") || !strings.Contains(pr.Body, "`NON_CONVERGED`") {
		t.Fatalf("draft PR body missing non-convergence banner:\n%s", pr.Body)
	}
	iss, err := ff.GetIssue(ctx, repo, 42)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(iss.Labels, workflow.LabelNeedsAttention) || slices.Contains(iss.Labels, workflow.LabelReadyForReview) {
		t.Fatalf("unexpected issue labels on non-convergence: %v", iss.Labels)
	}
}
