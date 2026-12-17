package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	// MaxCheckOutputLines bounds emitted factory-check output for TrajectoryWatchdog and prompts.
	MaxCheckOutputLines = 150

	defaultUnaryTimeout      = 15 * time.Second
	maxErrorResponseBytes    = 32 << 10
	maxUnaryResponseBytes    = 4 << 20
	defaultHealthEndpoint    = "/global/health"
	defaultEventsEndpoint    = "/event"
	defaultProvidersEndpoint = "/provider"
)

// ErrSessionNotFound indicates OpenCode returned 404 for the requested session ID.
var ErrSessionNotFound = errors.New("opencode session not found")

// HTTPError reports a non-2xx HTTP status returned by `opencode serve`.
type HTTPError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

// Error formats the HTTP failure details.
func (e *HTTPError) Error() string {
	if strings.TrimSpace(e.Body) == "" {
		return fmt.Sprintf("opencode %s %s returned status %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("opencode %s %s returned status %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// ClientConfig configures the OpenAPI 3.1 HTTP + SSE client for `opencode serve`.
type ClientConfig struct {
	Endpoint         string
	ServerAuth       string
	HTTPClient       *http.Client
	StreamHTTPClient *http.Client
	Now              func() time.Time
}

// Client communicates with a running `opencode serve` instance over HTTP + SSE.
type Client struct {
	baseURL      *url.URL
	serverAuth   string
	httpClient   *http.Client
	streamClient *http.Client
	now          func() time.Time
}

// HealthResponse models GET /global/health output.
type HealthResponse struct {
	Healthy bool   `json:"healthy"`
	Version string `json:"version,omitempty"`
}

// Session models an OpenCode session object.
type Session struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Directory string `json:"directory,omitempty"`
}

// CreateSessionRequest configures POST /session.
type CreateSessionRequest struct {
	Title    string `json:"title,omitempty"`
	ParentID string `json:"parentID,omitempty"`
}

// PromptRequest configures POST /session/{id}/prompt_async.
type PromptRequest struct {
	Model  string
	System string
	Prompt string
}

// NewClient constructs a validated OpenCode HTTP + SSE client.
func NewClient(cfg ClientConfig) (*Client, error) {
	raw := strings.TrimSpace(cfg.Endpoint)
	if raw == "" {
		return nil, errors.New("opencode endpoint must not be empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid opencode endpoint %q", cfg.Endpoint)
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultUnaryTimeout}
	}
	streamClient := cfg.StreamHTTPClient
	if streamClient == nil {
		streamClient = &http.Client{
			Transport: httpClient.Transport,
			Timeout:   0,
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Client{
		baseURL:      parsed,
		serverAuth:   cfg.ServerAuth,
		httpClient:   httpClient,
		streamClient: streamClient,
		now:          nowFn,
	}, nil
}

// Health queries GET /global/health and fails if status != 200 or healthy == false.
func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var res HealthResponse
	raw, status, err := c.doJSON(ctx, http.MethodGet, defaultHealthEndpoint, nil)
	if err != nil {
		return HealthResponse{}, err
	}
	if status != http.StatusOK {
		return HealthResponse{}, &HTTPError{StatusCode: status, Method: http.MethodGet, Path: defaultHealthEndpoint, Body: string(raw)}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return HealthResponse{Healthy: true}, nil
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return HealthResponse{}, fmt.Errorf("decode health response: %w", err)
	}
	if !res.Healthy {
		return res, errors.New("opencode health reported healthy=false")
	}
	return res, nil
}

// CreateSession calls POST /session and returns the newly created Session.
func (c *Client) CreateSession(ctx context.Context, req CreateSessionRequest) (Session, error) {
	raw, status, err := c.doJSON(ctx, http.MethodPost, "/session", req)
	if err != nil {
		return Session{}, err
	}
	if status < 200 || status >= 300 {
		return Session{}, &HTTPError{StatusCode: status, Method: http.MethodPost, Path: "/session", Body: string(raw)}
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return Session{}, fmt.Errorf("decode session: %w", err)
	}
	if strings.TrimSpace(sess.ID) == "" {
		return Session{}, errors.New("opencode CreateSession returned empty session id")
	}
	return sess, nil
}

// GetSession retrieves sessionID via GET /session/{id}, returning ErrSessionNotFound on 404.
func (c *Client) GetSession(ctx context.Context, sessionID string) (Session, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return Session{}, ErrSessionNotFound
	}
	path := "/session/" + url.PathEscape(id)
	raw, status, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Session{}, err
	}
	if status == http.StatusNotFound {
		return Session{}, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	if status < 200 || status >= 300 {
		return Session{}, &HTTPError{StatusCode: status, Method: http.MethodGet, Path: path, Body: string(raw)}
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return Session{}, fmt.Errorf("decode session %s: %w", id, err)
	}
	if strings.TrimSpace(sess.ID) == "" {
		sess.ID = id
	}
	return sess, nil
}

// SendPromptAsync dispatches a prompt asynchronously to sessionID via POST /session/{id}/prompt_async.
func (c *Client) SendPromptAsync(ctx context.Context, sessionID string, req PromptRequest) error {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return errors.New("session_id must not be empty")
	}
	payload := buildPromptAsyncPayload(req)
	path := "/session/" + url.PathEscape(id) + "/prompt_async"
	raw, status, err := c.doJSON(ctx, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return &HTTPError{StatusCode: status, Method: http.MethodPost, Path: path, Body: string(raw)}
	}
	return nil
}

