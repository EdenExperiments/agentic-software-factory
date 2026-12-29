package agentruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultCPULimit           = "2.0"
	defaultMemoryLimit        = "4g"
	defaultPIDsLimit          = 256
	defaultTmpfsSize          = "512m"
	defaultHomeTmpfsSize      = "128m"
	defaultGoCacheTmpfsSize   = "512m"
	defaultStopGraceSeconds   = 10
	defaultOneShotTimeout     = 5 * time.Minute
	defaultHealthTimeout      = 30 * time.Second
	defaultHealthPollInterval = 200 * time.Millisecond
	defaultHealthReqTimeout   = 2 * time.Second
	defaultCleanupTimeout     = 15 * time.Second
	maxHealthResponseBytes    = 64 << 10

	labelFactoryManaged      = "factory.managed"
	labelFactoryRunID        = "factory.run_id"
	labelFactoryRunScope     = "factory.run_scope"
	labelFactorySessionScope = "factory.session_scope"
	labelFactoryLane         = "factory.lane"
)

var (
	userPairRegex    = regexp.MustCompile(`^[1-9][0-9]*:[1-9][0-9]*$`)
	sizeFlagRegex    = regexp.MustCompile(`^[1-9][0-9]*[kmgKMG]?[bB]?$`)
	cpuLimitRegex    = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	sha256PinMarker  = "@sha256:"
	forbiddenEnvKeys = map[string]struct{}{
		"ANTHROPIC_API_KEY":        {},
		"OPENAI_API_KEY":           {},
		"GEMINI_API_KEY":           {},
		"GOOGLE_API_KEY":           {},
		"GITHUB_TOKEN":             {},
		"GH_TOKEN":                 {},
		"FACTORY_GIT_TOKEN":        {},
		"AWS_SECRET_ACCESS_KEY":    {},
		"AWS_SESSION_TOKEN":        {},
		"FACTORY_RUN_TOKEN":        {},
		"FACTORY_LLM_PROXY_URL":    {},
		"FACTORY_REG_PROXY_URL":    {},
		"OPENCODE_SERVER_PASSWORD": {},
		"ANTHROPIC_BASE_URL":       {},
		"OPENAI_BASE_URL":          {},
		"GOOGLE_GEMINI_BASE_URL":   {},
	}
)

// DockerRunnerConfig configures hardened container execution and bridge wiring.
type DockerRunnerConfig struct {
	TransportMode               config.LLMProxyTransportMode
	HostGatewayHost             string
	Bridges                     BridgeConfig
	WriterLLMProxyURL           string
	UntrustedLLMProxyURL        string
	WriterRuntime               string
	PathARuntime                string
	RequireIsolatedPathARuntime bool
	AllowedImagePrefixes        []string
	DefaultUser                 string
	DefaultCPULimit             string
	DefaultMemoryLimit          string
	DefaultPIDsLimit            int
	DefaultTmpfsSize            string
	DefaultHomeTmpfsSize        string
	DefaultGoCacheTmpfsSize     string
	DefaultStorageOptSize       string
	StopGraceSeconds            int
	ReconcileBridgesOnLaunch    bool
	HTTPClient                  *http.Client
	Warnf                       func(format string, args ...any)
	TempRootDir                 string
	Now                         func() time.Time
}

// DockerRunner manages hardened ephemeral Docker sandboxes on native dockerd
// with isolated --internal bridges, capability-gated storage options, and
// OpenCode HTTP health probing.
type DockerRunner struct {
	runner     CommandRunner
	reconciler *BridgeReconciler
	cfg        DockerRunnerConfig
	httpClient *http.Client

	mu             sync.Mutex
	hostChecked    bool
	cachedHostInfo DockerHostInfo
	tempPaths      map[string][]string
}

// NewDockerRunner constructs a hardened DockerRunner backed by runner and cfg.
func NewDockerRunner(runner CommandRunner, cfg DockerRunnerConfig) (*DockerRunner, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	cfg = normalizeDockerRunnerConfig(cfg)
	if !cfg.TransportMode.IsValid() {
		return nil, fmt.Errorf("docker runner: unsupported transport_mode %q", cfg.TransportMode)
	}
	if cfg.TransportMode == config.LLMProxyTransportContainerizedHostGateway {
		if err := config.ValidateHostGatewayHost(cfg.HostGatewayHost); err != nil {
			return nil, fmt.Errorf("docker runner: invalid host_gateway_host: %w", err)
		}
	}
	reconciler, err := NewBridgeReconciler(runner, cfg.Bridges)
	if err != nil {
		return nil, err
	}
	cfg.Bridges = reconciler.Config()

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHealthReqTimeout}
	}
	return &DockerRunner{
		runner:     runner,
		reconciler: reconciler,
		cfg:        cfg,
		httpClient: client,
		tempPaths:  make(map[string][]string),
	}, nil
}

