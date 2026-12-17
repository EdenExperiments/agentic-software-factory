package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

type recordedDockerCall struct {
	Name string
	Args []string
}

type fakeDockerCommandRunner struct {
	mu      sync.Mutex
	calls   []recordedDockerCall
	handler func(ctx context.Context, name string, args []string) ([]byte, error)
}

func (f *fakeDockerCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	copied := append([]string(nil), args...)
	f.calls = append(f.calls, recordedDockerCall{Name: name, Args: copied})
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, name, copied)
	}
	return nil, nil
}

func (f *fakeDockerCommandRunner) Calls() []recordedDockerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedDockerCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func nativeLinuxDockerInfoJSON(driver, backingFS string, extraStatus ...[2]string) []byte {
	status := [][2]string{
		{"Backing Filesystem", backingFS},
		{"Supports d_type", "true"},
	}
	status = append(status, extraStatus...)
	payload := map[string]any{
		"ServerVersion":   "27.4.1",
		"Name":            "wsl2-ubuntu-systemd",
		"OSType":          "linux",
		"OperatingSystem": "Ubuntu 24.04.1 LTS",
		"KernelVersion":   "5.15.167.4-microsoft-standard-WSL2",
		"Driver":          driver,
		"DriverStatus":    status,
		"DockerRootDir":   "/var/lib/docker",
		"Runtimes": map[string]any{
			"runc":  map[string]any{"path": "runc"},
			"runsc": map[string]any{"path": "/usr/local/bin/runsc"},
		},
		"Plugins": map[string]any{
			"Network": []string{"bridge", "host", "null"},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func bridgeInspectJSON(name, id, driver string, internal bool, icc, subnet, gateway string, containers map[string]any) []byte {
	opts := map[string]string{}
	if icc != "" {
		opts[DockerICCDisableOption] = icc
	}
	if containers == nil {
		containers = map[string]any{}
	}
	payload := map[string]any{
		"Id":       id,
		"Name":     name,
		"Driver":   driver,
		"Internal": internal,
		"Options":  opts,
		"IPAM": map[string]any{
			"Driver": "default",
			"Config": []map[string]string{
				{"Subnet": subnet, "Gateway": gateway},
			},
		},
		"Containers": containers,
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestBridgeReconciler_CreatesBothIsolatedBridgesAndVerifies(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	networks := map[string][]byte{}
	runner := newTestBridgeProvisionRunner(&mu, networks)

	reconciler, err := NewBridgeReconciler(runner, DefaultBridgeConfig())
	if err != nil {
		t.Fatalf("NewBridgeReconciler failed: %v", err)
	}

	res, err := reconciler.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	assertCreatedBridgeState(t, "writer", res.Writer, DefaultWriterSubnet, DefaultWriterGateway)
	assertCreatedBridgeState(t, "untrusted", res.Untrusted, DefaultUntrustedSubnet, DefaultUntrustedGateway)
	if res.Host.SupportsStorageQuota {
		t.Fatal("expected SupportsStorageQuota=false on extfs")
	}

	assertBridgeCreateCallFlags(t, runner.Calls())
}

func newTestBridgeProvisionRunner(mu *sync.Mutex, networks map[string][]byte) *fakeDockerCommandRunner {
	return &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch {
			case len(args) > 0 && args[0] == "info":
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			case len(args) >= 2 && args[0] == "network" && args[1] == "inspect":
				return fakeInspectBridge(mu, networks, args[len(args)-1])
			case len(args) >= 2 && args[0] == "network" && args[1] == "create":
				netName := args[len(args)-1]
				iccVal := strings.TrimPrefix(flagValueAfter(args, "--opt"), DockerICCDisableOption+"=")
				mu.Lock()
				networks[netName] = bridgeInspectJSON(
					netName, "id-"+netName, flagValueAfter(args, "--driver"),
					slices.Contains(args, "--internal"), iccVal,
					flagValueAfter(args, "--subnet"), flagValueAfter(args, "--gateway"), nil,
				)
				mu.Unlock()
				return []byte("id-" + netName), nil
			default:
				return nil, errors.New("unexpected command")
			}
		},
	}
}

func fakeInspectBridge(mu *sync.Mutex, networks map[string][]byte, netName string) ([]byte, error) {
	mu.Lock()
	raw, ok := networks[netName]
	mu.Unlock()
	if !ok {
		return nil, errors.New("Error response from daemon: network " + netName + " not found")
	}
	return raw, nil
}

func assertCreatedBridgeState(t *testing.T, label string, state BridgeState, wantSubnet, wantGateway string) {
	t.Helper()
	if state.Action != BridgeActionCreated || !state.Internal || !state.ICCDisabled {
		t.Fatalf("unexpected %s bridge state: %+v", label, state)
	}
	if state.Subnet != wantSubnet || state.Gateway != wantGateway {
		t.Fatalf("unexpected %s IPAM: %+v", label, state)
	}
}

func assertBridgeCreateCallFlags(t *testing.T, calls []recordedDockerCall) {
	t.Helper()
	createCalls := 0
	for _, call := range calls {
		if len(call.Args) < 2 || call.Args[0] != "network" || call.Args[1] != "create" {
			continue
		}
		createCalls++
		assertCreateFlagValues(t, call.Args)
	}
	if createCalls != 2 {
		t.Fatalf("expected 2 network create calls, got %d", createCalls)
	}
}

func assertCreateFlagValues(t *testing.T, args []string) {
	t.Helper()
	if !slices.Contains(args, "--internal") {
		t.Fatalf("expected --internal flag in %v", args)
	}
	if flagValueAfter(args, "--driver") != "bridge" {
		t.Fatalf("expected --driver bridge in %v", args)
	}
	if flagValueAfter(args, "--opt") != DockerICCDisableOption+"=false" {
		t.Fatalf("expected enable_icc=false opt in %v", args)
	}
}

func TestBridgeReconciler_IdempotentUnchangedAndDriftReconciliation(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	networks := map[string][]byte{
		// Array JSON response (standard `docker network inspect` without --format) matching desired spec.
		DefaultWriterBridgeName: []byte("[" + string(bridgeInspectJSON(
			DefaultWriterBridgeName, "w-1", "bridge", true, "false", DefaultWriterSubnet, DefaultWriterGateway, nil,
		)) + "]"),
		// Drifted untrusted bridge (missing enable_icc=false and Internal=false).
		DefaultUntrustedBridgeName: bridgeInspectJSON(
			DefaultUntrustedBridgeName, "u-old", "bridge", false, "true", DefaultUntrustedSubnet, DefaultUntrustedGateway, nil,
		),
	}
	runner := newTestDriftBridgeRunner(&mu, networks)

	reconciler, err := NewBridgeReconciler(runner, DefaultBridgeConfig())
	if err != nil {
		t.Fatalf("NewBridgeReconciler failed: %v", err)
	}
	res, err := reconciler.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if res.Writer.Action != BridgeActionUnchanged {
		t.Fatalf("expected writer unchanged, got %q", res.Writer.Action)
	}
	if res.Untrusted.Action != BridgeActionRecreated || !res.Untrusted.Internal || !res.Untrusted.ICCDisabled {
		t.Fatalf("expected untrusted recreated with isolation, got %+v", res.Untrusted)
	}

	// Drifted bridge with attached container must fail closed without rm.
	mu.Lock()
	networks[DefaultWriterBridgeName] = bridgeInspectJSON(
		DefaultWriterBridgeName, "w-drifted", "bridge", true, "true",
		DefaultWriterSubnet, DefaultWriterGateway, map[string]any{"c1": map[string]any{}},
	)
	mu.Unlock()

	_, err = reconciler.Reconcile(context.Background())
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy error when drifted bridge has attached containers, got %v", err)
	}
}

func newTestDriftBridgeRunner(mu *sync.Mutex, networks map[string][]byte) *fakeDockerCommandRunner {
	return &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch {
			case len(args) > 0 && args[0] == "info":
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			case len(args) >= 2 && args[0] == "network" && args[1] == "inspect":
				return fakeInspectBridge(mu, networks, args[len(args)-1])
			case len(args) >= 2 && args[0] == "network" && args[1] == "rm":
				netName := args[len(args)-1]
				mu.Lock()
				delete(networks, netName)
				mu.Unlock()
				return []byte(netName), nil
			case len(args) >= 2 && args[0] == "network" && args[1] == "create":
				netName := args[len(args)-1]
				mu.Lock()
				networks[netName] = bridgeInspectJSON(
					netName, "new-"+netName, "bridge", true, "false",
					flagValueAfter(args, "--subnet"), flagValueAfter(args, "--gateway"), nil,
				)
				mu.Unlock()
				return []byte("new-" + netName), nil
			default:
				return nil, errors.New("unexpected command")
			}
		},
	}
}

