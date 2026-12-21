package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	sessionStateFilename = "factory-session.json"
	containerConfigPath  = "/etc/factory/opencode.json"
	defaultStopTimeout   = 20 * time.Second
	defaultAbortTimeout  = 5 * time.Second
)

var (
	_ agentruntime.AgentExecutionPort = (*OpenCodeAdapter)(nil)
	_ ContainerLauncher               = (*agentruntime.DockerRunner)(nil)
	_ ServerAuthReader                = (*agentruntime.DockerRunner)(nil)
)

// ContainerLauncher abstracts Docker sandbox operations needed by OpenCodeAdapter.
// *agentruntime.DockerRunner satisfies ContainerLauncher directly.
type ContainerLauncher interface {
	LaunchOpenCodeServe(ctx context.Context, opts agentruntime.OpenCodeServeOptions) (agentruntime.OpenCodeServeHandle, error)
	StopAndRemove(ctx context.Context, containerRef string) error
	InspectContainerBridgeIP(ctx context.Context, containerRef, networkName string) (string, error)
}

// ServerAuthReader recovers the per-run OPENCODE_SERVER_PASSWORD for an existing
// container during crash-recovery Reattach without persisting plaintext credentials
// in Postgres run_steps. *agentruntime.DockerRunner satisfies ServerAuthReader directly.
type ServerAuthReader interface {
	ReadServerAuth(ctx context.Context, containerRef string) (string, error)
}

// AuthoritativeUsageReader queries host-side authoritative LLM usage (such as
// llmproxy.RunTokenRegistry) without creating a Tier-1 sibling import.
type AuthoritativeUsageReader interface {
	GetRunUsage(ctx context.Context, runID string) (agentruntime.UsageReport, bool, error)
}

// AdapterConfig configures OpenCodeAdapter.
type AdapterConfig struct {
	Launcher             ContainerLauncher
	ServerAuthReader     ServerAuthReader
	UsageReader          AuthoritativeUsageReader
	HTTPClient           *http.Client
	StreamHTTPClient     *http.Client
	DefaultImage         string
	DefaultModels        []agentruntime.ModelInfo
	DefaultPort          int
	HealthTimeout        time.Duration
	HealthPollInterval   time.Duration
	HealthRequestTimeout time.Duration
	DisableExitWrapper   bool
	ServerAuthGenerator  func() (string, error)
	Now                  func() time.Time
}

// OpenCodeAdapter executes agent runs inside hardened `opencode serve` containers.
type OpenCodeAdapter struct {
	cfg              AdapterConfig
	launcher         ContainerLauncher
	serverAuthReader ServerAuthReader
	usageReader      AuthoritativeUsageReader
	defaultModels    []agentruntime.ModelInfo
	authGen          func() (string, error)
	now              func() time.Time

	mu           sync.Mutex
	runs         map[string]*managedRun
	cachedModels []agentruntime.ModelInfo
	liveClient   *Client
}

type managedRun struct {
	req        agentruntime.RunRequest
	readOnly   bool
	client     *Client
	launcher   ContainerLauncher
	cfgTempDir string
	now        func() time.Time
	cancelCtx  context.CancelFunc

	stopOnce sync.Once
	doneCh   chan struct{}

	mu            sync.Mutex
	handle        agentruntime.RunHandle
	status        agentruntime.RunStatus
	events        []agentruntime.StreamEvent
	streamedUsage core.LLMUsage
	closed        bool
	changed       chan struct{}
}

