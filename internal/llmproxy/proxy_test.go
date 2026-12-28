package llmproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func assertStrEq(t *testing.T, label, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %q, want %q", label, got, want)
	}
}

func assertUsageCounts(t *testing.T, got, want core.LLMUsage) {
	t.Helper()
	gotIn, wantIn := got.InputTokens, want.InputTokens
	gotOut, wantOut := got.OutputTokens, want.OutputTokens
	gotRead, wantRead := got.CacheReadTokens, want.CacheReadTokens
	gotWrite, wantWrite := got.CacheWriteTokens, want.CacheWriteTokens
	if gotIn != wantIn || gotOut != wantOut || gotRead != wantRead || gotWrite != wantWrite {
		t.Fatalf("usage mismatch: got %+v, want %+v", got, want)
	}
}

type fakeBudgetPort struct {
	mu           sync.Mutex
	canReserve   bool
	canErr       error
	lastCanReq   core.BudgetReserveRequest
	canCalls     int
	settled      []core.BudgetSettleRequest
	settleErr    error
	renewCalls   int
	settleCtxErr error
}

func (f *fakeBudgetPort) CanReserve(_ context.Context, req core.BudgetReserveRequest) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canCalls++
	f.lastCanReq = req
	if f.canErr != nil {
		return false, f.canErr
	}
	return f.canReserve, nil
}

func (f *fakeBudgetPort) Reserve(_ context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	return core.BudgetReserveResult{ReservationID: "res-" + req.RunID, Allowed: true}, nil
}

func (f *fakeBudgetPort) Settle(ctx context.Context, req core.BudgetSettleRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settleCtxErr = ctx.Err()
	if f.settleErr != nil {
		return f.settleErr
	}
	f.settled = append(f.settled, req)
	return nil
}

func (f *fakeBudgetPort) Release(_ context.Context, _ string, _ int64) error {
	return nil
}

func (f *fakeBudgetPort) Renew(_ context.Context, _ string, _ int64, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewCalls++
	return nil
}

func (f *fakeBudgetPort) snapshotSettled() ([]core.BudgetSettleRequest, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]core.BudgetSettleRequest, len(f.settled))
	copy(out, f.settled)
	return out, f.canCalls, f.settleCtxErr
}

func testPricingTable(t *testing.T) *metering.PricingTable {
	t.Helper()
	tbl, err := metering.NewPricingTable(map[string]config.ModelPricing{
		"anthropic/claude-opus-4-6": {
			Input:      15.00,
			Output:     75.00,
			CacheRead:  1.50,
			CacheWrite: 18.75,
		},
		"anthropic/claude-sonnet-4-6": {
			Input:      3.00,
			Output:     15.00,
			CacheRead:  0.30,
			CacheWrite: 3.75,
		},
		"anthropic/claude-haiku-4-5": {
			Input:      0.80,
			Output:     4.00,
			CacheRead:  0.08,
			CacheWrite: 1.00,
		},
		"openai/gpt-5.2": {
			Input:     2.50,
			Output:    10.00,
			CacheRead: 0.625,
		},
		"google/gemini-2.5-flash": {
			Input:     0.15,
			Output:    0.60,
			CacheRead: 0.0375,
		},
	})
	if err != nil {
		t.Fatalf("NewPricingTable: %v", err)
	}
	return tbl
}

func assertNearUSD(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("USD mismatch: got %.12f, want %.12f", got, want)
	}
}

func decodeErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode json error %q: %v", string(body), err)
	}
	return env.Error.Code
}

func doProxyHTTP(t *testing.T, baseURL, path string, headers map[string]string, body string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bodyReader)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp.StatusCode, respBody
}

