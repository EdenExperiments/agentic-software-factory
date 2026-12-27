package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/riverqueue/river"

	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func testDaemonConfig(t *testing.T) config.DaemonConfig {
	t.Helper()
	cfg, err := config.ParseDaemonConfig([]byte(validDoctorConfigYAML))
	if err != nil {
		t.Fatalf("ParseDaemonConfig(validDoctorConfigYAML): %v", err)
	}
	cfg.DataDir = t.TempDir()
	return cfg
}

type stubLLMCompletion struct{}

func (stubLLMCompletion) CompleteJSON(_ context.Context, _ core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	return core.LLMCompletionResponse{
		RawJSON: json.RawMessage(`{"decision":"proceed","risk_tier":"low","summary":"clear","clarification_questions":[]}`),
		Usage:   core.LLMUsage{InputTokens: 100, OutputTokens: 20, CostUSD: 0.001},
	}, nil
}

func TestSlice3CompositionRootWiring(t *testing.T) {
	t.Parallel()

	cfg := testDaemonConfig(t)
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
		CommitSigning: cfg.GitHub.CommitSigning,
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

	cfg := testDaemonConfig(t)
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
	if _, err := buildIngressPoller(cfg, nil, opsDeps, svc, logger); err == nil {
		t.Fatal("expected buildIngressPoller to reject nil ForgePollerClient")
	}
	poller, err := buildIngressPoller(cfg, ff, opsDeps, svc, logger)
	if err != nil || poller == nil {
		t.Fatalf("buildIngressPoller: err=%v", err)
	}
	whSrv, err := buildOptionalWebhookServer(cfg, getenv, opsDeps, svc)
	if err != nil || whSrv == nil {
		t.Fatalf("buildOptionalWebhookServer: err=%v", err)
	}
}

func TestBuildCommitSignerWiring(t *testing.T) {
	t.Parallel()

	t.Run("disabled returns off signer", testCommitSignerDisabled)
	t.Run("enabled ssh with valid public key", testCommitSignerSSH)
	t.Run("enabled gpg with homedir and env key id", testCommitSignerGPG)
	t.Run("fail closed on invalid configs and propagate through buildSweepsSuite", testCommitSignerFailClosed)
}

func assertCommitSignerState(t *testing.T, cs *sweeps.CommitSigner, wantMode string, wantEnabled bool) {
	t.Helper()
	gotMode := string(cs.Mode())
	if cs.Enabled() != wantEnabled || gotMode != wantMode {
		t.Fatalf("got mode=%s enabled=%v, want mode=%s enabled=%v", gotMode, cs.Enabled(), wantMode, wantEnabled)
	}
}

func testCommitSignerDisabled(t *testing.T) {
	cs, err := buildCommitSigner(config.CommitSigningConfig{Enabled: false, Format: "ssh"}, nil)
	if err != nil {
		t.Fatalf("buildCommitSigner disabled: %v", err)
	}
	assertCommitSignerState(t, cs, "off", false)
}

func testCommitSignerSSH(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "signing_key.pub")
	if err := os.WriteFile(keyPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyMaterialForUnitTest factory-bot@test\n"), 0o600); err != nil {
		t.Fatalf("write ssh pub key: %v", err)
	}
	cs, err := buildCommitSigner(config.CommitSigningConfig{
		Enabled: true,
		Format:  "ssh",
		KeyPath: keyPath,
	}, nil)
	if err != nil {
		t.Fatalf("buildCommitSigner ssh: %v", err)
	}
	assertCommitSignerState(t, cs, "ssh", true)
	if !slices.Contains(cs.GitConfigArgs(), "gpg.format=ssh") {
		t.Fatalf("expected gpg.format=ssh in args: %v", cs.GitConfigArgs())
	}
}

func testCommitSignerGPG(t *testing.T) {
	gpgHome := filepath.Join(t.TempDir(), "gnupg")
	if err := os.Mkdir(gpgHome, 0o700); err != nil {
		t.Fatalf("mkdir gnupg: %v", err)
	}
	getenv := func(k string) string {
		if k == defaultGPGKeyIDEnv {
			return "0123456789ABCDEF"
		}
		return ""
	}
	cs, err := buildCommitSigner(config.CommitSigningConfig{
		Enabled: true,
		Format:  "gpg",
		KeyPath: gpgHome,
	}, getenv)
	if err != nil {
		t.Fatalf("buildCommitSigner gpg: %v", err)
	}
	assertCommitSignerState(t, cs, "gpg", true)
	if !slices.Contains(cs.GitEnv(), "GNUPGHOME="+gpgHome) {
		t.Fatalf("expected GNUPGHOME in env: %v", cs.GitEnv())
	}
}

func testCommitSignerFailClosed(t *testing.T) {
	cases := []config.CommitSigningConfig{
		{Enabled: true, Format: "", KeyPath: ""},
		{Enabled: true, Format: "x509", KeyPath: "/tmp/nonexistent"},
		{Enabled: true, Format: "ssh", KeyPath: ""},
		{Enabled: true, Format: "gpg", KeyPath: ""},
	}
	for _, tc := range cases {
		if _, err := buildCommitSigner(tc, nil); !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
			t.Fatalf("buildCommitSigner(%+v): got err=%v, want ErrInvalidSigningConfig", tc, err)
		}
	}

	backend := factory.NewMemoryBackend(factory.MemoryBackendConfig{})
	_, err := buildSweepsSuite(sweepsStackInput{
		BootID:        "boot-test",
		Backend:       backend,
		CommitSigning: config.CommitSigningConfig{Enabled: true, Format: "ssh", KeyPath: ""},
	})
	if !errors.Is(err, sweeps.ErrInvalidSigningConfig) {
		t.Fatalf("buildSweepsSuite invalid commit signing: got %v, want ErrInvalidSigningConfig", err)
	}
}
