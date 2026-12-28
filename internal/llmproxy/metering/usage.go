// Package metering implements 4-bucket LLM token pricing, provider usage
// normalization, OpenAI stream_options injection, and incremental SSE/JSON
// usage extraction with aborted-stream estimation.
package metering

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// Provider identifies an upstream LLM API wire-protocol family supported by metering.
type Provider string

const (
	ProviderAnthropic Provider = "anthropic"
	ProviderOpenAI    Provider = "openai"
	ProviderGoogle    Provider = "google"
)

// ErrUnsupportedProvider indicates an unrecognized LLM provider or wire protocol.
var ErrUnsupportedProvider = errors.New("unsupported llm provider")

// IsValid reports whether p is a supported LLM wire-protocol family.
func (p Provider) IsValid() bool {
	switch p {
	case ProviderAnthropic, ProviderOpenAI, ProviderGoogle:
		return true
	default:
		return false
	}
}

// ProviderForProtocol maps a configured wire protocol to its metering Provider
// family and default canonical Endpoint.
func ProviderForProtocol(proto config.ProviderProtocol) (Provider, Endpoint, error) {
	switch proto {
	case config.ProviderProtocolAnthropic:
		return ProviderAnthropic, EndpointAnthropicMessages, nil
	case config.ProviderProtocolOpenAIChat:
		return ProviderOpenAI, EndpointOpenAIChatCompletions, nil
	case config.ProviderProtocolOpenAIResponses:
		return ProviderOpenAI, EndpointOpenAIResponses, nil
	case config.ProviderProtocolGoogle:
		return ProviderGoogle, EndpointGoogleGenerateContent, nil
	default:
		return "", "", fmt.Errorf("%w: protocol %q", ErrUnsupportedProvider, proto)
	}
}

// RawUsage holds raw provider-reported token counts prior to provider-specific
// uncached-input and reasoning-output normalization.
type RawUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ThoughtsTokens   int64
}

// NormalizeUsage converts provider-reported raw counts into canonical 4-bucket
// core.LLMUsage without double-charging cached inputs or OpenAI reasoning tokens.
func NormalizeUsage(provider Provider, raw RawUsage) core.LLMUsage {
	inCount := clampNonNeg(raw.InputTokens)
	outCount := clampNonNeg(raw.OutputTokens)
	readCount := clampNonNeg(raw.CacheReadTokens)
	writeCount := clampNonNeg(raw.CacheWriteTokens)
	thoughtCount := clampNonNeg(raw.ThoughtsTokens)

	switch provider {
	case ProviderAnthropic:
		// Anthropic input_tokens already excludes cache_read and cache_write.
		// Extended thinking is already included in output_tokens.
		return core.LLMUsage{
			InputTokens:      inCount,
			OutputTokens:     outCount,
			CacheReadTokens:  readCount,
			CacheWriteTokens: writeCount,
		}
	case ProviderOpenAI:
		// OpenAI input_tokens/prompt_tokens includes cached_tokens, and
		// output_tokens/completion_tokens already includes reasoning_tokens.
		return core.LLMUsage{
			InputTokens:     subtractClamp(inCount, readCount),
			OutputTokens:    outCount,
			CacheReadTokens: readCount,
		}
	case ProviderGoogle:
		// Gemini promptTokenCount includes cachedContentTokenCount, while
		// thoughtsTokenCount is billed separately from candidatesTokenCount.
		return core.LLMUsage{
			InputTokens:     subtractClamp(inCount, readCount),
			OutputTokens:    outCount + thoughtCount,
			CacheReadTokens: readCount,
		}
	default:
		return core.LLMUsage{}
	}
}

// NormalizeUsageChecked validates provider and non-negative raw counts before
// returning normalized 4-bucket usage.
func NormalizeUsageChecked(provider Provider, raw RawUsage) (core.LLMUsage, error) {
	if !provider.IsValid() {
		return core.LLMUsage{}, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
	if err := validateRawUsage(raw); err != nil {
		return core.LLMUsage{}, err
	}
	return NormalizeUsage(provider, raw), nil
}

// InjectOpenAIStreamUsage injects stream_options.include_usage=true only when
// the normalized request path is /v1/chat/completions and top-level JSON
// contains "stream": true. Non-streaming requests and /v1/responses are left
// untouched (modified=false).
func InjectOpenAIStreamUsage(requestPath string, body []byte) ([]byte, bool, error) {
	normalizedPath, ok := normalizeChatPath(requestPath)
	if !ok || normalizedPath != "/v1/chat/completions" {
		return body, false, nil
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) <= 0 || trimmed[0] != '{' {
		return nil, false, errors.New("request body must be a JSON object")
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, false, fmt.Errorf("parse chat completions request body: %w", err)
	}

	rawStream, hasStream := top["stream"]
	if !hasStream {
		return body, false, nil
	}
	var isStream bool
	if err := json.Unmarshal(rawStream, &isStream); err != nil {
		return nil, false, fmt.Errorf("parse stream field: %w", err)
	}
	if !isStream {
		return body, false, nil
	}

	updatedOpts, modified, err := ensureIncludeUsage(top["stream_options"])
	if err != nil {
		return nil, false, err
	}
	if !modified {
		return body, false, nil
	}

	top["stream_options"] = updatedOpts
	out, err := encodeJSONNoEscape(top)
	if err != nil {
		return nil, false, fmt.Errorf("marshal chat completions request body: %w", err)
	}
	return out, true, nil
}

func ensureIncludeUsage(rawOpts json.RawMessage) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(rawOpts)
	if len(trimmed) <= 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{"include_usage":true}`), true, nil
	}
	if trimmed[0] != '{' {
		return nil, false, errors.New("stream_options must be a JSON object")
	}

	var opts map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &opts); err != nil {
		return nil, false, fmt.Errorf("parse stream_options: %w", err)
	}
	if rawInc, exists := opts["include_usage"]; exists {
		var already bool
		if err := json.Unmarshal(rawInc, &already); err != nil {
			return nil, false, fmt.Errorf("parse stream_options.include_usage: %w", err)
		}
		if already {
			return nil, false, nil
		}
	}

	opts["include_usage"] = json.RawMessage("true")
	encoded, err := encodeJSONNoEscape(opts)
	if err != nil {
		return nil, false, fmt.Errorf("marshal stream_options: %w", err)
	}
	return json.RawMessage(encoded), true, nil
}

func encodeJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func normalizeChatPath(rawPath string) (string, bool) {
	base, _, _ := strings.Cut(rawPath, "?")
	if base == "" {
		return "", false
	}
	lower := strings.ToLower(base)
	if strings.Contains(base, "..") ||
		strings.Contains(base, "//") ||
		strings.Contains(base, `\`) ||
		strings.Contains(lower, "%2e") ||
		strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") {
		return "", false
	}
	return path.Clean(base), true
}

func validateRawUsage(raw RawUsage) error {
	counts := [5]struct {
		name string
		val  int64
	}{
		{"input", raw.InputTokens},
		{"output", raw.OutputTokens},
		{"cache_read", raw.CacheReadTokens},
		{"cache_write", raw.CacheWriteTokens},
		{"thoughts", raw.ThoughtsTokens},
	}
	for _, item := range counts {
		if item.val < 0 {
			return fmt.Errorf("negative %s usage count %d", item.name, item.val)
		}
	}
	return nil
}

func clampNonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func subtractClamp(total, sub int64) int64 {
	if sub >= total {
		return 0
	}
	return total - sub
}