type persistedSessionState struct {
	SessionID string    `json:"session_id"`
	Scope     string    `json:"scope,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// NewAdapter validates cfg and constructs an OpenCodeAdapter.
func NewAdapter(cfg AdapterConfig) (*OpenCodeAdapter, error) {
	if cfg.Launcher == nil {
		return nil, errors.New("opencode adapter: Launcher is required")
	}
	if cfg.DefaultPort <= 0 {
		cfg.DefaultPort = agentruntime.DefaultOpenCodeServePort
	}
	models := slices.Clone(cfg.DefaultModels)
	if models == nil {
		models = defaultOpenCodeModels()
	}
	authGen := cfg.ServerAuthGenerator
	if authGen == nil {
		authGen = generateServerAuthHex
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &OpenCodeAdapter{
		cfg:              cfg,
		launcher:         cfg.Launcher,
		serverAuthReader: cfg.ServerAuthReader,
		usageReader:      cfg.UsageReader,
		defaultModels:    models,
		authGen:          authGen,
		now:              nowFn,
		runs:             make(map[string]*managedRun),
	}, nil
}

func defaultOpenCodeModels() []agentruntime.ModelInfo {
	return []agentruntime.ModelInfo{
		{ID: "anthropic/claude-sonnet-4-6", Alias: "standard", Provider: "anthropic", Name: "Claude Sonnet 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
		{ID: "anthropic/claude-haiku-4-5", Alias: "fast", Provider: "anthropic", Name: "Claude Haiku 4.5", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
		{ID: "anthropic/claude-opus-4-6", Alias: "frontier", Provider: "anthropic", Name: "Claude Opus 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
	}
}

func generateServerAuthHex() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate server auth: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Capabilities reports OpenCodeAdapter's runtime capabilities.
func (a *OpenCodeAdapter) Capabilities() agentruntime.AdapterCapabilities {
	return agentruntime.AdapterCapabilities{
		SupportsStreaming: true,
		SupportsReattach:  true,
		SupportsROPolicy:  true,
	}
}

// ListModels returns available models from a live opencode serve client, cached
// discovery, or configured defaults.
func (a *OpenCodeAdapter) ListModels(ctx context.Context) ([]agentruntime.ModelInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	a.mu.Lock()
	client := a.liveClient
	cached := slices.Clone(a.cachedModels)
	defaults := slices.Clone(a.defaultModels)
	a.mu.Unlock()

	if client != nil {
		if liveModels, err := client.ListModels(ctx); err == nil && len(liveModels) > 0 {
			a.mu.Lock()
			a.cachedModels = slices.Clone(liveModels)
			a.mu.Unlock()
			return liveModels, nil
		}
	}
	if len(cached) > 0 {
		return cached, nil
	}
	return defaults, nil
}

// Submit launches a hardened `opencode serve` container, resolves or creates the
// OpenCode session, subscribes to SSE events, and dispatches the initial prompt.
func (a *OpenCodeAdapter) Submit(ctx context.Context, req agentruntime.RunRequest) (agentruntime.RunHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agentruntime.RunHandle{}, err
	}
	if err := req.Validate(); err != nil {
		return agentruntime.RunHandle{}, err
	}
	if err := a.reserveRunSlot(req.RunID); err != nil {
		return agentruntime.RunHandle{}, err
	}
	handle, err := a.submitReservedRun(ctx, req)
	if err != nil {
		a.releaseReservedRun(req.RunID)
		return agentruntime.RunHandle{}, err
	}
	return handle, nil
}

func (a *OpenCodeAdapter) reserveRunSlot(runID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.runs[runID]; exists {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"duplicate_run_id",
			fmt.Sprintf("run %q already exists", runID),
			nil,
		)
	}
	a.runs[runID] = nil
	return nil
}

func (a *OpenCodeAdapter) releaseReservedRun(runID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cur, ok := a.runs[runID]; ok && cur == nil {
		delete(a.runs, runID)
	}
}

func (a *OpenCodeAdapter) submitReservedRun(ctx context.Context, req agentruntime.RunRequest) (agentruntime.RunHandle, error) {
	serveOpts, cfgTempDir, err := a.prepareServeOptions(req)
	if err != nil {
		return agentruntime.RunHandle{}, err
	}
	serveHandle, err := a.launcher.LaunchOpenCodeServe(ctx, serveOpts)
	if err != nil {
		_ = os.RemoveAll(cfgTempDir)
		return agentruntime.RunHandle{}, err
	}

	client, err := a.newClientForEndpoint(serveHandle.Endpoint, serveHandle.ServerAuth)
	if err != nil {
		a.cleanupContainer(ctx, serveHandle.ContainerID, cfgTempDir)
		return agentruntime.RunHandle{}, err
	}
	sessionID, err := a.resolveOrCreateSession(ctx, client, req)
	if err != nil {
		a.cleanupContainer(ctx, serveHandle.ContainerID, cfgTempDir)
		return agentruntime.RunHandle{}, err
	}

	return a.startTrackedRun(ctx, req, serveHandle, client, sessionID, cfgTempDir)
}

func (a *OpenCodeAdapter) startTrackedRun(
	ctx context.Context,
	req agentruntime.RunRequest,
	serveHandle agentruntime.OpenCodeServeHandle,
	client *Client,
	sessionID, cfgTempDir string,
) (agentruntime.RunHandle, error) {
	runCtx, cancelFn := newDetachedRunContext(ctx, req.Timeout)
	stream, err := client.OpenEventStream(runCtx)
	if err != nil {
		cancelFn()
		a.cleanupContainer(ctx, serveHandle.ContainerID, cfgTempDir)
		return agentruntime.RunHandle{}, err
	}
	if err := client.SendPromptAsync(ctx, sessionID, PromptRequest{
		Model:  req.Model,
		System: req.SystemPrompt,
		Prompt: req.Prompt,
	}); err != nil {
		_ = stream.Close()
		cancelFn()
		a.cleanupContainer(ctx, serveHandle.ContainerID, cfgTempDir)
		return agentruntime.RunHandle{}, err
	}

	a.cacheLiveModelsBestEffort(ctx, client)
	handle := buildRunHandle(req, serveHandle, sessionID)
	rec := newManagedRun(req, handle, client, a.launcher, cfgTempDir, a.now, cancelFn)
	a.registerActiveRun(req.RunID, rec, client)

	go rec.runLoop(runCtx, stream, func() { a.clearLiveClient(client) })
	return handle, nil
}

func newDetachedRunContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(parent)
	if timeout > 0 {
		return context.WithTimeout(base, timeout)
	}
	return context.WithCancel(base)
}

func newManagedRun(
	req agentruntime.RunRequest,
	handle agentruntime.RunHandle,
	client *Client,
	launcher ContainerLauncher,
	cfgTempDir string,
	nowFn func() time.Time,
	cancelFn context.CancelFunc,
) *managedRun {
	return &managedRun{
		req:        req,
		readOnly:   IsReadOnlyRequest(req),
		client:     client,
		launcher:   launcher,
		cfgTempDir: cfgTempDir,
		now:        nowFn,
		cancelCtx:  cancelFn,
		doneCh:     make(chan struct{}),
		handle:     handle,
		status: agentruntime.RunStatus{
			RunID:         req.RunID,
			State:         agentruntime.RunStateRunning,
			ContainerID:   handle.ContainerID,
			ContainerName: handle.ContainerName,
			SessionID:     handle.SessionID,
			Endpoint:      handle.Endpoint,
			StartedAt:     handle.StartedAt,
		},
		changed: make(chan struct{}),
	}
}

func (a *OpenCodeAdapter) registerActiveRun(runID string, rec *managedRun, client *Client) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs[runID] = rec
	a.liveClient = client
}

func (a *OpenCodeAdapter) clearLiveClient(client *Client) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.liveClient == client {
		a.liveClient = nil
	}
}

func (a *OpenCodeAdapter) cacheLiveModelsBestEffort(ctx context.Context, client *Client) {
	if models, err := client.ListModels(ctx); err == nil && len(models) > 0 {
		a.mu.Lock()
		a.cachedModels = slices.Clone(models)
		a.mu.Unlock()
	}
}

func (a *OpenCodeAdapter) prepareServeOptions(req agentruntime.RunRequest) (agentruntime.OpenCodeServeOptions, string, error) {
	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = strings.TrimSpace(a.cfg.DefaultImage)
	}
	if image == "" {
		return agentruntime.OpenCodeServeOptions{}, "", errors.New("opencode adapter: container image is required")
	}

	rawCfg, err := MarshalOpenCodeConfig(req)
	if err != nil {
		return agentruntime.OpenCodeServeOptions{}, "", err
	}
	cfgTempDir, cfgFilePath, err := writeTempOpenCodeConfig(rawCfg)
	if err != nil {
		return agentruntime.OpenCodeServeOptions{}, "", err
	}

	serverAuth, err := a.authGen()
	if err != nil {
		_ = os.RemoveAll(cfgTempDir)
		return agentruntime.OpenCodeServeOptions{}, "", err
	}

	containerSpec, err := buildContainerLaunchSpec(req, image, cfgFilePath)
	if err != nil {
		_ = os.RemoveAll(cfgTempDir)
		return agentruntime.OpenCodeServeOptions{}, "", err
	}

	return agentruntime.OpenCodeServeOptions{
		Container:            containerSpec,
		Port:                 a.cfg.DefaultPort,
		ServerAuth:           serverAuth,
		HealthTimeout:        a.cfg.HealthTimeout,
		HealthPollInterval:   a.cfg.HealthPollInterval,
		HealthRequestTimeout: a.cfg.HealthRequestTimeout,
		WrapWithExitWrapper:  !a.cfg.DisableExitWrapper,
		TempPaths:            []string{cfgTempDir},
	}, cfgTempDir, nil
}

func writeTempOpenCodeConfig(raw []byte) (string, string, error) {
	dir, err := os.MkdirTemp("", "factory-opencode-cfg-*")
	if err != nil {
		return "", "", fmt.Errorf("create opencode config temp dir: %w", err)
	}
	cfgPath := filepath.Join(dir, "opencode.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("write opencode config: %w", err)
	}
	return dir, cfgPath, nil
}

func buildContainerLaunchSpec(req agentruntime.RunRequest, image, cfgFilePath string) (agentruntime.ContainerLaunchSpec, error) {
	runID, err := agentruntime.ParseCanonicalRunID(req.RunID)
	if err != nil {
		return agentruntime.ContainerLaunchSpec{}, err
	}
	var sessScope agentruntime.CanonicalRunID
	if strings.TrimSpace(req.SessionScope) != "" {
		sessScope = agentruntime.CanonicalRunID(req.SessionScope)
	}
	var sessVol *agentruntime.SessionVolumeSpec
	if strings.TrimSpace(req.SessionDir) != "" {
		sessVol = &agentruntime.SessionVolumeSpec{
			Type:    agentruntime.MountTypeBind,
			Source:  req.SessionDir,
			ScopeID: req.SessionScope,
			Resume:  req.ResumeSession,
		}
	}
	envCopy := cloneEnvMap(req.ExtraEnv)
	envCopy["OPENCODE_CONFIG"] = containerConfigPath

	return agentruntime.ContainerLaunchSpec{
		RunID:             runID,
		SessionScope:      sessScope,
		Scope:             req.Scope,
		Lane:              req.Lane,
		Image:             image,
		WorkspaceDir:      req.WorkspaceDir,
		WorkspaceReadOnly: IsReadOnlyRequest(req),
		OutputDir:         req.OutputDir,
		SessionVolume:     sessVol,
		CacheMounts: agentruntime.CacheMountSpec{
			GoModCacheDir: req.GoModCacheDir,
			GoCacheDir:    req.GoCacheDir,
		},
		ExtraMounts: []agentruntime.MountSpec{{
			Type:     agentruntime.MountTypeBind,
			Source:   cfgFilePath,
			Target:   containerConfigPath,
			ReadOnly: true,
		}},
		LLMProxyURL:      req.LLMProxyURL,
		ProxyAuthCred:    req.RunCred,
		RequireProxyCred: strings.TrimSpace(req.RunCred) != "",
		RegProxyURL:      req.RegProxyURL,
		Env:              envCopy,
		Labels:           cloneEnvMap(req.Labels),
	}, nil
}

func (a *OpenCodeAdapter) resolveOrCreateSession(ctx context.Context, client *Client, req agentruntime.RunRequest) (string, error) {
	if req.ResumeSession && strings.TrimSpace(req.SessionDir) != "" {
		if savedID, ok := readPersistedSessionID(req.SessionDir); ok {
			sess, err := client.GetSession(ctx, savedID)
			if err == nil && strings.TrimSpace(sess.ID) != "" {
				_ = writePersistedSessionID(req.SessionDir, sess.ID, string(req.Scope), a.now().UTC())
				return sess.ID, nil
			}
		}
	}

	sess, err := client.CreateSession(ctx, CreateSessionRequest{
		Title: req.RunID,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(req.SessionDir) != "" {
		if err := writePersistedSessionID(req.SessionDir, sess.ID, string(req.Scope), a.now().UTC()); err != nil {
			return "", err
		}
	}
	return sess.ID, nil
}

func readPersistedSessionID(sessionDir string) (string, bool) {
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return "", false
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(sessionStateFilename)
	if err != nil {
		return "", false
	}
	var st persistedSessionState
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", false
	}
	id := strings.TrimSpace(st.SessionID)
	return id, id != ""
}

func writePersistedSessionID(sessionDir, sessionID, scope string, now time.Time) error {
	if err := os.MkdirAll(sessionDir, 0o750); err != nil {
		return fmt.Errorf("create session dir %s: %w", sessionDir, err)
	}
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return fmt.Errorf("open session dir %s: %w", sessionDir, err)
	}
	defer func() { _ = root.Close() }()

	payload, err := json.MarshalIndent(persistedSessionState{
		SessionID: sessionID,
		Scope:     scope,
		UpdatedAt: now,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session state: %w", err)
	}
	if err := root.WriteFile(sessionStateFilename, append(payload, '\n'), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", sessionStateFilename, err)
	}
	return nil
}

// Reattach reconnects to an already-running `opencode serve` container recorded in
// factory.run_steps without launching a duplicate container.
func (a *OpenCodeAdapter) Reattach(ctx context.Context, handle agentruntime.RunHandle, serverAuth string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := agentruntime.ParseCanonicalRunID(handle.RunID); err != nil {
		return err
	}
	if err := handle.Scope.Validate(); err != nil {
		return err
	}
	if a.hasRun(handle.RunID) {
		return nil
	}

	endpoint, err := a.resolveReattachEndpoint(ctx, handle)
	if err != nil {
		return err
	}
	resolvedAuth, err := a.resolveReattachServerAuth(ctx, handle, serverAuth)
	if err != nil {
		return err
	}
	client, err := a.newClientForEndpoint(endpoint, resolvedAuth)
	if err != nil {
		return err
	}
	if _, err := client.Health(ctx); err != nil {
		return fmt.Errorf("reattach health check failed: %w", err)
	}
	if strings.TrimSpace(handle.SessionID) != "" {
		if _, err := client.GetSession(ctx, handle.SessionID); err != nil {
			return fmt.Errorf("reattach session check failed: %w", err)
		}
	}

	handle.ServerAuth = resolvedAuth
	return a.attachExistingStream(ctx, handle, endpoint, client)
}

func (a *OpenCodeAdapter) resolveReattachServerAuth(ctx context.Context, handle agentruntime.RunHandle, explicitAuth string) (string, error) {
	if trimmed := strings.TrimSpace(explicitAuth); trimmed != "" {
		return trimmed, nil
	}
	if trimmed := strings.TrimSpace(handle.ServerAuth); trimmed != "" {
		return trimmed, nil
	}
	reader := a.serverAuthReader
	if reader == nil {
		if r, ok := a.launcher.(ServerAuthReader); ok {
			reader = r
		}
	}
	if reader == nil {
		return "", workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"reattach_missing_server_auth",
			"reattach requires OPENCODE_SERVER_PASSWORD or a ServerAuthReader",
			nil,
		)
	}
	ref := firstNonEmpty(handle.ContainerID, handle.ContainerName)
	if ref == "" {
		return "", errors.New("reattach server auth lookup requires ContainerID or ContainerName")
	}
	val, err := reader.ReadServerAuth(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("reattach server auth lookup failed: %w", err)
	}
	if trimmed := strings.TrimSpace(val); trimmed != "" {
		return trimmed, nil
	}
	return "", workflow.NewWorkflowError(
		workflow.ErrorClassTransientInfra,
		"reattach_empty_server_auth",
		"reattach server auth lookup returned empty OPENCODE_SERVER_PASSWORD",
		nil,
	)
}

func (a *OpenCodeAdapter) hasRun(runID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.runs[runID]
	return ok
}

func (a *OpenCodeAdapter) resolveReattachEndpoint(ctx context.Context, handle agentruntime.RunHandle) (string, error) {
	if ep := strings.TrimSpace(handle.Endpoint); ep != "" {
		return ep, nil
	}
	ip := strings.TrimSpace(handle.BridgeIP)
	if ip == "" {
		ref := firstNonEmpty(handle.ContainerID, handle.ContainerName)
		if ref == "" {
			return "", errors.New("reattach requires Endpoint, BridgeIP, or ContainerID/ContainerName")
		}
		bridgeNet := strings.TrimSpace(handle.BridgeNetwork)
		if bridgeNet == "" {
			if handle.Scope.IsUntrusted() {
				bridgeNet = agentruntime.DefaultUntrustedBridgeName
			} else {
				bridgeNet = agentruntime.DefaultWriterBridgeName
			}
		}
		resolvedIP, err := a.launcher.InspectContainerBridgeIP(ctx, ref, bridgeNet)
		if err != nil {
			return "", err
		}
		ip = resolvedIP
	}
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(a.cfg.DefaultPort)), nil
}

func (a *OpenCodeAdapter) attachExistingStream(ctx context.Context, handle agentruntime.RunHandle, endpoint string, client *Client) error {
	if err := a.reserveRunSlot(handle.RunID); err != nil {
		return nil
	}
	runCtx, cancelFn := newDetachedRunContext(ctx, 0)
	stream, err := client.OpenEventStream(runCtx)
	if err != nil {
		cancelFn()
		a.releaseReservedRun(handle.RunID)
		return err
	}

	reattachedHandle := handle
	reattachedHandle.Endpoint = endpoint
	reattachedHandle.Reattached = true
	if reattachedHandle.StartedAt.IsZero() {
		reattachedHandle.StartedAt = a.now().UTC()
	}
	req := agentruntime.RunRequest{
		RunID:        handle.RunID,
		SessionScope: handle.SessionScope,
		Scope:        handle.Scope,
		ReadOnly:     handle.Scope.IsUntrusted(),
	}
	rec := newManagedRun(req, reattachedHandle, client, a.launcher, "", a.now, cancelFn)
	a.registerActiveRun(handle.RunID, rec, client)

	go rec.runLoop(runCtx, stream, func() { a.clearLiveClient(client) })
	return nil
}

// Stream emits events for runID until completion, cancellation, or ctx cancellation.
func (a *OpenCodeAdapter) Stream(ctx context.Context, runID string) (<-chan agentruntime.StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := a.lookupRun(runID)
	if err != nil {
		return nil, err
	}
	out := make(chan agentruntime.StreamEvent, 32)
	go rec.pumpSubscriber(ctx, out)
	return out, nil
}

// Status returns the current or final RunStatus for runID.
func (a *OpenCodeAdapter) Status(_ context.Context, runID string) (agentruntime.RunStatus, error) {
	rec, err := a.lookupRun(runID)
	if err != nil {
		return agentruntime.RunStatus{}, err
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.status, nil
}

// Cancel aborts the active OpenCode session, triggers container stop (exporting
// /output/run.bundle via exit-wrapper), transitions to RunStateCancelled, and closes Stream.
func (a *OpenCodeAdapter) Cancel(ctx context.Context, runID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rec, err := a.lookupRun(runID)
	if err != nil {
		return err
	}

	abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultAbortTimeout)
	_ = rec.client.AbortSession(abortCtx, rec.handle.SessionID)
	abortCancel()

	rec.stopContainer(ctx)

	rec.mu.Lock()
	if !rec.status.State.IsTerminal() {
		now := rec.now().UTC()
		rec.status.State = agentruntime.RunStateCancelled
		rec.status.EndedAt = now
		if rec.status.Message == "" {
			rec.status.Message = "run cancelled"
		}
		rec.recordOutputArtifactLocked()
		rec.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventStatus,
			Timestamp: now,
			RunID:     runID,
			SessionID: rec.handle.SessionID,
			Content:   "cancelled",
		})
		rec.closeLocked()
	}
	rec.mu.Unlock()

	rec.cancelCtx()
	<-rec.doneCh
	return nil
}

// GetUsage returns authoritative usage from UsageReader when available (Authoritative: true),
// falling back to streamed usage when UsageReader is nil or lacks the run.
func (a *OpenCodeAdapter) GetUsage(ctx context.Context, runID string) (agentruntime.UsageReport, error) {
	rec, err := a.lookupRun(runID)
	if err != nil {
		return agentruntime.UsageReport{}, err
	}
	if a.usageReader != nil {
		rep, ok, err := a.usageReader.GetRunUsage(ctx, runID)
		if err != nil {
			return agentruntime.UsageReport{}, err
		}
		if ok {
			rep.Authoritative = true
			if rep.RunID == "" {
				rep.RunID = runID
			}
			if rep.TotalTokens <= 0 {
				rep.TotalTokens = sumUsage(rep.Usage)
			}
			if rep.Source == "" {
				rep.Source = "llmproxy"
			}
			return rep, nil
		}
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	return agentruntime.UsageReport{
		RunID:         runID,
		Model:         rec.req.Model,
		Usage:         rec.streamedUsage,
		TotalTokens:   sumUsage(rec.streamedUsage),
		Authoritative: false,
		Source:        "opencode_stream",
	}, nil
}

func (a *OpenCodeAdapter) lookupRun(runID string) (*managedRun, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec, ok := a.runs[runID]
	if !ok || rec == nil {
		return nil, fmt.Errorf("%w: %s", agentruntime.ErrRunNotFound, runID)
	}
	return rec, nil
}

func (a *OpenCodeAdapter) newClientForEndpoint(endpoint, serverAuth string) (*Client, error) {
	return NewClient(ClientConfig{
		Endpoint:         endpoint,
		ServerAuth:       serverAuth,
		HTTPClient:       a.cfg.HTTPClient,
		StreamHTTPClient: a.cfg.StreamHTTPClient,
		Now:              a.now,
	})
}

func (a *OpenCodeAdapter) cleanupContainer(ctx context.Context, containerID, cfgTempDir string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultStopTimeout)
	defer cancel()
	if strings.TrimSpace(containerID) != "" {
		_ = a.launcher.StopAndRemove(cleanCtx, containerID)
	}
	if cfgTempDir != "" {
		_ = os.RemoveAll(cfgTempDir)
	}
}

func (r *managedRun) runLoop(runCtx context.Context, stream *EventStream, onExit func()) {
	defer close(r.doneCh)
	defer onExit()
	defer r.cancelCtx()

	rawCh := make(chan agentruntime.StreamEvent, 32)
	pumpErrCh := make(chan error, 1)
	go func() {
		pumpErrCh <- stream.Pump(runCtx, r.req.RunID, r.handle.SessionID, rawCh)
		close(rawCh)
	}()

	r.consumeStreamEvents(runCtx, rawCh)

	ctxErr := runCtx.Err()
	_ = stream.Close()
	r.cancelCtx()
	pumpErr := <-pumpErrCh
	r.stopContainer(runCtx)
	r.finalizeRemainingState(ctxErr, pumpErr)
}

func (r *managedRun) consumeStreamEvents(runCtx context.Context, rawCh <-chan agentruntime.StreamEvent) {
	for {
		select {
		case <-runCtx.Done():
			return
		case ev, ok := <-rawCh:
			if !ok {
				return
			}
			if r.readOnly && isMutatingEvent(ev) {
				r.handleReadOnlyViolation(runCtx)
				return
			}
			if r.handleTranslatedEvent(runCtx, ev) {
				return
			}
		}
	}
}

func (r *managedRun) handleTranslatedEvent(ctx context.Context, ev agentruntime.StreamEvent) bool {
	switch ev.Type {
	case agentruntime.StreamEventCompleted:
		r.stopContainer(ctx)
		r.finishSucceeded(ev)
		return true
	case agentruntime.StreamEventError:
		if ev.Final {
			r.stopContainer(ctx)
			r.finishFailed(ev)
			return true
		}
	case agentruntime.StreamEventStatus, agentruntime.StreamEventOutput,
		agentruntime.StreamEventToolCall, agentruntime.StreamEventToolResult,
		agentruntime.StreamEventFileEdit, agentruntime.StreamEventCheckResult,
		agentruntime.StreamEventUsage:
	default:
	}

	r.mu.Lock()
	if !r.closed && !r.status.State.IsTerminal() {
		r.appendEventLocked(ev)
	}
	r.mu.Unlock()
	return false
}

func (r *managedRun) handleReadOnlyViolation(ctx context.Context) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultAbortTimeout)
	_ = r.client.AbortSession(abortCtx, r.handle.SessionID)
	cancel()

	r.stopContainer(ctx)

	err := workflow.NewWorkflowError(
		workflow.ErrorClassTerminalPolicy,
		"readonly_policy_violation",
		"mutating tool disallowed for read-only or untrusted run",
		nil,
	)
	r.finishFailed(agentruntime.StreamEvent{
		Type:      agentruntime.StreamEventError,
		Timestamp: r.now().UTC(),
		RunID:     r.req.RunID,
		SessionID: r.handle.SessionID,
		Error:     err.Error(),
		Final:     true,
	})
}

func (r *managedRun) finishSucceeded(ev agentruntime.StreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	r.status.State = agentruntime.RunStateSucceeded
	r.status.EndedAt = r.now().UTC()
	r.recordOutputArtifactLocked()
	r.appendEventLocked(ev)
	r.closeLocked()
}

func (r *managedRun) finishFailed(ev agentruntime.StreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	r.status.State = agentruntime.RunStateFailed
	r.status.ExitCode = 1
	r.status.Error = ev.Error
	r.status.EndedAt = r.now().UTC()
	r.recordOutputArtifactLocked()
	r.appendEventLocked(ev)
	r.closeLocked()
}

func (r *managedRun) finalizeRemainingState(ctxErr, pumpErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	now := r.now().UTC()
	r.recordOutputArtifactLocked()
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		r.status.State = agentruntime.RunStateTimedOut
		r.status.Error = ctxErr.Error()
		r.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventError,
			Timestamp: now,
			RunID:     r.req.RunID,
			SessionID: r.handle.SessionID,
			Error:     r.status.Error,
			Final:     true,
		})
	} else if ctxErr != nil {
		r.status.State = agentruntime.RunStateCancelled
		r.status.Message = "run cancelled"
	} else {
		r.status.State = agentruntime.RunStateFailed
		r.status.ExitCode = 1
		errMsg := "opencode event stream ended before session idle"
		if pumpErr != nil {
			errMsg = fmt.Sprintf("%s: %v", errMsg, pumpErr)
		}
		r.status.Error = errMsg
		r.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventError,
			Timestamp: now,
			RunID:     r.req.RunID,
			SessionID: r.handle.SessionID,
			Error:     r.status.Error,
			Final:     true,
		})
	}
	r.status.EndedAt = now
	r.closeLocked()
}

func (r *managedRun) stopContainer(ctx context.Context) {
	r.stopOnce.Do(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultStopTimeout)
		defer cancel()
		ref := firstNonEmpty(r.handle.ContainerID, r.handle.ContainerName)
		if ref != "" {
			_ = r.launcher.StopAndRemove(stopCtx, ref)
		}
		if r.cfgTempDir != "" {
			_ = os.RemoveAll(r.cfgTempDir)
		}
	})
}

func (r *managedRun) recordOutputArtifactLocked() {
	outDir := strings.TrimSpace(r.req.OutputDir)
	if outDir == "" {
		return
	}
	bundlePath := filepath.Join(outDir, "run.bundle")
	if info, err := os.Stat(bundlePath); err == nil && !info.IsDir() {
		r.status.BundlePath = bundlePath
		return
	}
	patchPath := filepath.Join(outDir, "run.patch")
	if info, err := os.Stat(patchPath); err == nil && !info.IsDir() {
		r.status.PatchPath = patchPath
	}
}

func (r *managedRun) appendEventLocked(ev agentruntime.StreamEvent) {
	r.events = append(r.events, ev)
	if ev.Usage != nil && ev.Type != agentruntime.StreamEventCompleted {
		r.streamedUsage.InputTokens += ev.Usage.Usage.InputTokens
		r.streamedUsage.OutputTokens += ev.Usage.Usage.OutputTokens
		r.streamedUsage.CacheReadTokens += ev.Usage.Usage.CacheReadTokens
		r.streamedUsage.CacheWriteTokens += ev.Usage.Usage.CacheWriteTokens
		r.streamedUsage.CostUSD += ev.Usage.Usage.CostUSD
	}
	r.signalChangeLocked()
}

func (r *managedRun) closeLocked() {
	if r.closed {
		return
	}
	r.closed = true
	r.signalChangeLocked()
}

func (r *managedRun) signalChangeLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *managedRun) pumpSubscriber(ctx context.Context, out chan<- agentruntime.StreamEvent) {
	defer close(out)
	cursor := 0
	for {
		r.mu.Lock()
		batch := slices.Clone(r.events[cursor:])
		cursor += len(batch)
		isClosed := r.closed
		waitCh := r.changed
		r.mu.Unlock()

		for _, ev := range batch {
			select {
			case <-ctx.Done():
				return
			case out <- ev:
			}
		}
		if isClosed {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-waitCh:
		}
	}
}

func buildRunHandle(req agentruntime.RunRequest, serveHandle agentruntime.OpenCodeServeHandle, sessionID string) agentruntime.RunHandle {
	sessScope := strings.TrimSpace(req.SessionScope)
	if sessScope == "" {
		sessScope = req.RunID
	}
	return agentruntime.RunHandle{
		RunID:         req.RunID,
		SessionScope:  sessScope,
		Scope:         req.Scope,
		ContainerID:   serveHandle.ContainerID,
		ContainerName: serveHandle.ContainerName,
		SessionID:     sessionID,
		BridgeNetwork: serveHandle.BridgeNetwork,
		BridgeIP:      serveHandle.BridgeIP,
		Endpoint:      serveHandle.Endpoint,
		ServerAuth:    serveHandle.ServerAuth,
		StartedAt:     serveHandle.StartedAt,
	}
}

func isMutatingEvent(ev agentruntime.StreamEvent) bool {
	if ev.Type == agentruntime.StreamEventFileEdit {
		return true
	}
	if ev.Type != agentruntime.StreamEventToolCall && ev.Type != agentruntime.StreamEventToolResult && ev.Type != agentruntime.StreamEventCheckResult {
		return false
	}
	tool := strings.ToLower(strings.TrimSpace(ev.ToolName))
	if isFileMutatingTool(tool) || tool == "bash" || tool == "factory-check" {
		return true
	}
	return false
}

func sumUsage(u core.LLMUsage) int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func cloneEnvMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
