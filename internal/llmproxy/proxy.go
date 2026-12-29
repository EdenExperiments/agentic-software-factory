package llmproxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	// DefaultWriterListenAddr is the default isolated writer bridge proxy address.
	DefaultWriterListenAddr = "10.200.28.1:18080"
	// DefaultUntrustedListenAddr is the default isolated untrusted bridge proxy address.
	DefaultUntrustedListenAddr = "10.200.29.1:18080"

	defaultReadHeaderTimeout    = 10 * time.Second
	defaultReadTimeout          = 60 * time.Second
	defaultWriteTimeout         = 15 * time.Minute
	defaultIdleTimeout          = 120 * time.Second
	defaultMaxRequestBodyBytes  = int64(32 << 20)
	defaultMaxResponseBodyBytes = int64(32 << 20)
	defaultPreflightAmountUSD   = 0.0001
	defaultSettleTimeout        = 5 * time.Second
	statusClientClosedRequest   = 499
)

// ProviderUpstreamConfig defines the upstream endpoint wire protocol, base URL,
// and host-held authentication configuration for a single named LLM provider.
type ProviderUpstreamConfig struct {
	Protocol    config.ProviderProtocol
	BaseURL     string
	AuthMode    config.ProviderAuthMode
	APIKey      string
	TokenSource *RotatingTokenSource
}

// ProvidersFromDaemonConfig resolves configured providers from DaemonConfig
// (skipping unset api_key/oauth_rotating env vars, always keeping auth_mode: none).
func ProvidersFromDaemonConfig(cfg config.LLMProxyConfig, getenv func(string) string) (map[metering.Provider]ProviderUpstreamConfig, error) {
	if getenv == nil {
		return nil, errors.New("getenv callback must not be nil")
	}
	out := make(map[metering.Provider]ProviderUpstreamConfig)
	for rawName, pcfg := range cfg.Providers {
		name := strings.ToLower(strings.TrimSpace(rawName))
		proto, ok := pcfg.EffectiveProtocol(name)
		if !config.IsValidProviderName(name) || !ok {
			return nil, fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, rawName)
		}
		baseURL := strings.TrimSpace(pcfg.BaseURL)
		if baseURL == "" {
			continue
		}
		if err := config.ValidateProviderBaseURL(baseURL); err != nil {
			return nil, fmt.Errorf("provider %s invalid base_url: %w", name, err)
		}
		if up, ok, err := resolveEnvProvider(name, proto, pcfg.EffectiveAuthMode(), baseURL, pcfg.APIKeyEnv, getenv); err != nil {
			return nil, err
		} else if ok {
			out[metering.Provider(name)] = up
		}
	}
	return out, nil
}

func resolveEnvProvider(name string, proto config.ProviderProtocol, mode config.ProviderAuthMode, baseURL, apiKeyEnv string, getenv func(string) string) (ProviderUpstreamConfig, bool, error) {
	up := ProviderUpstreamConfig{Protocol: proto, BaseURL: baseURL, AuthMode: mode}
	if mode == config.ProviderAuthModeNone {
		if strings.TrimSpace(apiKeyEnv) != "" {
			return ProviderUpstreamConfig{}, false, fmt.Errorf("provider %s api_key_env must be empty when auth_mode is \"none\"", name)
		}
		return up, true, nil
	}
	if !mode.IsValid() {
		return ProviderUpstreamConfig{}, false, fmt.Errorf("provider %s unsupported auth_mode %q", name, mode)
	}
	cred := strings.TrimSpace(getenv(apiKeyEnv))
	if len(cred) <= 0 {
		return ProviderUpstreamConfig{}, false, nil
	}
	if mode == config.ProviderAuthModeOAuthRotating {
		var err error
		up.TokenSource, err = NewRotatingTokenSource(cred, nil, "llmproxy_oauth_"+name)
		return up, err == nil, err
	}
	up.APIKey = cred
	return up, true, nil
}

// DualBridgeProxyConfig configures DualBridgeProxy listeners, upstreams,
// metering, and budget enforcement.
type DualBridgeProxyConfig struct {
	TransportMode        config.LLMProxyTransportMode
	HostGatewayHost      string
	WriterListenAddr     string
	UntrustedListenAddr  string
	AllowedEndpoints     []string
	Providers            map[metering.Provider]ProviderUpstreamConfig
	Registry             *RunTokenRegistry
	Pricing              *metering.PricingTable
	Budget               core.BudgetPort
	DeferSettlement      bool
	PreflightAmountUSD   float64
	LeaseTTL             time.Duration
	MaxConcurrentPerRun  int
	MaxRequestBodyBytes  int64
	MaxResponseBodyBytes int64
	UpstreamTransport    http.RoundTripper
	ReadHeaderTimeout    time.Duration
	ReadTimeout          time.Duration
	WriteTimeout         time.Duration
	IdleTimeout          time.Duration
	Clock                core.Clock
	Logger               *slog.Logger
	OnBudgetOverrun      func(runID string)
}

