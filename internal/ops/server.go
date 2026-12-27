package ops

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	defaultOpsListenAddr       = "127.0.0.1:8080"
	defaultServerReadHeaderTO  = 5 * time.Second
	defaultServerReadTO        = 15 * time.Second
	defaultServerWriteTO       = 30 * time.Second
	defaultServerIdleTO        = 60 * time.Second
	defaultDrainTimeout        = 25 * time.Second
	defaultMaxHeaderBytes      = 1 << 20 // 1 MiB
	maxOpsRequestBodyBytes     = 64 << 10
	maxTraceIDHeaderLen        = 128
	ephemeralCredByteLen       = 32
	prometheusTextContentType  = "text/plain; version=0.0.4; charset=utf-8"
	defaultOpsAuditActor       = "ops_api"
	errMsgUnauthorized         = "unauthorized"
	errMsgForbiddenHost        = "forbidden host"
	errMsgForbiddenOrigin      = "forbidden origin"
	errMsgMethodNotAllowed     = "method not allowed"
	errMsgInvalidJSONBody      = "invalid json body"
	headerAuthorization        = "Authorization"
	headerOrigin               = "Origin"
	headerTraceID              = "X-Trace-Id"
	headerContentType          = "Content-Type"
	contentTypeApplicationJSON = "application/json; charset=utf-8"
)

// Drainer gracefully stops intake/workers and waits for in-flight execution episodes.
type Drainer interface {
	StopAndDrain(ctx context.Context) error
}

// ServerConfig configures the HTTP Ops control plane and Prometheus metrics server.
type ServerConfig struct {
	ListenAddr        string
	BearerToken       string
	RequireAuth       bool
	AllowedHosts      []string
	AllowedOrigins    []string
	OpsState          core.OpsStatePort
	Drainer           Drainer
	AuditLog          AuditLogStore
	FactoryMetrics    core.FactoryMetricsReader
	ReviewMetrics     core.ReviewMetricsReader
	BudgetMetrics     BudgetMetricsReader
	Logger            *slog.Logger
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	DrainTimeout      time.Duration
}

// StatusResponse is the JSON response returned by GET /api/ops/status.
type StatusResponse struct {
	State   core.DaemonState             `json:"state"`
	TraceID string                       `json:"trace_id,omitempty"`
	Factory *core.FactoryMetricsSnapshot `json:"factory,omitempty"`
	Review  *core.ReviewMetricsSnapshot  `json:"review,omitempty"`
	Budget  *BudgetMetricsSnapshot       `json:"budget,omitempty"`
}

type opsActionRequest struct {
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

type allowedHostRule struct {
	host string
	port string
}

// Server serves /api/health, /api/ops/*, and /metrics.
type Server struct {
	listenAddr        string
	bearerCredential  []byte
	authReads         bool
	allowedHosts      []allowedHostRule
	allowedOrigins    map[string]struct{}
	opsState          core.OpsStatePort
	drainer           Drainer
	auditLog          AuditLogStore
	factoryMetrics    core.FactoryMetricsReader
	reviewMetrics     core.ReviewMetricsReader
	budgetMetrics     BudgetMetricsReader
	logger            *slog.Logger
	readHeaderTimeout time.Duration
	readTimeout       time.Duration
	writeTimeout      time.Duration
	idleTimeout       time.Duration
	drainTimeout      time.Duration
	handler           http.Handler
}

// NewServer validates cfg and builds the Ops HTTP Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.OpsState == nil {
		return nil, errors.New("ops server: OpsStatePort is required")
	}
	addr := strings.TrimSpace(cfg.ListenAddr)
	if addr == "" {
		addr = defaultOpsListenAddr
	}
	authReads, cred, err := resolveServerCredentials(cfg, addr)
	if err != nil {
		return nil, err
	}
	allowedHosts, err := parseAllowedHosts(cfg.AllowedHosts)
	if err != nil {
		return nil, err
	}
	allowedOrigins, err := parseAllowedOrigins(cfg.AllowedOrigins)
	if err != nil {
		return nil, err
	}

	s := &Server{
		listenAddr:        addr,
		bearerCredential:  cred,
		authReads:         authReads,
		allowedHosts:      allowedHosts,
		allowedOrigins:    allowedOrigins,
		opsState:          cfg.OpsState,
		drainer:           cfg.Drainer,
		auditLog:          cfg.AuditLog,
		factoryMetrics:    cfg.FactoryMetrics,
		reviewMetrics:     cfg.ReviewMetrics,
		budgetMetrics:     cfg.BudgetMetrics,
		logger:            cfg.Logger,
		readHeaderTimeout: durationOrDefault(cfg.ReadHeaderTimeout, defaultServerReadHeaderTO),
		readTimeout:       durationOrDefault(cfg.ReadTimeout, defaultServerReadTO),
		writeTimeout:      durationOrDefault(cfg.WriteTimeout, defaultServerWriteTO),
		idleTimeout:       durationOrDefault(cfg.IdleTimeout, defaultServerIdleTO),
		drainTimeout:      durationOrDefault(cfg.DrainTimeout, defaultDrainTimeout),
	}
	s.handler = s.buildHandler()
	return s, nil
}

