package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type fakeLauncher struct {
	mu           sync.Mutex
	launchOpts   []agentruntime.OpenCodeServeOptions
	stoppedRefs  []string
	inspectCalls int
	endpoint     string
	bridgeIP     string
	launchErr    error
	onStop       func(ref string)
}

func (f *fakeLauncher) LaunchOpenCodeServe(_ context.Context, opts agentruntime.OpenCodeServeOptions) (agentruntime.OpenCodeServeHandle, error) {
	f.mu.Lock()
	f.launchOpts = append(f.launchOpts, opts)
	err := f.launchErr
	ep := f.endpoint
	ip := f.bridgeIP
	f.mu.Unlock()
	if err != nil {
		return agentruntime.OpenCodeServeHandle{}, err
	}
	return agentruntime.OpenCodeServeHandle{
		RunID:         opts.Container.RunID,
		ContainerID:   "cid-" + string(opts.Container.RunID),
		ContainerName: "factory-oc-" + string(opts.Container.RunID),
		BridgeNetwork: agentruntime.DefaultWriterBridgeName,
		BridgeIP:      ip,
		Port:          4096,
		Endpoint:      ep,
		ServerAuth:    opts.ServerAuth,
		StartedAt:     time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
	}, nil
}

func (f *fakeLauncher) StopAndRemove(_ context.Context, containerRef string) error {
	f.mu.Lock()
	f.stoppedRefs = append(f.stoppedRefs, containerRef)
	cb := f.onStop
	f.mu.Unlock()
	if cb != nil {
		cb(containerRef)
	}
	return nil
}

func (f *fakeLauncher) InspectContainerBridgeIP(_ context.Context, _, _ string) (string, error) {
	f.mu.Lock()
	f.inspectCalls++
	ip := f.bridgeIP
	f.mu.Unlock()
	if ip == "" {
		return "", errors.New("no bridge IP configured")
	}
	return ip, nil
}

func (f *fakeLauncher) counts() (launches, stops, inspects int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.launchOpts), len(f.stoppedRefs), f.inspectCalls
}

type fakeUsageReader struct {
	mu      sync.Mutex
	reports map[string]agentruntime.UsageReport
}

func (u *fakeUsageReader) GetRunUsage(_ context.Context, runID string) (agentruntime.UsageReport, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	rep, ok := u.reports[runID]
	return rep, ok, nil
}