func TestProvidersFromDaemonConfigSingleProvider(t *testing.T) {
	cfg := config.LLMProxyConfig{
		Providers: map[string]config.ProviderConfig{
			"anthropic": {BaseURL: "https://api.anthropic.com", APIKeyEnv: "ENV_A"},
			"openai":    {BaseURL: "https://api.openai.com/v1", APIKeyEnv: "ENV_B"},
			"google":    {BaseURL: "https://generativelanguage.googleapis.com", APIKeyEnv: "ENV_C"},
		},
	}
	envMap := map[string]string{
		"ENV_A": "dummy_anthropic_env_val",
	}
	resolved, err := ProvidersFromDaemonConfig(cfg, func(k string) string { return envMap[k] })
	if err != nil {
		t.Fatalf("ProvidersFromDaemonConfig: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("expected only anthropic resolved, got %+v", resolved)
	}
	assertStrEq(t, "anthropic upstream cred", resolved[metering.ProviderAnthropic].APIKey, "dummy_anthropic_env_val")

	if _, err := ProvidersFromDaemonConfig(cfg, nil); err == nil {
		t.Fatal("expected error for nil getenv")
	}
	badCfg := config.LLMProxyConfig{
		Providers: map[string]config.ProviderConfig{
			"bedrock": {BaseURL: "https://example.com", APIKeyEnv: "K"},
		},
	}
	if _, err := ProvidersFromDaemonConfig(badCfg, func(string) string { return "x" }); !errors.Is(err, metering.ErrUnsupportedProvider) {
		t.Fatalf("expected ErrUnsupportedProvider, got %v", err)
	}
}

func TestDualBridgeProxyStartShutdownAndBridgeIsolation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	defer upstream.Close()

	proxy := mustStartDualBridgeProxy(t, DualBridgeProxyConfig{
		WriterListenAddr:    "127.0.0.1:0",
		UntrustedListenAddr: "127.0.0.1:0",
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
	})

	if proxy.writerSrv.ReadHeaderTimeout <= 0 || proxy.writerSrv.IdleTimeout <= 0 ||
		proxy.untrustedSrv.ReadHeaderTimeout <= 0 || proxy.untrustedSrv.IdleTimeout <= 0 {
		t.Fatal("expected explicit HTTP server timeouts on both bridge servers")
	}

	writerCred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "run-writer-iso", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"}, Bridge: BridgeWriter,
	})
	untrustedCred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "run-untrusted-iso", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"}, Bridge: BridgeUntrusted,
	})

	writerURL := "http://" + proxy.WriterAddr()
	untrustedURL := "http://" + proxy.UntrustedAddr()
	payload := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`

	assertBridgeCredIsolation(t, "writer", writerURL, untrustedURL, writerCred, payload)
	assertBridgeCredIsolation(t, "untrusted", untrustedURL, writerURL, untrustedCred, payload)
}

func mustStartDualBridgeProxy(t *testing.T, cfg DualBridgeProxyConfig) *DualBridgeProxy {
	t.Helper()
	proxy, err := NewDualBridgeProxy(cfg)
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		if err := proxy.Shutdown(shutCtx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return proxy
}

func mustRegisterProxyRun(t *testing.T, proxy *DualBridgeProxy, spec RunSpec) string {
	t.Helper()
	cred, err := proxy.Registry().Register(spec)
	if err != nil {
		t.Fatalf("Register %s: %v", spec.RunID, err)
	}
	return cred
}

func assertBridgeCredIsolation(t *testing.T, label, allowedURL, blockedURL, cred, payload string) {
	t.Helper()
	code, _ := doProxyHTTP(t, allowedURL, "/v1/messages", map[string]string{"x-api-key": cred}, payload)
	if code != http.StatusOK {
		t.Fatalf("%s cred on %s bridge status = %d, want 200", label, label, code)
	}
	code, body := doProxyHTTP(t, blockedURL, "/v1/messages", map[string]string{"x-api-key": cred}, payload)
	if code != http.StatusUnauthorized || decodeErrorCode(t, body) != "invalid_token" {
		t.Fatalf("%s cred on opposite bridge = (%d, %s), want 401 invalid_token", label, code, string(body))
	}
}

func sendRawHTTPTarget(t *testing.T, addr, target, authVal string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("DialContext %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	body := `{"model":"claude-sonnet-4-6"}`
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		target, addr, authVal, len(body), body)
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read resp body: %v", err)
	}
	return resp.StatusCode, respBytes
}

func TestDualBridgeProxyPathNormalizationBypassesAndDisallowedEndpoints(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		WriterListenAddr:    "127.0.0.1:0",
		UntrustedListenAddr: "127.0.0.1:0",
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
			metering.ProviderOpenAI:    {BaseURL: upstream.URL, APIKey: "dummy_openai_upstream"},
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	if err := proxy.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	cred, err := proxy.Registry().Register(RunSpec{
		RunID:    "run-path-test",
		Provider: metering.ProviderAnthropic,
		Models:   []string{"anthropic/claude-sonnet-4-6"},
		Bridge:   BridgeWriter,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	wireAttacks := []string{
		"//v1/messages",
		"/v1//messages",
		"/v1/../v1/messages",
		"/v1/%2e%2e/v1/messages",
		"/v1/%2E%2E/v1/messages",
		"/v1/./messages",
		"/v1/chat%2fcompletions",
		"/v1/files",
		"/v1/batches",
		"/v1/models",
		"/v1/chat/completions", // cross-provider for anthropic run
	}
	for _, target := range wireAttacks {
		t.Run("wire_"+target, func(t *testing.T) {
			code, body := sendRawHTTPTarget(t, proxy.WriterAddr(), target, cred)
			if code != http.StatusForbidden {
				t.Fatalf("target %q returned status %d (%s), want 403", target, code, string(body))
			}
			if got := decodeErrorCode(t, body); got != "endpoint_not_allowed" {
				t.Fatalf("target %q error code = %q, want endpoint_not_allowed", target, got)
			}
		})
	}

	// Also verify backslash and %5c directly against Handler (Go's net/http parser rejects raw backslash at HTTP line level or handler).
	for _, target := range []string{`http://proxy.local/v1\messages`, "http://proxy.local/v1/%5c../v1/messages"} {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{"model":"claude-sonnet-4-6"}`))
		req.Header.Set("x-api-key", cred)
		rec := httptest.NewRecorder()
		proxy.WriterHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("handler target %q status = %d, want 403", target, rec.Code)
		}
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on rejected paths, got %d", upstreamHits.Load())
	}
}

