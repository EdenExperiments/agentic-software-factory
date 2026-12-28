package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const exampleDaemonYAML = `
version: 1
data_dir: "/var/lib/factoryd"
postgres:
  migrator_url_env: "FACTORYD_MIGRATOR_DSN"
  factory_url_env: "FACTORYD_FACTORY_DSN"
  review_url_env: "FACTORYD_REVIEW_DSN"
  ops_url_env: "FACTORYD_OPS_DSN"
github:
  auth_mode: app
  app_id: 123456
  private_key_path: "/etc/factoryd/github-app.pem"
  allow_public_repos: false
  commit_signing:
    enabled: false
    format: "ssh"
    key_path: ""
  webhook:
    enabled: false
    listen_addr: "127.0.0.1:8081"
    secret_env: "FACTORYD_WEBHOOK_SECRET"
ops:
  listen_addr: "127.0.0.1:8080"
  bearer_token_env: "FACTORYD_OPS_TOKEN"
llm_proxy:
  writer_subnet: "10.200.28.0/24"
  writer_listen_addr: "10.200.28.1:18080"
  writer_docker_network: "factory_writer_net"
  untrusted_subnet: "10.200.29.0/24"
  untrusted_listen_addr: "10.200.29.1:18080"
  untrusted_docker_network: "factory_untrusted_net"
  allowed_endpoints:
    - "/v1/messages"
    - "/v1/chat/completions"
    - "/v1/responses"
    - "/v1beta/models/{model}:generateContent"
    - "/v1beta/models/{model}:streamGenerateContent"
  providers:
    anthropic:
      base_url: "https://api.anthropic.com"
      api_key_env: "ANTHROPIC_API_KEY"
    openai:
      base_url: "https://api.openai.com/v1"
      api_key_env: "OPENAI_API_KEY"
    google:
      base_url: "https://generativelanguage.googleapis.com"
      api_key_env: "GEMINI_API_KEY"
registry_proxy:
  writer_listen_addr: "10.200.28.1:18081"
  writer_default_enabled: false
  require_per_run_token: true
  max_unknown_404_per_run: 5
  allowed_upstreams:
    - "https://proxy.golang.org"
    - "https://sum.golang.org"
models:
  aliases:
    frontier: "anthropic/claude-opus-4-6"
    standard: "anthropic/claude-sonnet-4-6"
    fast: "anthropic/claude-haiku-4-5"
    critic_alt: "openai/gpt-5.2"
    gemini_fast: "google/gemini-2.5-flash"
  pricing_file: ""
  pricing_usd_per_1m:
    "anthropic/claude-opus-4-6":   { input: 15.00, output: 75.00, cache_read: 1.50, cache_write: 18.75 }
    "anthropic/claude-sonnet-4-6": { input:  3.00, output: 15.00, cache_read: 0.30, cache_write:  3.75 }
    "anthropic/claude-haiku-4-5":  { input:  0.80, output:  4.00, cache_read: 0.08, cache_write:  1.00 }
    "openai/gpt-5.2":              { input:  2.50, output: 10.00, cache_read: 0.625, cache_write: 0.00 }
    "google/gemini-2.5-flash":     { input:  0.15, output:  0.60, cache_read: 0.0375, cache_write: 0.00 }
budgets:
  global_max_cost_usd_per_day: 50.00
  default_repo_max_cost_usd_per_day: 25.00
  default_max_cost_usd_per_task:
    low: 2.00
    medium: 5.00
    high: 12.00
  default_external_pr_max_cost_usd_per_day: 10.00
  default_external_pr_max_reviews_per_hour: 10
  reservation_ttl: "30m"
concurrency:
  max_active_containers: 2
  per_repo_max_active: 1
  lanes:
    writer: 1
    reviewer: 2
    pr_review: 1
    critic: 2
    intake: 1
    revise: 1
    ci_fix: 1
    rebase: 1
sandbox:
  writer_runtime: "docker"
  path_a_runtime: "runsc"
  allowed_image_prefixes:
    - "ghcr.io/your-org/factory-sandbox-"
  require_digest_pinning: true
retention:
  artifacts_ttl: "720h"
  clones_ttl: "24h"
  sessions_ttl: "168h"
  river_jobs_ttl: "720h"
  unused_cache_volumes_ttl: "168h"
notifications:
  webhooks: []
enrolled_repos:
  - owner: "your-org"
    name: "your-repo"
    enabled: true
    max_cost_usd_per_day: 25.00
    active_poll_interval: "10s"
    idle_poll_interval: "45s"
`

