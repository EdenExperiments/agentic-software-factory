package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	defaultGitHubAPIBaseURL = "https://api.github.com"
	defaultHTTPTimeout      = 30 * time.Second
	jwtBackdate             = 60 * time.Second
	jwtLifetime             = 9 * time.Minute
	tokenRefreshMargin      = 5 * time.Minute
	maxAuthErrorBodyBytes   = 4096
)

// AuthMode identifies whether the GitHub client authenticates as a GitHub App or PAT.
type AuthMode string

const (
	AuthModeApp AuthMode = "app"
	AuthModePAT AuthMode = "pat"
)

// IsPAT reports whether the authentication mode uses a Personal Access Token.
func (m AuthMode) IsPAT() bool {
	switch m {
	case AuthModePAT:
		return true
	case AuthModeApp:
		return false
	default:
		return false
	}
}

// TokenProvider supplies bearer authorization credentials for GitHub API requests.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
	Mode() AuthMode
	InstallationID() int64
}

// AppAuthConfig configures GitHub App JWT signing and installation token exchange.
type AppAuthConfig struct {
	AppID          int64
	InstallationID int64
	PrivateKey     *rsa.PrivateKey
	BaseURL        string
	HTTPClient     *http.Client
	Clock          core.Clock
}

// AppAuthProvider authenticates as a GitHub App installation, caching tokens
// until 5 minutes before expiration.
type AppAuthProvider struct {
	appID          int64
	installationID int64
	privateKey     *rsa.PrivateKey
	baseURL        string
	httpClient     *http.Client
	clock          core.Clock

	mu          sync.Mutex
	cachedValue string
	expiresAt   time.Time
	hasCached   bool
}

// NewAppAuthProvider constructs a GitHub App installation token provider.
func NewAppAuthProvider(cfg AppAuthConfig) (*AppAuthProvider, error) {
	if cfg.AppID <= 0 {
		return nil, errors.New("github app auth: app_id must be positive")
	}
	if cfg.InstallationID <= 0 {
		return nil, errors.New("github app auth: installation_id must be positive")
	}
	if cfg.PrivateKey == nil {
		return nil, errors.New("github app auth: private key is required")
	}
	if cfg.Clock == nil {
		return nil, errors.New("github app auth: clock is required")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGitHubAPIBaseURL
	}

	httpClient := buildNoRedirectHTTPClient(cfg.HTTPClient)

	return &AppAuthProvider{
		appID:          cfg.AppID,
		installationID: cfg.InstallationID,
		privateKey:     cfg.PrivateKey,
		baseURL:        baseURL,
		httpClient:     httpClient,
		clock:          cfg.Clock,
	}, nil
}

// ErrRedirectDisallowed is returned when a GitHub API or auth endpoint responds
// with a 3xx redirect, preventing credential exfiltration and SSRF.
var ErrRedirectDisallowed = errors.New("github http client: redirects are disallowed")

func buildNoRedirectHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{
			Timeout:       defaultHTTPTimeout,
			CheckRedirect: rejectGitHubRedirects,
		}
	}
	cloned := *base
	if cloned.Timeout == 0 {
		cloned.Timeout = defaultHTTPTimeout
	}
	cloned.CheckRedirect = rejectGitHubRedirects
	return &cloned
}

func rejectGitHubRedirects(req *http.Request, _ []*http.Request) error {
	if req != nil && req.URL != nil {
		return fmt.Errorf("%w: refusing redirect to %s://%s%s", ErrRedirectDisallowed, req.URL.Scheme, req.URL.Host, req.URL.Path)
	}
	return ErrRedirectDisallowed
}

// sanitizeHTTPClientError prevents *url.Error.URL (which net/http overwrites
// with the raw redirect Location header on CheckRedirect failures) from leaking
// query tokens, fragments, or userinfo in returned error messages.
func sanitizeHTTPClientError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	if errors.Is(urlErr.Err, ErrRedirectDisallowed) {
		return urlErr.Err
	}
	sanitized := *urlErr
	sanitized.URL = sanitizeRawURL(urlErr.URL)
	return &sanitized
}

func sanitizeRawURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<redacted-url>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

// Mode returns AuthModeApp.
func (p *AppAuthProvider) Mode() AuthMode {
	return AuthModeApp
}

