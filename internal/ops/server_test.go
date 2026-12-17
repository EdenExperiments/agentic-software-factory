package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type stubFactoryMetricsReader struct {
	snap core.FactoryMetricsSnapshot
	err  error
}

func (s stubFactoryMetricsReader) ReadFactoryMetrics(_ context.Context) (core.FactoryMetricsSnapshot, error) {
	return s.snap, s.err
}

type stubReviewMetricsReader struct {
	snap core.ReviewMetricsSnapshot
	err  error
}

func (s stubReviewMetricsReader) ReadReviewMetrics(_ context.Context) (core.ReviewMetricsSnapshot, error) {
	return s.snap, s.err
}

type stubOpsStatePort struct {
	state core.DaemonState
	err   error
}

func (s stubOpsStatePort) State(_ context.Context) (core.DaemonState, error) {
	return s.state, s.err
}

func (s stubOpsStatePort) SetState(_ context.Context, _ core.DaemonState, _ string) error {
	return s.err
}

type stubDrainer struct {
	called atomic.Int32
	err    error
}

func (d *stubDrainer) StopAndDrain(_ context.Context) error {
	d.called.Add(1)
	return d.err
}

func TestOpsServerValidationAndTimeouts(t *testing.T) {
	t.Parallel()

	if _, err := ops.NewServer(ops.ServerConfig{}); err == nil {
		t.Fatal("expected error for missing OpsStatePort")
	}

	stateStore, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}

	if _, err := ops.NewServer(ops.ServerConfig{ListenAddr: "0.0.0.0:8080", OpsState: stateStore}); err == nil {
		t.Fatal("expected error for non-loopback listener without bearer credential")
	}
	if _, err := ops.NewServer(ops.ServerConfig{ListenAddr: "127.0.0.1:8080", RequireAuth: true, OpsState: stateStore}); err == nil {
		t.Fatal("expected error when RequireAuth is true without bearer credential")
	}

	srv, err := ops.NewServer(ops.ServerConfig{
		ListenAddr:  "127.0.0.1:8080",
		BearerToken: localDevCred("ops_srv"),
		OpsState:    stateStore,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	httpSrv := srv.NewHTTPServer()
	if httpSrv.ReadHeaderTimeout <= 0 || httpSrv.ReadTimeout <= 0 || httpSrv.WriteTimeout <= 0 || httpSrv.IdleTimeout <= 0 {
		t.Fatalf("expected all HTTP server timeouts configured, got %+v", httpSrv)
	}
}

func TestOpsServerListenAndServeLifecycle(t *testing.T) {
	t.Parallel()

	stateStore, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}
	srv, err := ops.NewServer(ops.ServerConfig{
		ListenAddr: "127.0.0.1:0",
		OpsState:   stateStore,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Serve(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil listener in Serve")
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(ctx)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("ListenAndServe returned unexpected error: %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ListenAndServe shutdown")
	}
}

func TestOpsServerAuthEndpointsMetricsAndAudit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))
	authCred := localDevCred("ops_srv")
	srv, auditStore, drainer, logBuf := setupTestOpsServer(ctx, t, clk, authCred)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	verifyHealthAndAuth(t, client, ts.URL, authCred)
	verifyPauseDrainResumeFlow(ctx, t, client, ts.URL, authCred, auditStore, drainer)
	verifyStatusAndMetrics(t, client, ts.URL, authCred)

	if !strings.Contains(logBuf.String(), `"trace-pause-1"`) || !strings.Contains(logBuf.String(), `"trace-drain-1"`) {
		t.Fatalf("expected trace IDs in slog output: %s", logBuf.String())
	}
}