const validImageSHA = "ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestLaneAndAdapterRegistries(t *testing.T) {
	lanes := AllLanes()
	if len(lanes) != 8 {
		t.Fatalf("expected 8 canonical lanes, got %d", len(lanes))
	}
	seen := make(map[Lane]bool, len(lanes))
	for _, l := range lanes {
		if !IsValidLane(l) {
			t.Errorf("AllLanes() returned invalid lane %q", l)
		}
		if seen[l] {
			t.Errorf("duplicate lane %q in AllLanes()", l)
		}
		seen[l] = true
	}
	if IsValidLane(Lane("unknown")) {
		t.Error("expected unknown lane to be invalid")
	}

	validAdapters := []AdapterType{AdapterOpenCode, AdapterACP, AdapterAntigravity, AdapterLLMDirect}
	for _, a := range validAdapters {
		if !IsValidAdapterType(a) {
			t.Errorf("expected adapter %q to be valid", a)
		}
	}
	if IsValidAdapterType(AdapterType("bogus")) {
		t.Error("expected bogus adapter to be invalid")
	}
}

func TestDurationYAML(t *testing.T) {
	d := Duration(45 * time.Second)
	if d.Std() != 45*time.Second {
		t.Fatalf("expected 45s, got %v", d.Std())
	}
	marshaled, err := d.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML failed: %v", err)
	}
	if marshaled != "45s" {
		t.Fatalf("expected \"45s\", got %v", marshaled)
	}

	var decoded Duration
	if err := yaml.Unmarshal([]byte(`"15m"`), &decoded); err != nil {
		t.Fatalf("unmarshal duration failed: %v", err)
	}
	if decoded.Std() != 15*time.Minute {
		t.Fatalf("expected 15m, got %v", decoded.Std())
	}

	for _, bad := range []string{`""`, `"not-a-duration"`, `[1, 2]`, `123`} {
		var tmp Duration
		if err := yaml.Unmarshal([]byte(bad), &tmp); err == nil {
			t.Errorf("expected error unmarshaling duration %s", bad)
		}
	}
}

func TestRiskTieredBudget(t *testing.T) {
	var scalarBudget RiskTieredBudget
	if err := yaml.Unmarshal([]byte(`7.5`), &scalarBudget); err != nil {
		t.Fatalf("unmarshal scalar budget failed: %v", err)
	}
	if scalarBudget != (RiskTieredBudget{Low: 7.5, Medium: 7.5, High: 7.5}) {
		t.Fatalf("unexpected scalar budget: %+v", scalarBudget)
	}

	var mapBudget RiskTieredBudget
	if err := yaml.Unmarshal([]byte("{low: 1.5, medium: 4.0, high: 10.0}"), &mapBudget); err != nil {
		t.Fatalf("unmarshal map budget failed: %v", err)
	}
	if mapBudget != (RiskTieredBudget{Low: 1.5, Medium: 4.0, High: 10.0}) {
		t.Fatalf("unexpected map budget: %+v", mapBudget)
	}

	clamped := mapBudget.ClampTo(RiskTieredBudget{Low: 2.0, Medium: 3.0, High: 8.0})
	if clamped != (RiskTieredBudget{Low: 1.5, Medium: 3.0, High: 8.0}) {
		t.Fatalf("unexpected clamped budget: %+v", clamped)
	}

	for _, bad := range []string{`[1, 2]`, `{low: 1.0, unknown: 2.0}`, `"abc"`} {
		var tmp RiskTieredBudget
		if err := yaml.Unmarshal([]byte(bad), &tmp); err == nil {
			t.Errorf("expected error unmarshaling budget %s", bad)
		}
	}
	invalid := []RiskTieredBudget{
		{Low: -1, Medium: 1, High: 1},
		{Low: 1, Medium: math.NaN(), High: 1},
		{Low: 1, Medium: 1, High: math.Inf(1)},
	}
	for i, b := range invalid {
		if err := b.Validate("b"); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, b)
		}
	}
}

