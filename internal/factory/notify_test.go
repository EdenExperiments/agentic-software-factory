package factory

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type fixedTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestWebhookNotifier_ValidationAndRedaction(t *testing.T) {
	t.Parallel()

	if _, err := NewWebhookNotifier([]string{"ftp://invalid.example.com/hook"}, nil, nil, nil); err == nil {
		t.Fatal("expected error for non-HTTP(S) webhook URL")
	}

	var mu sync.Mutex
	var received []Notification
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var note Notification
		if err := json.Unmarshal(body, &note); err == nil {
			mu.Lock()
			received = append(received, note)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	clk := &fixedTestClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	notifier, err := NewWebhookNotifier([]string{srv.URL, srv.URL}, srv.Client(), secretclassifier.New(), clk)
	if err != nil {
		t.Fatalf("NewWebhookNotifier: %v", err)
	}
	if !notifier.Enabled() || len(notifier.Webhooks()) != 1 {
		t.Fatalf("expected deduplicated enabled webhook, got %v", notifier.Webhooks())
	}

	ephemeralLit := "ephemeral-secret-abc12345"
	notifier.RegisterLiteral("run_cred", ephemeralLit)
	ghSecret := "ghp_" + "1234567890abcdef" + "1234567890abcdef1234"

	sendNotifierSampleEvents(t, notifier, clk, ghSecret, ephemeralLit)

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 4 {
		t.Fatalf("expected 4 webhook deliveries (1 failed + 1 budget_80_pct + 2 paused), got %d: %+v", len(received), received)
	}
	assertFirstWebhookRedacted(t, received[0], ghSecret, ephemeralLit)
}

func sendNotifierSampleEvents(t *testing.T, notifier *WebhookNotifier, clk *fixedTestClock, ghSecret, ephemeralLit string) {
	t.Helper()
	if err := notifier.Notify(context.Background(), Notification{
		Event:   NotifyEventFailed,
		Repo:    "org/app",
		TaskID:  "task-1",
		Title:   "Failure with " + ghSecret,
		Message: "Failed using cred " + ephemeralLit,
		Metadata: map[string]string{
			"detail": "Bearer " + ephemeralLit,
		},
	}); err != nil {
		t.Fatalf("Notify failed: %v", err)
	}
	if err := notifier.NotifyOnce(context.Background(), "b80-key", Notification{
		Event:   NotifyEventBudget80Pct,
		Title:   "80% budget",
		Message: "used 80%",
	}); err != nil {
		t.Fatalf("NotifyOnce first: %v", err)
	}
	if err := notifier.NotifyOnce(context.Background(), "b80-key", Notification{
		Event:   NotifyEventBudget80Pct,
		Title:   "80% budget dup",
		Message: "dup",
	}); err != nil {
		t.Fatalf("NotifyOnce dup: %v", err)
	}
	if err := notifier.NotifyPaused(context.Background(), "operator pause"); err != nil {
		t.Fatalf("NotifyPaused: %v", err)
	}
	if err := notifier.NotifyPaused(context.Background(), "operator pause immediate repeat"); err != nil {
		t.Fatalf("NotifyPaused cooldown: %v", err)
	}
	clk.Advance(2 * time.Minute)
	if err := notifier.NotifyPaused(context.Background(), "operator pause after cooldown"); err != nil {
		t.Fatalf("NotifyPaused after cooldown: %v", err)
	}
}

func assertFirstWebhookRedacted(t *testing.T, first Notification, ghSecret, ephemeralLit string) {
	t.Helper()
	if strings.Contains(first.Title, ghSecret) || strings.Contains(first.Message, ephemeralLit) ||
		strings.Contains(first.Text, ephemeralLit) || strings.Contains(first.Metadata["detail"], ephemeralLit) {
		t.Fatalf("webhook payload leaked unredacted secret: %+v", first)
	}
}