func TestDualBridgeProxyDisallowedModel403(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred, err := proxy.Registry().Register(RunSpec{
		RunID:    "run-intake-model-cap",
		Provider: metering.ProviderAnthropic,
		Models:   []string{"anthropic/claude-haiku-4-5"},
		Bridge:   BridgeWriter,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	code, body := doProxyHTTP(t, srv.URL, "/v1/messages",
		map[string]string{"x-api-key": cred},
		`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"escalate"}]}`)
	if code != http.StatusForbidden || decodeErrorCode(t, body) != "model_not_allowed" {
		t.Fatalf("disallowed model response = (%d, %s), want 403 model_not_allowed", code, string(body))
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits, got %d", upstreamHits.Load())
	}
}

func TestDualBridgeProxySingleProviderCredentialInjection(t *testing.T) {
	type capturedHeaders struct {
		path      string
		query     string
		authHdr   string
		xAnthHdr  string
		xGoogHdr  string
		azureHdr  string
		cookieHdr string
	}

	var mu sync.Mutex
	var captured capturedHeaders
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = capturedHeaders{
			path:      r.URL.Path,
			query:     r.URL.RawQuery,
			authHdr:   r.Header.Get("Authorization"),
			xAnthHdr:  r.Header.Get("X-Api-Key"),
			xGoogHdr:  r.Header.Get("X-Goog-Api-Key"),
			azureHdr:  r.Header.Get("Api-Key"),
			cookieHdr: r.Header.Get("Cookie"),
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
		case strings.Contains(r.URL.Path, "chat/completions"):
			_, _ = io.WriteString(w, `{"model":"gpt-5.2","choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
		default:
			_, _ = io.WriteString(w, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2},"modelVersion":"gemini-2.5-flash"}`)
		}
	}))
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
			metering.ProviderOpenAI:    {BaseURL: upstream.URL + "/v1", APIKey: "dummy_openai_upstream"},
			metering.ProviderGoogle:    {BaseURL: upstream.URL, APIKey: "dummy_google_upstream"},
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	anthCred, _ := proxy.Registry().Register(RunSpec{
		RunID: "inj-anth", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"}, Bridge: BridgeWriter,
	})
	oaiCred, _ := proxy.Registry().Register(RunSpec{
		RunID: "inj-oai", Provider: metering.ProviderOpenAI, Models: []string{"openai/gpt-5.2"}, Bridge: BridgeWriter,
	})
	googCred, _ := proxy.Registry().Register(RunSpec{
		RunID: "inj-goog", Provider: metering.ProviderGoogle, Models: []string{"google/gemini-2.5-flash"}, Bridge: BridgeWriter,
	})

	// 1) Anthropic: strips client Authorization/x-goog-api-key/x-api-key/Cookie, injects ONLY x-api-key.
	code, _ := doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{
		"Authorization":  "Bearer " + anthCred,
		"x-api-key":      "sample_spoof_key",
		"x-goog-api-key": "sample_spoof_goog",
		"api-key":        "sample_spoof_azure",
		"Cookie":         "session=evil",
	}, `{"model":"claude-sonnet-4-6"}`)
	if code != http.StatusOK {
		t.Fatalf("anthropic status = %d, want 200", code)
	}
	mu.Lock()
	got := captured
	mu.Unlock()
	assertStrEq(t, "anthropic x-api-key", got.xAnthHdr, "dummy_anth")
	assertStrEq(t, "anthropic Authorization stripped", got.authHdr, "")
	assertStrEq(t, "anthropic x-goog-api-key stripped", got.xGoogHdr, "")
	assertStrEq(t, "anthropic api-key stripped", got.azureHdr, "")
	assertStrEq(t, "anthropic Cookie stripped", got.cookieHdr, "")

	// 2) OpenAI with /v1 BaseURL suffix: strips client headers, preserves single /v1/chat/completions path, injects ONLY Bearer.
	code, _ = doProxyHTTP(t, srv.URL, "/v1/chat/completions", map[string]string{
		"x-api-key":      oaiCred,
		"Authorization":  "Bearer sample_spoof_oai",
		"x-goog-api-key": "sample_spoof_goog",
	}, `{"model":"gpt-5.2"}`)
	if code != http.StatusOK {
		t.Fatalf("openai status = %d, want 200", code)
	}
	mu.Lock()
	got = captured
	mu.Unlock()
	assertStrEq(t, "openai path", got.path, "/v1/chat/completions")
	assertStrEq(t, "openai Authorization", got.authHdr, "Bearer dummy_openai_upstream")
	assertStrEq(t, "openai x-api-key stripped", got.xAnthHdr, "")
	assertStrEq(t, "openai x-goog-api-key stripped", got.xGoogHdr, "")

	// 3) Google with ?key= auth + ?alt=sse: strips ?key= while keeping ?alt=sse, injects ONLY x-goog-api-key.
	code, _ = doProxyHTTP(t, srv.URL, "/v1beta/models/gemini-2.5-flash:generateContent?alt=sse&key="+googCred, map[string]string{
		"Authorization": "Bearer sample_spoof",
		"x-api-key":     "sample_spoof_anth",
	}, `{"contents":[]}`)
	if code != http.StatusOK {
		t.Fatalf("google status = %d, want 200", code)
	}
	mu.Lock()
	got = captured
	mu.Unlock()
	assertStrEq(t, "google x-goog-api-key", got.xGoogHdr, "dummy_google_upstream")
	assertStrEq(t, "google query", got.query, "alt=sse")
	assertStrEq(t, "google Authorization stripped", got.authHdr, "")
	assertStrEq(t, "google x-api-key stripped", got.xAnthHdr, "")
}

