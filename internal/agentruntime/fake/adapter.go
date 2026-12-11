// Package fake implements an in-memory, deterministic FakeAgentAdapter satisfying
// agentruntime.AgentExecutionPort for millisecond unit/E2E tests and dry_run mode.
package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var _ agentruntime.AgentExecutionPort = (*FakeAgentAdapter)(nil)

const (
	defaultBundleFilename = "run.bundle"
	defaultBaseRef        = "refs/factory/base"
	defaultGitTimeout     = 30 * time.Second
)

// WorkspaceMutator applies custom workspace edits during a scripted FakeAgentAdapter run.
type WorkspaceMutator func(ctx context.Context, req agentruntime.RunRequest) error

// LaneAttemptKey keys scripted runs by workflow lane and 1-based attempt number.
type LaneAttemptKey struct {
	Lane    config.Lane
	Attempt int
}

// ScriptedRun defines the scripted behavior, stream events, workspace mutations,
// blocking synchronization channels, and final status for a FakeAgentAdapter run.
type ScriptedRun struct {
	Events          []agentruntime.StreamEvent
	Mutator         WorkspaceMutator
	Files           map[string]string
	CommitMessage   string
	CreateBundle    bool
	BundleFilename  string
	BaseRef         string
	Usage           *agentruntime.UsageReport
	FinalState      agentruntime.RunState
	ExitCode        int
	Message         string
	Error           string
	SubmitErr       error
	ReattachErr     error
	StartedCh       chan<- struct{}
	WaitBeforeStart <-chan struct{}
	BlockCh         <-chan struct{}
	HoldUntilCancel bool
	EventDelay      time.Duration
	AutoComplete    *bool
}

// Config configures FakeAgentAdapter capabilities, scripted runs, models, and clock.
type Config struct {
	Clock         core.Clock
	Capabilities  *agentruntime.AdapterCapabilities
	Models        []agentruntime.ModelInfo
	ListModelsErr error
	ByRunID       map[string]ScriptedRun
	ByLaneAttempt map[LaneAttemptKey]ScriptedRun
	ByLane        map[config.Lane]ScriptedRun
	Queue         []ScriptedRun
	Default       *ScriptedRun
}

type utcWallClock struct{}

func (utcWallClock) Now() time.Time { return time.Now().UTC() }

// FakeAgentAdapter is a deterministic, thread-safe in-memory implementation of
// agentruntime.AgentExecutionPort supporting scripted streams, workspace mutations,
// git bundle export, configurable capabilities, and blocking cancel/watchdog gates.
type FakeAgentAdapter struct {
	clock         core.Clock
	caps          agentruntime.AdapterCapabilities
	models        []agentruntime.ModelInfo
	listModelsErr error

	mu            sync.Mutex
	byRunID       map[string]ScriptedRun
	byLaneAttempt map[LaneAttemptKey]ScriptedRun
	byLane        map[config.Lane]ScriptedRun
	queue         []ScriptedRun
	defaultScript *ScriptedRun
	runs          map[string]*fakeRun
	submitted     []agentruntime.RunRequest
}

type fakeRun struct {
	req           agentruntime.RunRequest
	script        ScriptedRun
	handle        agentruntime.RunHandle
	cancelFn      context.CancelFunc
	clock         core.Clock
	caps          agentruntime.AdapterCapabilities
	mu            sync.Mutex
	status        agentruntime.RunStatus
	events        []agentruntime.StreamEvent
	streamedUsage core.LLMUsage
	closed        bool
	changed       chan struct{}
	cancelCount   int
	reattachCount int
}

// NewFakeAgentAdapter constructs a FakeAgentAdapter from cfg.
func NewFakeAgentAdapter(cfg Config) *FakeAgentAdapter {
	clk := cfg.Clock
	if clk == nil {
		clk = utcWallClock{}
	}
	caps := agentruntime.AdapterCapabilities{
		SupportsStreaming: true,
		SupportsReattach:  true,
		SupportsROPolicy:  true,
	}
	if cfg.Capabilities != nil {
		caps = *cfg.Capabilities
	}
	models := slices.Clone(cfg.Models)
	if models == nil {
		models = defaultFakeModels()
	}

	return &FakeAgentAdapter{
		clock:         clk,
		caps:          caps,
		models:        models,
		listModelsErr: cfg.ListModelsErr,
		byRunID:       copyRunMap(cfg.ByRunID),
		byLaneAttempt: copyLaneAttemptMap(cfg.ByLaneAttempt),
		byLane:        copyLaneMap(cfg.ByLane),
		queue:         slices.Clone(cfg.Queue),
		defaultScript: cloneScriptPtr(cfg.Default),
		runs:          make(map[string]*fakeRun),
	}
}

