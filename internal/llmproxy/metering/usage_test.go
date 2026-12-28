package metering

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func assertUsageEqual(t *testing.T, got, want core.LLMUsage) {
	t.Helper()
	gotIn, wantIn := got.InputTokens, want.InputTokens
	gotOut, wantOut := got.OutputTokens, want.OutputTokens
	gotRead, wantRead := got.CacheReadTokens, want.CacheReadTokens
	gotWrite, wantWrite := got.CacheWriteTokens, want.CacheWriteTokens
	if gotIn != wantIn || gotOut != wantOut || gotRead != wantRead || gotWrite != wantWrite {
		t.Fatalf("usage mismatch: got %+v, want %+v", got, want)
	}
}

func assertRawUsageEqual(t *testing.T, got, want RawUsage) {
	t.Helper()
	gotIn, wantIn := got.InputTokens, want.InputTokens
	gotOut, wantOut := got.OutputTokens, want.OutputTokens
	gotRead, wantRead := got.CacheReadTokens, want.CacheReadTokens
	gotWrite, wantWrite := got.CacheWriteTokens, want.CacheWriteTokens
	gotThought, wantThought := got.ThoughtsTokens, want.ThoughtsTokens
	if gotIn != wantIn || gotOut != wantOut || gotRead != wantRead || gotWrite != wantWrite || gotThought != wantThought {
		t.Fatalf("raw usage mismatch: got %+v, want %+v", got, want)
	}
}

func TestProviderIsValid(t *testing.T) {
	tests := []struct {
		provider Provider
		want     bool
	}{
		{ProviderAnthropic, true},
		{ProviderOpenAI, true},
		{ProviderGoogle, true},
		{Provider(""), false},
		{Provider("bedrock"), false},
	}

	for _, tc := range tests {
		if got := tc.provider.IsValid(); got != tc.want {
			t.Errorf("Provider(%q).IsValid() = %v, want %v", tc.provider, got, tc.want)
		}
	}
}

func TestNormalizeUsage(t *testing.T) {
	tests := []struct {
		name     string
		provider Provider
		raw      RawUsage
		want     core.LLMUsage
	}{
		{
			name:     "anthropic keeps uncached input separate from cache buckets",
			provider: ProviderAnthropic,
			raw: RawUsage{
				InputTokens:      120,
				OutputTokens:     45,
				CacheReadTokens:  800,
				CacheWriteTokens: 200,
				ThoughtsTokens:   30,
			},
			want: core.LLMUsage{
				InputTokens:      120,
				OutputTokens:     45,
				CacheReadTokens:  800,
				CacheWriteTokens: 200,
			},
		},
		{
			name:     "openai subtracts cache_read from input and does not double count reasoning",
			provider: ProviderOpenAI,
			raw: RawUsage{
				InputTokens:     1000,
				OutputTokens:    250,
				CacheReadTokens: 600,
				ThoughtsTokens:  100,
			},
			want: core.LLMUsage{
				InputTokens:     400,
				OutputTokens:    250,
				CacheReadTokens: 600,
			},
		},
		{
			name:     "openai clamps uncached input at zero if cache_read exceeds input",
			provider: ProviderOpenAI,
			raw: RawUsage{
				InputTokens:     100,
				OutputTokens:    20,
				CacheReadTokens: 150,
			},
			want: core.LLMUsage{
				InputTokens:     0,
				OutputTokens:    20,
				CacheReadTokens: 150,
			},
		},
		{
			name:     "google subtracts cache_read and adds thoughtsTokenCount to output",
			provider: ProviderGoogle,
			raw: RawUsage{
				InputTokens:     500,
				OutputTokens:    80,
				CacheReadTokens: 320,
				ThoughtsTokens:  40,
			},
			want: core.LLMUsage{
				InputTokens:     180,
				OutputTokens:    120,
				CacheReadTokens: 320,
			},
		},
		{
			name:     "google clamps uncached input at zero",
			provider: ProviderGoogle,
			raw: RawUsage{
				InputTokens:     50,
				OutputTokens:    10,
				CacheReadTokens: 75,
				ThoughtsTokens:  5,
			},
			want: core.LLMUsage{
				InputTokens:     0,
				OutputTokens:    15,
				CacheReadTokens: 75,
			},
		},
		{
			name:     "negative raw counts clamp cleanly to zero",
			provider: ProviderAnthropic,
			raw: RawUsage{
				InputTokens:      -10,
				OutputTokens:     -5,
				CacheReadTokens:  -1,
				CacheWriteTokens: -2,
			},
			want: core.LLMUsage{},
		},
		{
			name:     "zero values across all fields",
			provider: ProviderOpenAI,
			raw:      RawUsage{},
			want:     core.LLMUsage{},
		},
		{
			name:     "unsupported provider returns zero usage",
			provider: Provider("unknown"),
			raw: RawUsage{
				InputTokens:  100,
				OutputTokens: 50,
			},
			want: core.LLMUsage{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeUsage(tc.provider, tc.raw)
			assertUsageEqual(t, got, tc.want)
		})
	}
}

