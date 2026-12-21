package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const defaultAutoFixerRunIDPrefix = "autofix"

var _ ScratchCommandExecutor = (*DockerScratchExecutor)(nil)

// DockerScratchExecutorConfig configures ephemeral hardened container execution
// for deterministic auto_fixers.
type DockerScratchExecutorConfig struct {
	Image           string
	AllowedBinaries []string
	RunIDPrefix     string
	CPULimit        string
	MemoryLimit     string
	PIDsLimit       int
	TmpfsSize       string
	HomeTmpfsSize   string
	StorageOptSize  string
	User            string
	Runtime         string
	Timeout         time.Duration
	GoModCacheDir   string
	GoCacheDir      string
}

// DockerScratchExecutor runs allowlisted deterministic auto_fixer commands inside
// an ephemeral --network=none, --read-only (with bounded tmpfs), non-root Docker
// container with only the scratch working directory mounted writable at /workspace.
// Non-zero exit codes are returned in ScratchCommandResult with err == nil so
// syntax errors fall through to Tier-0 verify.
type DockerScratchExecutor struct {
	docker          *DockerRunner
	cfg             DockerScratchExecutorConfig
	allowedBinaries map[string]struct{}
	seq             atomic.Uint64
}

// NewDockerScratchExecutor validates docker and cfg and returns a DockerScratchExecutor.
func NewDockerScratchExecutor(docker *DockerRunner, cfg DockerScratchExecutorConfig) (*DockerScratchExecutor, error) {
	if docker == nil {
		return nil, errors.New("docker scratch executor: docker runner is required")
	}
	image := strings.TrimSpace(cfg.Image)
	if err := docker.ValidateImage(image); err != nil {
		return nil, fmt.Errorf("docker scratch executor: %w", err)
	}
	cfg.Image = image

	allowed, err := buildAllowedAutoFixerBinaries(cfg.AllowedBinaries)
	if err != nil {
		return nil, err
	}

	prefix := sanitizeRunSlug(strings.TrimSpace(cfg.RunIDPrefix), 64)
	if strings.TrimSpace(cfg.RunIDPrefix) == "" {
		prefix = defaultAutoFixerRunIDPrefix
	}
	cfg.RunIDPrefix = prefix
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultAutoFixerTimeout
	}

	return &DockerScratchExecutor{
		docker:          docker,
		cfg:             cfg,
		allowedBinaries: allowed,
	}, nil
}

func buildAllowedAutoFixerBinaries(raw []string) (map[string]struct{}, error) {
	list := raw
	if len(list) == 0 {
		list = []string{"gofmt"}
	}
	allowed := make(map[string]struct{}, len(list))
	for _, item := range list {
		bin := strings.TrimSpace(item)
		if bin == "" || strings.HasPrefix(bin, "-") || strings.ContainsAny(bin, "/\\\t\r\n \x00") {
			return nil, fmt.Errorf("docker scratch executor: invalid allowed binary %q", item)
		}
		allowed[bin] = struct{}{}
	}
	return allowed, nil
}

// Run executes an allowlisted formatter command inside an ephemeral --network=none,
// --read-only, non-root container bound to workDir at /workspace.
func (e *DockerScratchExecutor) Run(ctx context.Context, workDir string, args []string) (ScratchCommandResult, error) {
	if e == nil || e.docker == nil {
		return ScratchCommandResult{}, workflow.NewWorkflowError(
			workflow.ErrorClassTransientInfra,
			"autofixer_docker_runner_nil",
			"docker scratch executor is not initialized",
			nil,
		)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		return ScratchCommandResult{}, errors.New("auto_fixer command must not be empty")
	}
	bin := strings.TrimSpace(args[0])
	if _, ok := e.allowedBinaries[bin]; !ok {
		return ScratchCommandResult{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"autofixer_binary_disallowed",
			fmt.Sprintf("docker scratch executor does not allow binary %q", args[0]),
			nil,
		)
	}

	absWorkDir, err := cleanRequiredDirPath(workDir, "autofix scratch directory")
	if err != nil {
		return ScratchCommandResult{}, err
	}

	runID, err := e.nextRunID()
	if err != nil {
		return ScratchCommandResult{}, err
	}

	cmd := make([]string, len(args))
	copy(cmd, args)
	cmd[0] = bin

	execSpec := OneShotExecSpec{
		RunID:             runID,
		Scope:             RunScopeWriter,
		Image:             e.cfg.Image,
		Runtime:           e.cfg.Runtime,
		User:              e.cfg.User,
		WorkspaceDir:      absWorkDir,
		WorkspaceReadOnly: false,
		CacheMounts: CacheMountSpec{
			GoModCacheDir:   strings.TrimSpace(e.cfg.GoModCacheDir),
			GoCacheDir:      strings.TrimSpace(e.cfg.GoCacheDir),
			GoCacheReadOnly: strings.TrimSpace(e.cfg.GoCacheDir) != "",
		},
		NetworkNone:    true,
		CPULimit:       e.cfg.CPULimit,
		MemoryLimit:    e.cfg.MemoryLimit,
		PIDsLimit:      e.cfg.PIDsLimit,
		TmpfsSize:      e.cfg.TmpfsSize,
		HomeTmpfsSize:  e.cfg.HomeTmpfsSize,
		StorageOptSize: e.cfg.StorageOptSize,
		WorkDir:        DefaultWorkspaceMountPath,
		Command:        cmd,
		Env: map[string]string{
			"GOWORK":      "off",
			"GOTOOLCHAIN": "local",
		},
		Labels: map[string]string{
			"factory.component": "autofixer",
		},
		Timeout: e.cfg.Timeout,
	}

	res, runErr := e.docker.RunOneShot(ctx, execSpec)
	if runErr != nil {
		if ctx.Err() != nil {
			return ScratchCommandResult{}, ctx.Err()
		}
		return ScratchCommandResult{}, fmt.Errorf("execute %s in sandbox container: %w", bin, runErr)
	}
	return ScratchCommandResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
	}, nil
}

func (e *DockerScratchExecutor) nextRunID() (CanonicalRunID, error) {
	id := e.seq.Add(1)
	raw := fmt.Sprintf("%s-%d", e.cfg.RunIDPrefix, id)
	return ParseCanonicalRunID(raw)
}
