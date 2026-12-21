package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/riverqueue/river"

	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type stubLLMCompletion struct{}

func (stubLLMCompletion) CompleteJSON(_ context.Context, _ core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	return core.LLMCompletionResponse{
		RawJSON: json.RawMessage(`{"decision":"proceed","risk_tier":"low","summary":"clear","clarification_questions":[]}`),
		Usage:   core.LLMUsage{InputTokens: 100, OutputTokens: 20, CostUSD: 0.001},
	}, nil
}

func TestSlice3CompositionRootWiring(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultDaemonConfig()
	cfg.DataDir = t.TempDir()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	classifier := secretclassifier.New()
	opsState, budget, _, err := initDryRunOpsStores(cfg, logger, classifier)
	if err != nil {
		t.Fatalf("initDryRunOpsStores: %v", err)
	}
	ff := forgefake.New(forgefake.WithAutoResolveCoAuthor(true))
	repo := forge.RepoID{Owner: "org", Name: "app"}
	ff.SeedRepository(forge.Repository{
		ID:            repo,
		FullName:      repo.String(),
		DefaultBranch: "main",
		Visibility:    forge.VisibilityPrivate,
		Private:       true,
	})

	revStack, err := buildReviewServiceStack(reviewStackInput{
		DaemonCfg: cfg,
		LLM:       stubLLMCompletion{},
		Forge:     ff,
		Tracker:   ff,
		Budget:    budget,
		Redactor:  classifier,
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("buildReviewServiceStack: %v", err)
	}
	if revStack.storeMode != "memory" || revStack.riverHost != nil || revStack.svc == nil {
		t.Fatalf("unexpected memory reviewStack: %+v", revStack)
	}
	var port reviewengine.ReviewServicePort = revStack.svc

	reviewer, err := buildPrePushReviewer(port)
	if err != nil || reviewer == nil {
		t.Fatalf("buildPrePushReviewer: reviewer=%v err=%v", reviewer, err)
	}
	triageGate, err := buildTriageGate(stubLLMCompletion{})
	if err != nil || triageGate == nil {
		t.Fatalf("buildTriageGate: gate=%v err=%v", triageGate, err)
	}

	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{})
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig:    cfg,
		Backend:         backend,
		GitForge:        ff,
		WorkTracker:     ff,
		Agent:           agentfake.NewFakeAgentAdapter(agentfake.Config{}),
		Budget:          budget,
		OpsState:        opsState,
		ReviewPort:      port,
		PrePushReviewer: reviewer,
		TriageGate:      triageGate,
		DryRun:          true,
		DataDir:         cfg.DataDir,
		Logger:          logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService with Slice 3 deps: %v", err)
	}

	suite, err := buildSweepsSuite(sweepsStackInput{
		BootID:        "boot-test",
		EnrolledRepos: []forge.RepoID{repo},
		Backend:       backend,
		GitForge:      ff,
		WorkTracker:   ff,
		FactorySvc:    svc,
	})
	if err != nil {
		t.Fatalf("buildSweepsSuite: %v", err)
	}
	workers := river.NewWorkers()
	jobs, err := registerSweepsOnWorkers(suite, workers)
	if err != nil {
		t.Fatalf("registerSweepsOnWorkers: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("expected 2 periodic jobs (blocked + missed_merge), got %d", len(jobs))
	}

	// Verify ops server accepts both FactoryMetrics and ReviewMetrics.
	opsSrv, err := buildOpsServer(cfg, func(string) string { return "" }, opsState, svc, ops.NewMemoryAuditLogStore(nil, classifier), svc, revStack.svc, budget, logger)
	if err != nil || opsSrv == nil {
		t.Fatalf("buildOpsServer with ReviewMetrics: err=%v", err)
	}
}

func TestIngressBuildersKeepCommandSinkNilForFactoryService(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultDaemonConfig()
	cfg.GitHub.Webhook.Enabled = true
	cfg.GitHub.Webhook.SecretEnv = "WEBHOOK_SECRET"
	cfg.GitHub.Webhook.ListenAddr = "127.0.0.1:0"
	cfg.EnrolledRepos = []config.EnrolledRepoConfig{{Owner: "org", Name: "app", Enabled: true}}
	getenv := func(k string) string {
		if k == "WEBHOOK_SECRET" {
			return "test-secret"
		}
		return ""
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	classifier := secretclassifier.New()
	opsState, budget, _, err := initDryRunOpsStores(cfg, logger, classifier)
	if err != nil {
		t.Fatal(err)
	}
	ff := forgefake.New()
	svc, err := factory.NewService(factory.ServiceConfig{
		DaemonConfig: cfg,
		Backend:      factory.NewMemoryBackend(factory.MemoryBackendConfig{}),
		GitForge:     ff,
		WorkTracker:  ff,
		Agent:        agentfake.NewFakeAgentAdapter(agentfake.Config{}),
		Budget:       budget,
		OpsState:     opsState,
		DryRun:       true,
		DataDir:      t.TempDir(),
		Logger:       logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	opsDeps := &liveOpsDeps{}
	poller, err := buildIngressPoller(cfg, nil, opsDeps, svc, logger)
	if err != nil || poller == nil {
		t.Fatalf("buildIngressPoller: err=%v", err)
	}
	whSrv, err := buildOptionalWebhookServer(cfg, getenv, opsDeps, svc)
	if err != nil || whSrv == nil {
		t.Fatalf("buildOptionalWebhookServer: err=%v", err)
	}
}