func defaultFakeModels() []agentruntime.ModelInfo {
	return []agentruntime.ModelInfo{
		{ID: "anthropic/claude-sonnet-4-6", Alias: "standard", Provider: "anthropic", Name: "Claude Sonnet 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
		{ID: "anthropic/claude-haiku-4-5", Alias: "fast", Provider: "anthropic", Name: "Claude Haiku 4.5", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
		{ID: "anthropic/claude-opus-4-6", Alias: "frontier", Provider: "anthropic", Name: "Claude Opus 4.6", ContextWindow: 200000, SupportsTools: true, SupportsCache: true},
	}
}

// Enqueue appends scripted runs consumed FIFO by Submit when no specific key matches.
func (a *FakeAgentAdapter) Enqueue(runs ...ScriptedRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queue = append(a.queue, runs...)
}

// SetScriptForRunID registers a scripted run for an exact RunID.
func (a *FakeAgentAdapter) SetScriptForRunID(runID string, script ScriptedRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byRunID[runID] = script
}

// SetScriptForLane registers a scripted run for a workflow lane.
func (a *FakeAgentAdapter) SetScriptForLane(lane config.Lane, script ScriptedRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byLane[lane] = script
}

// SetScriptForLaneAttempt registers a scripted run for a (Lane, Attempt) pair.
func (a *FakeAgentAdapter) SetScriptForLaneAttempt(lane config.Lane, attempt int, script ScriptedRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byLaneAttempt[LaneAttemptKey{Lane: lane, Attempt: attempt}] = script
}

// Capabilities reports the configured AdapterCapabilities.
func (a *FakeAgentAdapter) Capabilities() agentruntime.AdapterCapabilities {
	return a.caps
}

// ListModels returns the configured or default ModelInfo entries.
func (a *FakeAgentAdapter) ListModels(ctx context.Context) ([]agentruntime.ModelInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if a.listModelsErr != nil {
		return nil, a.listModelsErr
	}
	return slices.Clone(a.models), nil
}

// Submit validates req, selects the matching ScriptedRun, creates a RunHandle, and
// launches asynchronous scripted execution.
func (a *FakeAgentAdapter) Submit(ctx context.Context, req agentruntime.RunRequest) (agentruntime.RunHandle, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return agentruntime.RunHandle{}, err
		}
	}
	if err := req.Validate(); err != nil {
		return agentruntime.RunHandle{}, err
	}

	a.mu.Lock()
	if _, exists := a.runs[req.RunID]; exists {
		a.mu.Unlock()
		return agentruntime.RunHandle{}, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"duplicate_run_id",
			fmt.Sprintf("run %q already exists", req.RunID),
			nil,
		)
	}
	script := a.resolveScriptLocked(req)
	if script.SubmitErr != nil {
		a.mu.Unlock()
		return agentruntime.RunHandle{}, script.SubmitErr
	}

	now := a.clock.Now().UTC()
	handle := buildFakeRunHandle(req, now)
	runCtx, cancelFn := newRunContext(req.Timeout)
	run := &fakeRun{
		req:      req,
		script:   script,
		handle:   handle,
		cancelFn: cancelFn,
		clock:    a.clock,
		caps:     a.caps,
		status: agentruntime.RunStatus{
			RunID:         req.RunID,
			State:         agentruntime.RunStateRunning,
			ContainerID:   handle.ContainerID,
			ContainerName: handle.ContainerName,
			SessionID:     handle.SessionID,
			Endpoint:      handle.Endpoint,
			StartedAt:     now,
		},
		changed: make(chan struct{}),
	}
	a.runs[req.RunID] = run
	a.submitted = append(a.submitted, req)
	a.mu.Unlock()

	go run.execute(runCtx)
	return handle, nil
}

func newRunContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(context.Background(), timeout)
	}
	return context.WithCancel(context.Background())
}

func buildFakeRunHandle(req agentruntime.RunRequest, startedAt time.Time) agentruntime.RunHandle {
	bridgeNet := agentruntime.DefaultWriterBridgeName
	bridgeIP := "10.200.28.42"
	if req.Scope.IsUntrusted() {
		bridgeNet = agentruntime.DefaultUntrustedBridgeName
		bridgeIP = "10.200.29.42"
	}
	sessionScope := strings.TrimSpace(req.SessionScope)
	if sessionScope == "" {
		sessionScope = req.RunID
	}
	return agentruntime.RunHandle{
		RunID:         req.RunID,
		SessionScope:  sessionScope,
		Scope:         req.Scope,
		ContainerID:   "fake-cid-" + req.RunID,
		ContainerName: "factory-fake-" + req.RunID,
		SessionID:     "fake-sess-" + sessionScope,
		BridgeNetwork: bridgeNet,
		BridgeIP:      bridgeIP,
		Endpoint:      fmt.Sprintf("http://%s:%d", bridgeIP, agentruntime.DefaultOpenCodeServePort),
		StartedAt:     startedAt,
	}
}

// Stream returns a channel streaming all events emitted for runID until completion or ctx cancellation.
func (a *FakeAgentAdapter) Stream(ctx context.Context, runID string) (<-chan agentruntime.StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := a.lookupRun(runID)
	if err != nil {
		return nil, err
	}

	out := make(chan agentruntime.StreamEvent, 16)
	go run.pumpStream(ctx, out)
	return out, nil
}

// Status returns the current or terminal RunStatus for runID.
func (a *FakeAgentAdapter) Status(_ context.Context, runID string) (agentruntime.RunStatus, error) {
	run, err := a.lookupRun(runID)
	if err != nil {
		return agentruntime.RunStatus{}, err
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.status, nil
}

// Cancel transitions an active run to RunStateCancelled and closes its event stream.
func (a *FakeAgentAdapter) Cancel(_ context.Context, runID string) error {
	run, err := a.lookupRun(runID)
	if err != nil {
		return err
	}

	run.mu.Lock()
	run.cancelCount++
	if !run.status.State.IsTerminal() {
		run.status.State = agentruntime.RunStateCancelled
		run.status.EndedAt = run.clock.Now().UTC()
		if run.status.Message == "" {
			run.status.Message = "run cancelled"
		}
		run.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventStatus,
			RunID:     runID,
			SessionID: run.handle.SessionID,
			Timestamp: run.status.EndedAt,
			Content:   "cancelled",
		})
		run.closeLocked()
	}
	cancelFn := run.cancelFn
	run.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	return nil
}

// GetUsage returns the scripted or accumulated UsageReport for runID.
func (a *FakeAgentAdapter) GetUsage(_ context.Context, runID string) (agentruntime.UsageReport, error) {
	run, err := a.lookupRun(runID)
	if err != nil {
		return agentruntime.UsageReport{}, err
	}
	run.mu.Lock()
	defer run.mu.Unlock()

	if run.script.Usage != nil {
		rep := *run.script.Usage
		if rep.RunID == "" {
			rep.RunID = runID
		}
		if rep.TotalTokens <= 0 {
			rep.TotalTokens = sumLLMUsageTokens(rep.Usage)
		}
		return rep, nil
	}

	return agentruntime.UsageReport{
		RunID:         runID,
		Model:         run.req.Model,
		Usage:         run.streamedUsage,
		TotalTokens:   sumLLMUsageTokens(run.streamedUsage),
		Authoritative: true,
		Source:        "fake",
	}, nil
}

// Reattach validates handle against the tracked run without launching a duplicate container.
func (a *FakeAgentAdapter) Reattach(ctx context.Context, handle agentruntime.RunHandle) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if !a.caps.SupportsReattach {
		return workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"reattach_unsupported",
			"adapter does not support reattach",
			nil,
		)
	}
	run, err := a.lookupRun(handle.RunID)
	if err != nil {
		return err
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.script.ReattachErr != nil {
		return run.script.ReattachErr
	}
	run.reattachCount++
	return nil
}

