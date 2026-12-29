package llmproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultDirectMaxTokens   = 4096
	defaultMaxErrorBodyBytes = int64(64 << 10)
	anthropicAPIVersion      = "2023-06-01"
	streamReadChunkBytes     = 32 * 1024
	maxAliasResolutionHops   = 4
)

var (
	// ErrProviderNotConfigured indicates the resolved model's provider has no configured upstream/API key.
	ErrProviderNotConfigured = errors.New("llm provider not configured")
	// ErrUnknownModelAlias indicates ModelAlias is neither a configured alias nor a valid provider/model ref.
	ErrUnknownModelAlias = errors.New("unknown model alias")
	// ErrBudgetExhausted indicates BudgetPort rejected pre-flight reservation.
	ErrBudgetExhausted = errors.New("budget exhausted")
	// ErrMalformedJSON indicates the completed response did not contain valid JSON output.
	ErrMalformedJSON = errors.New("malformed completion json")
	// ErrResponseTooLarge indicates an upstream response exceeded MaxResponseBytes.
	ErrResponseTooLarge = errors.New("response body exceeds maximum allowed size")
	// ErrRedirectDisallowed indicates an upstream LLM endpoint returned a 3xx redirect,
	// which is refused to prevent forwarding provider credentials off-host.
	ErrRedirectDisallowed = errors.New("upstream redirect disallowed")

	// Compile-time interface verification for core.LLMCompletionPort.
	_ core.LLMCompletionPort = (*DirectCompletionClient)(nil)
)

// DirectHTTPError reports a non-2xx HTTP status returned by an upstream LLM provider.
type DirectHTTPError struct {
	StatusCode int
	Body       string
}

// Error formats the upstream HTTP status and bounded body snippet.
func (e *DirectHTTPError) Error() string {
	if strings.TrimSpace(e.Body) == "" {
		return fmt.Sprintf("upstream returned status %d", e.StatusCode)
	}
	return fmt.Sprintf("upstream returned status %d: %s", e.StatusCode, e.Body)
}

// DirectCompletionConfig configures DirectCompletionClient (core.LLMCompletionPort).
type DirectCompletionConfig struct {
	Providers          map[metering.Provider]ProviderUpstreamConfig
	Models             config.ModelsConfig
	Pricing            *metering.PricingTable
	Budget             core.BudgetPort
	HTTPClient         *http.Client
	OpenAIEndpoint     metering.Endpoint
	DefaultMaxTokens   int
	DefaultTimeout     time.Duration
	PreflightAmountUSD float64
	DefaultPool        core.BudgetPool
	DefaultRepoName    string
	TaskCapUSD         float64
	RepoDailyCapUSD    float64
	GlobalDailyCapUSD  float64
	LeaseTTL           time.Duration
	MaxResponseBytes   int64
	Clock              core.Clock
}

// DirectCompletionClient executes single-shot structured JSON completions over
// streaming SSE directly from the host, invoking OnHeadersReady on 2xx header
// receipt, emitting provider-aware prompt cache directives, and sharing
// internal/llmproxy/metering and core.BudgetPort accounting with DualBridgeProxy.
type DirectCompletionClient struct {
	providers          map[metering.Provider]parsedUpstream
	aliases            map[string]string
	pricing            *metering.PricingTable
	budget             core.BudgetPort
	httpClient         *http.Client
	openAIEndpoint     metering.Endpoint
	defaultMaxTokens   int
	defaultTimeout     time.Duration
	preflightAmountUSD float64
	defaultPool        core.BudgetPool
	defaultRepoName    string
	taskCapUSD         float64
	repoDailyCapUSD    float64
	globalDailyCapUSD  float64
	leaseTTL           time.Duration
	maxResponseBytes   int64
	clock              core.Clock
	classifier         *secretclassifier.Classifier
	reqSeq             atomic.Uint64
}

// NewDirectCompletionClient constructs a validated DirectCompletionClient.
func NewDirectCompletionClient(cfg DirectCompletionConfig) (*DirectCompletionClient, error) {
	upstreams, err := validateUpstreamProviders(cfg.Providers)
	if err != nil {
		return nil, err
	}
	openAIEndpoint, err := resolveOpenAIEndpoint(cfg.OpenAIEndpoint)
	if err != nil {
		return nil, err
	}
	if err := validateDirectNumbers(cfg); err != nil {
		return nil, err
	}
	defaultPool, err := resolveDefaultPool(cfg.DefaultPool)
	if err != nil {
		return nil, err
	}
	pricing, err := resolvePricingTable(cfg.Pricing, cfg.Models.PricingUSDPer1M)
	if err != nil {
		return nil, err
	}

	clk := cfg.Clock
	if clk == nil {
		clk = utcWallClock{}
	}
	httpClient := buildNoRedirectHTTPClient(cfg.HTTPClient)
	defaultMaxTok := cfg.DefaultMaxTokens
	if defaultMaxTok == 0 {
		defaultMaxTok = defaultDirectMaxTokens
	}
	classifier := secretclassifier.New()
	for _, up := range upstreams {
		if len(up.cred) > 0 {
			classifier.RegisterLiteral("direct_provider_key_"+string(up.providerName), up.cred)
		}
		if tok := up.tokenSource.Token(); len(tok) > 0 {
			classifier.RegisterLiteral("direct_oauth_"+string(up.providerName), tok)
		}
	}

	return &DirectCompletionClient{
		providers:          upstreams,
		aliases:            cloneAliases(cfg.Models.Aliases),
		pricing:            pricing,
		budget:             cfg.Budget,
		httpClient:         httpClient,
		openAIEndpoint:     openAIEndpoint,
		defaultMaxTokens:   defaultMaxTok,
		defaultTimeout:     cfg.DefaultTimeout,
		preflightAmountUSD: defaultFloat(cfg.PreflightAmountUSD, defaultPreflightAmountUSD),
		defaultPool:        defaultPool,
		defaultRepoName:    strings.TrimSpace(cfg.DefaultRepoName),
		taskCapUSD:         cfg.TaskCapUSD,
		repoDailyCapUSD:    cfg.RepoDailyCapUSD,
		globalDailyCapUSD:  cfg.GlobalDailyCapUSD,
		leaseTTL:           cfg.LeaseTTL,
		maxResponseBytes:   defaultInt64(cfg.MaxResponseBytes, defaultMaxResponseBodyBytes),
		clock:              clk,
		classifier:         classifier,
	}, nil
}

func buildNoRedirectHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{
			Transport:     resolveTransport(nil),
			CheckRedirect: rejectUpstreamRedirects,
		}
	}
	cloned := *base
	if cloned.Transport == nil {
		cloned.Transport = resolveTransport(nil)
	}
	cloned.CheckRedirect = rejectUpstreamRedirects
	return &cloned
}

func rejectUpstreamRedirects(req *http.Request, _ []*http.Request) error {
	if req != nil && req.URL != nil {
		return fmt.Errorf("%w: refusing redirect to %s://%s%s", ErrRedirectDisallowed, req.URL.Scheme, req.URL.Host, req.URL.Path)
	}
	return ErrRedirectDisallowed
}

func resolveOpenAIEndpoint(ep metering.Endpoint) (metering.Endpoint, error) {
	switch ep {
	case metering.EndpointAuto, metering.EndpointOpenAIResponses:
		return metering.EndpointOpenAIResponses, nil
	case metering.EndpointOpenAIChatCompletions:
		return metering.EndpointOpenAIChatCompletions, nil
	case metering.EndpointAnthropicMessages, metering.EndpointGoogleGenerateContent:
		return "", fmt.Errorf("%w: unsupported openai endpoint %q", ErrInvalidRequest, ep)
	default:
		return "", fmt.Errorf("%w: unsupported openai endpoint %q", ErrInvalidRequest, ep)
	}
}

func validateDirectNumbers(cfg DirectCompletionConfig) error {
	if cfg.DefaultMaxTokens < 0 {
		return fmt.Errorf("%w: default_max_tokens must be >= 0", ErrInvalidRequest)
	}
	if cfg.MaxResponseBytes < 0 {
		return fmt.Errorf("%w: max_response_bytes must be >= 0", ErrInvalidRequest)
	}
	checks := []struct {
		name string
		val  float64
	}{
		{"preflight_amount_usd", cfg.PreflightAmountUSD},
		{"task_cap_usd", cfg.TaskCapUSD},
		{"repo_daily_cap_usd", cfg.RepoDailyCapUSD},
		{"global_daily_cap_usd", cfg.GlobalDailyCapUSD},
	}
	for _, c := range checks {
		if math.IsNaN(c.val) || math.IsInf(c.val, 0) || c.val < 0 {
			return fmt.Errorf("%w: %s must be finite and >= 0", ErrInvalidRequest, c.name)
		}
	}
	return nil
}

func resolveDefaultPool(pool core.BudgetPool) (core.BudgetPool, error) {
	if pool == "" {
		return core.BudgetPoolFactory, nil
	}
	if !pool.IsValid() {
		return "", fmt.Errorf("%w: invalid budget pool %q", ErrInvalidRequest, pool)
	}
	return pool, nil
}

func resolvePricingTable(tbl *metering.PricingTable, prices map[string]config.ModelPricing) (*metering.PricingTable, error) {
	if tbl != nil {
		return tbl, nil
	}
	if len(prices) == 0 {
		return nil, nil
	}
	return metering.NewPricingTable(prices)
}

func cloneAliases(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		tk := strings.TrimSpace(k)
		tv := strings.TrimSpace(v)
		if tk != "" && tv != "" {
			out[tk] = tv
		}
	}
	return out
}

type resolvedModel struct {
	provider  metering.Provider
	canonical string
	bare      string
	upstream  parsedUpstream
}

type directBudgetHold struct {
	active        bool
	reservationID string
	runID         string
	claimEpoch    int64
}

