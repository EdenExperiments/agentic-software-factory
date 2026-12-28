package ingress_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/github"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type staticTokenProvider struct{}

func (staticTokenProvider) Token(context.Context) (string, error) { return "test-cred", nil }
func (staticTokenProvider) InstallationID() int64                 { return 42 }
func (staticTokenProvider) Mode() github.AuthMode                 { return github.AuthModeApp }

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newMutableClock(t time.Time) *mutableClock {
	return &mutableClock{now: t}
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type recordingWakeup struct {
	mu    sync.Mutex
	calls []wakeupCall
}

type wakeupCall struct {
	repo   forge.RepoID
	number int64
	reason ingress.EventType
}

func (w *recordingWakeup) WakeBlockedBy(_ context.Context, repo forge.RepoID, number int64, reason ingress.EventType) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, wakeupCall{repo: repo, number: number, reason: reason})
	return nil
}

func (w *recordingWakeup) Calls() []wakeupCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]wakeupCall, len(w.calls))
	copy(out, w.calls)
	return out
}

type stubTracker struct {
	trackedPRs   map[int64]bool
	blockedTasks bool
	activePRs    []ingress.TrackedPR
}

func (t *stubTracker) IsTrackedPR(_ context.Context, _ forge.RepoID, number int64) (bool, error) {
	return t.trackedPRs[number], nil
}

func (t *stubTracker) HasBlockedTasks(_ context.Context, _ forge.RepoID) (bool, error) {
	return t.blockedTasks, nil
}

func (t *stubTracker) ListActivePRs(_ context.Context, _ forge.RepoID) ([]ingress.TrackedPR, error) {
	return t.activePRs, nil
}

type failingSink struct {
	err error
}

func (s *failingSink) Emit(context.Context, ingress.DomainEvent) error {
	return s.err
}

type retryAfterErr struct {
	d time.Duration
}

func (e retryAfterErr) Error() string             { return "rate limited" }
func (e retryAfterErr) RetryAfter() time.Duration { return e.d }

type fakePollerClient struct {
	issuesResp       forge.ConditionalResponse[forge.Issue]
	issuesErr        error
	openPRsResp      forge.ConditionalResponse[forge.PullRequest]
	issueCommentResp forge.ConditionalResponse[forge.Comment]
	prCommentResp    forge.ConditionalResponse[forge.Comment]
	prsByNum         map[int64]forge.PullRequest
	reviewsByNum     map[int64][]forge.Review
	checksBySHA      map[string][]forge.CheckRun
	statusesBySHA    map[string][]forge.CommitStatus

	getPRCalls       int
	listReviewsCalls int
	listChecksCalls  int
}

func (f *fakePollerClient) ListIssuesConditional(context.Context, forge.RepoID, forge.ConditionalRequest) (forge.ConditionalResponse[forge.Issue], error) {
	return f.issuesResp, f.issuesErr
}

func (f *fakePollerClient) ListOpenPullRequestsConditional(context.Context, forge.RepoID, forge.ConditionalRequest) (forge.ConditionalResponse[forge.PullRequest], error) {
	return f.openPRsResp, nil
}

func (f *fakePollerClient) GetPullRequest(_ context.Context, _ forge.RepoID, number int64) (forge.PullRequest, error) {
	f.getPRCalls++
	if pr, ok := f.prsByNum[number]; ok {
		return pr, nil
	}
	return forge.PullRequest{}, errors.New("not found")
}

func (f *fakePollerClient) ListIssueCommentsConditional(context.Context, forge.RepoID, forge.ConditionalRequest) (forge.ConditionalResponse[forge.Comment], error) {
	return f.issueCommentResp, nil
}

func (f *fakePollerClient) ListPRReviewCommentsConditional(context.Context, forge.RepoID, forge.ConditionalRequest) (forge.ConditionalResponse[forge.Comment], error) {
	return f.prCommentResp, nil
}

func (f *fakePollerClient) ListPRReviews(_ context.Context, _ forge.RepoID, number int64) ([]forge.Review, error) {
	f.listReviewsCalls++
	return f.reviewsByNum[number], nil
}

