package factory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type skeletonEnv struct {
	repo      forge.RepoID
	remoteDir string
	baseSHA   string
	dataDir   string
	forge     *forgefake.FakeForge
	agent     *agentfake.FakeAgentAdapter
	backend   *factory.MemoryBackend
	budget    *ops.MemoryBudgetStore
	opsState  *ops.MemoryOpsStateStore
	artifacts *archive.FSArtifactStore
	svc       *factory.Service
	webhooks  *webhookRecorder
}

type webhookRecorder struct {
	srv    *httptest.Server
	mu     sync.Mutex
	events []factory.Notification
}

func newWebhookRecorder(t *testing.T) *webhookRecorder {
	t.Helper()
	rec := &webhookRecorder{}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var note factory.Notification
		if err := json.NewDecoder(r.Body).Decode(&note); err == nil {
			rec.mu.Lock()
			rec.events = append(rec.events, note)
			rec.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (w *webhookRecorder) Events() []factory.Notification {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.events)
}

type noopGateRunner struct{}

func (noopGateRunner) Run(_ context.Context, spec gate.GateCommandSpec) (gate.GateCommandResult, error) {
	if spec.StepName == "red_to_green_run" {
		return gate.GateCommandResult{ExitCode: 1, Stderr: "fails on base"}, nil
	}
	return gate.GateCommandResult{ExitCode: 0}, nil
}

func initTestRemoteRepo(t *testing.T) (remoteDir, baseSHA string) {
	t.Helper()
	remoteDir = filepath.Join(t.TempDir(), "remote.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
	runTestGit(t, "", "init", "--bare", remoteDir)
	runTestGit(t, "", "init", seedDir)

	files := map[string]string{
		"go.mod":                      "module example.com/demo\n\ngo 1.24\n",
		"AGENTS.md":                   "# Demo Repo Rules\nKeep pkg/ pure.\n",
		".golangci.yml":               "version: \"2\"\n",
		"docs/decisions/0001-pure.md": "# ADR-0001: Keep pkg pure\n\n## Context\nKeep pkg free of I/O.\n\n## Decision\nUse pure functions.\n",
		"skills/go-test/SKILL.md":     "---\nname: go-test\ndescription: Test discipline\napplies_to_lanes: [writer]\n---\nAlways run scoped tests.\n",
		"pkg/calc/calc.go":            "package calc\n\n// Add sums two integers.\nfunc Add(a, b int) int { return a + b }\n",
		"pkg/calc/calc_test.go":       "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 { t.Fatal(\"bad\") }\n}\n",
		"pkg/other/other.go":          "package other\n\n// Greet returns a greeting.\nfunc Greet() string { return \"hi\" }\n",
	}
	for rel, content := range files {
		dst := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "chore: initial repo")
	runTestGit(t, seedDir, "branch", "-M", "main")
	runTestGit(t, seedDir, "push", remoteDir, "main:refs/heads/main")
	baseSHA = strings.TrimSpace(runTestGit(t, seedDir, "rev-parse", "HEAD"))
	return remoteDir, baseSHA
}

func runTestGit(t *testing.T, dir string, args ...string) string {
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
	if dir != "" {
		cmd.Dir = dir
	}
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
	return stdout.String()
}

func newSkeletonEnv(t *testing.T, opts ...func(*factory.ServiceConfig, *config.DaemonConfig)) *skeletonEnv {
	t.Helper()
	remoteDir, baseSHA := initTestRemoteRepo(t)
	repo := forge.RepoID{Owner: "org", Name: "demo"}
	dataDir := t.TempDir()

	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
		CloneURL:      remoteDir,
	})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	ff.SetUserPermission(repo, "triager", forge.PermissionTriage)
	ff.SeedCoAuthor(forge.CoAuthor{ID: 77, Login: "alice", Name: "Alice Dev", Email: "77+alice@users.noreply.github.com"})

	ag := agentfake.NewFakeAgentAdapter(agentfake.Config{})
	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{
		MaxActiveContainers: 2,
		PerRepoMaxActive:    2,
		SyncDispatch:        true,
	})
	budget, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{
		DefaultTaskCapUSD:        10.0,
		DefaultRepoDailyCapUSD:   50.0,
		DefaultGlobalDailyCapUSD: 100.0,
	})
	if err != nil {
		t.Fatalf("NewMemoryBudgetStore: %v", err)
	}
	opsState, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonStateRunning})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}
	artifacts, err := archive.NewFSArtifactStore(filepath.Join(dataDir, "artifacts"))
	if err != nil {
		t.Fatalf("NewFSArtifactStore: %v", err)
	}
	webhooks := newWebhookRecorder(t)

	daemonCfg := config.DaemonConfig{
		Version: 1,
		DataDir: dataDir,
		GitHub:  config.GitHubConfig{AuthMode: "pat", AllowPublicRepos: false},
		Models: config.ModelsConfig{
			Aliases: map[string]string{
				"fast":     "anthropic/claude-haiku-4-5",
				"standard": "anthropic/claude-sonnet-4-6",
				"frontier": "anthropic/claude-opus-4-6",
			},
		},
		Budgets: config.DaemonBudgetsConfig{
			GlobalMaxCostUSDPerDay:      100,
			DefaultRepoMaxCostUSDPerDay: 50,
			DefaultMaxCostUSDPerTask:    config.RiskTieredBudget{Low: 4, Medium: 10, High: 15},
			ReservationTTL:              config.Duration(30 * time.Minute),
		},
		Concurrency: config.ConcurrencyConfig{
			MaxActiveContainers: 2,
			PerRepoMaxActive:    2,
			Lanes:               map[config.Lane]int{config.LaneWriter: 2},
		},
		Sandbox: config.DaemonSandboxConfig{
			WriterRuntime:        "docker",
			PathARuntime:         "runsc",
			AllowedImagePrefixes: []string{"ghcr.io/org/"},
			RequireDigestPinning: true,
		},
		Notifications: config.NotificationsConfig{Webhooks: []string{webhooks.srv.URL}},
		EnrolledRepos: []config.EnrolledRepoConfig{{Owner: "org", Name: "demo", Enabled: true}},
	}

	repoCfg := config.DefaultRepoConfig()
	repoCfg.Sandbox.Image = "ghcr.io/org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	scfg := factory.ServiceConfig{
		DaemonConfig:      daemonCfg,
		DefaultRepoConfig: repoCfg,
		Backend:           backend,
		GitForge:          ff,
		WorkTracker:       ff,
		Agent:             ag,
		Budget:            budget,
		OpsState:          opsState,
		Artifacts:         artifacts,
		GateRunner:        noopGateRunner{},
		GitPusher:         factory.NewAskPassGitPusher(nil),
		DataDir:           dataDir,
	}
	for _, fn := range opts {
		fn(&scfg, &scfg.DaemonConfig)
	}
	if mb, ok := scfg.Backend.(*factory.MemoryBackend); ok {
		backend = mb
	}
	svc, err := factory.NewService(scfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	return &skeletonEnv{
		repo:      repo,
		remoteDir: remoteDir,
		baseSHA:   baseSHA,
		dataDir:   dataDir,
		forge:     ff,
		agent:     ag,
		backend:   backend,
		budget:    budget,
		opsState:  opsState,
		artifacts: artifacts,
		svc:       svc,
		webhooks:  webhooks,
	}
}