type parsedUpstream struct {
	providerName     metering.Provider
	protocol         config.ProviderProtocol
	protocolExplicit bool
	wireProvider     metering.Provider
	baseURL          *url.URL
	authMode         config.ProviderAuthMode
	cred             string
	tokenSource      *RotatingTokenSource
}

// DualBridgeProxy is an embedded host HTTP reverse proxy listening on separate
// writer and untrusted --internal bridge addresses with host-only provider
// credential injection, allowlists, 4-bucket metering, and budget enforcement.
type DualBridgeProxy struct {
	transportMode       config.LLMProxyTransportMode
	hostGatewayHost     string
	writerAddrConfig    string
	untrustedAddrConfig string
	writerSandboxURL    string
	untrustedSandboxURL string
	allowedEndpoints    []string
	providers           map[metering.Provider]parsedUpstream
	registry            *RunTokenRegistry
	classifier          *secretclassifier.Classifier
	pricing             *metering.PricingTable
	budget              core.BudgetPort
	deferSettlement     bool
	preflightAmountUSD  float64
	leaseTTL            time.Duration
	maxConcurrentPerRun int
	maxRequestBytes     int64
	maxResponseBytes    int64
	transport           http.RoundTripper
	readHeaderTimeout   time.Duration
	readTimeout         time.Duration
	writeTimeout        time.Duration
	idleTimeout         time.Duration
	clock               core.Clock
	logger              *slog.Logger
	onBudgetOverrun     func(runID string)

	reqSeq atomic.Uint64

	inflightMu sync.Mutex
	inflight   map[string]int

	srvMu         sync.Mutex
	started       bool
	writerLn      net.Listener
	untrustedLn   net.Listener
	writerSrv     *http.Server
	untrustedSrv  *http.Server
	serveWG       sync.WaitGroup
	writerHandler http.Handler
	untrustHandlr http.Handler
}

// NewDualBridgeProxy constructs a DualBridgeProxy after validating upstream configs.
func NewDualBridgeProxy(cfg DualBridgeProxyConfig) (*DualBridgeProxy, error) {
	upstreams, err := validateUpstreamProviders(cfg.Providers)
	if err != nil {
		return nil, err
	}
	if err := validateProxyNumbers(cfg); err != nil {
		return nil, err
	}
	proxyNetCfg := config.LLMProxyConfig{
		TransportMode:       cfg.TransportMode,
		HostGatewayHost:     cfg.HostGatewayHost,
		WriterListenAddr:    cfg.WriterListenAddr,
		UntrustedListenAddr: cfg.UntrustedListenAddr,
	}
	writerAddr, untrustedAddr, writerURL, untrustedURL, err := ResolveProxyTransport(proxyNetCfg)
	if err != nil {
		return nil, err
	}

	clk := cfg.Clock
	if clk == nil {
		clk = utcWallClock{}
	}
	reg := cfg.Registry
	if reg == nil {
		reg = NewRunTokenRegistry(RegistryConfig{
			Clock:      clk,
			Classifier: secretclassifier.New(),
		})
	}
	classifier := reg.classifier
	if classifier == nil {
		classifier = secretclassifier.New()
	}
	for _, up := range upstreams {
		if len(up.cred) > 0 {
			classifier.RegisterLiteral("llmproxy_provider_key_"+string(up.providerName), up.cred)
		}
		if tok := up.tokenSource.Token(); len(tok) > 0 {
			classifier.RegisterLiteral("llmproxy_oauth_"+string(up.providerName), tok)
		}
	}

	p := &DualBridgeProxy{
		transportMode:       proxyNetCfg.EffectiveTransportMode(),
		hostGatewayHost:     proxyNetCfg.EffectiveHostGatewayHost(),
		writerAddrConfig:    writerAddr,
		untrustedAddrConfig: untrustedAddr,
		writerSandboxURL:    writerURL,
		untrustedSandboxURL: untrustedURL,
		allowedEndpoints:    append([]string(nil), cfg.AllowedEndpoints...),
		providers:           upstreams,
		registry:            reg,
		classifier:          classifier,
		pricing:             cfg.Pricing,
		budget:              cfg.Budget,
		deferSettlement:     cfg.DeferSettlement,
		preflightAmountUSD:  defaultFloat(cfg.PreflightAmountUSD, defaultPreflightAmountUSD),
		leaseTTL:            cfg.LeaseTTL,
		maxConcurrentPerRun: cfg.MaxConcurrentPerRun,
		maxRequestBytes:     defaultInt64(cfg.MaxRequestBodyBytes, defaultMaxRequestBodyBytes),
		maxResponseBytes:    defaultInt64(cfg.MaxResponseBodyBytes, defaultMaxResponseBodyBytes),
		transport:           resolveTransport(cfg.UpstreamTransport),
		readHeaderTimeout:   defaultDur(cfg.ReadHeaderTimeout, defaultReadHeaderTimeout),
		readTimeout:         defaultDur(cfg.ReadTimeout, defaultReadTimeout),
		writeTimeout:        defaultDur(cfg.WriteTimeout, defaultWriteTimeout),
		idleTimeout:         defaultDur(cfg.IdleTimeout, defaultIdleTimeout),
		clock:               clk,
		logger:              cfg.Logger,
		onBudgetOverrun:     cfg.OnBudgetOverrun,
		inflight:            make(map[string]int),
	}
	p.writerHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.serveBridge(BridgeWriter, w, r)
	})
	p.untrustHandlr = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.serveBridge(BridgeUntrusted, w, r)
	})
	return p, nil
}

