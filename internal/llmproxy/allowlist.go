// Package llmproxy implements the dual-bridge embedded host LLM credential
// proxy with path-normalized endpoint allowlists, per-run model allowlists,
// constant-time per-bridge bearer token authentication, 4-bucket metering, and
// pre-flight / mid-stream budget enforcement.
package llmproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy/metering"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

var (
	// ErrEndpointNotAllowed indicates the request path is outside the provider endpoint allowlist.
	ErrEndpointNotAllowed = errors.New("endpoint not allowed")
	// ErrModelNotAllowed indicates the requested model or provider is not allowlisted for the run.
	ErrModelNotAllowed = errors.New("model not allowed")
	// ErrInvalidRequest indicates a malformed HTTP request body or invalid model/stream field.
	ErrInvalidRequest = errors.New("invalid request payload")
)

var (
	geminiRoutePattern = regexp.MustCompile(`^/v1beta/models/([a-zA-Z0-9._-]+):(generateContent|streamGenerateContent)$`)
	googleModelPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
)

// NormalizedRoute describes a validated, path-normalized upstream LLM route.
type NormalizedRoute struct {
	Provider     metering.Provider
	Endpoint     metering.Endpoint
	CleanPath    string
	Template     string
	GeminiModel  string
	IsStreamHint bool
}

// ValidateRequestPath normalizes and validates the HTTP request path against
// path-traversal payloads, metering.EndpointForPath, and optional allowedEndpoints.
func ValidateRequestPath(r *http.Request, allowedEndpoints []string) (NormalizedRoute, error) {
	if r == nil || r.URL == nil {
		return NormalizedRoute{}, fmt.Errorf("%w: missing request URL", ErrEndpointNotAllowed)
	}
	candidates := collectPathCandidates(r)
	for _, raw := range candidates {
		if !isSafeRawPath(raw) {
			return NormalizedRoute{}, fmt.Errorf("%w: unsafe request path", ErrEndpointNotAllowed)
		}
	}

	cleaned := path.Clean(r.URL.Path)
	provider, endpoint, ok := metering.EndpointForPath(cleaned)
	if !ok {
		return NormalizedRoute{}, fmt.Errorf("%w: path %q is not allowlisted", ErrEndpointNotAllowed, cleaned)
	}

	route := NormalizedRoute{
		Provider:  provider,
		Endpoint:  endpoint,
		CleanPath: cleaned,
		Template:  string(endpoint),
	}
	if provider == metering.ProviderGoogle {
		m := geminiRoutePattern.FindStringSubmatch(cleaned)
		if len(m) != 3 {
			return NormalizedRoute{}, fmt.Errorf("%w: invalid gemini model path", ErrEndpointNotAllowed)
		}
		route.GeminiModel = m[1]
		route.Template = "/v1beta/models/{model}:" + m[2]
		route.IsStreamHint = m[2] == "streamGenerateContent"
	}

	if !matchesEndpointAllowlist(route, allowedEndpoints) {
		return NormalizedRoute{}, fmt.Errorf("%w: endpoint %q disabled by configuration", ErrEndpointNotAllowed, route.Template)
	}
	return route, nil
}

func collectPathCandidates(r *http.Request) []string {
	candidates := []string{r.URL.Path}
	if r.URL.RawPath != "" {
		candidates = append(candidates, r.URL.RawPath)
	}
	if r.RequestURI != "" {
		if uriPath, ok := extractRequestURIPath(r.RequestURI); ok {
			candidates = append(candidates, uriPath)
		} else {
			candidates = append(candidates, r.RequestURI)
		}
	}
	return candidates
}

func extractRequestURIPath(rawURI string) (string, bool) {
	noQuery, _, _ := strings.Cut(rawURI, "?")
	if strings.HasPrefix(noQuery, "/") {
		return noQuery, true
	}
	u, err := url.Parse(rawURI)
	if err != nil || u.Path == "" {
		return "", false
	}
	if u.RawPath != "" {
		return u.RawPath, true
	}
	return u.Path, true
}

