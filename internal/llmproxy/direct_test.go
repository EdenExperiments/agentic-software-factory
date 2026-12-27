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
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type directBudgetSpy struct {
	mu            sync.Mutex
	reserveAllow  bool
	reserveErr    error
	settleErr     error
	lastReserve   core.BudgetReserveRequest
	reserveCalls  int
	settled       []core.BudgetSettleRequest
	released      []releasedHold
	settleCtxErr  error
	releaseCtxErr error
}

type releasedHold struct {
	reservationID string
	claimEpoch    int64
}

func (b *directBudgetSpy) CanReserve(_ context.Context, _ core.BudgetReserveRequest) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reserveAllow, b.reserveErr
}

func (b *directBudgetSpy) Reserve(_ context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserveCalls++
	b.lastReserve = req
	if b.reserveErr != nil {
		return core.BudgetReserveResult{}, b.reserveErr
	}
	if !b.reserveAllow {
		return core.BudgetReserveResult{Allowed: false, Reason: "task_cap_exceeded"}, nil
	}
	return core.BudgetReserveResult{
		ReservationID: "res-" + req.RunID,
		Allowed:       true,
		Reason:        "ok",
	}, nil
}

func (b *directBudgetSpy) Settle(ctx context.Context, req core.BudgetSettleRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settleCtxErr = ctx.Err()
	if b.settleErr != nil {
		return b.settleErr
	}
	b.settled = append(b.settled, req)
	return nil
}

func (b *directBudgetSpy) Release(ctx context.Context, reservationID string, claimEpoch int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releaseCtxErr = ctx.Err()
	b.released = append(b.released, releasedHold{reservationID: reservationID, claimEpoch: claimEpoch})
	return nil
}

func (b *directBudgetSpy) snapshot() (reserveCalls int, lastReq core.BudgetReserveRequest, settled []core.BudgetSettleRequest, released []releasedHold, settleCtxErr, releaseCtxErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	settledCopy := append([]core.BudgetSettleRequest(nil), b.settled...)
	releasedCopy := append([]releasedHold(nil), b.released...)
	return b.reserveCalls, b.lastReserve, settledCopy, releasedCopy, b.settleCtxErr, b.releaseCtxErr
}

func TestDirectCompletionAnthropicStreamingHeadersAndCaching(t *testing.T) {
	headersReceived := make(chan struct{})
	bodyCanProceed := make(chan struct{})

	var mu sync.Mutex
	var capturedPath, capturedAPIKey, capturedAnthVer, capturedBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedPath = r.URL.Path
		capturedAPIKey = r.Header.Get("x-api-key")
		capturedAnthVer = r.Header.Get("anthropic-version")
		capturedBody = string(body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-bodyCanProceed:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"cache_read_input_tokens":5000,"cache_creation_input_tokens":2000,"output_tokens":1}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"{\"decision\":\"approve\","}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"\"score\":95}"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":100}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
			"",
		}, "\n"))
	}))
	defer upstream.Close()

	budget := &directBudgetSpy{reserveAllow: true}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			// Single-provider only: no OpenAI or Google dummy keys required.
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Models: config.ModelsConfig{
			Aliases: map[string]string{"standard": "anthropic/claude-sonnet-4-6"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}

	var port core.LLMCompletionPort = client
	resp, err := port.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "standard",
		SystemPrompt:      "shared reviewer system prompt",
		StaticPrefix:      "canonical repo map and diff bundle",
		UserPrompt:        "apply correctness lens",
		JSONSchema:        json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string"}}}`),
		EnablePromptCache: true,
		RunID:             "direct-anth-1",
		RepoFullName:      "org/repo",
		TaskKey:           "org/repo#1",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        7,
		OnHeadersReady: func() {
			close(headersReceived)
			close(bodyCanProceed)
		},
	})
	if err != nil {
		t.Fatalf("CompleteJSON: %v", err)
	}
	<-headersReceived

	mu.Lock()
	assertStrEq(t, "anthropic path", capturedPath, "/v1/messages")
	assertStrEq(t, "anthropic x-api-key", capturedAPIKey, "dummy_anth")
	assertStrEq(t, "anthropic-version", capturedAnthVer, anthropicAPIVersion)
	reqBodyStr := capturedBody
	mu.Unlock()

	assertAnthropicCachedPayload(t, reqBodyStr)
	assertAnthropicCompletionResponse(t, resp, budget)
}