func buildPromptAsyncPayload(req PromptRequest) map[string]any {
	body := map[string]any{
		"parts": []map[string]string{
			{"type": "text", "text": req.Prompt},
		},
	}
	if strings.TrimSpace(req.System) != "" {
		body["system"] = req.System
	}
	if strings.TrimSpace(req.Model) != "" {
		prov, model := SplitModelID(req.Model)
		body["model"] = map[string]string{
			"providerID": prov,
			"modelID":    model,
		}
	}
	return body
}

// AbortSession cancels an in-flight prompt via POST /session/{id}/abort.
func (c *Client) AbortSession(ctx context.Context, sessionID string) error {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil
	}
	path := "/session/" + url.PathEscape(id) + "/abort"
	raw, status, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{})
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return &HTTPError{StatusCode: status, Method: http.MethodPost, Path: path, Body: string(raw)}
	}
	return nil
}

// ListModels queries GET /provider and translates OpenCode provider models into ModelInfo slices.
func (c *Client) ListModels(ctx context.Context) ([]agentruntime.ModelInfo, error) {
	raw, status, err := c.doJSON(ctx, http.MethodGet, defaultProvidersEndpoint, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &HTTPError{StatusCode: status, Method: http.MethodGet, Path: defaultProvidersEndpoint, Body: string(raw)}
	}
	return parseProviderModels(raw)
}

type providerListWire struct {
	All []providerWire `json:"all"`
}

type providerWire struct {
	ID     string               `json:"id"`
	Name   string               `json:"name"`
	Models map[string]modelWire `json:"models"`
}

type modelWire struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ToolCall bool   `json:"tool_call"`
	Limit    struct {
		Context int `json:"context"`
	} `json:"limit"`
}

func parseProviderModels(raw []byte) ([]agentruntime.ModelInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var providers []providerWire
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &providers); err != nil {
			return nil, fmt.Errorf("decode providers list: %w", err)
		}
	} else {
		var env providerListWire
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("decode providers response: %w", err)
		}
		providers = env.All
	}
	return flattenProviderModels(providers), nil
}

