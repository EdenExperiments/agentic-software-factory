package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const validDoctorConfigYAML = `
version: 1
data_dir: "/var/lib/factoryd"
postgres:
  migrator_url_env: "FACTORYD_MIGRATOR_DSN"
  factory_url_env: "FACTORYD_FACTORY_DSN"
  review_url_env: "FACTORYD_REVIEW_DSN"
  ops_url_env: "FACTORYD_OPS_DSN"
github:
  auth_mode: app
  app_id: 123456
  private_key_path: "/etc/factoryd/github-app.pem"
  allow_public_repos: false
  commit_signing:
    enabled: false
    format: "ssh"
    key_path: ""
  webhook:
    enabled: false
    listen_addr: "127.0.0.1:8081"
    secret_env: "FACTORYD_WEBHOOK_SECRET"
ops:
  listen_addr: "127.0.0.1:8080"
  bearer_token_env: "FACTORYD_OPS_TOKEN"
llm_proxy:
  writer_subnet: "10.200.28.0/24"
  writer_listen_addr: "10.200.28.1:18080"
  writer_docker_network: "factory_writer_net"
  untrusted_subnet: "10.200.29.0/24"
  untrusted_listen_addr: "10.200.29.1:18080"
  untrusted_docker_network: "factory_untrusted_net"
  allowed_endpoints:
    - "/v1/messages"
  providers:
    anthropic:
      base_url: "https://api.anthropic.com"
      api_key_env: "ANTHROPIC_API_KEY"
models:
  aliases:
    standard: "anthropic/claude-sonnet-4-6"
  pricing_usd_per_1m:
    "anthropic/claude-sonnet-4-6": { input: 3.0, output: 15.0, cache_read: 0.3, cache_write: 3.75 }
budgets:
  global_max_cost_usd_per_day: 50.00
  default_repo_max_cost_usd_per_day: 25.00
  default_max_cost_usd_per_task:
    low: 2.00
    medium: 5.00
    high: 12.00
  default_external_pr_max_cost_usd_per_day: 10.00
  default_external_pr_max_reviews_per_hour: 10
  reservation_ttl: "30m"
concurrency:
  max_active_containers: 2
  per_repo_max_active: 1
  lanes:
    writer: 1
    reviewer: 2
    pr_review: 1
    critic: 2
    intake: 1
    revise: 1
    ci_fix: 1
    rebase: 1
sandbox:
  writer_runtime: "docker"
  path_a_runtime: "runsc"
  allowed_image_prefixes:
    - "ghcr.io/your-org/factory-sandbox-"
  require_digest_pinning: true
retention:
  artifacts_ttl: "720h"
  clones_ttl: "24h"
  sessions_ttl: "168h"
  river_jobs_ttl: "720h"
  unused_cache_volumes_ttl: "168h"
enrolled_repos:
  - owner: "your-org"
    name: "your-repo"
    enabled: true
    max_cost_usd_per_day: 25.00
    active_poll_interval: "10s"
    idle_poll_interval: "45s"
`

