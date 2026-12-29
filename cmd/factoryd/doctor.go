// Package main implements the factoryd daemon CLI, host diagnostics
// (`factoryd doctor`), database migrations (`factoryd migrate`), and runtime
// lifecycle orchestration (`factoryd run`).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	defaultLLMProxyPort      = "18080"
	maxHostConfigFileBytes   = 4 << 20 // 4 MiB
	kibBytes                 = uint64(1024)
	mibBytes                 = kibBytes * 1024
	gibBytes                 = mibBytes * 1024
	expectedSecretFilePerm   = os.FileMode(0o600)
	stricterReadOnlyFilePerm = os.FileMode(0o400)
)

// CheckStatus classifies the outcome of an individual factoryd doctor check.
type CheckStatus string

const (
	CheckPass CheckStatus = "PASS"
	CheckWarn CheckStatus = "WARN"
	CheckFail CheckStatus = "FAIL"
)

// DoctorCheck records the outcome of a single host or config diagnostic.
type DoctorCheck struct {
	Name    string      `json:"name"`
	Status  CheckStatus `json:"status"`
	Summary string      `json:"summary"`
	Detail  string      `json:"detail,omitempty"`
}

// DoctorReport aggregates all doctor checks and overall readiness.
type DoctorReport struct {
	OK     bool          `json:"ok"`
	Passed int           `json:"passed"`
	Warned int           `json:"warned"`
	Failed int           `json:"failed"`
	Checks []DoctorCheck `json:"checks"`
}

// DoctorOptions configures a `factoryd doctor` diagnostic run.
type DoctorOptions struct {
	ConfigPath           string
	EnvFile              string
	ContainerMemoryLimit string
}

// DoctorProbes supplies host OS, Docker, filesystem, and network probes so
// `factoryd doctor` remains deterministic and testable without real sockets.
type DoctorProbes struct {
	CommandRunner   agentruntime.CommandRunner
	DockerEndpoint  string
	MountInfoReader func() ([]byte, error)
	MemInfoReader   func() ([]byte, error)
	StatPath        func(path string) (os.FileInfo, error)
	EvalSymlinks    func(path string) (string, error)
	ProbeTCPBind    func(ctx context.Context, addr string) error
	ReadFile        func(path string) ([]byte, error)
	Getenv          func(string) string
}

// DefaultDoctorProbes returns production host probes backed by /proc, os.Lstat,
// net.ListenConfig, and Docker CLI execution.
func DefaultDoctorProbes() DoctorProbes {
	return DoctorProbes{
		CommandRunner:   agentruntime.ExecCommandRunner{},
		MountInfoReader: func() ([]byte, error) { return readProcFile("mounts") },
		MemInfoReader:   func() ([]byte, error) { return readProcFile("meminfo") },
		StatPath:        os.Lstat,
		EvalSymlinks:    evalPathOrAncestor,
		ProbeTCPBind:    defaultProbeTCPBind,
		ReadFile:        readHostFile,
		Getenv:          os.Getenv,
	}
}

func normalizeDoctorProbes(p DoctorProbes) DoctorProbes {
	def := DefaultDoctorProbes()
	if p.CommandRunner == nil {
		p.CommandRunner = def.CommandRunner
	}
	if p.MountInfoReader == nil {
		p.MountInfoReader = def.MountInfoReader
	}
	if p.MemInfoReader == nil {
		p.MemInfoReader = def.MemInfoReader
	}
	if p.StatPath == nil {
		p.StatPath = def.StatPath
	}
	if p.EvalSymlinks == nil {
		p.EvalSymlinks = def.EvalSymlinks
	}
	if p.ProbeTCPBind == nil {
		p.ProbeTCPBind = def.ProbeTCPBind
	}
	if p.ReadFile == nil {
		p.ReadFile = def.ReadFile
	}
	if p.Getenv == nil {
		p.Getenv = def.Getenv
	}
	if strings.TrimSpace(p.DockerEndpoint) == "" {
		p.DockerEndpoint = strings.TrimSpace(p.Getenv("DOCKER_HOST"))
	}
	return p
}