func TestDualBridgeProxyRealTimeSSEFlushAndUnwrap(t *testing.T) {
	assertTeeResponseWriterFlush(t)

	// End-to-end streaming flush verification: upstream holds chunk 2 until client receives chunk 1.
	chunk1Sent := make(chan struct{})
	releaseChunk2 := make(chan struct{})
	upstream := newDelayedSSEUpstream(chunk1Sent, releaseChunk2)
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "sse-flush-run", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"}, Bridge: BridgeWriter,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","stream":true}`))
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("x-api-key", cred)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	<-chunk1Sent
	reader := bufio.NewReader(resp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line1, "message_start") {
		t.Fatalf("expected immediate chunk 1 line with message_start, got (%q, %v)", line1, err)
	}
	close(releaseChunk2)
	rest, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(rest), "message_delta") {
		t.Fatalf("expected chunk 2 message_delta, got (%q, %v)", string(rest), err)
	}
}

func assertTeeResponseWriterFlush(t *testing.T) {
	t.Helper()
	rec := httptest.NewRecorder()
	tee := &teeResponseWriter{dst: rec, provider: metering.ProviderOpenAI}
	if tee.Unwrap() != rec {
		t.Fatal("teeResponseWriter.Unwrap did not return underlying ResponseWriter")
	}
	if err := http.NewResponseController(tee).Flush(); err != nil {
		t.Fatalf("ResponseController.Flush: %v", err)
	}
	if !rec.Flushed {
		t.Fatal("expected Flushed=true on underlying recorder")
	}
}

func newDelayedSSEUpstream(chunk1Sent, releaseChunk2 chan struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(chunk1Sent)

		<-releaseChunk2
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
}

func TestDualBridgeProxyUsageAccountingAndSettleAllProviders(t *testing.T) {
	var mu sync.Mutex
	var openAIReqBodies []string

	upstream := newAccountingTestUpstream(&mu, &openAIReqBodies)
	defer upstream.Close()

	budget := &fakeBudgetPort{canReserve: true}
	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
			metering.ProviderOpenAI:    {BaseURL: upstream.URL, APIKey: "dummy_openai_upstream"},
			metering.ProviderGoogle:    {BaseURL: upstream.URL, APIKey: "dummy_google_upstream"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	anthCred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "acct-anth", RepoFullName: "org/repo", TaskKey: "org/repo#1", Pool: core.BudgetPoolFactory,
		ReservationID: "res-anth", ClaimEpoch: 2, Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-opus-4-6"}, Bridge: BridgeWriter,
	})
	oaiCred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "acct-oai", RepoFullName: "org/repo", TaskKey: "org/repo#2", Pool: core.BudgetPoolFactory,
		ReservationID: "res-oai", ClaimEpoch: 3, Provider: metering.ProviderOpenAI, Models: []string{"openai/gpt-5.2"}, Bridge: BridgeWriter,
	})
	googCred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID: "acct-goog", RepoFullName: "org/repo", TaskKey: "org/repo#3", Pool: core.BudgetPoolFactory,
		ReservationID: "res-goog", ClaimEpoch: 4, Provider: metering.ProviderGoogle, Models: []string{"google/gemini-2.5-flash"}, Bridge: BridgeWriter,
	})

	assertAnthropicProviderAccounting(t, proxy, srv.URL, anthCred)
	assertOpenAIProviderAccounting(t, proxy, srv.URL, oaiCred, &mu, &openAIReqBodies)
	assertGoogleAndSettlementAccounting(t, proxy, srv.URL, googCred, budget)
}

func newAccountingTestUpstream(mu *sync.Mutex, openAIReqBodies *[]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/messages":
			writeAccountingAnthropicResponse(w, string(body))
		case "/v1/chat/completions":
			mu.Lock()
			*openAIReqBodies = append(*openAIReqBodies, string(body))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"model":"gpt-5.2","choices":[{"delta":{"content":"Hi"},"finish_reason":"stop"}]}`,
				"",
				`data: {"model":"gpt-5.2","choices":[],"usage":{"prompt_tokens":1000000,"completion_tokens":500000,"prompt_tokens_details":{"cached_tokens":800000},"completion_tokens_details":{"reasoning_tokens":100000}}}`,
				"",
				`data: [DONE]`,
				"",
				"",
			}, "\n"))
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: response.output_text.delta",
				`data: {"type":"response.output_text.delta","delta":"Partial"}`,
				"",
				"event: response.incomplete",
				`data: {"type":"response.incomplete","response":{"model":"gpt-5.2","status":"incomplete","usage":{"input_tokens":500000,"input_tokens_details":{"cached_tokens":100000},"output_tokens":100000}}}`,
				"",
				"",
			}, "\n"))
		case "/v1beta/models/gemini-2.5-flash:streamGenerateContent":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"candidates":[{"content":{"parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000000,"candidatesTokenCount":200000,"cachedContentTokenCount":400000,"thoughtsTokenCount":300000},"modelVersion":"gemini-2.5-flash"}`,
				"",
				"",
			}, "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func writeAccountingAnthropicResponse(w http.ResponseWriter, reqBody string) {
	if strings.Contains(reqBody, `"stream":true`) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"model":"claude-opus-4-6","usage":{"input_tokens":100000,"cache_read_input_tokens":200000,"cache_creation_input_tokens":100000,"output_tokens":1}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Done"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20000}}`,
			"",
			"",
		}, "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"model":"claude-opus-4-6","stop_reason":"end_turn","usage":{"input_tokens":100000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":10000}}`)
}

func assertAnthropicProviderAccounting(t *testing.T, proxy *DualBridgeProxy, srvURL, anthCred string) {
	t.Helper()
	code, _ := doProxyHTTP(t, srvURL, "/v1/messages", map[string]string{"x-api-key": anthCred}, `{"model":"claude-opus-4-6"}`)
	if code != http.StatusOK {
		t.Fatalf("anthropic json status = %d", code)
	}
	code, _ = doProxyHTTP(t, srvURL, "/v1/messages", map[string]string{"x-api-key": anthCred}, `{"model":"claude-opus-4-6","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("anthropic sse status = %d", code)
	}
	anthMeta, _ := proxy.Registry().Get("acct-anth")
	// Call 1: 100k*15/1M ($1.50) + 10k*75/1M ($0.75) = $2.25
	// Call 2: 100k*15/1M ($1.50) + 20k*75/1M ($1.50) + 200k*1.5/1M ($0.30) + 100k*18.75/1M ($1.875) = $5.175
	assertNearUSD(t, anthMeta.TotalUsage.CostUSD, 2.25+5.175)
}