func validateUpstreamProviders(providers map[metering.Provider]ProviderUpstreamConfig) (map[metering.Provider]parsedUpstream, error) {
	out := make(map[metering.Provider]parsedUpstream, len(providers))
	for rawProvider, up := range providers {
		parsed, err := parseOneUpstreamProvider(rawProvider, up)
		if err != nil {
			return nil, err
		}
		out[parsed.providerName] = parsed
	}
	return out, nil
}

func parseOneUpstreamProvider(rawProvider metering.Provider, up ProviderUpstreamConfig) (parsedUpstream, error) {
	name := strings.ToLower(strings.TrimSpace(string(rawProvider)))
	pcfg := config.ProviderConfig{Protocol: up.Protocol, BaseURL: up.BaseURL, AuthMode: up.AuthMode}
	proto, ok := pcfg.EffectiveProtocol(name)
	if !config.IsValidProviderName(name) || !ok {
		return parsedUpstream{}, fmt.Errorf("%w: %q", metering.ErrUnsupportedProvider, rawProvider)
	}
	wireProvider, _, err := metering.ProviderForProtocol(proto)
	if err != nil {
		return parsedUpstream{}, err
	}
	rawURL := strings.TrimSpace(up.BaseURL)
	if err := config.ValidateProviderBaseURL(rawURL); err != nil {
		return parsedUpstream{}, fmt.Errorf("provider %s invalid base_url %q: %w", name, up.BaseURL, err)
	}
	u, _ := url.Parse(rawURL)
	authMode, cred, tokSrc, err := resolveUpstreamAuth(name, pcfg.EffectiveAuthMode(), up)
	if err != nil {
		return parsedUpstream{}, err
	}
	return parsedUpstream{
		providerName: metering.Provider(name), protocol: proto, protocolExplicit: strings.TrimSpace(string(up.Protocol)) != "",
		wireProvider: wireProvider, baseURL: u, authMode: authMode, cred: cred, tokenSource: tokSrc,
	}, nil
}

func resolveUpstreamAuth(name string, mode config.ProviderAuthMode, up ProviderUpstreamConfig) (config.ProviderAuthMode, string, *RotatingTokenSource, error) {
	cred := strings.TrimSpace(up.APIKey)
	switch mode {
	case config.ProviderAuthModeNone:
		if len(cred) > 0 || up.TokenSource != nil {
			return "", "", nil, fmt.Errorf("provider %s must not configure credentials when auth_mode is \"none\"", name)
		}
		return mode, "", nil, nil
	case config.ProviderAuthModeOAuthRotating:
		if up.TokenSource != nil {
			return mode, "", up.TokenSource, nil
		}
		src, err := NewRotatingTokenSource(cred, nil, "llmproxy_oauth_"+name)
		return mode, "", src, err
	case config.ProviderAuthModeAPIKey:
		if len(cred) <= 0 {
			return "", "", nil, fmt.Errorf("provider %s upstream api key must not be empty", name)
		}
		return mode, cred, nil, nil
	default:
		return "", "", nil, fmt.Errorf("provider %s unsupported auth_mode %q", name, up.AuthMode)
	}
}

// RotateProviderToken atomically swaps the active OAuth/subscription bearer token
// for an oauth_rotating provider without data races or proxy restart.
func (p *DualBridgeProxy) RotateProviderToken(provider metering.Provider, newToken string) error {
	cls := p.classifier
	if cls == nil && p.registry != nil {
		cls = p.registry.classifier
	}
	return rotateProviderInMap(p.providers, provider, newToken, cls)
}

func validateProxyNumbers(cfg DualBridgeProxyConfig) error {
	if math.IsNaN(cfg.PreflightAmountUSD) || math.IsInf(cfg.PreflightAmountUSD, 0) || cfg.PreflightAmountUSD < 0 {
		return fmt.Errorf("preflight_amount_usd must be finite and >= 0, got %v", cfg.PreflightAmountUSD)
	}
	if cfg.MaxConcurrentPerRun < 0 {
		return fmt.Errorf("max_concurrent_per_run must be >= 0, got %d", cfg.MaxConcurrentPerRun)
	}
	return nil
}

// Registry returns the proxy's RunTokenRegistry.
func (p *DualBridgeProxy) Registry() *RunTokenRegistry {
	return p.registry
}

// WriterHandler returns the http.Handler bound to the writer bridge.
func (p *DualBridgeProxy) WriterHandler() http.Handler {
	return p.writerHandler
}

// UntrustedHandler returns the http.Handler bound to the untrusted bridge.
func (p *DualBridgeProxy) UntrustedHandler() http.Handler {
	return p.untrustHandlr
}

