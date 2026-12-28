package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	defaultAnthropicBaseURL  = "https://api.anthropic.com"
	defaultOpenAIBaseURL     = "https://api.openai.com/v1"
	defaultGoogleBaseURL     = "https://generativelanguage.googleapis.com"
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	defaultLocalOllamaURL    = "http://127.0.0.1:11434/v1"
	maxCLIAliasHops          = 4
)

// EmbeddedProxyConfig configures an ephemeral loopback DualBridgeProxy paired
// with a DirectCompletionClient and an in-memory core.BudgetPort.
type EmbeddedProxyConfig struct {
	MaxCostUSD        float64
	Providers         map[metering.Provider]llmproxy.ProviderUpstreamConfig
	Models            config.ModelsConfig
	HTTPClient        *http.Client
	UpstreamTransport http.RoundTripper
	Clock             core.Clock
	PreflightUSD      float64
}

// EmbeddedProxy hosts a zero-DB in-process llmproxy.DualBridgeProxy on ephemeral
// loopback ports (127.0.0.1:0) plus a DirectCompletionClient sharing the same
// MemoryBudgetPort and pricing table.
type EmbeddedProxy struct {
	Budget *MemoryBudgetPort
	Proxy  *llmproxy.DualBridgeProxy
	Direct *llmproxy.DirectCompletionClient
}

// DefaultModelPricing returns conservative baseline 4-bucket USD/1M pricing for
// common model aliases so ephemeral CLI metering works without an external file.
func DefaultModelPricing() map[string]config.ModelPricing {
	return map[string]config.ModelPricing{
		"anthropic/claude-opus-4-6":   {Input: 15.0, Output: 75.0, CacheRead: 1.5, CacheWrite: 18.75},
		"anthropic/claude-sonnet-4-6": {Input: 3.0, Output: 15.0, CacheRead: 0.3, CacheWrite: 3.75},
		"anthropic/claude-haiku-4-5":  {Input: 0.8, Output: 4.0, CacheRead: 0.08, CacheWrite: 1.0},
		"openai/gpt-5.2":              {Input: 2.5, Output: 10.0, CacheRead: 0.625, CacheWrite: 0.0},
		"google/gemini-2.5-flash":     {Input: 0.15, Output: 0.60, CacheRead: 0.0375, CacheWrite: 0.0},
		"google/gemini-2.5-pro":       {Input: 1.25, Output: 10.0, CacheRead: 0.3125, CacheWrite: 0.0},
	}
}

// DefaultModelAliases returns default model alias mappings for stateless CLI runs.
func DefaultModelAliases() map[string]string {
	return map[string]string{
		"frontier":    "anthropic/claude-opus-4-6",
		"standard":    "anthropic/claude-sonnet-4-6",
		"fast":        "anthropic/claude-haiku-4-5",
		"critic_alt":  "openai/gpt-5.2",
		"gemini_fast": "google/gemini-2.5-flash",
	}
}

// ResolveModelAlias expands known model aliases (up to 4 hops) into canonical refs.
func ResolveModelAlias(raw string, aliases map[string]string) string {
	cur := strings.TrimSpace(raw)
	for hop := 0; cur != "" && hop < maxCLIAliasHops; hop++ {
		next, ok := aliases[cur]
		if !ok || strings.TrimSpace(next) == "" {
			break
		}
		cur = strings.TrimSpace(next)
	}
	return cur
}

// ResolveProvidersFromEnv discovers configured LLM providers from environment
// variables, optionally overriding the base URL for local/proxy testing.
func ResolveProvidersFromEnv(getenv func(string) string, overrideBaseURL string) map[metering.Provider]llmproxy.ProviderUpstreamConfig {
	if getenv == nil {
		return nil
	}
	out := make(map[metering.Provider]llmproxy.ProviderUpstreamConfig)
	if key := strings.TrimSpace(getenv("ANTHROPIC_API_KEY")); key != "" {
		out[metering.ProviderAnthropic] = llmproxy.ProviderUpstreamConfig{
			BaseURL: pickBaseURL(overrideBaseURL, defaultAnthropicBaseURL),
			APIKey:  key,
		}
	}
	if key := strings.TrimSpace(getenv("OPENAI_API_KEY")); key != "" {
		out[metering.ProviderOpenAI] = llmproxy.ProviderUpstreamConfig{
			BaseURL: pickBaseURL(overrideBaseURL, defaultOpenAIBaseURL),
			APIKey:  key,
		}
	}
	if key := firstNonEmptyStr(getenv("GEMINI_API_KEY"), getenv("GOOGLE_API_KEY")); key != "" {
		out[metering.ProviderGoogle] = llmproxy.ProviderUpstreamConfig{
			BaseURL: pickBaseURL(overrideBaseURL, defaultGoogleBaseURL),
			APIKey:  key,
		}
	}
	if key := strings.TrimSpace(getenv("OPENROUTER_API_KEY")); key != "" {
		out["openrouter"] = llmproxy.ProviderUpstreamConfig{
			Protocol: config.ProviderProtocolOpenAIChat,
			BaseURL:  pickBaseURL(overrideBaseURL, defaultOpenRouterBaseURL),
			APIKey:   key,
		}
	}
	if base := firstNonEmptyStr(getenv("OLLAMA_BASE_URL"), getenv("LOCAL_OLLAMA_BASE_URL")); base != "" {
		out["local_ollama"] = llmproxy.ProviderUpstreamConfig{
			Protocol: config.ProviderProtocolOpenAIChat, BaseURL: pickBaseURL(overrideBaseURL, base), AuthMode: config.ProviderAuthModeNone,
		}
	}
	if base := firstNonEmptyStr(getenv("VLLM_BASE_URL"), getenv("LOCAL_VLLM_BASE_URL")); base != "" {
		out["local_vllm"] = llmproxy.ProviderUpstreamConfig{
			Protocol: config.ProviderProtocolOpenAIChat, BaseURL: pickBaseURL(overrideBaseURL, base), AuthMode: config.ProviderAuthModeNone,
		}
	}
	return out
}