// RunDoctor executes lightweight host and configuration readiness checks for factoryd.
func RunDoctor(ctx context.Context, opts DoctorOptions, probes DoctorProbes) DoctorReport {
	if ctx == nil {
		ctx = context.Background()
	}
	probes = normalizeDoctorProbes(probes)

	cfg, cfgCheck := loadDoctorDaemonConfig(opts.ConfigPath, probes)
	report := DoctorReport{
		Checks: []DoctorCheck{cfgCheck},
	}
	if cfgCheck.Status == CheckFail {
		return finalizeDoctorReport(report)
	}

	dockerCheck, hostInfo, hostOK := checkDockerdNative(ctx, cfg, probes)
	report.Checks = append(report.Checks,
		dockerCheck,
		checkDualBridgeBindability(ctx, cfg, probes),
		checkHostMemory(cfg, opts, probes),
		checkHostSecretPermissions(cfg, opts, probes),
		checkAllowPublicRepos(cfg, hostInfo, hostOK),
		checkDataDirFilesystem(cfg, probes),
	)
	return finalizeDoctorReport(report)
}

func finalizeDoctorReport(report DoctorReport) DoctorReport {
	for _, chk := range report.Checks {
		switch chk.Status {
		case CheckPass:
			report.Passed++
		case CheckWarn:
			report.Warned++
		case CheckFail:
			report.Failed++
		}
	}
	report.OK = report.Failed == 0
	return report
}

// FormatDoctorReportText formats report as deterministic human-readable diagnostic lines.
func FormatDoctorReportText(report DoctorReport) string {
	var b strings.Builder
	for _, chk := range report.Checks {
		fmt.Fprintf(&b, "[%s] %s: %s\n", chk.Status, chk.Name, chk.Summary)
		if strings.TrimSpace(chk.Detail) != "" {
			fmt.Fprintf(&b, "       %s\n", chk.Detail)
		}
	}
	fmt.Fprintf(&b, "Summary: %d passed, %d warned, %d failed\n", report.Passed, report.Warned, report.Failed)
	return b.String()
}

func loadDoctorDaemonConfig(cfgPath string, probes DoctorProbes) (config.DaemonConfig, DoctorCheck) {
	trimmed := strings.TrimSpace(cfgPath)
	if trimmed == "" {
		return config.DaemonConfig{}, DoctorCheck{
			Name:    "config_parse",
			Status:  CheckFail,
			Summary: "daemon configuration path is required (--config)",
		}
	}
	raw, err := probes.ReadFile(trimmed)
	if err != nil {
		return config.DaemonConfig{}, DoctorCheck{
			Name:    "config_parse",
			Status:  CheckFail,
			Summary: fmt.Sprintf("unable to read daemon config %q", trimmed),
			Detail:  err.Error(),
		}
	}
	cfg, err := config.ParseDaemonConfig(raw)
	if err != nil {
		return config.DaemonConfig{}, DoctorCheck{
			Name:    "config_parse",
			Status:  CheckFail,
			Summary: fmt.Sprintf("invalid daemon config %q", trimmed),
			Detail:  err.Error(),
		}
	}
	return cfg, DoctorCheck{
		Name:    "config_parse",
		Status:  CheckPass,
		Summary: fmt.Sprintf("parsed %s cleanly (version=%d, enrolled_repos=%d)", trimmed, cfg.Version, len(cfg.EnrolledRepos)),
	}
}

