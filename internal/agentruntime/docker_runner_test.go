package agentruntime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const testPinnedSandboxImage = "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type splitFakeDockerRunner struct {
	mu           sync.Mutex
	calls        []recordedDockerCall
	runHandler   func(ctx context.Context, name string, args []string) ([]byte, error)
	splitHandler func(ctx context.Context, name string, args []string) ([]byte, []byte, int, error)
}

func (f *splitFakeDockerRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	copied := append([]string(nil), args...)
	f.calls = append(f.calls, recordedDockerCall{Name: name, Args: copied})
	h := f.runHandler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, name, copied)
	}
	return nil, nil
}

func (f *splitFakeDockerRunner) RunSplit(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	f.mu.Lock()
	copied := append([]string(nil), args...)
	f.calls = append(f.calls, recordedDockerCall{Name: name, Args: copied})
	sh := f.splitHandler
	rh := f.runHandler
	f.mu.Unlock()
	if sh != nil {
		return sh(ctx, name, copied)
	}
	if rh != nil {
		out, err := rh(ctx, name, copied)
		return out, nil, 0, err
	}
	return nil, nil, 0, nil
}

func (f *splitFakeDockerRunner) Calls() []recordedDockerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedDockerCall, len(f.calls))
	copy(out, f.calls)
	return out
}

type exitCodeErr struct {
	code   int
	stderr []byte
	msg    string
}

func (e exitCodeErr) Error() string       { return e.msg }
func (e exitCodeErr) ExitCode() int       { return e.code }
func (e exitCodeErr) StderrBytes() []byte { return e.stderr }

func newTestLaunchSpec(t *testing.T, scope CanonicalRunScope) ContainerLaunchSpec {
	t.Helper()
	ws := t.TempDir()
	return ContainerLaunchSpec{
		RunID:        "run-test-1",
		SessionScope: "scope-test-1",
		Scope:        scope,
		Lane:         config.LaneWriter,
		Image:        testPinnedSandboxImage,
		WorkspaceDir: ws,
		Command:      []string{"echo", "ok"},
	}
}

func mustNewTestDockerRunner(t *testing.T, runner CommandRunner, cfg DockerRunnerConfig) *DockerRunner {
	t.Helper()
	if cfg.TempRootDir == "" {
		cfg.TempRootDir = t.TempDir()
	}
	dr, err := NewDockerRunner(runner, cfg)
	if err != nil {
		t.Fatalf("NewDockerRunner: %v", err)
	}
	return dr
}

