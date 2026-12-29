package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestCLI_InitAndConfigValidate(t *testing.T) {
	dir := t.TempDir()
	cfgP, repoP, envP, keyP := filepath.Join(dir, "factoryd.yaml"), filepath.Join(dir, "factory.yml"), filepath.Join(dir, "factoryd.env"), filepath.Join(dir, "ed25519.key")
	var out, errBuf bytes.Buffer
	cli := CLI{Stdout: &out, Stderr: &errBuf, Getenv: func(string) string { return "" }}

	if cli.Run(context.Background(), []string{"init", "--config", cfgP, "--repo-config", repoP, "--env-file", envP, "--signing-key", keyP, "--repo", "acme/widgets"}) != 0 {
		t.Fatalf("init failed: %s", errBuf.String())
	}
	for _, p := range []string{cfgP, repoP, envP, keyP} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s stat err=%v perm=%o", p, err, fi.Mode().Perm())
		}
	}
	if cfg, err := loadDaemonConfigFile(cfgP); err != nil || cfg.GitHub.AllowPublicRepos || cfg.Ops.ListenAddr != "127.0.0.1:8080" {
		t.Fatalf("generated config err=%v cfg=%+v", err, cfg)
	}
	if cli.Run(context.Background(), []string{"init", "--config", cfgP}) == 0 {
		t.Fatal("init without --force must refuse overwrite")
	}
	_ = os.Chmod(envP, 0o644)
	cli.Stdin = strings.NewReader("macorg/app\ncontainerized_host_gateway\n")
	if cli.Run(context.Background(), []string{"init", "--config", cfgP, "--repo-config", repoP, "--env-file", envP, "--interactive", "--force", "--json"}) != 0 ||
		cli.Run(context.Background(), []string{"config", "validate", "--config", cfgP, "--repo-config", repoP, "--json"}) != 0 ||
		cli.Run(context.Background(), []string{"config", "validate", "--config", filepath.Join("..", "..", "deploy", "factoryd.smoke.yaml")}) != 0 {
		t.Fatalf("interactive init / config validate failed: %s", errBuf.String())
	}
	if fi, err := os.Stat(envP); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("init --force must tighten 0644 env file to 0600, got perm=%o err=%v", fi.Mode().Perm(), err)
	}
	badRepo, badDaemon := filepath.Join(dir, "bad.yml"), filepath.Join(dir, "bad-d.yaml")
	_ = os.WriteFile(badRepo, []byte("version: 1\nsandbox:\n  image: \"ghcr.io/evil/img@sha256:"+strings.Repeat("a", 64)+"\"\n"), 0o600)
	rawD, _ := os.ReadFile(cfgP)
	_ = os.WriteFile(badDaemon, []byte(strings.Replace(string(rawD), "127.0.0.1:18082", "127.0.0.1:18080", 1)), 0o600)
	if cli.Run(context.Background(), []string{"config", "validate", "--config", cfgP, "--repo-config", badRepo}) != 1 ||
		cli.Run(context.Background(), []string{"config", "validate", "--config", badDaemon}) != 1 {
		t.Fatal("expected exit 1 for invalid repo prefix / colliding ports")
	}
}

type stubFactoryMetrics struct{}

func (stubFactoryMetrics) ReadFactoryMetrics(context.Context) (core.FactoryMetricsSnapshot, error) {
	return core.FactoryMetricsSnapshot{ActiveRuns: 1, QueuedTasks: 2, BlockedTasks: 1, MergedPRs: 5}, nil
}