func resolveServerCredentials(cfg ServerConfig, addr string) (bool, []byte, error) {
	trimmedCred := strings.TrimSpace(cfg.BearerToken)
	if len(trimmedCred) > 0 {
		return true, []byte(trimmedCred), nil
	}
	if cfg.RequireAuth || isNonLoopbackAddr(addr) {
		return false, nil, errors.New("ops server: bearer token is required for non-loopback or auth-enforced listener")
	}
	ephemeralCred, err := generateEphemeralCredential()
	if err != nil {
		return false, nil, err
	}
	return false, ephemeralCred, nil
}

func generateEphemeralCredential() ([]byte, error) {
	var raw [ephemeralCredByteLen]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("ops server: generate ephemeral bearer credential: %w", err)
	}
	return []byte(hex.EncodeToString(raw[:])), nil
}

func parseAllowedHosts(entries []string) ([]allowedHostRule, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	rules := make([]allowedHostRule, 0, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		host, port, ok := parseHostHeader(trimmed)
		if !ok {
			return nil, fmt.Errorf("ops server: invalid allowed host %q", raw)
		}
		rules = append(rules, allowedHostRule{host: host, port: port})
	}
	return rules, nil
}

func parseAllowedOrigins(entries []string) (map[string]struct{}, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]struct{}, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		scheme, host, port, ok := parseOriginHeader(trimmed)
		if !ok {
			return nil, fmt.Errorf("ops server: invalid allowed origin %q", raw)
		}
		out[formatCanonicalOrigin(scheme, host, port)] = struct{}{}
	}
	return out, nil
}

func durationOrDefault(v, fallback time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return fallback
}

func isNonLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// MutationToken returns the Bearer credential required for mutating /api/ops/* endpoints.
// When ServerConfig.BearerToken is omitted on a loopback listener, this returns the
// cryptographically random ephemeral credential generated at NewServer startup.
func (s *Server) MutationToken() string {
	return string(s.bearerCredential)
}

// Handler returns the configured http.Handler with trace_id, Host, Origin, and Bearer auth middleware.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// NewHTTPServer constructs an explicit *http.Server with Slowloris-safe timeouts.
func (s *Server) NewHTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.listenAddr,
		Handler:           s.handler,
		ReadHeaderTimeout: s.readHeaderTimeout,
		ReadTimeout:       s.readTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       s.idleTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
	}
}

// Serve accepts connections on ln until ctx is cancelled or the server fails.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return errors.New("ops server: listener must not be nil")
	}
	httpSrv := s.NewHTTPServer()

	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return <-errCh
	}
}

// ListenAndServe binds ListenAddr and serves until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("listen ops server %q: %w", s.listenAddr, err)
	}
	return s.Serve(ctx, ln)
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/ops/status", s.handleStatus)
	mux.HandleFunc("POST /api/ops/pause", s.handlePause)
	mux.HandleFunc("POST /api/ops/drain", s.handleDrain)
	mux.HandleFunc("POST /api/ops/resume", s.handleResume)

	return s.withTraceMiddleware(
		s.withHostMiddleware(
			s.withOriginMiddleware(
				s.withAuthMiddleware(mux),
			),
		),
	)
}