func TestNormalizeUsageChecked(t *testing.T) {
	tests := []struct {
		name     string
		provider Provider
		raw      RawUsage
		wantErr  error
	}{
		{
			name:     "valid",
			provider: ProviderGoogle,
			raw:      RawUsage{InputTokens: 10, OutputTokens: 5, ThoughtsTokens: 2},
		},
		{
			name:     "unsupported provider",
			provider: Provider("cohere"),
			raw:      RawUsage{InputTokens: 10},
			wantErr:  ErrUnsupportedProvider,
		},
		{
			name:     "negative input",
			provider: ProviderOpenAI,
			raw:      RawUsage{InputTokens: -1},
		},
		{
			name:     "negative output",
			provider: ProviderOpenAI,
			raw:      RawUsage{OutputTokens: -1},
		},
		{
			name:     "negative cache_read",
			provider: ProviderOpenAI,
			raw:      RawUsage{CacheReadTokens: -1},
		},
		{
			name:     "negative cache_write",
			provider: ProviderAnthropic,
			raw:      RawUsage{CacheWriteTokens: -1},
		},
		{
			name:     "negative thoughts",
			provider: ProviderGoogle,
			raw:      RawUsage{ThoughtsTokens: -1},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeUsageChecked(tc.provider, tc.raw)
			if tc.name == "valid" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func assertInjectedChatFields(t *testing.T, out []byte) {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal modified body: %v", err)
	}
	if parsed["model"] != "gpt-5.2" {
		t.Errorf("model = %v, want gpt-5.2", parsed["model"])
	}
	if parsed["temperature"] != 0.25 {
		t.Errorf("temperature = %v, want 0.25", parsed["temperature"])
	}
	if !bytes.Contains(out, []byte("a < b && c > d")) {
		t.Errorf("expected unescaped HTML characters preserved in %s", string(out))
	}
	opts, ok := parsed["stream_options"].(map[string]any)
	if !ok || opts["include_usage"] != true {
		t.Fatalf("unexpected stream_options: %+v", parsed["stream_options"])
	}
}

func assertPreservedStreamOptions(t *testing.T, out []byte) {
	t.Helper()
	var parsed struct {
		StreamOptions map[string]any `json:"stream_options"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.StreamOptions["continuous_usage_stats"] != true || parsed.StreamOptions["include_usage"] != true {
		t.Errorf("unexpected stream_options: %+v", parsed.StreamOptions)
	}
}

func assertIncludeUsageEnabled(t *testing.T, out []byte) {
	t.Helper()
	var parsed struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !parsed.StreamOptions.IncludeUsage {
		t.Error("expected include_usage=true")
	}
}

func TestInjectOpenAIStreamUsage(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		body         string
		wantModified bool
		checkPayload func(t *testing.T, out []byte)
	}{
		{
			name:         "chat completions stream true injects stream_options and preserves fields",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","messages":[{"role":"user","content":"a < b && c > d"}],"stream":true,"temperature":0.25,"max_completion_tokens":1024}`,
			wantModified: true,
			checkPayload: assertInjectedChatFields,
		},
		{
			name:         "trailing slash and query normalized to chat completions",
			path:         "/v1/chat/completions/?api-version=2026-01",
			body:         `{"model":"gpt-5.2","stream":true}`,
			wantModified: true,
			checkPayload: assertIncludeUsageEnabled,
		},
		{
			name:         "preserves existing stream_options keys",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true,"stream_options":{"continuous_usage_stats":true}}`,
			wantModified: true,
			checkPayload: assertPreservedStreamOptions,
		},
		{
			name:         "overrides explicit include_usage false",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true,"stream_options":{"include_usage":false}}`,
			wantModified: true,
			checkPayload: assertIncludeUsageEnabled,
		},
		{
			name:         "replaces null stream_options",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true,"stream_options":null}`,
			wantModified: true,
			checkPayload: assertIncludeUsageEnabled,
		},
		{
			name:         "already include_usage true is untouched",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true,"stream_options":{"include_usage":true}}`,
			wantModified: false,
		},
		{
			name:         "stream false untouched",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":false}`,
			wantModified: false,
		},
		{
			name:         "stream omitted untouched",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","messages":[{"role":"user","content":"{\"stream\":true}"}]}`,
			wantModified: false,
		},
		{
			name:         "stream null untouched",
			path:         "/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":null}`,
			wantModified: false,
		},
		{
			name:         "responses endpoint untouched even when stream true",
			path:         "/v1/responses",
			body:         `{"model":"gpt-5.2","input":"hi","stream":true}`,
			wantModified: false,
		},
		{
			name:         "anthropic messages untouched even when stream true",
			path:         "/v1/messages",
			body:         `{"model":"claude-opus-4-6","stream":true}`,
			wantModified: false,
		},
		{
			name:         "path traversal dotdot rejected and untouched",
			path:         "/v1/../v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true}`,
			wantModified: false,
		},
		{
			name:         "double slash rejected and untouched",
			path:         "/v1//chat/completions",
			body:         `{"model":"gpt-5.2","stream":true}`,
			wantModified: false,
		},
		{
			name:         "encoded traversal rejected and untouched",
			path:         "/v1/%2e%2e/v1/chat/completions",
			body:         `{"model":"gpt-5.2","stream":true}`,
			wantModified: false,
		},
		{
			name:         "encoded slash rejected and untouched",
			path:         "/v1/chat%2fcompletions",
			body:         `{"model":"gpt-5.2","stream":true}`,
			wantModified: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := []byte(tc.body)
			out, modified, err := InjectOpenAIStreamUsage(tc.path, orig)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if modified != tc.wantModified {
				t.Fatalf("modified = %v, want %v", modified, tc.wantModified)
			}
			if !tc.wantModified && !bytes.Equal(out, orig) {
				t.Fatalf("unmodified payload altered: got %q, want %q", string(out), string(orig))
			}
			if tc.checkPayload != nil {
				tc.checkPayload(t, out)
			}
		})
	}
}

func TestInjectOpenAIStreamUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "invalid json", body: `{broken`},
		{name: "non object json", body: `[{"stream":true}]`},
		{name: "non boolean stream", body: `{"stream":"true"}`},
		{name: "non object stream_options", body: `{"stream":true,"stream_options":"invalid"}`},
		{name: "non boolean include_usage", body: `{"stream":true,"stream_options":{"include_usage":"yes"}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := InjectOpenAIStreamUsage("/v1/chat/completions", []byte(tc.body)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestProviderForProtocol(t *testing.T) {
	for proto, want := range map[config.ProviderProtocol]struct {
		p  Provider
		ep Endpoint
	}{
		config.ProviderProtocolAnthropic:       {ProviderAnthropic, EndpointAnthropicMessages},
		config.ProviderProtocolOpenAIChat:      {ProviderOpenAI, EndpointOpenAIChatCompletions},
		config.ProviderProtocolOpenAIResponses: {ProviderOpenAI, EndpointOpenAIResponses},
		config.ProviderProtocolGoogle:          {ProviderGoogle, EndpointGoogleGenerateContent},
	} {
		if p, ep, err := ProviderForProtocol(proto); err != nil || p != want.p || ep != want.ep {
			t.Errorf("ProviderForProtocol(%q) = (%q,%q,%v)", proto, p, ep, err)
		}
	}
	if _, _, err := ProviderForProtocol("bogus"); !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("expected ErrUnsupportedProvider, got %v", err)
	}
}