func TestParseDaemonConfig_ValidExample(t *testing.T) {
	cfg, err := ParseDaemonConfig([]byte(exampleDaemonYAML))
	if err != nil {
		t.Fatalf("ParseDaemonConfig failed: %v", err)
	}
	if cfg.Version != 1 {
		t.Errorf("version = %d, want 1", cfg.Version)
	}
	if cfg.GitHub.AllowPublicRepos {
		t.Error("expected allow_public_repos to be false")
	}
	if cfg.Budgets.ReservationTTL.Std() != 30*time.Minute {
		t.Errorf("reservation_ttl = %v, want 30m", cfg.Budgets.ReservationTTL.Std())
	}
	if cfg.Retention.RiverJobsTTL.Std() != 720*time.Hour {
		t.Errorf("river_jobs_ttl = %v, want 720h", cfg.Retention.RiverJobsTTL.Std())
	}
	if cfg.Models.PricingUSDPer1M["anthropic/claude-opus-4-6"].CacheWrite != 18.75 {
		t.Errorf("unexpected opus cache_write pricing: %+v", cfg.Models.PricingUSDPer1M["anthropic/claude-opus-4-6"])
	}
	if len(cfg.Concurrency.Lanes) != 8 {
		t.Errorf("expected 8 concurrency lanes, got %d", len(cfg.Concurrency.Lanes))
	}
	if !cfg.Sandbox.RequireDigestPinning {
		t.Error("expected require_digest_pinning true")
	}
}

