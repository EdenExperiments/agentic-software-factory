package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// IsValidProviderName reports whether name matches ^[a-z0-9][a-z0-9_-]{0,63}$.
func IsValidProviderName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower, isDigit, isSep := c >= 'a' && c <= 'z', c >= '0' && c <= '9', i > 0 && (c == '_' || c == '-')
		if !isLower && !isDigit && !isSep {
			return false
		}
	}
	return true
}

// IsValidEndpointPattern reports whether ep is an allowlisted llmproxy endpoint pattern.
func IsValidEndpointPattern(ep string) bool {
	switch strings.TrimSpace(ep) {
	case "/v1/messages", "/v1/chat/completions", "/v1/responses",
		"/v1beta/models/{model}:generateContent", "/v1beta/models/{model}:streamGenerateContent":
		return true
	default:
		return false
	}
}

// ValidateProviderConfig validates an arbitrary named upstream LLM provider entry.
func ValidateProviderConfig(name string, pcfg ProviderConfig) error {
	if !IsValidProviderName(name) {
		return fmt.Errorf("llm_proxy.providers invalid provider name %q", name)
	}
	if _, ok := pcfg.EffectiveProtocol(name); !ok {
		return fmt.Errorf("llm_proxy.providers[%q].protocol invalid: %q", name, pcfg.Protocol)
	}
	authMode := pcfg.EffectiveAuthMode()
	if !authMode.IsValid() ||
		(authMode == ProviderAuthModeNone && !isBlank(pcfg.APIKeyEnv)) ||
		(authMode == ProviderAuthModeAPIKey && isBlank(pcfg.APIKeyEnv)) {
		return fmt.Errorf("llm_proxy.providers[%q] invalid auth_mode/api_key_env", name)
	}
	if err := ValidateProviderBaseURL(pcfg.BaseURL); err != nil {
		return fmt.Errorf("llm_proxy.providers[%q].base_url: %w", name, err)
	}
	return nil
}

// ValidateProviderBaseURL validates an upstream provider base URL against SSRF,
// credential-in-URL, path-traversal, and plaintext public HTTP risks.
func ValidateProviderBaseURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if trimmed == "" || err != nil || u.Host == "" {
		return fmt.Errorf("invalid URL %q", rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || hasUnsafeBaseURLPath(trimmed, u) {
		return errors.New("must not contain userinfo, query, fragment, or unsafe path")
	}
	return validateProviderHost(scheme, u.Hostname())
}

func hasUnsafeBaseURLPath(rawURL string, u *url.URL) bool {
	lo := strings.ToLower(rawURL)
	if strings.Contains(lo, "%2e") || strings.Contains(lo, "%2f") || strings.Contains(lo, "%5c") || strings.Contains(lo, "%00") {
		return true
	}
	isCtrl := func(r rune) bool { return r < 0x20 || r == 0x7f }
	for _, p := range []string{u.Path, u.RawPath} {
		if strings.Contains(p, "..") || strings.Contains(p, `\`) || strings.IndexFunc(p, isCtrl) >= 0 {
			return true
		}
	}
	return false
}

func validateProviderHost(scheme, hostname string) error {
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if host == "" || host == "metadata" || host == "instance-data" || host == "metadata.google.internal" || strings.HasSuffix(host, ".metadata.google.internal") {
		return fmt.Errorf("blocked or empty host %q", host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return validateProviderIP(scheme, addr.Unmap())
	}
	if isNonCanonicalNumericHost(host) {
		return fmt.Errorf("blocked non-canonical numeric host %q", host)
	}
	if scheme == "http" && !isLocalHost(host) {
		return fmt.Errorf("plaintext http disallowed for public host %q", host)
	}
	return nil
}

func isLocalHost(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || !strings.Contains(host, ".")
}

func isNonCanonicalNumericHost(host string) bool {
	for _, p := range strings.Split(host, ".") {
		if _, err := strconv.ParseUint(p, 0, 64); err != nil {
			return false
		}
	}
	return host != ""
}

func validateProviderIP(scheme string, a netip.Addr) error {
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() {
		return fmt.Errorf("blocked IP %s", a)
	}
	if scheme == "http" && !a.IsLoopback() && !a.IsPrivate() {
		return fmt.Errorf("plaintext http disallowed for public IP %s", a)
	}
	return nil
}

// ValidateHostGatewayHost validates a hostname or IP for containerized_host_gateway mode.
func ValidateHostGatewayHost(raw string) error {
	host := strings.TrimSpace(raw)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\:@?#[];") {
		return fmt.Errorf("invalid host %q", raw)
	}
	return validateProviderHost("http", host)
}

func normalizeDaemonProviders(proxy *LLMProxyConfig) {
	proxy.TransportMode = proxy.EffectiveTransportMode()
	proxy.HostGatewayHost = strings.TrimSpace(proxy.HostGatewayHost)
	for name, pcfg := range proxy.Providers {
		if proto, ok := pcfg.EffectiveProtocol(name); ok {
			pcfg.Protocol = proto
		}
		pcfg.AuthMode, pcfg.BaseURL, pcfg.APIKeyEnv = pcfg.EffectiveAuthMode(), strings.TrimSpace(pcfg.BaseURL), strings.TrimSpace(pcfg.APIKeyEnv)
		proxy.Providers[name] = pcfg
	}
}
