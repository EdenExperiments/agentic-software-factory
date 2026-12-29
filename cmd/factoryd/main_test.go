package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/archive"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/sweeps"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	forgefake "github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/github"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "factoryd.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

func testConfigWithOpsAddr(dataDir, opsAddr string) string {
	cfg := strings.Replace(validDoctorConfigYAML, `data_dir: "/var/lib/factoryd"`, `data_dir: "`+dataDir+`"`, 1)
	cfg = strings.Replace(cfg, `listen_addr: "127.0.0.1:8080"`, `listen_addr: "`+opsAddr+`"`, 1)
	return cfg
}

func TestCLIDispatchHelpAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	c := CLI{Stdout: &out, Stderr: &errBuf}
	if code := c.Run(context.Background(), []string{"--help"}); code != 0 {
		t.Fatalf("expected 0 for --help, got %d", code)
	}
	if !strings.Contains(out.String(), "factoryd <command>") {
		t.Fatalf("unexpected help output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := c.Run(context.Background(), nil); code != 2 {
		t.Fatalf("expected 2 for missing subcommand, got %d", code)
	}

	errBuf.Reset()
	if code := c.Run(context.Background(), []string{"bogus"}); code != 2 {
		t.Fatalf("expected 2 for unknown subcommand, got %d", code)
	}
}

func TestCLIDispatchCallbacks(t *testing.T) {
	var gotMigrate MigrateOptions
	var gotRun RunOptions
	var out, errBuf bytes.Buffer

	c := CLI{
		Stdout: &out,
		Stderr: &errBuf,
		Getenv: func(k string) string {
			if k == "FACTORYD_CONFIG" {
				return "/env/factoryd.yaml"
			}
			return ""
		},
		RunMigrate: func(_ context.Context, opts MigrateOptions) error {
			gotMigrate = opts
			return nil
		},
		RunDaemon: func(_ context.Context, opts RunOptions) error {
			gotRun = opts
			return nil
		},
	}

	if code := c.Run(context.Background(), []string{"migrate", "--json"}); code != 0 {
		t.Fatalf("migrate failed: code=%d stderr=%s", code, errBuf.String())
	}
	if gotMigrate.ConfigPath != "/env/factoryd.yaml" || !gotMigrate.JSON {
		t.Fatalf("unexpected migrate opts: %+v", gotMigrate)
	}

	out.Reset()
	if code := c.Run(context.Background(), []string{"run", "--config", "/tmp/c.yaml", "--dry-run", "--env-file", "/tmp/e"}); code != 0 {
		t.Fatalf("run failed: code=%d stderr=%s", code, errBuf.String())
	}
	if gotRun.ConfigPath != "/tmp/c.yaml" || !gotRun.DryRun || gotRun.EnvFile != "/tmp/e" {
		t.Fatalf("unexpected run opts: %+v", gotRun)
	}
}

func TestCLIMissingConfigAndRunners(t *testing.T) {
	var out, errBuf bytes.Buffer
	c := CLI{Stdout: &out, Stderr: &errBuf, Getenv: func(string) string { return "" }}
	if code := c.Run(context.Background(), []string{"run"}); code != 2 {
		t.Fatalf("expected 2 for missing --config on run, got %d", code)
	}
	if code := c.Run(context.Background(), []string{"run", "--config", "/tmp/a.yaml"}); code != 1 {
		t.Fatalf("expected 1 for nil RunDaemon, got %d", code)
	}
	if code := c.Run(context.Background(), []string{"migrate", "--config", "/tmp/a.yaml"}); code != 1 {
		t.Fatalf("expected 1 for nil RunMigrate, got %d", code)
	}
}