func assertAnthropicCachedPayload(t *testing.T, reqBodyStr string) {
	t.Helper()
	if count := strings.Count(reqBodyStr, `"cache_control"`); count != 1 {
		t.Fatalf("expected exactly 1 cache_control breakpoint, got %d in %s", count, reqBodyStr)
	}
	var parsedReq struct {
		Stream       bool   `json:"stream"`
		System       string `json:"system"`
		OutputConfig struct {
			Format struct {
				Type   string          `json:"type"`
				Schema json.RawMessage `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string            `json:"type"`
				Text         string            `json:"text"`
				CacheControl map[string]string `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(reqBodyStr), &parsedReq); err != nil {
		t.Fatalf("unmarshal anthropic payload: %v", err)
	}
	if !parsedReq.Stream {
		t.Fatal("expected stream: true in anthropic payload")
	}
	assertStrEq(t, "anthropic system", parsedReq.System, "shared reviewer system prompt")
	assertStrEq(t, "anthropic output_config.format.type", parsedReq.OutputConfig.Format.Type, "json_schema")
	if len(parsedReq.Messages) != 2 {
		t.Fatalf("expected 2 messages (static prefix + user prompt), got %d", len(parsedReq.Messages))
	}
	msg0 := parsedReq.Messages[0].Content[0]
	msg1 := parsedReq.Messages[1].Content[0]
	if msg0.Text != "canonical repo map and diff bundle" || msg0.CacheControl["type"] != "ephemeral" {
		t.Fatalf("unexpected messages[0]: %+v", parsedReq.Messages[0])
	}
	if msg1.Text != "apply correctness lens" || len(msg1.CacheControl) != 0 {
		t.Fatalf("unexpected messages[1]: %+v", parsedReq.Messages[1])
	}
}

func assertAnthropicCompletionResponse(t *testing.T, resp core.LLMCompletionResponse, budget *directBudgetSpy) {
	t.Helper()
	if !resp.CacheApplied || resp.Aborted {
		t.Fatalf("unexpected flags: CacheApplied=%v Aborted=%v", resp.CacheApplied, resp.Aborted)
	}
	assertStrEq(t, "response provider", resp.Provider, "anthropic")
	assertStrEq(t, "response model", resp.Model, "claude-sonnet-4-6")
	assertStrEq(t, "finish reason", resp.FinishReason, "end_turn")
	assertStrEq(t, "raw json", string(resp.RawJSON), `{"decision":"approve","score":95}`)

	assertUsageCounts(t, resp.Usage, core.LLMUsage{
		InputTokens:      1000,
		OutputTokens:     100,
		CacheReadTokens:  5000,
		CacheWriteTokens: 2000,
	})
	assertNearUSD(t, resp.Usage.CostUSD, 0.0135)

	resCalls, lastRes, settled, released, _, _ := budget.snapshot()
	if resCalls != 1 || lastRes.RunID != "direct-anth-1" || lastRes.ClaimEpoch != 7 || lastRes.Pool != core.BudgetPoolFactory {
		t.Fatalf("unexpected reserve call: calls=%d req=%+v", resCalls, lastRes)
	}
	assertSingleSettle(t, settled, released, "res-direct-anth-1", 7, 0.0135)
}

func assertSingleSettle(t *testing.T, settled []core.BudgetSettleRequest, released []releasedHold, wantResID string, wantEpoch int64, wantUSD float64) {
	t.Helper()
	if len(settled) != 1 || len(released) != 0 {
		t.Fatalf("expected 1 settle and 0 releases, got settled=%d released=%d", len(settled), len(released))
	}
	if settled[0].ClaimEpoch != wantEpoch || settled[0].ReservationID != wantResID {
		t.Fatalf("unexpected settle req: %+v", settled[0])
	}
	assertNearUSD(t, settled[0].ActualUSD, wantUSD)
}

func TestDirectCompletionOpenAIResponsesAndChatCompletions(t *testing.T) {
	var mu sync.Mutex
	var reqBodies, reqPaths, authHeaders []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqBodies = append(reqBodies, string(body))
		reqPaths = append(reqPaths, r.URL.Path)
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: response.output_text.delta",
				`data: {"type":"response.output_text.delta","delta":"{\"findings\":[]}"}`,
				"",
				"event: response.completed",
				`data: {"type":"response.completed","response":{"model":"gpt-5.2","status":"completed","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":800},"output_tokens":200,"output_tokens_details":{"reasoning_tokens":50}}}}`,
				"",
				"",
			}, "\n"))
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"model":"gpt-5.2","choices":[{"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}`,
			"",
			`data: {"model":"gpt-5.2","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":600}}}`,
			"",
			`data: [DONE]`,
			"",
			"",
		}, "\n"))
	}))
	defer upstream.Close()

	resA := runOpenAIResponsesCases(t, upstream.URL)
	resChat := runOpenAIChatCase(t, upstream.URL)

	mu.Lock()
	paths := append([]string(nil), reqPaths...)
	bodies := append([]string(nil), reqBodies...)
	auths := append([]string(nil), authHeaders...)
	mu.Unlock()

	if len(paths) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(paths))
	}
	assertStrEq(t, "responses path", paths[0], "/v1/responses")
	assertStrEq(t, "chat path", paths[3], "/v1/chat/completions")
	assertStrEq(t, "openai Bearer", auths[0], "Bearer dummy_oai")

	assertOpenAIPayloads(t, bodies)
	assertOpenAIResponsesResult(t, resA, resChat)
}

