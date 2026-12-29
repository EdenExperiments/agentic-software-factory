package agentruntime

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const MaxNDJSONLineBytes = 16 << 20

type AuthoritativeUsageReader interface {
	GetRunUsage(ctx context.Context, runID string) (UsageReport, bool, error)
}
type StdioProcess struct {
	Stdin                      io.WriteCloser
	Stdout                     io.ReadCloser
	Wait                       func() error
	ContainerID, ContainerName string
}
type StdioLauncher interface {
	Start(ctx context.Context, spec ContainerLaunchSpec, interactive bool) (*StdioProcess, error)
	StopAndRemove(ctx context.Context, containerRef string) error
}
type DockerStdioLauncher struct{ runner *DockerRunner }

func NewDockerStdioLauncher(r *DockerRunner) (*DockerStdioLauncher, error) {
	if r == nil {
		return nil, errors.New("docker stdio launcher: DockerRunner is required")
	}
	return &DockerStdioLauncher{runner: r}, nil
}
func (l *DockerStdioLauncher) StopAndRemove(ctx context.Context, ref string) error {
	return l.runner.StopAndRemove(ctx, ref)
}
func (l *DockerStdioLauncher) BuildArgs(ctx context.Context, spec ContainerLaunchSpec, interactive bool) ([]string, string, error) {
	spec.Detached, spec.AutoRemove = false, true
	hostInfo, err := l.runner.InspectHostCapabilities(ctx)
	if err != nil {
		return nil, "", err
	}
	args, warnings, err := l.runner.BuildRunArgs(spec, hostInfo)
	if err != nil {
		return nil, "", err
	}
	l.runner.emitWarnings(warnings)
	idx := slices.Index(args, "--pull=never")
	if idx < 0 {
		return nil, "", workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "docker_missing_pull_never", "missing --pull=never", nil)
	}
	if interactive {
		args = slices.Insert(slices.Clone(args), idx+1, "-i")
	}
	if ni := slices.Index(args, "--name"); ni >= 0 && ni+1 < len(args) {
		return args, args[ni+1], nil
	}
	return args, spec.ContainerName, nil
}
func (l *DockerStdioLauncher) Start(ctx context.Context, spec ContainerLaunchSpec, interactive bool) (*StdioProcess, error) {
	args, name, err := l.BuildArgs(ctx, spec, interactive)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "docker")
	cmd.Args, cmd.Stderr = append(cmd.Args, args...), io.Discard
	var stdin io.WriteCloser
	var e0 error
	if interactive {
		stdin, e0 = cmd.StdinPipe()
	}
	stdout, e1 := cmd.StdoutPipe()
	if err := errors.Join(e0, e1); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "docker_stdio_start_failed", redactCredentials(err.Error(), spec.ProxyAuthCred), nil)
	}
	return &StdioProcess{Stdin: stdin, Stdout: stdout, Wait: cmd.Wait, ContainerID: name, ContainerName: name}, nil
}
func IsReadOnlyRequest(r RunRequest) bool {
	return r.ReadOnly || r.Scope.IsUntrusted() || r.Lane == config.LaneReviewer || r.Lane == config.LanePRReview
}
func ValidateExtraEnvNoSecrets(extra map[string]string) error {
	for k := range extra {
		if _, blocked := forbiddenEnvKeys[strings.ToUpper(strings.TrimSpace(k))]; blocked {
			return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "sandbox_forbidden_env_override", "forbidden env key "+k, nil)
		}
	}
	return nil
}
func NewNDJSONScanner(r io.Reader, maxBytes int) *bufio.Scanner {
	if maxBytes <= 0 {
		maxBytes = MaxNDJSONLineBytes
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, min(64<<10, maxBytes)), maxBytes)
	return sc
}
func IsActionPermitted(action string, readOnly bool) bool {
	norm := strings.ToLower(strings.TrimSpace(action))
	if readOnly {
		return slices.Contains([]string{"read", "search", "grep", "glob", "list", "ls", "lsp", "think"}, norm)
	}
	return norm != "" && !slices.Contains([]string{"webfetch", "websearch", "external_directory"}, norm)
}

type StdioAdapterOptions struct {
	Launcher                  StdioLauncher
	UsageReader               AuthoritativeUsageReader
	DefaultImage, UsageSource string
	DefaultModels             []ModelInfo
	Command                   []string
	NetworkNone               bool
}
type StdioAdapterBase struct {
	opts     StdioAdapterOptions
	mu       sync.Mutex
	runs     map[string]*StdioRun
	sessions map[string]string
}

