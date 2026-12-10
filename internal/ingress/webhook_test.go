package ingress_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func sendSignedWebhook(t *testing.T, handler http.Handler, secret, event, delivery string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", signWebhookBody(secret, body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestWebhookHandler_HMACVerificationAndMethods(t *testing.T) {
	sink := ingress.NewMemoryEventSink()
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret: "top-secret-key",
		Sink:   sink,
		Clock:  core.FixedClock{Time: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	// GET -> 405
	req := httptest.NewRequest(http.MethodGet, "/webhooks/github", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d", rec.Code)
	}

	// Missing signature -> 401
	req = httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("X-GitHub-Event", "issues")
	req.Header.Set("X-GitHub-Delivery", "del-1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing signature, got %d", rec.Code)
	}

	// Wrong signature -> 401
	rec = sendSignedWebhook(t, h, "wrong-secret", "issues", "del-2", []byte(`{}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid signature, got %d", rec.Code)
	}
}

func TestWebhookHandler_DeliveryDedup(t *testing.T) {
	const whSecret = "webhook-secret-123"
	sink := ingress.NewMemoryEventSink()
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret: whSecret,
		Sink:   sink,
		Clock:  core.FixedClock{Time: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	payload := []byte(`{
		"action": "opened",
		"issue": {"id": 1, "number": 7, "title": "Bug", "state": "open"},
		"repository": {"full_name": "org/app"},
		"sender": {"id": 9, "login": "alice"}
	}`)

	rec1 := sendSignedWebhook(t, h, whSecret, "issues", "del-dup-1", payload)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 on first delivery, got %d", rec1.Code)
	}
	rec2 := sendSignedWebhook(t, h, whSecret, "issues", "del-dup-1", payload)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on duplicate delivery, got %d", rec2.Code)
	}
	if len(sink.Events()) != 1 {
		t.Fatalf("expected 1 emitted event, got %d", len(sink.Events()))
	}
}

func TestWebhookHandler_PullRequestLabeledCapturesHeadSHA(t *testing.T) {
	const whSecret = "webhook-secret-123"
	sink := ingress.NewMemoryEventSink()
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret: whSecret,
		Sink:   sink,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	payload := []byte(`{
		"action": "labeled",
		"number": 42,
		"label": {"name": "factory:review"},
		"pull_request": {
			"id": 420,
			"number": 42,
			"state": "open",
			"draft": false,
			"head": {"ref": "feat/42", "sha": "deadbeef1234567890"},
			"base": {"ref": "main", "sha": "base0000"}
		},
		"repository": {"full_name": "org/app"},
		"sender": {"id": 10, "login": "maintainer"}
	}`)

	rec := sendSignedWebhook(t, h, whSecret, "pull_request", "del-pr-labeled", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	events := sink.Events()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.Type != ingress.EventPullRequestLabeled || ev.HeadSHA != "deadbeef1234567890" || ev.Label != "factory:review" {
		t.Fatalf("unexpected labeled PR event: %+v", ev)
	}
	if ev.PullRequest == nil || ev.PullRequest.HeadSHA != "deadbeef1234567890" {
		t.Fatalf("expected PullRequest snapshot with HeadSHA, got %+v", ev.PullRequest)
	}
}

func TestWebhookHandler_ClosedPRAndIssueWakeBlocked(t *testing.T) {
	const whSecret = "webhook-secret-123"
	sink := ingress.NewMemoryEventSink()
	wakeup := &recordingWakeup{}
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret: whSecret,
		Sink:   sink,
		Wakeup: wakeup,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	mergedPR := []byte(`{"action":"closed","pull_request":{"number":50,"state":"closed","merged":true,"head":{"ref":"f","sha":"s1"},"base":{"ref":"main"}},"repository":{"full_name":"org/app"}}`)
	closedPR := []byte(`{"action":"closed","pull_request":{"number":51,"state":"closed","merged":false,"head":{"ref":"f2","sha":"s2"},"base":{"ref":"main"}},"repository":{"full_name":"org/app"}}`)
	closedIssue := []byte(`{"action":"closed","issue":{"number":52,"state":"closed"},"repository":{"full_name":"org/app"}}`)

	for _, tc := range []struct {
		ev       string
		delivery string
		body     []byte
	}{
		{"pull_request", "d-1", mergedPR},
		{"pull_request", "d-2", closedPR},
		{"issues", "d-3", closedIssue},
	} {
		rec := sendSignedWebhook(t, h, whSecret, tc.ev, tc.delivery, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", tc.delivery, rec.Code)
		}
	}

	events := sink.Events()
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}
	if events[0].Type != ingress.EventPullRequestMerged || events[1].Type != ingress.EventPullRequestClosedUnmerged || events[2].Type != ingress.EventIssueClosed {
		t.Fatalf("unexpected event types: %+v", events)
	}
	wakes := wakeup.Calls()
	if len(wakes) != 2 || wakes[0].number != 50 || wakes[1].number != 52 {
		t.Fatalf("expected wakeups for PR #50 and Issue #52, got %+v", wakes)
	}
}

func TestWebhookHandler_CommentsReviewsChecksStatuses(t *testing.T) {
	const whSecret = "webhook-secret-123"
	sink := ingress.NewMemoryEventSink()
	h, err := ingress.NewWebhookHandler(ingress.WebhookHandlerConfig{
		Secret: whSecret,
		Sink:   sink,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}

	cases := []struct {
		ev       string
		delivery string
		body     string
		wantType ingress.EventType
	}{
		{"issue_comment", "c-1", `{"action":"created","issue":{"number":5},"comment":{"id":101,"body":"/factory retry"},"repository":{"full_name":"org/app"}}`, ingress.EventIssueCommentCreated},
		{"pull_request_review", "c-2", `{"action":"submitted","pull_request":{"number":6},"review":{"id":102,"state":"CHANGES_REQUESTED","body":"fix","commit_id":"abc"},"repository":{"full_name":"org/app"}}`, ingress.EventPullRequestReviewSubmitted},
		{"pull_request_review_comment", "c-3", `{"action":"created","pull_request":{"number":6},"comment":{"id":103,"body":"nit","commit_id":"abc"},"repository":{"full_name":"org/app"}}`, ingress.EventPullRequestReviewCommentAdded},
		{"check_run", "c-4", `{"action":"completed","check_run":{"id":104,"name":"ci","head_sha":"abc","status":"completed","conclusion":"success"},"repository":{"full_name":"org/app"}}`, ingress.EventCheckRunCompleted},
		{"status", "c-5", `{"id":105,"sha":"abc","state":"success","context":"ci/lint","repository":{"full_name":"org/app"}}`, ingress.EventCommitStatusUpdated},
	}

	for _, tc := range cases {
		rec := sendSignedWebhook(t, h, whSecret, tc.ev, tc.delivery, []byte(tc.body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", tc.ev, rec.Code)
		}
	}

	events := sink.Events()
	if len(events) != len(cases) {
		t.Fatalf("expected %d events, got %d", len(cases), len(events))
	}
	for i, tc := range cases {
		if events[i].Type != tc.wantType {
			t.Fatalf("case %d: got %s, want %s", i, events[i].Type, tc.wantType)
		}
	}
}

func TestNewWebhookServer_ConfiguresTimeouts(t *testing.T) {
	srv := ingress.NewWebhookServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("expected all server timeouts configured, got %+v", srv)
	}
}