func TestBuildEnvLookup(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "factoryd.env")
	content := strings.Join([]string{
		"# comment",
		"export FROM_FILE='quoted-val'",
		"OVERRIDE_ME=\"from-file\"",
		"PLAIN=abc",
	}, "\n")
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	lookup, err := BuildEnvLookup(envFile, func(k string) string {
		if k == "OVERRIDE_ME" {
			return "from-process"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("BuildEnvLookup: %v", err)
	}
	if got := lookup("FROM_FILE"); got != "quoted-val" {
		t.Fatalf("FROM_FILE = %q, want quoted-val", got)
	}
	if got := lookup("OVERRIDE_ME"); got != "from-process" {
		t.Fatalf("OVERRIDE_ME = %q, want from-process", got)
	}
	if got := lookup("PLAIN"); got != "abc" {
		t.Fatalf("PLAIN = %q, want abc", got)
	}

	badFile := filepath.Join(t.TempDir(), "bad.env")
	if err := os.WriteFile(badFile, []byte("MISSING_EQUALS\n"), 0o600); err != nil {
		t.Fatalf("write bad env file: %v", err)
	}
	if _, err := BuildEnvLookup(badFile, nil); err == nil {
		t.Fatal("expected error for malformed env file")
	}
}

func pickFreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestRunDaemonDryRunLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	opsAddr := pickFreeLoopbackAddr(t)
	cfgPath := writeTempConfig(t, testConfigWithOpsAddr(dataDir, opsAddr))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runDaemonWithDeps(ctx, RunOptions{
			ConfigPath: cfgPath,
			DryRun:     true,
			JSON:       true,
		}, daemonDeps{
			stdout: &stdout,
			stderr: &stderr,
			getenv: func(string) string { return "" },
		})
	}()

	waitForHealth(t, "http://"+opsAddr+"/api/health")

	resp, err := http.Get("http://" + opsAddr + "/api/ops/status")
	if err != nil {
		t.Fatalf("GET /api/ops/status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, want 200", resp.StatusCode)
	}
	var status ops.StatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.State != core.DaemonStateRunning {
		t.Fatalf("daemon state = %q, want running", status.State)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("dry-run exited with error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for dry-run shutdown")
	}

	var startup map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &startup); err != nil {
		t.Fatalf("decode startup JSON %q: %v", stdout.String(), err)
	}
	if startup["mode"] != "dry_run" || startup["ok"] != true {
		t.Fatalf("unexpected startup JSON: %+v", startup)
	}
	if !strings.Contains(stderr.String(), "dry-run stopped cleanly") {
		t.Fatalf("expected clean shutdown log, got: %s", stderr.String())
	}
}

func waitForHealth(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if reqErr != nil {
			t.Fatalf("build health request: %v", reqErr)
		}
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // test helper probes local loopback listener
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("ops health endpoint %s did not become ready", url)
}

func TestRunDaemonLiveValidationErrors(t *testing.T) {
	t.Run("missing config path", func(t *testing.T) {
		err := runDaemonWithDeps(context.Background(), RunOptions{}, daemonDeps{
			stdout: io.Discard,
			stderr: io.Discard,
			getenv: func(string) string { return "" },
		})
		if err == nil || !strings.Contains(err.Error(), "--config") {
			t.Fatalf("expected --config error, got %v", err)
		}
	})

	t.Run("invalid yaml config", func(t *testing.T) {
		cfgPath := writeTempConfig(t, "version: 99\nunknown_field: true\n")
		err := runDaemonWithDeps(context.Background(), RunOptions{ConfigPath: cfgPath}, daemonDeps{
			stdout: io.Discard,
			stderr: io.Discard,
			getenv: func(string) string { return "" },
		})
		if err == nil || !strings.Contains(err.Error(), "parse daemon config") {
			t.Fatalf("expected parse error, got %v", err)
		}
	})

	t.Run("missing factory DSN env", func(t *testing.T) {
		cfgPath := writeTempConfig(t, testConfigWithOpsAddr(t.TempDir(), "127.0.0.1:0"))
		err := runDaemonWithDeps(context.Background(), RunOptions{ConfigPath: cfgPath}, daemonDeps{
			stdout: io.Discard,
			stderr: io.Discard,
			getenv: func(string) string { return "" },
		})
		if err == nil || !strings.Contains(err.Error(), "FACTORYD_FACTORY_DSN") {
			t.Fatalf("expected FACTORYD_FACTORY_DSN error, got %v", err)
		}
	})

	t.Run("missing ops DSN env", func(t *testing.T) {
		cfgPath := writeTempConfig(t, testConfigWithOpsAddr(t.TempDir(), "127.0.0.1:0"))
		err := runDaemonWithDeps(context.Background(), RunOptions{ConfigPath: cfgPath}, daemonDeps{
			stdout: io.Discard,
			stderr: io.Discard,
			getenv: func(k string) string {
				if k == "FACTORYD_FACTORY_DSN" {
					return "postgres://factory@127.0.0.1:1/factory"
				}
				return ""
			},
		})
		if err == nil || !strings.Contains(err.Error(), "FACTORYD_OPS_DSN") {
			t.Fatalf("expected FACTORYD_OPS_DSN error, got %v", err)
		}
	})
}