func TestBridgeReconciler_FailClosedOnDockerDesktopAndUnverifiedIsolation(t *testing.T) {
	t.Parallel()

	desktopPayloads := []struct {
		name     string
		endpoint string
		infoJSON string
	}{
		{
			name:     "Docker Desktop OperatingSystem",
			infoJSON: `{"OSType":"linux","OperatingSystem":"Docker Desktop","Name":"node-1","KernelVersion":"6.8.0","Plugins":{"Network":["bridge"]}}`,
		},
		{
			name:     "docker-desktop node Name",
			infoJSON: `{"OSType":"linux","OperatingSystem":"Ubuntu 24.04","Name":"docker-desktop","KernelVersion":"6.8.0","Plugins":{"Network":["bridge"]}}`,
		},
		{
			name:     "linuxkit kernel",
			infoJSON: `{"OSType":"linux","OperatingSystem":"Ubuntu 24.04","Name":"vm","KernelVersion":"6.10.14-linuxkit","Plugins":{"Network":["bridge"]}}`,
		},
		{
			name:     "Windows OSType",
			infoJSON: `{"OSType":"windows","OperatingSystem":"Windows 11","Name":"win","KernelVersion":"10.0","Plugins":{"Network":["nat"]}}`,
		},
		{
			name:     "macOS Darwin OSType",
			infoJSON: `{"OSType":"darwin","OperatingSystem":"macOS","Name":"mac","KernelVersion":"24.0","Plugins":{"Network":["bridge"]}}`,
		},
		{
			name:     "docker-desktop root dir",
			infoJSON: `{"OSType":"linux","OperatingSystem":"Ubuntu 24.04","Name":"host","KernelVersion":"6.8.0","DockerRootDir":"/mnt/wsl/docker-desktop-data/var/lib/docker","Plugins":{"Network":["bridge"]}}`,
		},
		{
			name:     "missing bridge plugin",
			infoJSON: `{"OSType":"linux","OperatingSystem":"Ubuntu 24.04","Name":"host","KernelVersion":"6.8.0","Plugins":{"Network":["host","null"]}}`,
		},
		{
			name:     "unparseable docker info",
			infoJSON: `{not-json`,
		},
		{
			name:     "desktop-linux endpoint",
			endpoint: "unix:///home/user/.docker/desktop/docker.sock",
			infoJSON: string(nativeLinuxDockerInfoJSON("overlay2", "extfs")),
		},
		{
			name:     "npipe windows socket endpoint",
			endpoint: "npipe:////./pipe/docker_desktop",
			infoJSON: string(nativeLinuxDockerInfoJSON("overlay2", "extfs")),
		},
	}

	for _, tc := range desktopPayloads {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertDesktopPayloadFailsClosed(t, tc.name, tc.endpoint, tc.infoJSON)
		})
	}

	assertUnverifiedICCFlagFailsClosed(t)

	// Overlapping subnets must be rejected at config validation.
	_, err := BridgeConfigFromLLMProxy(config.LLMProxyConfig{
		WriterSubnet:    "10.200.28.0/24",
		UntrustedSubnet: "10.200.28.128/25",
	})
	if !errors.Is(err, ErrBridgeDrift) {
		t.Fatalf("expected ErrBridgeDrift on overlapping subnets, got %v", err)
	}
}

