package llmproxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func TestResolveProxyTransport_SecurityGuards(t *testing.T) {
	if wl, ul, wu, uu, err := ResolveProxyTransport(config.LLMProxyConfig{}); err != nil || wl != DefaultWriterListenAddr || ul != DefaultUntrustedListenAddr || wu != "http://"+DefaultWriterListenAddr || uu != "http://"+DefaultUntrustedListenAddr {
		t.Fatalf("native default got (%q,%q,%q,%q,%v)", wl, ul, wu, uu, err)
	}
	if wl, ul, wu, uu, err := ResolveProxyTransport(config.LLMProxyConfig{TransportMode: config.LLMProxyTransportContainerizedHostGateway}); err != nil || wl != DefaultHostGatewayWriterListenAddr || ul != DefaultHostGatewayUntrustedListenAddr || wu != "http://host.docker.internal:18080" || uu != "http://host.docker.internal:18082" {
		t.Fatalf("host_gateway default got (%q,%q,%q,%q,%v)", wl, ul, wu, uu, err)
	}
	if _, _, wu, uu, err := ResolveProxyTransport(config.LLMProxyConfig{TransportMode: config.LLMProxyTransportContainerizedHostGateway, HostGatewayHost: "factoryd", WriterListenAddr: "10.200.28.2:18080", UntrustedListenAddr: "10.200.29.2:18082"}); err != nil || wu != "http://factoryd:18080" || uu != "http://factoryd:18082" {
		t.Fatalf("custom host_gateway got (%q,%q,%v)", wu, uu, err)
	}
	for _, cfg := range []config.LLMProxyConfig{
		{TransportMode: "host_net"},
		{TransportMode: config.LLMProxyTransportContainerizedHostGateway, WriterListenAddr: "0.0.0.0:18080", UntrustedListenAddr: "127.0.0.1:18082"},
		{TransportMode: config.LLMProxyTransportContainerizedHostGateway, WriterListenAddr: "127.0.0.1:18080", UntrustedListenAddr: "[::]:18082"},
		{TransportMode: config.LLMProxyTransportContainerizedHostGateway, WriterListenAddr: "8.8.8.8:18080", UntrustedListenAddr: "127.0.0.1:18082"},
		{TransportMode: config.LLMProxyTransportContainerizedHostGateway, WriterListenAddr: "127.0.0.1:18080", UntrustedListenAddr: "127.0.0.1:18080"},
		{TransportMode: config.LLMProxyTransportContainerizedHostGateway, HostGatewayHost: "evil.example.com"},
	} {
		if _, _, _, _, err := ResolveProxyTransport(cfg); err == nil {
			t.Errorf("expected error for %+v", cfg)
		}
	}
}

func TestDualBridgeProxy_HostGatewayAndModelStubEndToEnd(t *testing.T) {
	stub := httptest.NewServer(NewModelStubHandler())
	defer stub.Close()
	for _, tc := range [][4]string{
		{http.MethodGet, "/healthz", "", `"service":"modelstub"`},
		{http.MethodPost, "/v1/chat/completions", `{"model":"smoke-fast"}`, `"chat.completion"`},
		{http.MethodPost, "/v1/chat/completions", `{"model":"smoke-fast","stream":true}`, `[DONE]`},
		{http.MethodPost, "/v1/responses", `{"model":"smoke-fast"}`, `"response"`},
		{http.MethodPost, "/v1/responses", `{"model":"smoke-fast","stream":true}`, `response.completed`},
		{http.MethodPost, "/v1/messages", `{"model":"smoke-fast"}`, `"end_turn"`},
		{http.MethodPost, "/v1/messages", `{"model":"smoke-fast","stream":true}`, `message_stop`},
		{http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", `{}`, `usageMetadata`},
		{http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent", `{}`, `data: `},
	} {
		req, _ := http.NewRequestWithContext(context.Background(), tc[0], stub.URL+tc[1], strings.NewReader(tc[2]))
		resp, err := stub.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc[0], tc[1], err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), tc[3]) {
			t.Fatalf("%s %s: status=%d body=%s", tc[0], tc[1], resp.StatusCode, raw)
		}
	}

	proxy, err := NewDualBridgeProxy(DualBridgeProxyConfig{
		TransportMode: config.LLMProxyTransportContainerizedHostGateway, HostGatewayHost: "host.docker.internal",
		WriterListenAddr: "127.0.0.1:0", UntrustedListenAddr: "127.0.0.1:0",
		Providers: map[metering.Provider]ProviderUpstreamConfig{"smoke": {Protocol: config.ProviderProtocolOpenAIChat, BaseURL: stub.URL, AuthMode: config.ProviderAuthModeNone}},
	})
	if err != nil || proxy.Start(context.Background()) != nil {
		t.Fatalf("proxy start err=%v", err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()
	if !strings.HasPrefix(proxy.WriterSandboxURL(), "http://host.docker.internal:") || proxy.WriterSandboxURL() == proxy.UntrustedSandboxURL() {
		t.Fatalf("unexpected sandbox URLs: %q vs %q", proxy.WriterSandboxURL(), proxy.UntrustedSandboxURL())
	}
	doProxy := func(auth string) (int, string) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+proxy.WriterAddr()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"smoke-fast"}`))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(raw)
	}
	if code, _ := doProxy(""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", code)
	}
	tok, err := proxy.Registry().Register(RunSpec{RunID: "smoke-run-1", Bridge: BridgeWriter, Provider: "smoke", Protocol: config.ProviderProtocolOpenAIChat, Models: []string{"smoke/smoke-fast"}})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if code, body := doProxy(tok); code != http.StatusOK || !strings.Contains(body, `"chat.completion"`) {
		t.Fatalf("authenticated proxy status=%d body=%s", code, body)
	}
}
