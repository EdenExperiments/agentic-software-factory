package agentruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// DefaultWorkspaceMountPath is the constant container path for repository workspaces.
	DefaultWorkspaceMountPath = "/workspace"
	// DefaultOutputMountPath is the container export path for run bundles/patches.
	DefaultOutputMountPath = "/output"
	// DefaultSessionMountPath is the container path for XDG_DATA_HOME session persistence.
	DefaultSessionMountPath = "/session"
	// DefaultGoModCacheMountPath is the container path for the :ro GOMODCACHE mount.
	DefaultGoModCacheMountPath = "/go/pkg/mod"
	// DefaultGoCacheMountPath is the container path for the ephemeral seeded GOCACHE.
	DefaultGoCacheMountPath = "/tmp/gocache"
	// DefaultHomeMountPath is the container path for ephemeral HOME tmpfs.
	DefaultHomeMountPath = "/tmp/home"
	// DefaultTmpMountPath is the container path for executable tmpfs (/tmp without noexec).
	DefaultTmpMountPath = "/tmp"

	// MaxCanonicalRunIDLen bounds CanonicalRunID so derived container and volume
	// names fit safely within Docker and POSIX filesystem limits.
	MaxCanonicalRunIDLen = 96

	// MaxDockerNameLen bounds constructed Docker container and volume names.
	MaxDockerNameLen = 128

	// DefaultOpenCodeServePort is the default internal port for opencode serve.
	DefaultOpenCodeServePort = 4096
	// DefaultOpenCodeBindAddr is the default bind address inside the sandbox container.
	DefaultOpenCodeBindAddr = "0.0.0.0"
	// DefaultOpenCodeHealthPath is the HTTP health endpoint polled after container start.
	DefaultOpenCodeHealthPath = "/global/health"
)

var (
	// ErrInvalidRunID indicates a RunID failed strict Docker/filesystem validation.
	ErrInvalidRunID = errors.New("invalid canonical run_id")
	// ErrInvalidRunScope indicates a RunScope is neither writer nor untrusted.
	ErrInvalidRunScope = errors.New("invalid canonical run_scope")
	// ErrRunNotFound indicates no tracked run exists for the given RunID.
	ErrRunNotFound = errors.New("agent run not found")
	// ErrUnpinnedImage indicates a container image lacks an @sha256 digest pin.
	ErrUnpinnedImage = errors.New("sandbox image must be @sha256 digest-pinned")
	// ErrUnsupportedDockerHost indicates the Docker daemon cannot enforce native Linux isolation.
	ErrUnsupportedDockerHost = errors.New("unsupported docker host")
	// ErrBridgeDrift indicates bridge isolation guarantees failed verification or reconciliation.
	ErrBridgeDrift = errors.New("docker bridge isolation error")
)

var (
	canonicalRunIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,95}$`)
	dockerNameRegex     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,127}$`)
)

// CanonicalRunID is a strictly validated run identifier safe for Docker container
// names, Docker volume names, and single-component filesystem directory names.
type CanonicalRunID string

// ParseCanonicalRunID validates raw against strict Docker container/volume name
// and filesystem directory safety rules (no slashes, colons, #, spaces, leading
// dashes/dots, or ".." traversal sequences).
func ParseCanonicalRunID(raw string) (CanonicalRunID, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("%w: must be non-empty without surrounding whitespace", ErrInvalidRunID)
	}
	if len(raw) < 2 || len(raw) > MaxCanonicalRunIDLen {
		return "", fmt.Errorf("%w: length %d outside [2..%d]", ErrInvalidRunID, len(raw), MaxCanonicalRunIDLen)
	}
	if strings.Contains(raw, "..") || strings.HasSuffix(raw, ".") {
		return "", fmt.Errorf("%w: %q contains unsafe dot sequence", ErrInvalidRunID, raw)
	}
	if !canonicalRunIDRegex.MatchString(raw) {
		return "", fmt.Errorf("%w: %q must match %s", ErrInvalidRunID, raw, canonicalRunIDRegex.String())
	}
	return CanonicalRunID(raw), nil
}

