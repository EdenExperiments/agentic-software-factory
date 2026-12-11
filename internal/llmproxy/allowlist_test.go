package llmproxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
)

func TestValidateRequestPath(t *testing.T) {
	tests := []struct {
		name         string
		rawTarget    string
		rawPath      string
		requestURI   string
		allowed      []string
		wantProvider metering.Provider
		wantEndpoint metering.Endpoint
		wantClean    string
		wantModel    string
		wantStream   bool
		wantErr      bool
	}{
		{
			name:         "anthropic messages",
			rawTarget:    "http://proxy.local/v1/messages",
			wantProvider: metering.ProviderAnthropic,
			wantEndpoint: metering.EndpointAnthropicMessages,
			wantClean:    "/v1/messages",
		},
		{
			name:         "openai chat completions",
			rawTarget:    "http://proxy.local/v1/chat/completions",
			wantProvider: metering.ProviderOpenAI,
			wantEndpoint: metering.EndpointOpenAIChatCompletions,
			wantClean:    "/v1/chat/completions",
		},
		{
			name:         "openai chat completions trailing slash cleaned",
			rawTarget:    "http://proxy.local/v1/chat/completions/",
			wantProvider: metering.ProviderOpenAI,
			wantEndpoint: metering.EndpointOpenAIChatCompletions,
			wantClean:    "/v1/chat/completions",
		},
		{
			name:         "openai responses",
			rawTarget:    "http://proxy.local/v1/responses",
			wantProvider: metering.ProviderOpenAI,
			wantEndpoint: metering.EndpointOpenAIResponses,
			wantClean:    "/v1/responses",
		},
		{
			name:         "google generateContent",
			rawTarget:    "http://proxy.local/v1beta/models/gemini-2.5-flash:generateContent",
			wantProvider: metering.ProviderGoogle,
			wantEndpoint: metering.EndpointGoogleGenerateContent,
			wantClean:    "/v1beta/models/gemini-2.5-flash:generateContent",
			wantModel:    "gemini-2.5-flash",
		},
		{
			name:         "google streamGenerateContent with query",
			rawTarget:    "http://proxy.local/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
			wantProvider: metering.ProviderGoogle,
			wantEndpoint: metering.EndpointGoogleGenerateContent,
			wantClean:    "/v1beta/models/gemini-2.5-flash:streamGenerateContent",
			wantModel:    "gemini-2.5-flash",
			wantStream:   true,
		},
		{
			name:         "allowed endpoints matches gemini template",
			rawTarget:    "http://proxy.local/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
			allowed:      []string{"/v1beta/models/{model}:streamGenerateContent"},
			wantProvider: metering.ProviderGoogle,
			wantEndpoint: metering.EndpointGoogleGenerateContent,
			wantClean:    "/v1beta/models/gemini-2.5-flash:streamGenerateContent",
			wantModel:    "gemini-2.5-flash",
			wantStream:   true,
		},
		{
			name:      "disallowed by custom endpoint allowlist",
			rawTarget: "http://proxy.local/v1/responses",
			allowed:   []string{"/v1/messages", "/v1/chat/completions"},
			wantErr:   true,
		},
		{
			name:      "disallowed files endpoint",
			rawTarget: "http://proxy.local/v1/files",
			wantErr:   true,
		},
		{
			name:      "disallowed batches endpoint",
			rawTarget: "http://proxy.local/v1/batches",
			wantErr:   true,
		},
		{
			name:      "disallowed models endpoint",
			rawTarget: "http://proxy.local/v1/models",
			wantErr:   true,
		},
		{
			name:      "disallowed gemini cachedContents",
			rawTarget: "http://proxy.local/v1beta/cachedContents",
			wantErr:   true,
		},
		{
			name:      "double slash prefix rejected",
			rawTarget: "http://proxy.local//v1/messages",
			wantErr:   true,
		},
		{
			name:      "double slash middle rejected",
			rawTarget: "http://proxy.local/v1//messages",
			wantErr:   true,
		},
		{
			name:      "dotdot traversal rejected",
			rawTarget: "http://proxy.local/v1/../v1/messages",
			wantErr:   true,
		},
		{
			name:      "single dot segment rejected",
			rawTarget: "http://proxy.local/v1/./messages",
			wantErr:   true,
		},
		{
			name:      "percent encoded dotdot rejected",
			rawTarget: "http://proxy.local/v1/%2e%2e/v1/messages",
			wantErr:   true,
		},
		{
			name:      "uppercase percent encoded dotdot rejected",
			rawTarget: "http://proxy.local/v1/%2E%2E/v1/messages",
			wantErr:   true,
		},
		{
			name:      "percent encoded slash rejected",
			rawTarget: "http://proxy.local/v1/chat%2fcompletions",
			wantErr:   true,
		},
		{
			name:      "backslash rejected",
			rawTarget: `http://proxy.local/v1\messages`,
			wantErr:   true,
		},
		{
			name:      "percent encoded backslash rejected",
			rawTarget: "http://proxy.local/v1/chat%5ccompletions",
			wantErr:   true,
		},
		{
			name:      "double percent encoded rejected",
			rawTarget: "http://proxy.local/v1/%252e%252e/v1/messages",
			wantErr:   true,
		},
		{
			name:       "encoded traversal in RequestURI rejected even when URL.Path cleaned",
			rawTarget:  "http://proxy.local/v1/messages",
			requestURI: "/v1/%2e%2e/v1/messages",
			wantErr:    true,
		},
		{
			name:      "encoded null byte in RawPath rejected",
			rawTarget: "http://proxy.local/v1/messages",
			rawPath:   "/v1/messages%00",
			wantErr:   true,
		},
		{
			name:      "gemini nested slash path rejected",
			rawTarget: "http://proxy.local/v1beta/models/gemini/extra:generateContent",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.rawTarget, nil)
			if tc.rawPath != "" {
				req.URL.RawPath = tc.rawPath
			}
			if tc.requestURI != "" {
				req.RequestURI = tc.requestURI
			}
			route, err := ValidateRequestPath(req, tc.allowed)
			if tc.wantErr {
				if !errors.Is(err, ErrEndpointNotAllowed) {
					t.Fatalf("expected ErrEndpointNotAllowed, got route=%+v err=%v", route, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if route.Provider != tc.wantProvider || route.Endpoint != tc.wantEndpoint ||
				route.CleanPath != tc.wantClean || route.GeminiModel != tc.wantModel ||
				route.IsStreamHint != tc.wantStream {
				t.Fatalf("got %+v, want provider=%q endpoint=%q clean=%q model=%q stream=%v",
					route, tc.wantProvider, tc.wantEndpoint, tc.wantClean, tc.wantModel, tc.wantStream)
			}
		})
	}
}

func TestExtractRequestModelAndValidateModel(t *testing.T) {
	anthropicRoute := NormalizedRoute{Provider: metering.ProviderAnthropic, Endpoint: metering.EndpointAnthropicMessages}
	googleRoute := NormalizedRoute{
		Provider:     metering.ProviderGoogle,
		Endpoint:     metering.EndpointGoogleGenerateContent,
		GeminiModel:  "gemini-2.5-flash",
		IsStreamHint: true,
	}

	tests := []struct {
		name            string
		route           NormalizedRoute
		body            string
		allowedProvider metering.Provider
		allowedModels   []string
		wantCanonical   string
		wantStream      bool
		wantErr         error
	}{
		{
			name:            "bare model matches canonical allowlist entry",
			route:           anthropicRoute,
			body:            `{"model":"claude-sonnet-4-6","stream":true}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"anthropic/claude-sonnet-4-6"},
			wantCanonical:   "anthropic/claude-sonnet-4-6",
			wantStream:      true,
		},
		{
			name:            "canonical model matches bare allowlist entry",
			route:           anthropicRoute,
			body:            `{"model":"anthropic/claude-haiku-4-5"}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"claude-haiku-4-5"},
			wantCanonical:   "anthropic/claude-haiku-4-5",
		},
		{
			name:            "model outside allowlist rejected",
			route:           anthropicRoute,
			body:            `{"model":"claude-opus-4-6"}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"anthropic/claude-haiku-4-5"},
			wantErr:         ErrModelNotAllowed,
		},
		{
			name:            "empty allowlist fails closed",
			route:           anthropicRoute,
			body:            `{"model":"claude-haiku-4-5"}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   nil,
			wantErr:         ErrModelNotAllowed,
		},
		{
			name:            "cross provider model prefix rejected",
			route:           anthropicRoute,
			body:            `{"model":"openai/gpt-5.2"}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"openai/gpt-5.2", "anthropic/claude-sonnet-4-6"},
			wantErr:         ErrModelNotAllowed,
		},
		{
			name:            "missing model field rejected",
			route:           anthropicRoute,
			body:            `{"messages":[]}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"anthropic/claude-sonnet-4-6"},
			wantErr:         ErrModelNotAllowed,
		},
		{
			name:            "malformed json body rejected as invalid request",
			route:           anthropicRoute,
			body:            `{broken`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"anthropic/claude-sonnet-4-6"},
			wantErr:         ErrInvalidRequest,
		},
		{
			name:            "non boolean stream rejected as invalid request",
			route:           anthropicRoute,
			body:            `{"model":"claude-sonnet-4-6","stream":"yes"}`,
			allowedProvider: metering.ProviderAnthropic,
			allowedModels:   []string{"anthropic/claude-sonnet-4-6"},
			wantErr:         ErrInvalidRequest,
		},
		{
			name:            "google url model validated without body model",
			route:           googleRoute,
			body:            `{"contents":[{"parts":[{"text":"hi"}]}]}`,
			allowedProvider: metering.ProviderGoogle,
			allowedModels:   []string{"google/gemini-2.5-flash"},
			wantCanonical:   "google/gemini-2.5-flash",
			wantStream:      true,
		},
		{
			name:            "google conflicting body model rejected",
			route:           googleRoute,
			body:            `{"model":"gemini-2.5-pro","contents":[]}`,
			allowedProvider: metering.ProviderGoogle,
			allowedModels:   []string{"google/gemini-2.5-flash", "google/gemini-2.5-pro"},
			wantErr:         ErrModelNotAllowed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reqModel, isStream, err := ExtractRequestModel(tc.route, []byte(tc.body))
			if err != nil {
				if tc.wantErr == nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("ExtractRequestModel err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if isStream != tc.wantStream {
				t.Fatalf("stream = %v, want %v", isStream, tc.wantStream)
			}
			gotCanonical, err := ValidateModel(tc.allowedProvider, tc.allowedModels, tc.route.Provider, reqModel)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ValidateModel err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected ValidateModel err: %v", err)
			}
			if gotCanonical != tc.wantCanonical {
				t.Fatalf("canonical = %q, want %q", gotCanonical, tc.wantCanonical)
			}
		})
	}
}