func containerInspectBridgeJSON(ip string, bridgeName string) []byte {
	payload := map[string]any{
		"Id":   "cid-1234567890",
		"Name": "/factory-oc-run-test-1",
		"NetworkSettings": map[string]any{
			"Networks": map[string]any{
				bridgeName: map[string]any{
					"IPAddress": ip,
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestDockerRunner_BuildRunArgsHardenedFlagsAndMounts(t *testing.T) {
	t.Parallel()

	dr := mustNewTestDockerRunner(t, &fakeDockerCommandRunner{}, DockerRunnerConfig{
		DefaultUser: "1234:5678",
	})

	gomodDir := t.TempDir()
	gocacheDir := t.TempDir()
	outDir := t.TempDir()

	spec := newTestLaunchSpec(t, RunScopeWriter)
	spec.WorkspaceReadOnly = true
	spec.OutputDir = outDir
	spec.SessionVolume = &SessionVolumeSpec{Source: "factory-session-run-test-1"}
	spec.CacheMounts = CacheMountSpec{
		GoModCacheDir:   gomodDir,
		GoCacheDir:      gocacheDir,
		GoCacheReadOnly: false,
	}
	spec.ProxyAuthCred = "lpx_ephemeral_secret_token_123456"
	spec.RequireProxyCred = true
	spec.RegProxyURL = DefaultWriterRegProxyURL
	spec.PIDsLimit = 128

	host := DockerHostInfo{SupportsStorageQuota: false, StorageQuotaReason: "extfs"}
	args, warnings, err := dr.BuildRunArgs(spec, host)
	if err != nil {
		t.Fatalf("BuildRunArgs: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings without StorageOptSize: %v", warnings)
	}

	assertHasRequiredFlags(t, args, []string{
		"--pull=never",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
	})
	assertFlagPair(t, args, "--user", "1234:5678")
	assertFlagPair(t, args, "--pids-limit", "128")
	assertFlagPair(t, args, "--network", DefaultWriterBridgeName)

	assertTmpfsPermissions(t, args, true)
	assertContainsMount(t, args, "type=bind,src="+spec.WorkspaceDir+",dst=/workspace,readonly")
	assertContainsMount(t, args, "type=bind,src="+outDir+",dst=/output")
	assertContainsMount(t, args, "type=volume,src=factory-session-run-test-1,dst=/session")
	assertContainsMount(t, args, "type=bind,src="+gomodDir+",dst=/go/pkg/mod,readonly")
	assertContainsMount(t, args, "type=bind,src="+gocacheDir+",dst=/tmp/gocache")

	assertContainsEnv(t, args, "GOWORK=off")
	assertContainsEnv(t, args, "GOTOOLCHAIN=local")
	assertContainsEnv(t, args, "FACTORY_LLM_PROXY_URL="+DefaultWriterLLMProxyURL)
	assertContainsEnv(t, args, "FACTORY_REG_PROXY_URL="+DefaultWriterRegProxyURL)
	assertContainsEnv(t, args, "FACTORY_RUN_TOKEN="+spec.ProxyAuthCred)
	assertContainsFlag(t, args, "--label", "factory.managed=true")
	assertContainsFlag(t, args, "--label", "factory.run_id=run-test-1")
	assertContainsFlag(t, args, "--label", "factory.run_scope=writer")
}

func TestDockerRunner_BuildRunArgsNetworkAndRuntimeIsolation(t *testing.T) {
	t.Parallel()

	dr := mustNewTestDockerRunner(t, &fakeDockerCommandRunner{}, DockerRunnerConfig{
		RequireIsolatedPathARuntime: true,
	})

	// 1. --network=none strips proxy env and attaches network none.
	netNoneSpec := newTestLaunchSpec(t, RunScopeWriter)
	netNoneSpec.NetworkNone = true
	netNoneSpec.ProxyAuthCred = "lpx_should_not_appear"
	args, _, err := dr.BuildRunArgs(netNoneSpec, DockerHostInfo{})
	if err != nil {
		t.Fatalf("BuildRunArgs network=none: %v", err)
	}
	assertFlagPair(t, args, "--network", "none")
	for _, forbiddenPrefix := range []string{
		"FACTORY_LLM_PROXY_URL=",
		"ANTHROPIC_BASE_URL=",
		"OPENAI_BASE_URL=",
		"GOOGLE_GEMINI_BASE_URL=",
		"FACTORY_RUN_TOKEN=",
		"FACTORY_REG_PROXY_URL=",
	} {
		assertNoEnvPrefix(t, args, forbiddenPrefix)
	}
	// Default gocache tmpfs has noexec while /tmp does not.
	assertTmpfsPermissions(t, args, false)

	// 2. Untrusted Path A uses factory_untrusted_net + runsc and blocks RegProxyURL.
	untrustedSpec := newTestLaunchSpec(t, RunScopeUntrusted)
	args, _, err = dr.BuildRunArgs(untrustedSpec, DockerHostInfo{})
	if err != nil {
		t.Fatalf("BuildRunArgs untrusted: %v", err)
	}
	assertFlagPair(t, args, "--network", DefaultUntrustedBridgeName)
	if !slices.Contains(args, "--runtime=runsc") {
		t.Fatalf("expected --runtime=runsc in %v", args)
	}
	assertContainsEnv(t, args, "FACTORY_LLM_PROXY_URL="+DefaultUntrustedLLMProxyURL)

	untrustedSpec.RegProxyURL = DefaultWriterRegProxyURL
	_, _, err = dr.BuildRunArgs(untrustedSpec, DockerHostInfo{})
	assertDockerTerminalCode(t, err, "regproxy_disallowed_untrusted")

	untrustedSpec.RegProxyURL = ""
	untrustedSpec.Runtime = "runc"
	_, _, err = dr.BuildRunArgs(untrustedSpec, DockerHostInfo{})
	assertDockerTerminalCode(t, err, "sandbox_path_a_runtime_unsafe")
}

func TestDockerRunner_StorageOptXFSAndPQuotaGating(t *testing.T) {
	t.Parallel()

	mountsWithPQuota := "/dev/sda1 / xfs rw,relatime 0 0\n/dev/sdb1 /var/lib/docker xfs rw,relatime,pquota 0 0\n"
	mountsExt4 := "/dev/sda1 /var/lib/docker ext4 rw,relatime 0 0\n"

	cases := []struct {
		name        string
		driver      string
		backingFS   string
		mounts      string
		wantFlag    bool
		wantWarning bool
	}{
		{
			name:        "xfs with pquota emits storage-opt",
			driver:      "overlay2",
			backingFS:   "xfs",
			mounts:      mountsWithPQuota,
			wantFlag:    true,
			wantWarning: false,
		},
		{
			name:        "ext4 omits storage-opt with warning",
			driver:      "overlay2",
			backingFS:   "extfs",
			mounts:      mountsExt4,
			wantFlag:    false,
			wantWarning: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeDockerCommandRunner{
				handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
					if len(args) > 0 && args[0] == "info" {
						return nativeLinuxDockerInfoJSON(tc.driver, tc.backingFS), nil
					}
					return nil, errors.New("unexpected docker command")
				},
			}
			dr := mustNewTestDockerRunner(t, runner, DockerRunnerConfig{
				DefaultStorageOptSize: "10g",
				Bridges: BridgeConfig{
					MountInfoReader: func() ([]byte, error) {
						return []byte(tc.mounts), nil
					},
				},
			})
			hostInfo, err := dr.InspectHostCapabilities(t.Context())
			if err != nil {
				t.Fatalf("InspectHostCapabilities: %v", err)
			}
			spec := newTestLaunchSpec(t, RunScopeWriter)
			args, warnings, err := dr.BuildRunArgs(spec, hostInfo)
			if err != nil {
				t.Fatalf("BuildRunArgs: %v", err)
			}
			hasStorageOpt := slices.Contains(args, "--storage-opt") && slices.Contains(args, "size=10g")
			if hasStorageOpt != tc.wantFlag {
				t.Fatalf("hasStorageOpt = %v, want %v (args=%v)", hasStorageOpt, tc.wantFlag, args)
			}
			if (len(warnings) > 0) != tc.wantWarning {
				t.Fatalf("warnings = %v, wantWarning=%v", warnings, tc.wantWarning)
			}
		})
	}
}

func TestDockerRunner_ImageAndPolicyValidation(t *testing.T) {
	t.Parallel()

	dr := mustNewTestDockerRunner(t, &fakeDockerCommandRunner{}, DockerRunnerConfig{
		AllowedImagePrefixes: []string{"ghcr.io/your-org/factory-sandbox-"},
	})

	if err := dr.ValidateImage(testPinnedSandboxImage); err != nil {
		t.Fatalf("ValidateImage valid image: %v", err)
	}

	invalidImages := []struct {
		image    string
		wantCode string
	}{
		{"", "sandbox_image_invalid"},
		{"-evil-flag", "sandbox_image_invalid"},
		{"ghcr.io/your-org/factory-sandbox-go:latest", "sandbox_image_not_digest_pinned"},
		{"ghcr.io/your-org/factory-sandbox-go@sha256:abcd", "sandbox_image_not_digest_pinned"},
		{"ghcr.io/your-org/factory-sandbox-go@sha256:" + strings.Repeat("A", 64), "sandbox_image_not_digest_pinned"},
		{"ghcr.io/other-org/factory-sandbox-go@sha256:" + strings.Repeat("a", 64), "sandbox_image_prefix_disallowed"},
	}
	for _, tc := range invalidImages {
		err := dr.ValidateImage(tc.image)
		assertDockerTerminalCode(t, err, tc.wantCode)
	}

	// Reject non-root user formats.
	for _, badUser := range []string{"0:0", "root", "1000", "0:1000", "1000:0"} {
		spec := newTestLaunchSpec(t, RunScopeWriter)
		spec.User = badUser
		_, _, err := dr.BuildRunArgs(spec, DockerHostInfo{})
		assertDockerTerminalCode(t, err, "sandbox_nonroot_user_required")
	}

	// Reject writable GOMODCACHE.
	writableGoMod := newTestLaunchSpec(t, RunScopeWriter)
	writableGoMod.CacheMounts = CacheMountSpec{
		GoModCacheDir:      t.TempDir(),
		GoModCacheWritable: true,
	}
	_, _, err := dr.BuildRunArgs(writableGoMod, DockerHostInfo{})
	assertDockerTerminalCode(t, err, "gomodcache_must_be_readonly")

	extraGoMod := newTestLaunchSpec(t, RunScopeWriter)
	extraGoMod.ExtraMounts = []MountSpec{{
		Type:     MountTypeBind,
		Source:   t.TempDir(),
		Target:   DefaultGoModCacheMountPath,
		ReadOnly: false,
	}}
	_, _, err = dr.BuildRunArgs(extraGoMod, DockerHostInfo{})
	assertDockerTerminalCode(t, err, "gomodcache_must_be_readonly")

	// Require proxy cred when flagged.
	reqCredSpec := newTestLaunchSpec(t, RunScopeWriter)
	reqCredSpec.RequireProxyCred = true
	_, _, err = dr.BuildRunArgs(reqCredSpec, DockerHostInfo{})
	assertDockerTerminalCode(t, err, "sandbox_missing_run_cred")
}

func TestDockerRunner_ForbiddenEnvAndCredentialRedaction(t *testing.T) {
	t.Parallel()

	assertForbiddenEnvKeysRejected(t)
	assertLaunchFailureRedactsSecrets(t)
}

func assertForbiddenEnvKeysRejected(t *testing.T) {
	t.Helper()
	dr := mustNewTestDockerRunner(t, &fakeDockerCommandRunner{}, DockerRunnerConfig{})
	forbidden := []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"GITHUB_TOKEN", "GH_TOKEN", "FACTORY_GIT_TOKEN", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "FACTORY_RUN_TOKEN", "FACTORY_LLM_PROXY_URL",
		"FACTORY_REG_PROXY_URL", "OPENCODE_SERVER_PASSWORD", "ANTHROPIC_BASE_URL",
		"OPENAI_BASE_URL", "GOOGLE_GEMINI_BASE_URL", "github_token",
	}
	for _, key := range forbidden {
		spec := newTestLaunchSpec(t, RunScopeWriter)
		spec.Env = map[string]string{key: "some-value"}
		_, _, err := dr.BuildRunArgs(spec, DockerHostInfo{})
		assertDockerTerminalCode(t, err, "sandbox_forbidden_env_override")
	}
}

func assertLaunchFailureRedactsSecrets(t *testing.T) {
	t.Helper()
	proxyCred := "lpx_" + "super_secret_proxy_cred_987654321"
	srvAuth := "srv-" + "auth-val-abc123xyz789"
	anthropicVal := "sk-ant-api03-" + "secretvalue1234567890abcdef"
	runner := &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			}
			if len(args) > 0 && args[0] == "run" {
				return nil, fmt.Errorf("docker run failed with a=%s b=%s c=%s", proxyCred, srvAuth, anthropicVal)
			}
			return nil, nil
		},
	}

	tempRoot := t.TempDir()
	ephemeralFile := filepath.Join(tempRoot, "temp-launch.txt")
	if err := os.WriteFile(ephemeralFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	drErr := mustNewTestDockerRunner(t, runner, DockerRunnerConfig{TempRootDir: tempRoot})
	spec := newTestLaunchSpec(t, RunScopeWriter)
	spec.ProxyAuthCred = proxyCred
	_, err := drErr.LaunchOpenCodeServe(t.Context(), OpenCodeServeOptions{
		Container:  spec,
		ServerAuth: srvAuth,
		TempPaths:  []string{ephemeralFile},
	})
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTransientInfra {
		t.Fatalf("expected transient_infra error, got %v", err)
	}
	assertNoSecretsLeaked(t, err.Error(), proxyCred, srvAuth, anthropicVal)
	if _, statErr := os.Stat(ephemeralFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed launch temp file cleanup, statErr=%v", statErr)
	}
}