// SubmittedRequests returns a copy of all RunRequests accepted by Submit.
func (a *FakeAgentAdapter) SubmittedRequests() []agentruntime.RunRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.submitted)
}

// CancelCount returns how many times Cancel was called for runID.
func (a *FakeAgentAdapter) CancelCount(runID string) int {
	run, err := a.lookupRun(runID)
	if err != nil {
		return 0
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.cancelCount
}

// ReattachCount returns how many times Reattach succeeded for runID.
func (a *FakeAgentAdapter) ReattachCount(runID string) int {
	run, err := a.lookupRun(runID)
	if err != nil {
		return 0
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.reattachCount
}

func (a *FakeAgentAdapter) lookupRun(runID string) (*fakeRun, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run, ok := a.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", agentruntime.ErrRunNotFound, runID)
	}
	return run, nil
}

func (a *FakeAgentAdapter) resolveScriptLocked(req agentruntime.RunRequest) ScriptedRun {
	if s, ok := a.byRunID[req.RunID]; ok {
		return s
	}
	if req.Attempt > 0 {
		if s, ok := a.byLaneAttempt[LaneAttemptKey{Lane: req.Lane, Attempt: req.Attempt}]; ok {
			return s
		}
	}
	if s, ok := a.byLane[req.Lane]; ok {
		return s
	}
	if len(a.queue) > 0 {
		s := a.queue[0]
		a.queue = a.queue[1:]
		return s
	}
	if a.defaultScript != nil {
		return *a.defaultScript
	}
	return defaultHappyScript(req)
}

func defaultHappyScript(req agentruntime.RunRequest) ScriptedRun {
	return ScriptedRun{
		Events: []agentruntime.StreamEvent{
			{Type: agentruntime.StreamEventStatus, Content: "running"},
			{
				Type: agentruntime.StreamEventUsage,
				Usage: &agentruntime.UsageReport{
					RunID:  req.RunID,
					Model:  req.Model,
					Source: "fake",
					Usage: core.LLMUsage{
						InputTokens:  100,
						OutputTokens: 25,
						CostUSD:      0.001,
					},
				},
			},
		},
		FinalState: agentruntime.RunStateSucceeded,
	}
}

func (r *fakeRun) execute(ctx context.Context) {
	defer r.cancelFn()
	if r.script.StartedCh != nil {
		close(r.script.StartedCh)
	}
	if !waitGate(ctx, r.script.WaitBeforeStart) {
		r.finishContextAbort(ctx)
		return
	}
	if r.violatesReadOnlyPolicy() {
		r.failReadOnlyViolation()
		return
	}
	if !r.streamScriptedEvents(ctx) {
		r.finishContextAbort(ctx)
		return
	}
	if !r.waitAfterEvents(ctx) {
		r.finishContextAbort(ctx)
		return
	}
	bundlePath, err := r.applyWorkspaceAndBundle(ctx)
	if err != nil {
		r.finishError(agentruntime.RunStateFailed, 1, err.Error())
		return
	}
	r.finalizeSuccessOrConfigured(bundlePath)
}

func (r *fakeRun) violatesReadOnlyPolicy() bool {
	if !r.caps.SupportsROPolicy {
		return false
	}
	if !r.req.ReadOnly && !r.req.Scope.IsUntrusted() {
		return false
	}
	if r.script.Mutator != nil || len(r.script.Files) > 0 || r.script.CreateBundle {
		return true
	}
	for _, ev := range r.script.Events {
		if ev.Type == agentruntime.StreamEventFileEdit {
			return true
		}
	}
	return false
}

func (r *fakeRun) failReadOnlyViolation() {
	err := workflow.NewWorkflowError(
		workflow.ErrorClassTerminalPolicy,
		"readonly_policy_violation",
		"workspace mutation disallowed for read-only or untrusted run",
		nil,
	)
	r.finishError(agentruntime.RunStateFailed, 1, err.Error())
}

func (r *fakeRun) streamScriptedEvents(ctx context.Context) bool {
	for _, rawEv := range r.script.Events {
		if ctx.Err() != nil {
			return false
		}
		if rawEv.Type == agentruntime.StreamEventCompleted && (r.script.BlockCh != nil || r.script.HoldUntilCancel) {
			continue
		}
		if !sleepDelay(ctx, r.script.EventDelay) {
			return false
		}
		ev := r.normalizeEvent(rawEv)
		r.mu.Lock()
		if r.closed || r.status.State.IsTerminal() {
			r.mu.Unlock()
			return false
		}
		r.appendEventLocked(ev)
		r.mu.Unlock()
	}
	return true
}

func (r *fakeRun) waitAfterEvents(ctx context.Context) bool {
	if !waitGate(ctx, r.script.BlockCh) {
		return false
	}
	if r.script.HoldUntilCancel {
		<-ctx.Done()
		return false
	}
	return true
}

func (r *fakeRun) applyWorkspaceAndBundle(ctx context.Context) (string, error) {
	if r.script.Mutator != nil {
		if err := r.script.Mutator(ctx, r.req); err != nil {
			return "", err
		}
	}
	if len(r.script.Files) > 0 {
		if err := writeWorkspaceFiles(r.req.WorkspaceDir, r.script.Files); err != nil {
			return "", err
		}
	}
	if r.script.CommitMessage != "" || r.script.CreateBundle {
		if err := commitWorkspaceChanges(ctx, r.req.WorkspaceDir, r.script.CommitMessage); err != nil {
			return "", err
		}
	}
	if !r.script.CreateBundle {
		return "", nil
	}
	return createOutputBundle(ctx, r.req.WorkspaceDir, r.req.OutputDir, r.script.BaseRef, r.script.BundleFilename)
}

func (r *fakeRun) finalizeSuccessOrConfigured(bundlePath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	finalState := r.script.FinalState
	if finalState == "" {
		if strings.TrimSpace(r.script.Error) != "" {
			finalState = agentruntime.RunStateFailed
		} else {
			finalState = agentruntime.RunStateSucceeded
		}
	}
	now := r.clock.Now().UTC()
	r.status.State = finalState
	r.status.ExitCode = r.script.ExitCode
	r.status.Message = r.script.Message
	r.status.Error = r.script.Error
	r.status.BundlePath = bundlePath
	r.status.EndedAt = now

	if r.shouldEmitCompletedLocked(finalState) {
		r.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventCompleted,
			Timestamp: now,
			RunID:     r.req.RunID,
			SessionID: r.handle.SessionID,
			Final:     true,
		})
	}
	r.closeLocked()
}