// WriterAddr returns the actual bound address of the writer bridge listener, if started.
func (p *DualBridgeProxy) WriterAddr() string {
	p.srvMu.Lock()
	defer p.srvMu.Unlock()
	if p.writerLn == nil {
		return ""
	}
	return p.writerLn.Addr().String()
}

// UntrustedAddr returns the actual bound address of the untrusted bridge listener, if started.
func (p *DualBridgeProxy) UntrustedAddr() string {
	p.srvMu.Lock()
	defer p.srvMu.Unlock()
	if p.untrustedLn == nil {
		return ""
	}
	return p.untrustedLn.Addr().String()
}

// WriterSandboxURL returns the container-facing HTTP URL for the writer proxy listener.
func (p *DualBridgeProxy) WriterSandboxURL() string {
	return sandboxURLForBoundAddr(p.transportMode, p.hostGatewayHost, p.WriterAddr(), p.writerSandboxURL)
}

// UntrustedSandboxURL returns the container-facing HTTP URL for the untrusted proxy listener.
func (p *DualBridgeProxy) UntrustedSandboxURL() string {
	return sandboxURLForBoundAddr(p.transportMode, p.hostGatewayHost, p.UntrustedAddr(), p.untrustedSandboxURL)
}

// Start synchronously binds both bridge listeners and starts serving HTTP traffic.
func (p *DualBridgeProxy) Start(ctx context.Context) error {
	p.srvMu.Lock()
	defer p.srvMu.Unlock()

	if p.started {
		return errors.New("dual bridge proxy already started")
	}

	lc := net.ListenConfig{}
	wLn, err := lc.Listen(ctx, "tcp", p.writerAddrConfig)
	if err != nil {
		return fmt.Errorf("listen writer bridge %s: %w", p.writerAddrConfig, err)
	}
	uLn, err := lc.Listen(ctx, "tcp", p.untrustedAddrConfig)
	if err != nil {
		_ = wLn.Close()
		return fmt.Errorf("listen untrusted bridge %s: %w", p.untrustedAddrConfig, err)
	}

	p.writerLn = wLn
	p.untrustedLn = uLn
	p.writerSrv = p.newHTTPServer(p.writerAddrConfig, p.writerHandler)
	p.untrustedSrv = p.newHTTPServer(p.untrustedAddrConfig, p.untrustHandlr)
	p.started = true

	p.launchServe(p.writerSrv, p.writerLn, BridgeWriter)
	p.launchServe(p.untrustedSrv, p.untrustedLn, BridgeUntrusted)
	return nil
}

func (p *DualBridgeProxy) newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: p.readHeaderTimeout,
		ReadTimeout:       p.readTimeout,
		WriteTimeout:      p.writeTimeout,
		IdleTimeout:       p.idleTimeout,
	}
}

func (p *DualBridgeProxy) launchServe(srv *http.Server, ln net.Listener, bridge Bridge) {
	p.serveWG.Add(1)
	go func() {
		defer p.serveWG.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if p.logger != nil {
				p.logger.Error("llmproxy server exited", "bridge", bridge, "error", err)
			}
		}
	}()
}

// Shutdown gracefully stops both bridge HTTP servers and waits for serve goroutines.
func (p *DualBridgeProxy) Shutdown(ctx context.Context) error {
	p.srvMu.Lock()
	if !p.started {
		p.srvMu.Unlock()
		return nil
	}
	wSrv := p.writerSrv
	uSrv := p.untrustedSrv
	p.started = false
	p.srvMu.Unlock()

	var errs []error
	if wSrv != nil {
		if err := wSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown writer server: %w", err))
		}
	}
	if uSrv != nil {
		if err := uSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown untrusted server: %w", err))
		}
	}
	p.serveWG.Wait()
	return errors.Join(errs...)
}

// CancelRun revokes runID and cancels all active in-flight upstream requests.
func (p *DualBridgeProxy) CancelRun(runID, reason string) int {
	return p.registry.RevokeRun(runID, reason)
}

// SettleRun settles the accumulated USD spend for runID via BudgetPort.Settle.
func (p *DualBridgeProxy) SettleRun(ctx context.Context, runID string) error {
	if p.budget == nil {
		return nil
	}
	meta, ok := p.registry.Get(runID)
	if !ok {
		return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	return p.budget.Settle(ctx, core.BudgetSettleRequest{
		ReservationID: meta.ReservationID,
		RunID:         meta.RunID,
		ClaimEpoch:    meta.ClaimEpoch,
		ActualUSD:     meta.TotalUsage.CostUSD,
	})
}

func (p *DualBridgeProxy) serveBridge(bridge Bridge, w http.ResponseWriter, r *http.Request) {
	run, ok := p.authenticateRequest(bridge, w, r)
	if !ok {
		return
	}

	route, ok := p.validateRouteAndMethod(w, r, run)
	if !ok {
		return
	}

	upstream, ok := p.providers[run.Provider]
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "api_error", "provider_not_configured", "upstream provider is not configured")
		return
	}

	body, reqModel, canonicalModel, ok := p.readAndValidateBody(w, r, route, run)
	if !ok {
		return
	}

	if !p.acquireRunSlot(w, run.RunID) {
		return
	}
	defer p.releaseRunSlot(run.RunID)

	if !p.checkPreflightBudget(w, r, run) {
		return
	}

	p.proxyUpstream(w, r, run, route, upstream, body, reqModel, canonicalModel)
}