func TestRunMigrateValidationErrors(t *testing.T) {
	cfgPath := writeTempConfig(t, testConfigWithOpsAddr(t.TempDir(), "127.0.0.1:0"))
	err := runMigrateWithDeps(context.Background(), MigrateOptions{ConfigPath: cfgPath}, daemonDeps{
		stdout: io.Discard,
		stderr: io.Discard,
		getenv: func(string) string { return "" },
	})
	if err == nil || !strings.Contains(err.Error(), "FACTORYD_MIGRATOR_DSN") {
		t.Fatalf("expected migrator DSN error, got %v", err)
	}
}

func TestBuildGitHubAuth(t *testing.T) {
	t.Run("pat mode fallback and missing token", func(t *testing.T) {
		cfg := config.GitHubConfig{AuthMode: "pat"}
		if _, err := buildGitHubAuth(cfg, nil, func(string) string { return "" }); err == nil {
			t.Fatal("expected error when PAT env missing")
		}
		auth, err := buildGitHubAuth(cfg, nil, func(k string) string {
			if k == fallbackGitHubPATEnv {
				return "synthetic-dev-cred"
			}
			return ""
		})
		if err != nil {
			t.Fatalf("buildGitHubAuth pat: %v", err)
		}
		tok, err := auth.Token(context.Background())
		if err != nil || tok != "synthetic-dev-cred" {
			t.Fatalf("unexpected pat token result: %q, %v", tok, err)
		}
	})

	t.Run("multi-org app mode works without global installation env and honors per-repo overrides", func(t *testing.T) {
		rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		pemPath := filepath.Join(t.TempDir(), "app.pem")
		_ = os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}), 0o600)
		auth, err := buildGitHubAuth(config.GitHubConfig{AuthMode: "app", AppID: 99, PrivateKeyPath: pemPath}, []config.EnrolledRepoConfig{
			{Owner: "org-a", Name: "repo-1", Enabled: true, InstallationID: 501}, {Owner: "org-b", Name: "repo-2", Enabled: true},
		}, func(string) string { return "" })
		if err != nil {
			t.Fatalf("buildGitHubAuth multi-org app: %v", err)
		}
		rtp, ok := auth.(github.RepoTokenProvider)
		if !ok {
			t.Fatalf("expected RepoTokenProvider, got %T", auth)
		}
		if instID, err := rtp.ResolveInstallationID(context.Background(), forge.RepoID{Owner: "org-a", Name: "repo-1"}); err != nil || instID != 501 {
			t.Fatalf("ResolveInstallationID(org-a/repo-1) = %d, err=%v; want 501", instID, err)
		}
	})

	t.Run("unsupported auth mode", func(t *testing.T) {
		if _, err := buildGitHubAuth(config.GitHubConfig{AuthMode: "oauth"}, nil, func(string) string { return "" }); err == nil {
			t.Fatal("expected error for unsupported auth_mode")
		}
	})
}

