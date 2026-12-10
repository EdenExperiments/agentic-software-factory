package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

var (
	_ forge.GitForgePort    = (*Client)(nil)
	_ forge.WorkTrackerPort = (*Client)(nil)
	_ forge.AlertSourcePort = (*Client)(nil)
	_ forge.CodeQualityPort = (*Client)(nil)
)

func newBlockedByTestServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		calls.Add(1)

		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode graphql request: %v", err)
		}
		if !strings.Contains(req.Query, "blockedBy(first: 100)") {
			t.Fatalf("expected blockedBy query, got %s", req.Query)
		}
		if len(req.Variables) != 9 {
			t.Fatalf("expected 9 variables for 3 deduplicated issues, got %d", len(req.Variables))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": blockedBySamplePayload(),
		})
	}))
}

func blockedBySamplePayload() map[string]any {
	return map[string]any{
		"issue_0": map[string]any{
			"issue": map[string]any{
				"blockedBy": map[string]any{
					"nodes": []map[string]any{
						{
							"number": 10,
							"state":  "OPEN",
							"title":  "Parent task",
							"repository": map[string]any{
								"owner": map[string]any{"login": "org"},
								"name":  "app",
							},
						},
						{
							"number": 5,
							"state":  "CLOSED",
							"title":  "Cross-repo dep",
							"repository": map[string]any{
								"owner": map[string]any{"login": "other-org"},
								"name":  "shared-lib",
							},
						},
					},
				},
			},
		},
		"issue_1": map[string]any{"issue": nil},
		"issue_2": map[string]any{
			"issue": map[string]any{
				"blockedBy": map[string]any{"nodes": []any{}},
			},
		},
	}
}

func TestClient_ListBlockedBy_BatchedAndCrossRepo(t *testing.T) {
	t.Parallel()

	defaultRepo := forge.RepoID{Owner: "org", Name: "app"}
	var calls atomic.Int32
	srv := newBlockedByTestServer(t, &calls)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)

	emptyRes, err := client.ListBlockedBy(context.Background(), defaultRepo, nil)
	if err != nil {
		t.Fatalf("ListBlockedBy(nil): %v", err)
	}
	if len(emptyRes) != 0 || calls.Load() != 0 {
		t.Fatalf("expected empty result and 0 calls, got %v (%d calls)", emptyRes, calls.Load())
	}

	otherRepo := forge.RepoID{Owner: "other-org", Name: "shared-lib"}
	got, err := client.ListBlockedBy(context.Background(), defaultRepo, []forge.BlockerRef{
		{IssueNumber: 12},
		{Repo: defaultRepo, IssueNumber: 12},
		{Repo: defaultRepo, IssueNumber: 99},
		{Repo: otherRepo, IssueNumber: 7},
	})
	if err != nil {
		t.Fatalf("ListBlockedBy: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 batched GraphQL call, got %d", calls.Load())
	}

	b12 := got[forge.BlockerRef{Repo: defaultRepo, IssueNumber: 12}]
	if len(b12) != 2 {
		t.Fatalf("expected 2 blockers for #12, got %+v", b12)
	}
	if b12[0] != (forge.BlockerRef{Repo: defaultRepo, IssueNumber: 10, State: "open", Title: "Parent task"}) {
		t.Fatalf("unexpected first blocker: %+v", b12[0])
	}
	if b12[1] != (forge.BlockerRef{Repo: otherRepo, IssueNumber: 5, State: "closed", Title: "Cross-repo dep"}) {
		t.Fatalf("unexpected cross-repo blocker: %+v", b12[1])
	}
	if len(got[forge.BlockerRef{Repo: defaultRepo, IssueNumber: 99}]) != 0 {
		t.Fatal("expected 0 blockers for missing issue #99")
	}
	if len(got[forge.BlockerRef{Repo: otherRepo, IssueNumber: 7}]) != 0 {
		t.Fatal("expected 0 blockers for #7")
	}
}