func (s *Server) withTraceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		incoming := sanitizeTraceHeader(r.Header.Get(headerTraceID))
		var traceID string
		if incoming != "" {
			ctx = WithTraceID(ctx, incoming)
			traceID = incoming
		} else {
			ctx, traceID = EnsureTraceID(ctx)
		}
		w.Header().Set(headerTraceID, traceID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func sanitizeTraceHeader(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxTraceIDHeaderLen {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c < 0x21 || c > 0x7e {
			return ""
		}
	}
	return trimmed
}

func (s *Server) withHostMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAllowedHost(r.Host) {
			writeJSONError(w, http.StatusForbidden, errMsgForbiddenHost, TraceIDFromContext(r.Context()))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedHost(rawHost string) bool {
	host, port, ok := parseHostHeader(rawHost)
	if !ok {
		return false
	}
	if isLoopbackHostname(host) {
		return true
	}
	for _, rule := range s.allowedHosts {
		if rule.host == host && (rule.port == "" || rule.port == port) {
			return true
		}
	}
	return false
}

func (s *Server) withOriginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAllowedOrigin(r) {
			writeJSONError(w, http.StatusForbidden, errMsgForbiddenOrigin, TraceIDFromContext(r.Context()))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedOrigin(r *http.Request) bool {
	vals := r.Header.Values(headerOrigin)
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		return false
	}
	if vals[0] == "" {
		return true
	}
	scheme, origHost, origPort, ok := parseOriginHeader(vals[0])
	if !ok {
		return false
	}
	if _, allowed := s.allowedOrigins[formatCanonicalOrigin(scheme, origHost, origPort)]; allowed {
		return true
	}
	return isSameOriginLoopback(r.Host, scheme, origHost, origPort)
}

func isSameOriginLoopback(reqRawHost, scheme, origHost, origPort string) bool {
	if !isLoopbackHostname(origHost) {
		return false
	}
	reqHost, reqPort, reqOK := parseHostHeader(reqRawHost)
	if !reqOK {
		return false
	}
	if reqPort == "" {
		reqPort = defaultPortForScheme(scheme)
	}
	return origHost == reqHost && origPort == reqPort
}

func parseHostHeader(raw string) (string, string, bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/@\\") {
		return "", "", false
	}
	if strings.HasPrefix(raw, "[") {
		return parseBracketedHost(raw)
	}
	if strings.Contains(raw, ":") {
		h, p, err := net.SplitHostPort(raw)
		if err != nil || h == "" || strings.ContainsAny(h, "[]") || !isValidPort(p) {
			return "", "", false
		}
		return strings.ToLower(h), p, true
	}
	if strings.ContainsAny(raw, "[]") {
		return "", "", false
	}
	return strings.ToLower(raw), "", true
}

func parseBracketedHost(raw string) (string, string, bool) {
	if strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		ip := net.ParseIP(inner)
		if ip == nil {
			return "", "", false
		}
		return strings.ToLower(ip.String()), "", true
	}
	h, p, err := net.SplitHostPort(raw)
	if err != nil || !isValidPort(p) {
		return "", "", false
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return "", "", false
	}
	return strings.ToLower(ip.String()), p, true
}

func parseOriginHeader(raw string) (string, string, string, bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return "", "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", false
	}
	scheme, ok := validateOriginURL(u)
	if !ok {
		return "", "", "", false
	}
	host, port, ok := parseHostHeader(u.Host)
	if !ok {
		return "", "", "", false
	}
	if port == "" {
		port = defaultPortForScheme(scheme)
	}
	return scheme, host, port, true
}

func validateOriginURL(u *url.URL) (string, bool) {
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return scheme, true
}

func formatCanonicalOrigin(scheme, host, port string) string {
	return scheme + "://" + host + ":" + port
}