func (p *DualBridgeProxy) authenticateRequest(bridge Bridge, w http.ResponseWriter, r *http.Request) (RunMetadata, bool) {
	creds := extractIncomingCredentials(r)
	if len(creds) == 0 {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "invalid_token", "missing bearer credential")
		return RunMetadata{}, false
	}

	var revokedMeta RunMetadata
	sawRevoked := false
	for _, cand := range creds {
		meta, err := p.registry.Authenticate(bridge, cand)
		if err == nil {
			return meta, true
		}
		if errors.Is(err, ErrRunRevoked) {
			revokedMeta = meta
			sawRevoked = true
		}
	}
	if sawRevoked {
		if revokedMeta.RevokeReason == "budget_exhausted" {
			writeJSONError(w, http.StatusForbidden, "permission_error", "budget_exhausted", "run budget exhausted")
			return RunMetadata{}, false
		}
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "run_revoked", "run token revoked")
		return RunMetadata{}, false
	}
	writeJSONError(w, http.StatusUnauthorized, "authentication_error", "invalid_token", "invalid or unauthorized run credential")
	return RunMetadata{}, false
}

func extractIncomingCredentials(r *http.Request) []string {
	var out []string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 0 {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			trimmed := strings.TrimSpace(auth[7:])
			if len(trimmed) > 0 {
				out = appendUniqueCred(out, trimmed)
			}
		}
	}
	for _, hdr := range []string{"X-Api-Key", "X-Goog-Api-Key", "Api-Key"} {
		if val := strings.TrimSpace(r.Header.Get(hdr)); len(val) > 0 {
			out = appendUniqueCred(out, val)
		}
	}
	if r.URL != nil {
		if qVal := strings.TrimSpace(r.URL.Query().Get("key")); len(qVal) > 0 {
			out = appendUniqueCred(out, qVal)
		}
	}
	return out
}

func appendUniqueCred(dst []string, cand string) []string {
	for _, existing := range dst {
		if len(existing) == len(cand) && subtle.ConstantTimeCompare([]byte(existing), []byte(cand)) == 1 {
			return dst
		}
	}
	return append(dst, cand)
}

func (p *DualBridgeProxy) validateRouteAndMethod(w http.ResponseWriter, r *http.Request, run RunMetadata) (NormalizedRoute, bool) {
	route, err := ValidateRequestPath(r, p.allowedEndpoints)
	if err != nil {
		writeJSONError(w, http.StatusForbidden, "permission_error", "endpoint_not_allowed", p.redact(err.Error()))
		return NormalizedRoute{}, false
	}
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "only POST is allowed")
		return NormalizedRoute{}, false
	}
	if !p.routeMatchesRun(route, run) {
		writeJSONError(w, http.StatusForbidden, "permission_error", "endpoint_not_allowed", "endpoint protocol does not match run provider")
		return NormalizedRoute{}, false
	}
	return route, true
}

func (p *DualBridgeProxy) routeMatchesRun(route NormalizedRoute, run RunMetadata) bool {
	if upstream, ok := p.providers[run.Provider]; ok {
		return upstream.matchesRoute(route)
	}
	if run.Protocol != "" {
		wireProv, ep, err := metering.ProviderForProtocol(run.Protocol)
		return err == nil && route.Provider == wireProv && route.Endpoint == ep
	}
	return route.Provider == run.Provider
}

func (p *DualBridgeProxy) readAndValidateBody(
	w http.ResponseWriter,
	r *http.Request,
	route NormalizedRoute,
	run RunMetadata,
) ([]byte, string, string, bool) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, p.maxRequestBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "failed to read request body")
		return nil, "", "", false
	}
	if int64(len(rawBody)) > p.maxRequestBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body exceeds maximum allowed size")
		return nil, "", "", false
	}

	reqModel, _, err := ExtractRequestModel(route, rawBody)
	if err != nil {
		if errors.Is(err, ErrModelNotAllowed) {
			writeJSONError(w, http.StatusForbidden, "permission_error", "model_not_allowed", p.redact(err.Error()))
			return nil, "", "", false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", p.redact(err.Error()))
		return nil, "", "", false
	}

	canonicalModel, err := ValidateModelForProvider(run.Provider, p.providers[run.Provider].protocol, run.Models, reqModel)
	if err != nil {
		writeJSONError(w, http.StatusForbidden, "permission_error", "model_not_allowed", p.redact(err.Error()))
		return nil, "", "", false
	}

	if route.Provider == metering.ProviderOpenAI {
		updatedBody, modified, err := metering.InjectOpenAIStreamUsage(route.CleanPath, rawBody)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", p.redact(err.Error()))
			return nil, "", "", false
		}
		if modified {
			rawBody = updatedBody
		}
	}
	return rawBody, reqModel, canonicalModel, true
}

