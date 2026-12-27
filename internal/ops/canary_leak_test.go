package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type opsCanary struct {
	name     string
	secret   string
	fragment string
	wantRule string
}

type opsCanarySet struct {
	ghPat     opsCanary
	anthropic opsCanary
	openAI    opsCanary
	dsnPass   opsCanary
	dsnFull   string
	pem       opsCanary
	ephemeral opsCanary
	all       []opsCanary
}

func buildOpsCanarySet(c *secretclassifier.Classifier) opsCanarySet {
	ghPat := "ghp_" + strings.Repeat("M4nP", 9)
	anthropic := "sk-ant-api03-" + strings.Repeat("vW2x", 12)
	openAI := "sk-proj-" + strings.Repeat("yZ6a", 10)
	dsnPass := "OpsC4n" + strings.Repeat("Q8rT", 4)
	dsnFull := "postgres://" + "ops_role:" + dsnPass + "@127.0.0.1:5432/factory"
	pemBody := strings.Repeat("MIIEvAIBADANBgkqhkiG9w0BAQEFAASCBKYwggSi\n", 4)
	pemBlock := strings.Join([]string{
		"-----BEGIN ", "PRIVATE KEY-----\n",
		pemBody,
		"-----END ", "PRIVATE KEY-----",
	}, "")
	ephem := "ops_ephem_" + strings.Repeat("H5jK", 10)
	c.RegisterLiteral("ops_canary_lit", ephem)

	set := opsCanarySet{
		ghPat:     opsCanary{name: "github_pat", secret: ghPat, fragment: "M4nPM4nP", wantRule: "github_pat"},
		anthropic: opsCanary{name: "anthropic", secret: anthropic, fragment: "vW2xvW2x", wantRule: "anthropic_api_key"},
		openAI:    opsCanary{name: "openai", secret: openAI, fragment: "yZ6ayZ6a", wantRule: "openai_api_key"},
		dsnPass:   opsCanary{name: "dsn_password", secret: dsnPass, fragment: "Q8rTQ8rT", wantRule: "postgres_dsn_password"},
		dsnFull:   dsnFull,
		pem:       opsCanary{name: "pem", secret: pemBlock, fragment: "MIIEvAIBADAN", wantRule: "private_key_pem"},
		ephemeral: opsCanary{name: "ephemeral", secret: ephem, fragment: "H5jKH5jK", wantRule: "registered_literal"},
	}
	set.all = []opsCanary{set.ghPat, set.anthropic, set.openAI, set.dsnPass, set.pem, set.ephemeral}
	return set
}

func assertZeroCanaryLeakage(t *testing.T, label, output string, canaries []opsCanary) {
	t.Helper()
	for _, c := range canaries {
		if strings.Contains(output, c.secret) || strings.Contains(output, c.fragment) {
			t.Fatalf("%s leaked raw %s canary bytes", label, c.name)
		}
	}
}

func assertValidJSONLogLines(t *testing.T, raw string, minLines int) {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		t.Fatalf("expected at least %d JSON log lines, got empty output", minLines)
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < minLines {
		t.Fatalf("got %d JSON log lines, want at least %d", len(lines), minLines)
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("log line %d is not valid JSON (%v): %s", i, err, line)
		}
	}
}

func TestLoggerCanaryRedactionAcrossMessagesAttrsAndGroups(t *testing.T) {
	t.Parallel()

	classifier := secretclassifier.New()
	canaries := buildOpsCanarySet(classifier)

	var logBuf bytes.Buffer
	logger, handler, err := ops.NewLogger(&logBuf, classifier, &slog.HandlerOptions{Level: slog.LevelDebug})
	if err != nil {
		t.Fatalf("ops.NewLogger: %v", err)
	}
	defer func() { _ = handler.Close() }()

	const benignSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	ctx := ops.WithTraceID(context.Background(), "tr-canary-logger-1")

	logger.ErrorContext(ctx, "upstream failure with "+canaries.ghPat.secret+" and "+canaries.anthropic.secret,
		"openai", canaries.openAI.secret,
		"err", errors.New("dial "+canaries.dsnFull+" failed"),
		"commit", benignSHA,
	)
	logger.With("ephemeral_bound", canaries.ephemeral.secret).
		WithGroup("tls").
		WarnContext(ctx, "certificate dump",
			"key_material", canaries.pem.secret,
			"commit", benignSHA,
		)

	if err := handler.Flush(); err != nil {
		t.Fatalf("handler.Flush: %v", err)
	}

	raw := logBuf.String()
	assertValidJSONLogLines(t, raw, 2)
	assertZeroCanaryLeakage(t, "slog JSON output", raw, canaries.all)

	for _, c := range canaries.all {
		marker := "[REDACTED:" + c.wantRule + "]"
		if !strings.Contains(raw, marker) {
			t.Fatalf("expected redaction marker %q in slog JSON output", marker)
		}
	}
	if !strings.Contains(raw, benignSHA) {
		t.Fatalf("expected benign git SHA %q to survive log redaction", benignSHA)
	}
}