func validIssueBody(owningPath string, blockedBy string) string {
	b := "## Summary / Goal\nImplement helper\n\n## Scope & Owning Paths\n- `" + owningPath + "`\n\n## Acceptance Criteria\n- AC-1: Implement Sub helper\n\n## Verification\n- `go test ./pkg/calc/...`\n\n## Out of Scope\n- cmd/**\n"
	if blockedBy != "" {
		b += "\n## Blocked By\n- " + blockedBy + "\n"
	}
	return b
}

func createIssueAsAlice(t *testing.T, ff *forgefake.FakeForge, repo forge.RepoID, title, body string, labels []string) forge.Issue {
	t.Helper()
	ff.SetActor(forge.User{ID: 77, Login: "alice"})
	defer ff.SetActor(forge.User{ID: 42001, Login: "factory-bot[bot]", Type: "Bot"})
	iss, err := ff.CreateIssue(context.Background(), repo, title, body, labels)
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	return iss
}

func happyBundleScript(filePath, content, testPath, testContent string) agentfake.ScriptedRun {
	return agentfake.ScriptedRun{
		Events: []agentruntime.StreamEvent{
			{Type: agentruntime.StreamEventFileEdit, FilePath: filePath},
			{
				Type: agentruntime.StreamEventUsage,
				Usage: &agentruntime.UsageReport{
					Usage: core.LLMUsage{
						InputTokens:      500,
						OutputTokens:     120,
						CacheReadTokens:  1500,
						CacheWriteTokens: 400,
						CostUSD:          0.04,
					},
				},
			},
		},
		Files: map[string]string{
			filePath: content,
			testPath: testContent,
		},
		CommitMessage: "feat: implement helper",
		CreateBundle:  true,
		FinalState:    agentruntime.RunStateSucceeded,
	}
}