type fakeCommandRunner struct {
	fn func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func (f fakeCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return f.fn(ctx, name, args...)
}

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 128 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Unix(0, 0).UTC() }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func nativeDockerInfoPayload(osName, kernel, dType string, runtimes map[string]any) []byte {
	payload := map[string]any{
		"ServerVersion":   "27.5.1",
		"Name":            "wsl2-ubuntu",
		"OSType":          "linux",
		"OperatingSystem": osName,
		"KernelVersion":   kernel,
		"Driver":          "overlay2",
		"DriverStatus": [][2]string{
			{"Backing Filesystem", "extfs"},
			{"Supports d_type", dType},
		},
		"DockerRootDir": "/var/lib/docker",
		"Runtimes":      runtimes,
		"Plugins": map[string]any{
			"Network": []string{"bridge", "host", "null"},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func healthyDoctorFixture(yamlBody string) (DoctorOptions, DoctorProbes) {
	if yamlBody == "" {
		yamlBody = validDoctorConfigYAML
	}
	files := map[string]fakeFileInfo{
		"/etc/factoryd/github-app.pem": {name: "github-app.pem", mode: 0o600},
		"/etc/factoryd/factoryd.env":   {name: "factoryd.env", mode: 0o600},
		"/etc/factoryd/signing.key":    {name: "signing.key", mode: 0o600},
	}
	probes := DoctorProbes{
		CommandRunner: fakeCommandRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return nativeDockerInfoPayload(
					"Ubuntu 24.04.1 LTS",
					"5.15.167.4-microsoft-standard-WSL2",
					"true",
					map[string]any{
						"runc":  map[string]any{"path": "runc"},
						"runsc": map[string]any{"path": "/usr/local/bin/runsc"},
					},
				), nil
			},
		},
		MountInfoReader: func() ([]byte, error) {
			return []byte("/dev/sdc / ext4 rw,relatime 0 0\n/dev/sdd /var/lib/factoryd ext4 rw,relatime 0 0\n"), nil
		},
		MemInfoReader: func() ([]byte, error) {
			return []byte("MemTotal:       16777216 kB\nMemAvailable:   12582912 kB\n"), nil
		},
		StatPath: func(path string) (os.FileInfo, error) {
			if fi, ok := files[path]; ok {
				return fi, nil
			}
			return nil, os.ErrNotExist
		},
		EvalSymlinks: func(path string) (string, error) {
			return path, nil
		},
		ProbeTCPBind: func(_ context.Context, _ string) error {
			return nil
		},
		ReadFile: func(_ string) ([]byte, error) {
			return []byte(yamlBody), nil
		},
		Getenv: func(_ string) string {
			return ""
		},
	}
	opts := DoctorOptions{
		ConfigPath: "/etc/factoryd/factoryd.yaml",
		EnvFile:    "/etc/factoryd/factoryd.env",
	}
	return opts, probes
}

func findCheck(t *testing.T, report DoctorReport, name string) DoctorCheck {
	t.Helper()
	for _, chk := range report.Checks {
		if chk.Name == name {
			return chk
		}
	}
	t.Fatalf("missing check %q in report %+v", name, report.Checks)
	return DoctorCheck{}
}

func assertCheckStatus(t *testing.T, report DoctorReport, name string, want CheckStatus) {
	t.Helper()
	chk := findCheck(t, report, name)
	if chk.Status != want {
		t.Fatalf("check %q status = %s, want %s (summary=%q detail=%q)", name, chk.Status, want, chk.Summary, chk.Detail)
	}
}

func TestDoctorAllPass(t *testing.T) {
	t.Parallel()

	opts, probes := healthyDoctorFixture("")
	report := RunDoctor(context.Background(), opts, probes)
	if !report.OK || report.Failed != 0 || report.Warned != 0 || report.Passed != 7 {
		t.Fatalf("expected all 7 checks PASS, got %+v", report)
	}

	expectedChecks := []string{
		"config_parse",
		"dockerd_native",
		"dual_bridge_bind",
		"host_memory",
		"host_secret_permissions",
		"github_allow_public_repos",
		"data_dir_filesystem",
	}
	for _, name := range expectedChecks {
		assertCheckStatus(t, report, name, CheckPass)
	}

	rendered := FormatDoctorReportText(report)
	if !strings.Contains(rendered, "[PASS] dockerd_native:") || !strings.Contains(rendered, "Summary: 7 passed, 0 warned, 0 failed") {
		t.Fatalf("unexpected formatted report:\n%s", rendered)
	}
}

func TestDoctorConfigErrors(t *testing.T) {
	t.Parallel()

	_, probes := healthyDoctorFixture("")
	repMissing := RunDoctor(context.Background(), DoctorOptions{ConfigPath: ""}, probes)
	if repMissing.OK || repMissing.Failed != 1 {
		t.Fatalf("expected config failure for empty path, got %+v", repMissing)
	}
	assertCheckStatus(t, repMissing, "config_parse", CheckFail)

	probes.ReadFile = func(_ string) ([]byte, error) {
		return nil, os.ErrNotExist
	}
	repReadErr := RunDoctor(context.Background(), DoctorOptions{ConfigPath: "/missing.yaml"}, probes)
	if repReadErr.OK || repReadErr.Failed != 1 {
		t.Fatalf("expected read error failure, got %+v", repReadErr)
	}
	assertCheckStatus(t, repReadErr, "config_parse", CheckFail)

	probes.ReadFile = func(_ string) ([]byte, error) {
		return []byte("version: 1\nunknown_field: true\n"), nil
	}
	repInvalid := RunDoctor(context.Background(), DoctorOptions{ConfigPath: "/invalid.yaml"}, probes)
	if repInvalid.OK || repInvalid.Failed != 1 {
		t.Fatalf("expected parse failure for invalid yaml, got %+v", repInvalid)
	}
	assertCheckStatus(t, repInvalid, "config_parse", CheckFail)
}

func TestDoctorDockerdBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mutateYAML func(string) string
		endpoint   string
		dockerInfo func() ([]byte, error)
		wantStatus CheckStatus
	}{
		{
			name:     "docker_desktop_socket_env_fails",
			endpoint: "unix:///mnt/wsl/docker-desktop/shared-sockets/guest-services/docker.sock",
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Ubuntu 24.04.1 LTS", "5.15.0", "true", map[string]any{"runc": map[string]any{}, "runsc": map[string]any{}}), nil
			},
			wantStatus: CheckFail,
		},
		{
			name: "docker_desktop_os_fails",
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Docker Desktop", "6.6.12-linuxkit", "true", map[string]any{"runc": map[string]any{}}), nil
			},
			wantStatus: CheckFail,
		},
		{
			name: "docker_cmd_error_fails",
			dockerInfo: func() ([]byte, error) {
				return nil, errors.New("Cannot connect to the Docker daemon")
			},
			wantStatus: CheckFail,
		},
		{
			name: "writer_runsc_missing_fails",
			mutateYAML: func(s string) string {
				return strings.Replace(s, `writer_runtime: "docker"`, `writer_runtime: "runsc"`, 1)
			},
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Ubuntu 24.04.1 LTS", "5.15.0", "true", map[string]any{"runc": map[string]any{}}), nil
			},
			wantStatus: CheckFail,
		},
		{
			name: "public_repos_runsc_missing_fails",
			mutateYAML: func(s string) string {
				return strings.Replace(s, "allow_public_repos: false", "allow_public_repos: true", 1)
			},
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Ubuntu 24.04.1 LTS", "5.15.0", "true", map[string]any{"runc": map[string]any{}}), nil
			},
			wantStatus: CheckFail,
		},
		{
			name: "private_baseline_missing_runsc_warns",
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Ubuntu 24.04.1 LTS", "5.15.0", "true", map[string]any{"runc": map[string]any{}}), nil
			},
			wantStatus: CheckWarn,
		},
		{
			name: "overlay2_without_dtype_warns",
			dockerInfo: func() ([]byte, error) {
				return nativeDockerInfoPayload("Ubuntu 24.04.1 LTS", "5.15.0", "false", map[string]any{"runc": map[string]any{}, "runsc": map[string]any{}}), nil
			},
			wantStatus: CheckWarn,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgYAML := validDoctorConfigYAML
			if tc.mutateYAML != nil {
				cfgYAML = tc.mutateYAML(cfgYAML)
			}
			opts, probes := healthyDoctorFixture(cfgYAML)
			probes.DockerEndpoint = tc.endpoint
			probes.CommandRunner = fakeCommandRunner{
				fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
					return tc.dockerInfo()
				},
			}
			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "dockerd_native", tc.wantStatus)
		})
	}
}

func TestDoctorDualBridgeBindBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mutateYAML func(string) string
		probeErr   func(addr string) error
		wantStatus CheckStatus
	}{
		{
			name: "both_bindable_pass",
			probeErr: func(_ string) error {
				return nil
			},
			wantStatus: CheckPass,
		},
		{
			name: "addr_not_avail_warns",
			probeErr: func(_ string) error {
				return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EADDRNOTAVAIL)}
			},
			wantStatus: CheckWarn,
		},
		{
			name: "permission_denied_fails",
			probeErr: func(addr string) error {
				if strings.HasPrefix(addr, "10.200.29.1:") {
					return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EACCES)}
				}
				return nil
			},
			wantStatus: CheckFail,
		},
		{
			name: "hard_error_beats_addr_not_avail",
			probeErr: func(addr string) error {
				if strings.HasPrefix(addr, "10.200.28.1:") {
					return syscall.EADDRNOTAVAIL
				}
				return syscall.EADDRINUSE
			},
			wantStatus: CheckFail,
		},
		{
			name: "unspecified_writer_addr_fails",
			mutateYAML: func(s string) string {
				return strings.Replace(s, `writer_listen_addr: "10.200.28.1:18080"`, `writer_listen_addr: "0.0.0.0:18080"`, 1)
			},
			wantStatus: CheckFail,
		},
		{
			name: "outside_subnet_untrusted_addr_fails",
			mutateYAML: func(s string) string {
				return strings.Replace(s, `untrusted_listen_addr: "10.200.29.1:18080"`, `untrusted_listen_addr: "127.0.0.1:18080"`, 1)
			},
			wantStatus: CheckFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgYAML := validDoctorConfigYAML
			if tc.mutateYAML != nil {
				cfgYAML = tc.mutateYAML(cfgYAML)
			}
			opts, probes := healthyDoctorFixture(cfgYAML)
			if tc.probeErr != nil {
				probes.ProbeTCPBind = func(_ context.Context, addr string) error {
					return tc.probeErr(addr)
				}
			}
			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "dual_bridge_bind", tc.wantStatus)
		})
	}
}

func TestDoctorHostMemoryBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		memLimit   string
		memInfo    string
		memReadErr error
		wantStatus CheckStatus
	}{
		{
			name:       "16GiB_for_2x4g_passes",
			memInfo:    "MemTotal:       16777216 kB\nMemAvailable:   12000000 kB\n",
			wantStatus: CheckPass,
		},
		{
			name:       "8GiB_for_2x4g_warns_low_headroom",
			memInfo:    "MemTotal:        8388608 kB\nMemAvailable:    6000000 kB\n",
			wantStatus: CheckWarn,
		},
		{
			name:       "4GiB_for_2x4g_fails",
			memInfo:    "MemTotal:        4194304 kB\n",
			wantStatus: CheckFail,
		},
		{
			name:       "custom_512m_passes_on_2GiB",
			memLimit:   "512m",
			memInfo:    "MemTotal:        2097152 kB\n",
			wantStatus: CheckPass,
		},
		{
			name:       "invalid_meminfo_fails",
			memInfo:    "MemAvailable: 1000 kB\n",
			wantStatus: CheckFail,
		},
		{
			name:       "unreadable_meminfo_fails",
			memReadErr: errors.New("proc unavailable"),
			wantStatus: CheckFail,
		},
		{
			name:       "invalid_memory_limit_fails",
			memLimit:   "invalid",
			memInfo:    "MemTotal:       16777216 kB\n",
			wantStatus: CheckFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts, probes := healthyDoctorFixture("")
			opts.ContainerMemoryLimit = tc.memLimit
			probes.MemInfoReader = func() ([]byte, error) {
				if tc.memReadErr != nil {
					return nil, tc.memReadErr
				}
				return []byte(tc.memInfo), nil
			}
			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "host_memory", tc.wantStatus)
		})
	}
}

func TestDoctorSecretPermissionsBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mutateYAML func(string) string
		envFile    string
		modes      map[string]fs.FileMode
		wantStatus CheckStatus
	}{
		{
			name:       "app_pem_and_env_0600_pass",
			envFile:    "/etc/factoryd/factoryd.env",
			wantStatus: CheckPass,
		},
		{
			name:    "app_pem_0400_warns",
			envFile: "/etc/factoryd/factoryd.env",
			modes: map[string]fs.FileMode{
				"/etc/factoryd/github-app.pem": 0o400,
			},
			wantStatus: CheckWarn,
		},
		{
			name:    "pat_mode_with_0600_env_warns",
			envFile: "/etc/factoryd/factoryd.env",
			mutateYAML: func(s string) string {
				return strings.Replace(s, "auth_mode: app", "auth_mode: pat", 1)
			},
			wantStatus: CheckWarn,
		},
		{
			name:    "app_pem_0644_fails",
			envFile: "/etc/factoryd/factoryd.env",
			modes: map[string]fs.FileMode{
				"/etc/factoryd/github-app.pem": 0o644,
			},
			wantStatus: CheckFail,
		},
		{
			name:    "env_file_0640_fails",
			envFile: "/etc/factoryd/factoryd.env",
			modes: map[string]fs.FileMode{
				"/etc/factoryd/factoryd.env": 0o640,
			},
			wantStatus: CheckFail,
		},
		{
			name:    "missing_env_file_fails",
			envFile: "/etc/factoryd/missing.env",
			modes: map[string]fs.FileMode{
				"/etc/factoryd/github-app.pem": 0o600,
			},
			wantStatus: CheckFail,
		},
		{
			name: "empty_private_key_path_fails",
			mutateYAML: func(s string) string {
				return strings.Replace(s, `private_key_path: "/etc/factoryd/github-app.pem"`, `private_key_path: ""`, 1)
			},
			wantStatus: CheckFail,
		},
		{
			name: "symlink_pem_fails",
			modes: map[string]fs.FileMode{
				"/etc/factoryd/github-app.pem": os.ModeSymlink | 0o600,
			},
			wantStatus: CheckFail,
		},
		{
			name: "commit_signing_key_0644_fails",
			mutateYAML: func(s string) string {
				s = strings.Replace(s, "enabled: false                 # Optional", "enabled: true", 1)
				s = strings.Replace(s, `    enabled: false
    format: "ssh"
    key_path: ""`, `    enabled: true
    format: "ssh"
    key_path: "/etc/factoryd/signing.key"`, 1)
				return s
			},
			modes: map[string]fs.FileMode{
				"/etc/factoryd/signing.key": 0o644,
			},
			wantStatus: CheckFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgYAML := validDoctorConfigYAML
			if tc.mutateYAML != nil {
				cfgYAML = tc.mutateYAML(cfgYAML)
			}
			opts, probes := healthyDoctorFixture(cfgYAML)
			opts.EnvFile = tc.envFile

			baseStat := probes.StatPath
			probes.StatPath = func(path string) (os.FileInfo, error) {
				if mode, ok := tc.modes[path]; ok {
					return fakeFileInfo{name: filepath.Base(path), mode: mode}, nil
				}
				return baseStat(path)
			}

			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "host_secret_permissions", tc.wantStatus)
		})
	}
}

func TestDoctorAllowPublicReposBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mutateYAML func(string) string
		wantStatus CheckStatus
	}{
		{
			name:       "false_passes",
			wantStatus: CheckPass,
		},
		{
			name: "true_with_runsc_warns",
			mutateYAML: func(s string) string {
				return strings.Replace(s, "allow_public_repos: false", "allow_public_repos: true", 1)
			},
			wantStatus: CheckWarn,
		},
		{
			name: "true_with_rootless_warns",
			mutateYAML: func(s string) string {
				s = strings.Replace(s, "allow_public_repos: false", "allow_public_repos: true", 1)
				return strings.Replace(s, `path_a_runtime: "runsc"`, `path_a_runtime: "rootless"`, 1)
			},
			wantStatus: CheckWarn,
		},
		{
			name: "true_with_docker_fails",
			mutateYAML: func(s string) string {
				s = strings.Replace(s, "allow_public_repos: false", "allow_public_repos: true", 1)
				return strings.Replace(s, `path_a_runtime: "runsc"`, `path_a_runtime: "docker"`, 1)
			},
			wantStatus: CheckFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgYAML := validDoctorConfigYAML
			if tc.mutateYAML != nil {
				cfgYAML = tc.mutateYAML(cfgYAML)
			}
			opts, probes := healthyDoctorFixture(cfgYAML)
			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "github_allow_public_repos", tc.wantStatus)
		})
	}
}

func TestDoctorDataDirFilesystemBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		dataDir    string
		resolved   string
		mounts     string
		mountErr   error
		wantStatus CheckStatus
	}{
		{
			name:       "ext4_passes",
			dataDir:    "/var/lib/factoryd",
			mounts:     "/dev/sdc / ext4 rw,relatime 0 0\n/dev/sdd /var/lib/factoryd ext4 rw,relatime 0 0\n",
			wantStatus: CheckPass,
		},
		{
			name:       "overlay_warns",
			dataDir:    "/var/lib/factoryd",
			mounts:     "overlay / overlay rw,relatime 0 0\n",
			wantStatus: CheckWarn,
		},
		{
			name:       "mnt_c_path_fails",
			dataDir:    "/mnt/c/factoryd",
			mounts:     "/dev/sdc / ext4 rw,relatime 0 0\n",
			wantStatus: CheckFail,
		},
		{
			name:       "symlink_to_mnt_c_fails",
			dataDir:    "/var/lib/factoryd",
			resolved:   "/mnt/c/Users/dev/factoryd",
			mounts:     "/dev/sdc / ext4 rw,relatime 0 0\n",
			wantStatus: CheckFail,
		},
		{
			name:       "wsl_9p_drvfs_mount_fails",
			dataDir:    "/mnt/d/factoryd",
			mounts:     "/dev/sdc / ext4 rw,relatime 0 0\nD:\\134 /mnt/d 9p rw,dirsync,aname=drvfs;path=D:\\134 0 0\n",
			wantStatus: CheckFail,
		},
		{
			name:       "explicit_drvfs_fstype_fails",
			dataDir:    "/win/factoryd",
			mounts:     "drvfs /win drvfs rw 0 0\n",
			wantStatus: CheckFail,
		},
		{
			name:       "unreadable_proc_mounts_fails",
			dataDir:    "/var/lib/factoryd",
			mountErr:   errors.New("open /proc/mounts denied"),
			wantStatus: CheckFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgYAML := strings.Replace(validDoctorConfigYAML, `data_dir: "/var/lib/factoryd"`, `data_dir: "`+tc.dataDir+`"`, 1)
			opts, probes := healthyDoctorFixture(cfgYAML)
			if tc.resolved != "" {
				probes.EvalSymlinks = func(_ string) (string, error) {
					return tc.resolved, nil
				}
			}
			probes.MountInfoReader = func() ([]byte, error) {
				if tc.mountErr != nil {
					return nil, tc.mountErr
				}
				return []byte(tc.mounts), nil
			}
			report := RunDoctor(context.Background(), opts, probes)
			assertCheckStatus(t, report, "data_dir_filesystem", tc.wantStatus)
		})
	}
}

func TestDoctorRealFilesystemIntegration(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "factoryd.yaml")
	pemPath := filepath.Join(tmpDir, "app.pem")
	envPath := filepath.Join(tmpDir, "daemon.env")
	dataDir := filepath.Join(tmpDir, "data", "nested")

	if err := os.WriteFile(pemPath, []byte("placeholder-pem-content"), 0o600); err != nil {
		t.Fatalf("write pem: %v", err)
	}
	if err := os.WriteFile(envPath, []byte("FACTORYD_OPS_TOKEN=replace-me-placeholder\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	cfgText := strings.Replace(validDoctorConfigYAML, `data_dir: "/var/lib/factoryd"`, `data_dir: "`+dataDir+`"`, 1)
	cfgText = strings.Replace(cfgText, `private_key_path: "/etc/factoryd/github-app.pem"`, `private_key_path: "`+pemPath+`"`, 1)
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, baseProbes := healthyDoctorFixture("")
	realProbes := DoctorProbes{
		CommandRunner: baseProbes.CommandRunner,
		ProbeTCPBind:  baseProbes.ProbeTCPBind,
		MemInfoReader: baseProbes.MemInfoReader,
		// Real os.Lstat, evalPathOrAncestor, readHostFile, and /proc/mounts.
	}

	report := RunDoctor(context.Background(), DoctorOptions{
		ConfigPath: cfgPath,
		EnvFile:    envPath,
	}, realProbes)

	if !report.OK || report.Failed != 0 {
		t.Fatalf("expected real filesystem doctor run to pass without failures, got %+v", report)
	}
	assertCheckStatus(t, report, "config_parse", CheckPass)
	assertCheckStatus(t, report, "host_secret_permissions", CheckPass)
}

func TestCLIHelp(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--help"},
		{"help"},
		{"help", "doctor"},
		{"help", "run"},
		{"help", "migrate"},
		{"doctor", "--help"},
		{"run", "--help"},
		{"migrate", "--help"},
	} {
		var out, errBuf bytes.Buffer
		code := (CLI{Stdout: &out, Stderr: &errBuf}).Run(context.Background(), args)
		if code != 0 {
			t.Fatalf("args=%v exit code = %d, want 0 (stderr=%s)", args, code, errBuf.String())
		}
		if out.Len() == 0 {
			t.Fatalf("args=%v expected help text on stdout", args)
		}
	}
}

func TestCLIUsageErrors(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		nil,
		{"unknown-subcommand"},
		{"doctor"},
		{"doctor", "--bad-flag"},
		{"doctor", "--config", "/a.yaml", "extra-arg"},
		{"migrate", "--config", "/a.yaml", "--dry-run"},
	} {
		var out, errBuf bytes.Buffer
		code := (CLI{
			Stdout: &out,
			Stderr: &errBuf,
			Getenv: func(string) string { return "" },
		}).Run(context.Background(), args)
		if code != 2 {
			t.Fatalf("args=%v exit code = %d, want 2 (stdout=%s stderr=%s)", args, code, out.String(), errBuf.String())
		}
	}
}

