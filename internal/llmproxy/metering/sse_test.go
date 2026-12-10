package metering

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

func TestEndpointForPath(t *testing.T) {
	tests := []struct {
		path         string
		wantProvider Provider
		wantEndpoint Endpoint
		wantOK       bool
	}{
		{"/v1/messages", ProviderAnthropic, EndpointAnthropicMessages, true},
		{"/v1/chat/completions", ProviderOpenAI, EndpointOpenAIChatCompletions, true},
		{"/v1/chat/completions/", ProviderOpenAI, EndpointOpenAIChatCompletions, true},
		{"/v1/responses", ProviderOpenAI, EndpointOpenAIResponses, true},
		{"/v1beta/models/gemini-2.5-flash:generateContent", ProviderGoogle, EndpointGoogleGenerateContent, true},
		{"/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", ProviderGoogle, EndpointGoogleGenerateContent, true},
		{"/v1/files", "", "", false},
		{"/v1/batches", "", "", false},
		{"/v1/../v1/messages", "", "", false},
		{"/v1//messages", "", "", false},
		{"/v1/%2e%2e/v1/messages", "", "", false},
		{"/v1beta/models/gemini/extra:generateContent", "", "", false},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			p, ep, ok := EndpointForPath(tc.path)
			if ok != tc.wantOK || p != tc.wantProvider || ep != tc.wantEndpoint {
				t.Fatalf("EndpointForPath(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.path, p, ep, ok, tc.wantProvider, tc.wantEndpoint, tc.wantOK)
			}
		})
	}
}

func TestEstimateTokensFromBytes(t *testing.T) {
	tests := []struct {
		deltaBytes int64
		want       int64
	}{
		{-5, 0},
		{0, 0},
		{1, 1},
		{4, 1},
		{5, 2},
		{8, 2},
		{9, 3},
		{18, 5},
	}

	for _, tc := range tests {
		if got := EstimateTokensFromBytes(tc.deltaBytes); got != tc.want {
			t.Errorf("EstimateTokensFromBytes(%d) = %d, want %d", tc.deltaBytes, got, tc.want)
		}
	}
}