func flattenProviderModels(providers []providerWire) []agentruntime.ModelInfo {
	var out []agentruntime.ModelInfo
	for _, prov := range providers {
		modelKeys := make([]string, 0, len(prov.Models))
		for k := range prov.Models {
			modelKeys = append(modelKeys, k)
		}
		sort.Strings(modelKeys)
		for _, k := range modelKeys {
			mw := prov.Models[k]
			modelID := strings.TrimSpace(mw.ID)
			if modelID == "" {
				modelID = k
			}
			fullID := modelID
			if prov.ID != "" && !strings.Contains(modelID, "/") {
				fullID = prov.ID + "/" + modelID
			}
			out = append(out, agentruntime.ModelInfo{
				ID:            fullID,
				Provider:      prov.ID,
				Name:          mw.Name,
				ContextWindow: mw.Limit.Context,
				SupportsTools: mw.ToolCall,
				SupportsCache: true,
			})
		}
	}
	return out
}

// EventStream represents an open SSE connection to `opencode serve`.
type EventStream struct {
	body   io.ReadCloser
	reader *bufio.Reader
	now    func() time.Time
}

// OpenEventStream opens GET /event and waits for the 200 OK SSE response headers.
func (c *Client) OpenEventStream(ctx context.Context) (*EventStream, error) {
	req, err := c.newRequest(ctx, http.MethodGet, defaultEventsEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("open opencode event stream: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseBytes))
		_ = resp.Body.Close()
		return nil, &HTTPError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodGet,
			Path:       defaultEventsEndpoint,
			Body:       strings.TrimSpace(string(body)),
		}
	}
	return &EventStream{
		body:   resp.Body,
		reader: bufio.NewReaderSize(resp.Body, 64*1024),
		now:    c.now,
	}, nil
}

// Close closes the underlying SSE response body.
func (s *EventStream) Close() error {
	if s == nil || s.body == nil {
		return nil
	}
	return s.body.Close()
}

// StreamEvents opens /event and streams mapped StreamEvents until terminal completion,
// EOF, or ctx cancellation.
func (c *Client) StreamEvents(ctx context.Context, runID, sessionID string, out chan<- agentruntime.StreamEvent) error {
	stream, err := c.OpenEventStream(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	return stream.Pump(ctx, runID, sessionID, out)
}

// Pump reads SSE frames from s, maps them into agentruntime.StreamEvent values for
// (runID, sessionID), and emits them on out until terminal event, EOF, or ctx cancel.
func (s *EventStream) Pump(ctx context.Context, runID, sessionID string, out chan<- agentruntime.StreamEvent) error {
	seenUsage := make(map[string]struct{})
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		frame, err := readSSEFrame(s.reader)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(frame.data) > 0 {
			done, emitErr := s.handleSSEData(ctx, runID, sessionID, frame.data, seenUsage, out)
			if emitErr != nil {
				return emitErr
			}
			if done {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

type sseFrame struct {
	event string
	data  string
}

func readSSEFrame(r *bufio.Reader) (sseFrame, error) {
	var eventName string
	var dataLines []string
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if eventName != "" || len(dataLines) > 0 {
					return sseFrame{event: eventName, data: strings.Join(dataLines, "\n")}, err
				}
			} else if !strings.HasPrefix(trimmed, ":") {
				eventName, dataLines = parseSSELine(trimmed, eventName, dataLines)
			}
		}
		if err != nil {
			if eventName != "" || len(dataLines) > 0 {
				return sseFrame{event: eventName, data: strings.Join(dataLines, "\n")}, err
			}
			return sseFrame{}, err
		}
	}
}

func parseSSELine(line, eventName string, dataLines []string) (string, []string) {
	field, val, ok := strings.Cut(line, ":")
	if !ok {
		return eventName, dataLines
	}
	val = strings.TrimPrefix(val, " ")
	switch field {
	case "event":
		return val, dataLines
	case "data":
		return eventName, append(dataLines, val)
	default:
		return eventName, dataLines
	}
}

type rawSSEEnvelope struct {
	Type       string          `json:"type"`
	Properties json.RawMessage `json:"properties"`
	Payload    json.RawMessage `json:"payload"`
}

func (s *EventStream) handleSSEData(
	ctx context.Context,
	runID, sessionID, rawData string,
	seenUsage map[string]struct{},
	out chan<- agentruntime.StreamEvent,
) (bool, error) {
	trimmed := strings.TrimSpace(rawData)
	if trimmed == "" || trimmed == "[DONE]" {
		return false, nil
	}
	env, err := unwrapSSEEnvelope([]byte(trimmed))
	if err != nil {
		return false, nil
	}
	events, terminal := translateOpenCodeEvent(env.Type, env.Properties, runID, sessionID, s.now().UTC(), seenUsage)
	for _, ev := range events {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case out <- ev:
		}
	}
	return terminal, nil
}