func assertDesktopPayloadFailsClosed(t *testing.T, name, endpoint, infoJSON string) {
	t.Helper()
	runner := &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return []byte(infoJSON), nil
			}
			return nil, errors.New("unexpected command after fail-closed")
		},
	}
	cfg := DefaultBridgeConfig()
	cfg.DockerEndpoint = endpoint
	reconciler, err := NewBridgeReconciler(runner, cfg)
	if err != nil {
		t.Fatalf("NewBridgeReconciler failed: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatalf("expected fail-closed error for %s, got nil", name)
	} else if workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy for %s, got %v", name, err)
	}
}

func assertUnverifiedICCFlagFailsClosed(t *testing.T) {
	t.Helper()
	// Post-create inspect fails to prove enable_icc=false -> must fail closed!
	reconciler, err := NewBridgeReconciler(newUnverifiedICCFakeRunner(), DefaultBridgeConfig())
	if err != nil {
		t.Fatalf("NewBridgeReconciler failed: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background()); err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy on unverified enable_icc=false, got %v", err)
	}
}

func newUnverifiedICCFakeRunner() *fakeDockerCommandRunner {
	return &fakeDockerCommandRunner{
		handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
			switch dockerSubcmd(args) {
			case "info":
				return nativeLinuxDockerInfoJSON("overlay2", "extfs"), nil
			case "network inspect":
				return bridgeInspectJSON(args[len(args)-1], "id-1", "bridge", true, "true", DefaultWriterSubnet, DefaultWriterGateway, nil), nil
			case "network rm":
				return []byte("ok"), nil
			case "network create":
				return []byte("id-1"), nil
			default:
				return nil, errors.New("unexpected command")
			}
		},
	}
}