// CompleteJSON runs a single-shot streaming SSE completion, invokes
// req.OnHeadersReady right upon receiving 2xx headers, settles or releases
// BudgetPort, and validates the extracted JSON output into RawJSON.
func (c *DirectCompletionClient) CompleteJSON(ctx context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	schema, err := validateCompletionRequest(ctx, req)
	if err != nil {
		return core.LLMCompletionResponse{}, err
	}
	target, err := c.resolveModel(req.ModelAlias)
	if err != nil {
		return core.LLMCompletionResponse{}, err
	}

	hold, err := c.reserveBudget(ctx, req)
	if err != nil {
		return core.LLMCompletionResponse{}, err
	}

	callCtx, cancel := c.withRequestTimeout(ctx, req.Timeout)
	defer cancel()

	built, err := c.buildProviderRequest(callCtx, target, req, schema)
	if err != nil {
		c.releaseHoldOnFailure(ctx, hold)
		return core.LLMCompletionResponse{}, err
	}

	resp, err := c.httpClient.Do(built.httpReq)
	if err != nil {
		return core.LLMCompletionResponse{}, c.handleDoFailure(ctx, hold, resp, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := c.redact(readBoundedErrorBody(resp.Body))
		c.releaseHoldOnFailure(ctx, hold)
		return core.LLMCompletionResponse{}, &DirectHTTPError{StatusCode: resp.StatusCode, Body: errBody}
	}

	// Signal prefill completion right when 2xx headers arrive, before reading body.
	if req.OnHeadersReady != nil {
		req.OnHeadersReady()
	}

	return c.consumeAndFinalize(ctx, callCtx, resp, target, built, hold)
}

func (c *DirectCompletionClient) handleDoFailure(ctx context.Context, hold directBudgetHold, resp *http.Response, err error) error {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	c.releaseHoldOnFailure(ctx, hold)
	var urlErr *url.Error
	if errors.As(err, &urlErr) && errors.Is(urlErr.Err, ErrRedirectDisallowed) {
		return fmt.Errorf("execute completion request: %w", ErrRedirectDisallowed)
	}
	redacted := c.redact(err.Error())
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("execute completion request: %s: %w", redacted, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("execute completion request: %s: %w", redacted, context.Canceled)
	}
	return fmt.Errorf("execute completion request: %s", redacted)
}

func (c *DirectCompletionClient) redact(raw string) string {
	if raw == "" {
		return raw
	}
	if c != nil && c.classifier != nil {
		return c.classifier.Redact(raw)
	}
	return secretclassifier.New().Redact(raw)
}

func validateCompletionRequest(ctx context.Context, req core.LLMCompletionRequest) (json.RawMessage, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: context must not be nil", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateRequestLimitsAndPool(req); err != nil {
		return nil, err
	}
	if !hasAnyPromptText(req) {
		return nil, fmt.Errorf("%w: prompt content must not be empty", ErrInvalidRequest)
	}
	return validateJSONSchema(req.JSONSchema)
}

func validateRequestLimitsAndPool(req core.LLMCompletionRequest) error {
	if req.ClaimEpoch < 0 {
		return fmt.Errorf("%w: claim_epoch must be >= 0", ErrInvalidRequest)
	}
	if req.MaxTokens < 0 {
		return fmt.Errorf("%w: max_tokens must be >= 0", ErrInvalidRequest)
	}
	if math.IsNaN(req.Temperature) || math.IsInf(req.Temperature, 0) || req.Temperature < 0 {
		return fmt.Errorf("%w: temperature must be finite and >= 0", ErrInvalidRequest)
	}
	if req.Pool != "" && !req.Pool.IsValid() {
		return fmt.Errorf("%w: invalid budget pool %q", ErrInvalidRequest, req.Pool)
	}
	return nil
}

func hasAnyPromptText(req core.LLMCompletionRequest) bool {
	return strings.TrimSpace(req.SystemPrompt) != "" ||
		strings.TrimSpace(req.StaticPrefix) != "" ||
		strings.TrimSpace(req.UserPrompt) != ""
}

func validateJSONSchema(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, fmt.Errorf("%w: json_schema must be a valid JSON object", ErrInvalidRequest)
	}
	return json.RawMessage(trimmed), nil
}

// RotateProviderToken atomically swaps the active OAuth/subscription bearer token
// for an oauth_rotating provider without data races.
func (c *DirectCompletionClient) RotateProviderToken(provider metering.Provider, newToken string) error {
	return rotateProviderInMap(c.providers, provider, newToken, c.classifier)
}

func (c *DirectCompletionClient) resolveModel(rawAlias string) (resolvedModel, error) {
	cur := strings.TrimSpace(rawAlias)
	if cur == "" {
		return resolvedModel{}, fmt.Errorf("%w: model_alias must not be empty", ErrUnknownModelAlias)
	}
	for hop := 0; hop < maxAliasResolutionHops; hop++ {
		next, ok := c.aliases[cur]
		if !ok {
			break
		}
		cur = strings.TrimSpace(next)
	}

	providerStr, rest, hasSlash := strings.Cut(cur, "/")
	if !hasSlash {
		return resolvedModel{}, fmt.Errorf("%w: %q", ErrUnknownModelAlias, rawAlias)
	}
	provider := metering.Provider(strings.ToLower(strings.TrimSpace(providerStr)))
	upstream, configured := c.providers[provider]
	if !configured {
		if _, isBuiltIn := config.InferProviderProtocol(string(provider)); isBuiltIn {
			return resolvedModel{}, fmt.Errorf("%w: %s (model %q)", ErrProviderNotConfigured, provider, cur)
		}
		return resolvedModel{}, fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, providerStr)
	}
	canonical, bare, ok := normalizeModelForNamedProvider(provider, upstream.protocol, string(provider)+"/"+strings.TrimSpace(rest))
	if !ok {
		return resolvedModel{}, fmt.Errorf("%w: invalid model %q", ErrInvalidRequest, cur)
	}
	return resolvedModel{
		provider:  provider,
		canonical: canonical,
		bare:      bare,
		upstream:  upstream,
	}, nil
}

