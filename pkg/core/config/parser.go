package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const sha256Marker = "@sha256:"

// ParseDaemonConfig parses and validates factoryd.yaml bytes with KnownFields(true)
// while permitting top-level ^x- extension keys.
func ParseDaemonConfig(data []byte) (DaemonConfig, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return DaemonConfig{}, errors.New("daemon config must not be empty")
	}

	var cfg DaemonConfig
	exts, err := decodeStrictYAMLWithExtensions(data, &cfg)
	if err != nil {
		return DaemonConfig{}, fmt.Errorf("parse daemon config: %w", err)
	}
	cfg.Extensions = exts
	applyDefaultConcurrencyLanes(&cfg.Concurrency)
	if err := validateDaemonConfig(cfg); err != nil {
		return DaemonConfig{}, err
	}
	normalizeDaemonProviders(&cfg.LLMProxy)
	return cfg, nil
}

// ParseRepoConfig parses and validates /factory.yml bytes overlaid on DefaultRepoConfig(),
// enforcing KnownFields(true) while permitting top-level ^x- extension keys.
// Empty or whitespace-only input returns DefaultRepoConfig().
func ParseRepoConfig(data []byte) (RepoConfig, error) {
	cfg := DefaultRepoConfig()
	if len(bytes.TrimSpace(data)) == 0 {
		return cfg, nil
	}

	exts, err := decodeStrictYAMLWithExtensions(data, &cfg)
	if err != nil {
		return RepoConfig{}, fmt.Errorf("parse repo config: %w", err)
	}
	cfg.Extensions = exts
	cfg.Quality.ProtectedPaths = mergeProtectedPaths(DefaultProtectedPaths(), cfg.Quality.ProtectedPaths)

	if err := validateRepoConfig(cfg); err != nil {
		return RepoConfig{}, err
	}
	return cfg, nil
}

// ClampRepoConfig enforces daemon-level hard ceilings, sandbox image rules,
// Path A runtime isolation, and critic_alt model fallback on a RepoConfig.
func ClampRepoConfig(daemon DaemonConfig, repoFullName string, repo RepoConfig) (RepoConfig, error) {
	out := repo
	out.Execution.Budgets.MaxCostUSDPerTask = out.Execution.Budgets.MaxCostUSDPerTask.ClampTo(
		daemon.Budgets.DefaultMaxCostUSDPerTask,
	)

	dailyCeiling := daemon.Budgets.DefaultRepoMaxCostUSDPerDay
	for _, enrolled := range daemon.EnrolledRepos {
		if strings.EqualFold(enrolled.Owner+"/"+enrolled.Name, repoFullName) && enrolled.MaxCostUSDPerDay > 0 {
			dailyCeiling = enrolled.MaxCostUSDPerDay
			break
		}
	}
	if out.Execution.Budgets.MaxCostUSDPerDay > dailyCeiling {
		out.Execution.Budgets.MaxCostUSDPerDay = dailyCeiling
	}
	if out.Review.ExternalPRs.MaxCostUSDPerDay > daemon.Budgets.DefaultExternalPRMaxCostUSDPerDay {
		out.Review.ExternalPRs.MaxCostUSDPerDay = daemon.Budgets.DefaultExternalPRMaxCostUSDPerDay
	}
	if out.Review.ExternalPRs.MaxReviewsPerHour > daemon.Budgets.DefaultExternalPRMaxReviewsPerHr {
		out.Review.ExternalPRs.MaxReviewsPerHour = daemon.Budgets.DefaultExternalPRMaxReviewsPerHr
	}

	if err := validateClampedSandbox(daemon, out.Sandbox.Image); err != nil {
		return RepoConfig{}, err
	}
	if out.Review.ExternalPRs.RunTier0Tests && daemon.Sandbox.PathARuntime == "docker" {
		return RepoConfig{}, errors.New("review.external_prs.run_tier0_tests cannot be enabled when daemon sandbox.path_a_runtime is \"docker\"")
	}

	out.Execution.Lanes = resolveCriticAltFallback(daemon, out.Execution.Lanes)
	return out, nil
}

func decodeStrictYAML(data []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return ensureNoTrailingYAML(dec)
}