func TestCLIDoctorOutputAndExitCodes(t *testing.T) {
	t.Parallel()

	opts, probes := healthyDoctorFixture("")
	var out, errBuf bytes.Buffer
	cli := CLI{Stdout: &out, Stderr: &errBuf, DoctorProbes: probes}

	code := cli.Run(context.Background(), []string{"--config", opts.ConfigPath, "doctor", "--env-file", opts.EnvFile, "--json"})
	if code != 0 {
		t.Fatalf("doctor pass code = %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	var rep DoctorReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	if !rep.OK || rep.Passed != 7 {
		t.Fatalf("unexpected JSON report: %+v", rep)
	}

	probes.ProbeTCPBind = func(_ context.Context, _ string) error {
		return errors.New("bind failed")
	}
	out.Reset()
	errBuf.Reset()
	cli.DoctorProbes = probes
	code = cli.Run(context.Background(), []string{"doctor", "--config", opts.ConfigPath, "--env-file", opts.EnvFile})
	if code != 1 {
		t.Fatalf("doctor fail code = %d, want 1", code)
	}
	if !strings.Contains(out.String(), "[FAIL] dual_bridge_bind:") {
		t.Fatalf("expected FAIL text line, got:\n%s", out.String())
	}
}

func TestCLIEnvLookup(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, "factoryd.env")
	envContent := "# comment\nexport FACTORYD_OPS_TOKEN=\"replace-me-token\"\nANTHROPIC_API_KEY='replace-me-key'\n"
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	lookup, err := BuildEnvLookup(envPath, func(k string) string {
		if k == "FACTORYD_OPS_TOKEN" {
			return "override-from-process"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("BuildEnvLookup: %v", err)
	}
	if got := lookup("FACTORYD_OPS_TOKEN"); got != "override-from-process" {
		t.Fatalf("process env precedence failed: got %q", got)
	}
	if got := lookup("ANTHROPIC_API_KEY"); got != "replace-me-key" {
		t.Fatalf("env file value mismatch: got %q", got)
	}

	badPath := filepath.Join(tmpDir, "bad.env")
	if err := os.WriteFile(badPath, []byte("MISSING_EQUALS\n"), 0o600); err != nil {
		t.Fatalf("write bad env: %v", err)
	}
	if _, err := BuildEnvLookup(badPath, nil); err == nil {
		t.Fatal("expected error for malformed env line")
	}
}

func TestCLIRunAndMigrateCallbacks(t *testing.T) {
	t.Parallel()

	var gotRun RunOptions
	var gotMigrate MigrateOptions
	var out, errBuf bytes.Buffer
	cli := CLI{
		Stdout: &out,
		Stderr: &errBuf,
		RunDaemon: func(_ context.Context, opts RunOptions) error {
			gotRun = opts
			return nil
		},
		RunMigrate: func(_ context.Context, opts MigrateOptions) error {
			gotMigrate = opts
			return nil
		},
	}

	if code := cli.Run(context.Background(), []string{"run", "--config", "/cfg.yaml", "--dry-run", "--env-file", "/tmp/e.env"}); code != 0 {
		t.Fatalf("run exit code = %d, stderr=%s", code, errBuf.String())
	}
	if !gotRun.DryRun || gotRun.ConfigPath != "/cfg.yaml" || gotRun.EnvFile != "/tmp/e.env" {
		t.Fatalf("unexpected RunOptions: %+v", gotRun)
	}

	if code := cli.Run(context.Background(), []string{"migrate", "--config", "/cfg.yaml", "--json"}); code != 0 {
		t.Fatalf("migrate exit code = %d, stderr=%s", code, errBuf.String())
	}
	if gotMigrate.ConfigPath != "/cfg.yaml" || !gotMigrate.JSON {
		t.Fatalf("unexpected MigrateOptions: %+v", gotMigrate)
	}
	if !strings.Contains(out.String(), `"command": "migrate"`) {
		t.Fatalf("expected migrate JSON output, got %s", out.String())
	}
}
