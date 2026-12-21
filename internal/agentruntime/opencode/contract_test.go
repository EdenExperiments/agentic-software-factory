package opencode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/contract"
	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/opencode"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type contractMockState struct {
	mu           sync.Mutex
	blockingRuns map[string]chan struct{}
	roViolations map[string]bool
	prompts      map[string]string // sessionID -> runID
	sessions     map[string]string // runID -> sessionID
	doneSessions map[string]bool
	launchOpts   []agentruntime.OpenCodeServeOptions
	configCopies map[string]opencode.OpenCodeConfig
	stopped      []string
	nextSessSeq  int
}

func newContractMockState() *contractMockState {
	return &contractMockState{
		blockingRuns: make(map[string]chan struct{}),
		roViolations: make(map[string]bool),
		prompts:      make(map[string]string),
		sessions:     make(map[string]string),
		doneSessions: make(map[string]bool),
		configCopies: make(map[string]opencode.OpenCodeConfig),
	}
}

func (s *contractMockState) LaunchOpenCodeServe(
	_ context.Context,
	opts agentruntime.OpenCodeServeOptions,
	endpoint string,
) agentruntime.OpenCodeServeHandle {
	s.mu.Lock()
	s.launchOpts = append(s.launchOpts, opts)
	captureOpenCodeMountConfig(s.configCopies, string(opts.Container.RunID), opts.Container.ExtraMounts)
	s.mu.Unlock()

	return agentruntime.OpenCodeServeHandle{
		RunID:         opts.Container.RunID,
		ContainerID:   "cid-" + string(opts.Container.RunID),
		ContainerName: "factory-oc-" + string(opts.Container.RunID),
		BridgeNetwork: agentruntime.DefaultWriterBridgeName,
		BridgeIP:      "10.200.28.50",
		Port:          4096,
		Endpoint:      endpoint,
		ServerAuth:    opts.ServerAuth,
		StartedAt:     time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
	}
}

func captureOpenCodeMountConfig(dst map[string]opencode.OpenCodeConfig, runID string, mounts []agentruntime.MountSpec) {
	for _, m := range mounts {
		if m.Target != "/etc/factory/opencode.json" {
			continue
		}
		raw, err := os.ReadFile(m.Source)
		if err != nil {
			return
		}
		var cfg opencode.OpenCodeConfig
		if err := json.Unmarshal(raw, &cfg); err == nil {
			dst[runID] = cfg
		}
	}
}

type contractMockLauncher struct {
	state     *contractMockState
	endpoint  string
	launchErr error
}

func (l *contractMockLauncher) LaunchOpenCodeServe(ctx context.Context, opts agentruntime.OpenCodeServeOptions) (agentruntime.OpenCodeServeHandle, error) {
	if l.launchErr != nil {
		return agentruntime.OpenCodeServeHandle{}, l.launchErr
	}
	return l.state.LaunchOpenCodeServe(ctx, opts, l.endpoint), nil
}

func (l *contractMockLauncher) StopAndRemove(_ context.Context, ref string) error {
	l.state.mu.Lock()
	l.state.stopped = append(l.state.stopped, ref)
	l.state.mu.Unlock()
	return nil
}

func (l *contractMockLauncher) InspectContainerBridgeIP(_ context.Context, _, _ string) (string, error) {
	return "10.200.28.50", nil
}

func TestOpenCodeAdapter_ContractSuite(t *testing.T) {
	t.Parallel()

	contract.RunAdapterContractSuite(t, newOpenCodeContractHarness)
}