func TestSkeleton_DirectModeHappyPathAndBlockedWakeup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newSkeletonEnv(t)

	parent := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Add Sub helper", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	child := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Add Mul helper", validIssueBody("pkg/other/**", "#1"), []string{"change:feat", "factory:ready"})
	env.forge.SeedBlockedBy(forge.BlockerRef{Repo: env.repo, IssueNumber: child.Number}, forge.BlockerRef{Repo: env.repo, IssueNumber: parent.Number})

	env.agent.Enqueue(
		happyBundleScript(
			"pkg/calc/sub.go", "package calc\n\n// Sub subtracts b from a.\nfunc Sub(a, b int) int { return a - b }\n",
			"pkg/calc/sub_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {\n\tif Sub(5, 2) != 3 { t.Fatal(\"bad\") }\n}\n",
		),
		happyBundleScript(
			"pkg/other/mul.go", "package other\n\n// Mul multiplies two ints.\nfunc Mul(a, b int) int { return a * b }\n",
			"pkg/other/mul_test.go", "package other\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 { t.Fatal(\"bad\") }\n}\n",
		),
	)

	// Child starts blocked on parent.
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: child.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit child: %v", err)
	}
	hasBlocked, err := env.svc.HasBlockedTasks(ctx, env.repo)
	if err != nil || !hasBlocked {
		t.Fatalf("expected HasBlockedTasks=true, got %v err=%v", hasBlocked, err)
	}

	// Parent completes Direct-Mode episode and opens Ready PR.
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: parent.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit parent: %v", err)
	}

	parentTask, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), parent.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue parent: %v", err)
	}
	if parentTask.Status != workflow.StateReadyForReview || parentTask.PRNumber == nil || parentTask.LastPushedSHA == nil {
		t.Fatalf("unexpected parent task after episode: %+v", parentTask)
	}

	verifyHappyPRAndArtifacts(t, ctx, env, parent, parentTask)
	assertParentMergeWakesChild(t, ctx, env, parent, child, parentTask)
}

func assertParentMergeWakesChild(
	t *testing.T,
	ctx context.Context,
	env *skeletonEnv,
	parent, child forge.Issue,
	parentTask durable.Task,
) {
	t.Helper()
	// Merge parent PR and close parent issue -> child wakes automatically via WakeBlockedBy!
	if _, err := env.forge.MergePullRequest(env.repo, *parentTask.PRNumber, *parentTask.LastPushedSHA); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventPullRequestMerged, Repo: env.repo, PRNumber: *parentTask.PRNumber}); err != nil {
		t.Fatalf("Emit PRMerged: %v", err)
	}
	_ = env.forge.CloseIssue(ctx, env.repo, parent.Number)
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueClosed, Repo: env.repo, IssueNumber: parent.Number}); err != nil {
		t.Fatalf("Emit parent IssueClosed: %v", err)
	}

	childTask, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), child.Number)
	if err != nil {
		t.Fatalf("GetTaskByIssue child: %v", err)
	}
	if childTask.Status != workflow.StateReadyForReview || childTask.PRNumber == nil {
		t.Fatalf("expected child woken to ready_for_review, got %+v", childTask)
	}

	snap, err := env.svc.ReadFactoryMetrics(ctx)
	if err != nil {
		t.Fatalf("ReadFactoryMetrics: %v", err)
	}
	if snap.MergedPRs != 1 || snap.FirstPassTier0Rate != 1.0 || snap.TotalSpendUSD <= 0 {
		t.Fatalf("unexpected factory metrics: %+v", snap)
	}
}