func TestParseDaemonConfig_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{name: "empty", yaml: "   \n  "},
		{name: "unknown field", yaml: exampleDaemonYAML + "\nunknown_top_key: true\n"},
		{name: "trailing document", yaml: exampleDaemonYAML + "\n---\nversion: 1\n"},
		{name: "trailing invalid yaml", yaml: exampleDaemonYAML + "\n---\n: [invalid\n"},
		{name: "wrong version", yaml: strings.Replace(exampleDaemonYAML, "version: 1", "version: 2", 1)},
		{name: "empty data_dir", yaml: strings.Replace(exampleDaemonYAML, `data_dir: "/var/lib/factoryd"`, `data_dir: " "`, 1)},
		{name: "bad auth_mode", yaml: strings.Replace(exampleDaemonYAML, "auth_mode: app", "auth_mode: oauth", 1)},
		{name: "app_id zero", yaml: strings.Replace(exampleDaemonYAML, "app_id: 123456", "app_id: 0", 1)},
		{name: "invalid writer_subnet", yaml: strings.Replace(exampleDaemonYAML, `writer_subnet: "10.200.28.0/24"`, `writer_subnet: "not-a-cidr"`, 1)},
		{name: "invalid untrusted_subnet", yaml: strings.Replace(exampleDaemonYAML, `untrusted_subnet: "10.200.29.0/24"`, `untrusted_subnet: "999.0.0.1/24"`, 1)},
		{name: "overlapping subnets", yaml: strings.Replace(exampleDaemonYAML, `untrusted_subnet: "10.200.29.0/24"`, `untrusted_subnet: "10.200.28.128/25"`, 1)},
		{name: "negative pricing input", yaml: strings.Replace(exampleDaemonYAML, "input: 15.00", "input: -1.00", 1)},
		{name: "negative pricing output", yaml: strings.Replace(exampleDaemonYAML, "output: 75.00", "output: -1.00", 1)},
		{name: "negative pricing cache_read", yaml: strings.Replace(exampleDaemonYAML, "cache_read: 1.50", "cache_read: -0.10", 1)},
		{name: "negative pricing cache_write", yaml: strings.Replace(exampleDaemonYAML, "cache_write: 18.75", "cache_write: -0.10", 1)},
		{name: "negative global budget", yaml: strings.Replace(exampleDaemonYAML, "global_max_cost_usd_per_day: 50.00", "global_max_cost_usd_per_day: -1", 1)},
		{name: "negative repo budget", yaml: strings.Replace(exampleDaemonYAML, "default_repo_max_cost_usd_per_day: 25.00", "default_repo_max_cost_usd_per_day: -1", 1)},
		{name: "negative task budget", yaml: strings.Replace(exampleDaemonYAML, "low: 2.00", "low: -2.00", 1)},
		{name: "negative ext pr budget", yaml: strings.Replace(exampleDaemonYAML, "default_external_pr_max_cost_usd_per_day: 10.00", "default_external_pr_max_cost_usd_per_day: -1", 1)},
		{name: "negative ext pr reviews", yaml: strings.Replace(exampleDaemonYAML, "default_external_pr_max_reviews_per_hour: 10", "default_external_pr_max_reviews_per_hour: -1", 1)},
		{name: "zero reservation_ttl", yaml: strings.Replace(exampleDaemonYAML, `reservation_ttl: "30m"`, `reservation_ttl: "0s"`, 1)},
		{name: "zero max_active_containers", yaml: strings.Replace(exampleDaemonYAML, "max_active_containers: 2", "max_active_containers: 0", 1)},
		{name: "zero per_repo_max_active", yaml: strings.Replace(exampleDaemonYAML, "per_repo_max_active: 1", "per_repo_max_active: 0", 1)},
		{name: "unknown lane", yaml: strings.Replace(exampleDaemonYAML, "rebase: 1", "rebase: 1\n    bogus: 1", 1)},
		{name: "zero lane cap", yaml: strings.Replace(exampleDaemonYAML, "rebase: 1", "rebase: 0", 1)},
		{name: "negative installation_id", yaml: strings.Replace(exampleDaemonYAML, "    enabled: true\n", "    enabled: true\n    installation_id: -5\n", 1)},
		{name: "bad writer_runtime", yaml: strings.Replace(exampleDaemonYAML, `writer_runtime: "docker"`, `writer_runtime: "vm"`, 1)},
		{name: "bad path_a_runtime", yaml: strings.Replace(exampleDaemonYAML, `path_a_runtime: "runsc"`, `path_a_runtime: "vm"`, 1)},
		{name: "zero river_jobs_ttl", yaml: strings.Replace(exampleDaemonYAML, `river_jobs_ttl: "720h"`, `river_jobs_ttl: "0h"`, 1)},
		{name: "empty enrolled owner", yaml: strings.Replace(exampleDaemonYAML, `owner: "your-org"`, `owner: ""`, 1)},
		{name: "zero active_poll_interval", yaml: strings.Replace(exampleDaemonYAML, `active_poll_interval: "10s"`, `active_poll_interval: "0s"`, 1)},
		{name: "zero idle_poll_interval", yaml: strings.Replace(exampleDaemonYAML, `idle_poll_interval: "45s"`, `idle_poll_interval: "0s"`, 1)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDaemonConfig([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected ParseDaemonConfig error for %s", tc.name)
			}
		})
	}
}

func TestParseRepoConfig_Defaults(t *testing.T) {
	emptyCfg, err := ParseRepoConfig([]byte("  \n\t "))
	if err != nil {
		t.Fatalf("ParseRepoConfig(empty) failed: %v", err)
	}
	if emptyCfg.Branching.Mode != "direct" {
		t.Errorf("branching.mode = %q, want direct", emptyCfg.Branching.Mode)
	}
	if emptyCfg.Execution.Lanes[LaneCritic].Adapter != AdapterLLMDirect {
		t.Errorf("critic adapter = %q, want llm_direct", emptyCfg.Execution.Lanes[LaneCritic].Adapter)
	}
	if emptyCfg.Execution.Lanes[LaneCritic].Model != "critic_alt" {
		t.Errorf("critic model = %q, want critic_alt", emptyCfg.Execution.Lanes[LaneCritic].Model)
	}
	if emptyCfg.Quality.OwningPathsEnforcement != "advisory" {
		t.Errorf("owning_paths_enforcement = %q, want advisory", emptyCfg.Quality.OwningPathsEnforcement)
	}
	if !emptyCfg.Quality.GuardedManifests.Enabled {
		t.Error("expected guarded_manifests.enabled true by default")
	}
	if emptyCfg.Execution.ReviseCommentDebounce.Std() != 2*time.Minute {
		t.Errorf("revise_comment_debounce = %v, want 2m", emptyCfg.Execution.ReviseCommentDebounce.Std())
	}
	if emptyCfg.Quality.MutationTimeout.Std() != 120*time.Second {
		t.Errorf("mutation_timeout = %v, want 120s", emptyCfg.Quality.MutationTimeout.Std())
	}
	if emptyCfg.Intake.Dependabot.DebounceWindow.Std() != 15*time.Minute {
		t.Errorf("dependabot.debounce_window = %v, want 15m", emptyCfg.Intake.Dependabot.DebounceWindow.Std())
	}
}