func TestOpenCodeAdapter_SessionReuseFallbackResetAndBundleStop(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var createdCount int
	var promptSessID string
	existingSessions := map[string]bool{"sess-persisted": true}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleSessionTestServer(w, r, &mu, existingSessions, &createdCount, &promptSessID)
	}))
	defer srv.Close()

	sessionDir := t.TempDir()
	outputDir := t.TempDir()
	bundleTarget := filepath.Join(outputDir, "run.bundle")
	launcher := &fakeLauncher{
		endpoint: srv.URL,
		onStop: func(string) {
			_ = os.WriteFile(bundleTarget, []byte("fake-bundle-bytes"), 0o600)
		},
	}
	usageReader := &fakeUsageReader{
		reports: map[string]agentruntime.UsageReport{
			"run-sess-reuse": {
				RunID: "run-sess-reuse",
				Usage: core.LLMUsage{InputTokens: 500, OutputTokens: 50, CostUSD: 0.02},
			},
		},
	}

	adapter, err := NewAdapter(AdapterConfig{
		Launcher:     launcher,
		UsageReader:  usageReader,
		HTTPClient:   srv.Client(),
		DefaultImage: "ghcr.io/org/sandbox@sha256:" + strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	// 1. Pre-seed factory-session.json -> ResumeSession=true reuses sess-persisted.
	seedSessionState(t, sessionDir, "sess-persisted")
	runCompletedLifecycle(t, adapter, agentruntime.RunRequest{
		RunID:         "run-sess-reuse",
		RepoFullName:  "org/repo",
		Lane:          config.LaneWriter,
		Scope:         agentruntime.RunScopeWriter,
		Model:         "anthropic/claude-sonnet-4-6",
		WorkspaceDir:  t.TempDir(),
		OutputDir:     outputDir,
		SessionDir:    sessionDir,
		ResumeSession: true,
		Prompt:        "retry fix",
	}, "sess-persisted", bundleTarget)

	rep, err := adapter.GetUsage(t.Context(), "run-sess-reuse")
	if err != nil || !rep.Authoritative || rep.Usage.InputTokens != 500 {
		t.Fatalf("expected authoritative UsageReader report, got (%+v, %v)", rep, err)
	}

	// 2. Corrupt factory-session.json with ResumeSession=true -> falls back cleanly to CreateSession.
	if err := os.WriteFile(filepath.Join(sessionDir, sessionStateFilename), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt session state: %v", err)
	}
	runCompletedLifecycle(t, adapter, agentruntime.RunRequest{
		RunID:         "run-sess-corrupt",
		RepoFullName:  "org/repo",
		Lane:          config.LaneWriter,
		Scope:         agentruntime.RunScopeWriter,
		Model:         "anthropic/claude-sonnet-4-6",
		WorkspaceDir:  t.TempDir(),
		SessionDir:    sessionDir,
		ResumeSession: true,
		Prompt:        "recover",
	}, "sess-new-1", "")

	// 3. ResumeSession=false always creates a fresh session even with valid persisted file.
	runCompletedLifecycle(t, adapter, agentruntime.RunRequest{
		RunID:         "run-sess-fresh",
		RepoFullName:  "org/repo",
		Lane:          config.LaneWriter,
		Scope:         agentruntime.RunScopeWriter,
		Model:         "anthropic/claude-sonnet-4-6",
		WorkspaceDir:  t.TempDir(),
		SessionDir:    sessionDir,
		ResumeSession: false,
		Prompt:        "fresh round",
	}, "sess-new-2", "")

	mu.Lock()
	gotCreated := createdCount
	mu.Unlock()
	if gotCreated != 2 {
		t.Fatalf("expected 2 CreateSession calls (fallback + reset), got %d", gotCreated)
	}

	// Run without UsageReader entry falls back cleanly to streamed usage (Authoritative: false).
	streamRep, err := adapter.GetUsage(t.Context(), "run-sess-fresh")
	if err != nil || streamRep.Authoritative || streamRep.Usage.InputTokens != 12 {
		t.Fatalf("expected streamed usage fallback Authoritative=false, got (%+v, %v)", streamRep, err)
	}
}

func runCompletedLifecycle(t *testing.T, adapter *OpenCodeAdapter, req agentruntime.RunRequest, wantSessID, wantBundle string) {
	t.Helper()
	handle, err := adapter.Submit(t.Context(), req)
	if err != nil {
		t.Fatalf("Submit(%s): %v", req.RunID, err)
	}
	if handle.SessionID != wantSessID {
		t.Fatalf("handle.SessionID = %q, want %q", handle.SessionID, wantSessID)
	}
	stream, err := adapter.Stream(t.Context(), req.RunID)
	if err != nil {
		t.Fatalf("Stream(%s): %v", req.RunID, err)
	}
	for range stream {
	}
	st, err := adapter.Status(t.Context(), req.RunID)
	if err != nil || st.State != agentruntime.RunStateSucceeded {
		t.Fatalf("Status(%s) = (%+v, %v), want succeeded", req.RunID, st, err)
	}
	if wantBundle != "" && st.BundlePath != wantBundle {
		t.Fatalf("expected BundlePath %q, got %q", wantBundle, st.BundlePath)
	}
}

func handleSessionTestServer(
	w http.ResponseWriter,
	r *http.Request,
	mu *sync.Mutex,
	existing map[string]bool,
	createdCount *int,
	promptSessID *string,
) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/session/") {
		serveMockSessionGet(w, strings.TrimPrefix(r.URL.Path, "/session/"), mu, existing)
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompt_async") {
		serveMockPromptAsync(w, r.URL.Path, mu, promptSessID)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /global/health":
		_, _ = io.WriteString(w, `{"healthy":true}`)
	case "GET /provider":
		_, _ = io.WriteString(w, `{"all":[]}`)
	case "POST /session":
		mu.Lock()
		*createdCount++
		id := fmt.Sprintf("sess-new-%d", *createdCount)
		existing[id] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Session{ID: id})
	case "GET /event":
		serveSingleCompletionSSE(w, mu, promptSessID)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func serveMockSessionGet(w http.ResponseWriter, id string, mu *sync.Mutex, existing map[string]bool) {
	mu.Lock()
	ok := existing[id]
	mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Session{ID: id})
}