func (c *DirectCompletionClient) reserveBudget(ctx context.Context, req core.LLMCompletionRequest) (directBudgetHold, error) {
	if c.budget == nil {
		return directBudgetHold{}, nil
	}
	pool := req.Pool
	if pool == "" {
		pool = c.defaultPool
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = "direct-" + strconv.FormatUint(c.reqSeq.Add(1), 10)
	}
	repo := firstNonEmpty(req.RepoFullName, c.defaultRepoName, "direct")
	taskKey := firstNonEmpty(req.TaskKey, runID)

	res, err := c.budget.Reserve(ctx, core.BudgetReserveRequest{
		RunID:             runID,
		RepoFullName:      repo,
		TaskKey:           taskKey,
		Pool:              pool,
		ClaimEpoch:        req.ClaimEpoch,
		AmountUSD:         c.preflightAmountUSD,
		TaskCapUSD:        c.taskCapUSD,
		RepoDailyCapUSD:   c.repoDailyCapUSD,
		GlobalDailyCapUSD: c.globalDailyCapUSD,
		TTL:               c.leaseTTL,
	})
	if err != nil {
		return directBudgetHold{}, fmt.Errorf("reserve budget: %w", err)
	}
	if !res.Allowed {
		reason := strings.TrimSpace(res.Reason)
		if reason == "" {
			reason = "cap exceeded"
		}
		return directBudgetHold{}, fmt.Errorf("%w: %s", ErrBudgetExhausted, reason)
	}
	return directBudgetHold{
		active:        true,
		reservationID: res.ReservationID,
		runID:         runID,
		claimEpoch:    req.ClaimEpoch,
	}, nil
}

func (c *DirectCompletionClient) settleHold(ctx context.Context, hold directBudgetHold, actualUSD float64) error {
	if !hold.active || c.budget == nil {
		return nil
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultSettleTimeout)
	defer cancel()
	return c.budget.Settle(settleCtx, core.BudgetSettleRequest{
		ReservationID: hold.reservationID,
		RunID:         hold.runID,
		ClaimEpoch:    hold.claimEpoch,
		ActualUSD:     actualUSD,
	})
}

func (c *DirectCompletionClient) releaseHoldOnFailure(ctx context.Context, hold directBudgetHold) {
	if !hold.active || c.budget == nil {
		return
	}
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultSettleTimeout)
	defer cancel()
	_ = c.budget.Release(relCtx, hold.reservationID, hold.claimEpoch)
}