func (r *fakeRun) shouldEmitCompletedLocked(finalState agentruntime.RunState) bool {
	if r.script.AutoComplete != nil && !*r.script.AutoComplete {
		return false
	}
	if finalState != agentruntime.RunStateSucceeded {
		return false
	}
	if n := len(r.events); n > 0 && r.events[n-1].Type == agentruntime.StreamEventCompleted {
		return false
	}
	return true
}

func (r *fakeRun) finishContextAbort(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	now := r.clock.Now().UTC()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		r.status.State = agentruntime.RunStateTimedOut
		r.status.Error = ctx.Err().Error()
		r.appendEventLocked(agentruntime.StreamEvent{
			Type:      agentruntime.StreamEventError,
			Timestamp: now,
			RunID:     r.req.RunID,
			SessionID: r.handle.SessionID,
			Error:     r.status.Error,
			Final:     true,
		})
	} else {
		r.status.State = agentruntime.RunStateCancelled
		r.status.Message = "run cancelled"
	}
	r.status.EndedAt = now
	r.closeLocked()
}

func (r *fakeRun) finishError(state agentruntime.RunState, exitCode int, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.status.State.IsTerminal() {
		return
	}
	now := r.clock.Now().UTC()
	r.status.State = state
	r.status.ExitCode = exitCode
	r.status.Error = errMsg
	r.status.EndedAt = now
	r.appendEventLocked(agentruntime.StreamEvent{
		Type:      agentruntime.StreamEventError,
		Timestamp: now,
		RunID:     r.req.RunID,
		SessionID: r.handle.SessionID,
		Error:     errMsg,
		Final:     true,
	})
	r.closeLocked()
}