// ResolveReviewProviders discovers env providers and registers explicit keyless
// local Ollama/vLLM providers when targeted via --model and --upstream-url.
func ResolveReviewProviders(getenv func(string) string, overrideBaseURL, modelOverride string) map[metering.Provider]llmproxy.ProviderUpstreamConfig {
	out := ResolveProvidersFromEnv(getenv, overrideBaseURL)
	if out == nil {
		out = make(map[metering.Provider]llmproxy.ProviderUpstreamConfig)
	}
	provName, _, hasSlash := strings.Cut(strings.TrimSpace(modelOverride), "/")
	if !hasSlash {
		return out
	}
	name := strings.ToLower(strings.TrimSpace(provName))
	prov := metering.Provider(name)
	if _, exists := out[prov]; exists {
		return out
	}
	if name == "local_ollama" || name == "ollama" {
		out[prov] = llmproxy.ProviderUpstreamConfig{
			Protocol: config.ProviderProtocolOpenAIChat, BaseURL: pickBaseURL(overrideBaseURL, defaultLocalOllamaURL), AuthMode: config.ProviderAuthModeNone,
		}
	} else if (name == "local_vllm" || name == "vllm") && strings.TrimSpace(overrideBaseURL) != "" {
		out[prov] = llmproxy.ProviderUpstreamConfig{
			Protocol: config.ProviderProtocolOpenAIChat, BaseURL: strings.TrimSpace(overrideBaseURL), AuthMode: config.ProviderAuthModeNone,
		}
	}
	return out
}

func pickBaseURL(override, fallback string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	return fallback
}

// StartEmbeddedProxy constructs and starts an ephemeral loopback DualBridgeProxy
// and DirectCompletionClient backed by a shared MemoryBudgetPort.
func StartEmbeddedProxy(ctx context.Context, cfg EmbeddedProxyConfig) (*EmbeddedProxy, error) {
	if len(cfg.Providers) == 0 {
		return nil, errors.New("no LLM provider credentials configured (set ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY, or OLLAMA_BASE_URL/VLLM_BASE_URL)")
	}
	budget, err := NewMemoryBudgetPort(MemoryBudgetConfig{
		TaskCapUSD:        cfg.MaxCostUSD,
		RepoDailyCapUSD:   cfg.MaxCostUSD,
		GlobalDailyCapUSD: cfg.MaxCostUSD,
		Clock:             cfg.Clock,
	})
	if err != nil {
		return nil, err
	}

	models := cfg.Models
	if len(models.PricingUSDPer1M) == 0 {
		models.PricingUSDPer1M = DefaultModelPricing()
	}
	if len(models.Aliases) == 0 {
		models.Aliases = DefaultModelAliases()
	}
	pricing, err := metering.NewPricingTable(models.PricingUSDPer1M)
	if err != nil {
		return nil, fmt.Errorf("init pricing table: %w", err)
	}

	preflight := cfg.PreflightUSD
	if preflight <= 0 {
		preflight = 0.0001
	}

	proxy, err := llmproxy.NewDualBridgeProxy(llmproxy.DualBridgeProxyConfig{
		WriterListenAddr:    "127.0.0.1:0",
		UntrustedListenAddr: "127.0.0.1:0",
		Providers:           cfg.Providers,
		Pricing:             pricing,
		Budget:              budget,
		PreflightAmountUSD:  preflight,
		LeaseTTL:            10 * time.Minute,
		UpstreamTransport:   cfg.UpstreamTransport,
		Clock:               cfg.Clock,
	})
	if err != nil {
		return nil, fmt.Errorf("init embedded llmproxy: %w", err)
	}
	if err := proxy.Start(ctx); err != nil {
		return nil, fmt.Errorf("start embedded llmproxy: %w", err)
	}

	direct, err := llmproxy.NewDirectCompletionClient(llmproxy.DirectCompletionConfig{
		Providers:          cfg.Providers,
		Models:             models,
		Pricing:            pricing,
		Budget:             budget,
		HTTPClient:         cfg.HTTPClient,
		PreflightAmountUSD: preflight,
		DefaultPool:        core.BudgetPoolReviewExternal,
		TaskCapUSD:         cfg.MaxCostUSD,
		RepoDailyCapUSD:    cfg.MaxCostUSD,
		GlobalDailyCapUSD:  cfg.MaxCostUSD,
		LeaseTTL:           10 * time.Minute,
		Clock:              cfg.Clock,
	})
	if err != nil {
		_ = proxy.Shutdown(context.Background())
		return nil, fmt.Errorf("init direct completion client: %w", err)
	}

	return &EmbeddedProxy{
		Budget: budget,
		Proxy:  proxy,
		Direct: direct,
	}, nil
}

// Shutdown gracefully stops the embedded ephemeral HTTP listeners.
func (e *EmbeddedProxy) Shutdown(ctx context.Context) error {
	if e == nil || e.Proxy == nil {
		return nil
	}
	return e.Proxy.Shutdown(ctx)
}

// ConfiguredProviderMap converts provider upstream configs into the family map
// expected by reviewengine.ReviewRequest.ConfiguredProviders.
func ConfiguredProviderMap(providers map[metering.Provider]llmproxy.ProviderUpstreamConfig) map[string]bool {
	out := make(map[string]bool, len(providers))
	for p := range providers {
		out[string(p)] = true
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