func validateDaemonConfig(cfg DaemonConfig) error {
	if cfg.Version != 1 {
		return fmt.Errorf("unsupported daemon config version %d (expected 1)", cfg.Version)
	}
	if isBlank(cfg.DataDir) {
		return errors.New("data_dir must not be empty")
	}
	if err := validateDaemonGitHub(cfg.GitHub); err != nil {
		return err
	}
	if err := validateDaemonLLMProxy(cfg.LLMProxy); err != nil {
		return err
	}
	if err := validateDaemonPricing(cfg.Models.PricingUSDPer1M); err != nil {
		return err
	}
	if err := validateDaemonBudgets(cfg.Budgets); err != nil {
		return err
	}
	if err := validateDaemonConcurrency(cfg.Concurrency); err != nil {
		return err
	}
	if err := validateDaemonSandbox(cfg.Sandbox); err != nil {
		return err
	}
	if err := validateDaemonRetention(cfg.Retention); err != nil {
		return err
	}
	return validateEnrolledRepos(cfg.EnrolledRepos)
}

func validateDaemonGitHub(gh GitHubConfig) error {
	if gh.AuthMode != "app" && gh.AuthMode != "pat" {
		return fmt.Errorf("github.auth_mode must be \"app\" or \"pat\", got %q", gh.AuthMode)
	}
	if gh.AuthMode == "app" && gh.AppID <= 0 {
		return errors.New("github.app_id must be positive when auth_mode is \"app\"")
	}
	return nil
}

func validateDaemonLLMProxy(proxy LLMProxyConfig) error {
	mode := proxy.EffectiveTransportMode()
	if !mode.IsValid() {
		return fmt.Errorf("llm_proxy.transport_mode invalid: %q", proxy.TransportMode)
	}
	if !isBlank(proxy.HostGatewayHost) {
		if err := ValidateHostGatewayHost(proxy.HostGatewayHost); err != nil {
			return fmt.Errorf("llm_proxy.host_gateway_host: %w", err)
		}
	}
	writerPrefix, err := netip.ParsePrefix(proxy.WriterSubnet)
	if err != nil {
		return fmt.Errorf("llm_proxy.writer_subnet invalid CIDR: %w", err)
	}
	untrustedPrefix, err := netip.ParsePrefix(proxy.UntrustedSubnet)
	if err != nil {
		return fmt.Errorf("llm_proxy.untrusted_subnet invalid CIDR: %w", err)
	}
	if writerPrefix.Overlaps(untrustedPrefix) {
		return fmt.Errorf("llm_proxy.writer_subnet (%s) and untrusted_subnet (%s) must not overlap", proxy.WriterSubnet, proxy.UntrustedSubnet)
	}
	for _, ep := range proxy.AllowedEndpoints {
		if !IsValidEndpointPattern(ep) {
			return fmt.Errorf("llm_proxy.allowed_endpoints contains invalid endpoint %q", ep)
		}
	}
	for name, pcfg := range proxy.Providers {
		if err := ValidateProviderConfig(name, pcfg); err != nil {
			return err
		}
	}
	return nil
}

func validateDaemonPricing(pricing map[string]ModelPricing) error {
	for model, buckets := range pricing {
		if isBlank(model) {
			return errors.New("models.pricing_usd_per_1m contains empty model key")
		}
		if err := validateNonNegFloat("pricing."+model+".input", buckets.Input); err != nil {
			return err
		}
		if err := validateNonNegFloat("pricing."+model+".output", buckets.Output); err != nil {
			return err
		}
		if err := validateNonNegFloat("pricing."+model+".cache_read", buckets.CacheRead); err != nil {
			return err
		}
		if err := validateNonNegFloat("pricing."+model+".cache_write", buckets.CacheWrite); err != nil {
			return err
		}
	}
	return nil
}

func validateDaemonBudgets(b DaemonBudgetsConfig) error {
	if err := validateNonNegFloat("budgets.global_max_cost_usd_per_day", b.GlobalMaxCostUSDPerDay); err != nil {
		return err
	}
	if err := validateNonNegFloat("budgets.default_repo_max_cost_usd_per_day", b.DefaultRepoMaxCostUSDPerDay); err != nil {
		return err
	}
	if err := b.DefaultMaxCostUSDPerTask.Validate("budgets.default_max_cost_usd_per_task"); err != nil {
		return err
	}
	if err := validateNonNegFloat("budgets.default_external_pr_max_cost_usd_per_day", b.DefaultExternalPRMaxCostUSDPerDay); err != nil {
		return err
	}
	if b.DefaultExternalPRMaxReviewsPerHr < 0 {
		return errors.New("budgets.default_external_pr_max_reviews_per_hour must be >= 0")
	}
	if b.ReservationTTL.Std() <= 0 {
		return errors.New("budgets.reservation_ttl must be > 0")
	}
	return nil
}