func (f *fakePollerClient) ListCheckRuns(_ context.Context, _ forge.RepoID, ref string) ([]forge.CheckRun, error) {
	f.listChecksCalls++
	return f.checksBySHA[ref], nil
}

func (f *fakePollerClient) ListCommitStatuses(_ context.Context, _ forge.RepoID, ref string) ([]forge.CommitStatus, error) {
	return f.statusesBySHA[ref], nil
}

func newTestConditionalServer(baseTime time.Time, pollCount *atomic.Int32) *httptest.Server {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/app/issues":
			handleTestIssues(w, r, srvURL, baseTime, pollCount)
		case "/repos/org/app/pulls":
			handleTestOpenPRs(w, r, baseTime)
		case "/repos/org/app/issues/comments":
			handleTestEmptyConditional(w, r, `"etag-ic-1"`)
		case "/repos/org/app/pulls/comments":
			handleTestEmptyConditional(w, r, `"etag-pc-1"`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srvURL = srv.URL
	return srv
}

func TestPoller_Stream1And2_Conditional304AndTieBreakPagination(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	prevHW := baseTime.Add(-10 * time.Second)
	var pollCount atomic.Int32

	srv := newTestConditionalServer(baseTime, &pollCount)
	defer srv.Close()

	ghClient, err := github.NewClient(github.ClientConfig{
		Auth:    staticTokenProvider{},
		BaseURL: srv.URL,
		Clock:   core.FixedClock{Time: baseTime},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	repo := forge.RepoID{Owner: "org", Name: "app"}
	etagCache := ingress.NewMemoryETagCacheStore()
	if err := etagCache.Put(context.Background(), ingress.ETagCacheEntry{
		StreamKey:   "org/app:issues",
		ETag:        `"etag-issues-0"`,
		HighWaterAt: &prevHW,
	}); err != nil {
		t.Fatalf("seed etagCache: %v", err)
	}

	sink := ingress.NewMemoryEventSink()
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:     []forge.RepoID{repo},
		Client:    ghClient,
		ETagCache: etagCache,
		Sink:      sink,
		Tracker:   &stubTracker{trackedPRs: map[int64]bool{10: true}},
		Clock:     core.FixedClock{Time: baseTime},
		JitterFn:  func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("first PollRepoOnce: %v", err)
	}
	pollCount.Store(1)
	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("second PollRepoOnce (304): %v", err)
	}

	assertStream1And2Results(t, sink.Events(), etagCache)
}

func assertStream1And2Results(t *testing.T, events []ingress.DomainEvent, etagCache ingress.ETagCacheStore) {
	t.Helper()
	if len(events) != 3 {
		t.Fatalf("expected 3 unique events (2 issues + 1 open PR), got %d: %+v", len(events), events)
	}
	if events[2].Type != ingress.EventPullRequestSynchronize || events[2].HeadSHA != "sha-pr-10" || events[2].BaseRef != "main" || !events[2].Draft {
		t.Fatalf("unexpected open PR event: %+v", events[2])
	}
	entry, ok, err := etagCache.Get(context.Background(), "org/app:issues")
	if err != nil || !ok || entry.ETag != `"etag-issues-1"` {
		t.Fatalf("expected persisted ETag \"etag-issues-1\", got ok=%v entry=%+v err=%v", ok, entry, err)
	}
}

func handleTestIssues(w http.ResponseWriter, r *http.Request, srvURL string, baseTime time.Time, pollCount *atomic.Int32) {
	if pollCount.Load() > 0 && r.Header.Get("If-None-Match") == `"etag-issues-1"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	page := r.URL.Query().Get("page")
	w.Header().Set("Content-Type", "application/json")
	if page == "2" {
		// Duplicate #2 at tie-break boundary + older #3 beyond high_water_at - 2s
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 2, "number": 2, "title": "Two", "state": "open", "created_at": baseTime.Add(-20 * time.Second), "updated_at": baseTime.Add(-11 * time.Second)},
		})
		return
	}
	w.Header().Set("ETag", `"etag-issues-1"`)
	w.Header().Set("Link", `<`+srvURL+`/repos/org/app/issues?page=2>; rel="next"`)
	_ = json.NewEncoder(w).Encode([]map[string]any{
		{"id": 1, "number": 1, "title": "One", "state": "open", "created_at": baseTime, "updated_at": baseTime},
		{"id": 2, "number": 2, "title": "Two", "state": "open", "created_at": baseTime.Add(-20 * time.Second), "updated_at": baseTime.Add(-11 * time.Second)},
	})
}

func handleTestOpenPRs(w http.ResponseWriter, r *http.Request, baseTime time.Time) {
	if r.Header.Get("If-None-Match") == `"etag-prs-1"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", `"etag-prs-1"`)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]map[string]any{
		{
			"id": 100, "number": 10, "title": "PR 10", "state": "open", "draft": true,
			"head":       map[string]any{"ref": "feat/10", "sha": "sha-pr-10"},
			"base":       map[string]any{"ref": "main", "sha": "sha-base"},
			"created_at": baseTime.Add(-5 * time.Second), "updated_at": baseTime,
		},
	})
}

