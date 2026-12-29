package agentruntime

import (
	"context"
	"fmt"
	"strings"
)

// SandboxProviderType identifies the container/sandbox execution backend.
type SandboxProviderType string

const (
	// SandboxProviderDocker runs ephemeral sandboxes on local/Compose Docker.
	SandboxProviderDocker SandboxProviderType = "docker"
)

// SandboxProvider decouples sandbox lifecycle management from concrete local
// Docker execution so native, macOS/Compose host-gateway, and future remote
// sandbox backends share one internal seam.
type SandboxProvider interface {
	ProviderType() SandboxProviderType
	InspectHostCapabilities(ctx context.Context) (DockerHostInfo, error)
	ReconcileBridges(ctx context.Context) (BridgeReconcileResult, error)
	ValidateImage(image string) error
	LaunchOpenCodeServe(ctx context.Context, opts OpenCodeServeOptions) (OpenCodeServeHandle, error)
	RunOneShot(ctx context.Context, spec OneShotExecSpec) (OneShotExecResult, error)
	StopAndRemove(ctx context.Context, containerRef string) error
	InspectContainerBridgeIP(ctx context.Context, containerRef, networkName string) (string, error)
	ReadServerAuth(ctx context.Context, containerRef string) (string, error)
	ListManagedContainers(ctx context.Context) ([]ManagedContainerInfo, error)
}

var _ SandboxProvider = (*DockerRunner)(nil)

// ProviderType identifies DockerRunner as the local Docker SandboxProvider backend.
func (d *DockerRunner) ProviderType() SandboxProviderType { return SandboxProviderDocker }

// NewSandboxProvider constructs the configured SandboxProvider backend (defaults to docker).
func NewSandboxProvider(providerType SandboxProviderType, runner CommandRunner, cfg DockerRunnerConfig) (SandboxProvider, error) {
	if pt := SandboxProviderType(strings.ToLower(strings.TrimSpace(string(providerType)))); pt == "" || pt == SandboxProviderDocker {
		return NewDockerRunner(runner, cfg)
	}
	return nil, fmt.Errorf("unsupported sandbox provider %q", providerType)
}