func unwrapSSEEnvelope(raw []byte) (rawSSEEnvelope, error) {
	var env rawSSEEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return rawSSEEnvelope{}, err
	}
	if env.Type == "" && len(env.Payload) > 0 {
		var inner rawSSEEnvelope
		if err := json.Unmarshal(env.Payload, &inner); err != nil {
			return rawSSEEnvelope{}, err
		}
		return inner, nil
	}
	return env, nil
}

func translateOpenCodeEvent(
	evType string,
	propsRaw json.RawMessage,
	runID, sessionID string,
	ts time.Time,
	seenUsage map[string]struct{},
) ([]agentruntime.StreamEvent, bool) {
	switch evType {
	case "session.status":
		return parseSessionStatusEvent(propsRaw, runID, sessionID, ts)
	case "session.idle":
		return parseSessionIdleEvent(propsRaw, runID, sessionID, ts)
	case "session.error":
		return parseSessionErrorEvent(propsRaw, runID, sessionID, ts)
	case "message.part.updated":
		return parseMessagePartUpdated(propsRaw, runID, sessionID, ts, seenUsage), false
	case "message.part.delta":
		return parseMessagePartDelta(propsRaw, runID, sessionID, ts), false
	case "message.updated":
		return parseMessageUpdated(propsRaw, runID, sessionID, ts, seenUsage), false
	default:
		return nil, false
	}
}

func matchesSession(got, want string) bool {
	if want == "" || got == "" {
		return true
	}
	return got == want
}

func parseSessionStatusEvent(propsRaw json.RawMessage, runID, sessionID string, ts time.Time) ([]agentruntime.StreamEvent, bool) {
	var p struct {
		SessionID string `json:"sessionID"`
		Status    struct {
			Type string `json:"type"`
		} `json:"status"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.SessionID, sessionID) {
		return nil, false
	}
	switch p.Status.Type {
	case "idle":
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventCompleted,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			Final:     true,
		}}, true
	case "busy", "retry":
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventStatus,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			Content:   p.Status.Type,
		}}, false
	default:
		return nil, false
	}
}

func parseSessionIdleEvent(propsRaw json.RawMessage, runID, sessionID string, ts time.Time) ([]agentruntime.StreamEvent, bool) {
	var p struct {
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.SessionID, sessionID) {
		return nil, false
	}
	return []agentruntime.StreamEvent{{
		Type:      agentruntime.StreamEventCompleted,
		Timestamp: ts,
		RunID:     runID,
		SessionID: sessionID,
		Final:     true,
	}}, true
}

func parseSessionErrorEvent(propsRaw json.RawMessage, runID, sessionID string, ts time.Time) ([]agentruntime.StreamEvent, bool) {
	var p struct {
		SessionID string          `json:"sessionID"`
		Error     json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.SessionID, sessionID) {
		return nil, false
	}
	msg := extractOpenCodeErrorMsg(p.Error)
	if msg == "" {
		msg = "opencode session error"
	}
	return []agentruntime.StreamEvent{{
		Type:      agentruntime.StreamEventError,
		Timestamp: ts,
		RunID:     runID,
		SessionID: sessionID,
		Error:     msg,
		Final:     true,
	}}, true
}

func extractOpenCodeErrorMsg(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	var obj struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return ""
	}
	if obj.Data.Message != "" {
		return obj.Data.Message
	}
	if obj.Message != "" {
		return obj.Message
	}
	return obj.Name
}

type partWire struct {
	ID          string         `json:"id"`
	SessionID   string         `json:"sessionID"`
	MessageID   string         `json:"messageID"`
	Type        string         `json:"type"`
	Text        string         `json:"text"`
	Tool        string         `json:"tool"`
	Cost        float64        `json:"cost"`
	UsageCounts *llmCountsWire `json:"tokens"`
	State       *toolStateWire `json:"state"`
}

type llmCountsWire struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

type toolStateWire struct {
	Status   string         `json:"status"`
	Input    map[string]any `json:"input"`
	Output   string         `json:"output"`
	Error    string         `json:"error"`
	Metadata map[string]any `json:"metadata"`
}

func parseMessagePartUpdated(
	propsRaw json.RawMessage,
	runID, sessionID string,
	ts time.Time,
	seenUsage map[string]struct{},
) []agentruntime.StreamEvent {
	var p struct {
		Part  partWire `json:"part"`
		Delta string   `json:"delta"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.Part.SessionID, sessionID) {
		return nil
	}
	switch p.Part.Type {
	case "text":
		text := p.Delta
		if text == "" {
			text = p.Part.Text
		}
		if text == "" {
			return nil
		}
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventOutput,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			Content:   text,
		}}
	case "tool":
		return translateToolPart(p.Part, runID, sessionID, ts)
	case "step-finish":
		return translateStepFinishUsage(p.Part, runID, sessionID, ts, seenUsage)
	default:
		return nil
	}
}

