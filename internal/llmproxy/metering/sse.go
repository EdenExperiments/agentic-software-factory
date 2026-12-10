package metering

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

// Endpoint identifies a specific allowlisted provider API route.
type Endpoint string

const (
	EndpointAuto                  Endpoint = ""
	EndpointAnthropicMessages     Endpoint = "/v1/messages"
	EndpointOpenAIChatCompletions Endpoint = "/v1/chat/completions"
	EndpointOpenAIResponses       Endpoint = "/v1/responses"
	EndpointGoogleGenerateContent Endpoint = ":generateContent"
)

var geminiPathPattern = regexp.MustCompile(`^/v1beta/models/([a-zA-Z0-9._-]+):(generateContent|streamGenerateContent)$`)

// EndpointForPath resolves an HTTP request path to its provider and metering
// endpoint, rejecting path traversal and encoded dot/slash payloads.
func EndpointForPath(requestPath string) (Provider, Endpoint, bool) {
	cleaned, ok := normalizeChatPath(requestPath)
	if !ok {
		return "", "", false
	}
	switch cleaned {
	case string(EndpointAnthropicMessages):
		return ProviderAnthropic, EndpointAnthropicMessages, true
	case string(EndpointOpenAIChatCompletions):
		return ProviderOpenAI, EndpointOpenAIChatCompletions, true
	case string(EndpointOpenAIResponses):
		return ProviderOpenAI, EndpointOpenAIResponses, true
	default:
		if geminiPathPattern.MatchString(cleaned) {
			return ProviderGoogle, EndpointGoogleGenerateContent, true
		}
		return "", "", false
	}
}

// ExtractResult captures provider raw usage, normalized 4-bucket usage,
// decoded delta byte length, and abort-estimation metadata.
type ExtractResult struct {
	Raw               RawUsage
	Normalized        core.LLMUsage
	DecodedDeltaBytes int64
	SawMessageStart   bool
	SawFinalUsage     bool
	EstimatedOutput   bool
	FinishReason      string
	Model             string
}

// EstimateTokensFromBytes conservatively estimates token count from decoded
// UTF-8 byte length using ceil(bytes / 4).
func EstimateTokensFromBytes(deltaBytes int64) int64 {
	if deltaBytes <= 0 {
		return 0
	}
	return (deltaBytes + 3) / 4
}

// ExtractResponseJSON extracts 4-bucket usage from a non-streaming provider
// JSON response (or a Gemini JSON array response).
func ExtractResponseJSON(provider Provider, endpoint Endpoint, body []byte) (ExtractResult, error) {
	if !provider.IsValid() {
		return ExtractResult{}, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) <= 0 {
		return ExtractResult{}, errors.New("response body must not be empty")
	}

	switch provider {
	case ProviderAnthropic:
		return extractAnthropicJSON(trimmed)
	case ProviderOpenAI:
		return extractOpenAIJSON(endpoint, trimmed)
	case ProviderGoogle:
		return extractGoogleJSON(trimmed)
	default:
		return ExtractResult{}, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
}

// StreamExtractor incrementally parses SSE response chunks across arbitrary
// byte boundaries and supports aborted-stream output estimation.
type StreamExtractor struct {
	mu       sync.Mutex
	provider Provider
	endpoint Endpoint

	lineBuf           []byte
	pendingCR         bool
	eventType         string
	dataLines         []string
	parseErrors       []error
	raw               RawUsage
	decodedDeltaBytes int64
	sawMessageStart   bool
	sawFinalUsage     bool
	sawGoogleUsage    bool
	sawGoogleFinish   bool
	finishReason      string
	model             string
	finalized         bool
}

// NewStreamExtractor creates an incremental SSE usage extractor for provider
// and endpoint (use EndpointAuto to auto-detect OpenAI chat vs responses).
func NewStreamExtractor(provider Provider, endpoint Endpoint) (*StreamExtractor, error) {
	if !provider.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedProvider, provider)
	}
	return &StreamExtractor{
		provider: provider,
		endpoint: endpoint,
	}, nil
}

