package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type fakeOpsStatePort struct {
	state core.DaemonState
	err   error
}

func (f fakeOpsStatePort) State(_ context.Context) (core.DaemonState, error) {
	return f.state, f.err
}

func (f fakeOpsStatePort) SetState(_ context.Context, _ core.DaemonState, _ string) error {
	return nil
}

type fakeBudgetPort struct {
	allowed bool
	err     error
}

func (f fakeBudgetPort) CanReserve(_ context.Context, _ core.BudgetReserveRequest) (bool, error) {
	return f.allowed, f.err
}

func (f fakeBudgetPort) Reserve(_ context.Context, _ core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	return core.BudgetReserveResult{Allowed: f.allowed}, f.err
}

func (f fakeBudgetPort) Settle(_ context.Context, _ core.BudgetSettleRequest) error {
	return nil
}

func (f fakeBudgetPort) Release(_ context.Context, _ string, _ int64) error {
	return nil
}

func validDispatchInput() DispatchGateInput {
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Sandbox.Image = "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	return DispatchGateInput{
		RepoOwner:      "your-org",
		RepoName:       "your-repo",
		RepoVisibility: RepoVisibilityPrivate,
		DaemonConfig: config.DaemonConfig{
			GitHub: config.GitHubConfig{AllowPublicRepos: false},
			Budgets: config.DaemonBudgetsConfig{
				GlobalMaxCostUSDPerDay:      50,
				DefaultRepoMaxCostUSDPerDay: 25,
				DefaultMaxCostUSDPerTask:    config.RiskTieredBudget{Low: 2, Medium: 5, High: 12},
				ReservationTTL:              config.Duration(30 * time.Minute),
			},
			Concurrency: config.ConcurrencyConfig{PerRepoMaxActive: 2},
			Sandbox: config.DaemonSandboxConfig{
				PathARuntime:         "runsc",
				AllowedImagePrefixes: []string{"ghcr.io/your-org/factory-sandbox-"},
				RequireDigestPinning: true,
			},
			EnrolledRepos: []config.EnrolledRepoConfig{
				{Owner: "your-org", Name: "your-repo", Enabled: true},
			},
		},
		RepoConfig: repoCfg,
		OpsState:   fakeOpsStatePort{state: core.DaemonStateRunning},
		Budget:     fakeBudgetPort{allowed: true},
		RunID:      "run-1",
		ClaimEpoch: 1,
		RiskTier:   "medium",
		Issue: GateIssue{
			Number: 42,
			Title:  "[Task]: Implement gate",
			Body:   validFormIssueBody,
			Labels: []string{"factory:ready", "change:feat"},
		},
		LabelActors: []LabelActorEvent{
			{Label: "factory:ready", ActorLogin: "alice", Permission: ActorPermissionWrite},
			{Label: "change:feat", ActorLogin: "alice", Permission: ActorPermissionMaintain},
		},
	}
}

func TestEvaluateDispatchGate_Success(t *testing.T) {
	t.Parallel()

	res, err := EvaluateDispatchGate(context.Background(), validDispatchInput())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Allowed || res.FailedStep != 0 {
		t.Fatalf("got Allowed=%v FailedStep=%d, want true / 0", res.Allowed, res.FailedStep)
	}
	if res.Contract == nil || res.SnapshotHash == "" {
		t.Fatalf("expected non-nil Contract and non-empty SnapshotHash")
	}
}