func verifyHappyPRAndArtifacts(t *testing.T, ctx context.Context, env *skeletonEnv, parent forge.Issue, task durable.Task) {
	t.Helper()
	pr, err := env.forge.GetPullRequest(ctx, env.repo, *task.PRNumber)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.Draft {
		t.Fatal("expected Ready PR (Draft=false)")
	}
	for _, frag := range []string{"## 1. AC Verification Matrix", "`TestSub`", "## 2. Risk Badge & Triggers", "## 3. Tamper-Proof Tier-0 / Tier-0.5 Receipt", "## 4. Review & Cost Receipt", "hit=`62.5%`"} {
		if !strings.Contains(pr.Body, frag) {
			t.Fatalf("PR body missing %q:\n%s", frag, pr.Body)
		}
	}

	logMsg := runTestGit(t, env.remoteDir, "log", "-1", "--format=%B", *task.LastPushedSHA)
	if !strings.Contains(logMsg, "Co-authored-by: Alice Dev <77+alice@users.noreply.github.com>") {
		t.Fatalf("pushed commit missing Co-authored-by trailer:\n%s", logMsg)
	}
	verifyRunArtifactsAndTracking(t, ctx, env, parent, task)
}

func verifyRunArtifactsAndTracking(t *testing.T, ctx context.Context, env *skeletonEnv, parent forge.Issue, task durable.Task) {
	t.Helper()
	reqs := env.agent.SubmittedRequests()
	if len(reqs) == 0 || !strings.Contains(reqs[0].Prompt, "Keep pkg/ pure.") || !strings.Contains(reqs[0].Prompt, "## Skill: go-test") {
		t.Fatalf("expected AGENTS.md and default-branch SkillDoc in Writer prompt")
	}

	runID, err := agentruntime.FormatCanonicalRunID(env.repo.String(), parent.Number, int(task.ClaimEpoch), 1, config.LaneWriter, 1)
	if err != nil {
		t.Fatalf("FormatCanonicalRunID: %v", err)
	}
	listed, err := env.artifacts.ListArtifacts(ctx, env.repo.String(), runID.String())
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	for _, wantArt := range []string{"issue-snapshot.json", "manifest.json", "stream.jsonl", "tier0-gate.json"} {
		if !slices.Contains(listed, wantArt) {
			t.Fatalf("missing artifact %q in %v", wantArt, listed)
		}
	}
	verifyTrackedPRState(t, ctx, env, task)
}

func verifyTrackedPRState(t *testing.T, ctx context.Context, env *skeletonEnv, task durable.Task) {
	t.Helper()
	tracked, err := env.svc.IsTrackedPR(ctx, env.repo, *task.PRNumber)
	if err != nil || !tracked {
		t.Fatalf("expected IsTrackedPR=true, got %v err=%v", tracked, err)
	}
	activePRs, err := env.svc.ListActivePRs(ctx, env.repo)
	if err != nil || len(activePRs) != 1 || activePRs[0].Number != *task.PRNumber {
		t.Fatalf("unexpected ListActivePRs: %+v err=%v", activePRs, err)
	}
}