// Write implements io.Writer so StreamExtractor can be attached to an HTTP
// response tee without interrupting downstream SSE streaming.
func (e *StreamExtractor) Write(p []byte) (int, error) {
	if err := e.Feed(p); err != nil {
		e.mu.Lock()
		e.parseErrors = append(e.parseErrors, err)
		e.mu.Unlock()
	}
	return len(p), nil
}

// ParseErrors returns a copy of any SSE JSON decode errors recorded via Write.
func (e *StreamExtractor) ParseErrors() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.parseErrors) <= 0 {
		return nil
	}
	out := make([]error, len(e.parseErrors))
	copy(out, e.parseErrors)
	return out
}

// Feed consumes an arbitrary SSE byte chunk and parses any completed SSE events.
func (e *StreamExtractor) Feed(chunk []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, b := range chunk {
		if e.pendingCR {
			e.pendingCR = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' || b == '\n' {
			if b == '\r' {
				e.pendingCR = true
			}
			line := string(e.lineBuf)
			e.lineBuf = e.lineBuf[:0]
			if err := e.consumeLine(line); err != nil {
				return err
			}
			continue
		}
		e.lineBuf = append(e.lineBuf, b)
	}
	return nil
}

// FeedEvent feeds a single pre-framed SSE event type and data payload.
func (e *StreamExtractor) FeedEvent(eventType, data string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dispatchEvent(eventType, data)
}

// Finalize flushes any buffered SSE event state and returns final usage. When
// aborted is true and no terminal usage event was observed, captured
// message_start input/cache counts are preserved and output is estimated from
// decoded text delta bytes via ceil(bytes/4).
func (e *StreamExtractor) Finalize(aborted bool) ExtractResult {
	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.finalized {
		e.flushPending(aborted)
		e.finalized = true
	}
	return e.buildResult(aborted)
}

func (e *StreamExtractor) flushPending(aborted bool) {
	if len(e.lineBuf) > 0 {
		line := string(e.lineBuf)
		e.lineBuf = e.lineBuf[:0]
		if err := e.consumeLine(line); err != nil && !aborted {
			e.parseErrors = append(e.parseErrors, err)
		}
	}
	if len(e.dataLines) > 0 {
		payload := strings.Join(e.dataLines, "\n")
		evType := e.eventType
		e.dataLines = nil
		e.eventType = ""
		if err := e.dispatchEvent(evType, payload); err != nil && !aborted {
			e.parseErrors = append(e.parseErrors, err)
		}
	}
}

func (e *StreamExtractor) buildResult(aborted bool) ExtractResult {
	sawFinal := e.resolveGoogleFinalUsage(aborted)
	finalRaw, estimated := e.applyAbortEstimation(e.raw, sawFinal, aborted)

	return ExtractResult{
		Raw:               finalRaw,
		Normalized:        NormalizeUsage(e.provider, finalRaw),
		DecodedDeltaBytes: e.decodedDeltaBytes,
		SawMessageStart:   e.sawMessageStart,
		SawFinalUsage:     sawFinal,
		EstimatedOutput:   estimated,
		FinishReason:      e.finishReason,
		Model:             e.model,
	}
}

func (e *StreamExtractor) resolveGoogleFinalUsage(aborted bool) bool {
	if e.provider != ProviderGoogle || aborted || !e.sawGoogleUsage {
		return e.sawFinalUsage
	}
	if e.raw.OutputTokens > 0 || e.raw.ThoughtsTokens > 0 || e.decodedDeltaBytes <= 0 || e.sawGoogleFinish {
		return true
	}
	return e.sawFinalUsage
}

func (e *StreamExtractor) applyAbortEstimation(finalRaw RawUsage, sawFinal, aborted bool) (RawUsage, bool) {
	if sawFinal || (!aborted && e.decodedDeltaBytes <= 0) {
		return finalRaw, false
	}
	estOut := EstimateTokensFromBytes(e.decodedDeltaBytes)
	if e.provider == ProviderGoogle && finalRaw.OutputTokens > estOut {
		return finalRaw, true
	}
	finalRaw.OutputTokens = estOut
	return finalRaw, true
}

