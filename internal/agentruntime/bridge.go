package agentruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// DefaultWriterBridgeName is the isolated Docker --internal bridge for Path B Writers.
	DefaultWriterBridgeName = "factory_writer_net"
	// DefaultWriterSubnet is the IPv4 CIDR allocated to factory_writer_net.
	DefaultWriterSubnet = "10.200.28.0/24"
	// DefaultWriterGateway is the host gateway IP on factory_writer_net.
	DefaultWriterGateway = "10.200.28.1"
	// DefaultWriterLLMProxyURL is the host llmproxy URL reachable from factory_writer_net.
	DefaultWriterLLMProxyURL = "http://10.200.28.1:18080"
	// DefaultWriterRegProxyURL is the Slice 4+ GET-only regproxy URL on factory_writer_net.
	DefaultWriterRegProxyURL = "http://10.200.28.1:18081"

	// DefaultUntrustedBridgeName is the isolated Docker --internal bridge for Path A runs.
	DefaultUntrustedBridgeName = "factory_untrusted_net"
	// DefaultUntrustedSubnet is the IPv4 CIDR allocated to factory_untrusted_net.
	DefaultUntrustedSubnet = "10.200.29.0/24"
	// DefaultUntrustedGateway is the host gateway IP on factory_untrusted_net.
	DefaultUntrustedGateway = "10.200.29.1"
	// DefaultUntrustedLLMProxyURL is the host llmproxy URL reachable from factory_untrusted_net.
	DefaultUntrustedLLMProxyURL = "http://10.200.29.1:18080"

	// DockerICCDisableOption disables container-to-container L2 forwarding on a Docker bridge.
	DockerICCDisableOption = "com.docker.network.bridge.enable_icc"

	defaultDockerCommandTimeout = 30 * time.Second
)

// CommandRunner executes external runtime commands (such as docker) without a shell.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// SplitOutputRunner is an optional CommandRunner extension returning separated
// stdout, stderr, and exit code for bounded one-shot command execution.
type SplitOutputRunner interface {
	RunSplit(ctx context.Context, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)
}

// ExecCommandRunner executes allowlisted docker CLI invocations via os/exec.
type ExecCommandRunner struct {
	Timeout time.Duration
}

// Run executes an allowlisted binary and returns stdout or an error containing stderr.
func (r ExecCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	stdout, stderr, exitCode, err := r.RunSplit(ctx, name, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			return stdout, err
		}
		return stdout, fmt.Errorf("%w: %s", err, msg)
	}
	if exitCode != 0 {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			return stdout, fmt.Errorf("%s exited with code %d", name, exitCode)
		}
		return stdout, fmt.Errorf("%s exited with code %d: %s", name, exitCode, msg)
	}
	return stdout, nil
}

// RunSplit executes an allowlisted docker command capturing stdout, stderr, and exit code.
func (r ExecCommandRunner) RunSplit(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := r.Timeout
		if timeout <= 0 {
			timeout = defaultDockerCommandTimeout
		}
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var cmd *exec.Cmd
	switch name {
	case "docker":
		cmd = exec.CommandContext(runCtx, "docker")
		cmd.Args = append(cmd.Args, args...)
	default:
		return nil, nil, -1, fmt.Errorf("disallowed command binary %q", name)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	if err == nil {
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), 0, nil
	}
	if runCtx.Err() != nil {
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), -1, runCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdoutBuf.Bytes(), stderrBuf.Bytes(), exitErr.ExitCode(), err
	}
	return stdoutBuf.Bytes(), stderrBuf.Bytes(), -1, fmt.Errorf("execute %s: %w", name, err)
}

// BridgeSpec describes one isolated Docker --internal bridge network.
type BridgeSpec struct {
	Scope   CanonicalRunScope `json:"scope"`
	Name    string            `json:"name"`
	Subnet  string            `json:"subnet"`
	Gateway string            `json:"gateway"`
}