func doCanaryHTTPRequest(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertResponseNoCanaryLeak(t *testing.T, label string, rec *httptest.ResponseRecorder, wantStatus int, canaries []opsCanary) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("%s: status = %d, want %d (body=%q)", label, rec.Code, wantStatus, rec.Body.String())
	}
	assertZeroCanaryLeakage(t, label+" response body", rec.Body.String(), canaries)
	var hdrBuf strings.Builder
	for k, vals := range rec.Header() {
		hdrBuf.WriteString(k)
		hdrBuf.WriteByte(':')
		hdrBuf.WriteString(strings.Join(vals, ","))
		hdrBuf.WriteByte('\n')
	}
	assertZeroCanaryLeakage(t, label+" response headers", hdrBuf.String(), canaries)
}

func TestOpsServerHTTPHeadersQueryAndBodyCanaryLeakage(t *testing.T) {
	t.Parallel()

	classifier := secretclassifier.New()
	canaries := buildOpsCanarySet(classifier)

	stateStore, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonStateRunning})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore: %v", err)
	}
	auditStore := ops.NewMemoryAuditLogStore(nil, classifier)

	var logBuf bytes.Buffer
	logger, handler, err := ops.NewLogger(&logBuf, classifier, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		t.Fatalf("ops.NewLogger: %v", err)
	}
	defer func() { _ = handler.Close() }()

	srv, err := ops.NewServer(ops.ServerConfig{
		ListenAddr: "127.0.0.1:8080",
		OpsState:   stateStore,
		AuditLog:   auditStore,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("ops.NewServer: %v", err)
	}

	h := srv.Handler()
	token := srv.MutationToken()

	// 1. Spoofed Host carrying canary -> 403
	hostReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ops/status", nil)
	hostReq.Host = canaries.ghPat.secret + ".evil.example.com"
	assertResponseNoCanaryLeak(t, "spoofed host", doCanaryHTTPRequest(h, hostReq), http.StatusForbidden, canaries.all)

	// 2. Cross-site Origin + canary Bearer -> 403
	origReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/pause", nil)
	origReq.Host = "127.0.0.1:8080"
	origReq.Header.Set("Origin", "https://evil.example.com")
	origReq.Header.Set("Authorization", "Bearer "+canaries.anthropic.secret)
	assertResponseNoCanaryLeak(t, "cross-site origin", doCanaryHTTPRequest(h, origReq), http.StatusForbidden, canaries.all)

	// 3. Wrong Bearer + canary query parameters -> 401
	q := url.Values{
		"token": {canaries.ghPat.secret},
		"dsn":   {canaries.dsnFull},
	}
	unauthReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/pause?"+q.Encode(), nil)
	unauthReq.Host = "127.0.0.1:8080"
	unauthReq.Header.Set("Authorization", "Bearer "+canaries.openAI.secret)
	assertResponseNoCanaryLeak(t, "unauthorized query+header", doCanaryHTTPRequest(h, unauthReq), http.StatusUnauthorized, canaries.all)

	// 4. Malformed JSON body carrying canaries -> 400
	badBody := strings.NewReader(`{"actor":"` + canaries.ghPat.secret + `","dsn":"` + canaries.dsnFull)
	badJSONReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/pause", badBody)
	badJSONReq.Host = "127.0.0.1:8080"
	badJSONReq.Header.Set("Authorization", "Bearer "+token)
	assertResponseNoCanaryLeak(t, "malformed json body", doCanaryHTTPRequest(h, badJSONReq), http.StatusBadRequest, canaries.all)

	// 5. Valid authenticated pause with canaries in actor/reason -> 200; verify body, logs, and audit store redact!
	pausePayload, err := json.Marshal(map[string]string{
		"actor":  "op-" + canaries.ghPat.secret,
		"reason": "rotating " + canaries.anthropic.secret + " " + canaries.dsnFull,
	})
	if err != nil {
		t.Fatalf("marshal pause payload: %v", err)
	}
	pauseReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/pause", bytes.NewReader(pausePayload))
	pauseReq.Host = "127.0.0.1:8080"
	pauseReq.Header.Set("Authorization", "Bearer "+token)
	assertResponseNoCanaryLeak(t, "authenticated pause with canary actor", doCanaryHTTPRequest(h, pauseReq), http.StatusOK, canaries.all)

	if err := handler.Flush(); err != nil {
		t.Fatalf("handler.Flush: %v", err)
	}
	assertValidJSONLogLines(t, logBuf.String(), 1)
	assertZeroCanaryLeakage(t, "ops server slog output", logBuf.String(), canaries.all)
	if !strings.Contains(logBuf.String(), "[REDACTED:github_pat]") {
		t.Fatalf("expected actor canary to be redacted in slog output: %s", logBuf.String())
	}

	entries, err := auditStore.ListRecent(context.Background(), 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("auditStore.ListRecent: entries=%d err=%v", len(entries), err)
	}
	assertZeroCanaryLeakage(t, "audit entry actor", entries[0].Actor, canaries.all)
}

type canaryFailingOpsState struct {
	stateErr    error
	setStateErr error
}

func (f canaryFailingOpsState) State(_ context.Context) (core.DaemonState, error) {
	if f.stateErr != nil {
		return "", f.stateErr
	}
	return core.DaemonStateRunning, nil
}