func normalizeDockerRunnerConfig(cfg DockerRunnerConfig) DockerRunnerConfig {
	if cfg.TransportMode == "" {
		cfg.TransportMode = cfg.Bridges.TransportMode
	}
	if cfg.TransportMode == "" {
		cfg.TransportMode = config.LLMProxyTransportNativeBridge
	}
	cfg.Bridges = mergeDefaultBridgeConfig(cfg.Bridges)
	cfg.Bridges.TransportMode = cfg.TransportMode
	applyDefaultRunnerNetwork(&cfg)
	applyDefaultRunnerLimits(&cfg)
	if cfg.StopGraceSeconds <= 0 {
		cfg.StopGraceSeconds = defaultStopGraceSeconds
	}
	if !hasText(cfg.TempRootDir) {
		cfg.TempRootDir = os.TempDir()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

func applyDefaultRunnerNetwork(cfg *DockerRunnerConfig) {
	if cfg.TransportMode == config.LLMProxyTransportContainerizedHostGateway {
		if !hasText(cfg.HostGatewayHost) {
			cfg.HostGatewayHost = "host.docker.internal"
		}
		if !hasText(cfg.WriterLLMProxyURL) {
			cfg.WriterLLMProxyURL = "http://" + net.JoinHostPort(strings.TrimSpace(cfg.HostGatewayHost), "18080")
		}
		if !hasText(cfg.UntrustedLLMProxyURL) {
			cfg.UntrustedLLMProxyURL = "http://" + net.JoinHostPort(strings.TrimSpace(cfg.HostGatewayHost), "18082")
		}
	}
	if !hasText(cfg.WriterLLMProxyURL) {
		cfg.WriterLLMProxyURL = "http://" + net.JoinHostPort(cfg.Bridges.Writer.Gateway, "18080")
	}
	if !hasText(cfg.UntrustedLLMProxyURL) {
		cfg.UntrustedLLMProxyURL = "http://" + net.JoinHostPort(cfg.Bridges.Untrusted.Gateway, "18080")
	}
	if !hasText(cfg.WriterRuntime) {
		cfg.WriterRuntime = "docker"
	}
	if !hasText(cfg.PathARuntime) {
		cfg.PathARuntime = "runsc"
	}
	if !hasText(cfg.DefaultUser) {
		cfg.DefaultUser = resolveDefaultNonRootUser()
	}
}

func applyDefaultRunnerLimits(cfg *DockerRunnerConfig) {
	if !hasText(cfg.DefaultCPULimit) {
		cfg.DefaultCPULimit = defaultCPULimit
	}
	if !hasText(cfg.DefaultMemoryLimit) {
		cfg.DefaultMemoryLimit = defaultMemoryLimit
	}
	if cfg.DefaultPIDsLimit <= 0 {
		cfg.DefaultPIDsLimit = defaultPIDsLimit
	}
	if !hasText(cfg.DefaultTmpfsSize) {
		cfg.DefaultTmpfsSize = defaultTmpfsSize
	}
	if !hasText(cfg.DefaultHomeTmpfsSize) {
		cfg.DefaultHomeTmpfsSize = defaultHomeTmpfsSize
	}
	if !hasText(cfg.DefaultGoCacheTmpfsSize) {
		cfg.DefaultGoCacheTmpfsSize = defaultGoCacheTmpfsSize
	}
}

func resolveDefaultNonRootUser() string {
	uid := os.Getuid()
	gid := os.Getgid()
	if uid > 0 && gid > 0 {
		return fmt.Sprintf("%d:%d", uid, gid)
	}
	return "1000:1000"
}

// InspectHostCapabilities queries and caches native dockerd capabilities,
// failing closed against Docker Desktop or non-Linux VM sockets.
func (d *DockerRunner) InspectHostCapabilities(ctx context.Context) (DockerHostInfo, error) {
	d.mu.Lock()
	if d.hostChecked {
		info := d.cachedHostInfo
		d.mu.Unlock()
		return info, nil
	}
	d.mu.Unlock()

	info, err := d.reconciler.InspectHost(ctx)
	if err != nil {
		return DockerHostInfo{}, err
	}
	d.mu.Lock()
	d.cachedHostInfo = info
	d.hostChecked = true
	d.mu.Unlock()
	return info, nil
}

// ReconcileBridges verifies native dockerd and reconciles both --internal bridges.
func (d *DockerRunner) ReconcileBridges(ctx context.Context) (BridgeReconcileResult, error) {
	res, err := d.reconciler.Reconcile(ctx)
	if err != nil {
		return BridgeReconcileResult{}, err
	}
	d.mu.Lock()
	d.cachedHostInfo = res.Host
	d.hostChecked = true
	d.mu.Unlock()
	return res, nil
}

// ValidateImage enforces @sha256:<64-hex> digest pinning and optional prefix allowlists.
func (d *DockerRunner) ValidateImage(image string) error {
	trimmed := strings.TrimSpace(image)
	if !hasText(trimmed) || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_image_invalid",
			fmt.Sprintf("invalid container image reference %q", image),
			ErrUnpinnedImage,
		)
	}
	if !isDigestPinnedSHA256(trimmed) {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_image_not_digest_pinned",
			fmt.Sprintf("image %q must use @sha256:<64-hex> digest pinning", image),
			ErrUnpinnedImage,
		)
	}
	if len(d.cfg.AllowedImagePrefixes) > 0 && !matchesAnyPrefix(trimmed, d.cfg.AllowedImagePrefixes) {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_image_prefix_disallowed",
			fmt.Sprintf("image %q is not in allowed_image_prefixes", trimmed),
			ErrUnpinnedImage,
		)
	}
	return nil
}

func isDigestPinnedSHA256(image string) bool {
	idx := strings.LastIndex(image, sha256PinMarker)
	if idx <= 0 {
		return false
	}
	hexVal := image[idx+len(sha256PinMarker):]
	if len(hexVal) != 64 {
		return false
	}
	for i := 0; i < len(hexVal); i++ {
		c := hexVal[i]
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}
	return true
}

// RegisterTempPaths associates temporary host paths with containerRef so
// StopAndRemove deletes them alongside container cleanup.
func (d *DockerRunner) RegisterTempPaths(containerRef string, paths ...string) {
	key := strings.TrimSpace(containerRef)
	if key == "" || len(paths) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tempPaths[key] = append(d.tempPaths[key], paths...)
}

// LaunchOpenCodeServe starts a long-lived hardened container running `opencode serve`
// on the isolated --internal bridge for opts.Container.Scope and polls /global/health
// until healthy or HealthTimeout expires (cleaning up the container on failure).
func (d *DockerRunner) LaunchOpenCodeServe(ctx context.Context, opts OpenCodeServeOptions) (OpenCodeServeHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := d.normalizeOpenCodeServeOptions(opts)
	if err != nil {
		return OpenCodeServeHandle{}, err
	}

	hostInfo, err := d.prepareRuntimeHost(ctx)
	if err != nil {
		return OpenCodeServeHandle{}, err
	}

	args, warnings, err := d.buildOpenCodeServeArgs(norm, hostInfo)
	if err != nil {
		return OpenCodeServeHandle{}, err
	}
	d.emitWarnings(warnings)

	containerName := norm.Container.ContainerName
	d.RegisterTempPaths(containerName, norm.TempPaths...)

	out, err := d.runner.Run(ctx, "docker", args...)
	if err != nil {
		_ = d.cleanupTempPaths(containerName, norm.TempPaths)
		return OpenCodeServeHandle{}, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_launch_failed",
			"failed to start opencode serve container: "+redactCredentials(err.Error(), norm.Container.ProxyAuthCred, norm.ServerAuth),
			nil,
		)
	}

	containerID := parseContainerIDOutput(out, containerName)
	if containerID != containerName {
		d.RegisterTempPaths(containerID, norm.TempPaths...)
	}
	return d.awaitOpenCodeHealth(ctx, norm, containerID, containerName, warnings)
}