func handleTestEmptyConditional(w http.ResponseWriter, r *http.Request, etag string) {
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`[]`))
}

func TestPoller_AtomicETagPersist_NotUpdatedOnError(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	etagCache := ingress.NewMemoryETagCacheStore()
	client := &fakePollerClient{
		issuesResp: forge.ConditionalResponse[forge.Issue]{
			ETag:         `"new-etag"`,
			MaxUpdatedAt: &now,
			Items:        []forge.Issue{{Number: 1, State: "open", CreatedAt: now, UpdatedAt: now}},
		},
	}
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:     []forge.RepoID{repo},
		Client:    client,
		ETagCache: etagCache,
		Sink:      &failingSink{err: errors.New("db down")},
		Clock:     core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	if _, err := poller.PollRepoOnce(context.Background(), repo); err == nil {
		t.Fatal("expected error from failing sink")
	}
	if _, ok, _ := etagCache.Get(context.Background(), "org/app:issues"); ok {
		t.Fatal("etagCache must NOT be persisted when processing fails")
	}
}

func TestPoller_ClosedPRDistinguishesMergedVsClosedUnmergedAndWakesBlocked(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	client := &fakePollerClient{
		issuesResp: forge.ConditionalResponse[forge.Issue]{
			Items: []forge.Issue{
				{Number: 11, State: "closed", IsPullRequest: true, UpdatedAt: now},
				{Number: 12, State: "closed", IsPullRequest: true, UpdatedAt: now},
				{Number: 13, State: "closed", IsPullRequest: false, UpdatedAt: now},
			},
		},
		prsByNum: map[int64]forge.PullRequest{
			11: {Number: 11, State: "closed", Merged: true, HeadSHA: "sha-11", BaseRef: "main", UpdatedAt: now},
			12: {Number: 12, State: "closed", Merged: false, HeadSHA: "sha-12", BaseRef: "main", UpdatedAt: now},
		},
	}
	sink := ingress.NewMemoryEventSink()
	wakeup := &recordingWakeup{}
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:   []forge.RepoID{repo},
		Client:  client,
		Sink:    sink,
		Wakeup:  wakeup,
		Tracker: &stubTracker{trackedPRs: map[int64]bool{11: true, 12: true}},
		Clock:   core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce: %v", err)
	}
	events := sink.Events()
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}
	if events[0].Type != ingress.EventPullRequestMerged || events[1].Type != ingress.EventPullRequestClosedUnmerged || events[2].Type != ingress.EventIssueClosed {
		t.Fatalf("unexpected event types: %+v", events)
	}
	wakes := wakeup.Calls()
	if len(wakes) != 2 || wakes[0].number != 11 || wakes[1].number != 13 {
		t.Fatalf("expected wakeups for PR #11 and Issue #13, got %+v", wakes)
	}
}