func TestExtractResponseJSON(t *testing.T) {
	tests := []struct {
		name      string
		provider  Provider
		endpoint  Endpoint
		body      string
		wantRaw   RawUsage
		wantNorm  core.LLMUsage
		wantFin   string
		wantModel string
		wantBytes int64
		wantErr   bool
	}{
		{
			name:     "anthropic messages non-streaming json",
			provider: ProviderAnthropic,
			endpoint: EndpointAnthropicMessages,
			body: `{
				"id":"msg_1",
				"type":"message",
				"model":"claude-opus-4-6",
				"stop_reason":"end_turn",
				"usage":{
					"input_tokens":150,
					"cache_creation_input_tokens":300,
					"cache_read_input_tokens":1200,
					"output_tokens":85
				}
			}`,
			wantRaw: RawUsage{
				InputTokens:      150,
				OutputTokens:     85,
				CacheReadTokens:  1200,
				CacheWriteTokens: 300,
			},
			wantNorm: core.LLMUsage{
				InputTokens:      150,
				OutputTokens:     85,
				CacheReadTokens:  1200,
				CacheWriteTokens: 300,
			},
			wantFin:   "end_turn",
			wantModel: "claude-opus-4-6",
		},
		{
			name:     "openai chat completions subtracts cache_read and ignores reasoning double count",
			provider: ProviderOpenAI,
			endpoint: EndpointOpenAIChatCompletions,
			body: `{
				"id":"chatcmpl-1",
				"object":"chat.completion",
				"model":"gpt-5.2",
				"choices":[{"index":0,"finish_reason":"stop"}],
				"usage":{
					"prompt_tokens":1000,
					"completion_tokens":200,
					"prompt_tokens_details":{"cached_tokens":750},
					"completion_tokens_details":{"reasoning_tokens":80}
				}
			}`,
			wantRaw: RawUsage{
				InputTokens:     1000,
				OutputTokens:    200,
				CacheReadTokens: 750,
				ThoughtsTokens:  80,
			},
			wantNorm: core.LLMUsage{
				InputTokens:     250,
				OutputTokens:    200,
				CacheReadTokens: 750,
			},
			wantFin:   "stop",
			wantModel: "gpt-5.2",
		},
		{
			name:     "openai responses completed auto-detected",
			provider: ProviderOpenAI,
			endpoint: EndpointAuto,
			body: `{
				"id":"resp_1",
				"object":"response",
				"status":"completed",
				"model":"gpt-5.2",
				"output":[{"type":"message"}],
				"usage":{
					"input_tokens":900,
					"input_tokens_details":{"cached_tokens":600},
					"output_tokens":140,
					"output_tokens_details":{"reasoning_tokens":50}
				}
			}`,
			wantRaw: RawUsage{
				InputTokens:     900,
				OutputTokens:    140,
				CacheReadTokens: 600,
				ThoughtsTokens:  50,
			},
			wantNorm: core.LLMUsage{
				InputTokens:     300,
				OutputTokens:    140,
				CacheReadTokens: 600,
			},
			wantFin:   "completed",
			wantModel: "gpt-5.2",
		},
		{
			name:     "openai responses incomplete preserves usage",
			provider: ProviderOpenAI,
			endpoint: EndpointOpenAIResponses,
			body: `{
				"id":"resp_2",
				"object":"response",
				"status":"incomplete",
				"model":"gpt-5.2",
				"usage":{
					"input_tokens":500,
					"input_tokens_details":{"cached_tokens":100},
					"output_tokens":95,
					"output_tokens_details":{"reasoning_tokens":25}
				}
			}`,
			wantRaw: RawUsage{
				InputTokens:     500,
				OutputTokens:    95,
				CacheReadTokens: 100,
				ThoughtsTokens:  25,
			},
			wantNorm: core.LLMUsage{
				InputTokens:     400,
				OutputTokens:    95,
				CacheReadTokens: 100,
			},
			wantFin:   "incomplete",
			wantModel: "gpt-5.2",
		},
		{
			name:     "google gemini generateContent adds thoughtsTokenCount and subtracts cached",
			provider: ProviderGoogle,
			endpoint: EndpointGoogleGenerateContent,
			body: `{
				"candidates":[{"content":{"parts":[{"text":"Done."}]},"finishReason":"STOP"}],
				"usageMetadata":{
					"promptTokenCount":800,
					"candidatesTokenCount":60,
					"cachedContentTokenCount":500,
					"thoughtsTokenCount":40
				},
				"modelVersion":"gemini-2.5-flash"
			}`,
			wantRaw: RawUsage{
				InputTokens:     800,
				OutputTokens:    60,
				CacheReadTokens: 500,
				ThoughtsTokens:  40,
			},
			wantNorm: core.LLMUsage{
				InputTokens:     300,
				OutputTokens:    100,
				CacheReadTokens: 500,
			},
			wantFin:   "STOP",
			wantModel: "gemini-2.5-flash",
			wantBytes: 5,
		},
		{
			name:     "google gemini streamGenerateContent non-sse json array",
			provider: ProviderGoogle,
			endpoint: EndpointGoogleGenerateContent,
			body: `[
				{"candidates":[{"content":{"parts":[{"text":"Hello "}]}}]},
				{"candidates":[{"content":{"parts":[{"text":"world"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":12,"cachedContentTokenCount":20,"thoughtsTokenCount":8},"modelVersion":"gemini-2.5-flash"}
			]`,
			wantRaw: RawUsage{
				InputTokens:     120,
				OutputTokens:    12,
				CacheReadTokens: 20,
				ThoughtsTokens:  8,
			},
			wantNorm: core.LLMUsage{
				InputTokens:     100,
				OutputTokens:    20,
				CacheReadTokens: 20,
			},
			wantFin:   "STOP",
			wantModel: "gemini-2.5-flash",
			wantBytes: 11,
		},
		{
			name:     "unsupported provider fails",
			provider: Provider("cohere"),
			body:     `{}`,
			wantErr:  true,
		},
		{
			name:     "empty body fails",
			provider: ProviderAnthropic,
			body:     "   ",
			wantErr:  true,
		},
		{
			name:     "anthropic missing usage fails",
			provider: ProviderAnthropic,
			body:     `{"id":"msg_1"}`,
			wantErr:  true,
		},
		{
			name:     "openai missing usage fails",
			provider: ProviderOpenAI,
			body:     `{"id":"chat_1","usage":null}`,
			wantErr:  true,
		},
		{
			name:     "google missing usageMetadata fails",
			provider: ProviderGoogle,
			body:     `{"candidates":[]}`,
			wantErr:  true,
		},
		{
			name:     "invalid json fails",
			provider: ProviderGoogle,
			body:     `{bad`,
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractResponseJSON(tc.provider, tc.endpoint, []byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertRawUsageEqual(t, got.Raw, tc.wantRaw)
			assertUsageEqual(t, got.Normalized, tc.wantNorm)
			if got.FinishReason != tc.wantFin {
				t.Errorf("FinishReason = %q, want %q", got.FinishReason, tc.wantFin)
			}
			if got.Model != tc.wantModel {
				t.Errorf("Model = %q, want %q", got.Model, tc.wantModel)
			}
			if got.DecodedDeltaBytes != tc.wantBytes {
				t.Errorf("DecodedDeltaBytes = %d, want %d", got.DecodedDeltaBytes, tc.wantBytes)
			}
			if !got.SawFinalUsage || got.EstimatedOutput {
				t.Errorf("unexpected flags: SawFinalUsage=%v EstimatedOutput=%v", got.SawFinalUsage, got.EstimatedOutput)
			}
		})
	}
}