// ValidateCanonicalRunID validates raw as a CanonicalRunID.
func ValidateCanonicalRunID(raw string) error {
	_, err := ParseCanonicalRunID(raw)
	return err
}

// Validate verifies id is a valid CanonicalRunID.
func (id CanonicalRunID) Validate() error {
	_, err := ParseCanonicalRunID(string(id))
	return err
}

// String returns the string value of id.
func (id CanonicalRunID) String() string {
	return string(id)
}

// ContainerName constructs a Docker-safe container name with the given prefix.
func (id CanonicalRunID) ContainerName(prefix string) (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = "factory"
	}
	candidate := p + "-" + string(id)
	if isValidDockerName(candidate) {
		return candidate, nil
	}
	return "", fmt.Errorf("%w: constructed container name %q invalid", ErrInvalidRunID, candidate)
}

// SessionVolumeName returns a deterministic Docker volume name for session persistence.
func (id CanonicalRunID) SessionVolumeName() (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	return "factory-session-" + string(id), nil
}

func isValidDockerName(name string) bool {
	if strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
		return false
	}
	return dockerNameRegex.MatchString(name)
}

// FormatCanonicalRunID constructs a collision-resistant, Docker/directory-safe
// CanonicalRunID from canonical logical episode coordinates.
func FormatCanonicalRunID(repo string, issue int64, epoch, round int, lane config.Lane, attempt int) (CanonicalRunID, error) {
	if attempt < 1 {
		return "", fmt.Errorf("%w: attempt must be >= 1", ErrInvalidRunID)
	}
	scope, err := FormatSessionScope(repo, issue, epoch, round, lane)
	if err != nil {
		return "", err
	}
	return ParseCanonicalRunID(fmt.Sprintf("%s-a%d", scope, attempt))
}

// FormatSessionScope constructs a collision-resistant, Docker/directory-safe
// session scope identifier shared across retry attempts of the same episode round.
func FormatSessionScope(repo string, issue int64, epoch, round int, lane config.Lane) (CanonicalRunID, error) {
	cleanRepo := strings.TrimSpace(repo)
	if cleanRepo == "" || issue < 1 || epoch < 0 || round < 1 || !config.IsValidLane(lane) {
		return "", fmt.Errorf("%w: invalid run coordinates (%q, #%d, e%d, r%d, %q)", ErrInvalidRunID, repo, issue, epoch, round, lane)
	}
	repoSlug := sanitizeRunSlug(cleanRepo, 28)
	sum := sha256.Sum256([]byte(strings.ToLower(cleanRepo)))
	shortHash := hex.EncodeToString(sum[:4])
	formatted := fmt.Sprintf("%s-%s-i%d-e%d-r%d-%s", repoSlug, shortHash, issue, epoch, round, lane)
	return ParseCanonicalRunID(formatted)
}

func sanitizeRunSlug(raw string, maxLen int) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "repo"
	}
	return slug
}

// CanonicalRunScope identifies the trust and isolated network scope of a run
// (Path B trusted writer vs. Path A untrusted external PR).
type CanonicalRunScope string

const (
	// RunScopeWriter represents trusted Path B runs attached to factory_writer_net.
	RunScopeWriter CanonicalRunScope = "writer"
	// RunScopeUntrusted represents untrusted Path A runs attached to factory_untrusted_net.
	RunScopeUntrusted CanonicalRunScope = "untrusted"
)

// ParseCanonicalRunScope parses and validates a CanonicalRunScope string.
func ParseCanonicalRunScope(raw string) (CanonicalRunScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(RunScopeWriter), "path_b", "path-b":
		return RunScopeWriter, nil
	case string(RunScopeUntrusted), "path_a", "path-a":
		return RunScopeUntrusted, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidRunScope, raw)
	}
}

// IsValid reports whether s is a recognized CanonicalRunScope.
func (s CanonicalRunScope) IsValid() bool {
	switch s {
	case RunScopeWriter, RunScopeUntrusted:
		return true
	default:
		return false
	}
}

// Validate returns an error if s is not a recognized CanonicalRunScope.
func (s CanonicalRunScope) Validate() error {
	if !s.IsValid() {
		return fmt.Errorf("%w: %q", ErrInvalidRunScope, s)
	}
	return nil
}