func (e *StreamExtractor) consumeLine(line string) error {
	if line == "" {
		if len(e.dataLines) <= 0 {
			e.eventType = ""
			return nil
		}
		payload := strings.Join(e.dataLines, "\n")
		evType := e.eventType
		e.dataLines = nil
		e.eventType = ""
		return e.dispatchEvent(evType, payload)
	}
	if strings.HasPrefix(line, ":") {
		return nil
	}

	field, val, hasColon := strings.Cut(line, ":")
	if hasColon && strings.HasPrefix(val, " ") {
		val = val[1:]
	}
	switch field {
	case "event":
		e.eventType = val
	case "data":
		e.dataLines = append(e.dataLines, val)
	}
	return nil
}

func (e *StreamExtractor) dispatchEvent(eventType, data string) error {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}

	switch e.provider {
	case ProviderAnthropic:
		return e.handleAnthropicEvent(eventType, trimmed)
	case ProviderOpenAI:
		return e.handleOpenAIEvent(eventType, trimmed)
	case ProviderGoogle:
		return e.handleGoogleEvent(trimmed)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedProvider, e.provider)
	}
}

type anthropicUsagePayload struct {
	InputCount      *int64 `json:"input_tokens"`
	OutputCount     *int64 `json:"output_tokens"`
	CacheReadCount  *int64 `json:"cache_read_input_tokens"`
	CacheWriteCount *int64 `json:"cache_creation_input_tokens"`
}

func extractAnthropicJSON(body []byte) (ExtractResult, error) {
	if body[0] != '{' {
		return ExtractResult{}, errors.New("anthropic response must be a JSON object")
	}
	var resp struct {
		Model      string                 `json:"model"`
		StopReason string                 `json:"stop_reason"`
		Usage      *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return ExtractResult{}, fmt.Errorf("parse anthropic response: %w", err)
	}
	if resp.Usage == nil {
		return ExtractResult{}, errors.New("anthropic response missing usage")
	}
	raw := RawUsage{
		InputTokens:      derefNonNeg(resp.Usage.InputCount),
		OutputTokens:     derefNonNeg(resp.Usage.OutputCount),
		CacheReadTokens:  derefNonNeg(resp.Usage.CacheReadCount),
		CacheWriteTokens: derefNonNeg(resp.Usage.CacheWriteCount),
	}
	return ExtractResult{
		Raw:             raw,
		Normalized:      NormalizeUsage(ProviderAnthropic, raw),
		SawMessageStart: true,
		SawFinalUsage:   true,
		FinishReason:    resp.StopReason,
		Model:           resp.Model,
	}, nil
}

