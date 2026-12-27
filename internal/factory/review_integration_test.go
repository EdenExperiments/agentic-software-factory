package factory

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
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

func runReviewTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
		"-c", "user.name=Test User",
		"-c", "user.email=test@example.com",
	)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv(
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v failed: %v\nstderr: %s", args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func initReviewTestRepo(t *testing.T) (repoDir, baseSHA, round1SHA, round2SHA string) {
	t.Helper()
	repoDir = t.TempDir()
	runReviewTestGit(t, repoDir, "init")

	writeAndCommit := func(rel, content, msg string) string {
		dst := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		runReviewTestGit(t, repoDir, "add", "-A")
		runReviewTestGit(t, repoDir, "commit", "-m", msg)
		return runReviewTestGit(t, repoDir, "rev-parse", "HEAD")
	}

	baseSHA = writeAndCommit("internal/auth/token.go", "package auth\n\nfunc Verify(a, b string) bool { return a == b }\n", "chore: base")
	round1SHA = writeAndCommit("internal/auth/token.go", "package auth\n\nfunc Verify(a, b string) bool { return len(a) == len(b) && a == b }\n", "fix: round 1")
	round2SHA = writeAndCommit("internal/auth/token.go", "package auth\n\nimport \"crypto/hmac\"\n\nfunc Verify(a, b string) bool { return hmac.Equal([]byte(a), []byte(b)) }\n", "fix: round 2")
	return repoDir, baseSHA, round1SHA, round2SHA
}

func newReviewIntegrationEnv(t *testing.T, port reviewengine.ReviewServicePort) (*Service, *MemoryBackend, *forgefake.FakeForge, forge.RepoID) {
	t.Helper()
	repo := forge.RepoID{Owner: "org", Name: "app"}
	cfg := config.DaemonConfig{
		Version: 1,
		DataDir: t.TempDir(),
		Models: config.ModelsConfig{
			Aliases: map[string]string{
				"fast":     "anthropic/claude-haiku-4-5",
				"standard": "anthropic/claude-sonnet-4-6",
				"critic":   "openai/gpt-5",
			},
		},
		EnrolledRepos: []config.EnrolledRepoConfig{{Owner: "org", Name: "app", Enabled: true}},
	}
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
	})
	ff.SeedIssue(repo, forge.Issue{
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

func seedReviewingEpisodeState(t *testing.T, backend *MemoryBackend, repo forge.RepoID, maxRounds int) (*episodeState, episodeArtifactPayload, string) {
	t.Helper()
	ctx := context.Background()
	repoDir, baseSHA, round1SHA, round2SHA := initReviewTestRepo(t)
	status := workflow.StateTier0Gate
	task, err := backend.UpsertTask(ctx, durable.Task{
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
	claimID := "claim-42"
	backend.mu.Lock()
	backend.claims[claimID] = durable.TaskClaim{
		ClaimID:     claimID,
		Repo:        repo.String(),
		IssueNumber: 42,
		ClaimEpoch:  1,
		Status:      durable.ClaimStatusActive,
		OwningPaths: []string{"internal/auth/**"},
	}
	backend.mu.Unlock()
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Review.Enabled = true
	repoCfg.Review.MaxRounds = maxRounds
	st := &episodeState{
		args: EpisodeJobArgs{
			TaskID:      task.TaskID,
			ClaimID:     claimID,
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
		BaseSHA:     baseSHA,
		HeadSHA:     round1SHA,
		PristineDir: repoDir,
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
	return st, payload, round2SHA
}

func mustRunPrePushReview(
	t *testing.T,
	ctx context.Context,
	svc *Service,
	st *episodeState,
	payload episodeArtifactPayload,
	wantDone bool,
) {
	t.Helper()
	done, err := svc.runPrePushReviewAndRoute(ctx, st, payload)
	if err != nil || done != wantDone {
		t.Fatalf("expected (done=%v, err=nil), got (%v, %v)", wantDone, done, err)
	}
}

func advanceTaskToTier0Gate(t *testing.T, ctx context.Context, backend *MemoryBackend, st *episodeState) {
	t.Helper()
	st.task.Status = workflow.StateTier0Gate
	if _, err := backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{Status: &st.task.Status}); err != nil {
		t.Fatal(err)
	}
}

func mustGetTaskPR(
	t *testing.T,
	ctx context.Context,
	ff *forgefake.FakeForge,
	repo forge.RepoID,
	st *episodeState,
	wantDraft bool,
) forge.PullRequest {
	t.Helper()
	if st.task.PRNumber == nil {
		t.Fatalf("expected PR number recorded on task")
	}
	pr, err := ff.GetPullRequest(ctx, repo, *st.task.PRNumber)
	if err != nil {
		t.Fatalf("expected PR #%d: %v", *st.task.PRNumber, err)
	}
	if pr.Draft != wantDraft {
		t.Fatalf("expected PR #%d draft=%v, got %v", pr.Number, wantDraft, pr.Draft)
	}
	return pr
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
	st, payload, round2SHA := seedReviewingEpisodeState(t, backend, repo, 3)

	// Round 1: send_back returns done=false for Writer retry.
	mustRunPrePushReview(t, ctx, svc, st, payload, false)
	if st.task.Status != workflow.StateWriting || st.reviewRounds != 1 || !strings.Contains(st.failureNote, finding.Fingerprint) {
		t.Fatalf("unexpected state after round 1: status=%s rounds=%d note=%q", st.task.Status, st.reviewRounds, st.failureNote)
	}

	// Simulate Writer retry reaching Tier-0 gate with new head SHA.
	advanceTaskToTier0Gate(t, ctx, backend, st)
	payload2 := payload
	payload2.HeadSHA = round2SHA

	mustRunPrePushReview(t, ctx, svc, st, payload2, true)
	if port.calls[1].PrevHeadSHA != payload.HeadSHA {
		t.Fatalf("round 2 should use PrevHeadSHA=%s, got %s", payload.HeadSHA, port.calls[1].PrevHeadSHA)
	}
	pr := mustGetTaskPR(t, ctx, ff, repo, st, false)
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
	st, payload, round2SHA := seedReviewingEpisodeState(t, backend, repo, 3)

	// Round 1: send_back.
	mustRunPrePushReview(t, ctx, svc, st, payload, false)
	advanceTaskToTier0Gate(t, ctx, backend, st)
	payload2 := payload
	payload2.HeadSHA = round2SHA

	// Round 2: same finding repeats -> non-convergence -> Draft PR + factory:needs-attention.
	mustRunPrePushReview(t, ctx, svc, st, payload2, true)
	if st.task.Status != workflow.StateNeedsAttention {
		t.Fatalf("expected task status needs_attention, got %s", st.task.Status)
	}
	pr := mustGetTaskPR(t, ctx, ff, repo, st, true)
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