func validateDaemonConcurrency(c ConcurrencyConfig) error {
	if c.MaxActiveContainers < 1 {
		return errors.New("concurrency.max_active_containers must be >= 1")
	}
	if c.PerRepoMaxActive < 1 {
		return errors.New("concurrency.per_repo_max_active must be >= 1")
	}
	for lane, capVal := range c.Lanes {
		if !IsValidLane(lane) {
			return fmt.Errorf("concurrency.lanes contains unknown lane %q", lane)
		}
		if capVal < 1 {
			return fmt.Errorf("concurrency.lanes[%q] must be >= 1", lane)
		}
	}
	for _, lane := range AllLanes() {
		if _, ok := c.Lanes[lane]; !ok {
			return fmt.Errorf("concurrency.lanes missing canonical lane %q", lane)
		}
	}
	return nil
}

func validateDaemonSandbox(s DaemonSandboxConfig) error {
	if !isValidRuntime(s.WriterRuntime) {
		return fmt.Errorf("sandbox.writer_runtime must be docker, rootless, or runsc, got %q", s.WriterRuntime)
	}
	if !isValidRuntime(s.PathARuntime) {
		return fmt.Errorf("sandbox.path_a_runtime must be docker, rootless, or runsc, got %q", s.PathARuntime)
	}
	return nil
}

func validateDaemonRetention(r RetentionConfig) error {
	checks := []struct {
		name string
		val  Duration
	}{
		{"retention.artifacts_ttl", r.ArtifactsTTL},
		{"retention.clones_ttl", r.ClonesTTL},
		{"retention.sessions_ttl", r.SessionsTTL},
		{"retention.river_jobs_ttl", r.RiverJobsTTL},
		{"retention.unused_cache_volumes_ttl", r.UnusedCacheVolumesTTL},
	}
	for _, item := range checks {
		if item.val.Std() <= 0 {
			return fmt.Errorf("%s must be > 0", item.name)
		}
	}
	return nil
}

func validateEnrolledRepos(repos []EnrolledRepoConfig) error {
	for i, r := range repos {
		if isBlank(r.Owner) || isBlank(r.Name) {
			return fmt.Errorf("enrolled_repos[%d] owner and name must not be empty", i)
		}
		if r.InstallationID < 0 {
			return fmt.Errorf("enrolled_repos[%d].installation_id must be >= 0", i)
		}
		if err := validateNonNegFloat(fmt.Sprintf("enrolled_repos[%d].max_cost_usd_per_day", i), r.MaxCostUSDPerDay); err != nil {
			return err
		}
		if r.ActivePollInterval.Std() <= 0 {
			return fmt.Errorf("enrolled_repos[%d].active_poll_interval must be > 0", i)
		}
		if r.IdlePollInterval.Std() <= 0 {
			return fmt.Errorf("enrolled_repos[%d].idle_poll_interval must be > 0", i)
		}
	}
	return nil
}

func validateRepoConfig(cfg RepoConfig) error {
	if cfg.Version != 1 {
		return fmt.Errorf("unsupported repo config version %d (expected 1)", cfg.Version)
	}
	if cfg.Branching.Mode != "direct" && cfg.Branching.Mode != "stacked" {
		return fmt.Errorf("branching.mode must be \"direct\" or \"stacked\", got %q", cfg.Branching.Mode)
	}
	if err := validateRepoContractAndExecution(cfg); err != nil {
		return err
	}
	if err := validateRepoQuality(cfg.Quality); err != nil {
		return err
	}
	return validateRepoReview(cfg.Review)
}

func validateRepoContractAndExecution(cfg RepoConfig) error {
	switch cfg.IssueContract.Mode {
	case "form", "strict", "lightweight":
	default:
		return fmt.Errorf("issue_contract.mode must be form, strict, or lightweight, got %q", cfg.IssueContract.Mode)
	}
	if cfg.IssueContract.Mode == "lightweight" && !cfg.Execution.PreWriteTriage.Enabled {
		return errors.New("issue_contract.mode \"lightweight\" requires execution.pre_write_triage.enabled to be true")
	}
	if !isBlank(cfg.Sandbox.Image) && !hasValidSHA256Ref(cfg.Sandbox.Image) {
		return fmt.Errorf("sandbox.image %q must be @sha256:<64-hex> digest-pinned", cfg.Sandbox.Image)
	}
	if !IsValidAdapterType(cfg.Execution.DefaultAdapter) {
		return fmt.Errorf("execution.default_adapter invalid: %q", cfg.Execution.DefaultAdapter)
	}
	if err := validateRepoLanes(cfg.Execution.Lanes); err != nil {
		return err
	}
	if err := cfg.Execution.Budgets.MaxCostUSDPerTask.Validate("execution.budgets.max_cost_usd_per_task"); err != nil {
		return err
	}
	return validateNonNegFloat("execution.budgets.max_cost_usd_per_day", cfg.Execution.Budgets.MaxCostUSDPerDay)
}

