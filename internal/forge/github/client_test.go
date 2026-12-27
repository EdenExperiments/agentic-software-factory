package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

func newTestClient(t *testing.T, srvURL string, mode AuthMode) *Client {
	t.Helper()

	clk := core.FixedClock{Time: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var auth TokenProvider
	var err error
	if mode.IsPAT() {
		auth, err = NewPATAuthProvider(PATConfig{
			PersonalAccessToken: strings.Join([]string{"pat", "test", "client"}, "-"),
			AllowPAT:            true,
		})
	} else {
		key := generateTestRSAKey(t)
		auth, err = NewAppAuthProvider(AppAuthConfig{
			AppID:          1,
			InstallationID: 42,
			PrivateKey:     key,
			BaseURL:        srvURL,
			Clock:          clk,
		})
	}
	if err != nil {
		t.Fatalf("create auth provider: %v", err)
	}

	c, err := NewClient(ClientConfig{
		Auth:    auth,
		BaseURL: srvURL,
		Clock:   clk,
		Throttler: NewWriteThrottler(ThrottlerConfig{
			RatePerSecond: 100,
			Burst:         100,
			Clock:         clk,
		}),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestPermissionLevel_HasWriteAccess(t *testing.T) {
	t.Parallel()

	cases := []struct {
		level forge.PermissionLevel
		want  bool
	}{
		{forge.PermissionAdmin, true},
		{forge.PermissionMaintain, true},
		{forge.PermissionWrite, true},
		{forge.PermissionTriage, false},
		{forge.PermissionRead, false},
		{forge.PermissionNone, false},
	}
	for _, tc := range cases {
		if got := tc.level.HasWriteAccess(); got != tc.want {
			t.Errorf("PermissionLevel(%q).HasWriteAccess() = %v, want %v", tc.level, got, tc.want)
		}
	}
}

func TestClient_CreatePullRequest_PreLookupAnd422Idempotency(t *testing.T) {
	t.Parallel()

	var lookupCalls atomic.Int32
	var postCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/org/app/pulls" {
			n := lookupCalls.Add(1)
			if n == 1 {
				// Pre-lookup finds nothing -> triggers POST.
				_ = json.NewEncoder(w).Encode([]any{})
				return
			}
			// Re-query after 422 finds the existing PR.
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 10, "number": 7, "title": "Existing PR", "state": "open"},
			})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/repos/org/app/pulls" {
			postCalls.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "A pull request already exists"})
			return
		}
		http.Error(w, "unexpected request", http.StatusNotFound)
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	pr, err := client.CreatePullRequest(context.Background(), forge.RepoID{Owner: "org", Name: "app"}, forge.CreatePRInput{
		Title: "My PR",
		Head:  "feat/x",
		Base:  "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if pr.Number != 7 {
		t.Fatalf("expected PR #7, got #%d", pr.Number)
	}
	if postCalls.Load() != 1 || lookupCalls.Load() != 2 {
		t.Fatalf("expected 1 POST and 2 GET lookups, got post=%d lookup=%d", postCalls.Load(), lookupCalls.Load())
	}
}

func newCheckRunTestServer(checkRunPosts, statusPosts *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      strings.Join([]string{"test", "app", "cred"}, "-"),
				"expires_at": "2026-06-01T13:00:00Z",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/app/commits/abc123/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"check_runs": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/app/check-runs":
			checkRunPosts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 55, "name": "factory-gate", "head_sha": "abc123", "status": "completed", "conclusion": "success",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/app/statuses/abc123":
			statusPosts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 88, "state": "success", "context": "factory-gate",
			})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
}

func TestClient_UpsertCheckRun_AppVsPATFallback(t *testing.T) {
	t.Parallel()

	var checkRunPosts atomic.Int32
	var statusPosts atomic.Int32

	srv := newCheckRunTestServer(&checkRunPosts, &statusPosts)
	defer srv.Close()

	repo := forge.RepoID{Owner: "org", Name: "app"}
	in := forge.CheckRunInput{
		Name:       "factory-gate",
		HeadSHA:    "abc123",
		Status:     "completed",
		Conclusion: "success",
		Title:      "All gates passed",
	}

	appClient := newTestClient(t, srv.URL, AuthModeApp)
	if _, err := appClient.UpsertCheckRun(context.Background(), repo, in); err != nil {
		t.Fatalf("App UpsertCheckRun: %v", err)
	}

	patClient := newTestClient(t, srv.URL, AuthModePAT)
	if _, err := patClient.UpsertCheckRun(context.Background(), repo, in); err != nil {
		t.Fatalf("PAT UpsertCheckRun: %v", err)
	}

	if checkRunPosts.Load() != 1 || statusPosts.Load() != 1 {
		t.Fatalf("expected 1 check-run post and 1 status post, got checkRuns=%d statuses=%d",
			checkRunPosts.Load(), statusPosts.Load())
	}
}