func checkDockerdNative(ctx context.Context, cfg config.DaemonConfig, probes DoctorProbes) (DoctorCheck, agentruntime.DockerHostInfo, bool) {
	bridgeCfg, err := agentruntime.BridgeConfigFromLLMProxy(cfg.LLMProxy)
	if err != nil {
		bridgeCfg = agentruntime.DefaultBridgeConfig()
	}
	bridgeCfg.DockerEndpoint = probes.DockerEndpoint
	bridgeCfg.MountInfoReader = probes.MountInfoReader

	reconciler, err := agentruntime.NewBridgeReconciler(probes.CommandRunner, bridgeCfg)
	if err != nil {
		return DoctorCheck{
			Name:    "dockerd_native",
			Status:  CheckFail,
			Summary: "unable to initialize Docker bridge inspector",
			Detail:  err.Error(),
		}, agentruntime.DockerHostInfo{}, false
	}

	hostInfo, err := reconciler.InspectHost(ctx)
	if err != nil {
		return DoctorCheck{
			Name:    "dockerd_native",
			Status:  CheckFail,
			Summary: "native Linux/WSL2 dockerd check failed (Docker Desktop VM sockets unsupported)",
			Detail:  err.Error(),
		}, agentruntime.DockerHostInfo{}, false
	}

	return evaluateDockerHostRuntimes(cfg, hostInfo), hostInfo, true
}

func evaluateDockerHostRuntimes(cfg config.DaemonConfig, info agentruntime.DockerHostInfo) DoctorCheck {
	detail := fmt.Sprintf("os=%q kernel=%q server=%s driver=%s runtimes=%v",
		info.OperatingSystem, info.KernelVersion, info.ServerVersion, info.Driver, info.Runtimes)

	if cfg.Sandbox.WriterRuntime == "runsc" && !info.HasRuntime("runsc") {
		return DoctorCheck{
			Name:    "dockerd_native",
			Status:  CheckFail,
			Summary: "sandbox.writer_runtime is runsc, but runsc runtime is not registered in dockerd",
			Detail:  detail,
		}
	}
	if cfg.Sandbox.PathARuntime == "runsc" && !info.HasRuntime("runsc") {
		if cfg.GitHub.AllowPublicRepos {
			return DoctorCheck{
				Name:    "dockerd_native",
				Status:  CheckFail,
				Summary: "github.allow_public_repos requires runsc runtime for sandbox.path_a_runtime, but runsc is missing",
				Detail:  detail,
			}
		}
		return DoctorCheck{
			Name:    "dockerd_native",
			Status:  CheckWarn,
			Summary: "native Linux dockerd verified; runsc runtime not registered (needed before enabling public-repo Path A)",
			Detail:  detail,
		}
	}
	if isOverlayDriver(info.Driver) && !info.SupportsDType {
		return DoctorCheck{
			Name:    "dockerd_native",
			Status:  CheckWarn,
			Summary: fmt.Sprintf("native Linux dockerd verified, but %s backing filesystem does not report d_type=true", info.Driver),
			Detail:  detail,
		}
	}
	return DoctorCheck{
		Name:    "dockerd_native",
		Status:  CheckPass,
		Summary: fmt.Sprintf("native Linux dockerd verified (%s, Docker %s, driver=%s)", info.OperatingSystem, info.ServerVersion, info.Driver),
		Detail:  detail,
	}
}

func isOverlayDriver(driver string) bool {
	d := strings.ToLower(strings.TrimSpace(driver))
	return d == "overlay2" || d == "overlayfs"
}

func checkDualBridgeBindability(ctx context.Context, cfg config.DaemonConfig, probes DoctorProbes) DoctorCheck {
	if cfg.LLMProxy.EffectiveTransportMode() == config.LLMProxyTransportContainerizedHostGateway {
		wAddr, uAddr, _, _, err := llmproxy.ResolveProxyTransport(cfg.LLMProxy)
		if err != nil {
			return DoctorCheck{
				Name:    "dual_bridge_bind",
				Status:  CheckFail,
				Summary: "containerized_host_gateway listener configuration failed validation",
				Detail:  err.Error(),
			}
		}
		return summarizeBridgeBindProbes(wAddr, probes.ProbeTCPBind(ctx, wAddr), uAddr, probes.ProbeTCPBind(ctx, uAddr))
	}

	bridgeCfg, err := agentruntime.BridgeConfigFromLLMProxy(cfg.LLMProxy)
	if err != nil {
		return DoctorCheck{
			Name:    "dual_bridge_bind",
			Status:  CheckFail,
			Summary: "dual --internal bridge topology configuration is invalid",
			Detail:  err.Error(),
		}
	}

	writerAddr := resolveBridgeListenAddr(cfg.LLMProxy.WriterListenAddr, bridgeCfg.Writer.Gateway)
	untrustedAddr := resolveBridgeListenAddr(cfg.LLMProxy.UntrustedListenAddr, bridgeCfg.Untrusted.Gateway)
	if err := validateDistinctBridgeAddresses(writerAddr, bridgeCfg.Writer.Subnet, untrustedAddr, bridgeCfg.Untrusted.Subnet); err != nil {
		return DoctorCheck{
			Name:    "dual_bridge_bind",
			Status:  CheckFail,
			Summary: "dual bridge listen addresses failed validation",
			Detail:  err.Error(),
		}
	}

	wErr := probes.ProbeTCPBind(ctx, writerAddr)
	uErr := probes.ProbeTCPBind(ctx, untrustedAddr)
	return summarizeBridgeBindProbes(writerAddr, wErr, untrustedAddr, uErr)
}

