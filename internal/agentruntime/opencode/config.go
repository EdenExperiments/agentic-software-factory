// Package opencode implements OpenCodeAdapter, the headless opencode.json
// configuration generator, and the OpenAPI 3.1 HTTP + SSE client for `opencode serve`.
package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// OpenCodeConfigSchema is the canonical schema URI for opencode.json.
	OpenCodeConfigSchema = "https://opencode.ai/config.json"

	// PermissionAllow allows tool execution without interactive prompts.
	PermissionAllow = "allow"
	// PermissionDeny forbids tool execution unconditionally.
	PermissionDeny = "deny"

	defaultModelRef = "anthropic/claude-sonnet-4-6"
)

// OpenCodeConfig models headless opencode.json configuration with strict allow/deny permissions.
type OpenCodeConfig struct {
	Schema     string                    `json:"$schema,omitempty"`
	Model      string                    `json:"model"`
	Autoupdate bool                      `json:"autoupdate"`
	Share      string                    `json:"share,omitempty"`
	Permission map[string]string         `json:"permission"`
	Provider   map[string]ProviderConfig `json:"provider,omitempty"`
}

// ProviderConfig defines an upstream LLM proxy provider entry in opencode.json.
type ProviderConfig struct {
	Options ProviderOptions        `json:"options"`
	Models  map[string]ModelConfig `json:"models,omitempty"`
}

// ProviderOptions configures proxy baseURL and env-var-referenced run credential.
type ProviderOptions struct {
	BaseURL string `json:"baseURL"`
	APIKey  string `json:"apiKey"`
}

// ModelConfig declares an enabled model entry under a provider.
type ModelConfig struct {
	Name string `json:"name,omitempty"`
}

// IsReadOnlyRequest reports whether req must execute strictly read-only.
func IsReadOnlyRequest(req agentruntime.RunRequest) bool {
	if req.ReadOnly || req.Scope.IsUntrusted() {
		return true
	}
	return req.Lane == config.LanePRReview || req.Lane == config.LaneReviewer
}

// SplitModelID splits "provider/model" into (provider, model). When no slash is
// present, provider defaults to "anthropic".
func SplitModelID(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultModelRef
	}
	prov, model, ok := strings.Cut(trimmed, "/")
	if !ok {
		return "anthropic", trimmed
	}
	prov = strings.ToLower(strings.TrimSpace(prov))
	model = strings.TrimSpace(model)
	if prov == "" {
		prov = "anthropic"
	}
	if model == "" {
		model = "claude-sonnet-4-6"
	}
	return prov, model
}

// BuildOpenCodeConfig constructs a validated headless opencode.json configuration
// for req with zero "ask" permission rules.
func BuildOpenCodeConfig(req agentruntime.RunRequest) (OpenCodeConfig, error) {
	provID, modelID := SplitModelID(req.Model)
	fullModel := provID + "/" + modelID
	baseURL := resolveProviderBaseURL(provID, req)
	models := buildProviderModelsMap(provID, modelID, req.AllowedModels)

	cfg := OpenCodeConfig{
		Schema:     OpenCodeConfigSchema,
		Model:      fullModel,
		Autoupdate: false,
		Share:      "disabled",
		Permission: buildPermissions(IsReadOnlyRequest(req)),
		Provider: map[string]ProviderConfig{
			provID: {
				Options: ProviderOptions{
					BaseURL: baseURL,
					APIKey:  openCodeEnvRef("FACTORY_RUN_TOKEN"),
				},
				Models: models,
			},
		},
	}
	if err := ValidateOpenCodeConfig(cfg); err != nil {
		return OpenCodeConfig{}, err
	}
	return cfg, nil
}

func openCodeEnvRef(envVar string) string {
	return "{env:" + envVar + "}"
}