func isSafeRawPath(raw string) bool {
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return false
	}
	if hasUnsafePathChars(raw) {
		return false
	}
	lower := strings.ToLower(raw)
	if strings.Contains(raw, "..") ||
		strings.Contains(raw, "//") ||
		strings.Contains(raw, `\`) ||
		strings.Contains(raw, "/./") ||
		strings.HasSuffix(raw, "/.") {
		return false
	}
	return !hasEncodedTraversal(lower)
}

func hasUnsafePathChars(raw string) bool {
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == ' ' || c == '#' {
			return true
		}
	}
	return false
}

func hasEncodedTraversal(lower string) bool {
	encoded := []string{"%2e", "%2f", "%5c", "%25", "%00"}
	for _, pat := range encoded {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func matchesEndpointAllowlist(route NormalizedRoute, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, entry := range allowed {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if trimmed == route.Template || trimmed == route.CleanPath || trimmed == string(route.Endpoint) {
			return true
		}
	}
	return false
}

// ExtractRequestModel extracts the requested model and streaming flag from the
// normalized route and JSON request body.
func ExtractRequestModel(route NormalizedRoute, body []byte) (string, bool, error) {
	trimmed := bytes.TrimSpace(body)
	if route.Provider == metering.ProviderGoogle {
		return extractGoogleRequestModel(route, trimmed)
	}
	return extractJSONBodyModel(trimmed)
}

func extractGoogleRequestModel(route NormalizedRoute, trimmed []byte) (string, bool, error) {
	if len(trimmed) == 0 {
		return route.GeminiModel, route.IsStreamHint, nil
	}
	if trimmed[0] != '{' {
		return "", false, fmt.Errorf("%w: request body must be a JSON object", ErrInvalidRequest)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return "", false, fmt.Errorf("%w: parse JSON body: %w", ErrInvalidRequest, err)
	}
	if rawModel, exists := fields["model"]; exists && !bytes.Equal(bytes.TrimSpace(rawModel), []byte("null")) {
		var bodyModel string
		if err := json.Unmarshal(rawModel, &bodyModel); err != nil {
			return "", false, fmt.Errorf("%w: model must be a string: %w", ErrInvalidRequest, err)
		}
		trimmedModel := strings.TrimSpace(bodyModel)
		if trimmedModel != "" && !modelsMatchForProvider(metering.ProviderGoogle, trimmedModel, route.GeminiModel) {
			return "", false, fmt.Errorf("%w: body model %q conflicts with URL model %q", ErrModelNotAllowed, trimmedModel, route.GeminiModel)
		}
	}
	return route.GeminiModel, route.IsStreamHint, nil
}

func extractJSONBodyModel(trimmed []byte) (string, bool, error) {
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false, fmt.Errorf("%w: request body must be a JSON object", ErrInvalidRequest)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return "", false, fmt.Errorf("%w: parse JSON body: %w", ErrInvalidRequest, err)
	}
	rawModel, hasModel := fields["model"]
	if !hasModel || bytes.Equal(bytes.TrimSpace(rawModel), []byte("null")) {
		return "", false, fmt.Errorf("%w: missing model field", ErrModelNotAllowed)
	}
	var model string
	if err := json.Unmarshal(rawModel, &model); err != nil {
		return "", false, fmt.Errorf("%w: model must be a string: %w", ErrInvalidRequest, err)
	}
	if strings.TrimSpace(model) == "" {
		return "", false, fmt.Errorf("%w: empty model field", ErrModelNotAllowed)
	}

	var isStream bool
	if rawStream, hasStream := fields["stream"]; hasStream && !bytes.Equal(bytes.TrimSpace(rawStream), []byte("null")) {
		if err := json.Unmarshal(rawStream, &isStream); err != nil {
			return "", false, fmt.Errorf("%w: stream must be a boolean: %w", ErrInvalidRequest, err)
		}
	}
	return model, isStream, nil
}

// ValidateModel enforces the run's single allowed provider and per-run model allowlist.
// It returns the canonical "<provider>/<model>" identifier when allowed.
func ValidateModel(allowedProvider metering.Provider, allowedModels []string, reqProvider metering.Provider, reqModel string) (string, error) {
	if !allowedProvider.IsValid() || !reqProvider.IsValid() || reqProvider != allowedProvider {
		return "", fmt.Errorf("%w: provider %q not allowed for run", ErrModelNotAllowed, reqProvider)
	}
	proto, _ := config.InferProviderProtocol(string(allowedProvider))
	return ValidateModelForProvider(allowedProvider, proto, allowedModels, reqModel)
}

// ValidateModelForProvider enforces the per-run model allowlist for an arbitrary
// named provider and wire protocol, returning the canonical "<provider>/<model>" ID.
func ValidateModelForProvider(provider metering.Provider, proto config.ProviderProtocol, allowedModels []string, reqModel string) (string, error) {
	if !config.IsValidProviderName(string(provider)) {
		return "", fmt.Errorf("%w: invalid provider %q", ErrModelNotAllowed, provider)
	}
	canonical, bare, ok := normalizeModelForNamedProvider(provider, proto, reqModel)
	if !ok {
		return "", fmt.Errorf("%w: invalid model %q", ErrModelNotAllowed, reqModel)
	}
	for _, candidate := range allowedModels {
		if modelsMatchForNamedProvider(provider, proto, candidate, bare) ||
			modelsMatchForNamedProvider(provider, proto, candidate, canonical) {
			return canonical, nil
		}
	}
	return "", fmt.Errorf("%w: model %q not in run allowlist", ErrModelNotAllowed, reqModel)
}

func modelsMatchForProvider(provider metering.Provider, a, b string) bool {
	proto, _ := config.InferProviderProtocol(string(provider))
	return modelsMatchForNamedProvider(provider, proto, a, b)
}

func modelsMatchForNamedProvider(provider metering.Provider, proto config.ProviderProtocol, a, b string) bool {
	ca, ba, okA := normalizeModelForNamedProvider(provider, proto, a)
	cb, bb, okB := normalizeModelForNamedProvider(provider, proto, b)
	if !okA || !okB {
		return false
	}
	return ca == cb && ba == bb
}

func normalizeModelForNamedProvider(provider metering.Provider, proto config.ProviderProtocol, model string) (canonical, bare string, ok bool) {
	if !config.IsValidProviderName(string(provider)) || !isSafeModelToken(model) {
		return "", "", false
	}
	prefix := string(provider) + "/"
	switch {
	case provider.IsValid() && strings.Contains(model, "/"):
		p, rest, _ := strings.Cut(model, "/")
		if p != string(provider) || strings.Contains(rest, "/") {
			return "", "", false
		}
		canonical, bare = model, rest
	case strings.HasPrefix(model, prefix):
		canonical, bare = model, strings.TrimPrefix(model, prefix)
	default:
		canonical, bare = prefix+model, model
	}
	if !isValidBareModel(proto, bare) {
		return "", "", false
	}
	return canonical, bare, true
}

func isValidBareModel(proto config.ProviderProtocol, bare string) bool {
	if bare == "" || strings.HasPrefix(bare, "/") || strings.HasSuffix(bare, "/") {
		return false
	}
	return proto != config.ProviderProtocolGoogle || googleModelPattern.MatchString(bare)
}

func isSafeModelToken(model string) bool {
	return model != "" && strings.TrimSpace(model) == model &&
		!strings.Contains(model, "..") && !strings.Contains(model, `\`) &&
		!strings.Contains(model, "//") && !strings.ContainsAny(model, "\t?") &&
		!hasUnsafePathChars(model) && !hasEncodedTraversal(strings.ToLower(model))
}