func resolveBridgeListenAddr(configured, gateway string) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		return trimmed
	}
	return net.JoinHostPort(gateway, defaultLLMProxyPort)
}

func validateDistinctBridgeAddresses(writerAddr, writerSubnet, untrustedAddr, untrustedSubnet string) error {
	wAP, err := validateSingleBridgeAddr("llm_proxy.writer_listen_addr", writerAddr, writerSubnet)
	if err != nil {
		return err
	}
	uAP, err := validateSingleBridgeAddr("llm_proxy.untrusted_listen_addr", untrustedAddr, untrustedSubnet)
	if err != nil {
		return err
	}
	if wAP == uAP {
		return fmt.Errorf("writer and untrusted listen addresses must differ (%s)", wAP.String())
	}
	return nil
}

func validateSingleBridgeAddr(field, addr, subnet string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(addr))
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%s %q invalid host:port: %w", field, addr, err)
	}
	if !ap.Addr().Is4() || ap.Addr().IsUnspecified() || ap.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("%s %q must specify a non-unspecified IPv4 address and non-zero port", field, addr)
	}
	prefix, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("invalid subnet %q: %w", subnet, err)
	}
	if !prefix.Contains(ap.Addr()) {
		return netip.AddrPort{}, fmt.Errorf("%s IP %s lies outside bridge subnet %s", field, ap.Addr(), prefix)
	}
	return ap, nil
}

func summarizeBridgeBindProbes(writerAddr string, wErr error, untrustedAddr string, uErr error) DoctorCheck {
	if wErr == nil && uErr == nil {
		return DoctorCheck{
			Name:    "dual_bridge_bind",
			Status:  CheckPass,
			Summary: fmt.Sprintf("TCP bind probes succeeded on writer (%s) and untrusted (%s) bridges", writerAddr, untrustedAddr),
		}
	}

	wNotAvail := errors.Is(wErr, syscall.EADDRNOTAVAIL)
	uNotAvail := errors.Is(uErr, syscall.EADDRNOTAVAIL)
	wHardFail := wErr != nil && !wNotAvail
	uHardFail := uErr != nil && !uNotAvail

	detail := fmt.Sprintf("writer(%s)=%v; untrusted(%s)=%v", writerAddr, errLabel(wErr), untrustedAddr, errLabel(uErr))
	if wHardFail || uHardFail {
		return DoctorCheck{
			Name:    "dual_bridge_bind",
			Status:  CheckFail,
			Summary: "TCP bind probe failed on dual --internal bridge listener address",
			Detail:  detail,
		}
	}
	return DoctorCheck{
		Name:    "dual_bridge_bind",
		Status:  CheckWarn,
		Summary: "bridge gateway IP(s) not yet assigned on host; bridges are reconciled on factoryd startup",
		Detail:  detail,
	}
}