func assertNoSecretsLeaked(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Fatalf("output leaked secret %q: %s", s, text)
		}
	}
	if !strings.Contains(text, "[REDACTED:") {
		t.Fatalf("expected [REDACTED:...] marker in %q", text)
	}
}

func TestDockerRunner_LaunchOpenCodeServeHealthPollingAndAuth(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	var authMismatches atomic.Int32
	expectedSecret := "oc-" + "health-val-42"
	expectedHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+expectedSecret))

	srv := newRetryingHealthServer(&attempts, &authMismatches, expectedHeader)
	defer srv.Close()

	host, port := parseTestServerHostPort(t, srv.URL)
	runner := newOpenCodeLaunchFakeRunner("cid-oc-123\n", host)
	dr := mustNewTestDockerRunner(t, runner, DockerRunnerConfig{HTTPClient: srv.Client()})

	spec := newTestLaunchSpec(t, RunScopeWriter)
	spec.Command = nil
	handle, err := dr.LaunchOpenCodeServe(t.Context(), OpenCodeServeOptions{
		Container:            spec,
		Port:                 port,
		ServerAuth:           expectedSecret,
		HealthTimeout:        2 * time.Second,
		HealthPollInterval:   5 * time.Millisecond,
		HealthRequestTimeout: 500 * time.Millisecond,
		WrapWithExitWrapper:  true,
		ExtraArgs:            []string{"--log-level", "info"},
	})
	if err != nil {
		t.Fatalf("LaunchOpenCodeServe: %v", err)
	}
	assertHealthyOpenCodeHandle(t, handle, host, port, authMismatches.Load())
	assertOpenCodeRunArgs(t, runner.Calls(), expectedSecret)
}