func runOpenAIResponsesCases(t *testing.T, baseURL string) core.LLMCompletionResponse {
	t.Helper()
	respClient, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderOpenAI: {BaseURL: baseURL + "/v1", APIKey: "dummy_oai"},
		},
		Models: config.ModelsConfig{
			Aliases: map[string]string{"critic_alt": "openai/gpt-5.2"},
		},
		Pricing: testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient responses: %v", err)
	}

	resA, err := respClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "critic_alt",
		SystemPrompt:      "critic sys",
		StaticPrefix:      "bundle-sha-abc",
		UserPrompt:        "dedup findings",
		JSONSchema:        json.RawMessage(`{"type":"object"}`),
		EnablePromptCache: true,
	})
	if err != nil {
		t.Fatalf("CompleteJSON responses A: %v", err)
	}
	if _, err := respClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "critic_alt",
		SystemPrompt:      "critic sys",
		StaticPrefix:      "bundle-sha-abc",
		UserPrompt:        "different user prompt",
		EnablePromptCache: true,
	}); err != nil {
		t.Fatalf("CompleteJSON responses B: %v", err)
	}
	if _, err := respClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "openai/gpt-5.2",
		SystemPrompt:      "critic sys",
		StaticPrefix:      "bundle-sha-abc",
		UserPrompt:        "explicit key",
		CacheKey:          "repo-sha123-explicit",
		EnablePromptCache: true,
	}); err != nil {
		t.Fatalf("CompleteJSON responses C: %v", err)
	}
	return resA
}

func runOpenAIChatCase(t *testing.T, baseURL string) core.LLMCompletionResponse {
	t.Helper()
	chatClient, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderOpenAI: {BaseURL: baseURL + "/v1", APIKey: "dummy_oai"},
		},
		OpenAIEndpoint: metering.EndpointOpenAIChatCompletions,
		Pricing:        testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient chat: %v", err)
	}
	resChat, err := chatClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "openai/gpt-5.2",
		SystemPrompt:      "chat sys",
		StaticPrefix:      "static ctx",
		UserPrompt:        "json please",
		JSONSchema:        json.RawMessage(`{"type":"object"}`),
		EnablePromptCache: true,
	})
	if err != nil {
		t.Fatalf("CompleteJSON chat: %v", err)
	}
	return resChat
}

