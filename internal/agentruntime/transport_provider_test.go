package agentruntime

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type stubHostCmdRunner struct{ infoJSON string }

func (s stubHostCmdRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return []byte(s.infoJSON), nil
}

func TestSandboxProviderSeamAndTransportModes(t *testing.T) {
	cmd := stubHostCmdRunner{infoJSON: `{"ServerVersion":"27.5.0","Name":"colima","OSType":"linux","OperatingSystem":"Docker Desktop","KernelVersion":"6.6.0-linuxkit","Driver":"overlay2","Plugins":{"Network":["bridge"]}}`}
	nativeProv, err := NewSandboxProvider("", cmd, DockerRunnerConfig{DefaultUser: "1000:1000", Bridges: BridgeConfig{DockerEndpoint: "unix:///Users/dev/.docker/run/docker-desktop.sock"}})
	if err != nil || nativeProv.ProviderType() != SandboxProviderDocker {
		t.Fatalf("NewSandboxProvider(native): err=%v", err)
	}
	if _, err := nativeProv.InspectHostCapabilities(context.Background()); err == nil {
		t.Fatal("native_bridge must reject Docker Desktop socket")
	}
	for _, bad := range []struct {
		pt  SandboxProviderType
		cfg DockerRunnerConfig
	}{
		{"e2b", DockerRunnerConfig{}},
		{SandboxProviderDocker, DockerRunnerConfig{TransportMode: "invalid"}},
		{SandboxProviderDocker, DockerRunnerConfig{TransportMode: config.LLMProxyTransportContainerizedHostGateway, HostGatewayHost: "evil.example.com"}},
	} {
		if _, err := NewSandboxProvider(bad.pt, cmd, bad.cfg); err == nil {
			t.Errorf("expected error for %+v", bad)
		}
	}
	gwProv, err := NewSandboxProvider(SandboxProviderDocker, cmd, DockerRunnerConfig{TransportMode: config.LLMProxyTransportContainerizedHostGateway, DefaultUser: "1000:1000", Bridges: BridgeConfig{DockerEndpoint: "unix:///Users/dev/.docker/run/docker-desktop.sock"}})
	if err != nil {
		t.Fatalf("NewSandboxProvider(host_gateway): %v", err)
	}
	info, err := gwProv.InspectHostCapabilities(context.Background())
	if err != nil || info.OperatingSystem != "Docker Desktop" {
		t.Fatalf("InspectHostCapabilities(host_gateway) = (%+v, %v)", info, err)
	}
	dr := gwProv.(*DockerRunner)
	spec := ContainerLaunchSpec{RunID: "repo-1-i1-e1-r1-writer-a1", Scope: RunScopeWriter, Image: "ghcr.io/org/sandbox@sha256:" + strings.Repeat("a", 64), WorkspaceDir: t.TempDir(), Command: []string{"true"}}
	if _, _, err := dr.BuildRunArgs(spec, info); err == nil {
		t.Fatal("host_gateway networked container must reject missing ProxyAuthCred")
	}
	spec.ProxyAuthCred = "ephemeral-run-cred-test"
	args, _, err := dr.BuildRunArgs(spec, info)
	if err != nil || !slices.Contains(args, "--pull=never") || !slices.Contains(args, "host.docker.internal:host-gateway") || !slices.Contains(args, "FACTORY_LLM_PROXY_URL=http://host.docker.internal:18080") {
		t.Fatalf("BuildRunArgs(host_gateway) err=%v args=%v", err, args)
	}
	winProv, _ := NewSandboxProvider(SandboxProviderDocker, stubHostCmdRunner{infoJSON: `{"OSType":"windows","OperatingSystem":"Windows","Plugins":{"Network":["bridge"]}}`}, DockerRunnerConfig{TransportMode: config.LLMProxyTransportContainerizedHostGateway, DefaultUser: "1000:1000"})
	if _, err := winProv.InspectHostCapabilities(context.Background()); err == nil {
		t.Fatal("non-linux OSType must fail closed")
	}
}
