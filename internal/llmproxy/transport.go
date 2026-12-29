package llmproxy

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	// DefaultHostGatewayHost is the default container-facing host gateway hostname.
	DefaultHostGatewayHost = "host.docker.internal"
	// DefaultHostGatewayWriterListenAddr is the default loopback bind address for writer proxy in host-gateway mode.
	DefaultHostGatewayWriterListenAddr = "127.0.0.1:18080"
	// DefaultHostGatewayUntrustedListenAddr is the default loopback bind address for untrusted proxy in host-gateway mode.
	DefaultHostGatewayUntrustedListenAddr = "127.0.0.1:18082"
)

// ResolveProxyTransport validates llm_proxy transport_mode, listen addresses, and
// host_gateway_host, returning resolved listen addresses and sandbox-facing URLs.
func ResolveProxyTransport(cfg config.LLMProxyConfig) (wListen, uListen, wURL, uURL string, err error) {
	mode := cfg.EffectiveTransportMode()
	if !mode.IsValid() {
		return "", "", "", "", fmt.Errorf("llmproxy: unsupported transport_mode %q", cfg.TransportMode)
	}
	if mode == config.LLMProxyTransportNativeBridge {
		wListen, uListen = defaultStr(cfg.WriterListenAddr, DefaultWriterListenAddr), defaultStr(cfg.UntrustedListenAddr, DefaultUntrustedListenAddr)
		return wListen, uListen, "http://" + wListen, "http://" + uListen, nil
	}
	wListen, uListen = defaultStr(cfg.WriterListenAddr, DefaultHostGatewayWriterListenAddr), defaultStr(cfg.UntrustedListenAddr, DefaultHostGatewayUntrustedListenAddr)
	gwHost := cfg.EffectiveHostGatewayHost()
	if err := config.ValidateHostGatewayHost(gwHost); err != nil {
		return "", "", "", "", fmt.Errorf("llmproxy: invalid host_gateway_host: %w", err)
	}
	wPort, err := validateHostGatewayBindAddr("writer_listen_addr", wListen)
	if err != nil {
		return "", "", "", "", err
	}
	uPort, err := validateHostGatewayBindAddr("untrusted_listen_addr", uListen)
	if err != nil {
		return "", "", "", "", err
	}
	if wPort != "0" && uPort != "0" && wPort == uPort {
		return "", "", "", "", fmt.Errorf("llmproxy: containerized_host_gateway requires distinct writer and untrusted ports (both %s)", wPort)
	}
	return wListen, uListen, "http://" + net.JoinHostPort(gwHost, wPort), "http://" + net.JoinHostPort(gwHost, uPort), nil
}

func validateHostGatewayBindAddr(field, raw string) (string, error) {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("llmproxy: %s %q must be ip:port: %w", field, raw, err)
	}
	if a := ap.Addr().Unmap(); a.IsUnspecified() || (!a.IsLoopback() && !a.IsPrivate()) {
		return "", fmt.Errorf("llmproxy: %s %q must bind loopback or private IP (not wildcard/public)", field, raw)
	}
	return fmt.Sprintf("%d", ap.Port()), nil
}

func sandboxURLForBoundAddr(mode config.LLMProxyTransportMode, gwHost, boundAddr, fallbackURL string) string {
	if strings.TrimSpace(boundAddr) == "" {
		return fallbackURL
	}
	if mode != config.LLMProxyTransportContainerizedHostGateway {
		return "http://" + boundAddr
	}
	if _, port, err := net.SplitHostPort(boundAddr); err == nil && port != "" {
		return "http://" + net.JoinHostPort(gwHost, port)
	}
	return fallbackURL
}