func TestPoller_UntrackedOpenPR_TriggersOnDemandReviews(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	client := &fakePollerClient{
		openPRsResp: forge.ConditionalResponse[forge.PullRequest]{
			Items: []forge.PullRequest{{Number: 20, HeadSHA: "sha-20", BaseRef: "main", CreatedAt: now.Add(-time.Minute), UpdatedAt: now}},
		},
		reviewsByNum: map[int64][]forge.Review{
			20: {{ID: 501, PRNumber: 20, State: "COMMENTED", Body: "/factory review", CommitID: "sha-20", SubmittedAt: now}},
		},
	}
	sink := ingress.NewMemoryEventSink()
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:   []forge.RepoID{repo},
		Client:  client,
		Sink:    sink,
		Tracker: &stubTracker{trackedPRs: map[int64]bool{}},
		Clock:   core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce: %v", err)
	}
	if client.listReviewsCalls != 1 {
		t.Fatalf("expected 1 on-demand ListPRReviews call, got %d", client.listReviewsCalls)
	}
	events := sink.Events()
	if len(events) != 2 || events[1].Type != ingress.EventPullRequestReviewSubmitted || events[1].CommentBody != "/factory review" {
		t.Fatalf("expected review event with /factory review, got %+v", events)
	}
}

func TestPoller_Stream3_ActivePRs_ChecksStatusesReviewsMergeableAndBackoff(t *testing.T) {
	clk := newMutableClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	repo := forge.RepoID{Owner: "org", Name: "app"}
	completedAt := clk.Now()
	tracker := &stubTracker{
		activePRs: []ingress.TrackedPR{
			{Repo: repo, Number: 30, HeadSHA: "sha-30", MergeableState: "unknown", ChecksCompleted: true, Active: true},
		},
	}
	client := &fakePollerClient{
		prsByNum: map[int64]forge.PullRequest{
			30: {Number: 30, HeadSHA: "sha-30", BaseRef: "main", MergeableState: "clean", UpdatedAt: clk.Now()},
		},
		checksBySHA: map[string][]forge.CheckRun{
			"sha-30": {{ID: 1, Name: "ci/test", HeadSHA: "sha-30", Status: "completed", Conclusion: "success", CompletedAt: &completedAt}},
		},
		statusesBySHA: map[string][]forge.CommitStatus{
			"sha-30": {{ID: 2, Context: "lint", State: "success", UpdatedAt: clk.Now()}},
		},
		reviewsByNum: map[int64][]forge.Review{
			30: {{ID: 3, PRNumber: 30, State: "APPROVED", CommitID: "sha-30", SubmittedAt: clk.Now()}},
		},
	}
	sink := ingress.NewMemoryEventSink()
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:              []forge.RepoID{repo},
		Client:             client,
		Sink:               sink,
		Tracker:            tracker,
		Clock:              clk,
		CompletedPRBackoff: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce 1: %v", err)
	}
	if len(sink.Events()) != 4 {
		t.Fatalf("expected 4 Stream 3 events, got %d", len(sink.Events()))
	}

	// Within backoff: Stream 3 should not re-poll PR #30
	clk.Advance(20 * time.Second)
	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce 2: %v", err)
	}
	if client.listChecksCalls != 1 {
		t.Fatalf("expected backoff to skip Stream 3, got listChecksCalls=%d", client.listChecksCalls)
	}

	// Past backoff: Stream 3 polls again
	clk.Advance(50 * time.Second)
	if _, err := poller.PollRepoOnce(context.Background(), repo); err != nil {
		t.Fatalf("PollRepoOnce 3: %v", err)
	}
	if client.listChecksCalls != 2 {
		t.Fatalf("expected Stream 3 to resume after backoff, got listChecksCalls=%d", client.listChecksCalls)
	}
}