func dockerSubcmd(args []string) string {
	if len(args) == 0 {
		return ""
	}
	if args[0] == "network" && len(args) >= 2 {
		return "network " + args[1]
	}
	return args[0]
}

func TestBridgeReconciler_StorageQuotaCapabilityDetection(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		driver    string
		backingFS string
		status    [][2]string
		mounts    string
		wantQuota bool
	}{
		{
			name:      "overlay2 extfs unsupported",
			driver:    "overlay2",
			backingFS: "extfs",
			mounts:    "/dev/sda1 /var/lib/docker ext4 rw,relatime 0 0\n",
			wantQuota: false,
		},
		{
			name:      "overlay2 xfs without pquota unsupported",
			driver:    "overlay2",
			backingFS: "xfs",
			mounts:    "/dev/sda1 / xfs rw,relatime,noquota 0 0\n",
			wantQuota: false,
		},
		{
			name:      "overlay2 xfs with nopquota unsupported",
			driver:    "overlay2",
			backingFS: "xfs",
			mounts:    "/dev/sda1 /var/lib/docker xfs rw,relatime,pquota,nopquota 0 0\n",
			wantQuota: false,
		},
		{
			name:      "overlay2 xfs with pquota supported",
			driver:    "overlay2",
			backingFS: "xfs",
			mounts:    "/dev/sda1 / xfs rw,relatime 0 0\n/dev/sdb1 /var/lib/docker xfs rw,relatime,pquota 0 0\n",
			wantQuota: true,
		},
		{
			name:      "overlay2 xfs with prjquota supported",
			driver:    "overlay2",
			backingFS: "xfs",
			mounts:    "/dev/sda1 /var/lib/docker xfs rw,relatime,prjquota 0 0\n",
			wantQuota: true,
		},
		{
			name:      "overlay2 driver status pquota enabled",
			driver:    "overlay2",
			backingFS: "xfs",
			status:    [][2]string{{"pquota", "true"}},
			wantQuota: true,
		},
		{
			name:      "btrfs supported",
			driver:    "btrfs",
			backingFS: "btrfs",
			wantQuota: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeDockerCommandRunner{
				handler: func(_ context.Context, _ string, args []string) ([]byte, error) {
					if len(args) > 0 && args[0] == "info" {
						return nativeLinuxDockerInfoJSON(tc.driver, tc.backingFS, tc.status...), nil
					}
					return nil, errors.New("unexpected command")
				},
			}
			cfg := DefaultBridgeConfig()
			cfg.MountInfoReader = func() ([]byte, error) {
				return []byte(tc.mounts), nil
			}
			reconciler, err := NewBridgeReconciler(runner, cfg)
			if err != nil {
				t.Fatalf("NewBridgeReconciler failed: %v", err)
			}
			info, err := reconciler.InspectHost(context.Background())
			if err != nil {
				t.Fatalf("InspectHost failed: %v", err)
			}
			if info.SupportsStorageQuota != tc.wantQuota {
				t.Fatalf("expected SupportsStorageQuota=%v, got %v (reason: %s)", tc.wantQuota, info.SupportsStorageQuota, info.StorageQuotaReason)
			}
		})
	}
}

func flagValueAfter(args []string, flagName string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flagName {
			return args[i+1]
		}
	}
	return ""
}