func (d *DockerRunner) awaitOpenCodeHealth(
	ctx context.Context,
	norm OpenCodeServeOptions,
	containerID, containerName string,
	warnings []string,
) (OpenCodeServeHandle, error) {
	bridgeSpec, err := d.cfg.Bridges.SpecForScope(norm.Container.Scope)
	if err != nil {
		d.cleanupFailedLaunch(ctx, containerID, containerName)
		return OpenCodeServeHandle{}, err
	}

	bridgeIP, err := d.InspectContainerBridgeIP(ctx, containerID, bridgeSpec.Name)
	if err != nil {
		d.cleanupFailedLaunch(ctx, containerID, containerName)
		return OpenCodeServeHandle{}, err
	}

	health, err := d.ProbeHealth(
		ctx,
		bridgeIP,
		norm.Port,
		norm.HealthPath,
		norm.ServerAuth,
		norm.HealthTimeout,
		norm.HealthPollInterval,
		norm.HealthRequestTimeout,
	)
	if err != nil {
		d.cleanupFailedLaunch(ctx, containerID, containerName)
		return OpenCodeServeHandle{}, err
	}

	endpoint := (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(bridgeIP, strconv.Itoa(norm.Port)),
	}).String()

	return OpenCodeServeHandle{
		RunID:         norm.Container.RunID,
		ContainerID:   containerID,
		ContainerName: containerName,
		BridgeNetwork: bridgeSpec.Name,
		BridgeIP:      bridgeIP,
		Port:          norm.Port,
		Endpoint:      endpoint,
		ServerAuth:    norm.ServerAuth,
		Health:        health,
		Warnings:      warnings,
		StartedAt:     d.cfg.Now().UTC(),
	}, nil
}

func (d *DockerRunner) cleanupFailedLaunch(ctx context.Context, containerID, containerName string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCleanupTimeout)
	defer cancel()
	_ = d.StopAndRemove(cleanCtx, containerID)
	if containerName != "" && containerName != containerID {
		_ = d.cleanupTempPaths(containerName, nil)
	}
}

func (d *DockerRunner) normalizeOpenCodeServeOptions(opts OpenCodeServeOptions) (OpenCodeServeOptions, error) {
	if err := normalizeOpenCodeNetAndAddr(&opts); err != nil {
		return OpenCodeServeOptions{}, err
	}
	if err := normalizeOpenCodeHealthAndAuth(&opts); err != nil {
		return OpenCodeServeOptions{}, err
	}
	opts.Container.Detached = true
	opts.Container.AutoRemove = false
	return opts, nil
}

func normalizeOpenCodeNetAndAddr(opts *OpenCodeServeOptions) error {
	if err := opts.Container.Scope.Validate(); err != nil {
		return err
	}
	if opts.Container.NetworkNone {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"opencode_serve_requires_bridge",
			"opencode serve requires an isolated --internal bridge and cannot run with --network=none",
			nil,
		)
	}
	if opts.Port <= 0 {
		opts.Port = DefaultOpenCodeServePort
	}
	if opts.Port > 65535 {
		return fmt.Errorf("invalid opencode serve port %d", opts.Port)
	}
	if !hasText(opts.BindAddr) {
		opts.BindAddr = DefaultOpenCodeBindAddr
	}
	if _, err := netip.ParseAddr(strings.TrimSpace(opts.BindAddr)); err != nil {
		return fmt.Errorf("invalid opencode bind addr %q: %w", opts.BindAddr, err)
	}
	return nil
}

func normalizeOpenCodeHealthAndAuth(opts *OpenCodeServeOptions) error {
	if !hasText(opts.HealthPath) {
		opts.HealthPath = DefaultOpenCodeHealthPath
	}
	if !strings.HasPrefix(opts.HealthPath, "/") {
		opts.HealthPath = "/" + opts.HealthPath
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = defaultHealthTimeout
	}
	if opts.HealthPollInterval <= 0 {
		opts.HealthPollInterval = defaultHealthPollInterval
	}
	if opts.HealthRequestTimeout <= 0 {
		opts.HealthRequestTimeout = defaultHealthReqTimeout
	}
	if !hasText(opts.ServerAuth) {
		authVal, err := generateRandomHex(24)
		if err != nil {
			return fmt.Errorf("generate opencode server auth: %w", err)
		}
		opts.ServerAuth = authVal
	}
	if !hasText(opts.Container.ContainerName) {
		name, err := opts.Container.RunID.ContainerName("factory-oc")
		if err != nil {
			return err
		}
		opts.Container.ContainerName = name
	}
	return nil
}

func (d *DockerRunner) buildOpenCodeServeArgs(opts OpenCodeServeOptions, hostInfo DockerHostInfo) ([]string, []string, error) {
	spec := opts.Container
	if len(spec.Command) == 0 {
		cmd := []string{
			"opencode", "serve",
			"--hostname", strings.TrimSpace(opts.BindAddr),
			"--port", strconv.Itoa(opts.Port),
		}
		cmd = append(cmd, opts.ExtraArgs...)
		if opts.WrapWithExitWrapper {
			cmd = ExitWrapperScriptSpec(DefaultWorkspaceMountPath, DefaultOutputMountPath, "").WrapCommand(cmd)
		}
		spec.Command = cmd
	}
	envCopy := cloneStringMap(spec.Env)
	if envCopy == nil {
		envCopy = make(map[string]string)
	}
	// OpenCode serve credentials are injected separately as reserved server auth.
	return d.buildRunArgsWithServerAuth(spec, hostInfo, opts.ServerAuth, envCopy)
}

// InspectContainerBridgeIP inspects containerRef and returns its IP on networkName.
func (d *DockerRunner) InspectContainerBridgeIP(ctx context.Context, containerRef, networkName string) (string, error) {
	if err := validateContainerRef(containerRef); err != nil {
		return "", err
	}
	out, err := d.runner.Run(ctx, "docker", "inspect", "--format", "{{json .}}", containerRef)
	if err != nil {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_inspect_failed",
			fmt.Sprintf("failed to inspect container %s bridge IP", containerRef),
			err,
		)
	}
	ip, parseErr := extractContainerNetworkIP(out, networkName)
	if parseErr != nil {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_bridge_ip_missing",
			fmt.Sprintf("container %s missing IP on bridge %s", containerRef, networkName),
			parseErr,
		)
	}
	return ip, nil
}