func assertOpenAIPayloads(t *testing.T, bodies []string) {
	t.Helper()
	var payA, payB, payC struct {
		Stream         bool   `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
		Text           struct {
			Format struct {
				Type   string          `json:"type"`
				Strict bool            `json:"strict"`
				Schema json.RawMessage `json:"schema"`
			} `json:"format"`
		} `json:"text"`
	}
	_ = json.Unmarshal([]byte(bodies[0]), &payA)
	_ = json.Unmarshal([]byte(bodies[1]), &payB)
	_ = json.Unmarshal([]byte(bodies[2]), &payC)

	if !payA.Stream || payA.PromptCacheKey == "" || payA.PromptCacheKey != payB.PromptCacheKey {
		t.Fatalf("expected matching deterministic prompt_cache_key, got A=%q B=%q", payA.PromptCacheKey, payB.PromptCacheKey)
	}
	assertStrEq(t, "explicit cache key", payC.PromptCacheKey, "repo-sha123-explicit")
	assertStrEq(t, "responses json_schema type", payA.Text.Format.Type, "json_schema")
	if !payA.Text.Format.Strict || len(payA.Text.Format.Schema) == 0 {
		t.Fatalf("expected strict schema in responses payload: %+v", payA.Text.Format)
	}

	var payChat struct {
		Stream        bool `json:"stream"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		PromptCacheKey string `json:"prompt_cache_key"`
		ResponseFormat struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	_ = json.Unmarshal([]byte(bodies[3]), &payChat)
	if !payChat.Stream || !payChat.StreamOptions.IncludeUsage || payChat.PromptCacheKey == "" {
		t.Fatalf("unexpected chat completions payload: %+v", payChat)
	}
	assertStrEq(t, "chat response_format.type", payChat.ResponseFormat.Type, "json_schema")
}

func assertOpenAIResponsesResult(t *testing.T, resA, resChat core.LLMCompletionResponse) {
	t.Helper()
	if !resA.CacheApplied || !resChat.CacheApplied {
		t.Fatalf("expected CacheApplied=true, got resp=%v chat=%v", resA.CacheApplied, resChat.CacheApplied)
	}
	assertStrEq(t, "responses raw json", string(resA.RawJSON), `{"findings":[]}`)
	assertUsageCounts(t, resA.Usage, core.LLMUsage{InputTokens: 200, OutputTokens: 200, CacheReadTokens: 800})
	assertNearUSD(t, resA.Usage.CostUSD, 0.003)
	assertStrEq(t, "chat raw json", string(resChat.RawJSON), `{"ok":true}`)
}

func TestDirectCompletionGoogleGeminiImplicitCaching(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotQuery, gotHeaderKey, gotBody string
	var cachedContentsHit atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "cachedContents") {
			cachedContentsHit.Store(true)
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeaderKey = r.Header.Get("x-goog-api-key")
		gotBody = string(b)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"candidates":[{"content":{"parts":[{"text":"internal reasoning","thought":true},{"text":"{\"status\":"}]}}],"modelVersion":"gemini-2.5-flash"}`,
			"",
			`data: {"candidates":[{"content":{"parts":[{"text":"\"ok\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":20,"cachedContentTokenCount":400,"thoughtsTokenCount":80},"modelVersion":"gemini-2.5-flash"}`,
			"",
			"",
		}, "\n"))
	}))
	defer upstream.Close()

	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderGoogle: {BaseURL: upstream.URL + "/v1beta", APIKey: "dummy_google_direct"},
		},
		Models: config.ModelsConfig{
			Aliases: map[string]string{"gemini_fast": "google/gemini-2.5-flash"},
		},
		Pricing: testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient google: %v", err)
	}

	resp, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:        "gemini_fast",
		SystemPrompt:      "gemini system",
		StaticPrefix:      "static repo bundle",
		UserPrompt:        "emit json",
		JSONSchema:        json.RawMessage(`{"type":"OBJECT","properties":{"status":{"type":"STRING"}}}`),
		EnablePromptCache: true,
	})
	if err != nil {
		t.Fatalf("CompleteJSON google: %v", err)
	}

	if cachedContentsHit.Load() {
		t.Fatal("must never call /v1beta/cachedContents")
	}
	assertStrEq(t, "gemini path", gotPath, "/v1beta/models/gemini-2.5-flash:streamGenerateContent")
	assertStrEq(t, "gemini query", gotQuery, "alt=sse")
	assertStrEq(t, "gemini key header", gotHeaderKey, "dummy_google_direct")

	var gemReq struct {
		GenerationConfig struct {
			ResponseMimeType string          `json:"responseMimeType"`
			ResponseSchema   json.RawMessage `json:"responseSchema"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal([]byte(gotBody), &gemReq); err != nil {
		t.Fatalf("unmarshal gemini request: %v", err)
	}
	assertStrEq(t, "gemini responseMimeType", gemReq.GenerationConfig.ResponseMimeType, "application/json")
	if len(gemReq.GenerationConfig.ResponseSchema) == 0 {
		t.Fatal("expected responseSchema in generationConfig")
	}

	if !resp.CacheApplied {
		t.Fatal("expected CacheApplied=true for Gemini implicit caching")
	}
	assertStrEq(t, "gemini raw json", string(resp.RawJSON), `{"status":"ok"}`)
	assertUsageCounts(t, resp.Usage, core.LLMUsage{InputTokens: 600, OutputTokens: 100, CacheReadTokens: 400})
	assertNearUSD(t, resp.Usage.CostUSD, 0.000165)
}

func TestDirectCompletionJSONFenceStrippingAndMalformedRejection(t *testing.T) {
	tests := []struct {
		name     string
		deltaTxt string
		wantJSON string
		wantErr  bool
	}{
		{
			name:     "plain json object",
			deltaTxt: `{"ok": true, "n": 1}`,
			wantJSON: `{"ok":true,"n":1}`,
		},
		{
			name:     "markdown json fence with embedded backticks in string",
			deltaTxt: "```json\n{\"fix\": \"use ```go\\ncode\\n```\"}\n```",
			wantJSON: "{\"fix\":\"use ```go\\ncode\\n```\"}",
		},
		{
			name:     "bare markdown fence without newline before close",
			deltaTxt: "```\n[1, 2, 3]```",
			wantJSON: `[1,2,3]`,
		},
		{
			name:     "malformed json rejected",
			deltaTxt: "```json\n{\"broken\": \n```",
			wantErr:  true,
		},
		{
			name:     "prose around json rejected",
			deltaTxt: "Here is the JSON: {\"ok\": true}",
			wantErr:  true,
		},
		{
			name:     "unclosed fence rejected",
			deltaTxt: "```json\n{\"ok\": true}",
			wantErr:  true,
		},
		{
			name:     "bare string primitive rejected",
			deltaTxt: `"just a string"`,
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runJSONExtractionCase(t, tc.deltaTxt, tc.wantJSON, tc.wantErr)
		})
	}
}

func runJSONExtractionCase(t *testing.T, deltaTxt, wantJSON string, wantErr bool) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		encodedDelta, _ := json.Marshal(deltaTxt)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-haiku-4-5\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":"+string(encodedDelta)+"}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
	}))
	defer upstream.Close()

	budget := &directBudgetSpy{reserveAllow: true}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}

	resp, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-haiku-4-5",
		UserPrompt: "return json",
	})
	if wantErr {
		if !errors.Is(err, ErrMalformedJSON) {
			t.Fatalf("expected ErrMalformedJSON, got err=%v resp=%+v", err, resp)
		}
		_, _, settled, released, _, _ := budget.snapshot()
		if len(settled) != 1 || len(released) != 0 {
			t.Fatalf("expected 1 settle on completed malformed response, got settled=%d released=%d", len(settled), len(released))
		}
		return
	}
	if err != nil {
		t.Fatalf("CompleteJSON unexpected error: %v", err)
	}
	assertStrEq(t, "RawJSON", string(resp.RawJSON), wantJSON)
}