func (p *DualBridgeProxy) acquireRunSlot(w http.ResponseWriter, runID string) bool {
	if p.maxConcurrentPerRun <= 0 {
		return true
	}
	p.inflightMu.Lock()
	cur := p.inflight[runID]
	if cur >= p.maxConcurrentPerRun {
		p.inflightMu.Unlock()
		writeJSONError(w, http.StatusForbidden, "permission_error", "concurrency_limit_exceeded", "per-run concurrent request limit exceeded")
		return false
	}
	p.inflight[runID] = cur + 1
	p.inflightMu.Unlock()
	return true
}

func (p *DualBridgeProxy) releaseRunSlot(runID string) {
	if p.maxConcurrentPerRun <= 0 {
		return
	}
	p.inflightMu.Lock()
	if cur := p.inflight[runID]; cur <= 1 {
		delete(p.inflight, runID)
	} else {
		p.inflight[runID] = cur - 1
	}
	p.inflightMu.Unlock()
}

func (p *DualBridgeProxy) checkPreflightBudget(w http.ResponseWriter, r *http.Request, run RunMetadata) bool {
	latest, ok := p.registry.Get(run.RunID)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "invalid_token", "run no longer registered")
		return false
	}
	if !checkLocalRunCaps(w, latest) {
		return false
	}
	if p.budget == nil {
		return true
	}

	probeUSD := latest.PreflightUSD
	if probeUSD <= 0 {
		probeUSD = p.preflightAmountUSD
	}
	allowed, err := p.budget.CanReserve(r.Context(), core.BudgetReserveRequest{
		RunID:             latest.RunID,
		RepoFullName:      latest.RepoFullName,
		TaskKey:           latest.TaskKey,
		Pool:              latest.Pool,
		ClaimEpoch:        latest.ClaimEpoch,
		AmountUSD:         probeUSD,
		TaskCapUSD:        latest.TaskCapUSD,
		RepoDailyCapUSD:   latest.RepoDailyCapUSD,
		GlobalDailyCapUSD: latest.GlobalDailyCapUSD,
	})
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "api_error", "budget_check_failed", "budget preflight check failed")
		return false
	}
	if !allowed {
		writeJSONError(w, http.StatusForbidden, "permission_error", "budget_exhausted", "budget exhausted")
		return false
	}

	p.renewLeaseIfSupported(r.Context(), latest)
	return true
}

func checkLocalRunCaps(w http.ResponseWriter, latest RunMetadata) bool {
	if latest.MaxCostUSD > 0 && latest.TotalUsage.CostUSD >= latest.MaxCostUSD {
		writeJSONError(w, http.StatusForbidden, "permission_error", "budget_exhausted", "run USD budget exhausted")
		return false
	}
	if latest.MaxTokens > 0 && latest.TotalTokens() >= latest.MaxTokens {
		writeJSONError(w, http.StatusForbidden, "permission_error", "budget_exhausted", "run token budget exhausted")
		return false
	}
	return true
}

func (p *DualBridgeProxy) renewLeaseIfSupported(ctx context.Context, latest RunMetadata) {
	if p.leaseTTL <= 0 || latest.ReservationID == "" {
		return
	}
	if renewer, ok := p.budget.(core.BudgetLeaseRenewer); ok {
		_ = renewer.Renew(ctx, latest.ReservationID, latest.ClaimEpoch, p.leaseTTL)
	}
}

func (p *DualBridgeProxy) proxyUpstream(
	w http.ResponseWriter,
	r *http.Request,
	run RunMetadata,
	route NormalizedRoute,
	upstream parsedUpstream,
	body []byte,
	reqModel string,
	canonicalModel string,
) {
	if _, _, err := upstream.resolveAuthHeader(); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "api_error", "provider_auth_unavailable", "upstream provider auth unavailable")
		return
	}

	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	cancelID, err := p.registry.RegisterCancel(run.RunID, cancel)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "run_revoked", "run token revoked")
		return
	}
	defer p.registry.UnregisterCancel(run.RunID, cancelID)

	extractor, err := metering.NewStreamExtractor(route.Provider, route.Endpoint)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "api_error", "metering_init_failed", err.Error())
		return
	}

	latest, _ := p.registry.Get(run.RunID)
	monitor := newStreamBudgetMonitor(
		route.Provider,
		route.Endpoint,
		canonicalModel,
		p.pricing,
		latest.TotalUsage.CostUSD,
		latest.TotalTokens(),
		latest.MaxCostUSD,
		latest.MaxTokens,
	)

	teeW := &teeResponseWriter{
		dst:          w,
		provider:     route.Provider,
		extractor:    extractor,
		monitor:      monitor,
		maxJSONBytes: p.maxResponseBytes,
		onOverrun: func(code string) {
			p.registry.RevokeRun(run.RunID, code)
			cancel()
			if p.onBudgetOverrun != nil {
				p.onBudgetOverrun(run.RunID)
			}
		},
	}

	rp := p.buildReverseProxy(run, route, upstream, body, teeW, reqCtx)
	outReq := r.Clone(reqCtx)
	outReq.Body = io.NopCloser(bytes.NewReader(body))
	outReq.ContentLength = int64(len(body))
	outReq.Header.Set("Content-Length", strconv.Itoa(len(body)))
	outReq.TransferEncoding = nil
	outReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	recoveredAbort := runReverseProxy(rp, teeW, outReq)
	p.finalizeProxyCall(r, reqCtx, teeW, extractor, run, route, reqModel, canonicalModel, recoveredAbort)
}