func TestDispatcher_SecurityAndGateControls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Public repo fail-closed when AllowPublicRepos=false.
	envPub := newSkeletonEnv(t)
	envPub.forge.SeedRepository(forge.Repository{
		ID:            envPub.repo,
		FullName:      envPub.repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPublic,
		Private:       false,
		CloneURL:      envPub.remoteDir,
	})
	pubIss := createIssueAsAlice(t, envPub.forge, envPub.repo, "[Task]: Public test", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	if err := envPub.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envPub.repo, IssueNumber: pubIss.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit public repo: %v", err)
	}
	gotIss, _ := envPub.forge.GetIssue(ctx, envPub.repo, pubIss.Number)
	if slices.Contains(gotIss.Labels, workflow.LabelReady) || len(envPub.agent.SubmittedRequests()) != 0 {
		t.Fatalf("expected public repo fail-closed and factory:ready removed; labels=%v runs=%d", gotIss.Labels, len(envPub.agent.SubmittedRequests()))
	}
	if len(envPub.webhooks.Events()) == 0 || envPub.webhooks.Events()[0].Event != factory.NotifyEventFailed {
		t.Fatalf("expected failed webhook notification on public repo block, got %+v", envPub.webhooks.Events())
	}

	// 2. Triage role cannot apply factory:ready.
	envTriage := newSkeletonEnv(t)
	envTriage.forge.SetActor(forge.User{ID: 88, Login: "triager"})
	triIss, _ := envTriage.forge.CreateIssue(ctx, envTriage.repo, "[Task]: Triage labeled", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envTriage.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envTriage.repo, IssueNumber: triIss.Number, Label: workflow.LabelReady})
	if len(envTriage.agent.SubmittedRequests()) != 0 {
		t.Fatal("expected Triage user factory:ready to be rejected")
	}

	// 3. Malformed /factory.yml fails closed with config error comment.
	envBadYML := newSkeletonEnv(t)
	envBadYML.forge.SeedFile(envBadYML.repo, "main", "factory.yml", []byte("version: 1\nunknown_bad_key: true\n"))
	badIss := createIssueAsAlice(t, envBadYML.forge, envBadYML.repo, "[Task]: Bad yml", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envBadYML.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envBadYML.repo, IssueNumber: badIss.Number, Label: workflow.LabelReady})
	cmts, _ := envBadYML.forge.ListIssueComments(ctx, envBadYML.repo, badIss.Number)
	if len(cmts) == 0 || !strings.Contains(cmts[0].Body, "<!-- factory-config-error:v1 -->") || len(envBadYML.agent.SubmittedRequests()) != 0 {
		t.Fatalf("expected malformed factory.yml comment and 0 agent runs, got comments=%+v", cmts)
	}
}

func TestDispatcher_OwningPathsOverlapQueuesAndWakes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	blockCh := make(chan struct{})
	env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.Backend = factory.NewMemoryBackend(factory.MemoryBackendConfig{
			MaxActiveContainers: 2,
			PerRepoMaxActive:    2,
			SyncDispatch:        false,
		})
	})
	started := make(chan struct{})
	firstRun := happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n")
	firstRun.StartedCh = started
	firstRun.BlockCh = blockCh
	env.agent.Enqueue(firstRun, happyBundleScript("pkg/calc/mul.go", "package calc\nfunc Mul(a,b int) int { return a*b }\n", "pkg/calc/mul_test.go", "package calc\n"))

	iss1 := createIssueAsAlice(t, env.forge, env.repo, "[Task]: First calc", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	iss2 := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Second calc", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})

	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss1.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit iss1: %v", err)
	}
	<-started

	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss2.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit iss2: %v", err)
	}
	t2, err := env.backend.GetTaskByIssue(ctx, env.repo.String(), iss2.Number)
	if err != nil || t2.Status != workflow.StateQueued {
		t.Fatalf("expected overlapping iss2 in StateQueued, got %+v err=%v", t2, err)
	}

	close(blockCh)
	t2Final := waitForTaskStatus(t, env.backend, env.repo.String(), iss2.Number, workflow.StateReadyForReview)
	if err := env.svc.StopAndDrain(ctx); err != nil {
		t.Fatalf("StopAndDrain: %v", err)
	}
	if t2Final.Status != workflow.StateReadyForReview {
		t.Fatalf("expected iss2 woken and completed after iss1 finished, got %+v", t2Final)
	}
}