func assertOpenAIProviderAccounting(t *testing.T, proxy *DualBridgeProxy, srvURL, oaiCred string, mu *sync.Mutex, openAIReqBodies *[]string) {
	t.Helper()
	code, _ := doProxyHTTP(t, srvURL, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + oaiCred}, `{"model":"gpt-5.2","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("openai chat status = %d", code)
	}
	mu.Lock()
	oaiSeen := append([]string(nil), (*openAIReqBodies)...)
	mu.Unlock()
	if len(oaiSeen) != 1 || !strings.Contains(oaiSeen[0], `"include_usage":true`) {
		t.Fatalf("expected stream_options.include_usage=true injected upstream, got %v", oaiSeen)
	}
	code, _ = doProxyHTTP(t, srvURL, "/v1/responses", map[string]string{"Authorization": "Bearer " + oaiCred}, `{"model":"gpt-5.2","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("openai responses status = %d", code)
	}
	oaiMeta, _ := proxy.Registry().Get("acct-oai")
	// Chat: uncached 200k*2.5/1M ($0.50) + 500k*10/1M ($5.00) + 800k*0.625/1M ($0.50) = $6.00
	// Responses: uncached 400k*2.5/1M ($1.00) + 100k*10/1M ($1.00) + 100k*0.625/1M ($0.0625) = $2.0625
	assertNearUSD(t, oaiMeta.TotalUsage.CostUSD, 6.00+2.0625)
}

func assertGoogleAndSettlementAccounting(t *testing.T, proxy *DualBridgeProxy, srvURL, googCred string, budget *fakeBudgetPort) {
	t.Helper()
	code, _ := doProxyHTTP(t, srvURL, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", map[string]string{"x-goog-api-key": googCred}, `{"contents":[]}`)
	if code != http.StatusOK {
		t.Fatalf("google sse status = %d", code)
	}
	googMeta, _ := proxy.Registry().Get("acct-goog")
	// Uncached 600k*0.15/1M ($0.09) + (200k+300k)*0.60/1M ($0.30) + 400k*0.0375/1M ($0.015) = $0.405
	assertNearUSD(t, googMeta.TotalUsage.CostUSD, 0.405)

	settled, canCalls, _ := budget.snapshotSettled()
	if canCalls != 5 || len(settled) != 5 {
		t.Fatalf("expected 5 CanReserve and 5 Settle calls, got can=%d settled=%d", canCalls, len(settled))
	}
	lastSettle := settled[len(settled)-1]
	if lastSettle.ReservationID != "res-goog" || lastSettle.ClaimEpoch != 4 {
		t.Fatalf("unexpected final settle request: %+v", lastSettle)
	}
	assertNearUSD(t, lastSettle.ActualUSD, 0.405)
}

func TestDualBridgeProxyPreflightBudgetExhaustedAndConcurrency(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":100}}`)
	}))
	defer upstream.Close()

	budget := &fakeBudgetPort{canReserve: false}
	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing:             testPricingTable(t),
		Budget:              budget,
		MaxConcurrentPerRun: 1,
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred, _ := proxy.Registry().Register(RunSpec{
		RunID: "preflight-exhausted", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"},
		Bridge: BridgeWriter, MaxCostUSD: 0.001, TaskCapUSD: 5.00,
	})

	// 1. BudgetPort.CanReserve returns false -> 403 budget_exhausted before touching upstream.
	code, body := doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-sonnet-4-6"}`)
	if code != http.StatusForbidden || decodeErrorCode(t, body) != "budget_exhausted" {
		t.Fatalf("got (%d, %s), want 403 budget_exhausted", code, string(body))
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on budget_exhausted, got %d", upstreamHits.Load())
	}

	// 2. Allow CanReserve, hit upstream once (costs $0.0045 > MaxCostUSD 0.001), next call rejected pre-flight locally.
	budget.mu.Lock()
	budget.canReserve = true
	budget.mu.Unlock()
	code, _ = doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-sonnet-4-6"}`)
	if code != http.StatusOK {
		t.Fatalf("first allowed request status = %d, want 200", code)
	}
	code, body = doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-sonnet-4-6"}`)
	if code != http.StatusForbidden || decodeErrorCode(t, body) != "budget_exhausted" {
		t.Fatalf("second request after local MaxCostUSD exhausted = (%d, %s), want 403 budget_exhausted", code, string(body))
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream hit, got %d", upstreamHits.Load())
	}
}

