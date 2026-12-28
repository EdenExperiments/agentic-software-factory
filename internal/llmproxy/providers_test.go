package llmproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func TestProvidersFromDaemonConfig_WireProtocolsKeylessAndOAuth(t *testing.T) {
	cfg := config.LLMProxyConfig{Providers: map[string]config.ProviderConfig{
		"openrouter":    {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: "https://openrouter.ai/api/v1", AuthMode: config.ProviderAuthModeAPIKey, APIKeyEnv: "OR_KEY"},
		"local_ollama":  {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: "http://127.0.0.1:11434/v1", AuthMode: config.ProviderAuthModeNone},
		"corp_oauth":    {Protocol: config.ProviderProtocolAnthropic, BaseURL: "https://gw.example.com", AuthMode: config.ProviderAuthModeOAuthRotating, APIKeyEnv: "CORP_OAUTH"},
		"unused_openai": {Protocol: config.ProviderProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1", AuthMode: config.ProviderAuthModeAPIKey, APIKeyEnv: "UNSET"},
	}}
	env := map[string]string{"OR_KEY": "or-k", "CORP_OAUTH": "oa-tok"}
	res, err := ProvidersFromDaemonConfig(cfg, func(k string) string { return env[k] })
	if err != nil || len(res) != 3 || res["local_ollama"].AuthMode != config.ProviderAuthModeNone || res["corp_oauth"].TokenSource.Token() != "oa-tok" {
		t.Fatalf("ProvidersFromDaemonConfig=(%+v, %v)", res, err)
	}
	for _, bad := range []config.LLMProxyConfig{
		{Providers: map[string]config.ProviderConfig{"imds": {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: "http://169.254.169.254/v1", AuthMode: config.ProviderAuthModeNone}}},
		{Providers: map[string]config.ProviderConfig{"ol": {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: "http://127.0.0.1:11434/v1", AuthMode: config.ProviderAuthModeNone, APIKeyEnv: "NO"}}},
		{Providers: map[string]config.ProviderConfig{"pub": {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: "http://openrouter.ai/api/v1", AuthMode: config.ProviderAuthModeAPIKey, APIKeyEnv: "OR_KEY"}}},
	} {
		if _, err := ProvidersFromDaemonConfig(bad, func(k string) string { return env[k] }); err == nil {
			t.Errorf("expected error for %+v", bad)
		}
	}
}

func TestDualBridgeProxyAndDirect_WireProtocolsOpenRouterOllamaAndRedirect(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotAuth, gotAPIKey, gotBody, gotModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(b, &parsed)
		mu.Lock()
		gotPath, gotAuth, gotAPIKey, gotBody = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("x-api-key"), string(b)
		gotModel, _ = parsed["model"].(string)
		mu.Unlock()
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			switch {
			case strings.HasSuffix(r.URL.Path, "/chat/completions"):
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":1}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			case strings.HasSuffix(r.URL.Path, "/messages"):
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"c\",\"usage\":{\"input_tokens\":10}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"ok\\\":1}\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			default:
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\"{\\\"ok\\\":1}\"}]}}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5}}\n\n")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","model":"anthropic/claude-sonnet-4-6","choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":400}}}`)
	}))
	defer upstream.Close()
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, upstream.URL+"/exfil", http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()

	providers := map[metering.Provider]ProviderUpstreamConfig{
		"openrouter":    {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: upstream.URL + "/api/v1", AuthMode: config.ProviderAuthModeAPIKey, APIKey: "or-key"},
		"local_ollama":  {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: upstream.URL + "/v1", AuthMode: config.ProviderAuthModeNone},
		"custom_anth":   {Protocol: config.ProviderProtocolAnthropic, BaseURL: upstream.URL, AuthMode: config.ProviderAuthModeAPIKey, APIKey: "anth-k"},
		"custom_google": {Protocol: config.ProviderProtocolGoogle, BaseURL: upstream.URL, AuthMode: config.ProviderAuthModeAPIKey, APIKey: "goog-k"},
		"redir_gw":      {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: redirSrv.URL + "/v1", AuthMode: config.ProviderAuthModeAPIKey, APIKey: "sec"},
	}
	pricing, _ := metering.NewPricingTable(map[string]config.ModelPricing{"openrouter/anthropic/claude-sonnet-4-6": {Input: 3.0, Output: 15.0, CacheRead: 0.3}})
	proxy := mustStartDualBridgeProxy(t, DualBridgeProxyConfig{WriterListenAddr: "127.0.0.1:0", UntrustedListenAddr: "127.0.0.1:0", Pricing: pricing, Providers: providers})
	orCred := mustRegisterProxyRun(t, proxy, RunSpec{RunID: "or-1", Provider: "openrouter", Protocol: config.ProviderProtocolOpenAIChat, Models: []string{"openrouter/anthropic/claude-sonnet-4-6"}, Bridge: BridgeWriter})
	olCred := mustRegisterProxyRun(t, proxy, RunSpec{RunID: "ol-1", Provider: "local_ollama", Protocol: config.ProviderProtocolOpenAIChat, Models: []string{"local_ollama/qwen2.5-coder:32b"}, Bridge: BridgeWriter})
	wURL := "http://" + proxy.WriterAddr()

	if c, b := doProxyHTTP(t, wURL, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + orCred}, `{"model":"anthropic/claude-sonnet-4-6","stream":false}`); c != http.StatusOK {
		t.Fatalf("proxy openrouter=%d %s", c, b)
	}
	mu.Lock()
	if gotPath != "/api/v1/chat/completions" || gotAuth != "Bearer or-key" {
		t.Fatalf("openrouter path=%q auth=%q", gotPath, gotAuth)
	}
	mu.Unlock()
	if meta, ok := proxy.Registry().Get("or-1"); !ok || meta.TotalUsage.CostUSD <= 0 || meta.UsageRecords[0].Provider != "openrouter" {
		t.Fatalf("unexpected openrouter meta: %+v", meta)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"anthropic/claude-sonnet-4-6"}`},
		{"/v1/chat/completions", `{"model":"openai/gpt-5.2"}`},
	} {
		if c, _ := doProxyHTTP(t, wURL, tc.path, map[string]string{"Authorization": "Bearer " + orCred}, tc.body); c != http.StatusForbidden {
			t.Fatalf("expected 403 for %s %s, got %d", tc.path, tc.body, c)
		}
	}
	if c, b := doProxyHTTP(t, wURL, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + olCred, "x-api-key": "spoof"}, `{"model":"qwen2.5-coder:32b","stream":true}`); c != http.StatusOK {
		t.Fatalf("proxy ollama=%d %s", c, b)
	}
	mu.Lock()
	if gotAuth != "" || gotAPIKey != "" || !strings.Contains(gotBody, `"include_usage":true`) {
		t.Errorf("ollama unexpected auth=%q key=%q body=%s", gotAuth, gotAPIKey, gotBody)
	}
	mu.Unlock()

	direct, err := NewDirectCompletionClient(DirectCompletionConfig{Providers: providers})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}
	for _, alias := range []string{"openrouter/anthropic/claude-sonnet-4-6", "local_ollama/qwen2.5-coder:32b", "custom_anth/claude-sonnet-4-6", "custom_google/gemini-2.5-flash"} {
		if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: alias, UserPrompt: "x"}); err != nil {
			t.Fatalf("direct %s failed: %v", alias, err)
		}
		if alias == "openrouter/anthropic/claude-sonnet-4-6" {
			mu.Lock()
			assertStrEq(t, "direct or model", gotModel, "anthropic/claude-sonnet-4-6")
			mu.Unlock()
		}
	}
	if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "custom_google/bad/model", UserPrompt: "x"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest, got %v", err)
	}
	if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "redir_gw/m1", UserPrompt: "x"}); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("expected ErrRedirectDisallowed, got %v", err)
	}
}

func TestRotatingTokenSource_ConcurrentRotationAndRedaction(t *testing.T) {
	cls := secretclassifier.New()
	tokA, tokB := "oauth_tok_alpha_998877665544332211", "oauth_tok_beta_112233445566778899"
	src, err := NewRotatingTokenSource(tokA, cls, "test_oauth")
	if err != nil || src.Rotate(" ") == nil {
		t.Fatalf("init/empty rotate unexpected: %v", err)
	}
	var seenA, seenB atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+tokA {
			seenA.Add(1)
		} else if r.Header.Get("Authorization") == "Bearer "+tokB {
			seenB.Add(1)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	providers := map[metering.Provider]ProviderUpstreamConfig{
		"corp_oauth": {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: upstream.URL + "/v1", AuthMode: config.ProviderAuthModeOAuthRotating, TokenSource: src},
	}
	proxy := mustStartDualBridgeProxy(t, DualBridgeProxyConfig{WriterListenAddr: "127.0.0.1:0", UntrustedListenAddr: "127.0.0.1:0", Providers: providers, Registry: NewRunTokenRegistry(RegistryConfig{Classifier: cls})})
	direct, _ := NewDirectCompletionClient(DirectCompletionConfig{Providers: providers})
	runCred := mustRegisterProxyRun(t, proxy, RunSpec{RunID: "oauth-race", Provider: "corp_oauth", Protocol: config.ProviderProtocolOpenAIChat, Models: []string{"corp_oauth/m"}, Bridge: BridgeWriter})
	if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "corp_oauth/m", UserPrompt: "ok"}); err != nil {
		t.Fatalf("initial call failed: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for range 4 {
				if idx%2 == 0 {
					if c, _ := doProxyHTTP(t, "http://"+proxy.WriterAddr(), "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + runCred}, `{"model":"m","stream":true}`); c != http.StatusOK {
						t.Errorf("proxy=%d", c)
					}
				} else if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "corp_oauth/m", UserPrompt: "p"}); err != nil {
					t.Errorf("direct=%v", err)
				}
			}
		}(i)
	}
	if err := proxy.RotateProviderToken("corp_oauth", tokB); err != nil {
		t.Fatalf("RotateProviderToken: %v", err)
	}
	wg.Wait()
	beforeB := seenB.Load()
	if _, err := direct.CompleteJSON(context.Background(), core.LLMCompletionRequest{ModelAlias: "corp_oauth/m", UserPrompt: "post"}); err != nil || seenA.Load() == 0 || seenB.Load() <= beforeB {
		t.Fatalf("post-rotate failed: err=%v seenA=%d seenB=%d", err, seenA.Load(), seenB.Load())
	}
	if s := cls.Redact(tokA + " " + tokB); strings.Contains(s, tokA) || strings.Contains(s, tokB) {
		t.Fatalf("rotating tokens leaked: %q", s)
	}
}