func NewStdioAdapterBase(opts StdioAdapterOptions) (*StdioAdapterBase, error) {
	if opts.Launcher == nil {
		return nil, errors.New("stdio adapter: Launcher is required")
	}
	opts.DefaultModels = slices.Clone(opts.DefaultModels)
	return &StdioAdapterBase{opts: opts, runs: map[string]*StdioRun{}, sessions: map[string]string{}}, nil
}
func (*StdioAdapterBase) Capabilities() AdapterCapabilities {
	return AdapterCapabilities{SupportsStreaming: true, SupportsROPolicy: true}
}
func (b *StdioAdapterBase) SavedSession(s string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessions[strings.TrimSpace(s)]
}
func (b *StdioAdapterBase) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return slices.Clone(b.opts.DefaultModels), nil
}
func (b *StdioAdapterBase) Stream(_ context.Context, id string) (<-chan StreamEvent, error) {
	r, err := b.lookupRun(id)
	if err != nil {
		return nil, err
	}
	return r.eventsCh, nil
}
func (b *StdioAdapterBase) Status(_ context.Context, id string) (RunStatus, error) {
	r, err := b.lookupRun(id)
	if err != nil {
		return RunStatus{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status, nil
}
func (b *StdioAdapterBase) Cancel(ctx context.Context, id string) error {
	r, err := b.lookupRun(id)
	if err != nil {
		return err
	}
	r.setTerminal(RunStateCancelled, 130, "run cancelled", "")
	r.cancelCtx()
	r.writeMu.Lock()
	closeIf(r.Proc.Stdin)
	r.writeMu.Unlock()
	r.stop(ctx)
	<-r.doneCh
	return nil
}
func (b *StdioAdapterBase) GetUsage(ctx context.Context, id string) (UsageReport, error) {
	r, err := b.lookupRun(id)
	if err != nil {
		return UsageReport{}, err
	}
	if b.opts.UsageReader != nil {
		if rep, ok, err := b.opts.UsageReader.GetRunUsage(ctx, id); err != nil {
			return UsageReport{}, err
		} else if ok {
			rep.Authoritative, rep.RunID, rep.Source = true, cmp.Or(rep.RunID, id), cmp.Or(rep.Source, "llmproxy")
			rep.TotalTokens = cmp.Or(rep.TotalTokens, rep.Usage.InputTokens+rep.Usage.OutputTokens+rep.Usage.CacheReadTokens+rep.Usage.CacheWriteTokens)
			return rep, nil
		}
	}
	r.mu.Lock()
	u := r.usage
	r.mu.Unlock()
	return UsageReport{RunID: id, Model: r.Req.Model, Usage: u, TotalTokens: u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens, Source: b.opts.UsageSource}, nil
}
func (b *StdioAdapterBase) Launch(ctx context.Context, req RunRequest, prefix string, cmd []string, interactive bool, driveFn func(context.Context, *StdioRun) error) (RunHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, err := b.buildLaunchSpec(req, prefix, cmd)
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return RunHandle{}, err
	}
	b.mu.Lock()
	if _, exists := b.runs[req.RunID]; exists {
		b.mu.Unlock()
		return RunHandle{}, workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "duplicate_run_id", "duplicate run "+req.RunID, nil)
	}
	b.runs[req.RunID] = nil
	b.mu.Unlock()
	runCtx, cancelFn := context.WithCancel(context.WithoutCancel(ctx))
	if req.Timeout > 0 {
		runCtx, cancelFn = context.WithTimeout(context.WithoutCancel(ctx), req.Timeout)
	}
	proc, err := b.opts.Launcher.Start(runCtx, spec, interactive)
	if err != nil {
		cancelFn()
		b.mu.Lock()
		delete(b.runs, req.RunID)
		b.mu.Unlock()
		return RunHandle{}, err
	}
	h := RunHandle{RunID: req.RunID, SessionScope: req.SessionScope, Scope: req.Scope, ContainerID: proc.ContainerID, ContainerName: proc.ContainerName, StartedAt: time.Now().UTC()}
	run := &StdioRun{Req: req, ReadOnly: IsReadOnlyRequest(req), Proc: proc, base: b, runCtx: runCtx, cancelCtx: cancelFn, doneCh: make(chan struct{}), eventsCh: make(chan StreamEvent, 1024), status: RunStatus{RunID: req.RunID, State: RunStateRunning, ContainerID: h.ContainerID, ContainerName: h.ContainerName, StartedAt: h.StartedAt}}
	b.mu.Lock()
	b.runs[req.RunID] = run
	b.mu.Unlock()
	go run.execute(runCtx, driveFn)
	return h, nil
}
func (b *StdioAdapterBase) buildLaunchSpec(req RunRequest, prefix string, cmd []string) (ContainerLaunchSpec, error) {
	img := cmp.Or(strings.TrimSpace(req.Image), strings.TrimSpace(b.opts.DefaultImage))
	if err := errors.Join(req.Validate(), ValidateExtraEnvNoSecrets(req.ExtraEnv)); err != nil || img == "" {
		return ContainerLaunchSpec{}, cmp.Or(err, errors.New("container image is required"))
	}
	runID, _ := ParseCanonicalRunID(req.RunID)
	cName, err := runID.ContainerName(prefix)
	if err != nil {
		return ContainerLaunchSpec{}, err
	}
	ro, finalCmd := IsReadOnlyRequest(req), slices.Clone(cmd)
	if !ro && strings.TrimSpace(req.OutputDir) != "" {
		finalCmd = ExitWrapperScriptSpec(DefaultWorkspaceMountPath, DefaultOutputMountPath, "").WrapCommand(finalCmd)
	}
	spec := ContainerLaunchSpec{RunID: runID, SessionScope: CanonicalRunID(strings.TrimSpace(req.SessionScope)), ContainerName: cName, Scope: req.Scope, Lane: req.Lane, Image: img, WorkspaceDir: req.WorkspaceDir, WorkspaceReadOnly: ro, OutputDir: req.OutputDir, CacheMounts: CacheMountSpec{GoModCacheDir: req.GoModCacheDir, GoCacheDir: req.GoCacheDir}, NetworkNone: b.opts.NetworkNone, Command: finalCmd, Env: cloneStringMap(req.ExtraEnv), Labels: cloneStringMap(req.Labels), AutoRemove: true}
	if strings.TrimSpace(req.SessionDir) != "" {
		spec.SessionVolume = &SessionVolumeSpec{Type: MountTypeBind, Source: req.SessionDir, ScopeID: req.SessionScope, Resume: req.ResumeSession}
	}
	if !b.opts.NetworkNone {
		spec.LLMProxyURL, spec.ProxyAuthCred, spec.RequireProxyCred, spec.RegProxyURL = req.LLMProxyURL, req.RunCred, strings.TrimSpace(req.RunCred) != "", req.RegProxyURL
	}
	return spec, nil
}
func (b *StdioAdapterBase) lookupRun(id string) (*StdioRun, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.runs[id]; r != nil {
		return r, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrRunNotFound, id)
}