// Validate checks bridge name, scope, CIDR subnet, and gateway containment.
func (s BridgeSpec) Validate() error {
	if err := s.Scope.Validate(); err != nil {
		return err
	}
	name := strings.TrimSpace(s.Name)
	if !isValidDockerName(name) {
		return fmt.Errorf("%w: invalid bridge network name %q", ErrBridgeDrift, s.Name)
	}
	prefix, err := netip.ParsePrefix(strings.TrimSpace(s.Subnet))
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("%w: invalid IPv4 subnet %q", ErrBridgeDrift, s.Subnet)
	}
	gw, err := netip.ParseAddr(strings.TrimSpace(s.Gateway))
	if err != nil || !gw.Is4() {
		return fmt.Errorf("%w: invalid IPv4 gateway %q", ErrBridgeDrift, s.Gateway)
	}
	if !prefix.Contains(gw) {
		return fmt.Errorf("%w: gateway %s is outside subnet %s", ErrBridgeDrift, gw, prefix)
	}
	return nil
}

// BridgeConfig configures the dual --internal bridge reconciler.
type BridgeConfig struct {
	TransportMode   config.LLMProxyTransportMode
	Writer          BridgeSpec
	Untrusted       BridgeSpec
	DockerEndpoint  string
	MountInfoReader func() ([]byte, error)
}

// DefaultBridgeConfig returns the canonical dual --internal bridge topology.
func DefaultBridgeConfig() BridgeConfig {
	return BridgeConfig{
		TransportMode: config.LLMProxyTransportNativeBridge,
		Writer: BridgeSpec{
			Scope:   RunScopeWriter,
			Name:    DefaultWriterBridgeName,
			Subnet:  DefaultWriterSubnet,
			Gateway: DefaultWriterGateway,
		},
		Untrusted: BridgeSpec{
			Scope:   RunScopeUntrusted,
			Name:    DefaultUntrustedBridgeName,
			Subnet:  DefaultUntrustedSubnet,
			Gateway: DefaultUntrustedGateway,
		},
	}
}

// BridgeConfigFromLLMProxy derives a validated BridgeConfig from config.LLMProxyConfig.
func BridgeConfigFromLLMProxy(cfg config.LLMProxyConfig) (BridgeConfig, error) {
	out := DefaultBridgeConfig()
	out.TransportMode = cfg.EffectiveTransportMode()
	if !out.TransportMode.IsValid() {
		return BridgeConfig{}, fmt.Errorf("invalid transport_mode %q", cfg.TransportMode)
	}
	if err := applyLLMProxyBridge(&out.Writer, cfg.WriterDockerNetwork, cfg.WriterSubnet, cfg.WriterListenAddr); err != nil {
		return BridgeConfig{}, err
	}
	if err := applyLLMProxyBridge(&out.Untrusted, cfg.UntrustedDockerNetwork, cfg.UntrustedSubnet, cfg.UntrustedListenAddr); err != nil {
		return BridgeConfig{}, err
	}
	if err := out.Validate(); err != nil {
		return BridgeConfig{}, err
	}
	return out, nil
}

func applyLLMProxyBridge(dst *BridgeSpec, netName, subnet, listenAddr string) error {
	if trimmed := strings.TrimSpace(netName); trimmed != "" {
		dst.Name = trimmed
	}
	if trimmed := strings.TrimSpace(subnet); trimmed != "" {
		dst.Subnet = trimmed
		gw, err := deriveGatewayForSubnet(trimmed, listenAddr)
		if err != nil {
			return err
		}
		dst.Gateway = gw
	}
	return nil
}

func deriveGatewayForSubnet(subnet, listenAddr string) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil {
		return "", fmt.Errorf("%w: invalid subnet %q: %w", ErrBridgeDrift, subnet, err)
	}
	if trimmed := strings.TrimSpace(listenAddr); trimmed != "" {
		if ap, parseErr := netip.ParseAddrPort(trimmed); parseErr == nil && prefix.Contains(ap.Addr()) {
			return ap.Addr().String(), nil
		}
	}
	firstHost := prefix.Masked().Addr().Next()
	if !prefix.Contains(firstHost) {
		return "", fmt.Errorf("%w: subnet %q has no usable gateway IP", ErrBridgeDrift, subnet)
	}
	return firstHost.String(), nil
}