func TestStreamExtractorAnthropic(t *testing.T) {
	fullStream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-4-6","usage":{"input_tokens":100,"cache_creation_input_tokens":200,"cache_read_input_tokens":500,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hi\n\"ok\"\u003e"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":0,"output_tokens":42}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	abortedAfterStart := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_2","model":"claude-sonnet-4-6","usage":{"input_tokens":250,"cache_creation_input_tokens":100,"cache_read_input_tokens":900,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`, // 5 bytes
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello world"}}`, // 11 bytes
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}`, // 2 bytes
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"trun`, // truncated mid-line on TCP abort
	}, "\n")

	abortedZeroDeltas := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"model":"claude-haiku-4-5","usage":{"input_tokens":77,"cache_read_input_tokens":33,"cache_creation_input_tokens":0,"output_tokens":1}}}`,
		"",
		"",
	}, "\n")

	abortedAfterFinal := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"model":"claude-opus-4-6","usage":{"input_tokens":50,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":19}}`,
		"",
		"",
	}, "\n")

	tests := []struct {
		name      string
		payload   string
		aborted   bool
		wantNorm  core.LLMUsage
		wantBytes int64
		wantStart bool
		wantFinal bool
		wantEst   bool
		wantFin   string
		wantModel string
	}{
		{
			name:      "complete stream combines message_start, deltas, and message_delta without overwriting input with 0",
			payload:   fullStream,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 100, OutputTokens: 42, CacheReadTokens: 500, CacheWriteTokens: 200},
			wantBytes: 4 + 8 + 7, // "plan" (4) + "hi\n\"ok\">" (8) + "{\"a\":1}" (7)
			wantStart: true,
			wantFinal: true,
			wantEst:   false,
			wantFin:   "end_turn",
			wantModel: "claude-opus-4-6",
		},
		{
			name:      "aborted mid-stream preserves message_start input/cache and estimates ceil(decodedBytes/4)",
			payload:   abortedAfterStart,
			aborted:   true,
			wantNorm:  core.LLMUsage{InputTokens: 250, OutputTokens: 5, CacheReadTokens: 900, CacheWriteTokens: 100}, // (18+3)/4 = 5
			wantBytes: 18,
			wantStart: true,
			wantFinal: false,
			wantEst:   true,
			wantModel: "claude-sonnet-4-6",
		},
		{
			name:      "aborted immediately after message_start with zero deltas estimates 0 output not dummy 1",
			payload:   abortedZeroDeltas,
			aborted:   true,
			wantNorm:  core.LLMUsage{InputTokens: 77, OutputTokens: 0, CacheReadTokens: 33},
			wantBytes: 0,
			wantStart: true,
			wantFinal: false,
			wantEst:   true,
			wantModel: "claude-haiku-4-5",
		},
		{
			name:      "aborted after message_delta keeps authoritative usage",
			payload:   abortedAfterFinal,
			aborted:   true,
			wantNorm:  core.LLMUsage{InputTokens: 50, OutputTokens: 19},
			wantBytes: 2,
			wantStart: true,
			wantFinal: true,
			wantEst:   false,
			wantFin:   "end_turn",
			wantModel: "claude-opus-4-6",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ext, err := NewStreamExtractor(ProviderAnthropic, EndpointAnthropicMessages)
			if err != nil {
				t.Fatalf("NewStreamExtractor: %v", err)
			}
			if err := ext.Feed([]byte(tc.payload)); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			res := ext.Finalize(tc.aborted)
			assertUsageEqual(t, res.Normalized, tc.wantNorm)
			if res.DecodedDeltaBytes != tc.wantBytes {
				t.Errorf("DecodedDeltaBytes = %d, want %d", res.DecodedDeltaBytes, tc.wantBytes)
			}
			if res.SawMessageStart != tc.wantStart {
				t.Errorf("SawMessageStart = %v, want %v", res.SawMessageStart, tc.wantStart)
			}
			if res.SawFinalUsage != tc.wantFinal {
				t.Errorf("SawFinalUsage = %v, want %v", res.SawFinalUsage, tc.wantFinal)
			}
			if res.EstimatedOutput != tc.wantEst {
				t.Errorf("EstimatedOutput = %v, want %v", res.EstimatedOutput, tc.wantEst)
			}
			if res.FinishReason != tc.wantFin {
				t.Errorf("FinishReason = %q, want %q", res.FinishReason, tc.wantFin)
			}
			if res.Model != tc.wantModel {
				t.Errorf("Model = %q, want %q", res.Model, tc.wantModel)
			}
		})
	}
}