func (c *DirectCompletionClient) withRequestTimeout(ctx context.Context, reqTimeout time.Duration) (context.Context, context.CancelFunc) {
	timeout := reqTimeout
	if timeout <= 0 {
		timeout = c.defaultTimeout
	}
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

type builtCompletionRequest struct {
	httpReq      *http.Request
	endpoint     metering.Endpoint
	cacheApplied bool
}

func (c *DirectCompletionClient) buildProviderRequest(
	ctx context.Context,
	target resolvedModel,
	req core.LLMCompletionRequest,
	schema json.RawMessage,
) (builtCompletionRequest, error) {
	authHdr, authVal, err := target.upstream.resolveAuthHeader()
	if err != nil {
		return builtCompletionRequest{}, err
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 && target.upstream.protocol == config.ProviderProtocolAnthropic {
		maxTokens = c.defaultMaxTokens
	}

	var (
		endpoint     metering.Endpoint
		reqPath      string
		rawQuery     string
		payload      any
		cacheApplied bool
	)

	switch target.upstream.protocol {
	case config.ProviderProtocolAnthropic:
		endpoint = metering.EndpointAnthropicMessages
		reqPath = string(endpoint)
		payload, cacheApplied = buildAnthropicPayload(target.bare, req, schema, maxTokens)
	case config.ProviderProtocolOpenAIChat, config.ProviderProtocolOpenAIResponses:
		endpoint = c.resolveDirectOpenAIEndpoint(target)
		reqPath = string(endpoint)
		payload, cacheApplied = buildOpenAIPayload(endpoint, target.bare, req, schema, maxTokens)
	case config.ProviderProtocolGoogle:
		endpoint = metering.EndpointGoogleGenerateContent
		reqPath = "/v1beta/models/" + target.bare + ":streamGenerateContent"
		rawQuery = "alt=sse"
		payload, cacheApplied = buildGeminiPayload(req, schema, maxTokens)
	default:
		return builtCompletionRequest{}, fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, target.upstream.protocol)
	}

	bodyBytes, err := marshalJSONNoEscape(payload)
	if err != nil {
		return builtCompletionRequest{}, fmt.Errorf("marshal %s request: %w", target.provider, err)
	}
	targetURL := joinUpstreamURL(target.upstream.baseURL, reqPath, rawQuery)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return builtCompletionRequest{}, fmt.Errorf("create %s request: %w", target.provider, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if target.upstream.protocol == config.ProviderProtocolAnthropic {
		httpReq.Header.Set("anthropic-version", anthropicAPIVersion)
	}
	if authHdr != "" {
		httpReq.Header.Set(authHdr, authVal)
	}

	return builtCompletionRequest{
		httpReq:      httpReq,
		endpoint:     endpoint,
		cacheApplied: cacheApplied,
	}, nil
}

func (c *DirectCompletionClient) resolveDirectOpenAIEndpoint(target resolvedModel) metering.Endpoint {
	if target.upstream.protocol == config.ProviderProtocolOpenAIChat {
		return metering.EndpointOpenAIChatCompletions
	}
	if !target.upstream.protocolExplicit && target.provider == metering.ProviderOpenAI {
		return c.openAIEndpoint
	}
	return metering.EndpointOpenAIResponses
}

func buildAnthropicPayload(
	bareModel string,
	req core.LLMCompletionRequest,
	schema json.RawMessage,
	maxTokens int,
) (map[string]any, bool) {
	payload := map[string]any{
		"model":      bareModel,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if req.Temperature > 0 {
		payload["temperature"] = req.Temperature
	}
	if len(schema) > 0 {
		payload["output_config"] = map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"schema": schema,
			},
		}
	}

	cacheApplied := assignAnthropicPrompts(payload, req)
	return payload, cacheApplied
}

func assignAnthropicPrompts(payload map[string]any, req core.LLMCompletionRequest) bool {
	ephemeral := map[string]string{"type": "ephemeral"}
	hasSystem := req.SystemPrompt != ""
	hasStatic := req.StaticPrefix != ""
	hasUser := req.UserPrompt != ""

	if req.EnablePromptCache && hasStatic {
		if hasSystem {
			payload["system"] = req.SystemPrompt
		}
		msgs := []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": req.StaticPrefix, "cache_control": ephemeral},
				},
			},
		}
		if hasUser {
			msgs = append(msgs, map[string]any{
				"role":    "user",
				"content": []map[string]any{{"type": "text", "text": req.UserPrompt}},
			})
		}
		payload["messages"] = msgs
		return true
	}

	if req.EnablePromptCache && hasSystem {
		payload["system"] = []map[string]any{
			{"type": "text", "text": req.SystemPrompt, "cache_control": ephemeral},
		}
		if hasUser {
			payload["messages"] = []map[string]any{
				{"role": "user", "content": []map[string]any{{"type": "text", "text": req.UserPrompt}}},
			}
		}
		return true
	}

	if hasSystem {
		payload["system"] = req.SystemPrompt
	}
	payload["messages"] = buildPlainAnthropicMessages(req.StaticPrefix, req.UserPrompt)
	return false
}

func buildPlainAnthropicMessages(staticPrefix, userPrompt string) []map[string]any {
	var parts []map[string]any
	if staticPrefix != "" {
		parts = append(parts, map[string]any{"type": "text", "text": staticPrefix})
	}
	if userPrompt != "" {
		parts = append(parts, map[string]any{"type": "text", "text": userPrompt})
	}
	return []map[string]any{{"role": "user", "content": parts}}
}

func buildOpenAIPayload(
	endpoint metering.Endpoint,
	bareModel string,
	req core.LLMCompletionRequest,
	schema json.RawMessage,
	maxTokens int,
) (map[string]any, bool) {
	cacheKey, cacheApplied := resolveOpenAICacheKey(req)
	if endpoint == metering.EndpointOpenAIChatCompletions {
		return buildOpenAIChatPayload(bareModel, req, schema, maxTokens, cacheKey, cacheApplied), cacheApplied
	}
	return buildOpenAIResponsesPayload(bareModel, req, schema, maxTokens, cacheKey, cacheApplied), cacheApplied
}

func resolveOpenAICacheKey(req core.LLMCompletionRequest) (string, bool) {
	if !req.EnablePromptCache {
		return "", false
	}
	if explicit := strings.TrimSpace(req.CacheKey); explicit != "" {
		return explicit, true
	}
	if req.SystemPrompt == "" && req.StaticPrefix == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(req.SystemPrompt + "\x00" + req.StaticPrefix))
	return "asf-" + hex.EncodeToString(sum[:]), true
}

func buildOpenAIResponsesPayload(
	bareModel string,
	req core.LLMCompletionRequest,
	schema json.RawMessage,
	maxTokens int,
	cacheKey string,
	cacheApplied bool,
) map[string]any {
	payload := map[string]any{
		"model":  bareModel,
		"stream": true,
	}
	if req.SystemPrompt != "" {
		payload["instructions"] = req.SystemPrompt
	}
	var content []map[string]any
	if req.StaticPrefix != "" {
		content = append(content, map[string]any{"type": "input_text", "text": req.StaticPrefix})
	}
	if req.UserPrompt != "" {
		content = append(content, map[string]any{"type": "input_text", "text": req.UserPrompt})
	}
	payload["input"] = []map[string]any{{"role": "user", "content": content}}
	if maxTokens > 0 {
		payload["max_output_tokens"] = maxTokens
	}
	if req.Temperature > 0 {
		payload["temperature"] = req.Temperature
	}
	if cacheApplied {
		payload["prompt_cache_key"] = cacheKey
	}
	payload["text"] = map[string]any{"format": buildOpenAITextFormat(schema)}
	return payload
}