func (e *StreamExtractor) handleAnthropicEvent(eventType, data string) error {
	var env struct {
		Type    string `json:"type"`
		Message *struct {
			Model string                 `json:"model"`
			Usage *anthropicUsagePayload `json:"usage"`
		} `json:"message"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		return fmt.Errorf("parse anthropic sse event: %w", err)
	}

	kind := env.Type
	if kind == "" {
		kind = eventType
	}
	switch kind {
	case "message_start":
		e.applyAnthropicMessageStart(env.Message)
	case "content_block_delta":
		e.applyAnthropicDelta(env.Delta)
	case "message_delta":
		if env.Delta != nil && env.Delta.StopReason != "" {
			e.finishReason = env.Delta.StopReason
		}
		e.applyAnthropicMessageDeltaUsage(env.Usage)
	}
	return nil
}

func (e *StreamExtractor) applyAnthropicMessageStart(msg *struct {
	Model string                 `json:"model"`
	Usage *anthropicUsagePayload `json:"usage"`
}) {
	if msg == nil {
		return
	}
	if msg.Model != "" {
		e.model = msg.Model
	}
	if msg.Usage == nil {
		return
	}
	e.sawMessageStart = true
	e.raw.InputTokens = derefNonNeg(msg.Usage.InputCount)
	e.raw.CacheReadTokens = derefNonNeg(msg.Usage.CacheReadCount)
	e.raw.CacheWriteTokens = derefNonNeg(msg.Usage.CacheWriteCount)
}

func (e *StreamExtractor) applyAnthropicDelta(delta *struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	Thinking    string `json:"thinking"`
	StopReason  string `json:"stop_reason"`
}) {
	if delta == nil {
		return
	}
	switch delta.Type {
	case "text_delta":
		e.decodedDeltaBytes += int64(len(delta.Text))
	case "input_json_delta":
		e.decodedDeltaBytes += int64(len(delta.PartialJSON))
	case "thinking_delta":
		e.decodedDeltaBytes += int64(len(delta.Thinking))
	}
}

func (e *StreamExtractor) applyAnthropicMessageDeltaUsage(u *anthropicUsagePayload) {
	if u == nil {
		return
	}
	if u.InputCount != nil && *u.InputCount > 0 {
		e.raw.InputTokens = *u.InputCount
	}
	if u.CacheReadCount != nil && *u.CacheReadCount > 0 {
		e.raw.CacheReadTokens = *u.CacheReadCount
	}
	if u.CacheWriteCount != nil && *u.CacheWriteCount > 0 {
		e.raw.CacheWriteTokens = *u.CacheWriteCount
	}
	if u.OutputCount != nil {
		e.raw.OutputTokens = clampNonNeg(*u.OutputCount)
		e.sawFinalUsage = true
	}
}

type openAIUsagePayload struct {
	PromptCount     *int64 `json:"prompt_tokens"`
	CompletionCount *int64 `json:"completion_tokens"`
	InputCount      *int64 `json:"input_tokens"`
	OutputCount     *int64 `json:"output_tokens"`

	PromptDetails *struct {
		CachedCount *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails *struct {
		CachedCount *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`

	CompletionDetails *struct {
		ReasoningCount *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	OutputDetails *struct {
		ReasoningCount *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u *openAIUsagePayload) hasAnyCount() bool {
	if u == nil {
		return false
	}
	return u.PromptCount != nil || u.CompletionCount != nil || u.InputCount != nil || u.OutputCount != nil
}

func (u *openAIUsagePayload) toRaw(preferResponses bool) RawUsage {
	var inCount, outCount int64
	if preferResponses {
		inCount = firstNonNilNonNeg(u.InputCount, u.PromptCount)
		outCount = firstNonNilNonNeg(u.OutputCount, u.CompletionCount)
	} else {
		inCount = firstNonNilNonNeg(u.PromptCount, u.InputCount)
		outCount = firstNonNilNonNeg(u.CompletionCount, u.OutputCount)
	}

	var readPtr, secondReadPtr *int64
	if u.PromptDetails != nil {
		readPtr = u.PromptDetails.CachedCount
	}
	if u.InputDetails != nil {
		secondReadPtr = u.InputDetails.CachedCount
	}
	if preferResponses {
		readPtr, secondReadPtr = secondReadPtr, readPtr
	}

	var reasonPtr, secondReasonPtr *int64
	if u.CompletionDetails != nil {
		reasonPtr = u.CompletionDetails.ReasoningCount
	}
	if u.OutputDetails != nil {
		secondReasonPtr = u.OutputDetails.ReasoningCount
	}
	if preferResponses {
		reasonPtr, secondReasonPtr = secondReasonPtr, reasonPtr
	}

	return RawUsage{
		InputTokens:     inCount,
		OutputTokens:    outCount,
		CacheReadTokens: firstNonNilNonNeg(readPtr, secondReadPtr),
		ThoughtsTokens:  firstNonNilNonNeg(reasonPtr, secondReasonPtr),
	}
}

type openAIJSONChoice struct {
	FinishReason string `json:"finish_reason"`
}

func extractOpenAIJSON(endpoint Endpoint, body []byte) (ExtractResult, error) {
	if body[0] != '{' {
		return ExtractResult{}, errors.New("openai response must be a JSON object")
	}
	var resp struct {
		Object  string              `json:"object"`
		Model   string              `json:"model"`
		Status  string              `json:"status"`
		Output  json.RawMessage     `json:"output"`
		Usage   *openAIUsagePayload `json:"usage"`
		Choices []openAIJSONChoice  `json:"choices"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return ExtractResult{}, fmt.Errorf("parse openai response: %w", err)
	}
	if resp.Usage == nil || !resp.Usage.hasAnyCount() {
		return ExtractResult{}, errors.New("openai response missing usage")
	}

	isResponses := isOpenAIResponsesJSON(endpoint, resp.Object, len(resp.Output), resp.Usage)
	raw := resp.Usage.toRaw(isResponses)
	finish := resp.Status
	if !isResponses {
		finish = firstOpenAIFinishReason(resp.Choices)
	}

	return ExtractResult{
		Raw:           raw,
		Normalized:    NormalizeUsage(ProviderOpenAI, raw),
		SawFinalUsage: true,
		FinishReason:  finish,
		Model:         resp.Model,
	}, nil
}

func isOpenAIResponsesJSON(endpoint Endpoint, object string, outputLen int, u *openAIUsagePayload) bool {
	if endpoint == EndpointOpenAIResponses {
		return true
	}
	if endpoint == EndpointOpenAIChatCompletions {
		return false
	}
	if object == "response" || outputLen > 0 {
		return true
	}
	return u.InputCount != nil && u.PromptCount == nil
}

func firstOpenAIFinishReason(choices []openAIJSONChoice) string {
	for _, ch := range choices {
		if ch.FinishReason != "" {
			return ch.FinishReason
		}
	}
	return ""
}

func (e *StreamExtractor) handleOpenAIEvent(eventType, data string) error {
	if e.endpoint == EndpointOpenAIResponses {
		return e.handleOpenAIResponsesEvent(eventType, data)
	}
	if e.endpoint == EndpointOpenAIChatCompletions {
		return e.handleOpenAIChatEvent(data)
	}

	var probe struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &probe); err != nil {
		return fmt.Errorf("parse openai sse event: %w", err)
	}
	kind := probe.Type
	if kind == "" {
		kind = eventType
	}
	if strings.HasPrefix(kind, "response.") || len(probe.Response) > 0 {
		return e.handleOpenAIResponsesEvent(eventType, data)
	}
	return e.handleOpenAIChatEvent(data)
}

func (e *StreamExtractor) handleOpenAIChatEvent(data string) error {
	var chunk struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Delta        *struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *openAIUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return fmt.Errorf("parse openai chat sse chunk: %w", err)
	}
	if chunk.Model != "" {
		e.model = chunk.Model
	}
	for _, ch := range chunk.Choices {
		if ch.Delta != nil {
			e.decodedDeltaBytes += int64(len(ch.Delta.Content))
		}
		if ch.FinishReason != "" {
			e.finishReason = ch.FinishReason
		}
	}
	if chunk.Usage != nil && chunk.Usage.hasAnyCount() {
		e.raw = chunk.Usage.toRaw(false)
		e.sawFinalUsage = true
	}
	return nil
}

func (e *StreamExtractor) handleOpenAIResponsesEvent(eventType, data string) error {
	var evt struct {
		Type     string `json:"type"`
		Delta    string `json:"delta"`
		Response *struct {
			Model  string              `json:"model"`
			Status string              `json:"status"`
			Usage  *openAIUsagePayload `json:"usage"`
		} `json:"response"`
		Usage *openAIUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &evt); err != nil {
		return fmt.Errorf("parse openai responses sse event: %w", err)
	}
	kind := evt.Type
	if kind == "" {
		kind = eventType
	}
	if evt.Response != nil && evt.Response.Model != "" {
		e.model = evt.Response.Model
	}
	if kind == "response.output_text.delta" {
		e.decodedDeltaBytes += int64(len(evt.Delta))
		return nil
	}
	if kind == "response.completed" || kind == "response.incomplete" {
		e.applyOpenAIResponsesTerminal(kind, evt.Response, evt.Usage)
	}
	return nil
}

func (e *StreamExtractor) applyOpenAIResponsesTerminal(kind string, resp *struct {
	Model  string              `json:"model"`
	Status string              `json:"status"`
	Usage  *openAIUsagePayload `json:"usage"`
}, topUsage *openAIUsagePayload) {
	if resp != nil && resp.Status != "" {
		e.finishReason = resp.Status
	} else if kind == "response.incomplete" {
		e.finishReason = "incomplete"
	} else {
		e.finishReason = "completed"
	}

	var u *openAIUsagePayload
	if resp != nil && resp.Usage != nil {
		u = resp.Usage
	} else {
		u = topUsage
	}
	if u != nil && u.hasAnyCount() {
		e.raw = u.toRaw(true)
		e.sawFinalUsage = true
	}
}

type geminiUsagePayload struct {
	PromptCount     *int64 `json:"promptTokenCount"`
	CandidatesCount *int64 `json:"candidatesTokenCount"`
	CachedCount     *int64 `json:"cachedContentTokenCount"`
	ThoughtsCount   *int64 `json:"thoughtsTokenCount"`
}

func (u *geminiUsagePayload) toRaw() RawUsage {
	return RawUsage{
		InputTokens:     derefNonNeg(u.PromptCount),
		OutputTokens:    derefNonNeg(u.CandidatesCount),
		CacheReadTokens: derefNonNeg(u.CachedCount),
		ThoughtsTokens:  derefNonNeg(u.ThoughtsCount),
	}
}

type geminiChunkPayload struct {
	ModelVersion string `json:"modelVersion"`
	Candidates   []struct {
		FinishReason string `json:"finishReason"`
		Content      *struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata *geminiUsagePayload `json:"usageMetadata"`
}

func extractGoogleJSON(body []byte) (ExtractResult, error) {
	var chunks []geminiChunkPayload
	switch body[0] {
	case '{':
		var single geminiChunkPayload
		if err := json.Unmarshal(body, &single); err != nil {
			return ExtractResult{}, fmt.Errorf("parse google response: %w", err)
		}
		chunks = []geminiChunkPayload{single}
	case '[':
		if err := json.Unmarshal(body, &chunks); err != nil {
			return ExtractResult{}, fmt.Errorf("parse google response array: %w", err)
		}
	default:
		return ExtractResult{}, errors.New("google response must be a JSON object or array")
	}

	var raw RawUsage
	var deltaBytes int64
	var sawUsage bool
	var model, finish string

	for _, ch := range chunks {
		if ch.ModelVersion != "" {
			model = ch.ModelVersion
		}
		bCount, chFinish := inspectGeminiCandidates(ch)
		deltaBytes += bCount
		if chFinish != "" {
			finish = chFinish
		}
		if ch.UsageMetadata != nil {
			raw = ch.UsageMetadata.toRaw()
			sawUsage = true
		}
	}
	if !sawUsage {
		return ExtractResult{}, errors.New("google response missing usageMetadata")
	}

	return ExtractResult{
		Raw:               raw,
		Normalized:        NormalizeUsage(ProviderGoogle, raw),
		DecodedDeltaBytes: deltaBytes,
		SawMessageStart:   true,
		SawFinalUsage:     true,
		FinishReason:      finish,
		Model:             model,
	}, nil
}

func (e *StreamExtractor) handleGoogleEvent(data string) error {
	var chunk geminiChunkPayload
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return fmt.Errorf("parse google sse chunk: %w", err)
	}
	if chunk.ModelVersion != "" {
		e.model = chunk.ModelVersion
	}
	bCount, chFinish := inspectGeminiCandidates(chunk)
	e.decodedDeltaBytes += bCount
	if chFinish != "" {
		e.finishReason = chFinish
		e.sawGoogleFinish = true
	}
	if chunk.UsageMetadata != nil {
		e.sawMessageStart = true
		e.sawGoogleUsage = true
		e.raw = chunk.UsageMetadata.toRaw()
		if e.sawGoogleFinish {
			e.sawFinalUsage = true
		}
	}
	return nil
}

func inspectGeminiCandidates(chunk geminiChunkPayload) (int64, string) {
	var deltaBytes int64
	var finish string
	for _, cand := range chunk.Candidates {
		if cand.FinishReason != "" {
			finish = cand.FinishReason
		}
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			deltaBytes += int64(len(part.Text))
		}
	}
	return deltaBytes, finish
}

func derefNonNeg(ptr *int64) int64 {
	if ptr == nil {
		return 0
	}
	return clampNonNeg(*ptr)
}

func firstNonNilNonNeg(primary, fallback *int64) int64 {
	if primary != nil {
		return clampNonNeg(*primary)
	}
	return derefNonNeg(fallback)
}