// Validate checks both bridge specs, name uniqueness, and CIDR non-overlap.
func (c BridgeConfig) Validate() error {
	if c.TransportMode != "" && !c.TransportMode.IsValid() {
		return fmt.Errorf("%w: unsupported transport_mode %q", ErrBridgeDrift, c.TransportMode)
	}
	if err := c.Writer.Validate(); err != nil {
		return fmt.Errorf("writer bridge: %w", err)
	}
	if err := c.Untrusted.Validate(); err != nil {
		return fmt.Errorf("untrusted bridge: %w", err)
	}
	if c.Writer.Name == c.Untrusted.Name {
		return fmt.Errorf("%w: writer and untrusted bridge names must differ (%q)", ErrBridgeDrift, c.Writer.Name)
	}
	wPrefix, _ := netip.ParsePrefix(strings.TrimSpace(c.Writer.Subnet))
	uPrefix, _ := netip.ParsePrefix(strings.TrimSpace(c.Untrusted.Subnet))
	if wPrefix.Overlaps(uPrefix) {
		return fmt.Errorf("%w: writer subnet %s overlaps untrusted subnet %s", ErrBridgeDrift, wPrefix, uPrefix)
	}
	return nil
}

// SpecForScope returns the BridgeSpec corresponding to scope.
func (c BridgeConfig) SpecForScope(scope CanonicalRunScope) (BridgeSpec, error) {
	switch scope {
	case RunScopeWriter:
		return c.Writer, nil
	case RunScopeUntrusted:
		return c.Untrusted, nil
	default:
		return BridgeSpec{}, fmt.Errorf("%w: %q", ErrInvalidRunScope, scope)
	}
}

// DockerHostInfo captures verified native dockerd capabilities and storage info.
type DockerHostInfo struct {
	ServerVersion        string      `json:"server_version"`
	Name                 string      `json:"name"`
	OSType               string      `json:"os_type"`
	OperatingSystem      string      `json:"operating_system"`
	KernelVersion        string      `json:"kernel_version"`
	Driver               string      `json:"driver"`
	BackingFilesystem    string      `json:"backing_filesystem,omitempty"`
	SupportsDType        bool        `json:"supports_d_type"`
	SupportsStorageQuota bool        `json:"supports_storage_quota"`
	StorageQuotaReason   string      `json:"storage_quota_reason,omitempty"`
	DockerRootDir        string      `json:"docker_root_dir,omitempty"`
	Runtimes             []string    `json:"runtimes,omitempty"`
	Rootless             bool        `json:"rootless,omitempty"`
	DriverStatus         [][2]string `json:"driver_status,omitempty"`
}

// HasRuntime reports whether runtimeName is advertised in docker info Runtimes.
func (h DockerHostInfo) HasRuntime(runtimeName string) bool {
	target := strings.TrimSpace(runtimeName)
	if target == "" {
		return false
	}
	for _, rt := range h.Runtimes {
		if rt == target {
			return true
		}
	}
	return false
}

// BridgeAction describes the reconciliation outcome for a single Docker bridge.
type BridgeAction string

const (
	BridgeActionUnchanged BridgeAction = "unchanged"
	BridgeActionCreated   BridgeAction = "created"
	BridgeActionRecreated BridgeAction = "recreated"
)

// BridgeState describes the verified state of a reconciled Docker --internal bridge.
type BridgeState struct {
	Scope       CanonicalRunScope `json:"scope"`
	Name        string            `json:"name"`
	ID          string            `json:"id"`
	Driver      string            `json:"driver"`
	Subnet      string            `json:"subnet"`
	Gateway     string            `json:"gateway"`
	Internal    bool              `json:"internal"`
	ICCDisabled bool              `json:"icc_disabled"`
	Action      BridgeAction      `json:"action"`
}

// BridgeReconcileResult summarizes host verification and both reconciled bridges.
type BridgeReconcileResult struct {
	Host      DockerHostInfo `json:"host"`
	Writer    BridgeState    `json:"writer"`
	Untrusted BridgeState    `json:"untrusted"`
}