type containerInspectNet struct {
	ID              string `json:"Id"`
	Name            string `json:"Name"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func extractContainerNetworkIP(raw []byte, networkName string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", errors.New("empty docker inspect output")
	}
	var item containerInspectNet
	if trimmed[0] == '[' {
		var list []containerInspectNet
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "", errors.New("empty docker inspect array")
		}
		item = list[0]
	} else if err := json.Unmarshal(trimmed, &item); err != nil {
		return "", err
	}

	netCfg, ok := item.NetworkSettings.Networks[networkName]
	if !ok {
		return "", fmt.Errorf("network %q not attached to container", networkName)
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(netCfg.IPAddress))
	if err != nil || addr.IsUnspecified() {
		return "", fmt.Errorf("invalid container IP %q on network %q", netCfg.IPAddress, networkName)
	}
	return addr.String(), nil
}

const openCodeServerPasswordEnv = "OPENCODE_SERVER_PASSWORD"

// ReadServerAuth inspects containerRef's environment on the host Docker daemon
// to recover OPENCODE_SERVER_PASSWORD during crash-recovery Reattach without
// persisting plaintext credentials in Postgres run_steps or logs.
// It satisfies opencode.ServerAuthReader.
func (d *DockerRunner) ReadServerAuth(ctx context.Context, containerRef string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateContainerRef(containerRef); err != nil {
		return "", err
	}
	ref := strings.TrimSpace(containerRef)
	out, err := d.runner.Run(ctx, "docker", "inspect", "--format", "{{json .Config.Env}}", ref)
	if err != nil {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_inspect_env_failed",
			fmt.Sprintf("failed to inspect container %s environment for opencode server auth", ref),
			err,
		)
	}
	envList, err := parseDockerInspectEnvJSON(out)
	if err != nil {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_inspect_env_invalid",
			fmt.Sprintf("failed to parse container %s environment", ref),
			err,
		)
	}
	val, found := lookupEnvEntry(envList, openCodeServerPasswordEnv)
	if !found || strings.TrimSpace(val) == "" {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"opencode_server_auth_missing",
			fmt.Sprintf("container %s environment is missing %s", ref, openCodeServerPasswordEnv),
			nil,
		)
	}
	return val, nil
}

func parseDockerInspectEnvJSON(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("empty container env output")
	}
	var envList []string
	if err := json.Unmarshal(trimmed, &envList); err == nil {
		return envList, nil
	}
	var nested [][]string
	if err := json.Unmarshal(trimmed, &nested); err == nil && len(nested) > 0 {
		return nested[0], nil
	}
	return nil, errors.New("unexpected container env JSON shape")
}

func lookupEnvEntry(entries []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range entries {
		if strings.HasPrefix(entry, prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}

// ProbeHealth polls GET http://<bridgeIP>:<port><healthPath> with explicit HTTP
// request timeouts until OpenCode reports healthy or timeout/ctx expires.
func (d *DockerRunner) ProbeHealth(
	ctx context.Context,
	bridgeIP string,
	port int,
	healthPath string,
	serverAuth string,
	timeout, interval, reqTimeout time.Duration,
) (HealthCheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(bridgeIP))
	if err != nil || addr.IsUnspecified() {
		return HealthCheckResult{}, fmt.Errorf("invalid bridge IP %q", bridgeIP)
	}
	if port < 1 || port > 65535 {
		return HealthCheckResult{}, fmt.Errorf("invalid port %d", port)
	}
	if !hasText(healthPath) {
		healthPath = DefaultOpenCodeHealthPath
	}
	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}
	if timeout <= 0 {
		timeout = defaultHealthTimeout
	}
	if interval <= 0 {
		interval = defaultHealthPollInterval
	}
	if reqTimeout <= 0 {
		reqTimeout = defaultHealthReqTimeout
	}

	targetURL := (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(addr.String(), strconv.Itoa(port)),
		Path:   healthPath,
	}).String()

	return d.pollHealthLoop(ctx, targetURL, serverAuth, timeout, interval, reqTimeout)
}

func (d *DockerRunner) pollHealthLoop(
	ctx context.Context,
	targetURL, serverAuth string,
	timeout, interval, reqTimeout time.Duration,
) (HealthCheckResult, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := d.cfg.Now()
	attempts := 0
	var lastStatus int
	var lastErr error

	for {
		attempts++
		ok, statusCode, body, err := d.probeHealthOnce(probeCtx, targetURL, serverAuth, reqTimeout)
		if statusCode > 0 {
			lastStatus = statusCode
		}
		if ok {
			return HealthCheckResult{
				Healthy:    true,
				Endpoint:   targetURL,
				StatusCode: statusCode,
				Body:       body,
				Attempts:   attempts,
				Latency:    d.cfg.Now().Sub(start),
			}, nil
		}
		lastErr = err

		if probeCtx.Err() != nil {
			break
		}
		timer := time.NewTimer(interval)
		select {
		case <-probeCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if probeCtx.Err() != nil {
			break
		}
	}

	cause := lastErr
	if probeCtx.Err() != nil && cause == nil {
		cause = probeCtx.Err()
	}
	return HealthCheckResult{
			Healthy:    false,
			Endpoint:   targetURL,
			StatusCode: lastStatus,
			Attempts:   attempts,
			Latency:    d.cfg.Now().Sub(start),
		}, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"opencode_health_timeout",
			fmt.Sprintf("opencode health probe %s failed after %d attempt(s)", targetURL, attempts),
			cause,
		)
}

func (d *DockerRunner) probeHealthOnce(
	ctx context.Context,
	targetURL, serverAuth string,
	reqTimeout time.Duration,
) (bool, int, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return false, 0, "", err
	}
	if hasText(serverAuth) {
		encoded := base64.StdEncoding.EncodeToString([]byte("opencode:" + serverAuth))
		req.Header.Set("Authorization", "Basic "+encoded)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return false, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHealthResponseBytes))
	bodyText := strings.TrimSpace(string(bodyBytes))
	if readErr != nil {
		return false, resp.StatusCode, bodyText, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return false, resp.StatusCode, bodyText, fmt.Errorf("unexpected health status %d", resp.StatusCode)
	}
	if !isHealthBodyOK(bodyBytes) {
		return false, resp.StatusCode, bodyText, errors.New("health payload reported healthy=false")
	}
	return true, resp.StatusCode, bodyText, nil
}

func isHealthBodyOK(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true
	}
	var payload struct {
		Healthy *bool `json:"healthy"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return true
	}
	if payload.Healthy != nil && !*payload.Healthy {
		return false
	}
	return true
}

// RunOneShot executes a bounded command inside a hardened ephemeral container
// (e.g. `factory-check` or `--network=none` Tier-0 checks), capturing stdout/stderr
// and cleaning up container and temporary resources on timeout or cancellation.
func (d *DockerRunner) RunOneShot(ctx context.Context, spec OneShotExecSpec) (OneShotExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(spec.Command) == 0 {
		return OneShotExecResult{}, errors.New("one-shot command must not be empty")
	}
	hostInfo, err := d.prepareRuntimeHost(ctx)
	if err != nil {
		return OneShotExecResult{}, err
	}

	launchSpec, timeout := oneShotToLaunchSpec(spec)
	args, warnings, err := d.BuildRunArgs(launchSpec, hostInfo)
	if err != nil {
		return OneShotExecResult{}, err
	}
	d.emitWarnings(warnings)

	containerName := launchSpec.ContainerName
	d.RegisterTempPaths(containerName, spec.TempPaths...)
	defer func() { _ = d.cleanupTempPaths(containerName, spec.TempPaths) }()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := d.cfg.Now()
	stdout, stderr, exitCode, runErr := d.runCommandSplit(runCtx, "docker", args...)
	elapsed := d.cfg.Now().Sub(start)

	res := OneShotExecResult{
		RunID:         spec.RunID,
		ContainerName: containerName,
		ExitCode:      exitCode,
		Stdout:        redactCredentials(string(stdout), spec.ProxyAuthCred),
		Stderr:        redactCredentials(string(stderr), spec.ProxyAuthCred),
		Duration:      elapsed,
		Warnings:      warnings,
	}

	if runCtx.Err() != nil {
		res.TimedOut = true
		d.cleanupFailedLaunch(ctx, containerName, containerName)
		return res, runCtx.Err()
	}
	if runErr != nil && exitCode <= 0 {
		return res, fmt.Errorf("run one-shot container %s: %s", containerName, redactCredentials(runErr.Error(), spec.ProxyAuthCred))
	}
	return res, nil
}

