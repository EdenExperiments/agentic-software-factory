package opencode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
)

func TestClient_HealthSessionsPromptAbortAndModels(t *testing.T) {
	t.Parallel()

	const authVal = "oc-pw-1"
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+authVal))

	var mu sync.Mutex
	var authErrors int
	var abortedID string
	var promptBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != expectedAuth {
			mu.Lock()
			authErrors++
			mu.Unlock()
		}
		dispatchMockOpenCodeUnary(w, r, &mu, &promptBody, &abortedID)
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:   srv.URL,
		ServerAuth: authVal,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	health, err := client.Health(t.Context())
	if err != nil || !health.Healthy || health.Version != "2.5.1" {
		t.Fatalf("Health = (%+v, %v)", health, err)
	}
	assertClientSessionLifecycle(t, client)
	assertClientPromptAbortAndModels(t, client, &mu, &promptBody, &abortedID)

	mu.Lock()
	gotAuthErrors := authErrors
	mu.Unlock()
	if gotAuthErrors != 0 {
		t.Fatalf("expected 0 Basic auth mismatches, got %d", gotAuthErrors)
	}
}

func dispatchMockOpenCodeUnary(w http.ResponseWriter, r *http.Request, mu *sync.Mutex, promptBody, abortedID *string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method + " " + r.URL.Path {
	case "GET /global/health":
		_, _ = io.WriteString(w, `{"healthy":true,"version":"2.5.1"}`)
	case "POST /session":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"sess-42","title":"task-1"}`)
	case "GET /session/sess-42":
		_, _ = io.WriteString(w, `{"id":"sess-42","title":"task-1"}`)
	case "POST /session/sess-42/prompt_async":
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*promptBody = string(b)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case "POST /session/sess-42/abort":
		mu.Lock()
		*abortedID = "sess-42"
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case "GET /provider":
		_, _ = io.WriteString(w, `{"all":[{"id":"anthropic","name":"Anthropic","models":{"claude-sonnet-4-6":{"id":"claude-sonnet-4-6","name":"Claude Sonnet 4.6","tool_call":true,"limit":{"context":200000}}}}]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func assertClientSessionLifecycle(t *testing.T, client *Client) {
	t.Helper()
	sess, err := client.CreateSession(t.Context(), CreateSessionRequest{Title: "task-1"})
	if err != nil || sess.ID != "sess-42" {
		t.Fatalf("CreateSession = (%+v, %v)", sess, err)
	}
	got, err := client.GetSession(t.Context(), "sess-42")
	if err != nil || got.ID != "sess-42" {
		t.Fatalf("GetSession = (%+v, %v)", got, err)
	}
	if _, err := client.GetSession(t.Context(), "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
}

func assertClientPromptAbortAndModels(t *testing.T, client *Client, mu *sync.Mutex, promptBody, abortedID *string) {
	t.Helper()
	err := client.SendPromptAsync(t.Context(), "sess-42", PromptRequest{
		Model:  "anthropic/claude-sonnet-4-6",
		System: "sys prompt",
		Prompt: "fix issue",
	})
	if err != nil {
		t.Fatalf("SendPromptAsync: %v", err)
	}
	mu.Lock()
	gotPrompt := *promptBody
	mu.Unlock()
	if !strings.Contains(gotPrompt, `"providerID":"anthropic"`) || !strings.Contains(gotPrompt, `"fix issue"`) {
		t.Fatalf("unexpected prompt_async payload: %s", gotPrompt)
	}

	if err := client.AbortSession(t.Context(), "sess-42"); err != nil {
		t.Fatalf("AbortSession: %v", err)
	}
	mu.Lock()
	gotAbort := *abortedID
	mu.Unlock()
	if gotAbort != "sess-42" {
		t.Fatalf("expected abort for sess-42, got %q", gotAbort)
	}

	models, err := client.ListModels(t.Context())
	if err != nil || len(models) != 1 || models[0].ID != "anthropic/claude-sonnet-4-6" || models[0].ContextWindow != 200000 {
		t.Fatalf("ListModels = (%+v, %v)", models, err)
	}
}

func TestClient_StreamEventsFactoryCheckCapAndDeterministicHash(t *testing.T) {
	t.Parallel()

	longFailOut := buildLongFailingCheckOutput(220, "1.234s")
	longFailPayload, _ := json.Marshal(map[string]any{
		"type": "message.part.updated",
		"properties": map[string]any{
			"part": map[string]any{
				"id":        "part-chk-1",
				"sessionID": "sess-1",
				"type":      "tool",
				"tool":      "bash",
				"state": map[string]any{
					"status": "completed",
					"input":  map[string]any{"command": "factory-check ./..."},
					"output": longFailOut,
					"metadata": map[string]any{
						"exit": 1,
					},
				},
			},
		},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/event" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":\"other-sess\",\"status\":{\"type\":\"idle\"}}}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"p1\",\"sessionID\":\"sess-1\",\"type\":\"text\",\"text\":\"working\"}}}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"p2\",\"sessionID\":\"sess-1\",\"type\":\"tool\",\"tool\":\"edit\",\"state\":{\"status\":\"completed\",\"input\":{\"filePath\":\"pkg/a.go\"}}}}}\n\n")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", string(longFailPayload))
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"p3\",\"sessionID\":\"sess-1\",\"messageID\":\"m1\",\"type\":\"step-finish\",\"cost\":0.12,\"tokens\":{\"input\":100,\"output\":20,\"reasoning\":5,\"cache\":{\"read\":40,\"write\":10}}}}}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":\"sess-1\",\"status\":{\"type\":\"idle\"}}}\n\n")
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		Endpoint:   srv.URL,
		ServerAuth: "pw",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	events := collectStreamedEvents(t, client, "run-1", "sess-1")
	assertStreamedOpenCodeEvents(t, events)
}

func collectStreamedEvents(t *testing.T, client *Client, runID, sessionID string) []agentruntime.StreamEvent {
	t.Helper()
	ch := make(chan agentruntime.StreamEvent, 16)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := client.StreamEvents(ctx, runID, sessionID, ch); err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	close(ch)
	var events []agentruntime.StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	return events
}

func assertStreamedOpenCodeEvents(t *testing.T, events []agentruntime.StreamEvent) {
	t.Helper()
	if len(events) != 5 {
		t.Fatalf("expected 5 mapped events (filtering other-sess), got %d: %+v", len(events), events)
	}
	if events[0].Type != agentruntime.StreamEventOutput || events[0].Content != "working" {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}
	if events[1].Type != agentruntime.StreamEventFileEdit || events[1].FilePath != "pkg/a.go" {
		t.Fatalf("unexpected event[1]: %+v", events[1])
	}
	assertCheckResultEvent(t, events[2])
	assertUsageAndCompletedEvents(t, events[3], events[4])
}

func assertCheckResultEvent(t *testing.T, chk agentruntime.StreamEvent) {
	t.Helper()
	lineCount := strings.Count(chk.Content, "\n") + 1
	if chk.Type != agentruntime.StreamEventCheckResult || chk.CheckExitCode != 1 || lineCount > MaxCheckOutputLines {
		t.Fatalf("unexpected factory-check event (lines=%d): %+v", lineCount, chk)
	}
	wantHash := ComputeCheckHash(CapCheckOutputLines(buildLongFailingCheckOutput(220, "9.876s"), MaxCheckOutputLines))
	if chk.CheckHash == "" || chk.CheckHash != wantHash {
		t.Fatalf("CheckHash mismatch across timing noise: got %q want %q", chk.CheckHash, wantHash)
	}
}

func assertUsageAndCompletedEvents(t *testing.T, usage, completed agentruntime.StreamEvent) {
	t.Helper()
	if usage.Type != agentruntime.StreamEventUsage || usage.Usage == nil || usage.Usage.Usage.OutputTokens != 25 {
		t.Fatalf("unexpected usage event: %+v", usage)
	}
	if completed.Type != agentruntime.StreamEventCompleted || !completed.Final {
		t.Fatalf("expected final completed event, got %+v", completed)
	}
}

func buildLongFailingCheckOutput(lines int, dur string) string {
	var b strings.Builder
	b.WriteString("=== factory-check: FAIL (1 pkg(s)) ===\n")
	b.WriteString("\x1b[31mFAIL\x1b[0m\texample.com/pkg\t" + dur + "\n")
	b.WriteString("2026-12-17T10:00:00Z /tmp/go-build99999/obj: assertion failed\n")
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "detail failure line %d\n", i)
	}
	return b.String()
}