// BridgeReconciler verifies native dockerd guarantees and reconciles both
// --internal enable_icc=false bridges before proxies or containers start.
type BridgeReconciler struct {
	runner CommandRunner
	cfg    BridgeConfig
}

// NewBridgeReconciler constructs a BridgeReconciler with normalized defaults.
func NewBridgeReconciler(runner CommandRunner, cfg BridgeConfig) (*BridgeReconciler, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	cfg = mergeDefaultBridgeConfig(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &BridgeReconciler{
		runner: runner,
		cfg:    cfg,
	}, nil
}

func mergeDefaultBridgeConfig(cfg BridgeConfig) BridgeConfig {
	def := DefaultBridgeConfig()
	if cfg.Writer.Scope == "" {
		cfg.Writer.Scope = def.Writer.Scope
	}
	if strings.TrimSpace(cfg.Writer.Name) == "" {
		cfg.Writer.Name = def.Writer.Name
	}
	if strings.TrimSpace(cfg.Writer.Subnet) == "" {
		cfg.Writer.Subnet = def.Writer.Subnet
	}
	if strings.TrimSpace(cfg.Writer.Gateway) == "" {
		cfg.Writer.Gateway = def.Writer.Gateway
	}
	if cfg.Untrusted.Scope == "" {
		cfg.Untrusted.Scope = def.Untrusted.Scope
	}
	if strings.TrimSpace(cfg.Untrusted.Name) == "" {
		cfg.Untrusted.Name = def.Untrusted.Name
	}
	if strings.TrimSpace(cfg.Untrusted.Subnet) == "" {
		cfg.Untrusted.Subnet = def.Untrusted.Subnet
	}
	if strings.TrimSpace(cfg.Untrusted.Gateway) == "" {
		cfg.Untrusted.Gateway = def.Untrusted.Gateway
	}
	return cfg
}

// Config returns the normalized BridgeConfig used by this reconciler.
func (r *BridgeReconciler) Config() BridgeConfig {
	return r.cfg
}

// InspectHost runs `docker info --format {{json .}}`, verifies host isolation
// constraints for the configured transport mode, and detects storage quota support.
func (r *BridgeReconciler) InspectHost(ctx context.Context) (DockerHostInfo, error) {
	nativeOnly := r.effectiveTransportMode() == config.LLMProxyTransportNativeBridge
	if nativeOnly {
		if err := validateDockerEndpoint(r.cfg.DockerEndpoint); err != nil {
			return DockerHostInfo{}, err
		}
	}
	out, err := r.runner.Run(ctx, "docker", "info", "--format", "{{json .}}")
	if err != nil {
		return DockerHostInfo{}, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_info_failed",
			"failed to query docker info",
			err,
		)
	}
	rawInfo, err := parseDockerInfoJSON(out)
	if err != nil {
		return DockerHostInfo{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"docker_info_unparseable",
			"unable to parse docker info JSON (fail closed)",
			err,
		)
	}
	if err := validateDockerHost(rawInfo, nativeOnly); err != nil {
		return DockerHostInfo{}, err
	}
	return r.buildHostInfo(rawInfo), nil
}

func (r *BridgeReconciler) effectiveTransportMode() config.LLMProxyTransportMode {
	if r.cfg.TransportMode == "" {
		return config.LLMProxyTransportNativeBridge
	}
	return r.cfg.TransportMode
}

// Reconcile verifies native dockerd guarantees and ensures both isolated bridges
// exist with --driver bridge --internal --opt com.docker.network.bridge.enable_icc=false.
func (r *BridgeReconciler) Reconcile(ctx context.Context) (BridgeReconcileResult, error) {
	hostInfo, err := r.InspectHost(ctx)
	if err != nil {
		return BridgeReconcileResult{}, err
	}
	writerState, err := r.reconcileSingleBridge(ctx, r.cfg.Writer)
	if err != nil {
		return BridgeReconcileResult{}, err
	}
	untrustedState, err := r.reconcileSingleBridge(ctx, r.cfg.Untrusted)
	if err != nil {
		return BridgeReconcileResult{}, err
	}
	return BridgeReconcileResult{
		Host:      hostInfo,
		Writer:    writerState,
		Untrusted: untrustedState,
	}, nil
}