// IsWriter reports whether s is the trusted Path B writer scope.
func (s CanonicalRunScope) IsWriter() bool {
	return s == RunScopeWriter
}

// IsUntrusted reports whether s is the untrusted Path A scope.
func (s CanonicalRunScope) IsUntrusted() bool {
	return s == RunScopeUntrusted
}

// ExecutionPath returns "path_b" for RunScopeWriter or "path_a" for RunScopeUntrusted.
func (s CanonicalRunScope) ExecutionPath() string {
	switch s {
	case RunScopeWriter:
		return "path_b"
	case RunScopeUntrusted:
		return "path_a"
	default:
		return ""
	}
}

// RunScopeForLane maps a workflow lane and PR trust flag onto CanonicalRunScope.
func RunScopeForLane(lane config.Lane, isExternalPR bool) CanonicalRunScope {
	if isExternalPR || lane == config.LanePRReview {
		return RunScopeUntrusted
	}
	return RunScopeWriter
}

// AdapterCapabilities declares optional runtime features supported by an AgentExecutionPort.
type AdapterCapabilities struct {
	SupportsStreaming bool `json:"supports_streaming"`
	SupportsReattach  bool `json:"supports_reattach"`
	SupportsROPolicy  bool `json:"supports_ro_policy"`
}

// AgentExecutionPort is the canonical execution adapter interface implemented by
// OpenCodeAdapter, AcpAdapter, and FakeAgentAdapter.
type AgentExecutionPort interface {
	Submit(ctx context.Context, req RunRequest) (RunHandle, error)
	Stream(ctx context.Context, runID string) (<-chan StreamEvent, error)
	Status(ctx context.Context, runID string) (RunStatus, error)
	Cancel(ctx context.Context, runID string) error
	GetUsage(ctx context.Context, runID string) (UsageReport, error)
	Capabilities() AdapterCapabilities
	ListModels(ctx context.Context) ([]ModelInfo, error)
}

// RunState describes the lifecycle state of an agent run.
type RunState string

const (
	RunStatePending   RunState = "pending"
	RunStateStarting  RunState = "starting"
	RunStateRunning   RunState = "running"
	RunStateSucceeded RunState = "succeeded"
	RunStateFailed    RunState = "failed"
	RunStateCancelled RunState = "cancelled"
	RunStateTimedOut  RunState = "timed_out"
)

// IsTerminal reports whether st represents a finished run lifecycle state.
func (st RunState) IsTerminal() bool {
	switch st {
	case RunStateSucceeded, RunStateFailed, RunStateCancelled, RunStateTimedOut:
		return true
	case RunStatePending, RunStateStarting, RunStateRunning:
		return false
	default:
		return false
	}
}