func setupTestOpsServer(
	ctx context.Context,
	t *testing.T,
	clk *fakeClock,
	authCred string,
) (*ops.Server, *ops.MemoryAuditLogStore, *stubDrainer, *bytes.Buffer) {
	t.Helper()
	stateStore, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{Clock: clk})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}
	budgetStore := seedTestBudgetStore(ctx, t, clk)
	auditStore := ops.NewMemoryAuditLogStore(clk, nil)
	drainer := &stubDrainer{}
	var logBuf bytes.Buffer
	logger, logHandler, err := ops.NewLogger(&logBuf, nil, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	t.Cleanup(func() { _ = logHandler.Close() })

	srv, err := ops.NewServer(ops.ServerConfig{
		ListenAddr:  "127.0.0.1:0",
		BearerToken: authCred,
		OpsState:    stateStore,
		Drainer:     drainer,
		AuditLog:    auditStore,
		FactoryMetrics: stubFactoryMetricsReader{
			snap: core.FactoryMetricsSnapshot{
				ActiveRuns: 2, QueuedTasks: 3, BlockedTasks: 1,
				MergedPRs: 7, ClosedUnmergedPRs: 1, TotalSpendUSD: 14.5,
				FirstPassTier0Rate: 0.92, CacheHitRate: 0.85, CacheWriteRatio: 0.12,
			},
		},
		ReviewMetrics: stubReviewMetricsReader{
			snap: core.ReviewMetricsSnapshot{
				TotalReviews: 9, SendBacks: 2, TotalSpendUSD: 3.25, CacheHitRate: 0.88, AvgRounds: 1.3,
			},
		},
		BudgetMetrics: budgetStore,
		Logger:        logger,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, auditStore, drainer, &logBuf
}

func seedTestBudgetStore(ctx context.Context, t *testing.T, clk *fakeClock) *ops.MemoryBudgetStore {
	t.Helper()
	budgetStore, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{Clock: clk, IDGen: &seqIDGen{prefix: "srvres"}})
	if err != nil {
		t.Fatalf("NewMemoryBudgetStore: %v", err)
	}
	res, err := budgetStore.Reserve(ctx, core.BudgetReserveRequest{
		RunID: "run-srv-1", RepoFullName: "org/repo", TaskKey: "org/repo#1",
		Pool: core.BudgetPoolFactory, AmountUSD: 1.50, GlobalDailyCapUSD: 25.00,
	})
	if err != nil || !res.Allowed {
		t.Fatalf("Reserve: (%+v, %v)", res, err)
	}
	if err := budgetStore.Settle(ctx, core.BudgetSettleRequest{ReservationID: res.ReservationID, ActualUSD: 1.25}); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	resActive, err := budgetStore.Reserve(ctx, core.BudgetReserveRequest{
		RunID: "run-srv-2", RepoFullName: "org/repo", TaskKey: "org/repo#2",
		Pool: core.BudgetPoolReviewExternal, AmountUSD: 2.00, GlobalDailyCapUSD: 25.00,
	})
	if err != nil || !resActive.Allowed {
		t.Fatalf("Reserve active: (%+v, %v)", resActive, err)
	}
	return budgetStore
}

func verifyHealthAndAuth(t *testing.T, client *http.Client, baseURL, authCred string) {
	t.Helper()
	status, hdr, body := mustRequest(t, client, http.MethodGet, baseURL+"/api/health", "", "trace-health-1", nil)
	if status != http.StatusOK || hdr.Get("X-Trace-Id") != "trace-health-1" {
		t.Fatalf("GET /api/health = (%d, trace=%q, %s)", status, hdr.Get("X-Trace-Id"), body)
	}

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/ops/status"},
		{http.MethodPost, "/api/ops/pause"},
		{http.MethodPost, "/api/ops/drain"},
		{http.MethodPost, "/api/ops/resume"},
	}
	for _, ep := range endpoints {
		unauthStatus, _, _ := mustRequest(t, client, ep.method, baseURL+ep.path, "", "", nil)
		if unauthStatus != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", ep.method, ep.path, unauthStatus)
		}
		badStatus, _, _ := mustRequest(t, client, ep.method, baseURL+ep.path, "Bearer wrong_sample_cred", "", nil)
		if badStatus != http.StatusUnauthorized {
			t.Fatalf("%s %s wrong auth = %d, want 401", ep.method, ep.path, badStatus)
		}
	}

	wrongMethodStatus, _, _ := mustRequest(t, client, http.MethodGet, baseURL+"/api/ops/pause", "Bearer "+authCred, "", nil)
	if wrongMethodStatus != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/ops/pause status = %d, want 405", wrongMethodStatus)
	}
}

func verifyPauseDrainResumeFlow(
	ctx context.Context,
	t *testing.T,
	client *http.Client,
	baseURL string,
	authCred string,
	auditStore *ops.MemoryAuditLogStore,
	drainer *stubDrainer,
) {
	t.Helper()
	assertOpsPostContains(t, client, baseURL+"/api/ops/pause", authCred, "trace-pause-1", `{"actor":"alice","reason":"maintenance"}`, `"paused"`)
	assertOpsPostContains(t, client, baseURL+"/api/ops/drain", authCred, "trace-drain-1", "", `"draining"`, `"drained":true`)
	if drainer.called.Load() != 1 {
		t.Fatalf("expected Drainer.StopAndDrain called once, got %d", drainer.called.Load())
	}
	assertOpsPostContains(t, client, baseURL+"/api/ops/resume", authCred, "trace-resume-1", "", `"running"`)

	entries, err := auditStore.ListRecent(ctx, 10)
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if len(entries) != 3 || entries[0].Action != "resume" || entries[1].Action != "drain" || entries[2].Action != "pause" || entries[2].Actor != "alice" {
		t.Fatalf("unexpected audit entries: %+v", entries)
	}
}

func assertOpsPostContains(t *testing.T, client *http.Client, url, authCred, traceID, body string, needles ...string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	status, _, respBody := mustRequest(t, client, http.MethodPost, url, "Bearer "+authCred, traceID, reader)
	if status != http.StatusOK {
		t.Fatalf("POST %s = (%d, %s)", url, status, respBody)
	}
	for _, needle := range needles {
		if !strings.Contains(respBody, needle) {
			t.Fatalf("POST %s missing %q in %s", url, needle, respBody)
		}
	}
}