// MarshalOpenCodeConfig builds, validates, and serializes opencode.json for req.
func MarshalOpenCodeConfig(req agentruntime.RunRequest) ([]byte, error) {
	cfg, err := BuildOpenCodeConfig(req)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal opencode config: %w", err)
	}
	cred := strings.TrimSpace(req.RunCred)
	if cred != "" && strings.Contains(string(raw), cred) {
		return nil, workflow.NewWorkflowError(
			workflow.ErrorClassTerminalPolicy,
			"opencode_config_credential_leak",
			"generated opencode.json must never embed literal run credentials",
			nil,
		)
	}
	return append(raw, '\n'), nil
}

// ValidateOpenCodeConfig enforces headless allow/deny invariants (zero "ask" rules)
// and required provider proxy configuration.
func ValidateOpenCodeConfig(cfg OpenCodeConfig) error {
	if strings.TrimSpace(cfg.Model) == "" {
		return errors.New("opencode config model must not be empty")
	}
	if len(cfg.Permission) == 0 {
		return errors.New("opencode config permission map must not be empty")
	}
	for tool, rule := range cfg.Permission {
		switch rule {
		case PermissionAllow, PermissionDeny:
		default:
			return workflow.NewWorkflowError(
				workflow.ErrorClassTerminalPolicy,
				"opencode_invalid_permission_rule",
				fmt.Sprintf("headless opencode permission %q=%q must be allow or deny (ask forbidden)", tool, rule),
				nil,
			)
		}
	}
	for provID, pcfg := range cfg.Provider {
		if strings.TrimSpace(pcfg.Options.BaseURL) == "" {
			return fmt.Errorf("opencode provider %q baseURL must not be empty", provID)
		}
	}
	return nil
}

func resolveProviderBaseURL(providerID string, req agentruntime.RunRequest) string {
	raw := strings.TrimSpace(req.LLMProxyURL)
	if raw == "" {
		if req.Scope.IsUntrusted() {
			raw = agentruntime.DefaultUntrustedLLMProxyURL
		} else {
			raw = agentruntime.DefaultWriterLLMProxyURL
		}
	}
	cleaned := strings.TrimRight(raw, "/")
	if providerID == "openai" && !strings.HasSuffix(cleaned, "/v1") {
		return cleaned + "/v1"
	}
	return cleaned
}

func buildProviderModelsMap(providerID, primaryModel string, allowed []string) map[string]ModelConfig {
	out := map[string]ModelConfig{
		primaryModel: {},
	}
	for _, item := range allowed {
		p, m := SplitModelID(item)
		if p == providerID && m != "" {
			out[m] = ModelConfig{}
		}
	}
	return out
}

func buildPermissions(readOnly bool) map[string]string {
	if readOnly {
		return map[string]string{
			"*":                  PermissionDeny,
			"read":               PermissionAllow,
			"glob":               PermissionAllow,
			"grep":               PermissionAllow,
			"list":               PermissionAllow,
			"lsp":                PermissionAllow,
			"todoread":           PermissionAllow,
			"edit":               PermissionDeny,
			"write":              PermissionDeny,
			"patch":              PermissionDeny,
			"multiedit":          PermissionDeny,
			"bash":               PermissionDeny,
			"factory-check":      PermissionDeny,
			"webfetch":           PermissionDeny,
			"websearch":          PermissionDeny,
			"task":               PermissionDeny,
			"external_directory": PermissionDeny,
			"doom_loop":          PermissionDeny,
		}
	}
	return map[string]string{
		"*":                  PermissionDeny,
		"read":               PermissionAllow,
		"glob":               PermissionAllow,
		"grep":               PermissionAllow,
		"list":               PermissionAllow,
		"lsp":                PermissionAllow,
		"todoread":           PermissionAllow,
		"todowrite":          PermissionAllow,
		"edit":               PermissionAllow,
		"write":              PermissionAllow,
		"patch":              PermissionAllow,
		"multiedit":          PermissionAllow,
		"bash":               PermissionAllow,
		"factory-check":      PermissionAllow,
		"webfetch":           PermissionDeny,
		"websearch":          PermissionDeny,
		"external_directory": PermissionDeny,
		"doom_loop":          PermissionDeny,
	}
}