// RunRequest configures a single agent execution run through AgentExecutionPort.
type RunRequest struct {
	RunID         string            `json:"run_id"`
	SessionScope  string            `json:"session_scope,omitempty"`
	RepoFullName  string            `json:"repo_full_name"`
	TaskID        string            `json:"task_id,omitempty"`
	IssueNumber   int64             `json:"issue_number,omitempty"`
	ClaimEpoch    int64             `json:"claim_epoch,omitempty"`
	Round         int               `json:"round,omitempty"`
	Attempt       int               `json:"attempt,omitempty"`
	Lane          config.Lane       `json:"lane"`
	Scope         CanonicalRunScope `json:"scope"`
	ReadOnly      bool              `json:"read_only,omitempty"`
	Model         string            `json:"model"`
	Image         string            `json:"image,omitempty"`
	WorkspaceDir  string            `json:"workspace_dir"`
	OutputDir     string            `json:"output_dir,omitempty"`
	SessionDir    string            `json:"session_dir,omitempty"`
	GoModCacheDir string            `json:"gomodcache_dir,omitempty"`
	GoCacheDir    string            `json:"gocache_dir,omitempty"`
	Prompt        string            `json:"prompt"`
	SystemPrompt  string            `json:"system_prompt,omitempty"`
	LLMProxyURL   string            `json:"llm_proxy_url,omitempty"`
	RunCred       string            `json:"-"`
	RegProxyURL   string            `json:"reg_proxy_url,omitempty"`
	AllowedModels []string          `json:"allowed_models,omitempty"`
	ResumeSession bool              `json:"resume_session,omitempty"`
	Timeout       time.Duration     `json:"timeout,omitempty"`
	ExtraEnv      map[string]string `json:"extra_env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}

// Validate verifies required fields on RunRequest before execution.
func (r RunRequest) Validate() error {
	if _, err := ParseCanonicalRunID(r.RunID); err != nil {
		return err
	}
	if err := r.Scope.Validate(); err != nil {
		return err
	}
	if !config.IsValidLane(r.Lane) {
		return fmt.Errorf("invalid lane %q", r.Lane)
	}
	if strings.TrimSpace(r.WorkspaceDir) == "" {
		return errors.New("workspace_dir must not be empty")
	}
	if r.Scope.IsUntrusted() && strings.TrimSpace(r.RegProxyURL) != "" {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"regproxy_disallowed_untrusted",
			"reg_proxy_url is forbidden for untrusted Path A scope",
			nil,
		)
	}
	return nil
}

// RunHandle identifies a submitted agent execution and optional reattach metadata.
type RunHandle struct {
	RunID         string            `json:"run_id"`
	SessionScope  string            `json:"session_scope,omitempty"`
	Scope         CanonicalRunScope `json:"scope"`
	ContainerID   string            `json:"container_id,omitempty"`
	ContainerName string            `json:"container_name,omitempty"`
	SessionID     string            `json:"session_id,omitempty"`
	BridgeNetwork string            `json:"bridge_network,omitempty"`
	BridgeIP      string            `json:"bridge_ip,omitempty"`
	Endpoint      string            `json:"endpoint,omitempty"`
	ServerAuth    string            `json:"-"`
	StartedAt     time.Time         `json:"started_at"`
	Reattached    bool              `json:"reattached,omitempty"`
}

// StreamEventType classifies events emitted on AgentExecutionPort.Stream.
type StreamEventType string

const (
	StreamEventStatus      StreamEventType = "status"
	StreamEventOutput      StreamEventType = "output"
	StreamEventToolCall    StreamEventType = "tool_call"
	StreamEventToolResult  StreamEventType = "tool_result"
	StreamEventFileEdit    StreamEventType = "file_edit"
	StreamEventCheckResult StreamEventType = "check_result"
	StreamEventUsage       StreamEventType = "usage"
	StreamEventError       StreamEventType = "error"
	StreamEventCompleted   StreamEventType = "completed"
)

// StreamEvent represents a single streaming event emitted by an executing agent.
type StreamEvent struct {
	Type          StreamEventType   `json:"type"`
	Timestamp     time.Time         `json:"timestamp"`
	RunID         string            `json:"run_id"`
	SessionID     string            `json:"session_id,omitempty"`
	Content       string            `json:"content,omitempty"`
	ToolName      string            `json:"tool_name,omitempty"`
	FilePath      string            `json:"file_path,omitempty"`
	CheckCommand  string            `json:"check_command,omitempty"`
	CheckHash     string            `json:"check_hash,omitempty"`
	CheckExitCode int               `json:"check_exit_code,omitempty"`
	Usage         *UsageReport      `json:"usage,omitempty"`
	Error         string            `json:"error,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	Final         bool              `json:"final,omitempty"`
}

// RunStatus summarizes the current or final execution state of a run.
type RunStatus struct {
	RunID         string    `json:"run_id"`
	State         RunState  `json:"state"`
	ContainerID   string    `json:"container_id,omitempty"`
	ContainerName string    `json:"container_name,omitempty"`
	SessionID     string    `json:"session_id,omitempty"`
	Endpoint      string    `json:"endpoint,omitempty"`
	ExitCode      int       `json:"exit_code"`
	Message       string    `json:"message,omitempty"`
	Error         string    `json:"error,omitempty"`
	BundlePath    string    `json:"bundle_path,omitempty"`
	PatchPath     string    `json:"patch_path,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at,omitempty"`
}