func TestDualBridgeProxyMidStreamBudgetOverrun(t *testing.T) {
	upstreamCancelled := make(chan struct{})
	upstream := newBudgetOverrunUpstream(upstreamCancelled)
	defer upstream.Close()

	var overrunRunID atomic.Value
	budget := &fakeBudgetPort{canReserve: true}
	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
		OnBudgetOverrun: func(runID string) {
			overrunRunID.Store(runID)
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID:         "overrun-run-1",
		ReservationID: "res-overrun-1",
		ClaimEpoch:    5,
		Provider:      metering.ProviderAnthropic,
		Models:        []string{"anthropic/claude-opus-4-6"},
		Bridge:        BridgeWriter,
		MaxTokens:     1003,
	})

	code, body := doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-opus-4-6","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream started)", code)
	}
	assertOverrunStreamAndCancellation(t, string(body), upstreamCancelled)
	assertOverrunRecordedAndSettled(t, proxy, budget, &overrunRunID, srv.URL, cred)
}

func newBudgetOverrunUpstream(upstreamCancelled chan struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-4-6\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"12345678\"}}\n\n")
		if fl != nil {
			fl.Flush()
		}
		// Chunk 2 pushes estimated output over MaxTokens=1004 (1000 input + 2 output fits; +10 bytes => 3+ more tokens -> > 1004).
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"1234567890123456\"}}\n\n")
		if fl != nil {
			fl.Flush()
		}

		select {
		case <-r.Context().Done():
			close(upstreamCancelled)
		case <-time.After(3 * time.Second):
		}
	}))
}

func assertOverrunStreamAndCancellation(t *testing.T, bodyStr string, upstreamCancelled <-chan struct{}) {
	t.Helper()
	if !strings.Contains(bodyStr, "12345678") {
		t.Fatalf("expected first delta in stream, got %q", bodyStr)
	}
	if !strings.Contains(bodyStr, "event: error") || !strings.Contains(bodyStr, "budget_exhausted") {
		t.Fatalf("expected SSE budget_exhausted error event, got %q", bodyStr)
	}
	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected upstream request context to cancel on mid-stream budget overrun")
	}
}

func assertOverrunRecordedAndSettled(t *testing.T, proxy *DualBridgeProxy, budget *fakeBudgetPort, overrunRunID *atomic.Value, srvURL, cred string) {
	t.Helper()
	if gotID, _ := overrunRunID.Load().(string); gotID != "overrun-run-1" {
		t.Fatalf("OnBudgetOverrun got %q, want overrun-run-1", gotID)
	}

	meta, ok := proxy.Registry().Get("overrun-run-1")
	if !ok || !meta.Revoked || len(meta.UsageRecords) != 1 {
		t.Fatalf("expected revoked run with 1 usage record, got ok=%v meta=%+v", ok, meta)
	}
	rec := meta.UsageRecords[0]
	// 8 + 16 = 24 decoded delta bytes -> ceil(24/4) = 6 estimated output tokens.
	if !rec.Aborted || !rec.Estimated {
		t.Fatalf("unexpected aborted overrun flags: %+v", rec)
	}
	assertUsageCounts(t, rec.Usage, core.LLMUsage{InputTokens: 1000, OutputTokens: 6})
	settled, _, settleCtxErr := budget.snapshotSettled()
	if len(settled) != 1 || settleCtxErr != nil {
		t.Fatalf("expected 1 settlement with non-cancelled context, got len=%d ctxErr=%v", len(settled), settleCtxErr)
	}
	// Cost: 1000*15/1M + 6*75/1M = 0.015 + 0.00045 = 0.01545
	assertNearUSD(t, settled[0].ActualUSD, 0.01545)

	// Subsequent request using revoked run credential returns 403 budget_exhausted.
	code, nextBody := doProxyHTTP(t, srvURL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-opus-4-6"}`)
	if code != http.StatusForbidden || decodeErrorCode(t, nextBody) != "budget_exhausted" {
		t.Fatalf("subsequent request after overrun = (%d, %s), want 403 budget_exhausted", code, string(nextBody))
	}
}

func TestDualBridgeProxyMidStreamCancelAbortEstimation(t *testing.T) {
	firstChunkDelivered := make(chan struct{})
	upstreamCancelled := make(chan struct{})

	upstream := newCancelAbortUpstream(firstChunkDelivered, upstreamCancelled)
	defer upstream.Close()

	budget := &fakeBudgetPort{canReserve: true}
	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred := mustRegisterProxyRun(t, proxy, RunSpec{
		RunID:         "cancel-abort-run",
		ReservationID: "res-cancel-1",
		ClaimEpoch:    7,
		Provider:      metering.ProviderAnthropic,
		Models:        []string{"anthropic/claude-sonnet-4-6"},
		Bridge:        BridgeWriter,
	})

	rest := streamSSEUntilMatchAndCancel(t, srv.URL, cred, firstChunkDelivered, func() {
		if n := proxy.CancelRun("cancel-abort-run", "watchdog_abort"); n != 1 {
			t.Fatalf("CancelRun cancelled %d active requests, want 1", n)
		}
	})
	if !strings.Contains(rest, "event: error") || !strings.Contains(rest, "run_cancelled") {
		t.Fatalf("expected SSE error event run_cancelled, got %q", rest)
	}

	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected upstream request cancelled after CancelRun")
	}

	assertCancelAbortSettled(t, proxy, budget)
}