func TestPoller_AdaptiveIntervalsAndHeaders(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	tracker := &stubTracker{}
	client := &fakePollerClient{}
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:   []forge.RepoID{repo},
		Client:  client,
		Sink:    ingress.NewMemoryEventSink(),
		Tracker: tracker,
		Clock:   core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	d, err := poller.PollRepoOnce(context.Background(), repo)
	if err != nil || d != 45*time.Second {
		t.Fatalf("expected 45s idle interval, got %v (err=%v)", d, err)
	}

	tracker.blockedTasks = true
	d, err = poller.PollRepoOnce(context.Background(), repo)
	if err != nil || d != 10*time.Second {
		t.Fatalf("expected 10s active interval, got %v (err=%v)", d, err)
	}

	client.issuesResp.PollInterval = 90
	d, err = poller.PollRepoOnce(context.Background(), repo)
	if err != nil || d != 90*time.Second {
		t.Fatalf("expected 90s X-Poll-Interval, got %v (err=%v)", d, err)
	}

	client.issuesErr = retryAfterErr{d: 120 * time.Second}
	d, err = poller.PollRepoOnce(context.Background(), repo)
	if err == nil || d != 120*time.Second {
		t.Fatalf("expected 120s Retry-After interval, got %v (err=%v)", d, err)
	}
}

func TestPoller_RunGoroutineCancellation(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := forge.RepoID{Owner: "org", Name: "app"}
	client := &fakePollerClient{
		issuesResp: forge.ConditionalResponse[forge.Issue]{
			Items: []forge.Issue{{Number: 1, State: "open", CreatedAt: now, UpdatedAt: now}},
		},
	}
	sink := ingress.NewMemoryEventSink()
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos:            []forge.RepoID{repo},
		Client:           client,
		Sink:             sink,
		IdlePollInterval: 5 * time.Millisecond,
		Clock:            core.FixedClock{Time: now},
		JitterFn:         func(d time.Duration) time.Duration { return d },
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = poller.Run(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if len(sink.Events()) == 0 {
		t.Fatal("expected at least 1 event emitted during Run")
	}
}

type perRepoTracker struct{ blockedByRepo map[string]bool }

func (t *perRepoTracker) IsTrackedPR(context.Context, forge.RepoID, int64) (bool, error) {
	return false, nil
}
func (t *perRepoTracker) HasBlockedTasks(_ context.Context, r forge.RepoID) (bool, error) {
	return t.blockedByRepo[r.String()], nil
}
func (t *perRepoTracker) ListActivePRs(context.Context, forge.RepoID) ([]ingress.TrackedPR, error) {
	return nil, nil
}

func TestPoller_PerRepoActiveAndIdleIntervals(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fast, slow, def := forge.RepoID{Owner: "org-a", Name: "fast"}, forge.RepoID{Owner: "org-b", Name: "slow"}, forge.RepoID{Owner: "org-c", Name: "default"}
	tracker, client := &perRepoTracker{blockedByRepo: map[string]bool{fast.String(): true}}, &fakePollerClient{}
	poller, err := ingress.NewPoller(ingress.PollerConfig{
		Repos: []forge.RepoID{fast, slow, def},
		RepoIntervals: map[forge.RepoID]ingress.RepoPollIntervals{
			fast: {Active: 5 * time.Second, Idle: 20 * time.Second}, slow: {Active: 18 * time.Second, Idle: 90 * time.Second},
		},
		ActivePollInterval: 10 * time.Second, IdlePollInterval: 45 * time.Second,
		Client: client, Sink: ingress.NewMemoryEventSink(), Tracker: tracker, Clock: core.FixedClock{Time: now},
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	assertDur := func(repo forge.RepoID, want time.Duration, wantErr bool) {
		t.Helper()
		if d, err := poller.PollRepoOnce(context.Background(), repo); (err != nil) != wantErr || d != want {
			t.Fatalf("PollRepoOnce(%s) = %v (err=%v), want %v (wantErr=%v)", repo, d, err, want, wantErr)
		}
	}
	assertDur(fast, 5*time.Second, false)
	assertDur(slow, 90*time.Second, false)
	assertDur(def, 45*time.Second, false)
	tracker.blockedByRepo[fast.String()], tracker.blockedByRepo[slow.String()] = false, true
	assertDur(fast, 20*time.Second, false)
	assertDur(slow, 18*time.Second, false)
	client.issuesErr = errors.New("temporary 503")
	assertDur(slow, 90*time.Second, true)
	client.issuesErr = retryAfterErr{d: 150 * time.Second}
	assertDur(slow, 150*time.Second, true)
}