// UsageReport records 4-bucket LLM token and USD spend accounting for a run.
type UsageReport struct {
	RunID         string        `json:"run_id"`
	Model         string        `json:"model,omitempty"`
	Provider      string        `json:"provider,omitempty"`
	Usage         core.LLMUsage `json:"usage"`
	TotalTokens   int64         `json:"total_tokens"`
	Duration      time.Duration `json:"duration,omitempty"`
	Authoritative bool          `json:"authoritative"`
	Source        string        `json:"source,omitempty"`
}

// ModelInfo describes a model available via an AgentExecutionPort adapter.
type ModelInfo struct {
	ID            string `json:"id"`
	Alias         string `json:"alias,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Name          string `json:"name,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	SupportsTools bool   `json:"supports_tools,omitempty"`
	SupportsCache bool   `json:"supports_cache,omitempty"`
}

// MountType specifies whether a sandbox mount is a host bind path or named Docker volume.
type MountType string

const (
	MountTypeBind   MountType = "bind"
	MountTypeVolume MountType = "volume"
)

// MountSpec configures a validated host-path or named-volume container mount.
type MountSpec struct {
	Type     MountType `json:"type"`
	Source   string    `json:"source"`
	Target   string    `json:"target"`
	ReadOnly bool      `json:"read_only"`
}

// Validate checks that m has valid type, clean paths/names, and an absolute target.
func (m MountSpec) Validate() error {
	switch m.Type {
	case MountTypeBind:
		if err := validateBindSourcePath(m.Source); err != nil {
			return err
		}
	case MountTypeVolume:
		if !isValidDockerName(m.Source) {
			return fmt.Errorf("invalid volume name %q", m.Source)
		}
	default:
		return fmt.Errorf("unsupported mount type %q", m.Type)
	}
	if err := validateContainerTargetPath(m.Target); err != nil {
		return err
	}
	return nil
}

// DockerMountArg formats m as a Docker `--mount` specification string.
func (m MountSpec) DockerMountArg() (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	arg := fmt.Sprintf("type=%s,src=%s,dst=%s", m.Type, m.Source, m.Target)
	if m.ReadOnly {
		arg += ",readonly"
	}
	return arg, nil
}

func validateBindSourcePath(src string) error {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" || strings.ContainsAny(trimmed, ",:\r\n\x00") {
		return fmt.Errorf("invalid bind mount source %q", src)
	}
	if !filepath.IsAbs(trimmed) {
		return fmt.Errorf("bind mount source %q must be absolute", src)
	}
	return nil
}

func validateContainerTargetPath(dst string) error {
	trimmed := strings.TrimSpace(dst)
	if trimmed == "" || strings.ContainsAny(trimmed, ",:\r\n\x00") {
		return fmt.Errorf("invalid container mount target %q", dst)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("container mount target %q must be absolute", dst)
	}
	return nil
}

// SessionVolumeSpec configures per-run OpenCode session persistence mounted at /session.
type SessionVolumeSpec struct {
	Type      MountType `json:"type"`
	Source    string    `json:"source"`
	ScopeID   string    `json:"scope_id,omitempty"`
	Container string    `json:"container,omitempty"`
	Resume    bool      `json:"resume,omitempty"`
}

// ToMountSpec converts s into a validated writable MountSpec targeting /session.
func (s SessionVolumeSpec) ToMountSpec() (MountSpec, error) {
	target := strings.TrimSpace(s.Container)
	if target == "" {
		target = DefaultSessionMountPath
	}
	mType := s.Type
	if mType == "" {
		if strings.HasPrefix(strings.TrimSpace(s.Source), "/") {
			mType = MountTypeBind
		} else {
			mType = MountTypeVolume
		}
	}
	m := MountSpec{
		Type:     mType,
		Source:   strings.TrimSpace(s.Source),
		Target:   target,
		ReadOnly: false,
	}
	if err := m.Validate(); err != nil {
		return MountSpec{}, fmt.Errorf("session mount: %w", err)
	}
	return m, nil
}