func errLabel(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

func checkHostMemory(cfg config.DaemonConfig, opts DoctorOptions, probes DoctorProbes) DoctorCheck {
	memRaw, err := probes.MemInfoReader()
	if err != nil {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: "unable to read host /proc/meminfo",
			Detail:  err.Error(),
		}
	}
	memTotal, memAvail, err := parseProcMemInfo(memRaw)
	if err != nil {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: "unable to parse host memory from /proc/meminfo",
			Detail:  err.Error(),
		}
	}

	memLimitStr := strings.TrimSpace(opts.ContainerMemoryLimit)
	if memLimitStr == "" {
		memLimitStr = config.DefaultRepoConfig().Sandbox.MemoryLimit
	}
	perContainer, err := parseMemoryLimitBytes(memLimitStr)
	if err != nil {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: fmt.Sprintf("invalid sandbox memory_limit %q", memLimitStr),
			Detail:  err.Error(),
		}
	}

	containers := cfg.Concurrency.MaxActiveContainers
	if containers < 1 {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: fmt.Sprintf("concurrency.max_active_containers must be >= 1, got %d", containers),
		}
	}
	if uint64(containers) > math.MaxUint64/perContainer {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: "container memory requirement overflows uint64",
		}
	}
	required := uint64(containers) * perContainer
	recommended := required + required/4

	detail := formatMemoryDetail(memTotal, memAvail, containers, memLimitStr, required, recommended)
	if memTotal < required {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckFail,
			Summary: fmt.Sprintf("host RAM (%s) is below %d * %s (%s)", formatGiB(memTotal), containers, memLimitStr, formatGiB(required)),
			Detail:  detail,
		}
	}
	if memTotal < recommended {
		return DoctorCheck{
			Name:    "host_memory",
			Status:  CheckWarn,
			Summary: fmt.Sprintf("host RAM (%s) meets %d * %s (%s) with <25%% OS/Postgres headroom", formatGiB(memTotal), containers, memLimitStr, formatGiB(required)),
			Detail:  detail,
		}
	}
	return DoctorCheck{
		Name:    "host_memory",
		Status:  CheckPass,
		Summary: fmt.Sprintf("host RAM (%s) comfortably covers %d * %s (%s)", formatGiB(memTotal), containers, memLimitStr, formatGiB(required)),
		Detail:  detail,
	}
}

func formatMemoryDetail(total, avail uint64, containers int, limitStr string, required, recommended uint64) string {
	base := fmt.Sprintf("mem_total=%s required=%s (%d * %s) recommended_with_headroom=%s",
		formatGiB(total), formatGiB(required), containers, limitStr, formatGiB(recommended))
	if avail > 0 {
		return base + " mem_available=" + formatGiB(avail)
	}
	return base
}

func parseProcMemInfo(raw []byte) (totalBytes, availBytes uint64, err error) {
	var foundTotal bool
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		if key != "MemTotal" && key != "MemAvailable" {
			continue
		}
		unit := ""
		if len(fields) >= 3 {
			unit = fields[2]
		}
		val, parseErr := parseMemInfoValue(fields[1], unit)
		if parseErr != nil {
			if key == "MemTotal" {
				return 0, 0, parseErr
			}
			continue
		}
		if key == "MemTotal" {
			totalBytes = val
			foundTotal = true
		} else {
			availBytes = val
		}
	}
	if !foundTotal || totalBytes == 0 {
		return 0, 0, errors.New("MemTotal missing or zero in /proc/meminfo")
	}
	return totalBytes, availBytes, nil
}

func parseMemInfoValue(numStr, unit string) (uint64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(numStr), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse meminfo number %q: %w", numStr, err)
	}
	mult, err := memoryUnitMultiplier(unit)
	if err != nil {
		return 0, err
	}
	if n > math.MaxUint64/mult {
		return 0, errors.New("meminfo byte count overflow")
	}
	return n * mult, nil
}

func parseMemoryLimitBytes(raw string) (uint64, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return 0, errors.New("memory limit must not be empty")
	}
	split := 0
	for split < len(trimmed) && trimmed[split] >= '0' && trimmed[split] <= '9' {
		split++
	}
	if split == 0 {
		return 0, fmt.Errorf("missing numeric prefix in %q", raw)
	}
	n, err := strconv.ParseUint(trimmed[:split], 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid memory limit %q", raw)
	}
	mult, err := memoryUnitMultiplier(trimmed[split:])
	if err != nil {
		return 0, fmt.Errorf("invalid memory unit in %q: %w", raw, err)
	}
	if n > math.MaxUint64/mult {
		return 0, fmt.Errorf("memory limit %q overflows uint64", raw)
	}
	return n * mult, nil
}

