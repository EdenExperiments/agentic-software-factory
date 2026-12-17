package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const defaultWebhookTimeout = 5 * time.Second

// NotificationEvent identifies the daemon or task lifecycle trigger for an ops webhook.
type NotificationEvent string

const (
	NotifyEventFailed         NotificationEvent = "failed"
	NotifyEventNeedsAttention NotificationEvent = "needs_attention"
	NotifyEventBudget80Pct    NotificationEvent = "budget_80_pct"
	NotifyEventPaused         NotificationEvent = "paused"
)

// Notification represents a redacted operational webhook notification payload.
type Notification struct {
	Event     NotificationEvent `json:"event"`
	Repo      string            `json:"repo,omitempty"`
	TaskID    string            `json:"task_id,omitempty"`
	RunID     string            `json:"run_id,omitempty"`
	Issue     int64             `json:"issue_number,omitempty"`
	PRNumber  int64             `json:"pr_number,omitempty"`
	Title     string            `json:"title"`
	Message   string            `json:"message"`
	Text      string            `json:"text"`
	Timestamp time.Time         `json:"timestamp"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// WebhookNotifier delivers secret-redacted JSON notifications to configured
// webhook URLs (ntfy/Slack/Discord/generic) on failed, needs_attention, 80% budget,
// and paused events.
type WebhookNotifier struct {
	webhooks   []string
	client     *http.Client
	classifier *secretclassifier.Classifier
	clock      core.Clock

	mu         sync.Mutex
	dedupKeys  map[string]struct{}
	lastPaused time.Time
}

// NewWebhookNotifier constructs a WebhookNotifier from webhook URLs.
// Empty or invalid non-HTTP(S) URLs are rejected.
func NewWebhookNotifier(
	webhooks []string,
	client *http.Client,
	classifier *secretclassifier.Classifier,
	clock core.Clock,
) (*WebhookNotifier, error) {
	cleaned, err := validateWebhookURLs(webhooks)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: defaultWebhookTimeout}
	}
	if classifier == nil {
		classifier = secretclassifier.New()
	}
	if clock == nil {
		clock = wallClock{}
	}
	return &WebhookNotifier{
		webhooks:   cleaned,
		client:     client,
		classifier: classifier,
		clock:      clock,
		dedupKeys:  make(map[string]struct{}),
	}, nil
}

func validateWebhookURLs(raw []string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, fmt.Errorf("invalid notification webhook URL %q", entry)
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out, nil
}

// RegisterLiteral adds an exact-match secret value scrubbed from outgoing payloads.
func (n *WebhookNotifier) RegisterLiteral(name, literal string) {
	if n == nil || n.classifier == nil || strings.TrimSpace(literal) == "" {
		return
	}
	n.classifier.RegisterLiteral(name, literal)
}

// Enabled reports whether at least one webhook endpoint is configured.
func (n *WebhookNotifier) Enabled() bool {
	return n != nil && len(n.webhooks) > 0
}

// Webhooks returns a cloned list of configured webhook URLs.
func (n *WebhookNotifier) Webhooks() []string {
	if n == nil {
		return nil
	}
	return slices.Clone(n.webhooks)
}

// Notify redacts n using pkg/secretclassifier and posts JSON to every configured webhook.
func (n *WebhookNotifier) Notify(ctx context.Context, note Notification) error {
	if !n.Enabled() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sanitized := n.sanitizeNotification(note)
	body, err := json.Marshal(sanitized)
	if err != nil {
		return fmt.Errorf("marshal webhook notification: %w", err)
	}

	var errs []error
	for _, target := range n.webhooks {
		if postErr := n.postJSON(ctx, target, body); postErr != nil {
			errs = append(errs, postErr)
		}
	}
	return errors.Join(errs...)
}

// NotifyOnce deduplicates notifications by dedupKey (useful for 80% budget alerts).
func (n *WebhookNotifier) NotifyOnce(ctx context.Context, dedupKey string, note Notification) error {
	if !n.Enabled() {
		return nil
	}
	if dedupKey != "" {
		n.mu.Lock()
		if _, seen := n.dedupKeys[dedupKey]; seen {
			n.mu.Unlock()
			return nil
		}
		n.dedupKeys[dedupKey] = struct{}{}
		n.mu.Unlock()
	}
	return n.Notify(ctx, note)
}

// NotifyPaused emits a paused notification at most once per cooldown interval.
func (n *WebhookNotifier) NotifyPaused(ctx context.Context, reason string) error {
	if !n.Enabled() {
		return nil
	}
	now := n.clock.Now().UTC()
	n.mu.Lock()
	if !n.lastPaused.IsZero() && now.Sub(n.lastPaused) < time.Minute {
		n.mu.Unlock()
		return nil
	}
	n.lastPaused = now
	n.mu.Unlock()

	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "factoryd is paused; intake dispatch is halted until resumed"
	}
	return n.Notify(ctx, Notification{
		Event:   NotifyEventPaused,
		Title:   "Factory Daemon Paused",
		Message: msg,
	})
}

func (n *WebhookNotifier) sanitizeNotification(note Notification) Notification {
	out := note
	if out.Timestamp.IsZero() {
		out.Timestamp = n.clock.Now().UTC()
	}
	out.Repo = n.redact(out.Repo)
	out.TaskID = n.redact(out.TaskID)
	out.RunID = n.redact(out.RunID)
	out.Title = n.redact(out.Title)
	out.Message = n.redact(out.Message)
	if out.Title == "" {
		out.Title = string(out.Event)
	}
	if out.Text == "" {
		out.Text = fmt.Sprintf("[%s] %s: %s", out.Event, out.Title, out.Message)
	} else {
		out.Text = n.redact(out.Text)
	}
	if len(out.Metadata) > 0 {
		redactedMeta := make(map[string]string, len(out.Metadata))
		for k, v := range out.Metadata {
			redactedMeta[n.redact(k)] = n.redact(v)
		}
		out.Metadata = redactedMeta
	}
	return out
}

func (n *WebhookNotifier) redact(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	return n.classifier.Redact(trimmed)
}

func (n *WebhookNotifier) postJSON(ctx context.Context, targetURL string, body []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, defaultWebhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create webhook request for %s: %w", targetURL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agentic-software-factory")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("post webhook %s: %w", targetURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook %s returned status %d", targetURL, resp.StatusCode)
	}
	return nil
}