func (p *DualBridgeProxy) buildReverseProxy(
	run RunMetadata,
	route NormalizedRoute,
	upstream parsedUpstream,
	body []byte,
	teeW *teeResponseWriter,
	reqCtx context.Context,
) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     p.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			rewriteUpstreamRequest(pr, route, upstream, body)
		},
		ModifyResponse: p.modifyUpstreamResponse,
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			if teeW.wroteHeader {
				return
			}
			if errors.Is(err, ErrRedirectDisallowed) {
				writeJSONError(rw, http.StatusBadGateway, "api_error", "upstream_redirect_disallowed", "upstream redirect disallowed")
				return
			}
			latest, ok := p.registry.Get(run.RunID)
			if ok && latest.Revoked && latest.RevokeReason == "budget_exhausted" {
				writeJSONError(rw, http.StatusForbidden, "permission_error", "budget_exhausted", "run budget exhausted")
				return
			}
			if (ok && latest.Revoked) || errors.Is(reqCtx.Err(), context.Canceled) {
				writeJSONError(rw, statusClientClosedRequest, "api_error", "run_cancelled", "upstream request cancelled")
				return
			}
			writeJSONError(rw, http.StatusBadGateway, "api_error", "upstream_error", p.redact(err.Error()))
		},
	}
}

func (p *DualBridgeProxy) modifyUpstreamResponse(res *http.Response) error {
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		_ = res.Body.Close()
		return fmt.Errorf("%w: upstream returned HTTP %d", ErrRedirectDisallowed, res.StatusCode)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		res.Header.Del("Content-Length")
		res.ContentLength = -1
		return nil
	}
	if res.StatusCode >= 400 && res.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, defaultMaxErrorBodyBytes))
		_ = res.Body.Close()
		redacted := p.redact(string(raw))
		res.Body = io.NopCloser(strings.NewReader(redacted))
		res.ContentLength = int64(len(redacted))
		res.Header.Set("Content-Length", strconv.Itoa(len(redacted)))
		res.Header.Del("Content-Encoding")
		for k, vals := range res.Header {
			for i, v := range vals {
				vals[i] = p.redact(v)
			}
			res.Header[k] = vals
		}
	}
	return nil
}

func (p *DualBridgeProxy) redact(raw string) string {
	if raw == "" {
		return raw
	}
	if p != nil && p.classifier != nil {
		return p.classifier.Redact(raw)
	}
	if p != nil && p.registry != nil && p.registry.classifier != nil {
		return p.registry.classifier.Redact(raw)
	}
	return secretclassifier.New().Redact(raw)
}

func rewriteUpstreamRequest(pr *httputil.ProxyRequest, route NormalizedRoute, upstream parsedUpstream, body []byte) {
	targetURL := joinUpstreamURL(upstream.baseURL, route.CleanPath, pr.In.URL.RawQuery)
	pr.Out.URL = targetURL
	pr.Out.Host = targetURL.Host
	pr.Out.Body = io.NopCloser(bytes.NewReader(body))
	pr.Out.ContentLength = int64(len(body))
	pr.Out.Header.Set("Content-Length", strconv.Itoa(len(body)))
	pr.Out.TransferEncoding = nil
	pr.Out.Header.Del("Accept-Encoding")
	stripCredentialHeaders(pr.Out.Header)
	if authHdr, authVal, err := upstream.resolveAuthHeader(); err == nil && authHdr != "" {
		pr.Out.Header.Set(authHdr, authVal)
	}
}

func joinUpstreamURL(base *url.URL, cleanPath, rawQuery string) *url.URL {
	out := *base
	basePath := strings.TrimRight(base.Path, "/")
	relPath := cleanPath
	if strings.HasSuffix(basePath, "/v1") && strings.HasPrefix(relPath, "/v1/") {
		relPath = strings.TrimPrefix(relPath, "/v1")
	} else if strings.HasSuffix(basePath, "/v1beta") && strings.HasPrefix(relPath, "/v1beta/") {
		relPath = strings.TrimPrefix(relPath, "/v1beta")
	}
	out.Path = basePath + relPath
	out.RawPath = ""

	if rawQuery != "" {
		q, err := url.ParseQuery(rawQuery)
		if err == nil {
			q.Del("key")
			out.RawQuery = q.Encode()
		} else {
			out.RawQuery = ""
		}
	} else {
		out.RawQuery = ""
	}
	return &out
}