func buildOpenAITextFormat(schema json.RawMessage) map[string]any {
	if len(schema) == 0 {
		return map[string]any{"type": "json_object"}
	}
	return map[string]any{
		"type":   "json_schema",
		"name":   "completion_response",
		"strict": true,
		"schema": schema,
	}
}

func buildOpenAIChatPayload(
	bareModel string,
	req core.LLMCompletionRequest,
	schema json.RawMessage,
	maxTokens int,
	cacheKey string,
	cacheApplied bool,
) map[string]any {
	payload := map[string]any{
		"model":          bareModel,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	var msgs []map[string]any
	if req.SystemPrompt != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.SystemPrompt})
	}
	msgs = append(msgs, map[string]any{
		"role":    "user",
		"content": buildOpenAIChatUserContent(req.StaticPrefix, req.UserPrompt),
	})
	payload["messages"] = msgs
	if maxTokens > 0 {
		payload["max_completion_tokens"] = maxTokens
	}
	if req.Temperature > 0 {
		payload["temperature"] = req.Temperature
	}
	if cacheApplied {
		payload["prompt_cache_key"] = cacheKey
	}
	payload["response_format"] = buildOpenAIChatResponseFormat(schema)
	return payload
}

func buildOpenAIChatUserContent(staticPrefix, userPrompt string) any {
	if staticPrefix != "" && userPrompt != "" {
		return []map[string]any{
			{"type": "text", "text": staticPrefix},
			{"type": "text", "text": userPrompt},
		}
	}
	return firstNonEmpty(staticPrefix, userPrompt)
}

func buildOpenAIChatResponseFormat(schema json.RawMessage) map[string]any {
	if len(schema) == 0 {
		return map[string]any{"type": "json_object"}
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "completion_response",
			"strict": true,
			"schema": schema,
		},
	}
}

func buildGeminiPayload(
	req core.LLMCompletionRequest,
	schema json.RawMessage,
	maxTokens int,
) (map[string]any, bool) {
	payload := map[string]any{}
	if req.SystemPrompt != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.SystemPrompt}},
		}
	}
	var parts []map[string]any
	if req.StaticPrefix != "" {
		parts = append(parts, map[string]any{"text": req.StaticPrefix})
	}
	if req.UserPrompt != "" {
		parts = append(parts, map[string]any{"text": req.UserPrompt})
	}
	payload["contents"] = []map[string]any{{"role": "user", "parts": parts}}

	genCfg := map[string]any{
		"responseMimeType": "application/json",
	}
	if len(schema) > 0 {
		genCfg["responseSchema"] = schema
	}
	if maxTokens > 0 {
		genCfg["maxOutputTokens"] = maxTokens
	}
	if req.Temperature > 0 {
		genCfg["temperature"] = req.Temperature
	}
	payload["generationConfig"] = genCfg

	return payload, req.EnablePromptCache
}

func (c *DirectCompletionClient) consumeAndFinalize(
	parentCtx context.Context,
	callCtx context.Context,
	resp *http.Response,
	target resolvedModel,
	built builtCompletionRequest,
	hold directBudgetHold,
) (core.LLMCompletionResponse, error) {
	extractor, err := metering.NewStreamExtractor(target.upstream.wireProvider, built.endpoint)
	if err != nil {
		c.releaseHoldOnFailure(parentCtx, hold)
		return core.LLMCompletionResponse{}, err
	}

	collector := newDirectSSECollector(target.upstream.wireProvider, built.endpoint)
	streamErr := readSSEStream(callCtx, resp.Body, c.maxResponseBytes, extractor, collector)

	aborted := streamErr != nil || collector.isAborted()
	extractRes := extractor.Finalize(aborted)
	if !aborted && !collector.hasCompleteSignal(extractRes) {
		aborted = true
		extractRes = extractor.Finalize(true)
		streamErr = errors.New("upstream stream ended before completion")
	}

	outResp := c.buildCompletionResponse(target, built.cacheApplied, aborted, extractRes)
	settleErr := c.finalizeHold(parentCtx, hold, aborted, extractRes, outResp.Usage.CostUSD)
	if aborted {
		if streamErr == nil {
			streamErr = errors.New("upstream stream aborted")
		}
		return outResp, streamErr
	}

	rawJSON, jsonErr := extractStructuredJSON(collector.outputText())
	if jsonErr != nil {
		return outResp, jsonErr
	}
	outResp.RawJSON = rawJSON
	if settleErr != nil {
		return outResp, fmt.Errorf("settle budget: %w", settleErr)
	}
	return outResp, nil
}

func (c *DirectCompletionClient) buildCompletionResponse(
	target resolvedModel,
	cacheApplied bool,
	aborted bool,
	extractRes metering.ExtractResult,
) core.LLMCompletionResponse {
	usage, costUSD := calculateUsageCostForProvider(c.pricing, target.upstream.wireProvider, target.provider, extractRes.Model, target.canonical, extractRes.Raw)
	if costUSD == 0 && c.pricing != nil {
		usage, costUSD = calculateUsageCostForProvider(c.pricing, target.upstream.wireProvider, target.provider, target.bare, target.canonical, extractRes.Raw)
	}
	usage.CostUSD = costUSD
	return core.LLMCompletionResponse{
		Model:        firstNonEmpty(extractRes.Model, target.canonical),
		Provider:     string(target.provider),
		Usage:        usage,
		FinishReason: extractRes.FinishReason,
		CacheApplied: cacheApplied,
		Aborted:      aborted,
	}
}

