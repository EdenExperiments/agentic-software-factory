package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderEnumsNamesEndpointsAndBaseURLs(t *testing.T) {
	if !ProviderProtocolAnthropic.IsValid() || !ProviderProtocolOpenAIChat.IsValid() || !ProviderProtocolOpenAIResponses.IsValid() || !ProviderProtocolGoogle.IsValid() ||
		!ProviderAuthModeAPIKey.IsValid() || !ProviderAuthModeNone.IsValid() || !ProviderAuthModeOAuthRotating.IsValid() ||
		ProviderProtocol("bedrock").IsValid() || ProviderProtocol("").IsValid() || ProviderAuthMode("basic").IsValid() || ProviderAuthMode("").IsValid() {
		t.Fatal("unexpected enum validity")
	}
	for name, want := range map[string]ProviderProtocol{"anthropic": ProviderProtocolAnthropic, "openai": ProviderProtocolOpenAIResponses, "google": ProviderProtocolGoogle, "openrouter": ProviderProtocolOpenAIChat} {
		if got, ok := InferProviderProtocol(name); !ok || got != want {
			t.Errorf("InferProviderProtocol(%q)=(%q,%v)", name, got, ok)
		}
	}
	if _, ok := InferProviderProtocol("local_ollama"); ok {
		t.Error("local_ollama must require explicit protocol")
	}
	if got, ok := (ProviderConfig{Protocol: " OPENAI_CHAT "}).EffectiveProtocol("c"); !ok || got != ProviderProtocolOpenAIChat {
		t.Errorf("EffectiveProtocol=(%q,%v)", got, ok)
	}
	if _, ok := (ProviderConfig{Protocol: "invalid"}).EffectiveProtocol("anthropic"); ok || (ProviderConfig{}).EffectiveAuthMode() != ProviderAuthModeAPIKey || (ProviderConfig{AuthMode: " NONE "}).EffectiveAuthMode() != ProviderAuthModeNone {
		t.Error("EffectiveProtocol/AuthMode mismatch")
	}
	if !IsValidProviderName("a") || !IsValidProviderName("local_ollama") || !IsValidProviderName("vllm-1") || !IsValidProviderName(strings.Repeat("a", 64)) ||
		IsValidProviderName("") || IsValidProviderName("-bad") || IsValidProviderName("_bad") || IsValidProviderName("Upper") ||
		IsValidProviderName("a/b") || IsValidProviderName("a.b") || IsValidProviderName("a b") || IsValidProviderName(strings.Repeat("a", 65)) ||
		!IsValidEndpointPattern("/v1/messages") || !IsValidEndpointPattern("/v1/chat/completions") || !IsValidEndpointPattern("/v1/responses") ||
		!IsValidEndpointPattern("/v1beta/models/{model}:generateContent") || !IsValidEndpointPattern("/v1beta/models/{model}:streamGenerateContent") ||
		IsValidEndpointPattern("") || IsValidEndpointPattern("/v1/files") || IsValidEndpointPattern("/v1/../v1/messages") {
		t.Error("unexpected provider name or endpoint validation")
	}
	for _, u := range []string{
		"https://api.anthropic.com", "https://openrouter.ai/api/v1", "https://8.8.8.8/v1",
		"http://127.0.0.1:11434/v1", "http://[::1]:11434/v1", "http://localhost:8000/v1",
		"http://sub.localhost:8000/v1", "http://ollama.local:11434/v1", "http://host.docker.internal:11434/v1",
		"http://ollama:11434/v1", "http://10.200.28.5:8000/v1", "http://192.168.1.50:11434/v1",
	} {
		if err := ValidateProviderBaseURL(u); err != nil {
			t.Errorf("valid url %q failed: %v", u, err)
		}
	}
	for _, u := range []string{
		"", "   ", "://bad", "https://", "ftp://example.com/v1", "https://u:p@api.openai.com/v1",
		"https://api.openai.com/v1?k=1", "https://api.openai.com/v1#f", "https://api.openai.com/v1/../x",
		`https://api.openai.com/v1\x`, "https://api.openai.com/v1/%2e%2e/x", "https://api.openai.com/v1/%2f/x",
		"https://api.openai.com/v1/%5c/x", "https://api.openai.com/v1/%00", "https://0.0.0.0/v1",
		"https://[::]/v1", "http://169.254.169.254/latest", "https://169.254.169.254/v1",
		"http://[fe80::1]:8080/v1", "https://224.0.0.1/v1", "https://metadata.google.internal/v1",
		"https://metadata.google.internal./v1", "http://metadata/computeMetadata/v1", "http://instance-data/latest",
		"http://2852039166/latest", "http://0xa9fea9fe/latest", "http://134744072/v1",
		"https://0251.0376.0251.0376/v1", "http://api.openai.com/v1", "http://8.8.8.8/v1", "http://:11434/v1",
	} {
		if err := ValidateProviderBaseURL(u); err == nil {
			t.Errorf("invalid url %q accepted", u)
		}
	}
}