func TestRegistryUsageReader(t *testing.T) {
	empty := &registryUsageReader{}
	if _, ok, err := empty.GetRunUsage(context.Background(), "run-1"); err != nil || ok {
		t.Fatalf("expected miss on nil registry, got ok=%v err=%v", ok, err)
	}

	reg := llmproxy.NewRunTokenRegistry(llmproxy.RegistryConfig{Classifier: secretclassifier.New()})
	if _, err := reg.Register(llmproxy.RunSpec{
		RunID:        "run-42",
		RepoFullName: "org/repo",
		TaskKey:      "org/repo#1",
		Pool:         core.BudgetPoolFactory,
		Provider:     metering.ProviderAnthropic,
		Models:       []string{"anthropic/claude-sonnet-4-6"},
		Bridge:       llmproxy.BridgeWriter,
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.RecordUsage("run-42", llmproxy.UsageRecord{
		RequestID: "req-1",
		Endpoint:  metering.EndpointAnthropicMessages,
		Model:     "anthropic/claude-sonnet-4-6",
		Provider:  metering.ProviderAnthropic,
		Usage: core.LLMUsage{
			InputTokens:  100,
			OutputTokens: 25,
			CostUSD:      0.01,
		},
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	reader := &registryUsageReader{registry: reg}
	report, ok, err := reader.GetRunUsage(context.Background(), "run-42")
	if err != nil || !ok {
		t.Fatalf("GetRunUsage: ok=%v err=%v", ok, err)
	}
	total := report.TotalTokens
	if !report.Authoritative || report.Source != "llm_proxy" || total != 125 || report.Usage.CostUSD != 0.01 {
		t.Fatalf("unexpected usage report: %+v", report)
	}
}

type fakeDockerCmdRunner struct {
	psJSON  string
	rmCalls []string
	rmFail  map[string]error
}

func (f *fakeDockerCmdRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) >= 1 && args[0] == "ps" {
		return []byte(f.psJSON), nil
	}
	if len(args) >= 2 && args[0] == "stop" {
		return nil, nil
	}
	if len(args) >= 2 && args[0] == "rm" {
		ref := args[len(args)-1]
		f.rmCalls = append(f.rmCalls, ref)
		if err := f.rmFail[ref]; err != nil {
			return nil, err
		}
		return nil, nil
	}
	return nil, nil
}

func (f *fakeDockerCmdRunner) RunSplit(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	out, err := f.Run(ctx, name, args...)
	if err != nil {
		return out, []byte(err.Error()), 1, err
	}
	return out, nil, 0, nil
}

func TestDockerContainerPruner(t *testing.T) {
	nilPruner := &dockerContainerPruner{}
	if n, err := nilPruner.PruneExpiredContainers(context.Background(), time.Now()); err != nil || n != 0 {
		t.Fatalf("expected 0,nil for nil runner, got %d,%v", n, err)
	}

	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour).Format("2006-01-02 15:04:05 -0700 MST")
	freshTime := now.Add(-1 * time.Hour).Format("2006-01-02 15:04:05 -0700 MST")
	rows := []string{
		`{"ID":"c-expired","Names":"/f1","State":"exited","CreatedAt":"` + oldTime + `","Labels":"factory.managed=true"}`,
		`{"ID":"c-fail","Names":"/f2","State":"exited","CreatedAt":"` + oldTime + `","Labels":"factory.managed=true"}`,
		`{"ID":"c-running","Names":"/f3","State":"running","CreatedAt":"` + oldTime + `","Labels":"factory.managed=true"}`,
		`{"ID":"c-paused","Names":"/f4","State":"paused","CreatedAt":"` + oldTime + `","Labels":"factory.managed=true"}`,
		`{"ID":"c-fresh","Names":"/f5","State":"exited","CreatedAt":"` + freshTime + `","Labels":"factory.managed=true"}`,
	}
	cmdFake := &fakeDockerCmdRunner{
		psJSON: strings.Join(rows, "\n"),
		rmFail: map[string]error{"c-fail": errors.New("boom")},
	}
	dr, err := agentruntime.NewDockerRunner(cmdFake, agentruntime.DockerRunnerConfig{
		TempRootDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewDockerRunner: %v", err)
	}

	pruner := &dockerContainerPruner{runner: dr}
	pruned, err := pruner.PruneExpiredContainers(context.Background(), now.Add(-24*time.Hour))
	if err == nil {
		t.Fatal("expected joined error from failing container removal")
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	if len(cmdFake.rmCalls) != 2 || cmdFake.rmCalls[0] != "c-expired" || cmdFake.rmCalls[1] != "c-fail" {
		t.Fatalf("unexpected rm calls: %v", cmdFake.rmCalls)
	}
}

func TestURLAndPollHelpers(t *testing.T) {
	if got := ensureHTTPURL("10.200.28.1:18080", "fallback"); got != "http://10.200.28.1:18080" {
		t.Fatalf("ensureHTTPURL = %q", got)
	}
	if got := ensureHTTPURL("https://proxy.local:443", "fallback"); got != "https://proxy.local:443" {
		t.Fatalf("ensureHTTPURL https = %q", got)
	}
	if got := ensureHTTPURL("", "127.0.0.1:9999"); got != "http://127.0.0.1:9999" {
		t.Fatalf("ensureHTTPURL fallback = %q", got)
	}

	intervals := resolveRepoPollIntervals([]config.EnrolledRepoConfig{
		{Owner: "a", Name: "b", Enabled: false, ActivePollInterval: config.Duration(time.Second)},
		{Owner: "c", Name: "d", Enabled: true, ActivePollInterval: config.Duration(15 * time.Second), IdlePollInterval: config.Duration(60 * time.Second)},
		{Owner: "e", Name: "f", Enabled: true, ActivePollInterval: config.Duration(5 * time.Second), IdlePollInterval: config.Duration(30 * time.Second)},
	})
	if cd, ef := intervals[forge.RepoID{Owner: "c", Name: "d"}], intervals[forge.RepoID{Owner: "e", Name: "f"}]; len(intervals) != 2 || cd.Active != 15*time.Second || cd.Idle != 60*time.Second || ef.Active != 5*time.Second || ef.Idle != 30*time.Second {
		t.Fatalf("unexpected per-repo poll intervals: %+v", intervals)
	}

	repos := enabledEnrolledRepos([]config.EnrolledRepoConfig{
		{Owner: "a", Name: "b", Enabled: false},
		{Owner: "c", Name: "d", Enabled: true},
	})
	if len(repos) != 1 || repos[0].String() != "c/d" {
		t.Fatalf("unexpected enabled repos: %+v", repos)
	}
}

func TestGenerateBootIDAndReloadPricing(t *testing.T) {
	id1, err := generateBootID()
	if err != nil {
		t.Fatalf("generateBootID: %v", err)
	}
	id2, err := generateBootID()
	if err != nil {
		t.Fatalf("generateBootID 2: %v", err)
	}
	if !strings.HasPrefix(id1, "boot-") || id1 == id2 {
		t.Fatalf("invalid boot IDs: %q, %q", id1, id2)
	}

	table, err := metering.NewPricingTable(map[string]config.ModelPricing{
		"anthropic/claude-sonnet-4-6": {Input: 3.0, Output: 15.0, CacheRead: 0.3, CacheWrite: 3.75},
	})
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pricingPath := filepath.Join(t.TempDir(), "pricing.yaml")
	if err := os.WriteFile(pricingPath, []byte(`"anthropic/claude-haiku-4-5": { input: 1.0, output: 5.0, cache_read: 0.1, cache_write: 1.25 }`+"\n"), 0o600); err != nil {
		t.Fatalf("write pricing file: %v", err)
	}
	reloadPricing(table, pricingPath, "", logger)
	if _, ok := table.Lookup("anthropic/claude-haiku-4-5"); !ok {
		t.Fatal("expected pricing reload from file to update table")
	}

	reloadPricing(table, filepath.Join(t.TempDir(), "missing.yaml"), "", logger)
	if _, ok := table.Lookup("anthropic/claude-haiku-4-5"); !ok {
		t.Fatal("expected previous pricing table to remain after failed reload")
	}

	cfgPath := writeTempConfig(t, validDoctorConfigYAML)
	reloadPricing(table, "", cfgPath, logger)
	if _, ok := table.Lookup("anthropic/claude-sonnet-4-6"); !ok {
		t.Fatal("expected pricing reload from daemon config to update table")
	}
}

func newLazyTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	poolCfg, err := pgxpool.ParseConfig("postgres://factory@127.0.0.1:1/factory?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig: %v", err)
	}
	poolCfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func assertFactoryRiverWorkersRegistered(t *testing.T, workers *river.Workers) {
	t.Helper()
	// River snapshots Workers.workersMap inside durable.NewRiverHost -> river.NewClient.
	// Attempting to register any duplicate worker kind must fail, proving each worker
	// was already registered in workers BEFORE NewRiverHost is called.
	if err := river.AddWorkerSafely(workers, &factory.EpisodeWorker{}); err == nil {
		t.Fatal("expected factory_episode worker to already be registered before NewRiverHost")
	}
	if err := river.AddWorkerSafely(workers, &archive.RetentionGCWorker{}); err == nil {
		t.Fatal("expected durable_retention_gc worker to already be registered before NewRiverHost")
	}
	if err := river.AddWorkerSafely(workers, &sweeps.BlockedSweepWorker{}); err == nil {
		t.Fatal("expected factory_sweep_blocked worker to already be registered before NewRiverHost")
	}
	if err := river.AddWorkerSafely(workers, &sweeps.MissedMergeSweepWorker{}); err == nil {
		t.Fatal("expected factory_sweep_missed_merge worker to already be registered before NewRiverHost")
	}
	if err := river.AddWorkerSafely(workers, &sweeps.AutoRebaseSweepWorker{}); err == nil {
		t.Fatal("expected factory_sweep_auto_rebase worker to already be registered before NewRiverHost")
	}
}

func TestPrepareFactoryRiverWorkersRegistersFactoryEpisodeBeforeNewRiverHost(t *testing.T) {
	t.Parallel()

	cfg := testDaemonConfig(t)
	dirs, err := prepareLiveDataDirs(cfg.DataDir)
	if err != nil {
		t.Fatalf("prepareLiveDataDirs: %v", err)
	}
	pool := newLazyTestPool(t)
	ff := forgefake.New()
	blockerWaker := &factoryBlockerWaker{}
	var backendHolder atomic.Pointer[factory.PostgresBackend]

	bundle, err := prepareFactoryRiverWorkers(factoryRiverWorkersInput{
		DaemonCfg:     cfg,
		Dirs:          dirs,
		Pools:         &livePools{factory: pool},
		GitForge:      ff,
		WorkTracker:   ff,
		BootID:        "boot-test-workers",
		Getenv:        func(string) string { return "" },
		BlockerWaker:  blockerWaker,
		BackendHolder: &backendHolder,
	})
	if err != nil {
		t.Fatalf("prepareFactoryRiverWorkers: %v", err)
	}
	if bundle.workers == nil || bundle.episodeWorker == nil {
		t.Fatalf("expected non-nil workers and episodeWorker, got %+v", bundle)
	}
	if len(bundle.periodicJobs) != 3 {
		t.Fatalf("expected 3 periodic jobs (retention_gc + blocked + missed_merge), got %d", len(bundle.periodicJobs))
	}

	assertFactoryRiverWorkersRegistered(t, bundle.workers)

	host, err := durable.NewRiverHost(pool, durable.RiverHostConfig{
		Schema:       durable.SchemaFactory,
		Concurrency:  cfg.Concurrency,
		Workers:      bundle.workers,
		PeriodicJobs: bundle.periodicJobs,
		Logger:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil || host == nil {
		t.Fatalf("durable.NewRiverHost with prepared workers: host=%v err=%v", host, err)
	}
}

func TestLateEpisodeWorkerDelegation(t *testing.T) {
	t.Parallel()

	worker := &lateEpisodeWorker{}
	job := &river.Job[factory.EpisodeJobArgs]{
		Args: factory.EpisodeJobArgs{
			TaskID:      "task-missing",
			Repo:        "your-org/your-repo",
			IssueNumber: 1,
		},
	}
	if err := worker.Work(context.Background(), job); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("expected not-initialized error before SetService, got %v", err)
	}

	cfg := testDaemonConfig(t)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	classifier := secretclassifier.New()
	opsState, budget, _, err := initDryRunOpsStores(cfg, logger, classifier)
	if err != nil {
		t.Fatalf("initDryRunOpsStores: %v", err)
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
		DataDir:      cfg.DataDir,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("factory.NewService: %v", err)
	}

	worker.SetService(svc)
	err = worker.Work(context.Background(), job)
	if err == nil {
		t.Fatal("expected error when delegating unknown task to svc.RunEpisode")
	}
	if strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("expected worker to delegate to bound service, got %v", err)
	}
}

type capturePathAEnqueuer struct {
	reqs []reviewservice.PathAReviewRequest
}

func (e *capturePathAEnqueuer) EnqueuePathAReview(_ context.Context, req reviewservice.PathAReviewRequest) (int64, error) {
	e.reqs = append(e.reqs, req)
	return int64(len(e.reqs)), nil
}

func TestOI2_ReviewStackWiresRiverPathAEnqueuerAndIngressFanOut(t *testing.T) {
	t.Parallel()
	ctx, env, classifier := context.Background(), newSmokeEndToEndEnv(t), secretclassifier.New()
	env.cfg.GitHub.Webhook = config.WebhookConfig{Enabled: true, SecretEnv: "TEST_WH_SECRET", ListenAddr: "127.0.0.1:0"}
	pgStack, err := buildReviewServiceStack(reviewStackInput{DaemonCfg: env.cfg, ReviewPool: newLazyTestPool(t), Forge: env.ff, Tracker: env.ff, Redactor: classifier, Logger: env.logger})
	if _, ok := pgStack.enqueuer.(*reviewservice.RiverPathAEnqueuer); err != nil || pgStack.storeMode != "postgres" || pgStack.riverHost == nil || !ok {
		t.Fatalf("buildReviewServiceStack(postgres): stack=%+v err=%v", pgStack, err)
	}

	trackedPR := int64(50)
	_, _ = env.backend.UpsertTask(ctx, durable.Task{TaskID: "task-pr-50", Repo: env.repo.String(), IssueNumber: 5, Status: workflow.StateReadyForReview, PRNumber: &trackedPR, ClaimEpoch: 1})
	enq, revStore := &capturePathAEnqueuer{}, reviewservice.NewMemoryStore()
	revSvc, _ := reviewservice.NewService(reviewservice.ServiceConfig{Store: revStore, Engine: stubPathAEngine{}, Forge: env.ff, Tracker: env.ff, Enqueuer: enq, Redactor: classifier, Logger: env.logger, FactoryBotLogins: []string{"factory-bot[bot]"}})
	_, _ = revSvc.Review(ctx, reviewengine.ReviewRequest{RepoFullName: env.repo.String(), PRNumber: 42, BaseSHA: "base-42", HeadSHA: "sha-42-open", Mode: reviewengine.ReviewModePROnly})
	poller, _ := buildIngressPoller(env.cfg, env.ff, &liveOpsDeps{}, env.svc, env.logger, revSvc)
	whSecret := "oi2-test-secret"
	whSrv, _ := buildOptionalWebhookServer(env.cfg, func(k string) string { return map[string]string{"TEST_WH_SECRET": whSecret}[k] }, &liveOpsDeps{}, env.svc, revSvc)

	now := time.Now().UTC()
	env.ff.SeedPullRequest(env.repo, forge.PullRequest{Number: 42, State: "open", HeadRef: "feat/ext", HeadSHA: "sha-42-open", BaseRef: "main", Author: forge.User{Login: "alice"}, CreatedAt: now, UpdatedAt: now})
	env.ff.SeedPullRequest(env.repo, forge.PullRequest{Number: 50, State: "open", HeadRef: "feat/5", HeadSHA: "sha-50", BaseRef: "main", Author: forge.User{Login: "alice"}, CreatedAt: now, UpdatedAt: now})
	if _, err := poller.PollRepoOnce(ctx, env.repo); err != nil {
		t.Fatalf("PollRepoOnce: %v", err)
	}
	for _, wh := range [][3]string{
		{"d-sync", "pull_request", `{"action":"synchronize","number":42,"repository":{"full_name":"your-org/your-repo"},"sender":{"id":77,"login":"alice"},"pull_request":{"id":42,"number":42,"state":"open","head":{"ref":"feat/ext","sha":"sha-42-sync"},"base":{"ref":"main","sha":"base-42"},"user":{"id":77,"login":"alice"}}}`},
		{"d-lbl", "pull_request", `{"action":"labeled","number":42,"label":{"name":"factory:review"},"repository":{"full_name":"your-org/your-repo"},"sender":{"id":77,"login":"alice"},"pull_request":{"id":42,"number":42,"state":"open","head":{"ref":"feat/ext","sha":"sha-42-sync"},"base":{"ref":"main","sha":"base-42"},"user":{"id":77,"login":"alice"}}}`},
		{"d-rate", "issue_comment", `{"action":"created","repository":{"full_name":"your-org/your-repo"},"sender":{"id":77,"login":"alice"},"issue":{"id":42,"number":42,"state":"open"},"comment":{"id":9001,"body":"review-rating: F-01 useful","user":{"id":77,"login":"alice"}}}`},
	} {
		mac := hmac.New(sha256.New, []byte(whSecret))
		_, _ = mac.Write([]byte(wh[2]))
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(wh[2]))
		req.Header.Set("X-GitHub-Event", wh[1])
		req.Header.Set("X-GitHub-Delivery", wh[0])
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		whSrv.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("webhook %s status=%d body=%s", wh[1], rec.Code, rec.Body.String())
		}
	}
	prRec, ok, _ := revStore.GetPRReviewByKey(ctx, reviewengine.PathAIdempotencyKey(env.repo.String(), 42, "sha-42-open"))
	if ratings, err := revStore.ListFeedbackRatingsByReview(ctx, prRec.ReviewID); !ok || err != nil || len(enq.reqs) != 3 || enq.reqs[0].HeadSHA != "sha-42-open" || enq.reqs[1].HeadSHA != "sha-42-sync" || enq.reqs[2].TriggerActor != "alice" || len(ratings) != 1 || ratings[0].Rating != string(reviewengine.RatingUseful) || ratings[0].Rater != "alice" {
		t.Fatalf("OI-2 fan-out mismatch: reqs=%+v ratings=%+v err=%v", enq.reqs, ratings, err)
	}
	failSink := &fanOutEventSink{factoryTracker: failingTrackerReader{err: errors.New("db down")}, reviewSink: revSvc}
	if err := failSink.Emit(ctx, ingress.DomainEvent{Type: ingress.EventPullRequestOpened, Repo: env.repo, PRNumber: 77, HeadSHA: "sha-77"}); err == nil || len(enq.reqs) != 3 {
		t.Fatalf("expected fail-closed fanOutEventSink: err=%v reqs=%d", err, len(enq.reqs))
	}
	var gotRepo forge.RepoID
	stopErr := errors.New("stop-rebase-token")
	runner := sweeps.NewRepoLocalGitRebaseRunner(func(_ context.Context, r forge.RepoID) (string, error) { gotRepo = r; return "", stopErr }, nil, nil)
	if _, _, err := runner.RemoteBranchSHA(ctx, sweeps.RebaseRequest{Repo: "org-two/service-b", RepoDir: t.TempDir(), RemoteURL: "https://github.com/org-two/service-b.git", Branch: "feat/1"}); !errors.Is(err, stopErr) || gotRepo != (forge.RepoID{Owner: "org-two", Name: "service-b"}) {
		t.Fatalf("RemoteBranchSHA repo token: got repo=%+v err=%v", gotRepo, err)
	}
	if err := runner.PushWithLease(ctx, sweeps.PushLeaseRequest{Repo: "org-three/service-c", RepoDir: t.TempDir(), RemoteURL: "https://github.com/org-three/service-c.git", Branch: "feat/2", ExpectedRemoteSHA: strings.Repeat("a", 40)}); !errors.Is(err, stopErr) || gotRepo != (forge.RepoID{Owner: "org-three", Name: "service-c"}) {
		t.Fatalf("PushWithLease repo token: got repo=%+v err=%v", gotRepo, err)
	}
}

type failingTrackerReader struct {
	ingress.TrackerStateReader
	err error
}

func (f failingTrackerReader) IsTrackedPR(context.Context, forge.RepoID, int64) (bool, error) {
	return false, f.err
}

type stubPathAEngine struct{}

func (stubPathAEngine) Review(_ context.Context, req reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	return reviewengine.ReviewVerdict{SchemaVersion: reviewengine.SchemaVersion, Mode: req.Mode, OverallSeverity: reviewengine.SeverityLow, Decision: reviewengine.DecisionApprove, Findings: []reviewengine.Finding{{ID: "F-01", Fingerprint: "fp-oi2-1", Lens: reviewengine.LensCorrectness, Severity: reviewengine.SeverityLow, File: "main.go", Line: 10, Title: "Sample"}}}, nil
}