// CacheMountSpec configures trust-partitioned Go cache mounts for Phase 2 containers.
// GoModCacheDir is strictly mounted :ro; GoCacheDir mounts a seeded ephemeral per-run GOCACHE.
type CacheMountSpec struct {
	GoModCacheDir      string `json:"gomodcache_dir,omitempty"`
	GoModCacheWritable bool   `json:"gomodcache_writable,omitempty"`
	GoCacheDir         string `json:"gocache_dir,omitempty"`
	GoCacheReadOnly    bool   `json:"gocache_read_only,omitempty"`
}

// ContainerLaunchSpec describes all security, mount, network, and environment
// parameters for launching a hardened sandbox container.
type ContainerLaunchSpec struct {
	RunID             CanonicalRunID     `json:"run_id"`
	SessionScope      CanonicalRunID     `json:"session_scope,omitempty"`
	ContainerName     string             `json:"container_name,omitempty"`
	Scope             CanonicalRunScope  `json:"scope"`
	Lane              config.Lane        `json:"lane,omitempty"`
	Image             string             `json:"image"`
	Runtime           string             `json:"runtime,omitempty"`
	User              string             `json:"user,omitempty"`
	WorkspaceDir      string             `json:"workspace_dir"`
	WorkspaceReadOnly bool               `json:"workspace_read_only,omitempty"`
	OutputDir         string             `json:"output_dir,omitempty"`
	SessionVolume     *SessionVolumeSpec `json:"session_volume,omitempty"`
	CacheMounts       CacheMountSpec     `json:"cache_mounts,omitempty"`
	ExtraMounts       []MountSpec        `json:"extra_mounts,omitempty"`
	NetworkNone       bool               `json:"network_none,omitempty"`
	LLMProxyURL       string             `json:"llm_proxy_url,omitempty"`
	ProxyAuthCred     string             `json:"-"`
	RequireProxyCred  bool               `json:"require_proxy_cred,omitempty"`
	RegProxyURL       string             `json:"reg_proxy_url,omitempty"`
	CPULimit          string             `json:"cpu_limit,omitempty"`
	MemoryLimit       string             `json:"memory_limit,omitempty"`
	PIDsLimit         int                `json:"pids_limit,omitempty"`
	TmpfsSize         string             `json:"tmpfs_size,omitempty"`
	HomeTmpfsSize     string             `json:"home_tmpfs_size,omitempty"`
	GoCacheTmpfsSize  string             `json:"gocache_tmpfs_size,omitempty"`
	StorageOptSize    string             `json:"storage_opt_size,omitempty"`
	WorkDir           string             `json:"work_dir,omitempty"`
	Command           []string           `json:"command,omitempty"`
	Env               map[string]string  `json:"env,omitempty"`
	Labels            map[string]string  `json:"labels,omitempty"`
	Detached          bool               `json:"detached,omitempty"`
	AutoRemove        bool               `json:"auto_remove,omitempty"`
}

// OpenCodeServeOptions configures launching a long-lived container running
// `opencode serve` on an isolated --internal bridge and probing /global/health.
type OpenCodeServeOptions struct {
	Container            ContainerLaunchSpec `json:"container"`
	Port                 int                 `json:"port,omitempty"`
	BindAddr             string              `json:"bind_addr,omitempty"`
	ServerAuth           string              `json:"-"`
	HealthPath           string              `json:"health_path,omitempty"`
	HealthTimeout        time.Duration       `json:"health_timeout,omitempty"`
	HealthPollInterval   time.Duration       `json:"health_poll_interval,omitempty"`
	HealthRequestTimeout time.Duration       `json:"health_request_timeout,omitempty"`
	WrapWithExitWrapper  bool                `json:"wrap_with_exit_wrapper,omitempty"`
	ExtraArgs            []string            `json:"extra_args,omitempty"`
	TempPaths            []string            `json:"temp_paths,omitempty"`
}

// HealthCheckResult reports the result of probing OpenCode's /global/health endpoint.
type HealthCheckResult struct {
	Healthy    bool          `json:"healthy"`
	Endpoint   string        `json:"endpoint"`
	StatusCode int           `json:"status_code"`
	Body       string        `json:"body,omitempty"`
	Attempts   int           `json:"attempts"`
	Latency    time.Duration `json:"latency"`
}