func newOpenCodeContractHarness(t *testing.T) contract.ContractHarness {
	t.Helper()
	state := newContractMockState()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleContractMockHTTP(w, r, state)
	}))
	t.Cleanup(srv.Close)

	launcher := &contractMockLauncher{state: state, endpoint: srv.URL}
	adapter, err := opencode.NewAdapter(opencode.AdapterConfig{
		Launcher:            launcher,
		HTTPClient:          srv.Client(),
		DefaultImage:        "ghcr.io/org/factory-sandbox@sha256:" + strings.Repeat("a", 64),
		ServerAuthGenerator: func() (string, error) { return "oc-contract-auth", nil },
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	return buildOpenCodeHarness(adapter, srv, state)
}

func buildOpenCodeHarness(adapter *opencode.OpenCodeAdapter, srv *httptest.Server, state *contractMockState) contract.ContractHarness {
	return contract.ContractHarness{
		Adapter: adapter,
		BaseRequest: func(t *testing.T, runID string, scope agentruntime.CanonicalRunScope) agentruntime.RunRequest {
			t.Helper()
			return agentruntime.RunRequest{
				RunID:        runID,
				RepoFullName: "org/repo",
				Lane:         config.LaneWriter,
				Scope:        scope,
				Model:        "anthropic/claude-sonnet-4-6",
				WorkspaceDir: t.TempDir(),
				OutputDir:    t.TempDir(),
				Prompt:       "implement task",
				Timeout:      10 * time.Second,
			}
		},
		SetupBlockingRun: func(_ *testing.T, req agentruntime.RunRequest) {
			state.mu.Lock()
			state.blockingRuns[req.RunID] = make(chan struct{})
			state.mu.Unlock()
		},
		WaitRunning: func(t *testing.T, runID string) {
			waitForContractPrompt(t, state, runID)
		},
		SetupReadOnlyViolation: func(_ *testing.T, req agentruntime.RunRequest) func(*testing.T) {
			state.mu.Lock()
			state.roViolations[req.RunID] = true
			state.mu.Unlock()
			return func(t *testing.T) {
				assertOpenCodeROConfigCaptured(t, state, req.RunID)
			}
		},
		VerifyReattach: func(t *testing.T, handle agentruntime.RunHandle) {
			verifyOpenCodeReattach(t, srv, state, handle)
		},
	}
}

func waitForContractPrompt(t *testing.T, state *contractMockState, runID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		state.mu.Lock()
		_, ok := state.sessions[runID]
		state.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for prompt on run %s", runID)
}

func assertOpenCodeROConfigCaptured(t *testing.T, state *contractMockState, runID string) {
	t.Helper()
	state.mu.Lock()
	defer state.mu.Unlock()
	var sawRO bool
	for _, opt := range state.launchOpts {
		if string(opt.Container.RunID) == runID && opt.Container.WorkspaceReadOnly {
			sawRO = true
		}
	}
	if !sawRO {
		t.Fatalf("expected WorkspaceReadOnly=true on LaunchOpenCodeServe for %s", runID)
	}
	cfg, ok := state.configCopies[runID]
	if !ok {
		t.Fatalf("missing captured opencode.json for %s", runID)
	}
	for _, tool := range []string{"edit", "write", "patch", "bash"} {
		if cfg.Permission[tool] != opencode.PermissionDeny {
			t.Fatalf("expected %s=deny in opencode.json for %s, got %q", tool, runID, cfg.Permission[tool])
		}
	}
}

func verifyOpenCodeReattach(t *testing.T, srv *httptest.Server, state *contractMockState, handle agentruntime.RunHandle) {
	t.Helper()
	noLaunch := &contractMockLauncher{
		state:     state,
		endpoint:  srv.URL,
		launchErr: errors.New("Reattach must not call LaunchOpenCodeServe"),
	}
	freshAdapter, err := opencode.NewAdapter(opencode.AdapterConfig{
		Launcher:   noLaunch,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter for reattach: %v", err)
	}

	state.mu.Lock()
	launchesBefore := len(state.launchOpts)
	blockCh := state.blockingRuns[handle.RunID]
	state.mu.Unlock()

	if err := freshAdapter.Reattach(t.Context(), handle, ""); err != nil {
		t.Fatalf("Reattach with handle.ServerAuth: %v", err)
	}
	stream, err := freshAdapter.Stream(t.Context(), handle.RunID)
	if err != nil {
		t.Fatalf("Stream after Reattach: %v", err)
	}
	if blockCh != nil {
		close(blockCh)
	}
	for range stream {
	}

	state.mu.Lock()
	launchesAfter := len(state.launchOpts)
	state.mu.Unlock()
	if launchesAfter != launchesBefore {
		t.Fatalf("Reattach must not launch duplicate container: before=%d after=%d", launchesBefore, launchesAfter)
	}
	st, err := freshAdapter.Status(t.Context(), handle.RunID)
	if err != nil || st.State != agentruntime.RunStateSucceeded {
		t.Fatalf("Status after Reattach = (%+v, %v), want succeeded", st, err)
	}
}

func handleContractMockHTTP(w http.ResponseWriter, r *http.Request, s *contractMockState) {
	wantVal := "oc-contract-" + "auth"
	user, pass, ok := r.BasicAuth()
	if !ok || user != "opencode" || pass != wantVal {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/session/") {
		handleContractSessionSubpath(w, r, s)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /global/health":
		_, _ = io.WriteString(w, `{"healthy":true}`)
	case "GET /provider":
		_, _ = io.WriteString(w, `{"all":[{"id":"anthropic","name":"Anthropic","models":{"claude-sonnet-4-6":{"id":"claude-sonnet-4-6","name":"Claude Sonnet 4.6","tool_call":true,"limit":{"context":200000}}}}]}`)
	case "POST /session":
		handleMockCreateSession(w, r, s)
	case "GET /event":
		handleMockSSE(w, r, s)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func handleContractSessionSubpath(w http.ResponseWriter, r *http.Request, s *contractMockState) {
	switch {
	case r.Method == http.MethodGet:
		id := strings.TrimPrefix(r.URL.Path, "/session/")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompt_async"):
		handleMockPromptAsync(w, r, s)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/abort"):
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func handleMockCreateSession(w http.ResponseWriter, r *http.Request, s *contractMockState) {
	var body struct {
		Title string `json:"title"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.nextSessSeq++
	id := fmt.Sprintf("sess-%d", s.nextSessSeq)
	s.prompts[id] = body.Title
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "title": body.Title})
}

func handleMockPromptAsync(w http.ResponseWriter, r *http.Request, s *contractMockState) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/session/")
	sessID := strings.TrimSuffix(trimmed, "/prompt_async")
	s.mu.Lock()
	runID := s.prompts[sessID]
	if runID != "" {
		s.sessions[runID] = sessID
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func handleMockSSE(w http.ResponseWriter, r *http.Request, s *contractMockState) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flushWriter(w)

	runID, sessID, blockCh, roViolation := awaitPromptSession(r.Context(), s)
	if runID == "" {
		return
	}
	if roViolation {
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"ro1\",\"sessionID\":%q,\"type\":\"tool\",\"tool\":\"edit\",\"state\":{\"status\":\"completed\",\"input\":{\"filePath\":\"bad.go\"}}}}}\n\n", sessID)
		flushWriter(w)
		markSessionDone(s, sessID)
		return
	}
	if blockCh != nil {
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":%q,\"status\":{\"type\":\"busy\"}}}\n\n", sessID)
		flushWriter(w)
		select {
		case <-r.Context().Done():
			markSessionDone(s, sessID)
			return
		case <-blockCh:
		}
	}
	_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"u1\",\"sessionID\":%q,\"type\":\"step-finish\",\"cost\":0.01,\"tokens\":{\"input\":50,\"output\":10}}}}\n\n", sessID)
	_, _ = fmt.Fprintf(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":%q,\"status\":{\"type\":\"idle\"}}}\n\n", sessID)
	flushWriter(w)
	markSessionDone(s, sessID)
}

func markSessionDone(s *contractMockState, sessID string) {
	s.mu.Lock()
	s.doneSessions[sessID] = true
	s.mu.Unlock()
}

func awaitPromptSession(ctx context.Context, s *contractMockState) (string, string, chan struct{}, bool) {
	for {
		if ctx.Err() != nil {
			return "", "", nil, false
		}
		s.mu.Lock()
		for runID, sessID := range s.sessions {
			if sessID == "" || s.doneSessions[sessID] {
				continue
			}
			blockCh := s.blockingRuns[runID]
			ro := s.roViolations[runID]
			s.mu.Unlock()
			return runID, sessID, blockCh, ro
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
}

func flushWriter(w http.ResponseWriter) {
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}