func TestParseRepoConfig_OverlayAndProtectedPathsMerge(t *testing.T) {
	customYAML := `
version: 1
sandbox:
  image: "` + validImageSHA + `"
execution:
  budgets:
    max_cost_usd_per_task: 4.50
quality:
  owning_paths_enforcement: strict
  protected_paths:
    - "deploy/**"
    - "Makefile"
review:
  max_rounds: 5
`
	cfg, err := ParseRepoConfig([]byte(customYAML))
	if err != nil {
		t.Fatalf("ParseRepoConfig(custom) failed: %v", err)
	}
	if cfg.Quality.OwningPathsEnforcement != "strict" {
		t.Errorf("expected strict owning_paths_enforcement, got %q", cfg.Quality.OwningPathsEnforcement)
	}
	if cfg.Execution.Budgets.MaxCostUSDPerTask != (RiskTieredBudget{Low: 4.50, Medium: 4.50, High: 4.50}) {
		t.Errorf("expected scalar budget 4.50, got %+v", cfg.Execution.Budgets.MaxCostUSDPerTask)
	}
	if cfg.Review.MaxRounds != 5 {
		t.Errorf("max_rounds = %d, want 5", cfg.Review.MaxRounds)
	}
	counts := make(map[string]int, len(cfg.Quality.ProtectedPaths))
	for _, p := range cfg.Quality.ProtectedPaths {
		counts[p]++
	}
	if counts["deploy/**"] != 1 || counts[".github/**"] != 1 || counts["Makefile"] != 1 {
		t.Errorf("unexpected merged protected_paths counts: %v", counts)
	}
}

func TestParseRepoConfig_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{name: "unknown field", yaml: "version: 1\nunknown_field: 1\n"},
		{name: "wrong version", yaml: "version: 2\n"},
		{name: "bad branching mode", yaml: "version: 1\nbranching:\n  mode: feature\n"},
		{name: "bad contract mode", yaml: "version: 1\nissue_contract:\n  mode: freeform\n"},
		{
			name: "lightweight without triage",
			yaml: "version: 1\nissue_contract:\n  mode: lightweight\nexecution:\n  pre_write_triage:\n    enabled: false\n",
		},
		{name: "unpinned sandbox image", yaml: "version: 1\nsandbox:\n  image: \"ghcr.io/your-org/factory-sandbox-go:latest\"\n"},
		{name: "empty repo before sha256", yaml: "version: 1\nsandbox:\n  image: \"@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n"},
		{name: "short sha256 digest", yaml: "version: 1\nsandbox:\n  image: \"ghcr.io/your-org/factory-sandbox-go@sha256:0123456789abcdef\"\n"},
		{name: "uppercase hex sha256", yaml: "version: 1\nsandbox:\n  image: \"ghcr.io/your-org/factory-sandbox-go@sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef\"\n"},
		{name: "bad default adapter", yaml: "version: 1\nexecution:\n  default_adapter: invalid\n"},
		{name: "unknown lane", yaml: "version: 1\nexecution:\n  lanes:\n    mystery:\n      adapter: opencode\n      model: fast\n      timeout: 5m\n"},
		{name: "bad lane adapter", yaml: "version: 1\nexecution:\n  lanes:\n    writer:\n      adapter: bad\n      model: fast\n      timeout: 5m\n"},
		{name: "zero lane timeout", yaml: "version: 1\nexecution:\n  lanes:\n    writer:\n      adapter: opencode\n      model: fast\n      timeout: 0s\n"},
		{name: "bad owning_paths_enforcement", yaml: "version: 1\nquality:\n  owning_paths_enforcement: ignore\n"},
		{name: "zero max_files_changed", yaml: "version: 1\nquality:\n  max_files_changed: 0\n"},
		{name: "zero max_diff_lines", yaml: "version: 1\nquality:\n  max_diff_lines: 0\n"},
		{name: "max_rounds negative", yaml: "version: 1\nreview:\n  max_rounds: -1\n"},
		{name: "max_rounds > 5", yaml: "version: 1\nreview:\n  max_rounds: 6\n"},
		{name: "bad send_back level", yaml: "version: 1\nreview:\n  send_back:\n    level: extreme\n"},
		{name: "bad trust_policy", yaml: "version: 1\nreview:\n  external_prs:\n    trust_policy: anyone\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseRepoConfig([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected ParseRepoConfig error for %s", tc.name)
			}
		})
	}
}