func newMultiBatchBlockersServer(t *testing.T, batchCount *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		batchCount.Add(1)

		var req struct {
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode graphql request: %v", err)
		}

		n := len(req.Variables) / 3
		data := make(map[string]any, n)
		for i := 0; i < n; i++ {
			num := int64(req.Variables[fmt.Sprintf("num%d", i)].(float64))
			data[blockerQueryAlias(i)] = map[string]any{
				"issue": map[string]any{
					"blockedBy": map[string]any{
						"nodes": []map[string]any{
							{
								"number": num + 100,
								"state":  "OPEN",
								"title":  "Blocker",
								"repository": map[string]any{
									"owner": map[string]any{"login": "org"},
									"name":  "app",
								},
							},
						},
					},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
}

func TestClient_BatchGetBlockers_MultiBatchPagination(t *testing.T) {
	t.Parallel()

	defaultRepo := forge.RepoID{Owner: "org", Name: "app"}
	var batchCount atomic.Int32
	srv := newMultiBatchBlockersServer(t, &batchCount)
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	refs := make([]forge.BlockerRef, 25)
	for i := range refs {
		refs[i] = forge.BlockerRef{IssueNumber: int64(i + 1)}
	}

	got, err := client.BatchGetBlockers(context.Background(), defaultRepo, refs)
	if err != nil {
		t.Fatalf("BatchGetBlockers: %v", err)
	}
	if batchCount.Load() != 2 {
		t.Fatalf("expected 2 GraphQL batches for 25 issues, got %d", batchCount.Load())
	}
	if len(got) != 25 {
		t.Fatalf("expected 25 entries, got %d", len(got))
	}
	for i := 1; i <= 25; i++ {
		blockers := got[forge.BlockerRef{Repo: defaultRepo, IssueNumber: int64(i)}]
		if len(blockers) != 1 || blockers[0].IssueNumber != int64(i+100) {
			t.Fatalf("unexpected blockers for #%d: %+v", i, blockers)
		}
	}
}

func TestClient_BatchGetBlockers_Errors(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]string{{"message": "field blockedBy not found"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	repo := forge.RepoID{Owner: "org", Name: "app"}

	if _, err := client.BatchGetBlockers(context.Background(), forge.RepoID{}, []forge.BlockerRef{{IssueNumber: 1}}); err == nil {
		t.Fatal("expected error for missing repo")
	}
	if _, err := client.BatchGetBlockers(context.Background(), repo, []forge.BlockerRef{{IssueNumber: 0}}); err == nil {
		t.Fatal("expected error for non-positive issue number")
	}
	_, err := client.BatchGetBlockers(context.Background(), repo, []forge.BlockerRef{{IssueNumber: 1}})
	if err == nil || !strings.Contains(err.Error(), "field blockedBy not found") {
		t.Fatalf("expected graphql error, got %v", err)
	}
}

func newMarkReadyTestServer(t *testing.T, graphqlCalls, commentCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/app/installations/42/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "test-cred-ready",
				"expires_at": "2026-06-01T13:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			graphqlCalls.Add(1)
			assertMarkReadyMutation(t, r)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/app/issues/9/comments":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/app/issues/9/comments":
			commentCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 55, "body": "ok"})
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
}

func assertMarkReadyMutation(t *testing.T, r *http.Request) {
	t.Helper()
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Fatalf("decode mutation: %v", err)
	}
	if !strings.Contains(req.Query, "markPullRequestReadyForReview") || req.Variables["id"] != "PR_node_123" {
		t.Fatalf("unexpected mutation: %s vars=%v", req.Query, req.Variables)
	}
}

func TestClient_MarkPRReadyForReview(t *testing.T) {
	t.Parallel()

	var graphqlCalls atomic.Int32
	var commentCalls atomic.Int32
	srv := newMarkReadyTestServer(t, &graphqlCalls, &commentCalls)
	defer srv.Close()

	repo := forge.RepoID{Owner: "org", Name: "app"}

	appClient := newTestClient(t, srv.URL, AuthModeApp)
	if err := appClient.MarkPRReadyForReview(context.Background(), repo, 9, "PR_node_123"); err != nil {
		t.Fatalf("App MarkPRReadyForReview: %v", err)
	}
	if graphqlCalls.Load() != 1 {
		t.Fatalf("expected 1 GraphQL call in App mode, got %d", graphqlCalls.Load())
	}

	patClient := newTestClient(t, srv.URL, AuthModePAT)
	if err := patClient.MarkPRReadyForReview(context.Background(), repo, 9, "PR_node_123"); err != nil {
		t.Fatalf("PAT MarkPRReadyForReview: %v", err)
	}
	if commentCalls.Load() != 1 {
		t.Fatalf("expected 1 marker comment fallback call in PAT mode, got %d", commentCalls.Load())
	}
}