func newRetryingHealthServer(attempts, authMismatches *atomic.Int32, expectedHeader string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultOpenCodeHealthPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != expectedHeader {
			authMismatches.Add(1)
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`starting`))
		case 2:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"healthy":false}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"healthy":true,"version":"1.2.3"}`))
		}
	}))
}

func parseTestServerHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(rawURL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", rawURL, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", portStr, err)
	}
	return host, port
}

func newOpenCodeLaunchFakeRunner(containerIDOut, bridgeIP string) *fakeDockerCommandRunner {
	return &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch args[0] {
			case "info":
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			case "run":
				return []byte(containerIDOut), nil
			case "inspect":
				return containerInspectBridgeJSON(bridgeIP, DefaultWriterBridgeName), nil
			case "stop", "rm":
				return []byte("ok"), nil
			default:
				return nil, fmt.Errorf("unexpected command %v", args)
			}
		},
	}
}

func assertHealthyOpenCodeHandle(t *testing.T, handle OpenCodeServeHandle, host string, port int, mismatches int32) {
	t.Helper()
	if !handle.Health.Healthy || handle.Health.Attempts != 3 {
		t.Fatalf("unexpected HealthCheckResult: %+v", handle.Health)
	}
	if mismatches != 0 {
		t.Fatalf("expected all health probes to include matching Basic auth, got %d mismatch(es)", mismatches)
	}
	if handle.ContainerID != "cid-oc-123" || handle.BridgeIP != host || handle.Port != port {
		t.Fatalf("unexpected handle: %+v", handle)
	}
}

func assertOpenCodeRunArgs(t *testing.T, calls []recordedDockerCall, expectedSecret string) {
	t.Helper()
	var runArgs []string
	for _, call := range calls {
		if len(call.Args) > 0 && call.Args[0] == "run" {
			runArgs = call.Args
		}
	}
	if !slices.Contains(runArgs, "-d") {
		t.Fatalf("expected detached -d flag in %v", runArgs)
	}
	if !slices.Contains(runArgs, "--pull=never") {
		t.Fatalf("expected --pull=never flag in %v", runArgs)
	}
	if !slices.Contains(runArgs, defaultExitWrapperBinary) || !slices.Contains(runArgs, "opencode") {
		t.Fatalf("expected wrapped opencode serve command in %v", runArgs)
	}
	assertContainsEnv(t, runArgs, "OPENCODE_SERVER_PASSWORD="+expectedSecret)
}

func TestDockerRunner_LaunchOpenCodeServeTimeoutCleanupAndNetworkNoneRejection(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`not ready`))
	}))
	defer srv.Close()

	host, port := parseTestServerHostPort(t, srv.URL)
	runner := newOpenCodeLaunchFakeRunner("cid-timeout-1\n", host)

	tempRoot := t.TempDir()
	sessionTmp := filepath.Join(tempRoot, "cleanup-on-timeout")
	if err := os.MkdirAll(sessionTmp, 0o750); err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}

	dr := mustNewTestDockerRunner(t, runner, DockerRunnerConfig{
		HTTPClient:  srv.Client(),
		TempRootDir: tempRoot,
	})

	badSpec := newTestLaunchSpec(t, RunScopeWriter)
	badSpec.NetworkNone = true
	_, err := dr.LaunchOpenCodeServe(t.Context(), OpenCodeServeOptions{Container: badSpec})
	assertDockerTerminalCode(t, err, "opencode_serve_requires_bridge")

	spec := newTestLaunchSpec(t, RunScopeWriter)
	_, err = dr.LaunchOpenCodeServe(t.Context(), OpenCodeServeOptions{
		Container:            spec,
		Port:                 port,
		HealthTimeout:        40 * time.Millisecond,
		HealthPollInterval:   5 * time.Millisecond,
		HealthRequestTimeout: 20 * time.Millisecond,
		TempPaths:            []string{sessionTmp},
	})
	assertTransientHealthTimeoutErr(t, err)
	assertRunnerSawStopAndRM(t, runner.Calls())
	if _, statErr := os.Stat(sessionTmp); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp path cleanup on health timeout, statErr=%v", statErr)
	}
}

func assertTransientHealthTimeoutErr(t *testing.T, err error) {
	t.Helper()
	var wfErr *workflow.WorkflowError
	if !errors.As(err, &wfErr) || wfErr.Class != workflow.ErrorClassTransientInfra || wfErr.Code != "opencode_health_timeout" {
		t.Fatalf("expected transient_infra opencode_health_timeout, got %v", err)
	}
}

func assertRunnerSawStopAndRM(t *testing.T, calls []recordedDockerCall) {
	t.Helper()
	var sawStop, sawRM bool
	for _, call := range calls {
		if len(call.Args) > 0 && call.Args[0] == "stop" {
			sawStop = true
		}
		if len(call.Args) > 0 && call.Args[0] == "rm" {
			sawRM = true
		}
	}
	if !sawStop || !sawRM {
		t.Fatalf("expected docker stop and rm cleanup, calls=%v", calls)
	}
}

func TestDockerRunner_ProbeHealthBoundedResponse(t *testing.T) {
	t.Parallel()

	oversized := strings.Repeat("x", maxHealthResponseBytes+1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(oversized))
	}))
	defer srv.Close()

	host, port := parseTestServerHostPort(t, srv.URL)
	dr := mustNewTestDockerRunner(t, &fakeDockerCommandRunner{}, DockerRunnerConfig{HTTPClient: srv.Client()})
	res, err := dr.ProbeHealth(t.Context(), host, port, "/global/health", "", time.Second, 10*time.Millisecond, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("ProbeHealth: %v", err)
	}
	if len(res.Body) > maxHealthResponseBytes {
		t.Fatalf("health response body %d exceeded maxHealthResponseBytes %d", len(res.Body), maxHealthResponseBytes)
	}
}

func TestDockerRunner_RunOneShotExecutionTimeoutAndBounds(t *testing.T) {
	t.Parallel()

	tempRoot := t.TempDir()
	assertRunOneShotHappyPathAndRedaction(t, tempRoot)
	assertRunOneShotTimeoutCleanup(t, tempRoot)
	assertRunOneShotFallbackNonZeroExit(t, tempRoot)
}

func assertRunOneShotHappyPathAndRedaction(t *testing.T, tempRoot string) {
	t.Helper()
	tempDir := filepath.Join(tempRoot, "oneshot-tmp")
	if err := os.MkdirAll(tempDir, 0o750); err != nil {
		t.Fatalf("mkdir tempDir: %v", err)
	}
	proxyVal := "lpx_" + "oneshot_secret_value_123456"
	splitRunner := &splitFakeDockerRunner{
		runHandler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			}
			return nil, fmt.Errorf("unexpected Run cmd %v", args)
		},
		splitHandler: func(_ context.Context, _ string, _ []string) ([]byte, []byte, int, error) {
			return []byte("stdout token=" + proxyVal), []byte("stderr ghp_" + "1234567890abcdefghijklmnopqrstuvwxyz"), 0, nil
		},
	}

	dr := mustNewTestDockerRunner(t, splitRunner, DockerRunnerConfig{TempRootDir: tempRoot})
	res, err := dr.RunOneShot(t.Context(), OneShotExecSpec{
		RunID:         "run-oneshot-1",
		Scope:         RunScopeWriter,
		Image:         testPinnedSandboxImage,
		WorkspaceDir:  t.TempDir(),
		NetworkNone:   true,
		ProxyAuthCred: proxyVal,
		Command:       []string{"go", "test", "./..."},
		TempPaths:     []string{tempDir},
	})
	if err != nil || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("RunOneShot happy path = (%+v, %v)", res, err)
	}
	assertDockerRunCallContainsFlag(t, splitRunner.Calls(), "--pull=never")
	assertNoSecretsLeaked(t, res.Stdout, proxyVal)
	assertNoSecretsLeaked(t, res.Stderr, "ghp_")
	if _, statErr := os.Stat(tempDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected TempPaths cleanup, statErr=%v", statErr)
	}
}

func assertDockerRunCallContainsFlag(t *testing.T, calls []recordedDockerCall, flag string) {
	t.Helper()
	for _, call := range calls {
		if len(call.Args) > 0 && call.Args[0] == "run" && slices.Contains(call.Args, flag) {
			return
		}
	}
	t.Fatalf("expected docker run args to contain %q, calls=%v", flag, calls)
}

func assertRunOneShotTimeoutCleanup(t *testing.T, tempRoot string) {
	t.Helper()
	timeoutRunner := &splitFakeDockerRunner{
		splitHandler: func(ctx context.Context, _ string, args []string) ([]byte, []byte, int, error) {
			if len(args) > 0 && args[0] == "info" {
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil, 0, nil
			}
			<-ctx.Done()
			return []byte("partial stdout"), []byte("partial stderr"), -1, ctx.Err()
		},
		runHandler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			}
			return []byte("ok"), nil
		},
	}
	drTimeout := mustNewTestDockerRunner(t, timeoutRunner, DockerRunnerConfig{TempRootDir: tempRoot})
	timeoutRes, err := drTimeout.RunOneShot(t.Context(), OneShotExecSpec{
		RunID:        "run-oneshot-timeout",
		Scope:        RunScopeWriter,
		Image:        testPinnedSandboxImage,
		WorkspaceDir: t.TempDir(),
		NetworkNone:  true,
		Command:      []string{"sleep", "60"},
		Timeout:      25 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) || !timeoutRes.TimedOut {
		t.Fatalf("expected DeadlineExceeded and TimedOut=true, got (res=%+v, err=%v)", timeoutRes, err)
	}
	assertRunnerSawStopAndRM(t, timeoutRunner.Calls())
}

func assertRunOneShotFallbackNonZeroExit(t *testing.T, tempRoot string) {
	t.Helper()
	fallbackRunner := &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			}
			return []byte("fail out"), exitCodeErr{code: 2, stderr: []byte("lint failure"), msg: "exit 2"}
		},
	}
	drFallback := mustNewTestDockerRunner(t, fallbackRunner, DockerRunnerConfig{TempRootDir: tempRoot})
	failRes, err := drFallback.RunOneShot(t.Context(), OneShotExecSpec{
		RunID:        "run-oneshot-exit2",
		Scope:        RunScopeWriter,
		Image:        testPinnedSandboxImage,
		WorkspaceDir: t.TempDir(),
		NetworkNone:  true,
		Command:      []string{"golangci-lint", "run"},
	})
	if err != nil || failRes.ExitCode != 2 || failRes.Stderr != "lint failure" {
		t.Fatalf("expected exitCode=2 with nil err, got (res=%+v, err=%v)", failRes, err)
	}
}

func TestDockerRunner_ListManagedContainersAndStopAndRemove(t *testing.T) {
	t.Parallel()

	psNDJSON := strings.Join([]string{
		`{"ID":"c1","Names":"/factory-oc-run1","Image":"img:1","State":"running","Status":"Up 2m","CreatedAt":"2026-12-11T10:00:00Z","Labels":"factory.managed=true,factory.run_id=run1,factory.run_scope=writer,factory.lane=writer,factory.session_scope=s1"}`,
		`{"ID":"c2","Names":"unmanaged","Image":"img:2","State":"running","Status":"Up 5m","CreatedAt":"2026-12-11T10:00:00Z","Labels":{"factory.managed":"false"}}`,
		`{"ID":"c3","Names":"/factory-pr-run2","Image":"img:3","State":"exited","Status":"Exited (0)","CreatedAt":"2026-12-11 10:05:00 +0000 UTC","Labels":{"factory.managed":"true","factory.run_id":"run2","factory.run_scope":"untrusted","factory.lane":"pr_review"}}`,
	}, "\n")

	runner := &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte(psNDJSON), nil
			case "stop":
				return nil, errors.New("Error response from daemon: container already stopped")
			case "rm":
				return []byte("c1"), nil
			default:
				return nil, fmt.Errorf("unexpected cmd %v", args)
			}
		},
	}

	tempRoot := t.TempDir()
	dr := mustNewTestDockerRunner(t, runner, DockerRunnerConfig{
		TempRootDir:      tempRoot,
		StopGraceSeconds: 7,
	})

	assertListedManagedContainers(t, dr)
	assertStopAndRemoveCleansTempPaths(t, dr, runner, tempRoot)
}

func assertListedManagedContainers(t *testing.T, dr *DockerRunner) {
	t.Helper()
	items, err := dr.ListManagedContainers(t.Context())
	if err != nil || len(items) != 2 {
		t.Fatalf("ListManagedContainers = (%+v, %v), want 2 items", items, err)
	}
	if items[0].ContainerName != "factory-oc-run1" || items[0].RunScope != RunScopeWriter || items[0].Lane != config.LaneWriter {
		t.Fatalf("unexpected first item: %+v", items[0])
	}
	if items[1].ContainerName != "factory-pr-run2" || items[1].RunScope != RunScopeUntrusted || items[1].Lane != config.LanePRReview {
		t.Fatalf("unexpected second item: %+v", items[1])
	}
}

func assertStopAndRemoveCleansTempPaths(t *testing.T, dr *DockerRunner, runner *fakeDockerCommandRunner, tempRoot string) {
	t.Helper()
	trackedDir := filepath.Join(tempRoot, "tracked-run1")
	extraDir := filepath.Join(tempRoot, "extra-run1")
	outsideDir := t.TempDir()
	for _, d := range []string{trackedDir, extraDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	dr.RegisterTempPaths("c1", trackedDir)
	if err := dr.StopAndRemoveWithTempPaths(t.Context(), "c1", []string{extraDir}); err != nil {
		t.Fatalf("StopAndRemoveWithTempPaths: %v", err)
	}
	assertRunnerPathRemoved(t, trackedDir)
	assertRunnerPathRemoved(t, extraDir)
	assertStopSawGrace(t, runner.Calls(), "7")

	if err := dr.StopAndRemoveWithTempPaths(t.Context(), "c1", []string{outsideDir}); err == nil {
		t.Fatal("expected refusal when deleting path outside TempRootDir")
	}
	if err := dr.StopAndRemove(t.Context(), "-evil"); err == nil {
		t.Fatal("expected invalid container ref error")
	}
}

func assertRunnerPathRemoved(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, err=%v", p, err)
	}
}

func assertStopSawGrace(t *testing.T, calls []recordedDockerCall, grace string) {
	t.Helper()
	for _, call := range calls {
		if len(call.Args) >= 4 && call.Args[0] == "stop" && call.Args[1] == "--time" && call.Args[2] == grace {
			return
		}
	}
	t.Fatalf("expected --time %s in stop call, calls=%v", grace, calls)
}

func assertDockerTerminalCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected terminal_policy error (%s), got nil", wantCode)
	}
	if workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected ErrorClassTerminalPolicy, got %s (%v)", workflow.ClassifyError(err), err)
	}
	var wfErr *workflow.WorkflowError
	if !errors.As(err, &wfErr) || wfErr.Code != wantCode {
		t.Fatalf("expected WorkflowError code %q, got %v", wantCode, err)
	}
}

func assertHasRequiredFlags(t *testing.T, args, flags []string) {
	t.Helper()
	for _, flag := range flags {
		if !slices.Contains(args, flag) {
			t.Fatalf("missing flag %q in %v", flag, args)
		}
	}
}

func assertFlagPair(t *testing.T, args []string, key, wantVal string) {
	t.Helper()
	if got := flagValueAfter(args, key); got != wantVal {
		t.Fatalf("flag %s = %q, want %q (args=%v)", key, got, wantVal, args)
	}
}

func assertContainsFlag(t *testing.T, args []string, key, val string) {
	t.Helper()
	for i := 0; i < len(args)-1; i++ {
		if args[i] == key && args[i+1] == val {
			return
		}
	}
	t.Fatalf("missing flag pair %s %s in %v", key, val, args)
}

func assertContainsMount(t *testing.T, args []string, mountVal string) {
	t.Helper()
	assertContainsFlag(t, args, "--mount", mountVal)
}

func assertContainsEnv(t *testing.T, args []string, kv string) {
	t.Helper()
	assertContainsFlag(t, args, "-e", kv)
}

func assertNoEnvPrefix(t *testing.T, args []string, prefix string) {
	t.Helper()
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], prefix) {
			t.Fatalf("unexpected env %q matching %q in %v", args[i+1], prefix, args)
		}
	}
}

func collectTmpfsArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--tmpfs" {
			out = append(out, args[i+1])
		}
	}
	return out
}

func assertTmpfsPermissions(t *testing.T, args []string, customGoCache bool) {
	t.Helper()
	var sawTmp, sawHome, sawGoCache bool
	for _, v := range collectTmpfsArgs(args) {
		switch {
		case strings.HasPrefix(v, DefaultTmpMountPath+":"):
			sawTmp = true
			if strings.Contains(v, "noexec") {
				t.Fatalf("/tmp tmpfs must omit noexec, got %q", v)
			}
		case strings.HasPrefix(v, DefaultHomeMountPath+":"):
			sawHome = true
			if !strings.Contains(v, "noexec") {
				t.Fatalf("HOME tmpfs must set noexec, got %q", v)
			}
		case strings.HasPrefix(v, DefaultGoCacheMountPath+":"):
			sawGoCache = true
			if !strings.Contains(v, "noexec") {
				t.Fatalf("GOCACHE tmpfs must set noexec, got %q", v)
			}
		}
	}
	if !sawTmp || !sawHome || customGoCache == sawGoCache {
		t.Fatalf("unexpected tmpfs flags (sawTmp=%v sawHome=%v sawGoCache=%v customGoCache=%v) in %v", sawTmp, sawHome, sawGoCache, customGoCache, args)
	}
}

func TestDockerRunner_ReadServerAuth(t *testing.T) {
	t.Parallel()

	t.Run("flat env array and equals in value", func(t *testing.T) {
		t.Parallel()
		testAuthVal := "pw-abc" + "=def=="
		envJSON, _ := json.Marshal([]string{"FOO=bar", "OPENCODE_SERVER_PASSWORD=" + testAuthVal})
		fake := &splitFakeDockerRunner{
			runHandler: func(_ context.Context, name string, args []string) ([]byte, error) {
				want := []string{"inspect", "--format", "{{json .Config.Env}}", "factory-oc-run-1"}
				if name != "docker" || !slices.Equal(args, want) {
					t.Fatalf("unexpected docker call: %s %v", name, args)
				}
				return envJSON, nil
			},
		}
		dr := mustNewTestDockerRunner(t, fake, DockerRunnerConfig{DefaultUser: "1000:1000"})
		got, err := dr.ReadServerAuth(t.Context(), "factory-oc-run-1")
		if err != nil || got != testAuthVal {
			t.Fatalf("ReadServerAuth = (%q, %v), want %q", got, err, testAuthVal)
		}
	})

	t.Run("nested env array", func(t *testing.T) {
		t.Parallel()
		envJSON, _ := json.Marshal([][]string{{"OPENCODE_SERVER_PASSWORD=nested-pw"}})
		fake := &splitFakeDockerRunner{
			runHandler: func(_ context.Context, _ string, _ []string) ([]byte, error) { return envJSON, nil },
		}
		dr := mustNewTestDockerRunner(t, fake, DockerRunnerConfig{DefaultUser: "1000:1000"})
		got, err := dr.ReadServerAuth(t.Context(), "cid-1")
		if err != nil || got != "nested-pw" {
			t.Fatalf("ReadServerAuth = (%q, %v), want nested-pw", got, err)
		}
	})

	t.Run("fail closed cases without leaking raw env", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			ref  string
			out  []byte
			err  error
		}{
			{name: "invalid ref", ref: "--inject"},
			{name: "inspect err", ref: "cid-1", err: errors.New("no such container")},
			{name: "empty output", ref: "cid-1", out: nil},
			{name: "null output", ref: "cid-1", out: []byte("null")},
			{name: "bad json", ref: "cid-1", out: []byte(`{"OTHER_SECRET":"should-not-leak"}`)},
			{name: "missing key", ref: "cid-1", out: []byte(`["OTHER_SECRET=should-not-leak"]`)},
			{name: "empty value", ref: "cid-1", out: []byte(`["OPENCODE_SERVER_PASSWORD=  "]`)},
		}
		for _, tc := range cases {
			fake := &splitFakeDockerRunner{
				runHandler: func(_ context.Context, _ string, _ []string) ([]byte, error) {
					return tc.out, tc.err
				},
			}
			dr := mustNewTestDockerRunner(t, fake, DockerRunnerConfig{DefaultUser: "1000:1000"})
			if got, err := dr.ReadServerAuth(t.Context(), tc.ref); err == nil {
				t.Fatalf("%s: expected error, got %q", tc.name, got)
			} else if strings.Contains(err.Error(), "should-not-leak") {
				t.Fatalf("%s: error leaked raw env value: %v", tc.name, err)
			}
		}
	})
}
