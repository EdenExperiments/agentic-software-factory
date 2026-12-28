package llmproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

var errStreamAborted = errors.New("stream aborted")

type teeResponseWriter struct {
	dst          http.ResponseWriter
	provider     metering.Provider
	extractor    *metering.StreamExtractor
	monitor      *streamBudgetMonitor
	maxJSONBytes int64
	onOverrun    func(code string)

	statusCode      int
	wroteHeader     bool
	isSSE           bool
	inPartialEvent  bool
	lastWrittenByte byte
	jsonBuf         bytes.Buffer
	aborted         atomic.Bool
	errorEmitted    bool
	abortCode       string
	abortMsg        string
}

func (w *teeResponseWriter) Header() http.Header {
	return w.dst.Header()
}

func (w *teeResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.statusCode = code
	w.wroteHeader = true
	if code >= 200 && code < 300 {
		w.dst.Header().Del("Content-Length")
		if isEventStreamHeader(w.dst.Header().Get("Content-Type")) {
			w.isSSE = true
		}
	}
	w.dst.WriteHeader(code)
}

func (w *teeResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.aborted.Load() {
		return 0, errStreamAborted
	}
	if w.isSSE {
		return w.writeSSEChunk(p)
	}
	if w.statusCode >= 200 && w.statusCode < 300 {
		w.appendJSONChunk(p)
	}
	return w.dst.Write(p)
}

func (w *teeResponseWriter) writeSSEChunk(p []byte) (int, error) {
	if !w.monitor.hasBudgetLimit() {
		return w.writeUncheckedSSEChunk(p)
	}
	return w.writeMonitoredSSEChunk(p)
}

func (w *teeResponseWriter) writeUncheckedSSEChunk(p []byte) (int, error) {
	if w.extractor != nil {
		_, _ = w.extractor.Write(p)
	}
	if w.monitor != nil {
		w.monitor.feed(p)
	}
	return w.forwardSSEBytes(p)
}

func (w *teeResponseWriter) writeMonitoredSSEChunk(p []byte) (int, error) {
	segStart := 0
	for i, b := range p {
		if !w.monitor.feedByte(b) {
			continue
		}
		seg := p[segStart : i+1]
		if w.extractor != nil {
			_, _ = w.extractor.Write(seg)
		}
		if over, code, msg := w.monitor.checkOverrun(); over {
			w.abortWithError(code, msg)
			return segStart, errStreamAborted
		}
		if _, err := w.forwardSSEBytes(seg); err != nil {
			return segStart, err
		}
		w.inPartialEvent = false
		segStart = i + 1
	}
	if segStart < len(p) {
		rem := p[segStart:]
		if w.extractor != nil {
			_, _ = w.extractor.Write(rem)
		}
		n, err := w.forwardSSEBytes(rem)
		w.inPartialEvent = w.monitor.inEvent()
		return segStart + n, err
	}
	return len(p), nil
}

func (w *teeResponseWriter) forwardSSEBytes(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.dst.Write(p)
	if n > 0 {
		w.lastWrittenByte = p[n-1]
	}
	return n, err
}

func (w *teeResponseWriter) abortWithError(code, msg string) {
	w.aborted.Store(true)
	w.abortCode = code
	w.abortMsg = msg
	w.emitSSEErrorLocked(code, msg)
	if w.onOverrun != nil {
		w.onOverrun(code)
	}
}

func (w *teeResponseWriter) appendJSONChunk(p []byte) {
	if w.maxJSONBytes <= 0 {
		return
	}
	rem := w.maxJSONBytes - int64(w.jsonBuf.Len())
	if rem <= 0 {
		return
	}
	if int64(len(p)) > rem {
		_, _ = w.jsonBuf.Write(p[:rem])
		return
	}
	_, _ = w.jsonBuf.Write(p)
}