type StdioRun struct {
	Req         RunRequest
	ReadOnly    bool
	Proc        *StdioProcess
	base        *StdioAdapterBase
	runCtx      context.Context
	cancelCtx   context.CancelFunc
	doneCh      chan struct{}
	eventsCh    chan StreamEvent
	writeMu, mu sync.Mutex
	stopOnce    sync.Once
	status      RunStatus
	usage       core.LLMUsage
}

func (r *StdioRun) SetSessionID(id string) {
	if s := strings.TrimSpace(id); s != "" {
		r.mu.Lock()
		r.status.SessionID = s
		r.mu.Unlock()
		if scope := cmp.Or(strings.TrimSpace(r.Req.SessionScope), strings.TrimSpace(r.Req.SessionDir)); scope != "" {
			r.base.mu.Lock()
			r.base.sessions[scope] = s
			r.base.mu.Unlock()
		}
	}
}
func (r *StdioRun) Append(ev StreamEvent) {
	r.mu.Lock()
	ev.RunID, ev.SessionID = cmp.Or(ev.RunID, r.Req.RunID), cmp.Or(ev.SessionID, r.status.SessionID)
	r.mu.Unlock()
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	select {
	case r.eventsCh <- ev:
	case <-r.runCtx.Done():
	}
}
func (r *StdioRun) RecordUsage(u core.LLMUsage) {
	r.mu.Lock()
	r.usage = core.LLMUsage{InputTokens: r.usage.InputTokens + nonNegInt64(u.InputTokens), OutputTokens: r.usage.OutputTokens + nonNegInt64(u.OutputTokens), CacheReadTokens: r.usage.CacheReadTokens + nonNegInt64(u.CacheReadTokens), CacheWriteTokens: r.usage.CacheWriteTokens + nonNegInt64(u.CacheWriteTokens), CostUSD: r.usage.CostUSD + max(u.CostUSD, 0)}
	r.mu.Unlock()
	tot := nonNegInt64(u.InputTokens) + nonNegInt64(u.OutputTokens) + nonNegInt64(u.CacheReadTokens) + nonNegInt64(u.CacheWriteTokens)
	r.Append(StreamEvent{Type: StreamEventUsage, Usage: &UsageReport{RunID: r.Req.RunID, Model: r.Req.Model, Usage: u, TotalTokens: tot, Source: r.base.opts.UsageSource}})
}
func (r *StdioRun) HandleTool(tool, filePath, cmd, out string, exitCode int, isResult bool) error {
	if r.ReadOnly && (!isResult || tool != "") && !IsActionPermitted(tool, true) {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "readonly_policy_violation", fmt.Sprintf("read-only lane attempted forbidden tool %q", tool), nil)
	}
	if !isResult {
		r.Append(StreamEvent{Type: StreamEventToolCall, ToolName: tool, FilePath: filePath, Content: cmd})
	} else {
		r.Append(StreamEvent{Type: StreamEventToolResult, ToolName: tool, FilePath: filePath, Content: out})
		if strings.Contains(cmd, "factory-check") || strings.EqualFold(tool, "factory-check") {
			hash := ""
			if exitCode != 0 {
				hash = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(cmd)+"\n"+strings.TrimSpace(out))))[:32]
			}
			r.Append(StreamEvent{Type: StreamEventCheckResult, CheckCommand: cmd, CheckHash: hash, CheckExitCode: exitCode, Content: out})
		}
	}
	if slices.Contains([]string{"edit", "write", "multiedit", "notebookedit", "patch", "delete", "move", "file_change"}, strings.ToLower(strings.TrimSpace(tool))) {
		r.Append(StreamEvent{Type: StreamEventFileEdit, ToolName: tool, FilePath: filePath})
	}
	return nil
}
func (r *StdioRun) WriteJSON(v any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.Proc.Stdin == nil {
		return errors.New("stdio stdin unavailable")
	}
	raw, err := json.Marshal(v)
	if err == nil {
		_, err = r.Proc.Stdin.Write(append(raw, '\n'))
	}
	return err
}
func (r *StdioRun) execute(ctx context.Context, driveFn func(context.Context, *StdioRun) error) {
	stopDone := make(chan struct{})
	stopWatch := context.AfterFunc(ctx, func() { defer close(stopDone); r.stop(context.Background()) })
	defer func() {
		if !stopWatch() {
			<-stopDone
		}
		r.cancelCtx()
		close(r.eventsCh)
		close(r.doneCh)
	}()
	driveErr, ctxErr := driveFn(ctx, r), ctx.Err()
	if driveErr != nil || ctxErr != nil {
		r.cancelCtx()
		r.stop(context.WithoutCancel(ctx))
	}
	r.writeMu.Lock()
	closeIf(r.Proc.Stdin)
	r.writeMu.Unlock()
	if r.Proc.Stdout != nil {
		_, _ = io.Copy(io.Discard, r.Proc.Stdout)
	}
	var waitErr error
	if r.Proc.Wait != nil {
		waitErr = r.Proc.Wait()
	}
	if waitErr != nil {
		r.stop(context.WithoutCancel(ctx))
	}
	r.finish(ctxErr, cmp.Or(driveErr, waitErr, ctxErr))
}
func (r *StdioRun) finish(ctxErr, err error) {
	ev := StreamEvent{RunID: r.Req.RunID, Timestamp: time.Now().UTC(), Final: true}
	if err != nil {
		st := RunStateFailed
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
			st = RunStateTimedOut
		} else if errors.Is(err, context.Canceled) || errors.Is(ctxErr, context.Canceled) {
			st = RunStateCancelled
		}
		r.setTerminal(st, 1, string(st), err.Error())
		ev.Type, ev.Error = StreamEventError, redactCredentials(err.Error(), r.Req.RunCred)
	} else if r.setTerminal(RunStateSucceeded, 0, "completed", "") {
		ev.Type = StreamEventCompleted
	} else {
		ev.Type, ev.Content, ev.Final = StreamEventStatus, "cancelled", false
	}
	select {
	case r.eventsCh <- ev:
	default:
	}
}
func (r *StdioRun) setTerminal(state RunState, exitCode int, msg, errMsg string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.State.IsTerminal() {
		return false
	}
	r.status.State, r.status.ExitCode, r.status.EndedAt, r.status.Message = state, exitCode, time.Now().UTC(), msg
	if errMsg != "" {
		r.status.Error = redactCredentials(errMsg, r.Req.RunCred)
	}
	if bp := filepath.Join(strings.TrimSpace(r.Req.OutputDir), "run.bundle"); strings.TrimSpace(r.Req.OutputDir) != "" {
		if i, e := os.Stat(bp); e == nil && !i.IsDir() {
			r.status.BundlePath = bp
		}
	}
	return true
}
func (r *StdioRun) stop(ctx context.Context) {
	r.stopOnce.Do(func() {
		if ref := cmp.Or(strings.TrimSpace(r.Proc.ContainerID), strings.TrimSpace(r.Proc.ContainerName)); ref != "" {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = r.base.opts.Launcher.StopAndRemove(stopCtx, ref)
		}
	})
}
func closeIf(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}