func verifyStatusAndMetrics(t *testing.T, client *http.Client, baseURL, authCred string) {
	t.Helper()
	verifyOpsStatusPayload(t, client, baseURL, authCred)
	verifyOpsPrometheusMetrics(t, client, baseURL)
}

func verifyOpsStatusPayload(t *testing.T, client *http.Client, baseURL, authCred string) {
	t.Helper()
	statusCode, _, statusBody := mustRequest(t, client, http.MethodGet, baseURL+"/api/ops/status", "Bearer "+authCred, "trace-status-1", nil)
	if statusCode != http.StatusOK {
		t.Fatalf("GET /api/ops/status = (%d, %s)", statusCode, statusBody)
	}
	var statusPayload ops.StatusResponse
	if err := json.Unmarshal([]byte(statusBody), &statusPayload); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if statusPayload.State != core.DaemonStateRunning ||
		statusPayload.Factory == nil || statusPayload.Factory.ActiveRuns != 2 ||
		statusPayload.Review == nil || statusPayload.Review.TotalReviews != 9 ||
		statusPayload.Budget == nil || statusPayload.Budget.ActiveReservations != 1 {
		t.Fatalf("unexpected status payload: %+v", statusPayload)
	}
}

func verifyOpsPrometheusMetrics(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	metricsCode, metricsHdr, metricsBody := mustRequest(t, client, http.MethodGet, baseURL+"/metrics", "", "", nil)
	if metricsCode != http.StatusOK {
		t.Fatalf("GET /metrics = (%d, %s)", metricsCode, metricsBody)
	}
	if ct := metricsHdr.Get("Content-Type"); !strings.Contains(ct, "text/plain; version=0.0.4") {
		t.Fatalf("metrics Content-Type = %q", ct)
	}
	requiredMetrics := []string{
		`# TYPE factory_ops_daemon_state gauge`,
		`factory_ops_daemon_state{state="running"} 1`,
		`factory_active_runs 2`,
		`factory_merged_prs_total 7`,
		`factory_review_total 9`,
		`factory_review_send_backs_total 2`,
		`factory_budget_active_reservations 1`,
		`factory_budget_reserved_usd 2`,
		`factory_budget_daily_spend_usd{pool="factory"} 1.25`,
		`factory_budget_ledger_entries_total{status="settled"} 1`,
	}
	for _, needle := range requiredMetrics {
		if !strings.Contains(metricsBody, needle) {
			t.Fatalf("metrics missing %q\nbody:\n%s", needle, metricsBody)
		}
	}
}

func TestOpsServerErrorPaths(t *testing.T) {
	t.Parallel()

	stateStore, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}
	srv, err := ops.NewServer(ops.ServerConfig{
		OpsState:       stateStore,
		Drainer:        &stubDrainer{err: context.DeadlineExceeded},
		FactoryMetrics: stubFactoryMetricsReader{err: errors.New("metrics boom")},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	badJSONCode, _, _ := mustRequest(t, client, http.MethodPost, ts.URL+"/api/ops/pause", "", "", strings.NewReader("{bad"))
	if badJSONCode != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d, want 400", badJSONCode)
	}

	drainErrCode, _, drainErrBody := mustRequest(t, client, http.MethodPost, ts.URL+"/api/ops/drain", "", "", nil)
	if drainErrCode != http.StatusGatewayTimeout || !strings.Contains(drainErrBody, `"drained":false`) {
		t.Fatalf("drain timeout response = (%d, %s)", drainErrCode, drainErrBody)
	}

	metricsErrCode, _, _ := mustRequest(t, client, http.MethodGet, ts.URL+"/metrics", "", "", nil)
	if metricsErrCode != http.StatusInternalServerError {
		t.Fatalf("metrics error status = %d, want 500", metricsErrCode)
	}

	// Verify 503 health and 500 status when OpsStatePort fails.
	brokenSrv, err := ops.NewServer(ops.ServerConfig{OpsState: stubOpsStatePort{err: errors.New("db down")}})
	if err != nil {
		t.Fatalf("NewServer(broken): %v", err)
	}
	brokenTS := httptest.NewServer(brokenSrv.Handler())
	defer brokenTS.Close()

	healthCode, _, _ := mustRequest(t, brokenTS.Client(), http.MethodGet, brokenTS.URL+"/api/health", "", "", nil)
	if healthCode != http.StatusServiceUnavailable {
		t.Fatalf("broken health status = %d, want 503", healthCode)
	}
	statusCode, _, _ := mustRequest(t, brokenTS.Client(), http.MethodGet, brokenTS.URL+"/api/ops/status", "", "", nil)
	if statusCode != http.StatusInternalServerError {
		t.Fatalf("broken ops status = %d, want 500", statusCode)
	}
}

func mustRequest(
	t *testing.T,
	client *http.Client,
	method string,
	targetURL string,
	authHeader string,
	traceID string,
	body io.Reader,
) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, targetURL, body)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, targetURL, err)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if traceID != "" {
		req.Header.Set("X-Trace-Id", traceID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, targetURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll(%s %s): %v", method, targetURL, err)
	}
	return resp.StatusCode, resp.Header.Clone(), string(raw)
}