// Flush implements http.Flusher so httputil.ReverseProxy with FlushInterval: -1
// streams SSE events immediately without buffering.
func (w *teeResponseWriter) Flush() {
	if w.aborted.Load() {
		return
	}
	if fl, ok := w.dst.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap exposes the underlying http.ResponseWriter to http.ResponseController.
func (w *teeResponseWriter) Unwrap() http.ResponseWriter {
	return w.dst
}

func (w *teeResponseWriter) emitSSEErrorIfNeeded(code, msg string) {
	if !w.isSSE || !w.wroteHeader || w.errorEmitted {
		return
	}
	w.aborted.Store(true)
	w.abortCode = code
	w.abortMsg = msg
	w.emitSSEErrorLocked(code, msg)
}

func (w *teeResponseWriter) emitSSEErrorLocked(code, msg string) {
	if w.errorEmitted {
		return
	}
	w.errorEmitted = true
	if w.inPartialEvent {
		if w.lastWrittenByte != '\n' {
			_, _ = w.dst.Write([]byte("\n\n"))
		} else {
			_, _ = w.dst.Write([]byte("\n"))
		}
		w.inPartialEvent = false
	}
	_, _ = w.dst.Write(formatSSEError(w.provider, code, msg))
	if fl, ok := w.dst.(http.Flusher); ok {
		fl.Flush()
	}
}

func isEventStreamHeader(contentType string) bool {
	if strings.TrimSpace(contentType) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream")
	}
	return strings.EqualFold(mediaType, "text/event-stream")
}

func formatSSEError(provider metering.Provider, code, message string) []byte {
	var payload any
	switch provider {
	case metering.ProviderAnthropic:
		payload = map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    code,
				"message": message,
			},
		}
	case metering.ProviderGoogle:
		payload = map[string]any{
			"error": map[string]any{
				"code":    http.StatusForbidden,
				"status":  code,
				"message": message,
			},
		}
	case metering.ProviderOpenAI:
		payload = map[string]any{
			"error": map[string]any{
				"type":    code,
				"code":    code,
				"message": message,
			},
		}
	default:
		payload = map[string]any{
			"error": map[string]any{
				"type":    code,
				"code":    code,
				"message": message,
			},
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return []byte("event: error\ndata: {\"error\":{\"code\":\"internal_error\",\"message\":\"stream aborted\"}}\n\n")
	}
	return []byte("event: error\ndata: " + string(b) + "\n\n")
}

type streamBudgetMonitor struct {
	provider      metering.Provider
	endpoint      metering.Endpoint
	reqModel      string
	pricing       *metering.PricingTable
	priorCostUSD  float64
	priorTokens   int64
	maxCostUSD    float64
	maxTokens     int64
	lineBuf       []byte
	pendingCR     bool
	eventType     string
	dataLines     []string
	raw           metering.RawUsage
	deltaBytes    int64
	sawFinalUsage bool
	model         string
}

func newStreamBudgetMonitor(
	provider metering.Provider,
	endpoint metering.Endpoint,
	reqModel string,
	pricing *metering.PricingTable,
	priorCostUSD float64,
	priorTokens int64,
	maxCostUSD float64,
	maxTokens int64,
) *streamBudgetMonitor {
	return &streamBudgetMonitor{
		provider:     provider,
		endpoint:     endpoint,
		reqModel:     reqModel,
		pricing:      pricing,
		priorCostUSD: priorCostUSD,
		priorTokens:  priorTokens,
		maxCostUSD:   maxCostUSD,
		maxTokens:    maxTokens,
	}
}

func (m *streamBudgetMonitor) hasBudgetLimit() bool {
	return m != nil && (m.maxCostUSD > 0 || m.maxTokens > 0)
}

func (m *streamBudgetMonitor) inEvent() bool {
	return m != nil && (len(m.lineBuf) > 0 || len(m.dataLines) > 0 || m.eventType != "")
}

func (m *streamBudgetMonitor) feed(chunk []byte) {
	for _, b := range chunk {
		m.feedByte(b)
	}
}

func (m *streamBudgetMonitor) feedByte(b byte) bool {
	if m.pendingCR {
		m.pendingCR = false
		if b == '\n' {
			return false
		}
	}
	if b == '\r' || b == '\n' {
		if b == '\r' {
			m.pendingCR = true
		}
		line := string(m.lineBuf)
		m.lineBuf = m.lineBuf[:0]
		return m.consumeLine(line)
	}
	m.lineBuf = append(m.lineBuf, b)
	return false
}

func (m *streamBudgetMonitor) consumeLine(line string) bool {
	if line == "" {
		if len(m.dataLines) > 0 {
			payload := strings.Join(m.dataLines, "\n")
			evType := m.eventType
			m.dataLines = nil
			m.eventType = ""
			m.handleEvent(evType, payload)
			return true
		}
		m.eventType = ""
		return false
	}
	if strings.HasPrefix(line, ":") {
		return false
	}
	field, val, hasColon := strings.Cut(line, ":")
	if hasColon && strings.HasPrefix(val, " ") {
		val = val[1:]
	}
	switch field {
	case "event":
		m.eventType = val
	case "data":
		m.dataLines = append(m.dataLines, val)
	}
	return false
}