func serveMockPromptAsync(w http.ResponseWriter, path string, mu *sync.Mutex, promptSessID *string) {
	trimmed := strings.TrimPrefix(path, "/session/")
	id := strings.TrimSuffix(trimmed, "/prompt_async")
	mu.Lock()
	*promptSessID = id
	mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func serveSingleCompletionSSE(w http.ResponseWriter, mu *sync.Mutex, promptSessID *string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	var sid string
	for i := 0; i < 100; i++ {
		mu.Lock()
		sid = *promptSessID
		if sid != "" {
			*promptSessID = ""
		}
		mu.Unlock()
		if sid != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"u1\",\"sessionID\":%q,\"type\":\"step-finish\",\"cost\":0.01,\"tokens\":{\"input\":12,\"output\":4}}}}\n\n", sid)
	_, _ = fmt.Fprintf(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":%q,\"status\":{\"type\":\"idle\"}}}\n\n", sid)
}

func TestOpenCodeAdapter_ReattachWithoutDuplicateContainer(t *testing.T) {
	t.Parallel()

	var sseRelease atomic.Bool
	srv := newReattachMockServer(&sseRelease)
	defer srv.Close()

	launcher := &fakeLauncher{
		launchErr: errors.New("Reattach must never call LaunchOpenCodeServe"),
	}
	adapter, err := NewAdapter(AdapterConfig{
		Launcher:   launcher,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	err = adapter.Reattach(t.Context(), agentruntime.RunHandle{
		RunID:         "run-reattach-1",
		Scope:         agentruntime.RunScopeWriter,
		ContainerID:   "cid-existing-1",
		ContainerName: "factory-oc-run-reattach-1",
		SessionID:     "sess-reattach-1",
		Endpoint:      srv.URL,
	}, "auth-pw")
	if err != nil {
		t.Fatalf("Reattach: %v", err)
	}

	stream, err := adapter.Stream(t.Context(), "run-reattach-1")
	if err != nil {
		t.Fatalf("Stream after Reattach: %v", err)
	}
	sseRelease.Store(true)

	assertStreamSawRecoveredAndCompleted(t, stream)
	launches, stops, _ := launcher.counts()
	if launches != 0 || stops != 1 {
		t.Fatalf("expected 0 launches and 1 stop after completion, got launches=%d stops=%d", launches, stops)
	}
}

func newReattachMockServer(sseRelease *atomic.Bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/global/health":
			_, _ = io.WriteString(w, `{"healthy":true}`)
		case "/session/sess-reattach-1":
			_, _ = io.WriteString(w, `{"id":"sess-reattach-1"}`)
		case "/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			for !sseRelease.Load() {
				time.Sleep(5 * time.Millisecond)
			}
			_, _ = io.WriteString(w, `data: {"type":"message.part.updated","properties":{"part":{"id":"r1","sessionID":"sess-reattach-1","type":"text","text":"recovered"}}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"session.idle","properties":{"sessionID":"sess-reattach-1"}}`+"\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func assertStreamSawRecoveredAndCompleted(t *testing.T, stream <-chan agentruntime.StreamEvent) {
	t.Helper()
	var sawRecovered, sawCompleted bool
	for ev := range stream {
		if ev.Type == agentruntime.StreamEventOutput && ev.Content == "recovered" {
			sawRecovered = true
		}
		if ev.Type == agentruntime.StreamEventCompleted {
			sawCompleted = true
		}
	}
	if !sawRecovered || !sawCompleted {
		t.Fatalf("expected recovered + completed events, got recovered=%v completed=%v", sawRecovered, sawCompleted)
	}
}

func seedSessionState(t *testing.T, dir, sessID string) {
	t.Helper()
	b, err := json.Marshal(persistedSessionState{SessionID: sessID})
	if err != nil {
		t.Fatalf("marshal seed session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, sessionStateFilename), b, 0o600); err != nil {
		t.Fatalf("write seed session: %v", err)
	}
}

type fakeServerAuthReader struct {
	mu    sync.Mutex
	calls []string
	val   string
	err   error
}

func (f *fakeServerAuthReader) ReadServerAuth(_ context.Context, containerRef string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, containerRef)
	return f.val, f.err
}

type authLauncher struct {
	fakeLauncher
	authVal string
	authErr error
	calls   int
}

func (l *authLauncher) ReadServerAuth(_ context.Context, _ string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.authVal, l.authErr
}

func TestOpenCodeAdapter_BuildRunHandleAndReattachAuthRecovery(t *testing.T) {
	t.Parallel()

	assertBuildRunHandleAuth(t)

	wantAuth := "recovered-" + "123"
	srv := newBasicAuthReattachServer(wantAuth)
	defer srv.Close()

	baseHandle := agentruntime.RunHandle{
		RunID:         "run-auth-1",
		Scope:         agentruntime.RunScopeWriter,
		ContainerID:   "cid-auth-1",
		ContainerName: "factory-oc-run-auth-1",
		SessionID:     "sess-reattach-1",
		Endpoint:      srv.URL,
	}

	assertReattachAuthSuccessPaths(t, srv, baseHandle, wantAuth)
	assertReattachAuthFailClosed(t, srv, baseHandle)
}

func assertBuildRunHandleAuth(t *testing.T) {
	t.Helper()
	inMemVal := "in-memory-" + "val"
	built := buildRunHandle(
		agentruntime.RunRequest{RunID: "run-h1", Scope: agentruntime.RunScopeWriter},
		agentruntime.OpenCodeServeHandle{
			ContainerID:   "cid-h1",
			ContainerName: "factory-oc-run-h1",
			Endpoint:      "http://10.200.28.50:4096",
			ServerAuth:    inMemVal,
		},
		"sess-h1",
	)
	if built.ServerAuth != inMemVal {
		t.Fatalf("buildRunHandle omitted ServerAuth: %q", built.ServerAuth)
	}
	raw, err := json.Marshal(built)
	if err != nil {
		t.Fatalf("marshal handle: %v", err)
	}
	if strings.Contains(string(raw), inMemVal) {
		t.Fatalf("RunHandle JSON leaked ServerAuth: %s", string(raw))
	}
}

func assertReattachAuthSuccessPaths(t *testing.T, srv *httptest.Server, baseHandle agentruntime.RunHandle, wantAuth string) {
	t.Helper()

	hMem := baseHandle
	hMem.ServerAuth = wantAuth
	aMem, err := NewAdapter(AdapterConfig{Launcher: &fakeLauncher{}, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewAdapter mem: %v", err)
	}
	if err := aMem.Reattach(t.Context(), hMem, ""); err != nil {
		t.Fatalf("Reattach with handle.ServerAuth failed: %v", err)
	}

	reader := &fakeServerAuthReader{val: wantAuth}
	aReader, err := NewAdapter(AdapterConfig{Launcher: &fakeLauncher{}, ServerAuthReader: reader, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewAdapter reader: %v", err)
	}
	if err := aReader.Reattach(t.Context(), baseHandle, ""); err != nil {
		t.Fatalf("Reattach with ServerAuthReader failed: %v", err)
	}
	if len(reader.calls) != 1 || reader.calls[0] != "cid-auth-1" {
		t.Fatalf("unexpected ReadServerAuth calls: %v", reader.calls)
	}

	al := &authLauncher{authVal: wantAuth}
	aLauncher, err := NewAdapter(AdapterConfig{Launcher: al, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewAdapter launcher: %v", err)
	}
	if err := aLauncher.Reattach(t.Context(), baseHandle, ""); err != nil {
		t.Fatalf("Reattach with launcher ServerAuthReader failed: %v", err)
	}
	if al.calls != 1 {
		t.Fatalf("expected 1 ReadServerAuth call on launcher, got %d", al.calls)
	}
}

func assertReattachAuthFailClosed(t *testing.T, srv *httptest.Server, baseHandle agentruntime.RunHandle) {
	t.Helper()

	aNone, err := NewAdapter(AdapterConfig{Launcher: &fakeLauncher{}, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewAdapter none: %v", err)
	}
	if err := aNone.Reattach(t.Context(), baseHandle, ""); err == nil {
		t.Fatal("expected Reattach to fail closed without ServerAuth or ServerAuthReader")
	}

	for _, r := range []*fakeServerAuthReader{{err: errors.New("inspect failed")}, {val: "  "}} {
		aFail, err := NewAdapter(AdapterConfig{Launcher: &fakeLauncher{}, ServerAuthReader: r, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewAdapter fail: %v", err)
		}
		if err := aFail.Reattach(t.Context(), baseHandle, ""); err == nil {
			t.Fatal("expected Reattach to fail closed when reader fails/returns empty")
		}
	}
}

func newBasicAuthReattachServer(wantAuth string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/global/health":
			_, _ = io.WriteString(w, `{"healthy":true}`)
		case "/session/sess-reattach-1":
			_, _ = io.WriteString(w, `{"id":"sess-reattach-1"}`)
		case "/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			_, _ = io.WriteString(w, `data: {"type":"session.idle","properties":{"sessionID":"sess-reattach-1"}}`+"\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}