func oneShotToLaunchSpec(spec OneShotExecSpec) (ContainerLaunchSpec, time.Duration) {
	containerName := strings.TrimSpace(spec.ContainerName)
	if containerName == "" {
		if name, err := spec.RunID.ContainerName("factory-exec"); err == nil {
			containerName = name
		}
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = defaultOneShotTimeout
	}
	return ContainerLaunchSpec{
		RunID:             spec.RunID,
		ContainerName:     containerName,
		Scope:             spec.Scope,
		Lane:              spec.Lane,
		Image:             spec.Image,
		Runtime:           spec.Runtime,
		User:              spec.User,
		WorkspaceDir:      spec.WorkspaceDir,
		WorkspaceReadOnly: spec.WorkspaceReadOnly,
		OutputDir:         spec.OutputDir,
		SessionVolume:     spec.SessionVolume,
		CacheMounts:       spec.CacheMounts,
		ExtraMounts:       spec.ExtraMounts,
		NetworkNone:       spec.NetworkNone,
		LLMProxyURL:       spec.LLMProxyURL,
		ProxyAuthCred:     spec.ProxyAuthCred,
		RegProxyURL:       spec.RegProxyURL,
		CPULimit:          spec.CPULimit,
		MemoryLimit:       spec.MemoryLimit,
		PIDsLimit:         spec.PIDsLimit,
		TmpfsSize:         spec.TmpfsSize,
		HomeTmpfsSize:     spec.HomeTmpfsSize,
		GoCacheTmpfsSize:  spec.GoCacheTmpfsSize,
		StorageOptSize:    spec.StorageOptSize,
		WorkDir:           spec.WorkDir,
		Command:           spec.Command,
		Env:               spec.Env,
		Labels:            spec.Labels,
		Detached:          false,
		AutoRemove:        true,
	}, timeout
}

type exitCoder interface {
	ExitCode() int
}

type stderrProvider interface {
	StderrBytes() []byte
}

func (d *DockerRunner) runCommandSplit(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	if split, ok := d.runner.(SplitOutputRunner); ok {
		return split.RunSplit(ctx, name, args...)
	}
	out, err := d.runner.Run(ctx, name, args...)
	if err == nil {
		return out, nil, 0, nil
	}
	var stderr []byte
	var sp stderrProvider
	if errors.As(err, &sp) {
		stderr = sp.StderrBytes()
	} else {
		stderr = []byte(err.Error())
	}
	var ec exitCoder
	if errors.As(err, &ec) {
		return out, stderr, ec.ExitCode(), nil
	}
	return out, stderr, -1, err
}

// StopAndRemove gracefully stops containerRef, force-removes it with anonymous
// volumes, and deletes any tracked ephemeral temporary paths.
func (d *DockerRunner) StopAndRemove(ctx context.Context, containerRef string) error {
	return d.StopAndRemoveWithTempPaths(ctx, containerRef, nil)
}

// StopAndRemoveWithTempPaths gracefully stops containerRef, force-removes it,
// and cleans up both tracked and explicit temporary host paths.
func (d *DockerRunner) StopAndRemoveWithTempPaths(ctx context.Context, containerRef string, extraTempPaths []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateContainerRef(containerRef); err != nil {
		return err
	}
	ref := strings.TrimSpace(containerRef)

	var errs []error
	grace := strconv.Itoa(d.cfg.StopGraceSeconds)
	if _, err := d.runner.Run(ctx, "docker", "stop", "--time", grace, ref); err != nil {
		if !isIgnorableStopError(err) {
			errs = append(errs, fmt.Errorf("docker stop %s: %w", ref, err))
		}
	}
	if _, err := d.runner.Run(ctx, "docker", "rm", "-f", "-v", ref); err != nil {
		if !isDockerNotFoundError(err) {
			errs = append(errs, fmt.Errorf("docker rm %s: %w", ref, err))
		}
	}
	if err := d.cleanupTempPaths(ref, extraTempPaths); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func isIgnorableStopError(err error) bool {
	if isDockerNotFoundError(err) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "is not running") || strings.Contains(lower, "already stopped")
}

func (d *DockerRunner) cleanupTempPaths(containerRef string, extra []string) error {
	d.mu.Lock()
	tracked := d.tempPaths[containerRef]
	delete(d.tempPaths, containerRef)
	d.mu.Unlock()

	all := make([]string, 0, len(tracked)+len(extra))
	all = append(all, tracked...)
	all = append(all, extra...)

	var errs []error
	for _, p := range all {
		if err := removeSafeTempPath(p, d.cfg.TempRootDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func removeSafeTempPath(rawPath, tempRoot string) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return nil
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return fmt.Errorf("resolve temp path %q: %w", rawPath, err)
	}
	absRoot, err := filepath.Abs(filepath.Clean(tempRoot))
	if err != nil {
		return fmt.Errorf("resolve temp root %q: %w", tempRoot, err)
	}
	if absPath == "/" || absPath == absRoot || !pathUnderMount(absPath, absRoot) {
		return fmt.Errorf("refusing to remove temp path %q outside temp root %q", absPath, absRoot)
	}
	return os.RemoveAll(absPath)
}

// ListManagedContainers lists all containers labeled factory.managed=true.
func (d *DockerRunner) ListManagedContainers(ctx context.Context) ([]ManagedContainerInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := d.runner.Run(
		ctx,
		"docker", "ps", "-a",
		"--filter", "label="+labelFactoryManaged+"=true",
		"--format", "{{json .}}",
	)
	if err != nil {
		return nil, fmt.Errorf("list managed containers: %w", err)
	}
	return parseManagedContainersOutput(out)
}

type dockerPSRecord struct {
	ID        string          `json:"ID"`
	Names     string          `json:"Names"`
	Image     string          `json:"Image"`
	State     string          `json:"State"`
	Status    string          `json:"Status"`
	CreatedAt string          `json:"CreatedAt"`
	Labels    json.RawMessage `json:"Labels"`
}

func parseManagedContainersOutput(raw []byte) ([]ManagedContainerInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var rows []dockerPSRecord
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, fmt.Errorf("decode docker ps array: %w", err)
		}
	} else {
		for _, line := range bytes.Split(trimmed, []byte{'\n'}) {
			lineTrimmed := bytes.TrimSpace(line)
			if len(lineTrimmed) == 0 {
				continue
			}
			var row dockerPSRecord
			if err := json.Unmarshal(lineTrimmed, &row); err != nil {
				return nil, fmt.Errorf("decode docker ps row: %w", err)
			}
			rows = append(rows, row)
		}
	}

	out := make([]ManagedContainerInfo, 0, len(rows))
	for _, r := range rows {
		labels := parseDockerLabels(r.Labels)
		if !strings.EqualFold(labels[labelFactoryManaged], "true") {
			continue
		}
		info := ManagedContainerInfo{
			ContainerID:   strings.TrimSpace(r.ID),
			ContainerName: strings.TrimPrefix(strings.TrimSpace(r.Names), "/"),
			RunID:         labels[labelFactoryRunID],
			SessionScope:  labels[labelFactorySessionScope],
			Lane:          config.Lane(labels[labelFactoryLane]),
			Image:         strings.TrimSpace(r.Image),
			State:         strings.TrimSpace(r.State),
			Status:        strings.TrimSpace(r.Status),
			CreatedAt:     parseDockerCreatedAt(r.CreatedAt),
			Labels:        labels,
		}
		if scope, err := ParseCanonicalRunScope(labels[labelFactoryRunScope]); err == nil {
			info.RunScope = scope
		}
		out = append(out, info)
	}
	return out, nil
}

