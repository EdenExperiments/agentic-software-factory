package llmproxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// NewModelStubHandler returns a deterministic keyless HTTP handler simulating
// OpenAI Chat/Responses, Anthropic Messages, and Gemini endpoints for smoke runs.
func NewModelStubHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeRawJSON(w, `{"status":"ok","service":"modelstub"}`) })
	mux.HandleFunc("POST /v1/chat/completions", handleModelStubOpenAIChat)
	mux.HandleFunc("POST /v1/responses", handleModelStubOpenAIResponses)
	mux.HandleFunc("POST /v1/messages", handleModelStubAnthropic)
	mux.HandleFunc("POST /v1beta/models/", handleModelStubGemini)
	return mux
}

// NewModelStubServer constructs a Slowloris-safe *http.Server serving the keyless modelstub.
func NewModelStubServer(addr string) *http.Server {
	return &http.Server{Addr: addr, Handler: NewModelStubHandler(), ReadHeaderTimeout: defaultReadHeaderTimeout, ReadTimeout: defaultReadTimeout, WriteTimeout: defaultReadTimeout, IdleTimeout: defaultIdleTimeout}
}

func readStubRequest(r *http.Request) (string, bool) {
	if r.Body == nil {
		return "stub-model", false
	}
	defer func() { _ = r.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var p struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(raw, &p)
	return defaultStr(p.Model, "stub-model"), p.Stream
}

func handleModelStubOpenAIChat(w http.ResponseWriter, r *http.Request) {
	m, stream := readStubRequest(r)
	if stream {
		writeRawSSE(w, fmt.Sprintf("data: {\"id\":\"chatcmpl-smoke-1\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\ndata: [DONE]\n\n", m))
		return
	}
	writeRawJSON(w, fmt.Sprintf(`{"id":"chatcmpl-smoke-1","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`, m))
}

func handleModelStubOpenAIResponses(w http.ResponseWriter, r *http.Request) {
	m, stream := readStubRequest(r)
	resp := fmt.Sprintf(`{"id":"resp-smoke-1","object":"response","status":"completed","model":%q,"output":[{"type":"message","content":[{"type":"output_text","text":"{\"ok\":true}"}]}],"usage":{"input_tokens":12,"output_tokens":6,"total_tokens":18}}`, m)
	if stream {
		writeRawSSE(w, fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", resp))
		return
	}
	writeRawJSON(w, resp)
}

func handleModelStubAnthropic(w http.ResponseWriter, r *http.Request) {
	m, stream := readStubRequest(r)
	if stream {
		writeRawSSE(w, fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-smoke-1\",\"model\":%q,\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"ok\\\":true}\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":6}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", m))
		return
	}
	writeRawJSON(w, fmt.Sprintf(`{"id":"msg-smoke-1","type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input_tokens":12,"output_tokens":6}}`, m))
}

func handleModelStubGemini(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, ":generateContent") && !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
		http.NotFound(w, r)
		return
	}
	body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18}}`
	if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
		writeRawSSE(w, "data: "+body+"\n\n")
		return
	}
	writeRawJSON(w, body)
}

func writeRawJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body+"\n")
}
func writeRawSSE(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, body)
}