type dockerInfoRaw struct {
	ServerVersion   string                  `json:"ServerVersion"`
	Name            string                  `json:"Name"`
	OSType          string                  `json:"OSType"`
	OperatingSystem string                  `json:"OperatingSystem"`
	KernelVersion   string                  `json:"KernelVersion"`
	Driver          string                  `json:"Driver"`
	DriverStatus    [][2]string             `json:"DriverStatus"`
	DockerRootDir   string                  `json:"DockerRootDir"`
	SecurityOptions []string                `json:"SecurityOptions"`
	ServerErrors    []string                `json:"ServerErrors"`
	Runtimes        map[string]dockerRawObj `json:"Runtimes"`
	Plugins         dockerPluginsRaw        `json:"Plugins"`
}

type dockerRawObj map[string]any

type dockerPluginsRaw struct {
	Network []string `json:"Network"`
}

func parseDockerInfoJSON(raw []byte) (dockerInfoRaw, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return dockerInfoRaw{}, errors.New("empty docker info output")
	}
	var info dockerInfoRaw
	if err := json.Unmarshal(trimmed, &info); err != nil {
		return dockerInfoRaw{}, err
	}
	return info, nil
}

func validateDockerEndpoint(endpoint string) error {
	lower := strings.ToLower(strings.TrimSpace(endpoint))
	if lower == "" {
		return nil
	}
	desktopMarkers := []string{"docker-desktop", "desktop-linux", "npipe://", "com.docker."}
	for _, m := range desktopMarkers {
		if strings.Contains(lower, m) {
			return workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"docker_desktop_socket_unsupported",
				fmt.Sprintf("docker endpoint %q uses unsupported Docker Desktop / VM socket", endpoint),
				ErrUnsupportedDockerHost,
			)
		}
	}
	return nil
}

func validateDockerHost(info dockerInfoRaw, nativeOnly bool) error {
	if len(info.ServerErrors) > 0 {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"docker_server_errors",
			fmt.Sprintf("docker info reported server errors: %s", strings.Join(info.ServerErrors, "; ")),
			ErrUnsupportedDockerHost,
		)
	}
	if !strings.EqualFold(strings.TrimSpace(info.OSType), "linux") {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"docker_non_linux_os",
			fmt.Sprintf("dockerd OSType %q must be linux", info.OSType),
			ErrUnsupportedDockerHost,
		)
	}
	if nativeOnly {
		if reason, bad := detectDockerDesktopHost(info); bad {
			return workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"docker_desktop_unsupported",
				reason,
				ErrUnsupportedDockerHost,
			)
		}
	}
	if len(info.Plugins.Network) > 0 && !containsIgnoreCase(info.Plugins.Network, "bridge") {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"docker_bridge_plugin_missing",
			"dockerd network plugins do not include bridge driver",
			ErrUnsupportedDockerHost,
		)
	}
	return nil
}

func detectDockerDesktopHost(info dockerInfoRaw) (string, bool) {
	osLower := strings.ToLower(strings.TrimSpace(info.OperatingSystem))
	if osLower == "" {
		return "docker info OperatingSystem is empty; cannot verify native Linux dockerd", true
	}
	if strings.Contains(osLower, "docker desktop") || strings.Contains(osLower, "macos") || strings.Contains(osLower, "windows") {
		return fmt.Sprintf("Docker Desktop / VM host (%q) is unsupported; requires native Linux or WSL2 systemd dockerd", info.OperatingSystem), true
	}
	if strings.Contains(strings.ToLower(info.Name), "docker-desktop") {
		return fmt.Sprintf("dockerd node name %q indicates unsupported Docker Desktop VM", info.Name), true
	}
	if strings.Contains(strings.ToLower(info.KernelVersion), "linuxkit") {
		return fmt.Sprintf("dockerd kernel %q indicates unsupported Docker Desktop LinuxKit VM", info.KernelVersion), true
	}
	if strings.Contains(strings.ToLower(info.DockerRootDir), "docker-desktop") {
		return fmt.Sprintf("dockerd root dir %q indicates unsupported Docker Desktop VM", info.DockerRootDir), true
	}
	return "", false
}