func parseMessagePartDelta(propsRaw json.RawMessage, runID, sessionID string, ts time.Time) []agentruntime.StreamEvent {
	var p struct {
		SessionID string `json:"sessionID"`
		Field     string `json:"field"`
		Delta     string `json:"delta"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.SessionID, sessionID) {
		return nil
	}
	if p.Delta == "" || (p.Field != "" && p.Field != "text") {
		return nil
	}
	return []agentruntime.StreamEvent{{
		Type:      agentruntime.StreamEventOutput,
		Timestamp: ts,
		RunID:     runID,
		SessionID: sessionID,
		Content:   p.Delta,
	}}
}

func parseMessageUpdated(
	propsRaw json.RawMessage,
	runID, sessionID string,
	ts time.Time,
	seenUsage map[string]struct{},
) []agentruntime.StreamEvent {
	var p struct {
		Info struct {
			ID          string          `json:"id"`
			SessionID   string          `json:"sessionID"`
			Role        string          `json:"role"`
			ModelID     string          `json:"modelID"`
			Provider    string          `json:"providerID"`
			Cost        float64         `json:"cost"`
			UsageCounts *llmCountsWire  `json:"tokens"`
			Error       json.RawMessage `json:"error"`
		} `json:"info"`
	}
	if err := json.Unmarshal(propsRaw, &p); err != nil || !matchesSession(p.Info.SessionID, sessionID) {
		return nil
	}
	if p.Info.Role != "assistant" {
		return nil
	}
	if msg := extractOpenCodeErrorMsg(p.Info.Error); msg != "" {
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventError,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			Error:     msg,
		}}
	}
	if p.Info.UsageCounts == nil {
		return nil
	}
	key := "msg:" + p.Info.ID
	if p.Info.ID != "" {
		if _, exists := seenUsage[key]; exists {
			return nil
		}
		if _, hasStep := seenUsage["msgstep:"+p.Info.ID]; hasStep {
			return nil
		}
		seenUsage[key] = struct{}{}
	}
	return []agentruntime.StreamEvent{buildUsageStreamEvent(runID, sessionID, p.Info.ModelID, p.Info.Provider, *p.Info.UsageCounts, p.Info.Cost, ts)}
}

func translateStepFinishUsage(
	part partWire,
	runID, sessionID string,
	ts time.Time,
	seenUsage map[string]struct{},
) []agentruntime.StreamEvent {
	if part.UsageCounts == nil {
		return nil
	}
	if part.ID != "" {
		key := "part:" + part.ID
		if _, exists := seenUsage[key]; exists {
			return nil
		}
		seenUsage[key] = struct{}{}
	}
	if part.MessageID != "" {
		seenUsage["msgstep:"+part.MessageID] = struct{}{}
	}
	return []agentruntime.StreamEvent{buildUsageStreamEvent(runID, sessionID, "", "", *part.UsageCounts, part.Cost, ts)}
}

func buildUsageStreamEvent(
	runID, sessionID, model, provider string,
	counts llmCountsWire,
	costUSD float64,
	ts time.Time,
) agentruntime.StreamEvent {
	u := core.LLMUsage{
		InputTokens:      counts.Input,
		OutputTokens:     counts.Output + counts.Reasoning,
		CacheReadTokens:  counts.Cache.Read,
		CacheWriteTokens: counts.Cache.Write,
		CostUSD:          costUSD,
	}
	total := u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
	return agentruntime.StreamEvent{
		Type:      agentruntime.StreamEventUsage,
		Timestamp: ts,
		RunID:     runID,
		SessionID: sessionID,
		Usage: &agentruntime.UsageReport{
			RunID:         runID,
			Model:         model,
			Provider:      provider,
			Usage:         u,
			TotalTokens:   total,
			Authoritative: false,
			Source:        "opencode_stream",
		},
	}
}

func translateToolPart(part partWire, runID, sessionID string, ts time.Time) []agentruntime.StreamEvent {
	if part.State == nil {
		return nil
	}
	toolName := strings.ToLower(strings.TrimSpace(part.Tool))
	switch part.State.Status {
	case "pending", "running":
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventToolCall,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			ToolName:  part.Tool,
			Content:   extractToolSummary(part.State.Input),
		}}
	case "completed", "error":
		return translateCompletedToolPart(part, toolName, runID, sessionID, ts)
	default:
		return nil
	}
}

func translateCompletedToolPart(part partWire, toolName, runID, sessionID string, ts time.Time) []agentruntime.StreamEvent {
	if isFactoryCheckTool(toolName, part.State.Input) {
		return []agentruntime.StreamEvent{buildFactoryCheckEvent(part, runID, sessionID, ts)}
	}
	if part.State.Status == "completed" && isFileMutatingTool(toolName) {
		filePath := extractFilePath(part.State.Input)
		return []agentruntime.StreamEvent{{
			Type:      agentruntime.StreamEventFileEdit,
			Timestamp: ts,
			RunID:     runID,
			SessionID: sessionID,
			ToolName:  part.Tool,
			FilePath:  filePath,
		}}
	}
	content := part.State.Output
	if content == "" {
		content = part.State.Error
	}
	return []agentruntime.StreamEvent{{
		Type:      agentruntime.StreamEventToolResult,
		Timestamp: ts,
		RunID:     runID,
		SessionID: sessionID,
		ToolName:  part.Tool,
		Content:   CapCheckOutputLines(content, MaxCheckOutputLines),
		Error:     part.State.Error,
	}}
}

func isFactoryCheckTool(toolName string, input map[string]any) bool {
	if toolName == "factory-check" {
		return true
	}
	if toolName != "bash" {
		return false
	}
	cmd := extractCommandString(input)
	return strings.Contains(cmd, "factory-check")
}

func isFileMutatingTool(toolName string) bool {
	switch toolName {
	case "edit", "write", "patch", "multiedit":
		return true
	default:
		return false
	}
}

func buildFactoryCheckEvent(part partWire, runID, sessionID string, ts time.Time) agentruntime.StreamEvent {
	cmd := extractCommandString(part.State.Input)
	if cmd == "" {
		cmd = part.Tool
	}
	rawOut := part.State.Output
	if rawOut == "" {
		rawOut = part.State.Error
	}
	if rawOut == "" && part.State.Metadata != nil {
		if metaOut, ok := part.State.Metadata["output"].(string); ok {
			rawOut = metaOut
		}
	}
	capped := CapCheckOutputLines(rawOut, MaxCheckOutputLines)
	exitCode := extractToolExitCode(part.State, capped)
	var checkHash string
	if exitCode != 0 {
		checkHash = ComputeCheckHash(capped)
	}
	return agentruntime.StreamEvent{
		Type:          agentruntime.StreamEventCheckResult,
		Timestamp:     ts,
		RunID:         runID,
		SessionID:     sessionID,
		ToolName:      part.Tool,
		CheckCommand:  cmd,
		CheckHash:     checkHash,
		CheckExitCode: exitCode,
		Content:       capped,
		Error:         part.State.Error,
	}
}

func extractToolExitCode(st *toolStateWire, output string) int {
	if st.Metadata != nil {
		for _, k := range []string{"exit", "exitCode", "exit_code"} {
			if code, ok := parseIntAny(st.Metadata[k]); ok {
				return code
			}
		}
	}
	if strings.Contains(output, "=== factory-check: FAIL") {
		return 1
	}
	if st.Status == "error" || strings.TrimSpace(st.Error) != "" {
		return 1
	}
	return 0
}

func parseIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

func extractCommandString(input map[string]any) string {
	for _, k := range []string{"command", "cmd"} {
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractFilePath(input map[string]any) string {
	for _, k := range []string{"filePath", "file_path", "path", "file", "target_file"} {
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractToolSummary(input map[string]any) string {
	if cmd := extractCommandString(input); cmd != "" {
		return cmd
	}
	return extractFilePath(input)
}

var (
	ansiEscapeRegex   = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	durationRegex     = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:ms|s)\b`)
	tempBuildDirRegex = regexp.MustCompile(`/tmp/go-build\d+`)
	isoTimestampRegex = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
)