func TestStreamExtractorOpenAIChatAndResponses(t *testing.T) {
	chatComplete := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5.2","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}],"usage":null}`,
		"",
		`data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5.2","choices":[{"index":0,"delta":{"content":"world!"},"finish_reason":"stop"}],"usage":null}`,
		"",
		`data: {"id":"c1","object":"chat.completion.chunk","model":"gpt-5.2","choices":[],"usage":{"prompt_tokens":600,"completion_tokens":35,"prompt_tokens_details":{"cached_tokens":450},"completion_tokens_details":{"reasoning_tokens":10}}}`,
		"",
		`data: [DONE]`,
		"",
		"",
	}, "\n")

	chatAborted := strings.Join([]string{
		`data: {"id":"c2","object":"chat.completion.chunk","model":"gpt-5.2","choices":[{"index":0,"delta":{"content":"123456789"}}]}`, // 9 bytes -> ceil(9/4)=3
		"",
		"",
	}, "\n")

	responsesCompleted := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"r1","model":"gpt-5.2","status":"in_progress"}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Alpha "}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Beta"}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"r1","model":"gpt-5.2","status":"completed","usage":{"input_tokens":400,"input_tokens_details":{"cached_tokens":150},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}}}`,
		"",
		"",
	}, "\n")

	responsesIncomplete := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Partial answer"}`,
		"",
		"event: response.incomplete",
		`data: {"type":"response.incomplete","response":{"id":"r2","model":"gpt-5.2","status":"incomplete","usage":{"input_tokens":500,"input_tokens_details":{"cached_tokens":200},"output_tokens":64,"output_tokens_details":{"reasoning_tokens":32}}}}`,
		"",
		"",
	}, "\n")

	responsesAborted := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Aborted text!"}`, // 13 bytes -> ceil(13/4)=4
		"",
		"",
	}, "\n")

	tests := []struct {
		name      string
		endpoint  Endpoint
		payload   string
		aborted   bool
		wantNorm  core.LLMUsage
		wantBytes int64
		wantFinal bool
		wantEst   bool
		wantFin   string
	}{
		{
			name:      "chat completions complete auto-detected",
			endpoint:  EndpointAuto,
			payload:   chatComplete,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 150, OutputTokens: 35, CacheReadTokens: 450},
			wantBytes: 12,
			wantFinal: true,
			wantEst:   false,
			wantFin:   "stop",
		},
		{
			name:      "chat completions aborted estimates output from delta content only",
			endpoint:  EndpointOpenAIChatCompletions,
			payload:   chatAborted,
			aborted:   true,
			wantNorm:  core.LLMUsage{OutputTokens: 3},
			wantBytes: 9,
			wantFinal: false,
			wantEst:   true,
		},
		{
			name:      "responses completed auto-detected",
			endpoint:  EndpointAuto,
			payload:   responsesCompleted,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 250, OutputTokens: 30, CacheReadTokens: 150},
			wantBytes: 10,
			wantFinal: true,
			wantEst:   false,
			wantFin:   "completed",
		},
		{
			name:      "responses incomplete captures usage",
			endpoint:  EndpointOpenAIResponses,
			payload:   responsesIncomplete,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 300, OutputTokens: 64, CacheReadTokens: 200},
			wantBytes: 14,
			wantFinal: true,
			wantEst:   false,
			wantFin:   "incomplete",
		},
		{
			name:      "responses aborted before terminal event estimates output",
			endpoint:  EndpointOpenAIResponses,
			payload:   responsesAborted,
			aborted:   true,
			wantNorm:  core.LLMUsage{OutputTokens: 4},
			wantBytes: 13,
			wantFinal: false,
			wantEst:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ext, err := NewStreamExtractor(ProviderOpenAI, tc.endpoint)
			if err != nil {
				t.Fatalf("NewStreamExtractor: %v", err)
			}
			if err := ext.Feed([]byte(tc.payload)); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			res := ext.Finalize(tc.aborted)
			assertUsageEqual(t, res.Normalized, tc.wantNorm)
			if res.DecodedDeltaBytes != tc.wantBytes {
				t.Errorf("DecodedDeltaBytes = %d, want %d", res.DecodedDeltaBytes, tc.wantBytes)
			}
			if res.SawFinalUsage != tc.wantFinal {
				t.Errorf("SawFinalUsage = %v, want %v", res.SawFinalUsage, tc.wantFinal)
			}
			if res.EstimatedOutput != tc.wantEst {
				t.Errorf("EstimatedOutput = %v, want %v", res.EstimatedOutput, tc.wantEst)
			}
			if res.FinishReason != tc.wantFin {
				t.Errorf("FinishReason = %q, want %q", res.FinishReason, tc.wantFin)
			}
		})
	}
}