func TestClient_UpsertMarkerComment(t *testing.T) {
	t.Parallel()

	var patchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/app/issues/5/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 901, "body": "<!-- factory-review:v1 -->\nold body"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/org/app/issues/comments/901":
			patchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 901, "body": "<!-- factory-review:v1 -->\nnew body",
			})
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	cm, err := client.UpsertMarkerComment(context.Background(), forge.RepoID{Owner: "org", Name: "app"}, 5,
		"<!-- factory-review:v1 -->", "new body")
	if err != nil {
		t.Fatalf("UpsertMarkerComment: %v", err)
	}
	if cm.ID != 901 || patchCalls.Load() != 1 {
		t.Fatalf("expected comment 901 patched once, got id=%d patches=%d", cm.ID, patchCalls.Load())
	}
}

func TestClient_SubmitPRReview_422InlineFallback(t *testing.T) {
	t.Parallel()

	var attempt atomic.Int32
	var fallbackBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/repos/org/app/pulls/12/reviews" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if attempt.Add(1) == 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Line could not be resolved"})
			return
		}
		if _, hasComments := payload["comments"]; hasComments {
			t.Error("expected fallback review to omit inline comments")
		}
		if b, ok := payload["body"].(string); ok {
			fallbackBody = b
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 33, "state": "COMMENTED", "body": fallbackBody,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv.URL, AuthModePAT)
	rev, err := client.SubmitPRReview(context.Background(), forge.RepoID{Owner: "org", Name: "app"}, 12, forge.PRReviewInput{
		Event: "COMMENT",
		Body:  "Summary",
		Comments: []forge.InlineComment{
			{Path: "pkg/a.go", Line: 42, Body: "Check nil"},
		},
	})
	if err != nil {
		t.Fatalf("SubmitPRReview: %v", err)
	}
	if rev.ID != 33 || !strings.Contains(fallbackBody, "pkg/a.go:42") {
		t.Fatalf("expected fallback body with inline finding, got id=%d body=%q", rev.ID, fallbackBody)
	}
}

