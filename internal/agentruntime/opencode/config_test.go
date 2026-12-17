package opencode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestBuildOpenCodeConfig_WriterAllowsToolsAndProxyWithoutAskRules(t *testing.T) {
	t.Parallel()

	req := agentruntime.RunRequest{
		RunID:         "run-writer-cfg-1",
		RepoFullName:  "org/repo",
		Lane:          config.LaneWriter,
		Scope:         agentruntime.RunScopeWriter,
		Model:         "anthropic/claude-sonnet-4-6",
		WorkspaceDir:  "/var/lib/factoryd/ws/1",
		LLMProxyURL:   "http://10.200.28.1:18080/",
		RunCred:       "secret-run-cred-never-in-json",
		AllowedModels: []string{"anthropic/claude-sonnet-4-6", "anthropic/claude-opus-4-6", "openai/gpt-5.2"},
	}

	raw, err := MarshalOpenCodeConfig(req)
	if err != nil {
		t.Fatalf("MarshalOpenCodeConfig: %v", err)
	}
	if strings.Contains(string(raw), req.RunCred) {
		t.Fatal("generated opencode.json leaked RunCred literal")
	}
	assertNoAskInJSON(t, raw)

	var cfg OpenCodeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("Unmarshal config: %v", err)
	}
	assertWriterConfigFields(t, cfg)
}

func assertWriterConfigFields(t *testing.T, cfg OpenCodeConfig) {
	t.Helper()
	assertWriterModelAndProvider(t, cfg)
	assertWriterPermissions(t, cfg.Permission)
}

func assertWriterModelAndProvider(t *testing.T, cfg OpenCodeConfig) {
	t.Helper()
	if cfg.Model != "anthropic/claude-sonnet-4-6" || cfg.Autoupdate || cfg.Share != "disabled" {
		t.Fatalf("unexpected top-level config: %+v", cfg)
	}
	prov, ok := cfg.Provider["anthropic"]
	if !ok || prov.Options.BaseURL != "http://10.200.28.1:18080" || prov.Options.APIKey != "{env:FACTORY_RUN_TOKEN}" {
		t.Fatalf("unexpected anthropic provider config: %+v", prov)
	}
	if _, ok := prov.Models["claude-opus-4-6"]; !ok {
		t.Fatalf("expected allowed anthropic model included in %+v", prov.Models)
	}
	if _, leakedOtherProv := prov.Models["gpt-5.2"]; leakedOtherProv {
		t.Fatalf("did not expect openai model under anthropic provider: %+v", prov.Models)
	}
}

func assertWriterPermissions(t *testing.T, perms map[string]string) {
	t.Helper()
	for _, allowed := range []string{"read", "glob", "grep", "list", "edit", "write", "patch", "bash", "factory-check"} {
		if perms[allowed] != PermissionAllow {
			t.Fatalf("expected writer permission %q=allow, got %q", allowed, perms[allowed])
		}
	}
	for _, denied := range []string{"*", "webfetch", "websearch", "external_directory", "doom_loop"} {
		if perms[denied] != PermissionDeny {
			t.Fatalf("expected writer permission %q=deny, got %q", denied, perms[denied])
		}
	}
}

func TestBuildOpenCodeConfig_ReadOnlyAndUntrustedDenyMutations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		req  agentruntime.RunRequest
		want string
	}{
		{
			name: "explicit_read_only_writer_lane",
			req: agentruntime.RunRequest{
				RunID:        "run-ro-1",
				Lane:         config.LaneWriter,
				Scope:        agentruntime.RunScopeWriter,
				ReadOnly:     true,
				Model:        "openai/gpt-5.2",
				WorkspaceDir: "/var/lib/factoryd/ws/ro1",
				LLMProxyURL:  "http://10.200.28.1:18080",
			},
			want: "http://10.200.28.1:18080/v1",
		},
		{
			name: "untrusted_pr_review_default_proxy",
			req: agentruntime.RunRequest{
				RunID:        "run-ro-2",
				Lane:         config.LanePRReview,
				Scope:        agentruntime.RunScopeUntrusted,
				Model:        "openai/gpt-5.2",
				WorkspaceDir: "/var/lib/factoryd/ws/ro2",
			},
			want: agentruntime.DefaultUntrustedLLMProxyURL + "/v1",
		},
		{
			name: "path_b_reviewer_lane_is_readonly",
			req: agentruntime.RunRequest{
				RunID:        "run-ro-3",
				Lane:         config.LaneReviewer,
				Scope:        agentruntime.RunScopeWriter,
				Model:        "openai/gpt-5.2",
				WorkspaceDir: "/var/lib/factoryd/ws/ro3",
			},
			want: agentruntime.DefaultWriterLLMProxyURL + "/v1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := MarshalOpenCodeConfig(tc.req)
			if err != nil {
				t.Fatalf("MarshalOpenCodeConfig: %v", err)
			}
			assertNoAskInJSON(t, raw)

			var cfg OpenCodeConfig
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			assertReadOnlyPermissions(t, cfg.Permission)
			if gotURL := cfg.Provider["openai"].Options.BaseURL; gotURL != tc.want {
				t.Fatalf("openai baseURL = %q, want %q", gotURL, tc.want)
			}
		})
	}
}

func assertReadOnlyPermissions(t *testing.T, perms map[string]string) {
	t.Helper()
	for _, allowed := range []string{"read", "glob", "grep", "list"} {
		if perms[allowed] != PermissionAllow {
			t.Fatalf("expected RO permission %q=allow, got %q", allowed, perms[allowed])
		}
	}
	for _, denied := range []string{"*", "edit", "write", "patch", "multiedit", "bash", "factory-check", "webfetch", "task"} {
		if perms[denied] != PermissionDeny {
			t.Fatalf("expected RO permission %q=deny, got %q", denied, perms[denied])
		}
	}
}

func TestValidateOpenCodeConfig_RejectsAskRules(t *testing.T) {
	t.Parallel()

	err := ValidateOpenCodeConfig(OpenCodeConfig{
		Model: "anthropic/claude-sonnet-4-6",
		Permission: map[string]string{
			"read": PermissionAllow,
			"edit": "ask",
		},
		Provider: map[string]ProviderConfig{
			"anthropic": {Options: ProviderOptions{BaseURL: "http://10.200.28.1:18080"}},
		},
	})
	if err == nil || workflow.ClassifyError(err) != workflow.ErrorClassTerminalPolicy {
		t.Fatalf("expected terminal_policy error on ask rule, got %v", err)
	}
}

func assertNoAskInJSON(t *testing.T, raw []byte) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal json for ask check: %v", err)
	}
	walkJSONForAsk(t, doc)
}

func walkJSONForAsk(t *testing.T, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if strings.EqualFold(k, "ask") {
				t.Fatalf("unexpected ask key in opencode.json: %v", x)
			}
			walkJSONForAsk(t, val)
		}
	case []any:
		for _, item := range x {
			walkJSONForAsk(t, item)
		}
	case string:
		if strings.EqualFold(strings.TrimSpace(x), "ask") {
			t.Fatalf("unexpected ask value in opencode.json")
		}
	}
}