func TestEpisode_Tier0RetryWithSessionResume_AndExhaustion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Fail attempt 1 (empty bundle -> deterministic_gate), succeed attempt 2 with ResumeSession=true.
	env := newSkeletonEnv(t)
	env.agent.Enqueue(
		agentfake.ScriptedRun{CreateBundle: false, FinalState: agentruntime.RunStateSucceeded},
		happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"),
	)
	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Retry test", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	reqs := env.agent.SubmittedRequests()
	if len(reqs) != 2 || reqs[0].ResumeSession || !reqs[1].ResumeSession || !strings.Contains(reqs[1].Prompt, "Remaining:") {
		t.Fatalf("expected 2 attempts with ResumeSession=true and Remaining meter on attempt 2, got %d reqs", len(reqs))
	}
	task, _ := env.backend.GetTaskByIssue(ctx, env.repo.String(), iss.Number)
	if task.Status != workflow.StateReadyForReview || task.Tier0Retries != 1 {
		t.Fatalf("expected ready_for_review with Tier0Retries=1, got %+v", task)
	}

	// 2. Exhaust MaxTier0Retries -> StateFailed + NotifyEventFailed.
	envEx := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.DefaultRepoConfig.Quality.MaxTier0Retries = 1
	})
	envEx.agent.Enqueue(
		agentfake.ScriptedRun{CreateBundle: false, FinalState: agentruntime.RunStateSucceeded},
		agentfake.ScriptedRun{CreateBundle: false, FinalState: agentruntime.RunStateSucceeded},
	)
	issEx := createIssueAsAlice(t, envEx.forge, envEx.repo, "[Task]: Exhaust test", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envEx.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envEx.repo, IssueNumber: issEx.Number, Label: workflow.LabelReady})
	taskEx, _ := envEx.backend.GetTaskByIssue(ctx, envEx.repo.String(), issEx.Number)
	if taskEx.Status != workflow.StateFailed {
		t.Fatalf("expected StateFailed on exhausted Tier-0 retries, got %+v", taskEx)
	}
	if len(envEx.webhooks.Events()) == 0 || envEx.webhooks.Events()[0].Event != factory.NotifyEventFailed {
		t.Fatalf("expected failed webhook notification on Tier-0 exhaustion")
	}
}

func TestEpisode_WatchdogEscalation_And_HumanReplyResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Watchdog 3 identical failing check hashes escalates standard -> frontier with fresh session.
	env := newSkeletonEnv(t)
	env.agent.Enqueue(
		agentfake.ScriptedRun{
			HoldUntilCancel: true,
			Events: []agentruntime.StreamEvent{
				{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckHash: "same-hash", CheckExitCode: 1},
				{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckHash: "same-hash", CheckExitCode: 1},
				{Type: agentruntime.StreamEventCheckResult, CheckCommand: "factory-check", CheckHash: "same-hash", CheckExitCode: 1},
			},
		},
		happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"),
	)
	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Watchdog esc", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	reqs := env.agent.SubmittedRequests()
	if len(reqs) != 2 || reqs[0].Model != "anthropic/claude-sonnet-4-6" || reqs[1].Model != "anthropic/claude-opus-4-6" || reqs[1].ResumeSession {
		t.Fatalf("expected escalation standard->frontier with fresh session, got models [%s, %s]", reqs[0].Model, reqs[1].Model)
	}

	// 2. Zero-edit burn on frontier pauses in needs_human_input, then >=write reply resumes (epoch+1).
	envHum := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.DefaultRepoConfig.Execution.ModelRouting.Enabled = false
		scfg.DefaultRepoConfig.Execution.DefaultModel = "frontier"
		scfg.DefaultRepoConfig.Execution.Budgets.MaxTokensPerRun = 1000
	})
	envHum.agent.Enqueue(
		agentfake.ScriptedRun{
			HoldUntilCancel: true,
			Events: []agentruntime.StreamEvent{
				{Type: agentruntime.StreamEventUsage, Usage: &agentruntime.UsageReport{Usage: core.LLMUsage{InputTokens: 200}}},
				{Type: agentruntime.StreamEventUsage, Usage: &agentruntime.UsageReport{Usage: core.LLMUsage{InputTokens: 200}}},
				{Type: agentruntime.StreamEventUsage, Usage: &agentruntime.UsageReport{Usage: core.LLMUsage{InputTokens: 200}}},
				{Type: agentruntime.StreamEventUsage, Usage: &agentruntime.UsageReport{Usage: core.LLMUsage{InputTokens: 200}}},
			},
		},
		happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"),
	)
	issHum := createIssueAsAlice(t, envHum.forge, envHum.repo, "[Task]: Human pause", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envHum.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envHum.repo, IssueNumber: issHum.Number, Label: workflow.LabelReady})
	tHum, _ := envHum.backend.GetTaskByIssue(ctx, envHum.repo.String(), issHum.Number)
	if tHum.Status != workflow.StateNeedsHumanInput {
		t.Fatalf("expected StateNeedsHumanInput after frontier watchdog trip, got %+v", tHum)
	}

	if err := envHum.svc.Emit(ctx, ingress.DomainEvent{
		Type:        ingress.EventIssueCommentCreated,
		Repo:        envHum.repo,
		IssueNumber: issHum.Number,
		Actor:       forge.User{ID: 77, Login: "alice"},
		CommentBody: "Clarified: proceed with pkg/calc/sub.go",
	}); err != nil {
		t.Fatalf("Emit human reply: %v", err)
	}
	tResumed, _ := envHum.backend.GetTaskByIssue(ctx, envHum.repo.String(), issHum.Number)
	if tResumed.Status != workflow.StateReadyForReview || tResumed.ClaimEpoch != 1 {
		gotIss, _ := envHum.forge.GetIssue(ctx, envHum.repo, issHum.Number)
		gotCmts, _ := envHum.forge.ListIssueComments(ctx, envHum.repo, issHum.Number)
		t.Fatalf("expected resumed epoch=1 ready_for_review, got %+v labels=%v comments=%+v", tResumed, gotIss.Labels, gotCmts)
	}
}