func newCancelAbortUpstream(firstChunkDelivered, upstreamCancelled chan struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":400,\"cache_read_input_tokens\":1000,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello world!!\"}}\n\n") // 13 bytes -> ceil(13/4)=4
		if fl != nil {
			fl.Flush()
		}
		close(firstChunkDelivered)

		<-r.Context().Done()
		close(upstreamCancelled)
	}))
}

func streamSSEUntilMatchAndCancel(t *testing.T, srvURL, cred string, firstChunkDelivered <-chan struct{}, onMatch func()) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srvURL+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","stream":true}`))
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("x-api-key", cred)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	<-firstChunkDelivered
	reader := bufio.NewReader(resp.Body)
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("failed reading initial chunk: %v", readErr)
		}
		if strings.Contains(line, "Hello world!!") {
			break
		}
	}
	onMatch()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("expected clean SSE termination after error event, got ReadAll error: %v", err)
	}
	return string(rest)
}

func assertCancelAbortSettled(t *testing.T, proxy *DualBridgeProxy, budget *fakeBudgetPort) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var meta RunMetadata
	for time.Now().Before(deadline) {
		var ok bool
		meta, ok = proxy.Registry().Get("cancel-abort-run")
		if ok && len(meta.UsageRecords) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(meta.UsageRecords) != 1 {
		t.Fatalf("expected 1 finalized aborted UsageRecord, got %d", len(meta.UsageRecords))
	}
	rec := meta.UsageRecords[0]
	if !rec.Aborted || !rec.Estimated {
		t.Fatalf("expected Aborted=true Estimated=true, got %+v", rec)
	}
	assertUsageCounts(t, rec.Usage, core.LLMUsage{
		InputTokens:      400,
		OutputTokens:     4,
		CacheReadTokens:  1000,
		CacheWriteTokens: 200,
	})

	settled, _, settleCtxErr := budget.snapshotSettled()
	if len(settled) != 1 || settleCtxErr != nil {
		t.Fatalf("expected 1 settlement with active detached context, got len=%d ctxErr=%v", len(settled), settleCtxErr)
	}
	// 400*3/1M ($0.0012) + 4*15/1M ($0.00006) + 1000*0.30/1M ($0.0003) + 200*3.75/1M ($0.00075) = 0.00231
	assertNearUSD(t, settled[0].ActualUSD, 0.00231)
}

func TestDualBridgeProxyPerRunConcurrencyLimit(t *testing.T) {
	inFlightEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-inFlightEntered:
		default:
			close(inFlightEntered)
		}
		<-releaseFirst
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		MaxConcurrentPerRun: 1,
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred, _ := proxy.Registry().Register(RunSpec{
		RunID: "conc-run", Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-sonnet-4-6"}, Bridge: BridgeWriter,
	})

	var firstCode int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstCode, _ = doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-sonnet-4-6"}`)
	}()

	<-inFlightEntered
	secondCode, secondBody := doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-sonnet-4-6"}`)
	close(releaseFirst)
	wg.Wait()

	if firstCode != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", firstCode)
	}
	if secondCode != http.StatusForbidden || decodeErrorCode(t, secondBody) != "concurrency_limit_exceeded" {
		t.Fatalf("second concurrent request = (%d, %s), want 403 concurrency_limit_exceeded", secondCode, string(secondBody))
	}
}