func (r *BridgeReconciler) buildHostInfo(raw dockerInfoRaw) DockerHostInfo {
	backingFS, dType, statusQuota := inspectDriverStatus(raw.DriverStatus)
	quotaOK, quotaReason := r.detectStorageQuotaSupport(raw.Driver, backingFS, statusQuota, raw.DockerRootDir)
	runtimes := make([]string, 0, len(raw.Runtimes))
	for rt := range raw.Runtimes {
		runtimes = append(runtimes, rt)
	}
	sort.Strings(runtimes)

	return DockerHostInfo{
		ServerVersion:        raw.ServerVersion,
		Name:                 raw.Name,
		OSType:               raw.OSType,
		OperatingSystem:      raw.OperatingSystem,
		KernelVersion:        raw.KernelVersion,
		Driver:               raw.Driver,
		BackingFilesystem:    backingFS,
		SupportsDType:        dType,
		SupportsStorageQuota: quotaOK,
		StorageQuotaReason:   quotaReason,
		DockerRootDir:        raw.DockerRootDir,
		Runtimes:             runtimes,
		Rootless:             hasRootlessSecurityOption(raw.SecurityOptions),
		DriverStatus:         raw.DriverStatus,
	}
}

func inspectDriverStatus(status [][2]string) (backingFS string, dType bool, quotaFromStatus bool) {
	for _, kv := range status {
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.ToLower(strings.TrimSpace(kv[1]))
		switch {
		case strings.Contains(k, "backing filesystem"):
			backingFS = v
		case strings.Contains(k, "supports d_type"):
			dType = v == "true"
		case strings.Contains(k, "pquota") || strings.Contains(k, "prjquota") || strings.Contains(k, "quota"):
			quotaFromStatus = v == "true" || v == "enabled" || strings.Contains(v, "pquota")
		}
	}
	return backingFS, dType, quotaFromStatus
}

func (r *BridgeReconciler) detectStorageQuotaSupport(driver, backingFS string, statusQuota bool, dockerRoot string) (bool, string) {
	drv := strings.ToLower(strings.TrimSpace(driver))
	if drv == "btrfs" || drv == "zfs" {
		return true, fmt.Sprintf("storage driver %s supports quota size limits", drv)
	}
	if statusQuota {
		return true, "docker info driver status reports quota support"
	}
	if drv != "overlay2" && drv != "overlayfs" {
		return false, fmt.Sprintf("storage driver %q does not support --storage-opt size", driver)
	}
	if backingFS != "xfs" {
		if backingFS == "" {
			return false, "backing filesystem unknown; omitting --storage-opt size"
		}
		return false, fmt.Sprintf("backing filesystem %s does not support overlay2 pquota", backingFS)
	}
	if r.hasMountPQuota(dockerRoot) {
		return true, "xfs backing filesystem mounted with pquota"
	}
	return false, "xfs backing filesystem without pquota mount option"
}

func (r *BridgeReconciler) hasMountPQuota(dockerRoot string) bool {
	data, err := r.readMountInfo()
	if err != nil || len(data) == 0 {
		return false
	}
	target := strings.TrimSpace(dockerRoot)
	if target == "" {
		target = "/var/lib/docker"
	}
	bestLen := -1
	bestHasPQuota := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		mountPoint := fields[1]
		fsType := strings.ToLower(fields[2])
		opts := fields[3]
		if !pathUnderMount(target, mountPoint) || len(mountPoint) <= bestLen {
			continue
		}
		bestLen = len(mountPoint)
		bestHasPQuota = fsType == "xfs" && mountOptsHavePQuota(opts)
	}
	return bestHasPQuota
}