func TestEpisode_TerminalPolicyAndTransientInfra(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Protected path edit -> terminal_policy (0 retries, releases budget, StateFailed).
	envPol := newSkeletonEnv(t)
	envPol.agent.Enqueue(happyBundleScript(".github/workflows/ci.yml", "name: evil\n", "pkg/calc/sub_test.go", "package calc\n"))
	issPol := createIssueAsAlice(t, envPol.forge, envPol.repo, "[Task]: Protected path", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envPol.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envPol.repo, IssueNumber: issPol.Number, Label: workflow.LabelReady})
	tPol, _ := envPol.backend.GetTaskByIssue(ctx, envPol.repo.String(), issPol.Number)
	if tPol.Status != workflow.StateFailed || len(envPol.agent.SubmittedRequests()) != 1 {
		t.Fatalf("expected immediate StateFailed with 0 retries, status=%s runs=%d", tPol.Status, len(envPol.agent.SubmittedRequests()))
	}
	bSnap, _ := envPol.budget.ReadBudgetMetrics(ctx)
	if bSnap.StatusCounts["released"] != 1 || bSnap.ActiveReservations != 0 {
		t.Fatalf("expected released budget reservation, got %+v", bSnap)
	}

	// 2. transient_infra -> returns transient_infra without incrementing Tier0Retries.
	envInf := newSkeletonEnv(t)
	envInf.agent.Enqueue(agentfake.ScriptedRun{
		SubmitErr: workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "docker_oom", "docker hiccup", nil),
	})
	issInf := createIssueAsAlice(t, envInf.forge, envInf.repo, "[Task]: Transient infra", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	err := envInf.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envInf.repo, IssueNumber: issInf.Number, Label: workflow.LabelReady})
	if err == nil || !workflow.ShouldRetryWithoutConsumingTier0(err) {
		t.Fatalf("expected transient_infra error returned without consuming Tier-0 retries, got %v", err)
	}
	tInf, _ := envInf.backend.GetTaskByIssue(ctx, envInf.repo.String(), issInf.Number)
	if tInf.Tier0Retries != 0 {
		t.Fatalf("expected Tier0Retries=0 on transient_infra, got %d", tInf.Tier0Retries)
	}
}

func TestPublisher_422Race_PendingPushIdempotency_SlashCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	verifyCreatePR422RaceRecovery(t, ctx)
	verifySlashStopAndRetry(t, ctx)
}

func verifyCreatePR422RaceRecovery(t *testing.T, ctx context.Context) {
	t.Helper()
	// 1. CreatePR 422 duplicate race recovery + DryRunGitPusher idempotency.
	env := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.GitPusher = factory.NewDryRunGitPusher(scfg.GitForge)
	})
	iss := createIssueAsAlice(t, env.forge, env.repo, "[Task]: Race PR", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	expectedBranch := workflow.BuildBranchName(int(iss.Number), "feat", iss.Title)
	env.forge.InjectCreatePRRace(env.repo, forge.PullRequest{
		Number:  99,
		Title:   "Race winner PR",
		State:   "open",
		HeadRef: expectedBranch,
		BaseRef: "main",
	})
	env.agent.Enqueue(happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"))
	if err := env.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: env.repo, IssueNumber: iss.Number, Label: workflow.LabelReady}); err != nil {
		t.Fatalf("Emit race PR: %v", err)
	}
	tRace, _ := env.backend.GetTaskByIssue(ctx, env.repo.String(), iss.Number)
	if tRace.Status != workflow.StateReadyForReview || tRace.PRNumber == nil || *tRace.PRNumber != 99 {
		t.Fatalf("expected recovered PR #99, got %+v", tRace)
	}
}