func TestParseDaemonAndRepo_ProvidersExampleAndExtensions(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "configs", "factoryd.example.yaml"))
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	if cfg, err := ParseDaemonConfig(raw); err != nil || cfg.LLMProxy.Providers["openrouter"].Protocol != ProviderProtocolOpenAIChat || cfg.LLMProxy.Providers["local_ollama"].AuthMode != ProviderAuthModeNone {
		t.Fatalf("ParseDaemonConfig(example) err=%v", err)
	}
	withOAuth := strings.Replace(string(raw), `auth_mode: "none"`, "auth_mode: \"none\"\n    corp_oauth:\n      protocol: \"anthropic\"\n      base_url: \"https://gw.example.com\"\n      auth_mode: \"oauth_rotating\"\n      api_key_env: \"CORP_OAUTH\"", 1)
	if oCfg, err := ParseDaemonConfig([]byte(withOAuth)); err != nil || oCfg.LLMProxy.Providers["corp_oauth"].AuthMode != ProviderAuthModeOAuthRotating {
		t.Fatalf("oauth_rotating parse err=%v", err)
	}
	for _, repl := range [][2]string{
		{`    - "/v1/messages"`, `    - "/v1/files"`}, {"    google:", "    Bad/Name:"},
		{"    google:\n      base_url: \"https://generativelanguage.googleapis.com\"\n      api_key_env: \"GEMINI_API_KEY\"", "    my_vllm:\n      base_url: \"http://127.0.0.1:8000/v1\"\n      auth_mode: \"none\""},
		{`      api_key_env: "GEMINI_API_KEY"`, "      auth_mode: \"mtls\"\n      api_key_env: \"GEMINI_API_KEY\""},
		{`      api_key_env: "GEMINI_API_KEY"`, "      auth_mode: \"none\"\n      api_key_env: \"GEMINI_API_KEY\""},
		{`      api_key_env: "GEMINI_API_KEY"`, "      auth_mode: \"api_key\"\n      api_key_env: \"\""},
		{`base_url: "https://generativelanguage.googleapis.com"`, `base_url: "http://169.254.169.254/latest"`},
		{`base_url: "https://api.openai.com/v1"`, `base_url: "http://api.openai.com/v1"`},
		{"  webhooks: []", "  webhooks: []\n  x-nested: true"},
	} {
		if _, err := ParseDaemonConfig([]byte(strings.Replace(exampleDaemonYAML, repl[0], repl[1], 1))); err == nil {
			t.Errorf("expected daemon config error for %q", repl[1])
		}
	}
	if dCfg, err := ParseDaemonConfig([]byte(exampleDaemonYAML + "\nx-owner: \"platform\"\nx-meta:\n  1: intkey\nx-empty: null\n")); err != nil || dCfg.Extensions["x-owner"] != "platform" || func() error { _, e := json.Marshal(dCfg); return e }() != nil {
		t.Fatalf("daemon ^x-/json failed: %v", err)
	}
	if rCfg, err := ParseRepoConfig([]byte("x-lvl: &lvl high\nx-team: \"core\"\nx-intmap:\n  1: ok\nversion: 1\nreview:\n  send_back:\n    level: *lvl\n  max_rounds: 2\n")); err != nil || rCfg.Review.SendBack.Level != "high" || rCfg.Extensions["x-team"] != "core" || func() error { _, e := json.Marshal(rCfg); return e }() != nil {
		t.Fatalf("repo ^x-/json failed: %v", err)
	}
	if onlyExt, err := ParseRepoConfig([]byte("x-owner: secops\n")); err != nil || onlyExt.Version != 1 || onlyExt.Extensions["x-owner"] != "secops" {
		t.Fatalf("only ^x- repo failed: %v", err)
	}
	bomb := "x-a: &a [1,1,1,1,1,1,1,1]\nx-b: &b [*a,*a,*a,*a,*a,*a,*a,*a]\nx-c: &c [*b,*b,*b,*b,*b,*b,*b,*b]\nx-d: &d [*c,*c,*c,*c,*c,*c,*c,*c]\nx-e: &e [*d,*d,*d,*d,*d,*d,*d,*d]\nversion: 1\nquality:\n  protected_paths: *e\n"
	for _, bad := range []string{bomb, "version: 1\nreview:\n  x-nested: true\n", "x-: 1\nversion: 1\n", "\"x-  \": 1\nversion: 1\n", "x-dup: 1\nx-dup: 2\nversion: 1\n", "x-ok: 1\nunknown_key: 2\nversion: 1\n", "- a\n- b\n"} {
		if _, err := ParseRepoConfig([]byte(bad)); err == nil {
			t.Errorf("expected error for bad repo yaml")
		}
	}
	if _, err := resolveNodeAliases(nil, 0, nil); err != nil {
		t.Fatalf("nil alias resolve failed: %v", err)
	}
}