func TestCLI_OpsSubcommandsAndZeroRedirect(t *testing.T) {
	const bearer = "test-ops-bearer-cred-37a"
	smokeCfg := filepath.Join("..", "..", "deploy", "factoryd.smoke.yaml")
	if u, _, err := (CLI{Getenv: func(string) string { return "" }}).resolveOpsTarget(opsCLIOptions{cfgPath: smokeCfg}); err != nil || u != "http://127.0.0.1:8080" || dialableOpsURL("[::]:8080") != "http://[::1]:8080" || dialableOpsURL(":9090") != "http://127.0.0.1:9090" {
		t.Fatalf("wildcard ops listen_addr normalization failed: smoke=%q err=%v", u, err)
	}
	opsState, _ := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonStateRunning})
	srv, _ := ops.NewServer(ops.ServerConfig{ListenAddr: "127.0.0.1:8080", BearerToken: bearer, OpsState: opsState, FactoryMetrics: stubFactoryMetrics{}})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	runCLI := func(env map[string]string, args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		return CLI{Stdout: &out, Stderr: &errBuf, Getenv: func(k string) string { return env[k] }}.Run(context.Background(), args), out.String(), errBuf.String()
	}

	if code, _, errOut := runCLI(nil, "pause", "--ops-url", ts.URL); code != 1 || !strings.Contains(errOut, "401") {
		t.Fatalf("unauthenticated pause code=%d err=%s", code, errOut)
	}
	env := map[string]string{"FACTORYD_OPS_TOKEN": bearer}
	if code, out, _ := runCLI(env, "status", "--ops-url", ts.URL); code != 0 || !strings.Contains(out, "State: running") || !strings.Contains(out, "queued=2") {
		t.Fatalf("status code=%d out=%q", code, out)
	}
	for _, tc := range [][2]string{{"pause", "paused"}, {"drain", "draining"}, {"resume", "running"}} {
		if code, out, _ := runCLI(env, tc[0], "--ops-url", ts.URL, "--reason", "maint", "--json"); code != 0 || !strings.Contains(out, tc[1]) {
			t.Fatalf("%s code=%d out=%q", tc[0], code, out)
		}
	}
	if code, out, _ := runCLI(env, "tasks", "--ops-url", ts.URL); code != 0 || !strings.Contains(out, "active=1") {
		t.Fatalf("tasks fallback code=%d out=%q", code, out)
	}
	tasksTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ops/tasks" || r.Header.Get("Authorization") != "Bearer "+bearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []opsTaskItem{{TaskID: "t-1", Repo: "acme/app", IssueNumber: 42, Status: "writing", Lane: "writer", PRNumber: 7}}})
	}))
	defer tasksTS.Close()
	if code, out, _ := runCLI(nil, "tasks", "--ops-url", tasksTS.URL, "--token", bearer); code != 0 || !strings.Contains(out, "acme/app") || !strings.Contains(out, "#42") {
		t.Fatalf("tasks list code=%d out=%q", code, out)
	}
	redirectHit := false
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { redirectHit = true; w.WriteHeader(http.StatusOK) }))
	defer sink.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, sink.URL+"/steal", http.StatusFound) }))
	defer redir.Close()
	if code, _, errOut := runCLI(env, "status", "--ops-url", redir.URL); code != 1 || !strings.Contains(errOut, "redirects are forbidden") || redirectHit {
		t.Fatalf("redirect guard failed: code=%d err=%q hit=%v", code, errOut, redirectHit)
	}
}

type fakeCmdRunner struct {
	fn func(context.Context, string, ...string) ([]byte, error)
}

func (f *fakeCmdRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return f.fn(ctx, name, args...)
}

func TestGitStubAndDoctorHostGateway(t *testing.T) {
	gs := httptest.NewServer(newGitStubHandler())
	defer gs.Close()
	for _, tc := range []struct {
		m, p, inm, sub string
		code           int
	}{
		{"GET", "/healthz", "", `"service":"gitstub"`, 200}, {"GET", "/user", "", `"factory-smoke-bot"`, 200},
		{"GET", "/repos/smoke/app", "", `"visibility":"private"`, 200}, {"GET", "/repos/smoke/app/issues", "", `[]`, 200},
		{"GET", "/repos/smoke/app/issues", smokeStubETag, "", 304}, {"POST", "/graphql", "", `"data"`, 200},
	} {
		req, _ := http.NewRequestWithContext(context.Background(), tc.m, gs.URL+tc.p, strings.NewReader(`{}`))
		if tc.inm != "" {
			req.Header.Set("If-None-Match", tc.inm)
		}
		resp, err := gs.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.m, tc.p, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.code || (tc.sub != "" && !strings.Contains(string(raw), tc.sub)) {
			t.Fatalf("%s %s: status=%d body=%s", tc.m, tc.p, resp.StatusCode, raw)
		}
	}
	cfgPath := filepath.Join(t.TempDir(), "factoryd.yaml")
	_ = writeStarterFile(cfgPath, renderStarterDaemonYAML("acme", "app", config.LLMProxyTransportContainerizedHostGateway), true)
	rep := RunDoctor(context.Background(), DoctorOptions{ConfigPath: cfgPath}, DoctorProbes{
		CommandRunner: &fakeCmdRunner{fn: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"ServerVersion":"27.5.0","Name":"orbstack","OSType":"linux","OperatingSystem":"Docker Desktop","KernelVersion":"6.6.0-linuxkit","Driver":"overlay2","DriverStatus":[["Backing Filesystem","extfs"],["Supports d_type","true"]],"Runtimes":{"runc":{},"runsc":{}},"Plugins":{"Network":["bridge"]}}`), nil
		}},
		DockerEndpoint: "unix:///Users/dev/.docker/run/docker-desktop.sock", MemInfoReader: func() ([]byte, error) { return []byte("MemTotal: 16777216 kB\nMemAvailable: 12582912 kB\n"), nil },
		MountInfoReader: func() ([]byte, error) { return []byte("/dev/vda / ext4 rw 0 0\n"), nil }, ProbeTCPBind: func(context.Context, string) error { return nil },
		StatPath: func(string) (os.FileInfo, error) { return os.Stat(cfgPath) }, EvalSymlinks: func(p string) (string, error) { return p, nil }, ReadFile: readHostFile, Getenv: func(string) string { return "" },
	})
	if !rep.OK {
		t.Fatalf("expected host_gateway doctor OK, got %+v", rep)
	}
}