func TestDirectCompletionBudgetExhaustionAndReleaseOnError(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer upstream.Close()

	exhaustedBudget := &directBudgetSpy{reserveAllow: false}
	client1, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Budget: exhaustedBudget,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}
	if _, err := client1.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6",
		UserPrompt: "hi",
		RunID:      "exhausted-1",
		ClaimEpoch: 3,
	}); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("expected ErrBudgetExhausted, got %v", err)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on budget exhaustion, got %d", upstreamHits.Load())
	}

	assertDirectReleaseOnUpstream429(t, upstream.URL)
}

func assertDirectReleaseOnUpstream429(t *testing.T, baseURL string) {
	t.Helper()
	releaseBudget := &directBudgetSpy{reserveAllow: true}
	client2, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: baseURL, APIKey: "dummy_anth"},
		},
		Budget: releaseBudget,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient 2: %v", err)
	}
	var readyCalled atomic.Bool
	_, err = client2.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias:     "anthropic/claude-sonnet-4-6",
		UserPrompt:     "hi",
		RunID:          "err-429",
		ClaimEpoch:     9,
		OnHeadersReady: func() { readyCalled.Store(true) },
	})
	var httpErr *DirectHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected DirectHTTPError 429, got %v", err)
	}
	if readyCalled.Load() {
		t.Fatal("OnHeadersReady must not be called on non-2xx responses")
	}
	_, _, settled, released, _, _ := releaseBudget.snapshot()
	if len(settled) != 0 || len(released) != 1 || released[0].reservationID != "res-err-429" || released[0].claimEpoch != 9 {
		t.Fatalf("expected 1 release with claimEpoch=9, got settled=%+v released=%+v", settled, released)
	}
}