func validateRepoLanes(lanes map[Lane]LaneExecutionConfig) error {
	for lane, lc := range lanes {
		if !IsValidLane(lane) {
			return fmt.Errorf("execution.lanes contains unknown lane %q", lane)
		}
		if !IsValidAdapterType(lc.Adapter) {
			return fmt.Errorf("execution.lanes[%q].adapter invalid: %q", lane, lc.Adapter)
		}
		if lc.Timeout.Std() <= 0 {
			return fmt.Errorf("execution.lanes[%q].timeout must be > 0", lane)
		}
	}
	return nil
}

func validateRepoQuality(q QualityConfig) error {
	if q.OwningPathsEnforcement != "advisory" && q.OwningPathsEnforcement != "strict" {
		return fmt.Errorf("quality.owning_paths_enforcement must be \"advisory\" or \"strict\", got %q", q.OwningPathsEnforcement)
	}
	if q.MaxFilesChanged < 1 {
		return errors.New("quality.max_files_changed must be >= 1")
	}
	if q.MaxDiffLines < 1 {
		return errors.New("quality.max_diff_lines must be >= 1")
	}
	return nil
}

func validateRepoReview(r ReviewConfig) error {
	if r.MaxRounds < 0 || r.MaxRounds > 5 {
		return fmt.Errorf("review.max_rounds must be in [0..5], got %d", r.MaxRounds)
	}
	switch r.SendBack.Level {
	case "low", "medium", "high", "critical":
	default:
		return fmt.Errorf("review.send_back.level invalid: %q", r.SendBack.Level)
	}
	switch r.ExternalPRs.TrustPolicy {
	case "collaborators_only", "label_opt_in", "all_public":
	default:
		return fmt.Errorf("review.external_prs.trust_policy invalid: %q", r.ExternalPRs.TrustPolicy)
	}
	return nil
}

func validateClampedSandbox(daemon DaemonConfig, image string) error {
	if daemon.Sandbox.RequireDigestPinning {
		if isBlank(image) || !hasValidSHA256Ref(image) {
			return fmt.Errorf("sandbox.image %q must be @sha256:<64-hex> digest-pinned", image)
		}
	}
	if isBlank(image) || len(daemon.Sandbox.AllowedImagePrefixes) == 0 {
		return nil
	}
	for _, prefix := range daemon.Sandbox.AllowedImagePrefixes {
		if strings.HasPrefix(image, prefix) {
			return nil
		}
	}
	return fmt.Errorf("sandbox.image %q does not match any daemon allowed_image_prefixes", image)
}

func resolveCriticAltFallback(daemon DaemonConfig, lanes map[Lane]LaneExecutionConfig) map[Lane]LaneExecutionConfig {
	cloned := make(map[Lane]LaneExecutionConfig, len(lanes))
	criticAlt, hasCriticAlt := daemon.Models.Aliases["critic_alt"]
	missingAlt := !hasCriticAlt || isBlank(criticAlt)

	for lane, lc := range lanes {
		if missingAlt && lc.Model == "critic_alt" {
			lc.Model = "standard"
		}
		cloned[lane] = lc
	}
	return cloned
}

func mergeProtectedPaths(builtins, custom []string) []string {
	merged := make([]string, 0, len(builtins)+len(custom))
	for _, p := range builtins {
		if !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	for _, p := range custom {
		if !isBlank(p) && !slices.Contains(merged, p) {
			merged = append(merged, p)
		}
	}
	return merged
}

func hasValidSHA256Ref(image string) bool {
	idx := strings.LastIndex(image, sha256Marker)
	if idx <= 0 {
		return false
	}
	hexPart := image[idx+len(sha256Marker):]
	if len(hexPart) != 64 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}

func isValidRuntime(rt string) bool {
	return rt == "docker" || rt == "rootless" || rt == "runsc"
}

func validateNonNegFloat(field string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return fmt.Errorf("%s must be a finite number >= 0, got %v", field, v)
	}
	return nil
}

func isBlank(s string) bool {
	return strings.TrimSpace(s) == ""
}