// CapCheckOutputLines caps raw output to at most maxLines lines (defaulting to MaxCheckOutputLines).
func CapCheckOutputLines(raw string, maxLines int) string {
	if maxLines <= 0 {
		maxLines = MaxCheckOutputLines
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) <= maxLines {
		return normalized
	}
	omitted := len(lines) - (maxLines - 1)
	kept := make([]string, 0, maxLines)
	kept = append(kept, lines[:maxLines-1]...)
	kept = append(kept, fmt.Sprintf("... (%d more line(s) truncated)", omitted))
	return strings.Join(kept, "\n")
}

// NormalizeCheckOutput strips ANSI escape codes, volatile durations, timestamps,
// and temporary build paths so identical failing runs hash deterministically.
func NormalizeCheckOutput(raw string) string {
	clean := ansiEscapeRegex.ReplaceAllString(raw, "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = isoTimestampRegex.ReplaceAllString(clean, "<TS>")
	clean = tempBuildDirRegex.ReplaceAllString(clean, "/tmp/go-build")
	clean = durationRegex.ReplaceAllString(clean, "<DUR>")

	lines := strings.Split(clean, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return strings.Join(out, "\n")
}

// ComputeCheckHash returns the deterministic SHA-256 hex digest of normalized failing output.
func ComputeCheckHash(raw string) string {
	norm := NormalizeCheckOutput(raw)
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

func (c *Client) doJSON(ctx context.Context, method, reqPath string, payload any) ([]byte, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal %s %s payload: %w", method, reqPath, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := c.newRequest(ctx, method, reqPath, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("opencode %s %s: %w", method, reqPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUnaryResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read %s %s response: %w", method, reqPath, err)
	}
	return raw, resp.StatusCode, nil
}

func (c *Client) newRequest(ctx context.Context, method, reqPath string, body io.Reader) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u := *c.baseURL
	u.Path = strings.TrimRight(c.baseURL.Path, "/") + reqPath
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build request %s %s: %w", method, reqPath, err)
	}
	if strings.TrimSpace(c.serverAuth) != "" {
		req.SetBasicAuth("opencode", c.serverAuth)
	}
	return req, nil
}