func TestDirectCompletionMidStreamAbortEstimation(t *testing.T) {
	firstChunkRead := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":400,\"cache_read_input_tokens\":1000,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello world!!\"}}\n\n")
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer upstream.Close()

	budget := &directBudgetSpy{reserveAllow: true}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
		Budget:  budget,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp, err := client.CompleteJSON(ctx, core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6",
		UserPrompt: "stream abort",
		RunID:      "abort-1",
		ClaimEpoch: 11,
		OnHeadersReady: func() {
			close(firstChunkRead)
			go func() {
				time.Sleep(30 * time.Millisecond)
				cancel()
			}()
		},
	})
	<-firstChunkRead
	if err == nil || !resp.Aborted {
		t.Fatalf("expected error and Aborted=true on cancelled stream, got resp=%+v err=%v", resp, err)
	}
	assertUsageCounts(t, resp.Usage, core.LLMUsage{
		InputTokens:      400,
		OutputTokens:     4,
		CacheReadTokens:  1000,
		CacheWriteTokens: 200,
	})
	assertNearUSD(t, resp.Usage.CostUSD, 0.00231)

	_, _, settled, released, settleCtxErr, _ := budget.snapshot()
	if settleCtxErr != nil {
		t.Fatalf("expected non-cancelled settle ctx, got %v", settleCtxErr)
	}
	assertSingleSettle(t, settled, released, "res-abort-1", 11, 0.00231)
	assertTruncatedEOFStreamEstimation(t)
}

func assertTruncatedEOFStreamEstimation(t *testing.T) {
	t.Helper()
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-haiku-4-5\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"12345\"}}\n\n")
	}))
	defer truncSrv.Close()

	truncClient, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: truncSrv.URL, APIKey: "dummy_anth"},
		},
		Pricing: testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient trunc: %v", err)
	}
	truncResp, err := truncClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-haiku-4-5",
		UserPrompt: "truncated",
	})
	if err == nil || !truncResp.Aborted {
		t.Fatalf("expected error + Aborted=true on truncated stream, got resp=%+v err=%v", truncResp, err)
	}
	assertUsageCounts(t, truncResp.Usage, core.LLMUsage{InputTokens: 50, OutputTokens: 2})
}

func TestDirectCompletionModelAliasResolutionAndSingleProvider(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-4-6\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"{}\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
	}))
	defer upstream.Close()

	providers, err := ProvidersFromDaemonConfig(config.LLMProxyConfig{
		Providers: map[string]config.ProviderConfig{
			"anthropic": {BaseURL: upstream.URL, APIKeyEnv: "ANTH_KEY"},
			"openai":    {BaseURL: "https://api.openai.com/v1", APIKeyEnv: "ENV_B"},
			"google":    {BaseURL: "https://generativelanguage.googleapis.com", APIKeyEnv: "ENV_C"},
		},
	}, func(k string) string {
		if k == "ANTH_KEY" {
			return "dummy_single_provider_key"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("ProvidersFromDaemonConfig: %v", err)
	}

	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: providers,
		Models: config.ModelsConfig{
			Aliases: map[string]string{
				"frontier":   "anthropic/claude-opus-4-6",
				"critic_alt": "openai/gpt-5.2",
			},
			PricingUSDPer1M: map[string]config.ModelPricing{
				"anthropic/claude-opus-4-6": {Input: 15, Output: 75},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}

	res, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "frontier",
		UserPrompt: "ok",
	})
	if err != nil {
		t.Fatalf("CompleteJSON frontier alias: %v", err)
	}
	assertStrEq(t, "frontier resolved model", res.Model, "claude-opus-4-6")

	resDirect, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-opus-4-6",
		UserPrompt: "ok",
	})
	if err != nil {
		t.Fatalf("CompleteJSON direct provider/model: %v", err)
	}
	assertStrEq(t, "direct provider/model", resDirect.Provider, "anthropic")

	assertAliasErrors(t, client)
}

func assertAliasErrors(t *testing.T, client *DirectCompletionClient) {
	t.Helper()
	cases := []struct {
		alias   string
		wantErr error
	}{
		{"critic_alt", ErrProviderNotConfigured},
		{"nonexistent", ErrUnknownModelAlias},
		{"bedrock/claude", metering.ErrUnsupportedProvider},
	}
	for _, tc := range cases {
		_, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
			ModelAlias: tc.alias,
			UserPrompt: "ok",
		})
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("alias %q expected %v, got %v", tc.alias, tc.wantErr, err)
		}
	}
}