func defaultPortForScheme(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

func isLoopbackHostname(host string) bool {
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.Equal(net.IPv6loopback)
}

func isValidPort(p string) bool {
	if len(p) == 0 || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func (s *Server) withAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := path.Clean(r.URL.Path)
		isOpsPath := cleanPath == "/api/ops" || strings.HasPrefix(cleanPath, "/api/ops/")
		if isOpsPath && (s.authReads || isMutatingMethod(r.Method)) && !s.verifyBearerAuth(r.Header.Get(headerAuthorization)) {
			writeJSONError(w, http.StatusUnauthorized, errMsgUnauthorized, TraceIDFromContext(r.Context()))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isMutatingMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func (s *Server) verifyBearerAuth(authHeader string) bool {
	if len(s.bearerCredential) == 0 {
		return false
	}
	scheme, rest, found := strings.Cut(strings.TrimSpace(authHeader), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	provided := strings.TrimSpace(rest)
	if len(provided) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), s.bearerCredential) == 1
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	traceID := TraceIDFromContext(ctx)
	state, err := s.opsState.State(ctx)
	if err != nil {
		s.logError(ctx, "ops health check failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":   "unavailable",
			"error":    "ops state unavailable",
			"trace_id": traceID,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"state":    state,
		"trace_id": traceID,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	traceID := TraceIDFromContext(ctx)

	state, err := s.opsState.State(ctx)
	if err != nil {
		s.logError(ctx, "read daemon state for status failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to read daemon state", traceID)
		return
	}

	resp := StatusResponse{
		State:   state,
		TraceID: traceID,
	}
	if err := s.populateStatusMetrics(ctx, &resp); err != nil {
		s.logError(ctx, "read metrics for status failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to read metrics", traceID)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) populateStatusMetrics(ctx context.Context, resp *StatusResponse) error {
	if s.factoryMetrics != nil {
		snap, err := s.factoryMetrics.ReadFactoryMetrics(ctx)
		if err != nil {
			return fmt.Errorf("factory metrics: %w", err)
		}
		resp.Factory = &snap
	}
	if s.reviewMetrics != nil {
		snap, err := s.reviewMetrics.ReadReviewMetrics(ctx)
		if err != nil {
			return fmt.Errorf("review metrics: %w", err)
		}
		resp.Review = &snap
	}
	if s.budgetMetrics != nil {
		snap, err := s.budgetMetrics.ReadBudgetMetrics(ctx)
		if err != nil {
			return fmt.Errorf("budget metrics: %w", err)
		}
		resp.Budget = &snap
	}
	return nil
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.handleStateTransition(w, r, core.DaemonStatePaused, "pause", "manual pause")
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.handleStateTransition(w, r, core.DaemonStateRunning, "resume", "manual resume")
}

func (s *Server) handleStateTransition(
	w http.ResponseWriter,
	r *http.Request,
	target core.DaemonState,
	action string,
	defaultReason string,
) {
	ctx := r.Context()
	traceID := TraceIDFromContext(ctx)

	req, err := parseOpsActionRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, errMsgInvalidJSONBody, traceID)
		return
	}
	reason := fallbackString(req.Reason, defaultReason)
	actor := fallbackString(req.Actor, defaultOpsAuditActor)

	if err := s.opsState.SetState(ctx, target, reason); err != nil {
		s.logError(ctx, "ops state transition failed", "action", action, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to update daemon state", traceID)
		return
	}
	if err := s.recordAudit(ctx, actor, action, "daemon", traceID); err != nil {
		s.logError(ctx, "ops audit log write failed", "action", action, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to record audit log", traceID)
		return
	}
	s.logInfo(ctx, "ops state updated", "action", action, "state", target, "actor", actor)
	writeJSON(w, http.StatusOK, map[string]any{
		"state":    target,
		"trace_id": traceID,
	})
}

func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	traceID := TraceIDFromContext(ctx)

	req, err := parseOpsActionRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, errMsgInvalidJSONBody, traceID)
		return
	}
	reason := fallbackString(req.Reason, "manual drain")
	actor := fallbackString(req.Actor, defaultOpsAuditActor)

	if err := s.opsState.SetState(ctx, core.DaemonStateDraining, reason); err != nil {
		s.logError(ctx, "ops drain state update failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to enter draining state", traceID)
		return
	}
	if err := s.recordAudit(ctx, actor, "drain", "daemon", traceID); err != nil {
		s.logError(ctx, "ops drain audit log write failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to record audit log", traceID)
		return
	}

	if s.drainer != nil {
		drainCtx, cancel := context.WithTimeout(ctx, s.drainTimeout)
		drainErr := s.drainer.StopAndDrain(drainCtx)
		cancel()
		if drainErr != nil {
			s.logError(ctx, "ops graceful drain failed", "err", drainErr)
			status := http.StatusInternalServerError
			if errors.Is(drainErr, context.DeadlineExceeded) {
				status = http.StatusGatewayTimeout
			}
			writeJSON(w, status, map[string]any{
				"state":    core.DaemonStateDraining,
				"drained":  false,
				"error":    "drain did not complete cleanly",
				"trace_id": traceID,
			})
			return
		}
	}

	s.logInfo(ctx, "ops drain completed", "actor", actor)
	writeJSON(w, http.StatusOK, map[string]any{
		"state":    core.DaemonStateDraining,
		"drained":  true,
		"trace_id": traceID,
	})
}

func (s *Server) recordAudit(ctx context.Context, actor, action, target, traceID string) error {
	if s.auditLog == nil {
		return nil
	}
	_, err := s.auditLog.Record(ctx, AuditEntry{
		Actor:   actor,
		Action:  action,
		Target:  target,
		TraceID: traceID,
	})
	return err
}

func parseOpsActionRequest(r *http.Request) (opsActionRequest, error) {
	if r.Body == nil {
		return opsActionRequest{}, nil
	}
	defer func() { _ = r.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxOpsRequestBodyBytes))
	if err != nil {
		return opsActionRequest{}, err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return opsActionRequest{}, nil
	}
	var req opsActionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return opsActionRequest{}, err
	}
	return req, nil
}