func parseDockerLabels(raw json.RawMessage) map[string]string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		var m map[string]string
		if err := json.Unmarshal(trimmed, &m); err == nil {
			return m
		}
	}
	var csv string
	if err := json.Unmarshal(trimmed, &csv); err != nil || strings.TrimSpace(csv) == "" {
		return nil
	}
	out := make(map[string]string)
	for _, pair := range strings.Split(csv, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if ok && strings.TrimSpace(k) != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func parseDockerCreatedAt(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700 -0700",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func (d *DockerRunner) prepareRuntimeHost(ctx context.Context) (DockerHostInfo, error) {
	if d.cfg.ReconcileBridgesOnLaunch {
		res, err := d.ReconcileBridges(ctx)
		if err != nil {
			return DockerHostInfo{}, err
		}
		return res.Host, nil
	}
	return d.InspectHostCapabilities(ctx)
}

// BuildRunArgs validates spec and constructs deterministic hardened `docker run`
// arguments along with any capability warnings (e.g. --storage-opt omitted).
func (d *DockerRunner) BuildRunArgs(spec ContainerLaunchSpec, host DockerHostInfo) ([]string, []string, error) {
	return d.buildRunArgsWithServerAuth(spec, host, "", spec.Env)
}

func (d *DockerRunner) buildRunArgsWithServerAuth(
	spec ContainerLaunchSpec,
	host DockerHostInfo,
	serverAuth string,
	extraEnv map[string]string,
) ([]string, []string, error) {
	norm, err := d.validateAndNormalizeLaunchSpec(spec)
	if err != nil {
		return nil, nil, err
	}
	args := d.buildCoreHardeningArgs(norm)
	args, warnings, err := d.appendResourceAndStorageArgs(args, norm, host)
	if err != nil {
		return nil, nil, err
	}
	args, err = d.appendNetworkArgs(args, norm)
	if err != nil {
		return nil, nil, err
	}
	args = appendLabelArgs(args, norm)
	args, err = appendMountArgs(args, norm)
	if err != nil {
		return nil, nil, err
	}
	args, err = d.appendEnvArgs(args, norm, serverAuth, extraEnv)
	if err != nil {
		return nil, nil, err
	}
	args = append(args, norm.Image)
	args = append(args, norm.Command...)
	return args, warnings, nil
}

func (d *DockerRunner) validateAndNormalizeLaunchSpec(spec ContainerLaunchSpec) (ContainerLaunchSpec, error) {
	if err := spec.RunID.Validate(); err != nil {
		return ContainerLaunchSpec{}, err
	}
	if err := d.ValidateImage(spec.Image); err != nil {
		return ContainerLaunchSpec{}, err
	}
	if !spec.NetworkNone {
		if err := spec.Scope.Validate(); err != nil {
			return ContainerLaunchSpec{}, err
		}
	}
	if spec.Scope.IsUntrusted() && hasText(spec.RegProxyURL) {
		return ContainerLaunchSpec{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"regproxy_disallowed_untrusted",
			"reg_proxy_url is forbidden for untrusted Path A containers",
			nil,
		)
	}
	if spec.CacheMounts.GoModCacheWritable {
		return ContainerLaunchSpec{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"gomodcache_must_be_readonly",
			"GOMODCACHE mount must always be read-only (:ro)",
			nil,
		)
	}
	return d.applyLaunchDefaults(spec)
}

func (d *DockerRunner) applyLaunchDefaults(spec ContainerLaunchSpec) (ContainerLaunchSpec, error) {
	if !hasText(spec.ContainerName) {
		name, err := spec.RunID.ContainerName("factory")
		if err != nil {
			return ContainerLaunchSpec{}, err
		}
		spec.ContainerName = name
	} else if err := validateContainerRef(spec.ContainerName); err != nil {
		return ContainerLaunchSpec{}, err
	}
	if !hasText(spec.User) {
		spec.User = d.cfg.DefaultUser
	}
	if !userPairRegex.MatchString(strings.TrimSpace(spec.User)) {
		return ContainerLaunchSpec{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_nonroot_user_required",
			fmt.Sprintf("container user %q must be non-root <uid>:<gid> (uid>0, gid>0)", spec.User),
			nil,
		)
	}
	rt, err := d.resolveRuntime(spec)
	if err != nil {
		return ContainerLaunchSpec{}, err
	}
	spec.Runtime = rt
	if err := validateBindSourcePath(spec.WorkspaceDir); err != nil {
		return ContainerLaunchSpec{}, fmt.Errorf("workspace_dir: %w", err)
	}
	if !hasText(spec.WorkDir) {
		spec.WorkDir = DefaultWorkspaceMountPath
	}
	if err := validateContainerTargetPath(spec.WorkDir); err != nil {
		return ContainerLaunchSpec{}, err
	}
	if err := applyLaunchResourceDefaults(&spec, d.cfg); err != nil {
		return ContainerLaunchSpec{}, err
	}
	return spec, nil
}

func applyLaunchResourceDefaults(spec *ContainerLaunchSpec, cfg DockerRunnerConfig) error {
	if !hasText(spec.CPULimit) {
		spec.CPULimit = cfg.DefaultCPULimit
	}
	if !hasText(spec.MemoryLimit) {
		spec.MemoryLimit = cfg.DefaultMemoryLimit
	}
	if spec.PIDsLimit <= 0 {
		spec.PIDsLimit = cfg.DefaultPIDsLimit
	}
	if !hasText(spec.TmpfsSize) {
		spec.TmpfsSize = cfg.DefaultTmpfsSize
	}
	if !hasText(spec.HomeTmpfsSize) {
		spec.HomeTmpfsSize = cfg.DefaultHomeTmpfsSize
	}
	if !hasText(spec.GoCacheTmpfsSize) {
		spec.GoCacheTmpfsSize = cfg.DefaultGoCacheTmpfsSize
	}
	if !hasText(spec.StorageOptSize) {
		spec.StorageOptSize = cfg.DefaultStorageOptSize
	}
	return validateLaunchResourceValues(spec)
}

func validateLaunchResourceValues(spec *ContainerLaunchSpec) error {
	if hasText(spec.CPULimit) && !cpuLimitRegex.MatchString(strings.TrimSpace(spec.CPULimit)) {
		return fmt.Errorf("invalid cpu_limit %q", spec.CPULimit)
	}
	for _, item := range []struct {
		name string
		val  string
	}{
		{"memory_limit", spec.MemoryLimit},
		{"tmpfs_size", spec.TmpfsSize},
		{"home_tmpfs_size", spec.HomeTmpfsSize},
		{"gocache_tmpfs_size", spec.GoCacheTmpfsSize},
	} {
		if hasText(item.val) && !sizeFlagRegex.MatchString(strings.TrimSpace(item.val)) {
			return fmt.Errorf("invalid %s %q", item.name, item.val)
		}
	}
	return nil
}

func (d *DockerRunner) resolveRuntime(spec ContainerLaunchSpec) (string, error) {
	rt := strings.TrimSpace(spec.Runtime)
	if rt == "" {
		if spec.Scope.IsUntrusted() {
			rt = d.cfg.PathARuntime
		} else {
			rt = d.cfg.WriterRuntime
		}
	}
	switch rt {
	case "", "docker", "runc", "runsc", "rootless":
	default:
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_invalid_runtime",
			fmt.Sprintf("unsupported container runtime %q", rt),
			nil,
		)
	}
	if spec.Scope.IsUntrusted() && d.cfg.RequireIsolatedPathARuntime && rt != "runsc" && rt != "rootless" {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_path_a_runtime_unsafe",
			fmt.Sprintf("untrusted Path A scope requires runsc or rootless runtime, got %q", rt),
			nil,
		)
	}
	return rt, nil
}