func TestDirectCompletionCacheDisabledSystemOnlyAndFallbacks(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var mode atomic.Int32

	upstream := newFallbackMockServer(&mu, &bodies, &mode)
	defer upstream.Close()

	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: upstream.URL, APIKey: "dummy_anth"},
			metering.ProviderOpenAI:    {BaseURL: upstream.URL, APIKey: "dummy_oai"},
			metering.ProviderGoogle:    {BaseURL: upstream.URL, APIKey: "dummy_goog"},
		},
		Pricing: testPricingTable(t),
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}

	assertFallbackMode(t, client, &mode, 0, core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6", SystemPrompt: "sys", StaticPrefix: "prefix", UserPrompt: "user",
	}, false, `{"via":"tool"}`)
	assertFallbackMode(t, client, &mode, 1, core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6", SystemPrompt: "sys only", UserPrompt: "user", EnablePromptCache: true,
	}, true, `{"ok":true}`)
	assertFallbackMode(t, client, &mode, 2, core.LLMCompletionRequest{
		ModelAlias: "openai/gpt-5.2", SystemPrompt: "sys", UserPrompt: "user",
	}, false, `{"fallback":1}`)
	assertFallbackMode(t, client, &mode, 3, core.LLMCompletionRequest{
		ModelAlias: "google/gemini-2.5-flash", UserPrompt: "user",
	}, false, `{"gem":1}`)

	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("expected no cache_control when EnablePromptCache=false: %s", bodies[0])
	}
	if strings.Count(bodies[1], `"cache_control"`) != 1 {
		t.Fatalf("expected 1 cache_control on system-only Anthropic prompt: %s", bodies[1])
	}
	if strings.Contains(bodies[2], "prompt_cache_key") {
		t.Fatalf("expected no prompt_cache_key when EnablePromptCache=false: %s", bodies[2])
	}
}

func newFallbackMockServer(mu *sync.Mutex, bodies *[]string, mode *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, string(b))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch mode.Load() {
		case 0:
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"secret thoughts\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"via\\\":\\\"tool\\\"}\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":12}}\n\n")
		case 1:
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":50,\"output_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"ok\\\":true}\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		case 2:
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.2\",\"status\":\"completed\",\"output\":[{\"content\":[{\"text\":\"{\\\"fallback\\\":1}\"}]}],\"usage\":{\"input_tokens\":40,\"output_tokens\":5}}}\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"{\\\"gem\\\":1}\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":20,\"candidatesTokenCount\":3}}\n\n")
		}
	}))
}

func assertFallbackMode(
	t *testing.T,
	client *DirectCompletionClient,
	mode *atomic.Int32,
	nextMode int32,
	req core.LLMCompletionRequest,
	wantCache bool,
	wantJSON string,
) {
	t.Helper()
	mode.Store(nextMode)
	res, err := client.CompleteJSON(context.Background(), req)
	if err != nil {
		t.Fatalf("mode %d CompleteJSON: %v", nextMode, err)
	}
	if res.CacheApplied != wantCache {
		t.Fatalf("mode %d CacheApplied = %v, want %v", nextMode, res.CacheApplied, wantCache)
	}
	assertStrEq(t, "fallback RawJSON", string(res.RawJSON), wantJSON)
}

func TestDirectCompletionSSEErrorTimeoutMaxBytesAndValidation(t *testing.T) {
	assertSSEErrorReleasesHold(t)
	assertMaxResponseBytesEnforced(t)
	assertRequestTimeoutAborts(t)
	assertDirectValidationErrors(t)
}

func assertSSEErrorReleasesHold(t *testing.T) {
	t.Helper()
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n")
	}))
	defer errSrv.Close()

	spy := &directBudgetSpy{reserveAllow: true}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: errSrv.URL, APIKey: "dummy_anth"},
		},
		Budget: spy,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient: %v", err)
	}
	resp, err := client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "hi", RunID: "sse-err-0", ClaimEpoch: 4,
	})
	if err == nil || !resp.Aborted || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("expected SSE error abort, got resp=%+v err=%v", resp, err)
	}
	_, _, settled, released, _, _ := spy.snapshot()
	if len(settled) != 0 || len(released) != 1 || released[0].claimEpoch != 4 {
		t.Fatalf("expected 1 release with claimEpoch=4 on zero-usage SSE error, got settled=%+v released=%+v", settled, released)
	}
}