func (c *DirectCompletionClient) finalizeHold(
	ctx context.Context,
	hold directBudgetHold,
	aborted bool,
	extractRes metering.ExtractResult,
	costUSD float64,
) error {
	if !hold.active || c.budget == nil {
		return nil
	}
	if aborted && !hasAnyMeteredUsage(extractRes, costUSD) {
		c.releaseHoldOnFailure(ctx, hold)
		return nil
	}
	return c.settleHold(ctx, hold, costUSD)
}

func hasAnyMeteredUsage(res metering.ExtractResult, costUSD float64) bool {
	return res.SawMessageStart ||
		res.SawFinalUsage ||
		res.DecodedDeltaBytes > 0 ||
		costUSD > 0
}

func readSSEStream(
	ctx context.Context,
	body io.Reader,
	maxBytes int64,
	extractor *metering.StreamExtractor,
	collector *directSSECollector,
) error {
	buf := make([]byte, streamReadChunkBytes)
	var totalRead int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			totalRead += int64(n)
			if maxBytes > 0 && totalRead > maxBytes {
				return ErrResponseTooLarge
			}
			chunk := buf[:n]
			_, _ = extractor.Write(chunk)
			collector.feed(chunk)
			if collector.sseErr != nil {
				return collector.sseErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				collector.flushPending()
				return collector.sseErr
			}
			return readErr
		}
	}
}

type directSSECollector struct {
	provider  metering.Provider
	endpoint  metering.Endpoint
	lineBuf   []byte
	pendingCR bool
	eventType string
	dataLines []string
	textBuf   strings.Builder
	jsonBuf   strings.Builder
	sawDone   bool
	sawFinish bool
	sseErr    error
}

func newDirectSSECollector(provider metering.Provider, endpoint metering.Endpoint) *directSSECollector {
	return &directSSECollector{
		provider: provider,
		endpoint: endpoint,
	}
}

func (s *directSSECollector) feed(chunk []byte) {
	for _, b := range chunk {
		if s.pendingCR {
			s.pendingCR = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' || b == '\n' {
			if b == '\r' {
				s.pendingCR = true
			}
			line := string(s.lineBuf)
			s.lineBuf = s.lineBuf[:0]
			s.consumeLine(line)
			continue
		}
		s.lineBuf = append(s.lineBuf, b)
	}
}

func (s *directSSECollector) flushPending() {
	if len(s.lineBuf) > 0 {
		line := string(s.lineBuf)
		s.lineBuf = s.lineBuf[:0]
		s.consumeLine(line)
	}
	if len(s.dataLines) > 0 {
		payload := strings.Join(s.dataLines, "\n")
		evType := s.eventType
		s.dataLines = nil
		s.eventType = ""
		s.handleEvent(evType, payload)
	}
}

func (s *directSSECollector) consumeLine(line string) {
	if line == "" {
		if len(s.dataLines) > 0 {
			payload := strings.Join(s.dataLines, "\n")
			evType := s.eventType
			s.dataLines = nil
			s.eventType = ""
			s.handleEvent(evType, payload)
		} else {
			s.eventType = ""
		}
		return
	}
	if strings.HasPrefix(line, ":") {
		return
	}
	field, val, hasColon := strings.Cut(line, ":")
	if hasColon && strings.HasPrefix(val, " ") {
		val = val[1:]
	}
	switch field {
	case "event":
		s.eventType = val
	case "data":
		s.dataLines = append(s.dataLines, val)
	}
}

func (s *directSSECollector) handleEvent(eventType, data string) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return
	}
	if trimmed == "[DONE]" {
		s.sawDone = true
		return
	}
	switch s.provider {
	case metering.ProviderAnthropic:
		s.handleAnthropic([]byte(trimmed), eventType)
	case metering.ProviderOpenAI:
		s.handleOpenAI([]byte(trimmed), eventType)
	case metering.ProviderGoogle:
		s.handleGoogle([]byte(trimmed), eventType)
	default:
	}
}