func (d *DockerRunner) buildCoreHardeningArgs(spec ContainerLaunchSpec) []string {
	args := []string{"run", "--pull=never"}
	if spec.Detached {
		args = append(args, "-d")
	} else if spec.AutoRemove {
		args = append(args, "--rm")
	}
	args = append(args, "--name", spec.ContainerName)
	if spec.Runtime == "runsc" || spec.Runtime == "runc" {
		args = append(args, "--runtime="+spec.Runtime)
	}
	// /tmp explicitly omits noexec so compiled `go test` binaries inside /tmp can execute.
	args = append(args,
		"--user", strings.TrimSpace(spec.User),
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
		"--read-only",
		"--tmpfs", DefaultTmpMountPath+":rw,nosuid,nodev,size="+strings.TrimSpace(spec.TmpfsSize),
		"--tmpfs", DefaultHomeMountPath+":rw,nosuid,nodev,noexec,size="+strings.TrimSpace(spec.HomeTmpfsSize),
	)
	if !hasText(spec.CacheMounts.GoCacheDir) {
		args = append(args,
			"--tmpfs", DefaultGoCacheMountPath+":rw,nosuid,nodev,noexec,size="+strings.TrimSpace(spec.GoCacheTmpfsSize),
		)
	}
	return args
}

func (d *DockerRunner) appendResourceAndStorageArgs(args []string, spec ContainerLaunchSpec, host DockerHostInfo) ([]string, []string, error) {
	args = append(args, "--pids-limit", strconv.Itoa(spec.PIDsLimit))
	if hasText(spec.CPULimit) {
		args = append(args, "--cpus", strings.TrimSpace(spec.CPULimit))
	}
	if hasText(spec.MemoryLimit) {
		args = append(args, "--memory", strings.TrimSpace(spec.MemoryLimit))
	}
	var warnings []string
	storageSize := strings.TrimSpace(spec.StorageOptSize)
	if storageSize != "" {
		if !sizeFlagRegex.MatchString(storageSize) {
			return nil, nil, fmt.Errorf("invalid storage_opt size %q", spec.StorageOptSize)
		}
		if host.SupportsStorageQuota {
			args = append(args, "--storage-opt", "size="+storageSize)
		} else {
			reason := host.StorageQuotaReason
			if reason == "" {
				reason = "backing filesystem does not support storage-opt quota"
			}
			warnings = append(warnings, fmt.Sprintf("omitting --storage-opt size=%s: %s", storageSize, reason))
		}
	}
	return args, warnings, nil
}

func (d *DockerRunner) appendNetworkArgs(args []string, spec ContainerLaunchSpec) ([]string, error) {
	if spec.NetworkNone {
		return append(args, "--network", "none"), nil
	}
	bridgeSpec, err := d.cfg.Bridges.SpecForScope(spec.Scope)
	if err != nil {
		return nil, err
	}
	if d.cfg.TransportMode == config.LLMProxyTransportContainerizedHostGateway &&
		strings.EqualFold(strings.TrimSpace(d.cfg.HostGatewayHost), "host.docker.internal") {
		args = append(args, "--add-host", "host.docker.internal:host-gateway")
	}
	return append(args, "--network", bridgeSpec.Name), nil
}