func memoryUnitMultiplier(unit string) (uint64, error) {
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "", "b":
		return 1, nil
	case "k", "kb", "ki", "kib":
		return kibBytes, nil
	case "m", "mb", "mi", "mib":
		return mibBytes, nil
	case "g", "gb", "gi", "gib":
		return gibBytes, nil
	default:
		return 0, fmt.Errorf("unsupported unit %q", unit)
	}
}

func formatGiB(bytes uint64) string {
	return fmt.Sprintf("%.2f GiB", float64(bytes)/float64(gibBytes))
}

type hostPermTarget struct {
	label string
	path  string
}

func checkHostSecretPermissions(cfg config.DaemonConfig, opts DoctorOptions, probes DoctorProbes) DoctorCheck {
	targets, warnNotes := collectHostPermTargets(cfg, opts)
	worst := CheckPass
	var details []string

	for _, target := range targets {
		status, msg := inspectFileMode0600(target.label, target.path, probes.StatPath)
		details = append(details, msg)
		worst = worseStatus(worst, status)
	}
	if len(warnNotes) > 0 {
		worst = worseStatus(worst, CheckWarn)
		details = append(details, warnNotes...)
	}

	joined := strings.Join(details, "; ")
	switch worst {
	case CheckFail:
		return DoctorCheck{
			Name:    "host_secret_permissions",
			Status:  CheckFail,
			Summary: "host credential file permission check failed (0600 required)",
			Detail:  joined,
		}
	case CheckWarn:
		return DoctorCheck{
			Name:    "host_secret_permissions",
			Status:  CheckWarn,
			Summary: "host credential check passed with warnings",
			Detail:  joined,
		}
	case CheckPass:
		return DoctorCheck{
			Name:    "host_secret_permissions",
			Status:  CheckPass,
			Summary: "all configured host credential files enforce 0600 permissions",
			Detail:  joined,
		}
	default:
		return DoctorCheck{
			Name:    "host_secret_permissions",
			Status:  CheckFail,
			Summary: "unexpected permission status",
			Detail:  joined,
		}
	}
}

func collectHostPermTargets(cfg config.DaemonConfig, opts DoctorOptions) ([]hostPermTarget, []string) {
	var targets []hostPermTarget
	var warns []string

	if cfg.GitHub.AuthMode == "app" {
		targets = append(targets, hostPermTarget{label: "github.private_key_path", path: cfg.GitHub.PrivateKeyPath})
	} else {
		warns = append(warns, "github.auth_mode is pat (restricted to dry_run/dev; live repos require auth_mode: app)")
	}
	if cfg.GitHub.CommitSigning.Enabled {
		targets = append(targets, hostPermTarget{label: "github.commit_signing.key_path", path: cfg.GitHub.CommitSigning.KeyPath})
	}
	if envPath := strings.TrimSpace(opts.EnvFile); envPath != "" {
		targets = append(targets, hostPermTarget{label: "env_file", path: envPath})
	}
	return targets, warns
}

func inspectFileMode0600(label, filePath string, statFn func(string) (os.FileInfo, error)) (CheckStatus, string) {
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return CheckFail, fmt.Sprintf("%s path is empty", label)
	}
	info, err := statFn(trimmed)
	if err != nil {
		return CheckFail, fmt.Sprintf("%s (%s): %v", label, trimmed, err)
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return CheckFail, fmt.Sprintf("%s (%s): must be a regular file, not a symlink", label, trimmed)
	}
	if !mode.IsRegular() {
		return CheckFail, fmt.Sprintf("%s (%s): must be a regular file", label, trimmed)
	}
	perm := mode.Perm()
	if perm == expectedSecretFilePerm {
		return CheckPass, fmt.Sprintf("%s (%s): mode 0600 ok", label, trimmed)
	}
	if perm == stricterReadOnlyFilePerm {
		return CheckWarn, fmt.Sprintf("%s (%s): mode 0400 (recommended 0600)", label, trimmed)
	}
	return CheckFail, fmt.Sprintf("%s (%s): mode %04o is insecure or invalid (must be 0600)", label, trimmed, perm)
}