func (r *BridgeReconciler) readMountInfo() ([]byte, error) {
	if r.cfg.MountInfoReader != nil {
		return r.cfg.MountInfoReader()
	}
	root, err := os.OpenRoot("/proc")
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile("mounts")
}

func pathUnderMount(target, mountPoint string) bool {
	cleanTarget := filepath.Clean(target)
	cleanMount := filepath.Clean(mountPoint)
	if cleanMount == "/" {
		return strings.HasPrefix(cleanTarget, "/")
	}
	return cleanTarget == cleanMount || strings.HasPrefix(cleanTarget, cleanMount+"/")
}

func mountOptsHavePQuota(opts string) bool {
	hasQuota := false
	for _, opt := range strings.Split(opts, ",") {
		switch strings.ToLower(strings.TrimSpace(opt)) {
		case "pquota", "prjquota", "uqnoenforce", "gqnoenforce":
			hasQuota = true
		case "nopquota":
			hasQuota = false
		}
	}
	return hasQuota
}

func hasRootlessSecurityOption(opts []string) bool {
	for _, opt := range opts {
		if strings.Contains(strings.ToLower(opt), "rootless") {
			return true
		}
	}
	return false
}

func containsIgnoreCase(items []string, needle string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), needle) {
			return true
		}
	}
	return false
}

type dockerNetworkInspect struct {
	ID         string            `json:"Id"`
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Internal   bool              `json:"Internal"`
	Options    map[string]string `json:"Options"`
	IPAM       dockerIPAM        `json:"IPAM"`
	Containers map[string]any    `json:"Containers"`
}

type dockerIPAM struct {
	Driver string             `json:"Driver"`
	Config []dockerIPAMConfig `json:"Config"`
}

type dockerIPAMConfig struct {
	Subnet  string `json:"Subnet"`
	Gateway string `json:"Gateway"`
}

func (r *BridgeReconciler) reconcileSingleBridge(ctx context.Context, spec BridgeSpec) (BridgeState, error) {
	inspected, exists, err := r.inspectNetwork(ctx, spec.Name)
	if err != nil {
		return BridgeState{}, err
	}
	if !exists {
		return r.createAndVerifyBridge(ctx, spec, BridgeActionCreated)
	}
	if reason, drifted := detectBridgeDrift(inspected, spec); !drifted {
		return buildBridgeState(spec, inspected, BridgeActionUnchanged), nil
	} else if len(inspected.Containers) > 0 {
		return BridgeState{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"bridge_drift_containers_attached",
			fmt.Sprintf("bridge %s drifted (%s) while %d container(s) remain attached", spec.Name, reason, len(inspected.Containers)),
			ErrBridgeDrift,
		)
	}

	if _, rmErr := r.runner.Run(ctx, "docker", "network", "rm", spec.Name); rmErr != nil {
		return BridgeState{}, fmt.Errorf("%w: remove drifted bridge %s: %w", ErrBridgeDrift, spec.Name, rmErr)
	}
	return r.createAndVerifyBridge(ctx, spec, BridgeActionRecreated)
}

func (r *BridgeReconciler) createAndVerifyBridge(ctx context.Context, spec BridgeSpec, action BridgeAction) (BridgeState, error) {
	args := []string{
		"network", "create",
		"--driver", "bridge",
		"--internal",
		"--opt", DockerICCDisableOption + "=false",
		"--subnet", spec.Subnet,
		"--gateway", spec.Gateway,
		"--label", "factory.managed=true",
		"--label", "factory.bridge_scope=" + string(spec.Scope),
		spec.Name,
	}
	if _, err := r.runner.Run(ctx, "docker", args...); err != nil {
		return BridgeState{}, fmt.Errorf("%w: create bridge %s: %w", ErrBridgeDrift, spec.Name, err)
	}
	verified, exists, err := r.inspectNetwork(ctx, spec.Name)
	if err != nil {
		return BridgeState{}, err
	}
	if !exists {
		return BridgeState{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"bridge_verify_missing",
			fmt.Sprintf("created bridge %s missing on post-create inspect", spec.Name),
			ErrBridgeDrift,
		)
	}
	if reason, drifted := detectBridgeDrift(verified, spec); drifted {
		return BridgeState{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"bridge_isolation_unverified",
			fmt.Sprintf("bridge %s failed post-create isolation verification: %s", spec.Name, reason),
			ErrBridgeDrift,
		)
	}
	return buildBridgeState(spec, verified, action), nil
}