func (f canaryFailingOpsState) SetState(_ context.Context, _ core.DaemonState, _ string) error {
	return f.setStateErr
}

type canaryFailingMetrics struct {
	err error
}

func (f canaryFailingMetrics) ReadFactoryMetrics(_ context.Context) (core.FactoryMetricsSnapshot, error) {
	return core.FactoryMetricsSnapshot{}, f.err
}

type canaryFailingDrainer struct {
	err error
}

func (f canaryFailingDrainer) StopAndDrain(_ context.Context) error {
	return f.err
}

func TestOpsServerBackendErrorCanaryLeakage(t *testing.T) {
	t.Parallel()

	classifier := secretclassifier.New()
	canaries := buildOpsCanarySet(classifier)

	var logBuf bytes.Buffer
	logger, handler, err := ops.NewLogger(&logBuf, classifier, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		t.Fatalf("ops.NewLogger: %v", err)
	}
	defer func() { _ = handler.Close() }()

	// Server A: failing OpsState on reads & writes.
	srvStateFail, err := ops.NewServer(ops.ServerConfig{
		ListenAddr: "127.0.0.1:8080",
		OpsState: canaryFailingOpsState{
			stateErr:    errors.New("pg dial " + canaries.dsnFull + " pat=" + canaries.ghPat.secret),
			setStateErr: errors.New("write failed key=" + canaries.anthropic.secret),
		},
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("ops.NewServer(stateFail): %v", err)
	}
	exerciseStateFailEndpoints(t, srvStateFail, canaries.all)

	// Server B: healthy OpsState, failing FactoryMetrics + Drainer.
	srvMetricsDrainFail, err := ops.NewServer(ops.ServerConfig{
		ListenAddr:     "127.0.0.1:8080",
		OpsState:       canaryFailingOpsState{},
		FactoryMetrics: canaryFailingMetrics{err: errors.New("metrics upstream=" + canaries.openAI.secret + " " + canaries.ephemeral.secret)},
		Drainer:        canaryFailingDrainer{err: errors.New("drain key:\n" + canaries.pem.secret)},
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("ops.NewServer(metricsDrainFail): %v", err)
	}
	exerciseMetricsAndDrainFailEndpoints(t, srvMetricsDrainFail, canaries.all)

	if err := handler.Flush(); err != nil {
		t.Fatalf("handler.Flush: %v", err)
	}
	rawLogs := logBuf.String()
	assertValidJSONLogLines(t, rawLogs, 6)
	assertZeroCanaryLeakage(t, "backend error slog output", rawLogs, canaries.all)

	for _, c := range canaries.all {
		marker := "[REDACTED:" + c.wantRule + "]"
		if !strings.Contains(rawLogs, marker) {
			t.Fatalf("expected marker %q in backend error slog output", marker)
		}
	}
}

func exerciseStateFailEndpoints(t *testing.T, srv *ops.Server, canaries []opsCanary) {
	t.Helper()
	h := srv.Handler()

	healthReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/health", nil)
	healthReq.Host = "127.0.0.1:8080"
	assertResponseNoCanaryLeak(t, "health state error", doCanaryHTTPRequest(h, healthReq), http.StatusServiceUnavailable, canaries)

	statusReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ops/status", nil)
	statusReq.Host = "127.0.0.1:8080"
	assertResponseNoCanaryLeak(t, "status state error", doCanaryHTTPRequest(h, statusReq), http.StatusInternalServerError, canaries)

	metricsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/metrics", nil)
	metricsReq.Host = "127.0.0.1:8080"
	assertResponseNoCanaryLeak(t, "metrics state error", doCanaryHTTPRequest(h, metricsReq), http.StatusInternalServerError, canaries)

	pauseReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/pause", nil)
	pauseReq.Host = "127.0.0.1:8080"
	pauseReq.Header.Set("Authorization", "Bearer "+srv.MutationToken())
	assertResponseNoCanaryLeak(t, "pause setState error", doCanaryHTTPRequest(h, pauseReq), http.StatusInternalServerError, canaries)
}

func exerciseMetricsAndDrainFailEndpoints(t *testing.T, srv *ops.Server, canaries []opsCanary) {
	t.Helper()
	h := srv.Handler()

	statusReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ops/status", nil)
	statusReq.Host = "127.0.0.1:8080"
	assertResponseNoCanaryLeak(t, "status metrics error", doCanaryHTTPRequest(h, statusReq), http.StatusInternalServerError, canaries)

	metricsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/metrics", nil)
	metricsReq.Host = "127.0.0.1:8080"
	assertResponseNoCanaryLeak(t, "metrics reader error", doCanaryHTTPRequest(h, metricsReq), http.StatusInternalServerError, canaries)

	drainReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/ops/drain", nil)
	drainReq.Host = "127.0.0.1:8080"
	drainReq.Header.Set("Authorization", "Bearer "+srv.MutationToken())
	assertResponseNoCanaryLeak(t, "drain error", doCanaryHTTPRequest(h, drainReq), http.StatusInternalServerError, canaries)
}