func (s *directSSECollector) handleAnthropic(data []byte, eventType string) {
	var env struct {
		Type  string `json:"type"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
	}
	if json.Unmarshal(data, &env) != nil {
		return
	}
	kind := firstNonEmpty(env.Type, eventType)
	if kind == "error" || env.Error != nil {
		s.recordSSEError(extractAnthropicErr(env.Error))
		return
	}
	switch kind {
	case "content_block_delta":
		s.appendAnthropicDelta(env.Delta)
	case "message_delta":
		if env.Delta != nil && env.Delta.StopReason != "" {
			s.sawFinish = true
		}
	case "message_stop":
		s.sawDone = true
	}
}

func (s *directSSECollector) appendAnthropicDelta(delta *struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}) {
	if delta == nil {
		return
	}
	switch delta.Type {
	case "text_delta":
		s.textBuf.WriteString(delta.Text)
	case "input_json_delta":
		s.jsonBuf.WriteString(delta.PartialJSON)
	}
}

func extractAnthropicErr(e *struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}) string {
	if e == nil {
		return "anthropic sse error"
	}
	return firstNonEmpty(e.Message, e.Type, "anthropic sse error")
}

func (s *directSSECollector) handleOpenAI(data []byte, eventType string) {
	if s.endpoint == metering.EndpointOpenAIResponses {
		s.handleOpenAIResponses(data, eventType)
		return
	}
	var chunk struct {
		Type    string `json:"type"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Delta        *struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return
	}
	if chunk.Error != nil || eventType == "error" {
		s.recordSSEError(extractOpenAIErr(chunk.Error))
		return
	}
	if strings.HasPrefix(chunk.Type, "response.") {
		s.handleOpenAIResponses(data, eventType)
		return
	}
	for _, ch := range chunk.Choices {
		if ch.Delta != nil && ch.Delta.Content != "" {
			s.textBuf.WriteString(ch.Delta.Content)
		}
		if ch.FinishReason != "" {
			s.sawFinish = true
		}
	}
}

func (s *directSSECollector) handleOpenAIResponses(data []byte, eventType string) {
	var evt struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
		Response *struct {
			Status string `json:"status"`
			Output []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &evt) != nil {
		return
	}
	kind := firstNonEmpty(evt.Type, eventType)
	if kind == "error" || kind == "response.failed" || evt.Error != nil {
		s.recordSSEError(extractOpenAIErr(evt.Error))
		return
	}
	if kind == "response.output_text.delta" {
		s.textBuf.WriteString(evt.Delta)
		return
	}
	if kind == "response.completed" || kind == "response.incomplete" {
		s.sawFinish = true
		if s.textBuf.Len() == 0 && evt.Response != nil {
			appendResponsesFallbackText(&s.textBuf, evt.Response.Output)
		}
	}
}

func appendResponsesFallbackText(dst *strings.Builder, out []struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
}) {
	for _, item := range out {
		for _, part := range item.Content {
			dst.WriteString(part.Text)
		}
	}
}

func extractOpenAIErr(e *struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}) string {
	if e == nil {
		return "openai sse error"
	}
	return firstNonEmpty(e.Message, e.Code, "openai sse error")
}

func (s *directSSECollector) handleGoogle(data []byte, eventType string) {
	var chunk struct {
		Error *struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      *struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return
	}
	if chunk.Error != nil || eventType == "error" {
		msg := "google sse error"
		if chunk.Error != nil {
			msg = firstNonEmpty(chunk.Error.Message, chunk.Error.Status, msg)
		}
		s.recordSSEError(msg)
		return
	}
	for _, cand := range chunk.Candidates {
		if cand.FinishReason != "" {
			s.sawFinish = true
		}
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			if !part.Thought {
				s.textBuf.WriteString(part.Text)
			}
		}
	}
}

func (s *directSSECollector) recordSSEError(msg string) {
	if s.sseErr == nil {
		s.sseErr = fmt.Errorf("upstream stream error: %s", msg)
	}
}

func (s *directSSECollector) isAborted() bool {
	return s.sseErr != nil
}

func (s *directSSECollector) hasCompleteSignal(res metering.ExtractResult) bool {
	switch s.provider {
	case metering.ProviderAnthropic:
		return s.sawDone || s.sawFinish || res.SawFinalUsage
	case metering.ProviderOpenAI:
		return s.sawDone || s.sawFinish || res.SawFinalUsage
	case metering.ProviderGoogle:
		return s.sawFinish || res.SawFinalUsage
	default:
		return false
	}
}

func (s *directSSECollector) outputText() string {
	if s.textBuf.Len() > 0 {
		return s.textBuf.String()
	}
	return s.jsonBuf.String()
}

func extractStructuredJSON(raw string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty completion output", ErrMalformedJSON)
	}
	if strings.HasPrefix(trimmed, "```") {
		unwrapped, ok := stripOuterMarkdownFence(trimmed)
		if !ok {
			return nil, fmt.Errorf("%w: unclosed or malformed markdown json fence", ErrMalformedJSON)
		}
		trimmed = unwrapped
	}
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, fmt.Errorf("%w: output must be a JSON object or array", ErrMalformedJSON)
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("%w: invalid json syntax", ErrMalformedJSON)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(trimmed)); err != nil {
		return nil, fmt.Errorf("%w: compact json: %w", ErrMalformedJSON, err)
	}
	return json.RawMessage(compacted.Bytes()), nil
}

func stripOuterMarkdownFence(s string) (string, bool) {
	nl := strings.IndexByte(s, '\n')
	if nl < 0 {
		return "", false
	}
	header := strings.TrimSpace(strings.TrimSuffix(s[:nl], "\r"))
	if !strings.HasPrefix(header, "```") {
		return "", false
	}
	lang := strings.TrimSpace(strings.TrimPrefix(header, "```"))
	if lang != "" && !strings.EqualFold(lang, "json") && !strings.EqualFold(lang, "jsonc") {
		return "", false
	}

	body := strings.TrimSpace(s[nl+1:])
	if !strings.HasSuffix(body, "```") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimSuffix(body, "```")), true
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func readBoundedErrorBody(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, defaultMaxErrorBodyBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