func TestClampRepoConfig_BudgetsAndCriticFallback(t *testing.T) {
	daemon, err := ParseDaemonConfig([]byte(exampleDaemonYAML))
	if err != nil {
		t.Fatalf("ParseDaemonConfig failed: %v", err)
	}

	repo := DefaultRepoConfig()
	repo.Sandbox.Image = validImageSHA
	repo.Execution.Budgets.MaxCostUSDPerTask = RiskTieredBudget{Low: 9.0, Medium: 10.0, High: 99.0}
	repo.Execution.Budgets.MaxCostUSDPerDay = 100.0
	repo.Review.ExternalPRs.MaxCostUSDPerDay = 50.0
	repo.Review.ExternalPRs.MaxReviewsPerHour = 100

	clamped, err := ClampRepoConfig(daemon, "your-org/your-repo", repo)
	if err != nil {
		t.Fatalf("ClampRepoConfig failed: %v", err)
	}
	if clamped.Execution.Budgets.MaxCostUSDPerTask != (RiskTieredBudget{Low: 2.0, Medium: 5.0, High: 12.0}) {
		t.Errorf("unexpected clamped task budget: %+v", clamped.Execution.Budgets.MaxCostUSDPerTask)
	}
	if clamped.Execution.Budgets.MaxCostUSDPerDay != 25.0 ||
		clamped.Review.ExternalPRs.MaxCostUSDPerDay != 10.0 ||
		clamped.Review.ExternalPRs.MaxReviewsPerHour != 10 {
		t.Errorf("unexpected clamped limits: daily=%v extDaily=%v extHr=%d",
			clamped.Execution.Budgets.MaxCostUSDPerDay,
			clamped.Review.ExternalPRs.MaxCostUSDPerDay,
			clamped.Review.ExternalPRs.MaxReviewsPerHour)
	}
	if clamped.Execution.Lanes[LaneCritic].Model != "critic_alt" {
		t.Errorf("expected critic_alt preserved when configured, got %q", clamped.Execution.Lanes[LaneCritic].Model)
	}

	delete(daemon.Models.Aliases, "critic_alt")
	clampedFallback, err := ClampRepoConfig(daemon, "other-org/other-repo", repo)
	if err != nil {
		t.Fatalf("ClampRepoConfig(fallback) failed: %v", err)
	}
	if clampedFallback.Execution.Lanes[LaneCritic].Model != "standard" {
		t.Errorf("expected critic_alt fallback to standard, got %q", clampedFallback.Execution.Lanes[LaneCritic].Model)
	}

	// Enrolled repo with max_cost_usd_per_day: 0 falls back to default_repo_max_cost_usd_per_day (25.0).
	daemon.Budgets.DefaultRepoMaxCostUSDPerDay = 15.0
	daemon.EnrolledRepos[0].MaxCostUSDPerDay = 0
	clampedZero, err := ClampRepoConfig(daemon, "your-org/your-repo", repo)
	if err != nil {
		t.Fatalf("ClampRepoConfig(zero enrolled cap) failed: %v", err)
	}
	if clampedZero.Execution.Budgets.MaxCostUSDPerDay != 15.0 {
		t.Errorf("expected fallback daily cap 15.0, got %v", clampedZero.Execution.Budgets.MaxCostUSDPerDay)
	}
}