func fallbackString(val, def string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return def
	}
	return trimmed
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	state, err := s.opsState.State(ctx)
	if err != nil {
		s.logError(ctx, "read daemon state for metrics failed", "err", err)
		http.Error(w, "failed to read daemon state", http.StatusInternalServerError)
		return
	}

	var b strings.Builder
	writeDaemonStateMetrics(&b, state)

	if err := s.appendReaderMetrics(ctx, &b); err != nil {
		s.logError(ctx, "read metrics failed", "err", err)
		http.Error(w, "failed to read metrics", http.StatusInternalServerError)
		return
	}

	w.Header().Set(headerContentType, prometheusTextContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) appendReaderMetrics(ctx context.Context, b *strings.Builder) error {
	if s.factoryMetrics != nil {
		snap, err := s.factoryMetrics.ReadFactoryMetrics(ctx)
		if err != nil {
			return fmt.Errorf("factory metrics: %w", err)
		}
		writeFactoryMetrics(b, snap)
	}
	if s.reviewMetrics != nil {
		snap, err := s.reviewMetrics.ReadReviewMetrics(ctx)
		if err != nil {
			return fmt.Errorf("review metrics: %w", err)
		}
		writeReviewMetrics(b, snap)
	}
	if s.budgetMetrics != nil {
		snap, err := s.budgetMetrics.ReadBudgetMetrics(ctx)
		if err != nil {
			return fmt.Errorf("budget metrics: %w", err)
		}
		writeBudgetMetrics(b, snap)
	}
	return nil
}

func writeDaemonStateMetrics(b *strings.Builder, current core.DaemonState) {
	writeMetricHeader(b, "factory_ops_daemon_state", "gauge", "Current factoryd operational daemon state (1 = active).")
	states := []core.DaemonState{
		core.DaemonStateRunning,
		core.DaemonStatePaused,
		core.DaemonStateDraining,
	}
	for _, st := range states {
		val := 0
		if st == current {
			val = 1
		}
		fmt.Fprintf(b, "factory_ops_daemon_state{state=%q} %d\n", string(st), val)
	}
}

func writeFactoryMetrics(b *strings.Builder, m core.FactoryMetricsSnapshot) {
	writeIntMetric(b, "factory_active_runs", "gauge", "Number of active agent runs.", int64(m.ActiveRuns))
	writeIntMetric(b, "factory_queued_tasks", "gauge", "Number of queued tasks awaiting dispatch.", int64(m.QueuedTasks))
	writeIntMetric(b, "factory_blocked_tasks", "gauge", "Number of blocked tasks awaiting dependencies.", int64(m.BlockedTasks))
	writeIntMetric(b, "factory_merged_prs_total", "counter", "Total merged factory pull requests.", m.MergedPRs)
	writeIntMetric(b, "factory_closed_unmerged_prs_total", "counter", "Total closed unmerged factory pull requests.", m.ClosedUnmergedPRs)
	writeFloatMetric(b, "factory_spend_usd_total", "counter", "Total factory LLM spend in USD.", m.TotalSpendUSD)
	writeFloatMetric(b, "factory_first_pass_tier0_rate", "gauge", "First-pass Tier-0 verification success rate.", m.FirstPassTier0Rate)
	writeFloatMetric(b, "factory_cache_hit_rate", "gauge", "Prompt cache hit rate for factory runs.", m.CacheHitRate)
	writeFloatMetric(b, "factory_cache_write_ratio", "gauge", "Prompt cache write ratio for factory runs.", m.CacheWriteRatio)
}