func TestLLMProxyTransportModeAndHostGateway(t *testing.T) {
	if !LLMProxyTransportNativeBridge.IsValid() || !LLMProxyTransportContainerizedHostGateway.IsValid() ||
		LLMProxyTransportMode("").IsValid() || LLMProxyTransportMode("host").IsValid() {
		t.Fatal("unexpected transport mode validity")
	}
	if (LLMProxyConfig{}).EffectiveTransportMode() != LLMProxyTransportNativeBridge ||
		(LLMProxyConfig{TransportMode: " CONTAINERIZED_HOST_GATEWAY "}).EffectiveTransportMode() != LLMProxyTransportContainerizedHostGateway ||
		(LLMProxyConfig{}).EffectiveHostGatewayHost() != "host.docker.internal" ||
		(LLMProxyConfig{HostGatewayHost: " factoryd "}).EffectiveHostGatewayHost() != "factoryd" {
		t.Fatal("unexpected transport mode or host_gateway_host default/trim")
	}
	for _, valid := range []string{"host.docker.internal", "factoryd", "127.0.0.1", "10.200.28.2", "myhost.local"} {
		if err := ValidateHostGatewayHost(valid); err != nil {
			t.Errorf("valid host_gateway_host %q failed: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", " ", "host/path", "host:18080", "0.0.0.0", "169.254.169.254", "evil.example.com", "8.8.8.8"} {
		if err := ValidateHostGatewayHost(invalid); err == nil {
			t.Errorf("invalid host_gateway_host %q accepted", invalid)
		}
	}
	gwYAML := strings.Replace(exampleDaemonYAML, "  writer_subnet:", "  transport_mode: \"containerized_host_gateway\"\n  host_gateway_host: \" factoryd \"\n  writer_subnet:", 1)
	if cfg, err := ParseDaemonConfig([]byte(gwYAML)); err != nil || cfg.LLMProxy.TransportMode != LLMProxyTransportContainerizedHostGateway || cfg.LLMProxy.HostGatewayHost != "factoryd" {
		t.Fatalf("ParseDaemonConfig(containerized_host_gateway) err=%v cfg=%+v", err, cfg.LLMProxy)
	}
	for _, inject := range []string{
		"  transport_mode: \"invalid\"\n  writer_subnet:",
		"  host_gateway_host: \"evil.example.com\"\n  writer_subnet:",
	} {
		if _, err := ParseDaemonConfig([]byte(strings.Replace(exampleDaemonYAML, "  writer_subnet:", inject, 1))); err == nil {
			t.Errorf("expected error for %q", inject)
		}
	}
}