func TestBoundaryValidConfigs(t *testing.T) {
	dYAML := strings.Replace(exampleDaemonYAML, "default_external_pr_max_reviews_per_hour: 10", "default_external_pr_max_reviews_per_hour: 0", 1)
	dYAML = strings.Replace(dYAML, "max_active_containers: 2", "max_active_containers: 1", 1)
	if _, err := ParseDaemonConfig([]byte(dYAML)); err != nil {
		t.Fatalf("expected boundary daemon config to be valid: %v", err)
	}

	rYAML := `
version: 1
issue_contract:
  mode: lightweight
execution:
  pre_write_triage:
    enabled: true
quality:
  max_files_changed: 1
  max_diff_lines: 1
review:
  max_rounds: 0
`
	if _, err := ParseRepoConfig([]byte(rYAML)); err != nil {
		t.Fatalf("expected boundary repo config to be valid: %v", err)
	}
}

func TestClampRepoConfig_SecurityGuards(t *testing.T) {
	daemon, err := ParseDaemonConfig([]byte(exampleDaemonYAML))
	if err != nil {
		t.Fatalf("ParseDaemonConfig failed: %v", err)
	}

	repo := DefaultRepoConfig()
	repo.Sandbox.Image = validImageSHA
	daemon.Sandbox.PathARuntime = "docker"
	repo.Review.ExternalPRs.RunTier0Tests = true
	if _, err := ClampRepoConfig(daemon, "your-org/your-repo", repo); err == nil {
		t.Error("expected error when run_tier0_tests=true and path_a_runtime=docker")
	}

	daemon.Sandbox.PathARuntime = "runsc"
	repo.Review.ExternalPRs.RunTier0Tests = false
	repo.Sandbox.Image = "docker.io/untrusted/img@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := ClampRepoConfig(daemon, "your-org/your-repo", repo); err == nil {
		t.Error("expected error for image outside allowed_image_prefixes")
	}

	repo.Sandbox.Image = ""
	if _, err := ClampRepoConfig(daemon, "your-org/your-repo", repo); err == nil {
		t.Error("expected error for empty image when require_digest_pinning is true")
	}
}

func TestParseDaemonConfig_DefaultedLanesAndInstallationID(t *testing.T) {
	t.Parallel()
	lanesBlock := "  lanes:\n    writer: 1\n    reviewer: 2\n    pr_review: 1\n    critic: 2\n    intake: 1\n    revise: 1\n    ci_fix: 1\n    rebase: 1\n"
	wantDefaults := DefaultConcurrencyLanes()
	partial, err := ParseDaemonConfig([]byte(strings.Replace(exampleDaemonYAML, lanesBlock, "  lanes:\n    writer: 3\n    critic: 4\n", 1)))
	if err != nil || partial.Concurrency.Lanes[LaneWriter] != 3 || partial.Concurrency.Lanes[LaneCritic] != 4 || partial.Concurrency.Lanes[LaneRebase] != wantDefaults[LaneRebase] {
		t.Fatalf("partial lanes = %+v err=%v", partial.Concurrency.Lanes, err)
	}
	omitted, err := ParseDaemonConfig([]byte(strings.Replace(exampleDaemonYAML, lanesBlock, "", 1)))
	if err != nil || !reflect.DeepEqual(omitted.Concurrency.Lanes, wantDefaults) {
		t.Fatalf("omitted lanes = %+v (err=%v), want %+v", omitted.Concurrency.Lanes, err, wantDefaults)
	}
	if _, err := ParseDaemonConfig([]byte(strings.Replace(exampleDaemonYAML, lanesBlock, "  lanes:\n    writer: 0\n", 1))); err == nil {
		t.Fatal("expected explicit writer: 0 to fail")
	}
	if err := validateDaemonConcurrency(ConcurrencyConfig{MaxActiveContainers: 2, PerRepoMaxActive: 1, Lanes: map[Lane]int{LaneWriter: 1}}); err == nil {
		t.Fatal("expected direct validateDaemonConcurrency to reject missing canonical lanes")
	}
	for _, want := range []int64{987654, 0} {
		raw := strings.Replace(exampleDaemonYAML, "    enabled: true\n", "    enabled: true\n    installation_id: "+strings.TrimSpace(map[int64]string{987654: "987654", 0: "0"}[want])+"\n", 1)
		if cfg, err := ParseDaemonConfig([]byte(raw)); err != nil || cfg.EnrolledRepos[0].InstallationID != want {
			t.Fatalf("installation_id=%d: %+v err=%v", want, cfg.EnrolledRepos, err)
		}
	}
}