func TestStreamExtractorGoogleGemini(t *testing.T) {
	completeWithFinish := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"First "}]}}],"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":3,"cachedContentTokenCount":300,"thoughtsTokenCount":10},"modelVersion":"gemini-2.5-flash"}`,
		"",
		`data: {"candidates":[{"content":{"parts":[{"text":"second"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":25,"cachedContentTokenCount":300,"thoughtsTokenCount":15},"modelVersion":"gemini-2.5-flash"}`,
		"",
		"",
	}, "\n")

	completeNoFinish := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"OK"}]}}],"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":12,"cachedContentTokenCount":50,"thoughtsTokenCount":8}}`,
		"",
		"",
	}, "\n")

	abortedMidStream := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"Start "}]}}],"usageMetadata":{"promptTokenCount":400,"candidatesTokenCount":0,"cachedContentTokenCount":150,"thoughtsTokenCount":0}}`,
		"",
		`data: {"candidates":[{"content":{"parts":[{"text":"more text!!"}]}}]}`, // total 17 bytes -> ceil(17/4) = 5
		"",
		"",
	}, "\n")

	tests := []struct {
		name      string
		payload   string
		aborted   bool
		wantNorm  core.LLMUsage
		wantBytes int64
		wantFinal bool
		wantEst   bool
	}{
		{
			name:      "complete stream adds thoughtsTokenCount and subtracts cached",
			payload:   completeWithFinish,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 200, OutputTokens: 40, CacheReadTokens: 300},
			wantBytes: 12,
			wantFinal: true,
			wantEst:   false,
		},
		{
			name:      "complete stream without finishReason still trusts usageMetadata",
			payload:   completeNoFinish,
			aborted:   false,
			wantNorm:  core.LLMUsage{InputTokens: 150, OutputTokens: 20, CacheReadTokens: 50},
			wantBytes: 2,
			wantFinal: true,
			wantEst:   false,
		},
		{
			name:      "aborted mid-stream preserves prompt/cache counts and estimates output",
			payload:   abortedMidStream,
			aborted:   true,
			wantNorm:  core.LLMUsage{InputTokens: 250, OutputTokens: 5, CacheReadTokens: 150},
			wantBytes: 17,
			wantFinal: false,
			wantEst:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ext, err := NewStreamExtractor(ProviderGoogle, EndpointGoogleGenerateContent)
			if err != nil {
				t.Fatalf("NewStreamExtractor: %v", err)
			}
			if err := ext.Feed([]byte(tc.payload)); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			res := ext.Finalize(tc.aborted)
			assertUsageEqual(t, res.Normalized, tc.wantNorm)
			if res.DecodedDeltaBytes != tc.wantBytes {
				t.Errorf("DecodedDeltaBytes = %d, want %d", res.DecodedDeltaBytes, tc.wantBytes)
			}
			if res.SawFinalUsage != tc.wantFinal {
				t.Errorf("SawFinalUsage = %v, want %v", res.SawFinalUsage, tc.wantFinal)
			}
			if res.EstimatedOutput != tc.wantEst {
				t.Errorf("EstimatedOutput = %v, want %v", res.EstimatedOutput, tc.wantEst)
			}
		})
	}
}