func (r *fakeRun) normalizeEvent(ev agentruntime.StreamEvent) agentruntime.StreamEvent {
	if ev.RunID == "" {
		ev.RunID = r.req.RunID
	}
	if ev.SessionID == "" {
		ev.SessionID = r.handle.SessionID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = r.clock.Now().UTC()
	}
	return ev
}

func (r *fakeRun) appendEventLocked(ev agentruntime.StreamEvent) {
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

func (r *fakeRun) closeLocked() {
	if r.closed {
		return
	}
	r.closed = true
	r.signalChangeLocked()
}

func (r *fakeRun) signalChangeLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *fakeRun) pumpStream(ctx context.Context, out chan<- agentruntime.StreamEvent) {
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

func writeWorkspaceFiles(wsDir string, files map[string]string) error {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		cleanRel, err := cleanSafeRelPath(rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(wsDir, cleanRel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return fmt.Errorf("mkdir %s: %w", rel, err)
		}
		if err := os.WriteFile(dst, []byte(files[rel]), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
	}
	return nil
}

func cleanSafeRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("invalid workspace relative path %q", rel)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("workspace file path %q must be relative", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(trimmed))
	if clean == "." || !filepath.IsLocal(clean) || clean == ".git" || strings.HasPrefix(clean, ".git"+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace file path %q disallowed", rel)
	}
	return clean, nil
}

func commitWorkspaceChanges(ctx context.Context, wsDir, commitMsg string) error {
	statusOut, err := runHardenedFakeGit(ctx, wsDir, nil, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if len(bytes.TrimSpace(statusOut)) == 0 {
		return nil
	}
	if _, err := runHardenedFakeGit(ctx, wsDir, nil, "add", "-A"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	msg := strings.TrimSpace(commitMsg)
	if msg == "" {
		msg = "feat: fake agent changes"
	}
	authorEnv := []string{
		"GIT_AUTHOR_NAME=Fake Agent",
		"GIT_AUTHOR_EMAIL=fake-agent@localhost",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=Fake Agent",
		"GIT_COMMITTER_EMAIL=fake-agent@localhost",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	}
	if _, err := runHardenedFakeGit(ctx, wsDir, authorEnv, "commit", "--no-verify", "-m", msg); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}

func createOutputBundle(ctx context.Context, wsDir, outputDir, baseRef, bundleFilename string) (string, error) {
	outDir := strings.TrimSpace(outputDir)
	if outDir == "" {
		return "", errors.New("output_dir is required to create run.bundle")
	}
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return "", fmt.Errorf("create output dir %s: %w", outDir, err)
	}
	name := strings.TrimSpace(bundleFilename)
	if name == "" {
		name = defaultBundleFilename
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("invalid bundle filename %q", bundleFilename)
	}
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = defaultBaseRef
	}
	bundlePath := filepath.Join(outDir, name)
	if _, err := runHardenedFakeGit(ctx, wsDir, nil, "bundle", "create", bundlePath, ref+"..HEAD"); err != nil {
		return "", fmt.Errorf("git bundle create: %w", err)
	}
	return bundlePath, nil
}

func runHardenedFakeGit(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultGitTimeout)
	defer cancel()

	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv(extraEnv...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", err, msg)
	}
	return stdout.Bytes(), nil
}

func waitGate(ctx context.Context, gate <-chan struct{}) bool {
	if gate == nil {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-gate:
		return true
	}
}

func sleepDelay(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func sumLLMUsageTokens(u core.LLMUsage) int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func copyRunMap(src map[string]ScriptedRun) map[string]ScriptedRun {
	out := make(map[string]ScriptedRun, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func copyLaneAttemptMap(src map[LaneAttemptKey]ScriptedRun) map[LaneAttemptKey]ScriptedRun {
	out := make(map[LaneAttemptKey]ScriptedRun, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func copyLaneMap(src map[config.Lane]ScriptedRun) map[config.Lane]ScriptedRun {
	out := make(map[config.Lane]ScriptedRun, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func cloneScriptPtr(s *ScriptedRun) *ScriptedRun {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}