func TestClient_ConditionalPolling_304AndHighWater(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"etag-304"` {
			w.Header().Set("ETag", `"etag-304"`)
			w.Header().Set("X-Poll-Interval", "45")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 2, "number": 2, "title": "Older", "updated_at": base.Add(-10 * time.Second).Format(time.RFC3339)},
			})
			return
		}
		w.Header().Set("ETag", `"etag-p1"`)
		w.Header().Set("Link", `<`+srvURL+`/repos/org/app/issues?state=all&page=2>; rel="next"`)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "number": 1, "title": "Newer", "updated_at": base.Format(time.RFC3339)},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	client := newTestClient(t, srv.URL, AuthModePAT)
	repo := forge.RepoID{Owner: "org", Name: "app"}

	res304, err := client.ListIssuesConditional(context.Background(), repo, forge.ConditionalRequest{ETag: `"etag-304"`})
	if err != nil {
		t.Fatalf("ListIssuesConditional 304: %v", err)
	}
	if !res304.NotModified || res304.PollInterval != 45 {
		t.Fatalf("expected 304 with pollInterval=45, got %+v", res304)
	}

	// HighWaterAt = base - 5s -> cutoff = base - 7s. Page 1 last item is at base (>= cutoff),
	// so Page 2 is fetched and stops after Page 2 item at base - 10s (< cutoff).
	hw := base.Add(-5 * time.Second)
	resPaged, err := client.ListIssuesConditional(context.Background(), repo, forge.ConditionalRequest{HighWaterAt: &hw})
	if err != nil {
		t.Fatalf("ListIssuesConditional paged: %v", err)
	}
	if len(resPaged.Items) != 2 || resPaged.ETag != `"etag-p1"` {
		t.Fatalf("expected 2 items and etag-p1, got len=%d etag=%q", len(resPaged.Items), resPaged.ETag)
	}
}

func TestClient_DependabotCursorPagination(t *testing.T) {
	t.Parallel()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "" {
			http.Error(w, "page= is forbidden on dependabot/alerts", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("after") == "cur1" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 2, "state": "open", "updated_at": "2026-06-01T11:00:00Z"},
			})
			return
		}
		w.Header().Set("Link", `<`+srvURL+`/repos/org/app/dependabot/alerts?after=cur1>; rel="next"`)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"number": 1, "state": "open", "updated_at": "2026-06-01T12:00:00Z"},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	client := newTestClient(t, srv.URL, AuthModePAT)
	res, err := client.ListDependabotAlertsConditional(context.Background(), forge.RepoID{Owner: "org", Name: "app"}, forge.ConditionalRequest{})
	if err != nil {
		t.Fatalf("ListDependabotAlertsConditional: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 dependabot alerts, got %d", len(res.Items))
	}
}

func TestClient_BlocksRedirectsAndPreventsAuthHeaderExfiltration(t *testing.T) {
	t.Parallel()

	clk := core.FixedClock{Time: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var sinkHits atomic.Int32
	sinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sinkHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sinkSrv.Close()

	cases := []struct {
		name         string
		statusCode   int
		sameHost     bool
		useGraphQL   bool
		customClient bool
	}{
		{name: "rest_302_cross_host", statusCode: http.StatusFound},
		{name: "rest_307_cross_host", statusCode: http.StatusTemporaryRedirect},
		{name: "rest_301_same_host", statusCode: http.StatusMovedPermanently, sameHost: true},
		{name: "graphql_308_cross_host", statusCode: http.StatusPermanentRedirect, useGraphQL: true},
		{name: "rest_302_custom_client_cloned", statusCode: http.StatusFound, customClient: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sameHostHits atomic.Int32
			var srvURL string
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/stolen" {
					sameHostHits.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				target := sinkSrv.URL + "/capture?token=canary_redirect_query_secret#frag_canary_secret"
				if tc.sameHost {
					target = srvURL + "/stolen?token=canary_redirect_query_secret#frag_canary_secret"
				}
				http.Redirect(w, r, target, tc.statusCode)
			}))
			defer apiSrv.Close()
			srvURL = apiSrv.URL

			auth, err := NewPATAuthProvider(PATConfig{
				PersonalAccessToken: strings.Join([]string{"pat", "redirect", "guard"}, "-"),
				AllowPAT:            true,
			})
			if err != nil {
				t.Fatalf("NewPATAuthProvider: %v", err)
			}

			var callerClient *http.Client
			if tc.customClient {
				callerClient = &http.Client{Timeout: 5 * time.Second}
			}
			client, err := NewClient(ClientConfig{
				Auth:       auth,
				BaseURL:    apiSrv.URL,
				HTTPClient: callerClient,
				Clock:      clk,
				Throttler:  NewWriteThrottler(ThrottlerConfig{RatePerSecond: 100, Burst: 100, Clock: clk}),
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if tc.customClient && callerClient.CheckRedirect != nil {
				t.Fatal("NewClient must clone caller HTTPClient without mutating it")
			}

			repo := forge.RepoID{Owner: "org", Name: "app"}
			if tc.useGraphQL {
				_, err = client.ListBlockedBy(context.Background(), repo, []forge.BlockerRef{{Repo: repo, IssueNumber: 1}})
			} else {
				_, err = client.GetRepository(context.Background(), repo)
			}
			if !errors.Is(err, ErrRedirectDisallowed) {
				t.Fatalf("expected ErrRedirectDisallowed, got %v", err)
			}
			if strings.Contains(err.Error(), "canary_redirect_query_secret") || strings.Contains(err.Error(), "frag_canary_secret") {
				t.Fatalf("redirect error leaked Location query/fragment secret: %v", err)
			}
			if sameHostHits.Load() != 0 {
				t.Fatalf("same-host redirect target received %d requests, want 0", sameHostHits.Load())
			}
		})
	}

	if sinkHits.Load() != 0 {
		t.Fatalf("cross-host redirect sink received %d requests (Authorization header leak!), want 0", sinkHits.Load())
	}
}