func writeReviewMetrics(b *strings.Builder, m core.ReviewMetricsSnapshot) {
	writeIntMetric(b, "factory_review_total", "counter", "Total completed PR/task reviews.", m.TotalReviews)
	writeIntMetric(b, "factory_review_send_backs_total", "counter", "Total review send-back decisions.", m.SendBacks)
	writeFloatMetric(b, "factory_review_spend_usd_total", "counter", "Total review service LLM spend in USD.", m.TotalSpendUSD)
	writeFloatMetric(b, "factory_review_cache_hit_rate", "gauge", "Prompt cache hit rate for review service calls.", m.CacheHitRate)
	writeFloatMetric(b, "factory_review_avg_rounds", "gauge", "Average review rounds per task.", m.AvgRounds)
}

func writeBudgetMetrics(b *strings.Builder, m BudgetMetricsSnapshot) {
	writeIntMetric(b, "factory_budget_active_reservations", "gauge", "Number of unexpired active budget reservations.", int64(m.ActiveReservations))
	writeFloatMetric(b, "factory_budget_reserved_usd", "gauge", "USD currently held in unexpired budget reservations.", m.ActiveReservedUSD)
	writeFloatMetric(b, "factory_budget_daily_spend_total_usd", "gauge", "Settled USD spend in the current UTC day across all pools.", m.DailyTotalSpendUSD)

	writeMetricHeader(b, "factory_budget_daily_spend_usd", "gauge", "Settled USD spend in the current UTC day by budget pool.")
	fmt.Fprintf(b, "factory_budget_daily_spend_usd{pool=%q} %s\n", string(core.BudgetPoolFactory), formatFloat(m.DailyFactorySpendUSD))
	fmt.Fprintf(b, "factory_budget_daily_spend_usd{pool=%q} %s\n", string(core.BudgetPoolReviewExternal), formatFloat(m.DailyReviewExternalSpend))

	writeMetricHeader(b, "factory_budget_ledger_entries_total", "gauge", "Total budget ledger rows partitioned by status.")
	statuses := make([]string, 0, len(m.StatusCounts))
	seen := make(map[string]struct{}, 4)
	for _, st := range []string{"reserved", "settled", "released", "expired"} {
		seen[st] = struct{}{}
		statuses = append(statuses, st)
	}
	for st := range m.StatusCounts {
		if _, ok := seen[st]; !ok {
			statuses = append(statuses, st)
		}
	}
	sort.Strings(statuses)
	for _, st := range statuses {
		fmt.Fprintf(b, "factory_budget_ledger_entries_total{status=%q} %d\n", st, m.StatusCounts[st])
	}
}

func writeMetricHeader(b *strings.Builder, name, metricType, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s %s\n", name, metricType)
}

func writeIntMetric(b *strings.Builder, name, metricType, help string, val int64) {
	writeMetricHeader(b, name, metricType, help)
	fmt.Fprintf(b, "%s %d\n", name, val)
}

func writeFloatMetric(b *strings.Builder, name, metricType, help string, val float64) {
	writeMetricHeader(b, name, metricType, help)
	fmt.Fprintf(b, "%s %s\n", name, formatFloat(val))
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func writeJSONError(w http.ResponseWriter, status int, msg, traceID string) {
	writeJSON(w, status, map[string]any{
		"error":    msg,
		"trace_id": traceID,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"encode failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set(headerContentType, contentTypeApplicationJSON)
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func (s *Server) logInfo(ctx context.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.InfoContext(ctx, msg, args...)
	}
}

func (s *Server) logError(ctx context.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.ErrorContext(ctx, msg, args...)
	}
}
