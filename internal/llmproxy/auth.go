package llmproxy

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// ErrProviderAuthUnavailable indicates a provider has no active credential.
var ErrProviderAuthUnavailable = errors.New("provider authentication token unavailable")

// RotatingTokenSource holds a host-side OAuth/subscription bearer token behind
// an atomic.Pointer so token rotations apply lock-free without data races.
type RotatingTokenSource struct {
	current    atomic.Pointer[string]
	classifier *secretclassifier.Classifier
	label      string
}

// NewRotatingTokenSource constructs a RotatingTokenSource seeded with initialToken.
func NewRotatingTokenSource(initialToken string, classifier *secretclassifier.Classifier, label string) (*RotatingTokenSource, error) {
	src := &RotatingTokenSource{classifier: classifier, label: defaultStr(label, "llmproxy_oauth_token")}
	if err := src.Rotate(initialToken); err != nil {
		return nil, err
	}
	return src, nil
}

// Rotate atomically replaces the active host bearer token.
func (s *RotatingTokenSource) Rotate(newToken string) error {
	if s == nil {
		return errors.New("rotating token source is nil")
	}
	trimmed := strings.TrimSpace(newToken)
	if len(trimmed) <= 0 {
		return errors.New("rotating token must not be empty")
	}
	if s.classifier != nil {
		s.classifier.RegisterLiteral(s.label, trimmed)
	}
	s.current.Store(&trimmed)
	return nil
}

// Token returns the active token via a lock-free atomic load.
func (s *RotatingTokenSource) Token() string {
	if s == nil {
		return ""
	}
	if ptr := s.current.Load(); ptr != nil {
		return *ptr
	}
	return ""
}

func (u parsedUpstream) resolveAuthHeader() (string, string, error) {
	switch u.authMode {
	case config.ProviderAuthModeNone:
		return "", "", nil
	case config.ProviderAuthModeOAuthRotating:
		if tok := strings.TrimSpace(u.tokenSource.Token()); len(tok) > 0 {
			return "Authorization", "Bearer " + tok, nil
		}
		return "", "", fmt.Errorf("%w: provider %s has no active oauth token", ErrProviderAuthUnavailable, u.providerName)
	case config.ProviderAuthModeAPIKey:
		if len(u.cred) <= 0 {
			return "", "", fmt.Errorf("%w: provider %s has empty api key", ErrProviderAuthUnavailable, u.providerName)
		}
		switch u.protocol {
		case config.ProviderProtocolAnthropic:
			return "x-api-key", u.cred, nil
		case config.ProviderProtocolOpenAIChat, config.ProviderProtocolOpenAIResponses:
			return "Authorization", "Bearer " + u.cred, nil
		case config.ProviderProtocolGoogle:
			return "x-goog-api-key", u.cred, nil
		default:
			return "", "", fmt.Errorf("%w: unsupported protocol %q", ErrProviderAuthUnavailable, u.protocol)
		}
	default:
		return "", "", fmt.Errorf("%w: unsupported auth_mode %q", ErrProviderAuthUnavailable, u.authMode)
	}
}

func (u parsedUpstream) matchesRoute(route NormalizedRoute) bool {
	if !u.protocolExplicit && u.providerName == metering.ProviderOpenAI {
		return route.Provider == metering.ProviderOpenAI
	}
	_, wantEP, err := metering.ProviderForProtocol(u.protocol)
	return err == nil && route.Endpoint == wantEP
}

func rotateProviderInMap(providers map[metering.Provider]parsedUpstream, provider metering.Provider, newToken string, classifier *secretclassifier.Classifier) error {
	name := metering.Provider(strings.ToLower(strings.TrimSpace(string(provider))))
	up, ok := providers[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrProviderNotConfigured, name)
	}
	if up.authMode != config.ProviderAuthModeOAuthRotating || up.tokenSource == nil {
		return fmt.Errorf("provider %s is not configured with auth_mode oauth_rotating", name)
	}
	if classifier != nil && strings.TrimSpace(newToken) != "" {
		classifier.RegisterLiteral("llmproxy_oauth_"+string(name), strings.TrimSpace(newToken))
	}
	return up.tokenSource.Rotate(newToken)
}