func verifySlashStopAndRetry(t *testing.T, ctx context.Context) {
	t.Helper()
	// 2. /factory stop (rejects Triage, accepts >=write) and /factory retry.
	envStop := newSkeletonEnv(t, func(scfg *factory.ServiceConfig, _ *config.DaemonConfig) {
		scfg.Backend = factory.NewMemoryBackend(factory.MemoryBackendConfig{
			MaxActiveContainers: 2,
			PerRepoMaxActive:    2,
			SyncDispatch:        false,
		})
	})
	started := make(chan struct{})
	envStop.agent.Enqueue(
		agentfake.ScriptedRun{StartedCh: started, HoldUntilCancel: true},
		happyBundleScript("pkg/calc/sub.go", "package calc\nfunc Sub(a,b int) int { return a-b }\n", "pkg/calc/sub_test.go", "package calc\n"),
	)
	issStop := createIssueAsAlice(t, envStop.forge, envStop.repo, "[Task]: Stop and retry", validIssueBody("pkg/calc/**", ""), []string{"change:feat", "factory:ready"})
	_ = envStop.svc.Emit(ctx, ingress.DomainEvent{Type: ingress.EventIssueLabeled, Repo: envStop.repo, IssueNumber: issStop.Number, Label: workflow.LabelReady})
	<-started

	// Triage /factory stop must be ignored.
	_ = envStop.svc.Emit(ctx, ingress.DomainEvent{
		Type: ingress.EventIssueCommentCreated, Repo: envStop.repo, IssueNumber: issStop.Number,
		Actor: forge.User{ID: 88, Login: "triager"}, CommentBody: "/factory stop",
	})
	// Write collaborator /factory stop must cancel.
	if err := envStop.svc.Emit(ctx, ingress.DomainEvent{
		Type: ingress.EventIssueCommentCreated, Repo: envStop.repo, IssueNumber: issStop.Number,
		Actor: forge.User{ID: 77, Login: "alice"}, CommentBody: "/factory stop",
	}); err != nil {
		t.Fatalf("Emit /factory stop: %v", err)
	}
	tStopped := waitForTaskStatus(t, envStop.backend, envStop.repo.String(), issStop.Number, workflow.StateCancelled)
	if tStopped.Status != workflow.StateCancelled {
		t.Fatalf("expected StateCancelled after /factory stop, got %+v", tStopped)
	}

	// Write collaborator /factory retry from StateCancelled re-dispatches with epoch+1.
	if err := envStop.svc.Emit(ctx, ingress.DomainEvent{
		Type: ingress.EventIssueCommentCreated, Repo: envStop.repo, IssueNumber: issStop.Number,
		Actor: forge.User{ID: 77, Login: "alice"}, CommentBody: "/factory retry",
	}); err != nil {
		t.Fatalf("Emit /factory retry: %v", err)
	}
	tRetried := waitForTaskStatus(t, envStop.backend, envStop.repo.String(), issStop.Number, workflow.StateReadyForReview)
	if tRetried.ClaimEpoch != 1 || tRetried.PRNumber == nil {
		cmts, _ := envStop.forge.ListIssueComments(ctx, envStop.repo, issStop.Number)
		t.Fatalf("expected retried task at epoch=1 ready_for_review with PR, got %+v comments=%+v", tRetried, cmts)
	}
}

func waitForTaskStatus(
	t *testing.T,
	backend *factory.MemoryBackend,
	repo string,
	issueNum int64,
	want workflow.State,
) durable.Task {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		task, err := backend.GetTaskByIssue(context.Background(), repo, issueNum)
		if err == nil && task.Status == want {
			return task
		}
		time.Sleep(15 * time.Millisecond)
	}
	task, err := backend.GetTaskByIssue(context.Background(), repo, issueNum)
	t.Fatalf("timed out waiting for %s#%d status=%s (last=%s, err=%v)", repo, issueNum, want, task.Status, err)
	return durable.Task{}
}