func worseStatus(a, b CheckStatus) CheckStatus {
	if statusRank(b) > statusRank(a) {
		return b
	}
	return a
}

func statusRank(s CheckStatus) int {
	switch s {
	case CheckPass:
		return 0
	case CheckWarn:
		return 1
	case CheckFail:
		return 2
	default:
		return 2
	}
}

func checkAllowPublicRepos(cfg config.DaemonConfig, hostInfo agentruntime.DockerHostInfo, hostOK bool) DoctorCheck {
	if !cfg.GitHub.AllowPublicRepos {
		return DoctorCheck{
			Name:    "github_allow_public_repos",
			Status:  CheckPass,
			Summary: "github.allow_public_repos is false (fail-closed on public repositories)",
		}
	}
	rt := strings.ToLower(strings.TrimSpace(cfg.Sandbox.PathARuntime))
	if rt != "runsc" && rt != "rootless" {
		return DoctorCheck{
			Name:    "github_allow_public_repos",
			Status:  CheckFail,
			Summary: fmt.Sprintf("github.allow_public_repos is true while sandbox.path_a_runtime is %q (must be runsc or rootless)", cfg.Sandbox.PathARuntime),
		}
	}
	if hostOK && rt == "runsc" && !hostInfo.HasRuntime("runsc") {
		return DoctorCheck{
			Name:    "github_allow_public_repos",
			Status:  CheckFail,
			Summary: "github.allow_public_repos is true with path_a_runtime=runsc, but runsc is unavailable on dockerd",
		}
	}
	return DoctorCheck{
		Name:    "github_allow_public_repos",
		Status:  CheckWarn,
		Summary: fmt.Sprintf("github.allow_public_repos is true (path_a_runtime=%s); ensure Public-Repo Hardening (Tasks 6.3a-6.3b) is active", cfg.Sandbox.PathARuntime),
	}
}

type procMountEntry struct {
	source     string
	mountPoint string
	fsType     string
	options    string
}

func checkDataDirFilesystem(cfg config.DaemonConfig, probes DoctorProbes) DoctorCheck {
	rawDir := strings.TrimSpace(cfg.DataDir)
	if rawDir == "" {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckFail,
			Summary: "data_dir must not be empty",
		}
	}
	cleanDir := filepath.Clean(rawDir)
	if absDir, err := filepath.Abs(cleanDir); err == nil {
		cleanDir = absDir
	}
	resolvedDir := cleanDir
	if r, err := probes.EvalSymlinks(cleanDir); err == nil && strings.TrimSpace(r) != "" {
		resolvedDir = filepath.Clean(r)
	}

	if isWSLWindowsDrivePath(cleanDir) || isWSLWindowsDrivePath(resolvedDir) {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckFail,
			Summary: fmt.Sprintf("data_dir %q resides under Windows /mnt/c mount (must use native Linux ext4)", rawDir),
			Detail:  fmt.Sprintf("cleaned=%s resolved=%s", cleanDir, resolvedDir),
		}
	}

	mountRaw, err := probes.MountInfoReader()
	if err != nil {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckFail,
			Summary: "unable to inspect /proc/mounts for data_dir filesystem check",
			Detail:  err.Error(),
		}
	}
	mount, found := findLongestMountMatch(resolvedDir, parseProcMounts(mountRaw))
	if !found {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckFail,
			Summary: fmt.Sprintf("could not match data_dir %q to any /proc/mounts entry", resolvedDir),
		}
	}
	return evaluateDataDirMount(rawDir, resolvedDir, mount)
}