func TestDualBridgeProxyCoalescedSSEAndSplitPartialOverrun(t *testing.T) {
	rec := httptest.NewRecorder()
	ext, err := metering.NewStreamExtractor(metering.ProviderAnthropic, metering.EndpointAnthropicMessages)
	if err != nil {
		t.Fatalf("NewStreamExtractor: %v", err)
	}
	mon := newStreamBudgetMonitor(
		metering.ProviderAnthropic,
		metering.EndpointAnthropicMessages,
		"anthropic/claude-opus-4-6",
		testPricingTable(t),
		0,
		0,
		0,
		1003,
	)
	var overrunCalls int
	tee := &teeResponseWriter{
		dst:       rec,
		provider:  metering.ProviderAnthropic,
		extractor: ext,
		monitor:   mon,
		onOverrun: func(string) { overrunCalls++ },
	}
	tee.Header().Set("Content-Type", "text/event-stream")
	tee.Header().Set("Content-Length", "9999")
	tee.WriteHeader(http.StatusOK)

	if rec.Header().Get("Content-Length") != "" {
		t.Fatalf("expected Content-Length stripped on 2xx SSE response, got %q", rec.Header().Get("Content-Length"))
	}

	// Single Write containing message_start (1000) + delta 1 (8 bytes = 2 tok <= 1003) + delta 2 (16 bytes -> 6 tok > 1003).
	coalesced := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"model":"claude-opus-4-6","usage":{"input_tokens":1000,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"12345678"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"1234567890123456"}}`,
		"",
		"",
	}, "\n")

	if _, writeErr := tee.Write([]byte(coalesced)); !errors.Is(writeErr, errStreamAborted) {
		t.Fatalf("expected errStreamAborted, got %v", writeErr)
	}
	if overrunCalls != 1 {
		t.Fatalf("expected 1 onOverrun call, got %d", overrunCalls)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "12345678") {
		t.Fatalf("expected non-overrunning first delta forwarded, got %q", out)
	}
	if strings.Contains(out, "1234567890123456") {
		t.Fatalf("overrunning second delta must not be forwarded downstream, got %q", out)
	}
	if !strings.Contains(out, "event: error") || !strings.Contains(out, "budget_exhausted") {
		t.Fatalf("expected SSE error event, got %q", out)
	}
	res := ext.Finalize(true)
	assertUsageCounts(t, res.Normalized, core.LLMUsage{InputTokens: 1000, OutputTokens: 6})

	// Also verify split partial event followed by blank-line overrun maintains SSE boundary separation.
	rec2 := httptest.NewRecorder()
	ext2, _ := metering.NewStreamExtractor(metering.ProviderAnthropic, metering.EndpointAnthropicMessages)
	mon2 := newStreamBudgetMonitor(metering.ProviderAnthropic, metering.EndpointAnthropicMessages, "anthropic/claude-opus-4-6", testPricingTable(t), 0, 0, 0, 1001)
	tee2 := &teeResponseWriter{dst: rec2, provider: metering.ProviderAnthropic, extractor: ext2, monitor: mon2}
	tee2.Header().Set("Content-Type", "text/event-stream")
	tee2.WriteHeader(http.StatusOK)

	_, _ = tee2.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-4-6\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n"))
	_, _ = tee2.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"12345678\"}}\n"))
	if _, err := tee2.Write([]byte("\n")); !errors.Is(err, errStreamAborted) {
		t.Fatalf("expected errStreamAborted on split closing newline, got %v", err)
	}
	if !strings.Contains(rec2.Body.String(), "\n\nevent: error\n") {
		t.Fatalf("expected clean blank line separator before error event, got %q", rec2.Body.String())
	}
}

func TestDualBridgeProxyExplicitContentLengthRecordedBeforeClientEOF(t *testing.T) {
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"model":"claude-opus-4-6","usage":{"input_tokens":100000,"output_tokens":1}}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20000}}`,
		"",
		"",
	}, "\n")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(ssePayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ssePayload)
	}))
	defer upstream.Close()

	budget := &fakeBudgetPort{canReserve: true}
	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	cred, _ := proxy.Registry().Register(RunSpec{
		RunID: "cl-sync-run", ReservationID: "res-cl-sync", ClaimEpoch: 1,
		Provider: metering.ProviderAnthropic, Models: []string{"anthropic/claude-opus-4-6"}, Bridge: BridgeWriter,
	})

	for i := range 10 {
		code, _ := doProxyHTTP(t, srv.URL, "/v1/messages", map[string]string{"x-api-key": cred}, `{"model":"claude-opus-4-6","stream":true}`)
		if code != http.StatusOK {
			t.Fatalf("iter %d status = %d", i, code)
		}
		meta, _ := proxy.Registry().Get("cl-sync-run")
		if len(meta.UsageRecords) != i+1 {
			t.Fatalf("iter %d: expected %d UsageRecords immediately upon client EOF, got %d", i, i+1, len(meta.UsageRecords))
		}
	}
	settled, _, _ := budget.snapshotSettled()
	if len(settled) != 10 {
		t.Fatalf("expected 10 settlements immediately upon client EOF, got %d", len(settled))
	}
}

func TestDualBridgeProxyDoesNotFollowUpstreamRedirects(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	for _, statusCode := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		assertProxyDoesNotFollowRedirect(t, statusCode, targetSrv.URL)
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("DualBridgeProxy followed upstream redirect to target %d time(s), want 0", hits)
	}
}

func assertProxyDoesNotFollowRedirect(t *testing.T, statusCode int, targetURL string) {
	t.Helper()
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL+"/exfil", statusCode)
	}))
	defer upstreamSrv.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderOpenAI: {BaseURL: upstreamSrv.URL, APIKey: "dummy_oai_proxy_key"},
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	cred, err := proxy.Registry().Register(RunSpec{
		RunID: fmt.Sprintf("redir-proxy-%d", statusCode), Bridge: BridgeWriter,
		Provider: metering.ProviderOpenAI, Models: []string{"openai/gpt-5.2"},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	srv := httptest.NewServer(proxy.WriterHandler())
	defer srv.Close()

	noRedirectClient := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(
		context.Background(), http.MethodPost, srv.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-5.2","input":"hi"}`),
	)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cred)

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request status=%d: %v", statusCode, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("proxy status = %d, want %d (upstream=%d)", resp.StatusCode, http.StatusBadGateway, statusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Fatalf("expected Location header stripped on rejected 3xx, got %q", loc)
	}
}