func (r *BridgeReconciler) inspectNetwork(ctx context.Context, name string) (dockerNetworkInspect, bool, error) {
	out, err := r.runner.Run(ctx, "docker", "network", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if isDockerNotFoundError(err) {
			return dockerNetworkInspect{}, false, nil
		}
		return dockerNetworkInspect{}, false, fmt.Errorf("%w: inspect bridge %s: %w", ErrBridgeDrift, name, err)
	}
	parsed, parseErr := parseNetworkInspectJSON(out)
	if parseErr != nil {
		return dockerNetworkInspect{}, false, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"bridge_inspect_unparseable",
			fmt.Sprintf("cannot verify isolation guarantees for bridge %s", name),
			parseErr,
		)
	}
	return parsed, true, nil
}

func parseNetworkInspectJSON(raw []byte) (dockerNetworkInspect, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return dockerNetworkInspect{}, errors.New("empty docker network inspect output")
	}
	if trimmed[0] == '[' {
		var list []dockerNetworkInspect
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return dockerNetworkInspect{}, err
		}
		if len(list) == 0 {
			return dockerNetworkInspect{}, errors.New("empty docker network inspect array")
		}
		return list[0], nil
	}
	var item dockerNetworkInspect
	if err := json.Unmarshal(trimmed, &item); err != nil {
		return dockerNetworkInspect{}, err
	}
	return item, nil
}

func detectBridgeDrift(net dockerNetworkInspect, spec BridgeSpec) (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(net.Driver), "bridge") {
		return fmt.Sprintf("driver is %q, expected bridge", net.Driver), true
	}
	if !net.Internal {
		return "network is not --internal", true
	}
	iccVal := strings.ToLower(strings.TrimSpace(net.Options[DockerICCDisableOption]))
	if iccVal != "false" {
		return fmt.Sprintf("%s is %q, expected \"false\"", DockerICCDisableOption, net.Options[DockerICCDisableOption]), true
	}
	if !ipamMatchesSpec(net.IPAM.Config, spec.Subnet, spec.Gateway) {
		return fmt.Sprintf("IPAM config does not match subnet %s gateway %s", spec.Subnet, spec.Gateway), true
	}
	return "", false
}

func ipamMatchesSpec(configs []dockerIPAMConfig, wantSubnet, wantGateway string) bool {
	wantPrefix, pErr := netip.ParsePrefix(strings.TrimSpace(wantSubnet))
	wantGW, gErr := netip.ParseAddr(strings.TrimSpace(wantGateway))
	if pErr != nil || gErr != nil {
		return false
	}
	for _, cfg := range configs {
		gotPrefix, gotPErr := netip.ParsePrefix(strings.TrimSpace(cfg.Subnet))
		gotGW, gotGErr := netip.ParseAddr(strings.TrimSpace(cfg.Gateway))
		if gotPErr == nil && gotGErr == nil && gotPrefix == wantPrefix && gotGW == wantGW {
			return true
		}
	}
	return false
}

func buildBridgeState(spec BridgeSpec, net dockerNetworkInspect, action BridgeAction) BridgeState {
	return BridgeState{
		Scope:       spec.Scope,
		Name:        spec.Name,
		ID:          net.ID,
		Driver:      net.Driver,
		Subnet:      spec.Subnet,
		Gateway:     spec.Gateway,
		Internal:    net.Internal,
		ICCDisabled: strings.EqualFold(strings.TrimSpace(net.Options[DockerICCDisableOption]), "false"),
		Action:      action,
	}
}

func isDockerNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no such network") ||
		strings.Contains(lower, "no such container") ||
		strings.Contains(lower, "no such object") ||
		strings.Contains(lower, "not found")
}