func TestEvaluateDispatchGate_StepFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		mutate       func(*DispatchGateInput)
		wantStep     int
		wantBlocked  bool
		wantOverlap  bool
	}{
		{
			name: "step1_rejects_public_repo_when_disallowed",
			mutate: func(in *DispatchGateInput) {
				in.RepoVisibility = RepoVisibilityPublic
				in.DaemonConfig.GitHub.AllowPublicRepos = false
			},
			wantStep: 1,
		},
		{
			name: "step2_rejects_paused_daemon",
			mutate: func(in *DispatchGateInput) {
				in.OpsState = fakeOpsStatePort{state: core.DaemonStatePaused}
			},
			wantStep: 2,
		},
		{
			name: "step3_rejects_exhausted_budget",
			mutate: func(in *DispatchGateInput) {
				in.Budget = fakeBudgetPort{allowed: false}
			},
			wantStep: 3,
		},
		{
			name: "step4_rejects_paused_label",
			mutate: func(in *DispatchGateInput) {
				in.Issue.Labels = append(in.Issue.Labels, LabelPaused)
			},
			wantStep: 4,
		},
		{
			name: "step5_rejects_lightweight_without_triage",
			mutate: func(in *DispatchGateInput) {
				in.RepoConfig.IssueContract.Mode = "lightweight"
				in.RepoConfig.Execution.PreWriteTriage.Enabled = false
			},
			wantStep: 5,
		},
		{
			name: "step6_blocks_on_open_blocker_in_direct_mode",
			mutate: func(in *DispatchGateInput) {
				in.Blockers = []GateBlocker{{IssueNumber: 10, Closed: false, TaskState: StateReadyForReview, HasOpenPR: true}}
			},
			wantStep:    6,
			wantBlocked: true,
		},
		{
			name: "step7_detects_owning_paths_overlap",
			mutate: func(in *DispatchGateInput) {
				in.ActiveClaims = []ActiveClaim{{TaskID: "task-9", OwningPaths: []string{"pkg/core/workflow/**"}}}
			},
			wantStep:    7,
			wantOverlap: true,
		},
		{
			name: "step8_rejects_docker_path_a_runtime_with_run_tier0_tests",
			mutate: func(in *DispatchGateInput) {
				in.RepoConfig.Review.ExternalPRs.RunTier0Tests = true
				in.DaemonConfig.Sandbox.PathARuntime = "docker"
			},
			wantStep: 8,
		},
		{
			name: "step9_rejects_triage_permission_actor",
			mutate: func(in *DispatchGateInput) {
				in.LabelActors[0].Permission = ActorPermissionTriage
			},
			wantStep: 9,
		},
		{
			name: "step9_rejects_toctou_snapshot_mismatch",
			mutate: func(in *DispatchGateInput) {
				in.ExpectedSnapshotHash = "0000000000000000000000000000000000000000000000000000000000000000"
			},
			wantStep: 9,
		},
		{
			name: "step9_rejects_toctou_hook_error",
			mutate: func(in *DispatchGateInput) {
				in.TOCTOUHook = func(_ context.Context, _ DispatchGateInput, _ string) error {
					return errors.New("non-write user edited issue")
				}
			},
			wantStep: 9,
		},
		{
			name: "step10_rejects_auto_dispatched_without_record",
			mutate: func(in *DispatchGateInput) {
				in.Issue.Labels = append(in.Issue.Labels, LabelAutoDispatched)
				in.RepoConfig.Intake.Dependabot.AutoDispatch = true
				in.Intake.HasActiveRecord = false
			},
			wantStep: 10,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := validDispatchInput()
			tc.mutate(&in)
			res, err := EvaluateDispatchGate(context.Background(), in)
			if err == nil {
				t.Fatalf("expected error at step %d, got nil", tc.wantStep)
			}
			if res.Allowed {
				t.Fatalf("expected Allowed=false")
			}
			if res.FailedStep != tc.wantStep {
				t.Fatalf("FailedStep = %d, want %d (err=%v)", res.FailedStep, tc.wantStep, err)
			}
			if res.Blocked != tc.wantBlocked {
				t.Fatalf("Blocked = %v, want %v", res.Blocked, tc.wantBlocked)
			}
			if res.QueuedOverlap != tc.wantOverlap {
				t.Fatalf("QueuedOverlap = %v, want %v", res.QueuedOverlap, tc.wantOverlap)
			}
		})
	}
}

func TestEvaluateDispatchGate_StackedSingleParentAllowed(t *testing.T) {
	t.Parallel()

	in := validDispatchInput()
	in.RepoConfig.Branching.Mode = "stacked"
	in.Blockers = []GateBlocker{
		{IssueNumber: 10, Closed: false, TaskState: StateReadyForReview, HasOpenPR: true},
	}
	res, err := EvaluateDispatchGate(context.Background(), in)
	if err != nil {
		t.Fatalf("expected stacked single ready_for_review parent to pass, got %v", err)
	}
	if !res.Allowed {
		t.Fatal("expected Allowed=true")
	}
}

func TestEvaluateDispatchGate_RawFactoryYMLParseAndClamp(t *testing.T) {
	t.Parallel()

	in := validDispatchInput()
	in.RawFactoryYML = []byte(`version: 1
sandbox:
  image: "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
execution:
  budgets:
    max_cost_usd_per_task: 999.00
`)
	res, err := EvaluateDispatchGate(context.Background(), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.RepoConfig.Execution.Budgets.MaxCostUSDPerTask.Medium != 5 {
		t.Fatalf("expected clamped medium budget 5, got %v", res.RepoConfig.Execution.Budgets.MaxCostUSDPerTask.Medium)
	}

	inBad := validDispatchInput()
	inBad.RawFactoryYML = []byte("version: 1\nunknown_field: true\n")
	resBad, errBad := EvaluateDispatchGate(context.Background(), inBad)
	if errBad == nil || resBad.FailedStep != 8 {
		t.Fatalf("expected step 8 failure on unknown_field, got step=%d err=%v", resBad.FailedStep, errBad)
	}
}