func TestRepoConfigSnapshot_RoundTripAndFailClosed(t *testing.T) {
	t.Parallel()
	orig := DefaultRepoConfig()
	orig.Sandbox.Image = validImageSHA
	orig.Quality.OwningPathsEnforcement, orig.Quality.MaxDiffLines, orig.Quality.MutationTimeout, orig.Review.MaxRounds = "strict", 777, Duration(90*time.Second), 4
	raw, err := MarshalRepoConfigSnapshot(orig)
	if err != nil {
		t.Fatalf("MarshalRepoConfigSnapshot: %v", err)
	}
	orig.Quality.ProtectedPaths[0] = "mutated/**"
	orig.Execution.Lanes[LaneWriter] = LaneExecutionConfig{Adapter: AdapterACP, Model: "fast", Timeout: Duration(time.Minute)}
	decoded, err := UnmarshalRepoConfigSnapshot(raw)
	if err != nil || decoded.Quality.MaxDiffLines != 777 || decoded.Quality.OwningPathsEnforcement != "strict" || decoded.Quality.MutationTimeout.Std() != 90*time.Second || decoded.Review.MaxRounds != 4 {
		t.Fatalf("decoded mismatch: %+v err=%v", decoded, err)
	}
	if decoded.Quality.ProtectedPaths[0] == "mutated/**" || decoded.Execution.Lanes[LaneWriter].Adapter != AdapterOpenCode {
		t.Fatal("snapshot mutated through caller reference")
	}
	badCfg := DefaultRepoConfig()
	badCfg.Version = 2
	if _, err := MarshalRepoConfigSnapshot(badCfg); err == nil {
		t.Fatal("expected invalid config snapshot rejection")
	}
	var env RepoConfigSnapshot
	_ = json.Unmarshal(raw, &env)
	tampered, badVer, badDig := env, env, env
	tampered.Config.Quality.MaxDiffLines, badVer.Version, badDig.Digest = 99999, 2, "abcd"
	tamperedBytes, _ := json.Marshal(tampered)
	badVerBytes, _ := json.Marshal(badVer)
	badDigBytes, _ := json.Marshal(badDig)
	invalidInner := DefaultRepoConfig()
	invalidInner.Quality.MaxDiffLines = 0
	innerJSON, _ := json.Marshal(invalidInner)
	sum := sha256.Sum256(innerJSON)
	signedBadInner, _ := json.Marshal(RepoConfigSnapshot{Version: RepoConfigSnapshotVersion, Digest: hex.EncodeToString(sum[:]), Config: invalidInner})
	for _, bad := range [][]byte{
		[]byte(" "), []byte("{bad"), []byte(`{"version":1,"digest":"` + env.Digest + `","extra":1,"config":{}}`),
		append(append([]byte(nil), raw...), []byte(` {}`)...), badVerBytes, badDigBytes, tamperedBytes, signedBadInner,
	} {
		if _, err := UnmarshalRepoConfigSnapshot(bad); err == nil {
			t.Fatalf("expected UnmarshalRepoConfigSnapshot error for %s", string(bad))
		}
	}
}