// OpenCodeServeHandle describes a healthy running `opencode serve` container.
type OpenCodeServeHandle struct {
	RunID         CanonicalRunID    `json:"run_id"`
	ContainerID   string            `json:"container_id"`
	ContainerName string            `json:"container_name"`
	BridgeNetwork string            `json:"bridge_network"`
	BridgeIP      string            `json:"bridge_ip"`
	Port          int               `json:"port"`
	Endpoint      string            `json:"endpoint"`
	ServerAuth    string            `json:"-"`
	Health        HealthCheckResult `json:"health"`
	Warnings      []string          `json:"warnings,omitempty"`
	StartedAt     time.Time         `json:"started_at"`
}

// OneShotExecSpec configures a bounded one-shot command execution inside a
// hardened container (such as `factory-check` or `--network=none` Tier-0 checks).
type OneShotExecSpec struct {
	RunID             CanonicalRunID     `json:"run_id"`
	ContainerName     string             `json:"container_name,omitempty"`
	Scope             CanonicalRunScope  `json:"scope,omitempty"`
	Lane              config.Lane        `json:"lane,omitempty"`
	Image             string             `json:"image"`
	Runtime           string             `json:"runtime,omitempty"`
	User              string             `json:"user,omitempty"`
	WorkspaceDir      string             `json:"workspace_dir"`
	WorkspaceReadOnly bool               `json:"workspace_read_only,omitempty"`
	OutputDir         string             `json:"output_dir,omitempty"`
	SessionVolume     *SessionVolumeSpec `json:"session_volume,omitempty"`
	CacheMounts       CacheMountSpec     `json:"cache_mounts,omitempty"`
	ExtraMounts       []MountSpec        `json:"extra_mounts,omitempty"`
	NetworkNone       bool               `json:"network_none"`
	LLMProxyURL       string             `json:"llm_proxy_url,omitempty"`
	ProxyAuthCred     string             `json:"-"`
	RegProxyURL       string             `json:"reg_proxy_url,omitempty"`
	CPULimit          string             `json:"cpu_limit,omitempty"`
	MemoryLimit       string             `json:"memory_limit,omitempty"`
	PIDsLimit         int                `json:"pids_limit,omitempty"`
	TmpfsSize         string             `json:"tmpfs_size,omitempty"`
	HomeTmpfsSize     string             `json:"home_tmpfs_size,omitempty"`
	GoCacheTmpfsSize  string             `json:"gocache_tmpfs_size,omitempty"`
	StorageOptSize    string             `json:"storage_opt_size,omitempty"`
	WorkDir           string             `json:"work_dir,omitempty"`
	Command           []string           `json:"command"`
	Env               map[string]string  `json:"env,omitempty"`
	Labels            map[string]string  `json:"labels,omitempty"`
	Timeout           time.Duration      `json:"timeout,omitempty"`
	TempPaths         []string           `json:"temp_paths,omitempty"`
}

// OneShotExecResult holds exit status, bounded stdout/stderr, and diagnostics
// from RunOneShot.
type OneShotExecResult struct {
	RunID         CanonicalRunID `json:"run_id"`
	ContainerName string         `json:"container_name"`
	ExitCode      int            `json:"exit_code"`
	Stdout        string         `json:"stdout"`
	Stderr        string         `json:"stderr"`
	Duration      time.Duration  `json:"duration"`
	TimedOut      bool           `json:"timed_out,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
}

// ManagedContainerInfo represents a factory-managed container listed by label
// `factory.managed=true`.
type ManagedContainerInfo struct {
	ContainerID   string            `json:"container_id"`
	ContainerName string            `json:"container_name"`
	RunID         string            `json:"run_id,omitempty"`
	RunScope      CanonicalRunScope `json:"run_scope,omitempty"`
	SessionScope  string            `json:"session_scope,omitempty"`
	Lane          config.Lane       `json:"lane,omitempty"`
	Image         string            `json:"image"`
	State         string            `json:"state"`
	Status        string            `json:"status"`
	CreatedAt     time.Time         `json:"created_at,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}