func (m *streamBudgetMonitor) handleEvent(eventType, data string) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" || trimmed == "[DONE]" {
		return
	}
	switch m.provider {
	case metering.ProviderAnthropic:
		m.handleAnthropic([]byte(trimmed), eventType)
	case metering.ProviderOpenAI:
		m.handleOpenAI([]byte(trimmed), eventType)
	case metering.ProviderGoogle:
		m.handleGoogle([]byte(trimmed))
	default:
	}
}

type anthropicMsgPayload struct {
	Model string `json:"model"`
	Usage *struct {
		InputCount      *int64 `json:"input_tokens"`
		CacheReadCount  *int64 `json:"cache_read_input_tokens"`
		CacheWriteCount *int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func (m *streamBudgetMonitor) handleAnthropic(data []byte, eventType string) {
	var env struct {
		Type    string               `json:"type"`
		Message *anthropicMsgPayload `json:"message"`
		Delta   *struct {
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
		} `json:"delta"`
		Usage *struct {
			OutputCount *int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &env) != nil {
		return
	}
	kind := env.Type
	if kind == "" {
		kind = eventType
	}
	switch kind {
	case "message_start":
		m.applyAnthropicStart(env.Message)
	case "content_block_delta":
		if env.Delta != nil {
			m.deltaBytes += int64(len(env.Delta.Text) + len(env.Delta.PartialJSON) + len(env.Delta.Thinking))
		}
	case "message_delta":
		if env.Usage != nil && env.Usage.OutputCount != nil {
			m.raw.OutputTokens = maxInt64(0, *env.Usage.OutputCount)
			m.sawFinalUsage = true
		}
	}
}

func (m *streamBudgetMonitor) applyAnthropicStart(msg *anthropicMsgPayload) {
	if msg == nil {
		return
	}
	if msg.Model != "" {
		m.model = msg.Model
	}
	if msg.Usage == nil {
		return
	}
	m.raw.InputTokens = nonNegPtr(msg.Usage.InputCount)
	m.raw.CacheReadTokens = nonNegPtr(msg.Usage.CacheReadCount)
	m.raw.CacheWriteTokens = nonNegPtr(msg.Usage.CacheWriteCount)
}

func (m *streamBudgetMonitor) handleOpenAI(data []byte, eventType string) {
	if m.endpoint == metering.EndpointOpenAIResponses {
		m.handleOpenAIResponses(data, eventType)
		return
	}
	var chunk struct {
		Type    string `json:"type"`
		Model   string `json:"model"`
		Choices []struct {
			Delta *struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			PromptCount     *int64 `json:"prompt_tokens"`
			CompletionCount *int64 `json:"completion_tokens"`
			PromptDetails   *struct {
				CachedCount *int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return
	}
	if strings.HasPrefix(chunk.Type, "response.") {
		m.handleOpenAIResponses(data, eventType)
		return
	}
	if chunk.Model != "" {
		m.model = chunk.Model
	}
	for _, ch := range chunk.Choices {
		if ch.Delta != nil {
			m.deltaBytes += int64(len(ch.Delta.Content))
		}
	}
	if chunk.Usage != nil && (chunk.Usage.PromptCount != nil || chunk.Usage.CompletionCount != nil) {
		m.raw.InputTokens = nonNegPtr(chunk.Usage.PromptCount)
		m.raw.OutputTokens = nonNegPtr(chunk.Usage.CompletionCount)
		if chunk.Usage.PromptDetails != nil {
			m.raw.CacheReadTokens = nonNegPtr(chunk.Usage.PromptDetails.CachedCount)
		}
		m.sawFinalUsage = true
	}
}

func (m *streamBudgetMonitor) handleOpenAIResponses(data []byte, eventType string) {
	var evt struct {
		Type     string `json:"type"`
		Delta    string `json:"delta"`
		Response *struct {
			Model string `json:"model"`
			Usage *struct {
				InputCount   *int64 `json:"input_tokens"`
				OutputCount  *int64 `json:"output_tokens"`
				InputDetails *struct {
					CachedCount *int64 `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &evt) != nil {
		return
	}
	kind := evt.Type
	if kind == "" {
		kind = eventType
	}
	if evt.Response != nil && evt.Response.Model != "" {
		m.model = evt.Response.Model
	}
	if kind == "response.output_text.delta" {
		m.deltaBytes += int64(len(evt.Delta))
		return
	}
	if (kind == "response.completed" || kind == "response.incomplete") && evt.Response != nil && evt.Response.Usage != nil {
		m.raw.InputTokens = nonNegPtr(evt.Response.Usage.InputCount)
		m.raw.OutputTokens = nonNegPtr(evt.Response.Usage.OutputCount)
		if evt.Response.Usage.InputDetails != nil {
			m.raw.CacheReadTokens = nonNegPtr(evt.Response.Usage.InputDetails.CachedCount)
		}
		m.sawFinalUsage = true
	}
}

func (m *streamBudgetMonitor) handleGoogle(data []byte) {
	var chunk struct {
		ModelVersion string `json:"modelVersion"`
		Candidates   []struct {
			Content *struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata *struct {
			PromptCount     *int64 `json:"promptTokenCount"`
			CandidatesCount *int64 `json:"candidatesTokenCount"`
			CachedCount     *int64 `json:"cachedContentTokenCount"`
			ThoughtsCount   *int64 `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return
	}
	if chunk.ModelVersion != "" {
		m.model = chunk.ModelVersion
	}
	for _, cand := range chunk.Candidates {
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			m.deltaBytes += int64(len(part.Text))
		}
	}
	if chunk.UsageMetadata != nil {
		m.raw.InputTokens = nonNegPtr(chunk.UsageMetadata.PromptCount)
		m.raw.OutputTokens = nonNegPtr(chunk.UsageMetadata.CandidatesCount)
		m.raw.CacheReadTokens = nonNegPtr(chunk.UsageMetadata.CachedCount)
		m.raw.ThoughtsTokens = nonNegPtr(chunk.UsageMetadata.ThoughtsCount)
	}
}

func (m *streamBudgetMonitor) checkOverrun() (bool, string, string) {
	if m.maxCostUSD <= 0 && m.maxTokens <= 0 {
		return false, "", ""
	}
	estRaw := m.raw
	estOut := metering.EstimateTokensFromBytes(m.deltaBytes)
	if !m.sawFinalUsage && estOut > estRaw.OutputTokens {
		estRaw.OutputTokens = estOut
	}
	usage, costUSD := calculateUsageCost(m.pricing, m.provider, m.model, m.reqModel, estRaw)
	if m.maxTokens > 0 && (m.priorTokens+totalUsageTokens(usage)) > m.maxTokens {
		return true, "budget_exhausted", "run token limit exceeded mid-stream"
	}
	if m.maxCostUSD > 0 && (m.priorCostUSD+costUSD) > m.maxCostUSD {
		return true, "budget_exhausted", "run USD budget exhausted mid-stream"
	}
	return false, "", ""
}

func calculateUsageCost(
	pricing *metering.PricingTable,
	provider metering.Provider,
	respModel string,
	reqModel string,
	raw metering.RawUsage,
) (core.LLMUsage, float64) {
	return calculateUsageCostForProvider(pricing, provider, provider, respModel, reqModel, raw)
}

func calculateUsageCostForProvider(
	pricing *metering.PricingTable,
	wireProvider metering.Provider,
	namedProvider metering.Provider,
	respModel string,
	reqModel string,
	raw metering.RawUsage,
) (core.LLMUsage, float64) {
	norm := metering.NormalizeUsage(wireProvider, raw)
	if pricing == nil {
		return norm, 0
	}
	candidates := make([]string, 0, 3)
	if resp := strings.TrimSpace(respModel); resp != "" {
		if named := strings.TrimSpace(string(namedProvider)); named != "" && !strings.HasPrefix(resp, named+"/") {
			candidates = append(candidates, named+"/"+resp)
		}
		candidates = append(candidates, resp)
	}
	if req := strings.TrimSpace(reqModel); req != "" {
		candidates = append(candidates, req)
	}
	for _, m := range candidates {
		if u, cost, err := pricing.Calculate(m, wireProvider, raw); err == nil {
			return u, cost
		}
	}
	return norm, 0
}

func totalUsageTokens(u core.LLMUsage) int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func nonNegPtr(p *int64) int64 {
	if p == nil || *p < 0 {
		return 0
	}
	return *p
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