func evaluateDataDirMount(rawDir, resolvedDir string, mount procMountEntry) DoctorCheck {
	detail := fmt.Sprintf("path=%s resolved=%s mount=%s fstype=%s source=%s",
		rawDir, resolvedDir, mount.mountPoint, mount.fsType, mount.source)

	if isWindowsBackedMount(mount) {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckFail,
			Summary: fmt.Sprintf("data_dir %q uses Windows/network filesystem %q (%s); native Linux ext4 is required", rawDir, mount.fsType, mount.mountPoint),
			Detail:  detail,
		}
	}
	if strings.EqualFold(mount.fsType, "ext4") {
		return DoctorCheck{
			Name:    "data_dir_filesystem",
			Status:  CheckPass,
			Summary: fmt.Sprintf("data_dir %q is on native Linux ext4 (%s)", rawDir, mount.mountPoint),
			Detail:  detail,
		}
	}
	return DoctorCheck{
		Name:    "data_dir_filesystem",
		Status:  CheckWarn,
		Summary: fmt.Sprintf("data_dir %q is on %s (%s); native Linux ext4 is recommended", rawDir, mount.fsType, mount.mountPoint),
		Detail:  detail,
	}
}

func isWSLWindowsDrivePath(p string) bool {
	lower := strings.ToLower(filepath.Clean(p))
	return lower == "/mnt/c" || strings.HasPrefix(lower, "/mnt/c/")
}

func isWindowsBackedMount(m procMountEntry) bool {
	fsLower := strings.ToLower(strings.TrimSpace(m.fsType))
	optsLower := strings.ToLower(m.options)
	srcLower := strings.ToLower(m.source)

	switch fsLower {
	case "drvfs", "fuse.drvfs", "cifs", "smb3", "smbfs", "ntfs", "ntfs3", "vfat", "fuseblk":
		return true
	case "9p":
		return strings.Contains(optsLower, "drvfs") ||
			strings.Contains(srcLower, "drvfs") ||
			strings.Contains(srcLower, ":\\") ||
			isWSLWindowsDrivePath(m.mountPoint)
	default:
		return strings.Contains(optsLower, "aname=drvfs")
	}
}

func parseProcMounts(raw []byte) []procMountEntry {
	var out []procMountEntry
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		out = append(out, procMountEntry{
			source:     unescapeProcMountField(fields[0]),
			mountPoint: unescapeProcMountField(fields[1]),
			fsType:     fields[2],
			options:    fields[3],
		})
	}
	return out
}

func unescapeProcMountField(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func findLongestMountMatch(target string, mounts []procMountEntry) (procMountEntry, bool) {
	bestLen := -1
	var best procMountEntry
	found := false
	for _, m := range mounts {
		if !pathUnderMount(target, m.mountPoint) {
			continue
		}
		cleanMount := filepath.Clean(m.mountPoint)
		if !found || len(cleanMount) > bestLen {
			bestLen = len(cleanMount)
			best = m
			found = true
		}
	}
	return best, found
}

func pathUnderMount(target, mountPoint string) bool {
	cleanTarget := filepath.Clean(target)
	cleanMount := filepath.Clean(mountPoint)
	if cleanMount == "/" {
		return strings.HasPrefix(cleanTarget, "/")
	}
	return cleanTarget == cleanMount || strings.HasPrefix(cleanTarget, cleanMount+"/")
}

func defaultProbeTCPBind(ctx context.Context, addr string) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return ln.Close()
}

func readProcFile(name string) ([]byte, error) {
	root, err := os.OpenRoot("/proc")
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

func readHostFile(filePath string) ([]byte, error) {
	clean := filepath.Clean(strings.TrimSpace(filePath))
	if clean == "" || clean == "." {
		return nil, errors.New("file path must not be empty")
	}
	absPath, err := filepath.Abs(clean)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(absPath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(filepath.Base(absPath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxHostConfigFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxHostConfigFileBytes {
		return nil, fmt.Errorf("file %q exceeds %d bytes", filePath, maxHostConfigFileBytes)
	}
	return data, nil
}

func evalPathOrAncestor(target string) (string, error) {
	clean := filepath.Clean(target)
	if clean == "" || clean == "." {
		return clean, nil
	}
	var tail []string
	cur := clean
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			parts = append(parts, tail...)
			return filepath.Join(parts...), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, err
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}
