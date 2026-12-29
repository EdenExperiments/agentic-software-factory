package llmproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type proxyCanary struct{ name, secret, frag string }
type failingRT struct{ err error }

func (f failingRT) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func assertNoProxyLeak(t *testing.T, label, out string, canaries []proxyCanary) {
	t.Helper()
	for _, c := range canaries {
		if strings.Contains(out, c.secret) || strings.Contains(out, c.frag) {
			t.Fatalf("%s leaked %s canary: %q", label, c.name, out)
		}
	}
}

func TestDualBridgeProxyAndDirectClient_ErrorCanaryLeakage(t *testing.T) {
	t.Parallel()

	anthropicKey := "sk-ant-api03-" + strings.Repeat("P4m9", 12)
	openAIKey := "sk-proj-" + strings.Repeat("W6k4", 10)
	oauthTok := "oauth_sub_" + strings.Repeat("Q7w3", 10)
	rotatedTok := "oauth_rot_" + strings.Repeat("Y9t2", 10)
	ghPat := "ghp_" + strings.Repeat("X2n6", 9)
	dsnPass := "PrxC4n" + strings.Repeat("H8j1", 4)
	dsnFull := "postgres://ops_role:" + dsnPass + "@db.internal:5432/factory"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Upstream-Debug", "key="+anthropicKey+" oauth="+oauthTok)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad ` + anthropicKey + ` ` + openAIKey + ` ` + oauthTok + ` ` + rotatedTok + ` ` + dsnFull + `"}`))
	}))
	defer upstream.Close()

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {Protocol: config.ProviderProtocolAnthropic, BaseURL: upstream.URL, AuthMode: config.ProviderAuthModeAPIKey, APIKey: anthropicKey},
			metering.ProviderOpenAI:    {Protocol: config.ProviderProtocolOpenAIResponses, BaseURL: upstream.URL, AuthMode: config.ProviderAuthModeOAuthRotating, APIKey: oauthTok},
		},
	})
	if err != nil {
		t.Fatalf("NewDualBridgeProxy: %v", err)
	}
	if err := proxy.RotateProviderToken(metering.ProviderOpenAI, rotatedTok); err != nil {
		t.Fatalf("RotateProviderToken: %v", err)
	}
	runCred, err := proxy.Registry().Register(RunSpec{RunID: "run-pc-1", Provider: metering.ProviderAnthropic, Bridge: BridgeWriter, Models: []string{"anthropic/claude-sonnet-4-6"}})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	canaries := []proxyCanary{
		{"anthropic", anthropicKey, "P4m9P4m9"}, {"openai", openAIKey, "W6k4W6k4"},
		{"oauth", oauthTok, "Q7w3Q7w3"}, {"rotated", rotatedTok, "Y9t2Y9t2"},
		{"gh_pat", ghPat, "X2n6X2n6"}, {"dsn", dsnPass, "H8j1H8j1"}, {"run_cred", runCred, runCred[len(runCred)-12:]},
	}

	callProxy := func(path, body string, wantCode int, label string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://10.200.28.1:18080"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+runCred)
		rec := httptest.NewRecorder()
		proxy.WriterHandler().ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s: status=%d want %d", label, rec.Code, wantCode)
		}
		assertNoProxyLeak(t, label+" body", rec.Body.String(), canaries)
		assertNoProxyLeak(t, label+" hdr", rec.Header().Get("X-Upstream-Debug"), canaries)
	}
	callProxy("/v1/messages", `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`, http.StatusUnauthorized, "upstream 401")
	callProxy("/v1/messages", `{"model":"`+ghPat+`","messages":[{"role":"user","content":"hi"}]}`, http.StatusForbidden, "disallowed model")
	callProxy("/v1/secret/"+ghPat, `{}`, http.StatusForbidden, "disallowed path")

	// ReverseProxy 502 transport error redaction.
	proxyFail, _ := NewDualBridgeProxy(DualBridgeProxyConfig{
		Providers:         map[metering.Provider]ProviderUpstreamConfig{metering.ProviderAnthropic: {Protocol: config.ProviderProtocolAnthropic, BaseURL: "https://api.anthropic.com", AuthMode: config.ProviderAuthModeAPIKey, APIKey: anthropicKey}},
		UpstreamTransport: failingRT{err: errors.New("dial key=" + anthropicKey + " dsn=" + dsnFull)},
	})
	failCred, _ := proxyFail.Registry().Register(RunSpec{RunID: "run-pf-1", Provider: metering.ProviderAnthropic, Bridge: BridgeWriter, Models: []string{"anthropic/claude-sonnet-4-6"}})
	req502 := httptest.NewRequest(http.MethodPost, "http://10.200.28.1:18080/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6"}`))
	req502.Header.Set("Authorization", "Bearer "+failCred)
	rec502 := httptest.NewRecorder()
	proxyFail.WriterHandler().ServeHTTP(rec502, req502)
	if rec502.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec502.Code)
	}
	assertNoProxyLeak(t, "502 transport", rec502.Body.String(), canaries)

	// DirectCompletionClient HTTP 401 + rotated OAuth + transport error redaction.
	direct, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderOpenAI: {Protocol: config.ProviderProtocolOpenAIResponses, BaseURL: upstream.URL, AuthMode: config.ProviderAuthModeOAuthRotating, APIKey: oauthTok},
		},
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}
	_ = direct.RotateProviderToken(metering.ProviderOpenAI, rotatedTok)
	_, err = direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "openai/gpt-5.2", UserPrompt: "json"})
	var httpErr *DirectHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected DirectHTTPError 401, got %v", err)
	}
	assertNoProxyLeak(t, "DirectHTTPError", err.Error()+" "+httpErr.Body, canaries)

	directFail, _ := NewDirectCompletionClient(DirectCompletionConfig{
		Providers:  map[metering.Provider]ProviderUpstreamConfig{metering.ProviderOpenAI: {Protocol: config.ProviderProtocolOpenAIResponses, BaseURL: "https://api.openai.com", AuthMode: config.ProviderAuthModeAPIKey, APIKey: openAIKey}},
		HTTPClient: &http.Client{Transport: failingRT{err: errors.New("tls key=" + openAIKey + " dsn=" + dsnFull)}},
	})
	if _, err := directFail.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "openai/gpt-5.2", UserPrompt: "json"}); err == nil {
		t.Fatal("expected transport error")
	} else {
		assertNoProxyLeak(t, "DirectCompletionClient transport", err.Error(), canaries)
	}
}