func TestStreamExtractorChunkSplitsAndCRLFMultiWriter(t *testing.T) {
	// Stream using CRLF, SSE comment, multi-line data field, and no final trailing newline.
	stream := ": keepalive\r\n" +
		"event: response.output_text.delta\r\n" +
		"data: {\"type\":\"response.output_text.delta\",\r\n" +
		"data: \"delta\":\"12345\"}\r\n" +
		"\r\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":50,\"output_tokens\":2}}}"

	ext, err := NewStreamExtractor(ProviderOpenAI, EndpointAuto)
	if err != nil {
		t.Fatalf("NewStreamExtractor: %v", err)
	}

	// Feed 1 byte at a time so CRLF and JSON lines split across every boundary.
	var downstream bytes.Buffer
	mw := io.MultiWriter(&downstream, ext)
	for i := 0; i < len(stream); i++ {
		if _, err := mw.Write([]byte{stream[i]}); err != nil {
			t.Fatalf("MultiWriter.Write byte %d: %v", i, err)
		}
	}

	if downstream.String() != stream {
		t.Fatal("downstream copy altered")
	}
	if errs := ext.ParseErrors(); len(errs) > 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}
	res := ext.Finalize(false)
	assertUsageEqual(t, res.Normalized, core.LLMUsage{InputTokens: 50, OutputTokens: 2})
	if res.DecodedDeltaBytes != 5 || !res.SawFinalUsage || res.EstimatedOutput {
		t.Fatalf("unexpected extraction result: %+v", res)
	}
}

func TestStreamExtractorMalformedEventsAndUnsupportedProvider(t *testing.T) {
	if _, err := NewStreamExtractor(Provider("invalid"), EndpointAuto); !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("expected ErrUnsupportedProvider, got %v", err)
	}

	badExt, err := NewStreamExtractor(ProviderAnthropic, EndpointAnthropicMessages)
	if err != nil {
		t.Fatalf("NewStreamExtractor: %v", err)
	}
	if err := badExt.FeedEvent("content_block_delta", "{not-json"); err == nil {
		t.Fatal("expected FeedEvent error on invalid json")
	}
	n, err := badExt.Write([]byte("data: {broken\n\n"))
	if err != nil || n != len("data: {broken\n\n") {
		t.Fatalf("Write should not break MultiWriter, got (%d, %v)", n, err)
	}
	if len(badExt.ParseErrors()) <= 0 {
		t.Fatal("expected ParseErrors to record malformed SSE json from Write")
	}
}