func appendLabelArgs(args []string, spec ContainerLaunchSpec) []string {
	labels := make(map[string]string, len(spec.Labels)+5)
	for k, v := range spec.Labels {
		if hasText(k) && !strings.ContainsAny(k+v, "\r\n\x00") {
			labels[strings.TrimSpace(k)] = v
		}
	}
	labels[labelFactoryManaged] = "true"
	labels[labelFactoryRunID] = string(spec.RunID)
	if spec.Scope.IsValid() {
		labels[labelFactoryRunScope] = string(spec.Scope)
	}
	if hasText(string(spec.Lane)) {
		labels[labelFactoryLane] = string(spec.Lane)
	}
	if hasText(string(spec.SessionScope)) {
		labels[labelFactorySessionScope] = string(spec.SessionScope)
	}

	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

func appendMountArgs(args []string, spec ContainerLaunchSpec) ([]string, error) {
	args = append(args, "--workdir", spec.WorkDir)
	mounts := []MountSpec{
		{
			Type:     MountTypeBind,
			Source:   spec.WorkspaceDir,
			Target:   DefaultWorkspaceMountPath,
			ReadOnly: spec.WorkspaceReadOnly,
		},
	}
	if hasText(spec.OutputDir) {
		mounts = append(mounts, MountSpec{
			Type:     MountTypeBind,
			Source:   spec.OutputDir,
			Target:   DefaultOutputMountPath,
			ReadOnly: false,
		})
	}
	if spec.SessionVolume != nil && hasText(spec.SessionVolume.Source) {
		sm, err := spec.SessionVolume.ToMountSpec()
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, sm)
	}
	if hasText(spec.CacheMounts.GoModCacheDir) {
		mounts = append(mounts, MountSpec{
			Type:     MountTypeBind,
			Source:   spec.CacheMounts.GoModCacheDir,
			Target:   DefaultGoModCacheMountPath,
			ReadOnly: true,
		})
	}
	if hasText(spec.CacheMounts.GoCacheDir) {
		mounts = append(mounts, MountSpec{
			Type:     MountTypeBind,
			Source:   spec.CacheMounts.GoCacheDir,
			Target:   DefaultGoCacheMountPath,
			ReadOnly: spec.CacheMounts.GoCacheReadOnly,
		})
	}
	for _, extra := range spec.ExtraMounts {
		if filepath.Clean(strings.TrimSpace(extra.Target)) == DefaultGoModCacheMountPath && !extra.ReadOnly {
			return nil, workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"gomodcache_must_be_readonly",
				"extra mount targeting /go/pkg/mod must be read-only",
				nil,
			)
		}
		mounts = append(mounts, extra)
	}

	for _, m := range mounts {
		arg, err := m.DockerMountArg()
		if err != nil {
			return nil, err
		}
		args = append(args, "--mount", arg)
	}
	return args, nil
}

func (d *DockerRunner) appendEnvArgs(args []string, spec ContainerLaunchSpec, serverAuth string, extraEnv map[string]string) ([]string, error) {
	envMap := buildBaseSandboxEnv(spec)
	if !spec.NetworkNone {
		if err := d.populateNetworkProxyEnv(envMap, spec); err != nil {
			return nil, err
		}
	}
	if hasText(serverAuth) {
		envMap["OPENCODE_SERVER_USERNAME"] = "opencode"
		envMap["OPENCODE_SERVER_PASSWORD"] = serverAuth
	}
	if err := mergeSafeExtraEnv(envMap, extraEnv); err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k+"="+envMap[k])
	}
	return args, nil
}

func buildBaseSandboxEnv(spec ContainerLaunchSpec) map[string]string {
	env := map[string]string{
		"HOME":                         DefaultHomeMountPath,
		"GOCACHE":                      DefaultGoCacheMountPath,
		"GOMODCACHE":                   DefaultGoModCacheMountPath,
		"XDG_DATA_HOME":                DefaultSessionMountPath,
		"XDG_CONFIG_HOME":              DefaultHomeMountPath + "/.config",
		"XDG_CACHE_HOME":               DefaultHomeMountPath + "/.cache",
		"GOLANGCI_LINT_CACHE":          DefaultHomeMountPath + "/.cache/golangci-lint",
		"GOWORK":                       "off",
		"GOTOOLCHAIN":                  "local",
		"SEMGREP_SEND_METRICS":         "off",
		"SEMGREP_ENABLE_VERSION_CHECK": "0",
		"FACTORY_RUN_ID":               string(spec.RunID),
	}
	if spec.Scope.IsValid() {
		env["FACTORY_RUN_SCOPE"] = string(spec.Scope)
	}
	return env
}

func (d *DockerRunner) populateNetworkProxyEnv(env map[string]string, spec ContainerLaunchSpec) error {
	proxyURL := strings.TrimSpace(spec.LLMProxyURL)
	if proxyURL == "" {
		if spec.Scope.IsUntrusted() {
			proxyURL = d.cfg.UntrustedLLMProxyURL
		} else {
			proxyURL = d.cfg.WriterLLMProxyURL
		}
	}
	proxyURL = strings.TrimRight(proxyURL, "/")
	if proxyURL != "" {
		env["FACTORY_LLM_PROXY_URL"] = proxyURL
		env["ANTHROPIC_BASE_URL"] = proxyURL
		env["OPENAI_BASE_URL"] = proxyURL + "/v1"
		env["GOOGLE_GEMINI_BASE_URL"] = proxyURL
	}
	cred := strings.TrimSpace(spec.ProxyAuthCred)
	requireCred := spec.RequireProxyCred || d.cfg.TransportMode == config.LLMProxyTransportContainerizedHostGateway
	if requireCred && !hasText(cred) {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"sandbox_missing_run_cred",
			"ephemeral run proxy credential is required for networked container",
			nil,
		)
	}
	if hasText(cred) {
		env["FACTORY_RUN_TOKEN"] = cred
		env["ANTHROPIC_API_KEY"] = cred
		env["OPENAI_API_KEY"] = cred
		env["GEMINI_API_KEY"] = cred
	}
	if hasText(spec.RegProxyURL) {
		if !spec.Scope.IsWriter() {
			return workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"regproxy_disallowed_untrusted",
				"reg_proxy_url is forbidden outside writer scope",
				nil,
			)
		}
		env["FACTORY_REG_PROXY_URL"] = strings.TrimRight(strings.TrimSpace(spec.RegProxyURL), "/")
	}
	return nil
}

func mergeSafeExtraEnv(dst, extra map[string]string) error {
	for rawK, v := range extra {
		k := strings.TrimSpace(rawK)
		if k == "" || strings.ContainsAny(k, "=\r\n\x00 \t") || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("invalid extra env key/value for %q", rawK)
		}
		upper := strings.ToUpper(k)
		if _, blocked := forbiddenEnvKeys[upper]; blocked {
			return workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"sandbox_forbidden_env_override",
				fmt.Sprintf("extra env cannot set or override reserved credential key %q", k),
				nil,
			)
		}
		dst[k] = v
	}
	return nil
}

func (d *DockerRunner) emitWarnings(warnings []string) {
	if d.cfg.Warnf == nil {
		return
	}
	for _, w := range warnings {
		d.cfg.Warnf("%s", w)
	}
}

func validateContainerRef(ref string) error {
	trimmed := strings.TrimSpace(ref)
	if !hasText(trimmed) || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return fmt.Errorf("invalid container reference %q", ref)
	}
	if !isValidDockerName(trimmed) {
		return fmt.Errorf("container reference %q contains disallowed characters", ref)
	}
	return nil
}

func parseContainerIDOutput(out []byte, fallback string) string {
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return fallback
}

func generateRandomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func redactCredentials(raw string, creds ...string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	c := secretclassifier.New()
	for i, cred := range creds {
		if hasText(cred) {
			c.RegisterLiteral(fmt.Sprintf("sandbox_cred_%d", i), cred)
		}
	}
	return c.Redact(trimmed)
}

func matchesAnyPrefix(val string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(val, p) {
			return true
		}
	}
	return false
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func hasText(s string) bool {
	return len(strings.TrimSpace(s)) > 0
}
