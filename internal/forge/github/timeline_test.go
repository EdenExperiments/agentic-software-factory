package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func newTimelinePaginationServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet || r.URL.Path != "/repos/org/app/issues/42/timeline" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", `<`+srv.URL+`/repos/org/app/issues/42/timeline?per_page=100&page=2>; rel="next"`)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         1,
					"event":      "labeled",
					"actor":      map[string]any{"id": 10, "login": "alice", "type": "User"},
					"label":      map[string]any{"name": "change:feat"},
					"created_at": "2026-06-01T10:00:00Z",
				},
			})
		case "2":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         2,
					"event":      "labeled",
					"actor":      map[string]any{"id": 11, "login": "bob", "type": "User"},
					"label":      map[string]any{"name": "factory:ready"},
					"commit_id":  "abc123",
					"created_at": "2026-06-01T10:05:00Z",
				},
			})
		default:
			http.Error(w, "unexpected page", http.StatusBadRequest)
		}
	}))
	return srv
}

func TestClient_ListIssueTimeline_Paginated(t *testing.T) {
	t.Parallel()

	srv := newTimelinePaginationServer(t)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	events, err := client.GetIssueTimeline(context.Background(), forge.RepoID{Owner: "org", Name: "app"}, 42)
	if err != nil {
		t.Fatalf("GetIssueTimeline: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 timeline events, got %d", len(events))
	}
	if events[0].Label != "change:feat" || events[0].Actor.Login != "alice" {
		t.Fatalf("unexpected first event: %+v", events[0])
	}
	if events[1].Label != "factory:ready" || events[1].CommitID != "abc123" {
		t.Fatalf("unexpected second event: %+v", events[1])
	}
}

func newPermissionTestServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls.Add(1)
		switch r.URL.Path {
		case "/repos/org/app/collaborators/writer/permission":
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "write"})
		case "/repos/org/app/collaborators/triager/permission":
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "triage"})
		case "/repos/org/app/collaborators/outsider/permission":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
}

func TestClient_GetCollaboratorPermission(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := newPermissionTestServer(t, &calls)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	repo := forge.RepoID{Owner: "org", Name: "app"}

	cases := []struct {
		user       string
		wantPerm   forge.PermissionLevel
		wantAccess bool
	}{
		{"  ", forge.PermissionNone, false},
		{"writer", forge.PermissionWrite, true},
		{"triager", forge.PermissionTriage, false},
		{"outsider", forge.PermissionNone, false},
	}
	for _, tc := range cases {
		perm, err := client.GetCollaboratorPermission(context.Background(), repo, tc.user)
		if err != nil {
			t.Fatalf("GetCollaboratorPermission(%q): %v", tc.user, err)
		}
		if perm != tc.wantPerm || perm.HasWriteAccess() != tc.wantAccess {
			t.Fatalf("user %q: perm=%q access=%v, want %q/%v", tc.user, perm, perm.HasWriteAccess(), tc.wantPerm, tc.wantAccess)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 HTTP calls (blank skipped), got %d", calls.Load())
	}
}

func newVerifyLabelsTestServer(t *testing.T, alicePermCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/org/app/issues/10/timeline":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "event": "labeled", "actor": map[string]any{"id": 2, "login": "triager"}, "label": map[string]any{"name": "bug"}},
				{"id": 2, "event": "labeled", "actor": map[string]any{"id": 2, "login": "triager"}, "label": map[string]any{"name": "factory:ready"}},
				{"id": 3, "event": "labeled", "actor": map[string]any{"id": 1, "login": "alice"}, "label": map[string]any{"name": "factory:ready"}},
				{"id": 4, "event": "labeled", "actor": map[string]any{"id": 1, "login": "alice"}, "label": map[string]any{"name": "change:feat"}},
				{"id": 5, "event": "labeled", "actor": map[string]any{"id": 99, "login": "factory-bot[bot]", "type": "Bot"}, "label": map[string]any{"name": "factory:allow-gate-change"}},
			})
		case "/repos/org/app/issues/11/timeline":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 10, "event": "labeled", "actor": map[string]any{"id": 2, "login": "triager"}, "label": map[string]any{"name": "factory:ready"}},
			})
		case "/repos/org/app/issues/12/timeline":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case "/repos/org/app/collaborators/alice/permission":
			alicePermCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "maintain"})
		case "/repos/org/app/collaborators/triager/permission":
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "triage"})
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
}

func TestClient_VerifyTrustedLabels(t *testing.T) {
	t.Parallel()

	var alicePermCalls atomic.Int32
	srv := newVerifyLabelsTestServer(t, &alicePermCalls)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	repo := forge.RepoID{Owner: "org", Name: "app"}

	verified, err := client.VerifyTrustedLabels(
		context.Background(),
		repo,
		10,
		[]string{"bug", "factory:ready", "change:feat", "factory:allow-gate-change"},
		"factory-bot[bot]",
	)
	if err != nil {
		t.Fatalf("VerifyTrustedLabels(#10): %v", err)
	}
	if len(verified) != 3 {
		t.Fatalf("expected 3 verified privileged labels, got %d", len(verified))
	}
	if alicePermCalls.Load() != 1 {
		t.Fatalf("expected cached permission lookup for alice (1 call), got %d", alicePermCalls.Load())
	}
	if !verified[2].IsFactoryApp || verified[2].ActorLogin != "factory-bot[bot]" {
		t.Fatalf("expected trusted app verification for allow-gate-change, got %+v", verified[2])
	}

	if _, err := client.VerifyTrustedLabels(context.Background(), repo, 11, []string{"factory:ready"}); err == nil || !strings.Contains(err.Error(), "triage") {
		t.Fatalf("expected triage rejection error, got %v", err)
	}

	if _, err := client.VerifyTrustedLabels(context.Background(), repo, 12, []string{"factory:allow-new-deps"}); err == nil || !strings.Contains(err.Error(), "missing timeline labeled event") {
		t.Fatalf("expected missing timeline error, got %v", err)
	}
}

func TestComputeIssueSnapshotHash(t *testing.T) {
	t.Parallel()

	h1 := ComputeIssueSnapshotHash("Fix bug", "Body text")
	h2 := workflow.SnapshotHash("Fix bug", "Body text")
	if h1 != h2 {
		t.Fatalf("ComputeIssueSnapshotHash = %q, want %q", h1, h2)
	}
	if len(h1) != 64 {
		t.Fatalf("expected 64-char sha256 hex digest, got %d", len(h1))
	}
	if h1 == ComputeIssueSnapshotHash("Fix bug", "Tampered body") {
		t.Fatal("expected different hash when body changes")
	}
}