func assertMaxResponseBytesEnforced(t *testing.T) {
	t.Helper()
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\""+strings.Repeat("a", 256)+"\"}}\n\n")
	}))
	defer bigSrv.Close()

	bigClient, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: bigSrv.URL, APIKey: "dummy_anth"},
		},
		MaxResponseBytes: 128,
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient big: %v", err)
	}
	if _, err := bigClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "big",
	}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
}

func assertRequestTimeoutAborts(t *testing.T) {
	t.Helper()
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer slowSrv.Close()

	slowClient, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderAnthropic: {BaseURL: slowSrv.URL, APIKey: "dummy_anth"},
		},
	})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient slow: %v", err)
	}
	if _, err := slowClient.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "slow", Timeout: 40 * time.Millisecond,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}

func assertDirectValidationErrors(t *testing.T) {
	t.Helper()
	if _, err := NewDirectCompletionClient(DirectCompletionConfig{OpenAIEndpoint: metering.EndpointAnthropicMessages}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for bad OpenAIEndpoint, got %v", err)
	}
	if _, err := NewDirectCompletionClient(DirectCompletionConfig{DefaultPool: core.BudgetPool("bad")}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for bad DefaultPool, got %v", err)
	}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{})
	if err != nil {
		t.Fatalf("NewDirectCompletionClient empty: %v", err)
	}
	badReqs := []core.LLMCompletionRequest{
		{ModelAlias: "anthropic/claude-sonnet-4-6"},
		{ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "x", ClaimEpoch: -1},
		{ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "x", MaxTokens: -1},
		{ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "x", Temperature: -0.5},
		{ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "x", Pool: core.BudgetPool("bad")},
		{ModelAlias: "anthropic/claude-sonnet-4-6", UserPrompt: "x", JSONSchema: json.RawMessage(`{bad`)},
	}
	for i, br := range badReqs {
		if _, err := client.CompleteJSON(context.Background(), br); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("badReqs[%d] expected ErrInvalidRequest, got %v", i, err)
		}
	}
}

func TestDirectCompletionRejectsUpstreamRedirects(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	for _, statusCode := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetSrv.URL+"/exfil?leak=1", statusCode)
		}))
		defer redirectSrv.Close()

		customClient := &http.Client{}
		assertDirectRedirectRejected(t, statusCode, redirectSrv.URL, nil, "openai/gpt-5.2")
		assertDirectRedirectRejected(t, statusCode, redirectSrv.URL, customClient, "anthropic/claude-sonnet-4-6")
		if customClient.CheckRedirect != nil {
			t.Fatal("NewDirectCompletionClient must not mutate caller-supplied *http.Client")
		}
	}

	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("redirect target was contacted %d time(s), want 0", hits)
	}
}

func assertDirectRedirectRejected(t *testing.T, statusCode int, redirectURL string, httpClient *http.Client, modelAlias string) {
	t.Helper()
	budget := &directBudgetSpy{reserveAllow: true}
	client, err := NewDirectCompletionClient(DirectCompletionConfig{
		Providers: map[metering.Provider]ProviderUpstreamConfig{
			metering.ProviderOpenAI:    {BaseURL: redirectURL, APIKey: "dummy_oai_redirect"},
			metering.ProviderAnthropic: {BaseURL: redirectURL, APIKey: "dummy_anth_redirect"},
		},
		Budget:     budget,
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("status=%d alias=%s NewDirectCompletionClient: %v", statusCode, modelAlias, err)
	}
	_, err = client.CompleteJSON(context.Background(), core.LLMCompletionRequest{
		ModelAlias: modelAlias,
		UserPrompt: "do not follow redirect",
		RunID:      "redir-run",
		ClaimEpoch: 3,
	})
	if !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("status=%d alias=%s expected ErrRedirectDisallowed, got %v", statusCode, modelAlias, err)
	}
	if strings.Contains(err.Error(), "leak=1") {
		t.Fatalf("status=%d alias=%s redirect error leaked query params: %v", statusCode, modelAlias, err)
	}
	_, _, settled, released, _, _ := budget.snapshot()
	if len(settled) != 0 || len(released) != 1 || released[0].claimEpoch != 3 {
		t.Fatalf("status=%d alias=%s expected budget release on redirect rejection, settled=%+v released=%+v", statusCode, modelAlias, settled, released)
	}
}