// InstallationID returns the configured GitHub App installation ID.
func (p *AppAuthProvider) InstallationID() int64 {
	return p.installationID
}

// SignJWT creates an RS256-signed GitHub App JWT with a 60s iat backdate and 9m lifetime.
func (p *AppAuthProvider) SignJWT() (string, error) {
	now := p.clock.Now().UTC()
	headerJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{
		Alg: "RS256",
		Typ: "JWT",
	})
	if err != nil {
		return "", fmt.Errorf("marshal jwt header: %w", err)
	}

	claimsJSON, err := json.Marshal(struct {
		Iat int64 `json:"iat"`
		Exp int64 `json:"exp"`
		Iss int64 `json:"iss"`
	}{
		Iat: now.Add(-jwtBackdate).Unix(),
		Exp: now.Add(jwtLifetime).Unix(),
		Iss: p.appID,
	})
	if err != nil {
		return "", fmt.Errorf("marshal jwt claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)

	sum := sha256.Sum256([]byte(signingInput))
	rawSig, err := rsa.SignPKCS1v15(rand.Reader, p.privateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign jwt: %w", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(rawSig), nil
}

// Token returns a cached installation access token or exchanges a new one when
// within 5 minutes of expiration.
func (p *AppAuthProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.clock.Now().UTC()
	if p.hasCached && now.Before(p.expiresAt.Add(-tokenRefreshMargin)) {
		return p.cachedValue, nil
	}

	val, exp, err := p.exchangeInstallationToken(ctx)
	if err != nil {
		return "", err
	}

	p.cachedValue = val
	p.expiresAt = exp
	p.hasCached = true
	return val, nil
}

func (p *AppAuthProvider) exchangeInstallationToken(ctx context.Context) (string, time.Time, error) {
	jwtStr, err := p.SignJWT()
	if err != nil {
		return "", time.Time{}, err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", p.baseURL, p.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("build installation token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwtStr)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agentic-software-factory")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return "", time.Time{}, fmt.Errorf("exchange installation token: %w", sanitizeHTTPClientError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxAuthErrorBodyBytes))
		return "", time.Time{}, fmt.Errorf("exchange installation token: status %d: %s", resp.StatusCode, strings.TrimSpace(string(bodySnippet)))
	}

	var payload struct {
		Value     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", time.Time{}, fmt.Errorf("decode installation token response: %w", err)
	}
	if isBlank(payload.Value) {
		return "", time.Time{}, errors.New("exchange installation token: empty credential in response")
	}

	exp := payload.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = p.clock.Now().UTC().Add(1 * time.Hour)
	}
	return payload.Value, exp, nil
}

// PATConfig configures Personal Access Token authentication for dry-run/dev mode only.
type PATConfig struct {
	PersonalAccessToken string
	AllowPAT            bool
}

// PATAuthProvider supplies a static PAT strictly when AllowPAT is true.
type PATAuthProvider struct {
	value string
}

// NewPATAuthProvider constructs a PAT provider, failing closed unless AllowPAT is true.
func NewPATAuthProvider(cfg PATConfig) (*PATAuthProvider, error) {
	if !cfg.AllowPAT {
		return nil, errors.New("github pat auth: PAT authentication is restricted to dry_run/dev mode (AllowPAT must be true)")
	}
	if isBlank(cfg.PersonalAccessToken) {
		return nil, errors.New("github pat auth: personal access token is required")
	}
	return &PATAuthProvider{value: strings.TrimSpace(cfg.PersonalAccessToken)}, nil
}

// Token returns the configured PAT.
func (p *PATAuthProvider) Token(_ context.Context) (string, error) {
	return p.value, nil
}

// Mode returns AuthModePAT.
func (p *PATAuthProvider) Mode() AuthMode {
	return AuthModePAT
}

// InstallationID returns 0 for PAT authentication.
func (p *PATAuthProvider) InstallationID() int64 {
	return 0
}

// ParseRSAPrivateKeyPEM parses a PKCS#1 or PKCS#8 RSA private key from PEM bytes.
func ParseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("parse rsa private key: invalid PEM block")
	}

	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse rsa private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("parse rsa private key: PEM does not contain an RSA key")
	}
	return rsaKey, nil
}

func isBlank(s string) bool {
	return strings.TrimSpace(s) == ""
}
