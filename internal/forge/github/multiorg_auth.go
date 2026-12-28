package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

// RepoTokenProvider extends TokenProvider for multi-org GitHub Apps resolving
// installation IDs and access tokens per repository.
type RepoTokenProvider interface {
	TokenProvider
	ResolveInstallationID(ctx context.Context, repo forge.RepoID) (int64, error)
	TokenForRepo(ctx context.Context, repo forge.RepoID) (token string, installationID int64, err error)
}

// MultiOrgAppAuthConfig configures a multi-organization GitHub App token provider.
type MultiOrgAppAuthConfig struct {
	AppID, DefaultInstallationID int64
	PrivateKey                   *rsa.PrivateKey
	RepoInstallationIDs          map[string]int64
	BaseURL                      string
	HTTPClient                   *http.Client
	Clock                        core.Clock
}

// MultiOrgAppAuthProvider authenticates one GitHub App across multiple orgs/accounts,
// caching per-repo installation IDs and per-installation tokens until expires_at - 5m.
type MultiOrgAppAuthProvider struct {
	appID, defaultInstID, fallbackInstID int64
	privateKey                           *rsa.PrivateKey
	baseURL                              string
	httpClient                           *http.Client
	clock                                core.Clock
	jwtSigner                            *AppAuthProvider
	lookupMu, mu                         sync.Mutex
	repoInstCache                        map[string]int64
	providers                            map[int64]*AppAuthProvider
}

// NewMultiOrgAppAuthProvider constructs a multi-org GitHub App token provider.
func NewMultiOrgAppAuthProvider(cfg MultiOrgAppAuthConfig) (*MultiOrgAppAuthProvider, error) {
	if cfg.AppID <= 0 || cfg.PrivateKey == nil || cfg.DefaultInstallationID < 0 || cfg.Clock == nil {
		return nil, errors.New("github multi-org app auth: positive app_id, private key, clock, and non-negative default_installation_id are required")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGitHubAPIBaseURL
	}
	p := &MultiOrgAppAuthProvider{
		appID: cfg.AppID, defaultInstID: cfg.DefaultInstallationID, privateKey: cfg.PrivateKey,
		baseURL: baseURL, httpClient: buildNoRedirectHTTPClient(cfg.HTTPClient), clock: cfg.Clock,
		providers: make(map[int64]*AppAuthProvider),
	}
	var err error
	if p.jwtSigner, err = p.newInstProvider(1); err != nil {
		return nil, err
	}
	if p.repoInstCache, p.fallbackInstID, err = parseRepoInstallOverrides(cfg.RepoInstallationIDs); err != nil {
		return nil, err
	}
	return p, nil
}

func parseRepoInstallOverrides(overrides map[string]int64) (map[string]int64, int64, error) {
	repoCache := make(map[string]int64, len(overrides))
	var first int64
	for rawRepo, instID := range overrides {
		norm := strings.ToLower(strings.TrimSpace(rawRepo))
		if norm == "" || instID == 0 {
			continue
		}
		if instID < 0 {
			return nil, 0, fmt.Errorf("github multi-org app auth: installation_id for %q must be >= 0", rawRepo)
		}
		repoCache[norm] = instID
		if first == 0 || instID < first {
			first = instID
		}
	}
	return repoCache, first, nil
}

func (p *MultiOrgAppAuthProvider) newInstProvider(instID int64) (*AppAuthProvider, error) {
	return NewAppAuthProvider(AppAuthConfig{AppID: p.appID, InstallationID: instID, PrivateKey: p.privateKey, BaseURL: p.baseURL, HTTPClient: p.httpClient, Clock: p.clock})
}

// Mode returns AuthModeApp.
func (p *MultiOrgAppAuthProvider) Mode() AuthMode { return AuthModeApp }

// InstallationID returns the configured default or earliest cached installation ID.
func (p *MultiOrgAppAuthProvider) InstallationID() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.defaultInstID > 0 {
		return p.defaultInstID
	}
	return p.fallbackInstID
}

// Token returns an installation token for the default or fallback installation.
func (p *MultiOrgAppAuthProvider) Token(ctx context.Context) (string, error) {
	instID := p.InstallationID()
	if instID <= 0 {
		return "", errors.New("github multi-org app auth: no default or cached installation_id available")
	}
	return p.tokenForInstallation(ctx, instID)
}

// TokenForRepo resolves repo's installation ID and returns a cached installation token.
func (p *MultiOrgAppAuthProvider) TokenForRepo(ctx context.Context, repo forge.RepoID) (string, int64, error) {
	instID, err := p.ResolveInstallationID(ctx, repo)
	if err != nil {
		return "", 0, err
	}
	tok, err := p.tokenForInstallation(ctx, instID)
	return tok, instID, err
}

// ResolveInstallationID returns the cached or freshly discovered installation ID for repo.
func (p *MultiOrgAppAuthProvider) ResolveInstallationID(ctx context.Context, repo forge.RepoID) (int64, error) {
	owner, name := strings.TrimSpace(repo.Owner), strings.TrimSpace(repo.Name)
	if owner == "" || name == "" {
		return 0, errors.New("github multi-org app auth: repo owner and name are required")
	}
	key := strings.ToLower(owner + "/" + name)
	if id := p.cachedInstallID(key); id > 0 {
		return id, nil
	}
	p.lookupMu.Lock()
	defer p.lookupMu.Unlock()
	if id := p.cachedInstallID(key); id > 0 {
		return id, nil
	}
	id, err := p.fetchRepoInstallationID(ctx, owner, name)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	p.repoInstCache[key] = id
	if p.fallbackInstID == 0 {
		p.fallbackInstID = id
	}
	p.mu.Unlock()
	return id, nil
}

func (p *MultiOrgAppAuthProvider) cachedInstallID(key string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.repoInstCache[key]
}

func (p *MultiOrgAppAuthProvider) fetchRepoInstallationID(ctx context.Context, owner, name string) (int64, error) {
	jwtStr, err := p.jwtSigner.SignJWT()
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/%s/installation", p.baseURL, url.PathEscape(owner), url.PathEscape(name)), nil)
	if err != nil {
		return 0, fmt.Errorf("build repo installation lookup request: %w", err)
	}
	applyStandardHeaders(req, jwtStr, false, nil)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return 0, fmt.Errorf("lookup installation for %s/%s: %w", owner, name, sanitizeHTTPClientError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxAuthErrorBodyBytes))
		return 0, fmt.Errorf("lookup installation for %s/%s: status %d: %s", owner, name, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	var payload ghUser
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0, fmt.Errorf("decode installation lookup for %s/%s: %w", owner, name, err)
	}
	if payload.ID <= 0 {
		return 0, fmt.Errorf("lookup installation for %s/%s: missing positive installation id", owner, name)
	}
	return payload.ID, nil
}

func (p *MultiOrgAppAuthProvider) tokenForInstallation(ctx context.Context, installationID int64) (string, error) {
	p.mu.Lock()
	prov, ok := p.providers[installationID]
	if !ok {
		var err error
		if prov, err = p.newInstProvider(installationID); err != nil {
			p.mu.Unlock()
			return "", err
		}
		p.providers[installationID] = prov
	}
	p.mu.Unlock()
	return prov.Token(ctx)
}

var _ RepoTokenProvider = (*MultiOrgAppAuthProvider)(nil)