func stripCredentialHeaders(h http.Header) {
	for _, hdr := range []string{
		"Authorization",
		"Proxy-Authorization",
		"X-Api-Key",
		"X-Goog-Api-Key",
		"Api-Key",
		"X-Auth-Token",
		"Cookie",
	} {
		h.Del(hdr)
	}
}

func runReverseProxy(rp *httputil.ReverseProxy, teeW *teeResponseWriter, outReq *http.Request) (recoveredAbort bool) {
	defer func() {
		if rec := recover(); rec != nil {
			if errVal, ok := rec.(error); ok && errors.Is(errVal, http.ErrAbortHandler) {
				recoveredAbort = true
				return
			}
			panic(rec)
		}
	}()
	rp.ServeHTTP(teeW, outReq)
	return false
}

func (p *DualBridgeProxy) finalizeProxyCall(
	r *http.Request,
	reqCtx context.Context,
	teeW *teeResponseWriter,
	extractor *metering.StreamExtractor,
	run RunMetadata,
	route NormalizedRoute,
	reqModel string,
	canonicalModel string,
	recoveredAbort bool,
) {
	aborted := teeW.aborted.Load() || recoveredAbort || reqCtx.Err() != nil
	if teeW.isSSE {
		p.finalizeSSECall(r, teeW, extractor, run, route, reqModel, canonicalModel, aborted)
		return
	}
	if !teeW.wroteHeader || teeW.statusCode < 200 || teeW.statusCode >= 300 {
		return
	}
	res, err := metering.ExtractResponseJSON(route.Provider, route.Endpoint, teeW.jsonBuf.Bytes())
	if err != nil {
		return
	}
	p.recordAndSettle(r.Context(), run, route, reqModel, canonicalModel, res, false)
}

func (p *DualBridgeProxy) finalizeSSECall(
	r *http.Request,
	teeW *teeResponseWriter,
	extractor *metering.StreamExtractor,
	run RunMetadata,
	route NormalizedRoute,
	reqModel string,
	canonicalModel string,
	aborted bool,
) {
	if aborted && !teeW.errorEmitted && r.Context().Err() == nil {
		code, msg := p.abortErrorDetail(run.RunID)
		teeW.emitSSEErrorIfNeeded(code, msg)
	}
	res := extractor.Finalize(aborted)
	p.recordAndSettle(r.Context(), run, route, reqModel, canonicalModel, res, aborted)
}

func (p *DualBridgeProxy) abortErrorDetail(runID string) (string, string) {
	latest, ok := p.registry.Get(runID)
	if ok && latest.Revoked {
		if latest.RevokeReason == "budget_exhausted" {
			return "budget_exhausted", "run budget exhausted mid-stream"
		}
		return "run_cancelled", "run cancelled mid-stream"
	}
	return "stream_aborted", "upstream stream aborted"
}

func (p *DualBridgeProxy) recordAndSettle(
	reqCtx context.Context,
	run RunMetadata,
	route NormalizedRoute,
	reqModel string,
	canonicalModel string,
	res metering.ExtractResult,
	aborted bool,
) {
	usage, costUSD := calculateUsageCostForProvider(p.pricing, route.Provider, run.Provider, res.Model, canonicalModel, res.Raw)
	if costUSD == 0 && p.pricing != nil {
		usage, costUSD = calculateUsageCostForProvider(p.pricing, route.Provider, run.Provider, reqModel, canonicalModel, res.Raw)
	}
	usage.CostUSD = costUSD

	rec := UsageRecord{
		RequestID:    fmt.Sprintf("req-%d", p.reqSeq.Add(1)),
		Endpoint:     route.Endpoint,
		Model:        firstNonEmpty(res.Model, reqModel, canonicalModel),
		Provider:     run.Provider,
		Usage:        usage,
		Estimated:    res.EstimatedOutput,
		Aborted:      aborted,
		FinishReason: res.FinishReason,
		RecordedAt:   p.clock.Now().UTC(),
	}
	if err := p.registry.RecordUsage(run.RunID, rec); err != nil && p.logger != nil {
		p.logger.Warn("record llmproxy usage failed", "run_id", run.RunID, "error", err)
	}

	if p.budget != nil && !p.deferSettlement {
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), defaultSettleTimeout)
		defer cancel()
		if err := p.SettleRun(settleCtx, run.RunID); err != nil && p.logger != nil {
			p.logger.Warn("settle llmproxy budget failed", "run_id", run.RunID, "error", err)
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    errType,
			"code":    code,
			"message": msg,
		},
	})
}

func resolveTransport(rt http.RoundTripper) http.RoundTripper {
	if rt != nil {
		return rt
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return base.Clone()
	}
	return &http.Transport{}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func defaultStr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func defaultFloat(v, fallback float64) float64 {
	if v <= 0 {
		return fallback
	}
	return v
}

func defaultInt64(v, fallback int64) int64 {
	if v <= 0 {
		return fallback
	}
	return v
}

func defaultDur(v, fallback time.Duration) time.Duration {
	if v <= 0 {
		return fallback
	}
	return v
}
