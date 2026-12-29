// Package config defines pure Tier-0 configuration schemas, defaults, parsers,
// validation, and daemon-ceiling clamping for factoryd.yaml and /factory.yml.
package config

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Lane identifies one of the 8 canonical workflow execution lanes.
type Lane string

const (
	LaneWriter   Lane = "writer"
	LaneReviewer Lane = "reviewer"
	LanePRReview Lane = "pr_review"
	LaneCritic   Lane = "critic"
	LaneIntake   Lane = "intake"
	LaneRevise   Lane = "revise"
	LaneCIFix    Lane = "ci_fix"
	LaneRebase   Lane = "rebase"
)

// AllLanes returns the canonical 8-lane registry in deterministic order.
func AllLanes() []Lane {
	return []Lane{
		LaneWriter,
		LaneReviewer,
		LanePRReview,
		LaneCritic,
		LaneIntake,
		LaneRevise,
		LaneCIFix,
		LaneRebase,
	}
}

// IsValidLane reports whether lane is one of the 8 canonical lanes.
func IsValidLane(lane Lane) bool {
	switch lane {
	case LaneWriter, LaneReviewer, LanePRReview, LaneCritic,
		LaneIntake, LaneRevise, LaneCIFix, LaneRebase:
		return true
	default:
		return false
	}
}

// AdapterType identifies how a lane executes an agent or LLM call.
type AdapterType string

const (
	AdapterOpenCode    AdapterType = "opencode"
	AdapterACP         AdapterType = "acp"
	AdapterClaudeCode  AdapterType = "claude_code"
	AdapterCodex       AdapterType = "codex"
	AdapterAntigravity AdapterType = "antigravity"
	AdapterLLMDirect   AdapterType = "llm_direct"
)

// IsValidAdapterType reports whether adapter is a supported AdapterType.
func IsValidAdapterType(adapter AdapterType) bool {
	switch adapter {
	case AdapterOpenCode, AdapterACP, AdapterClaudeCode, AdapterCodex, AdapterAntigravity, AdapterLLMDirect:
		return true
	default:
		return false
	}
}

// Duration wraps time.Duration for strict Go duration-string YAML decoding.
type Duration time.Duration

// Std returns the underlying time.Duration value.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// UnmarshalYAML parses a Go duration string (e.g. "30m", "720h") from YAML.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar string")
	}
	var raw string
	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("decode duration: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return errors.New("duration must not be empty")
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML serializes Duration as a Go duration string.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// RiskTieredBudget represents a USD task budget that accepts either a scalar
// float or a {low, medium, high} mapping in YAML.
type RiskTieredBudget struct {
	Low    float64 `yaml:"low"`
	Medium float64 `yaml:"medium"`
	High   float64 `yaml:"high"`
}

// UnmarshalYAML decodes either a scalar float64 or a {low, medium, high} mapping.
func (r *RiskTieredBudget) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var v float64
		if err := value.Decode(&v); err != nil {
			return fmt.Errorf("decode scalar budget: %w", err)
		}
		*r = RiskTieredBudget{Low: v, Medium: v, High: v}
		return nil
	case yaml.MappingNode:
		type rawBudget RiskTieredBudget
		var out rawBudget
		dec, err := newNodeDecoder(value)
		if err != nil {
			return err
		}
		if err := dec.Decode(&out); err != nil {
			return fmt.Errorf("decode tiered budget: %w", err)
		}
		*r = RiskTieredBudget(out)
		return nil
	case yaml.DocumentNode, yaml.SequenceNode, yaml.AliasNode:
		return fmt.Errorf("budget must be a scalar number or {low, medium, high} mapping")
	default:
		return fmt.Errorf("budget must be a scalar number or {low, medium, high} mapping")
	}
}

func newNodeDecoder(node *yaml.Node) (*yaml.Decoder, error) {
	b, err := yaml.Marshal(node)
	if err != nil {
		return nil, fmt.Errorf("re-encode yaml node: %w", err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	return dec, nil
}

// Validate checks that all risk-tier budgets are finite and non-negative.
func (r RiskTieredBudget) Validate(field string) error {
	if err := validateNonNegFloat(field+".low", r.Low); err != nil {
		return err
	}
	if err := validateNonNegFloat(field+".medium", r.Medium); err != nil {
		return err
	}
	return validateNonNegFloat(field+".high", r.High)
}

// ClampTo returns a copy of r with each tier capped at ceiling's corresponding tier.
func (r RiskTieredBudget) ClampTo(ceiling RiskTieredBudget) RiskTieredBudget {
	return RiskTieredBudget{
		Low:    math.Min(r.Low, ceiling.Low),
		Medium: math.Min(r.Medium, ceiling.Medium),
		High:   math.Min(r.High, ceiling.High),
	}
}

// ProviderProtocol identifies the upstream wire protocol spoken by a named LLM provider.
type ProviderProtocol string

const (
	ProviderProtocolAnthropic       ProviderProtocol = "anthropic"
	ProviderProtocolOpenAIChat      ProviderProtocol = "openai_chat"
	ProviderProtocolOpenAIResponses ProviderProtocol = "openai_responses"
	ProviderProtocolGoogle          ProviderProtocol = "google"
)

// IsValid reports whether p is one of the 4 supported wire protocols.
func (p ProviderProtocol) IsValid() bool {
	return p == ProviderProtocolAnthropic || p == ProviderProtocolOpenAIChat ||
		p == ProviderProtocolOpenAIResponses || p == ProviderProtocolGoogle
}

// InferProviderProtocol maps built-in provider names to default wire protocols.
func InferProviderProtocol(providerName string) (ProviderProtocol, bool) {
	p, ok := map[string]ProviderProtocol{
		"anthropic":  ProviderProtocolAnthropic,
		"openai":     ProviderProtocolOpenAIResponses,
		"google":     ProviderProtocolGoogle,
		"openrouter": ProviderProtocolOpenAIChat,
	}[strings.ToLower(strings.TrimSpace(providerName))]
	return p, ok
}

// ProviderAuthMode selects how host llmproxy authenticates to an upstream LLM provider.
type ProviderAuthMode string

const (
	ProviderAuthModeAPIKey        ProviderAuthMode = "api_key"
	ProviderAuthModeNone          ProviderAuthMode = "none"
	ProviderAuthModeOAuthRotating ProviderAuthMode = "oauth_rotating"
)

// IsValid reports whether m is a supported provider authentication mode.
func (m ProviderAuthMode) IsValid() bool {
	return m == ProviderAuthModeAPIKey || m == ProviderAuthModeNone || m == ProviderAuthModeOAuthRotating
}

// DaemonConfig represents the host daemon configuration in factoryd.yaml.
type DaemonConfig struct {
	Version       int                  `yaml:"version"`
	DataDir       string               `yaml:"data_dir"`
	Postgres      PostgresConfig       `yaml:"postgres"`
	GitHub        GitHubConfig         `yaml:"github"`
	Ops           OpsConfig            `yaml:"ops"`
	Evidence      EvidenceConfig       `yaml:"evidence"`
	LLMProxy      LLMProxyConfig       `yaml:"llm_proxy"`
	RegistryProxy RegistryProxyConfig  `yaml:"registry_proxy"`
	Models        ModelsConfig         `yaml:"models"`
	Budgets       DaemonBudgetsConfig  `yaml:"budgets"`
	Concurrency   ConcurrencyConfig    `yaml:"concurrency"`
	Sandbox       DaemonSandboxConfig  `yaml:"sandbox"`
	Retention     RetentionConfig      `yaml:"retention"`
	Notifications NotificationsConfig  `yaml:"notifications"`
	EnrolledRepos []EnrolledRepoConfig `yaml:"enrolled_repos"`
	Extensions    map[string]any       `yaml:"-" json:"-"`
}

// EvidenceConfig configures host Ed25519 signing for DSSE + in-toto Statement v1 receipts (ADR-0009).
type EvidenceConfig struct {
	SigningKeyPath string `yaml:"signing_key_path"`
}

// PostgresConfig holds environment variable names for the 4 Postgres roles.
type PostgresConfig struct {
	MigratorURLEnv string `yaml:"migrator_url_env"`
	FactoryURLEnv  string `yaml:"factory_url_env"`
	ReviewURLEnv   string `yaml:"review_url_env"`
	OpsURLEnv      string `yaml:"ops_url_env"`
}

// GitHubConfig configures GitHub App/PAT authentication and public-repo gating.
type GitHubConfig struct {
	AuthMode         string              `yaml:"auth_mode"`
	AppID            int64               `yaml:"app_id"`
	PrivateKeyPath   string              `yaml:"private_key_path"`
	AllowPublicRepos bool                `yaml:"allow_public_repos"`
	CommitSigning    CommitSigningConfig `yaml:"commit_signing"`
	Webhook          WebhookConfig       `yaml:"webhook"`
}

// CommitSigningConfig configures optional host SSH/GPG bot commit signing.
type CommitSigningConfig struct {
	Enabled bool   `yaml:"enabled"`
	Format  string `yaml:"format"`
	KeyPath string `yaml:"key_path"`
}

// WebhookConfig configures the optional GitHub webhook listener.
type WebhookConfig struct {
	Enabled    bool   `yaml:"enabled"`
	ListenAddr string `yaml:"listen_addr"`
	SecretEnv  string `yaml:"secret_env"`
}

// OpsConfig configures the loopback Ops API and UI server.
type OpsConfig struct {
	ListenAddr     string `yaml:"listen_addr"`
	BearerTokenEnv string `yaml:"bearer_token_env"`
}

// LLMProxyTransportMode selects how sandbox containers reach internal/llmproxy.
type LLMProxyTransportMode string

const (
	// LLMProxyTransportNativeBridge binds proxies directly on Linux --internal bridge gateways.
	LLMProxyTransportNativeBridge LLMProxyTransportMode = "native_bridge"
	// LLMProxyTransportContainerizedHostGateway routes sandboxes via host.docker.internal or a configured container-network host.
	LLMProxyTransportContainerizedHostGateway LLMProxyTransportMode = "containerized_host_gateway"
)

// IsValid reports whether m is a supported LLMProxyTransportMode.
func (m LLMProxyTransportMode) IsValid() bool {
	return m == LLMProxyTransportNativeBridge || m == LLMProxyTransportContainerizedHostGateway
}

// LLMProxyConfig configures the dual isolated --internal LLM proxy bridges.
type LLMProxyConfig struct {
	TransportMode          LLMProxyTransportMode     `yaml:"transport_mode,omitempty"`
	HostGatewayHost        string                    `yaml:"host_gateway_host,omitempty"`
	WriterSubnet           string                    `yaml:"writer_subnet"`
	WriterListenAddr       string                    `yaml:"writer_listen_addr"`
	WriterDockerNetwork    string                    `yaml:"writer_docker_network"`
	UntrustedSubnet        string                    `yaml:"untrusted_subnet"`
	UntrustedListenAddr    string                    `yaml:"untrusted_listen_addr"`
	UntrustedDockerNetwork string                    `yaml:"untrusted_docker_network"`
	AllowedEndpoints       []string                  `yaml:"allowed_endpoints"`
	Providers              map[string]ProviderConfig `yaml:"providers"`
}

// EffectiveTransportMode returns the normalized transport_mode, defaulting to native_bridge.
func (c LLMProxyConfig) EffectiveTransportMode() LLMProxyTransportMode {
	if mode := LLMProxyTransportMode(strings.ToLower(strings.TrimSpace(string(c.TransportMode)))); mode != "" {
		return mode
	}
	return LLMProxyTransportNativeBridge
}

// EffectiveHostGatewayHost returns the trimmed host_gateway_host or "host.docker.internal".
func (c LLMProxyConfig) EffectiveHostGatewayHost() string {
	if host := strings.TrimSpace(c.HostGatewayHost); host != "" {
		return host
	}
	return "host.docker.internal"
}

// ProviderConfig defines an arbitrary named upstream LLM provider's wire
// protocol, base URL, authentication mode, and host credential env var.
type ProviderConfig struct {
	Protocol  ProviderProtocol `yaml:"protocol"`
	BaseURL   string           `yaml:"base_url"`
	AuthMode  ProviderAuthMode `yaml:"auth_mode"`
	APIKeyEnv string           `yaml:"api_key_env"`
}

// EffectiveProtocol returns the explicit wire protocol or infers it for built-in provider names.
func (p ProviderConfig) EffectiveProtocol(providerName string) (ProviderProtocol, bool) {
	if proto := ProviderProtocol(strings.ToLower(strings.TrimSpace(string(p.Protocol)))); proto != "" {
		return proto, proto.IsValid()
	}
	return InferProviderProtocol(providerName)
}

// EffectiveAuthMode returns the explicit auth_mode or defaults to api_key.
func (p ProviderConfig) EffectiveAuthMode() ProviderAuthMode {
	if mode := ProviderAuthMode(strings.ToLower(strings.TrimSpace(string(p.AuthMode)))); mode != "" {
		return mode
	}
	return ProviderAuthModeAPIKey
}

// RegistryProxyConfig configures the Slice 4+ GET-only package registry proxy.
type RegistryProxyConfig struct {
	WriterListenAddr     string   `yaml:"writer_listen_addr"`
	WriterDefaultEnabled bool     `yaml:"writer_default_enabled"`
	RequirePerRunToken   bool     `yaml:"require_per_run_token"`
	MaxUnknown404PerRun  int      `yaml:"max_unknown_404_per_run"`
	AllowedUpstreams     []string `yaml:"allowed_upstreams"`
}

// ModelsConfig configures model aliases and 4-bucket token pricing.
type ModelsConfig struct {
	Aliases         map[string]string       `yaml:"aliases"`
	PricingFile     string                  `yaml:"pricing_file"`
	PricingUSDPer1M map[string]ModelPricing `yaml:"pricing_usd_per_1m"`
}

// ModelPricing defines 4-bucket USD pricing per 1 million tokens.
type ModelPricing struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

// DaemonBudgetsConfig defines global and default hard budget ceilings.
type DaemonBudgetsConfig struct {
	GlobalMaxCostUSDPerDay            float64          `yaml:"global_max_cost_usd_per_day"`
	DefaultRepoMaxCostUSDPerDay       float64          `yaml:"default_repo_max_cost_usd_per_day"`
	DefaultMaxCostUSDPerTask          RiskTieredBudget `yaml:"default_max_cost_usd_per_task"`
	DefaultExternalPRMaxCostUSDPerDay float64          `yaml:"default_external_pr_max_cost_usd_per_day"`
	DefaultExternalPRMaxReviewsPerHr  int              `yaml:"default_external_pr_max_reviews_per_hour"`
	ReservationTTL                    Duration         `yaml:"reservation_ttl"`
}

// ConcurrencyConfig defines global, per-repo, and per-lane concurrency caps.
type ConcurrencyConfig struct {
	MaxActiveContainers int          `yaml:"max_active_containers"`
	PerRepoMaxActive    int          `yaml:"per_repo_max_active"`
	Lanes               map[Lane]int `yaml:"lanes"`
}

// DaemonSandboxConfig defines container runtimes and image pinning policy.
type DaemonSandboxConfig struct {
	WriterRuntime        string   `yaml:"writer_runtime"`
	PathARuntime         string   `yaml:"path_a_runtime"`
	AllowedImagePrefixes []string `yaml:"allowed_image_prefixes"`
	RequireDigestPinning bool     `yaml:"require_digest_pinning"`
}

// RetentionConfig defines TTLs for artifacts, clones, sessions, River jobs, and caches.
type RetentionConfig struct {
	ArtifactsTTL          Duration `yaml:"artifacts_ttl"`
	ClonesTTL             Duration `yaml:"clones_ttl"`
	SessionsTTL           Duration `yaml:"sessions_ttl"`
	RiverJobsTTL          Duration `yaml:"river_jobs_ttl"`
	UnusedCacheVolumesTTL Duration `yaml:"unused_cache_volumes_ttl"`
}

// NotificationsConfig configures optional webhook targets.
type NotificationsConfig struct {
	Webhooks []string `yaml:"webhooks"`
}

// EnrolledRepoConfig defines an enrolled repository and its polling/budget settings.
type EnrolledRepoConfig struct {
	Owner              string   `yaml:"owner"`
	Name               string   `yaml:"name"`
	Enabled            bool     `yaml:"enabled"`
	InstallationID     int64    `yaml:"installation_id,omitempty"`
	MaxCostUSDPerDay   float64  `yaml:"max_cost_usd_per_day"`
	ActivePollInterval Duration `yaml:"active_poll_interval"`
	IdlePollInterval   Duration `yaml:"idle_poll_interval"`
}

// RepoConfig represents the per-repository /factory.yml configuration.
type RepoConfig struct {
	Version       int                 `yaml:"version"`
	Branching     BranchingConfig     `yaml:"branching"`
	IssueContract IssueContractConfig `yaml:"issue_contract"`
	Sandbox       RepoSandboxConfig   `yaml:"sandbox"`
	Execution     ExecutionConfig     `yaml:"execution"`
	Quality       QualityConfig       `yaml:"quality"`
	Review        ReviewConfig        `yaml:"review"`
	Intake        IntakeConfig        `yaml:"intake"`
	CoAuthor      CoAuthorConfig      `yaml:"co_author"`
	Skills        SkillsConfig        `yaml:"skills"`
	Extensions    map[string]any      `yaml:"-" json:"-"`
}

// BranchingConfig configures direct vs. stacked branching behavior.
type BranchingConfig struct {
	Mode            string `yaml:"mode"`
	AutoRebaseClean bool   `yaml:"auto_rebase_clean"`
}

// IssueContractConfig configures Task issue parsing and change labels.
type IssueContractConfig struct {
	Mode                string   `yaml:"mode"`
	RequiredSections    []string `yaml:"required_sections"`
	AllowedChangeLabels []string `yaml:"allowed_change_labels"`
}

// RepoSandboxConfig configures the per-repo container image and limits.
type RepoSandboxConfig struct {
	Image              string   `yaml:"image"`
	NetworkMode        string   `yaml:"network_mode"`
	CPULimit           string   `yaml:"cpu_limit"`
	MemoryLimit        string   `yaml:"memory_limit"`
	SetupCommands      []string `yaml:"setup_commands"`
	AllowNewDeps       bool     `yaml:"allow_new_deps"`
	AllowedDepPrefixes []string `yaml:"allowed_dep_prefixes"`
}

// ExecutionConfig configures adapters, routing, 8-lane settings, and budgets.
type ExecutionConfig struct {
	DefaultAdapter                  AdapterType                  `yaml:"default_adapter"`
	DefaultModel                    string                       `yaml:"default_model"`
	DryRun                          bool                         `yaml:"dry_run"`
	PreWriteTriage                  PreWriteTriageConfig         `yaml:"pre_write_triage"`
	ModelRouting                    ModelRoutingConfig           `yaml:"model_routing"`
	Lanes                           map[Lane]LaneExecutionConfig `yaml:"lanes"`
	MaxCIFixRetries                 int                          `yaml:"max_ci_fix_retries"`
	MaxRebaseRetries                int                          `yaml:"max_rebase_retries"`
	MaxReviseRounds                 int                          `yaml:"max_revise_rounds"`
	ReviseTriggerOnChangesRequested bool                         `yaml:"revise_trigger_on_changes_requested"`
	ReviseCommentDebounce           Duration                     `yaml:"revise_comment_debounce"`
	TrajectoryWatchdog              TrajectoryWatchdogConfig     `yaml:"trajectory_watchdog"`
	Budgets                         RepoBudgetsConfig            `yaml:"budgets"`
}

// PreWriteTriageConfig configures the $0.05 pre-write ambiguity triage gate.
type PreWriteTriageConfig struct {
	Enabled   bool   `yaml:"enabled"`
	RiskFloor string `yaml:"risk_floor"`
	Model     string `yaml:"model"`
}

// ModelRoutingConfig configures deterministic complexity-to-model-alias routing.
type ModelRoutingConfig struct {
	Enabled          bool   `yaml:"enabled"`
	TrivialDocsDeps  string `yaml:"trivial_docs_deps"`
	Standard         string `yaml:"standard"`
	HighRiskSecurity string `yaml:"high_risk_security"`
}

// LaneExecutionConfig defines adapter, model alias, and timeout for a single lane.
type LaneExecutionConfig struct {
	Adapter AdapterType `yaml:"adapter"`
	Model   string      `yaml:"model"`
	Timeout Duration    `yaml:"timeout"`
}

// TrajectoryWatchdogConfig configures host-side $0 loop/stall detection.
type TrajectoryWatchdogConfig struct {
	Enabled                   bool    `yaml:"enabled"`
	MaxIdenticalCheckFailures int     `yaml:"max_identical_check_failures"`
	MaxZeroEditTokenRatio     float64 `yaml:"max_zero_edit_token_ratio"`
	EscalateModelOnce         bool    `yaml:"escalate_model_once"`
}

// RepoBudgetsConfig defines per-repo budget caps (clamped by daemon ceilings).
type RepoBudgetsConfig struct {
	MaxCostUSDPerTask RiskTieredBudget `yaml:"max_cost_usd_per_task"`
	MaxCostUSDPerDay  float64          `yaml:"max_cost_usd_per_day"`
	MaxTokensPerRun   int64            `yaml:"max_tokens_per_run"`
}

// QualityConfig configures Tier-0/Tier-0.5 verification, protected paths, and guards.
type QualityConfig struct {
	AutoDetect             bool                   `yaml:"auto_detect"`
	LanguagePack           string                 `yaml:"language_pack"`
	OwningPathsEnforcement string                 `yaml:"owning_paths_enforcement"`
	AutoFixers             AutoFixersConfig       `yaml:"auto_fixers"`
	MaxTier0Retries        int                    `yaml:"max_tier0_retries"`
	MaxFilesChanged        int                    `yaml:"max_files_changed"`
	MaxDiffLines           int                    `yaml:"max_diff_lines"`
	DisallowBinaryFiles    bool                   `yaml:"disallow_binary_files"`
	ProtectedPaths         []string               `yaml:"protected_paths"`
	GuardedManifests       GuardedManifestsConfig `yaml:"guarded_manifests"`
	Commands               QualityCommandsConfig  `yaml:"commands"`
	RedToGreenOnFix        bool                   `yaml:"red_to_green_on_fix"`
	MutationMinEfficacy    int                    `yaml:"mutation_min_efficacy"`
	MutationMinMutants     int                    `yaml:"mutation_min_mutants"`
	MutationTimeout        Duration               `yaml:"mutation_timeout"`
	DiffCoverageMin        int                    `yaml:"diff_coverage_min"`
	DisallowTestWeakening  bool                   `yaml:"disallow_test_weakening"`
	CodeQuality            RepoCodeQualityConfig  `yaml:"code_quality"`
}

// AutoFixersConfig configures isolated scratch formatting commands.
type AutoFixersConfig struct {
	Enabled  bool     `yaml:"enabled"`
	Commands []string `yaml:"commands"`
}

// GuardedManifestsConfig enables section-level manifest guards.
type GuardedManifestsConfig struct {
	Enabled bool `yaml:"enabled"`
}

// QualityCommandsConfig defines Tier-0/0.5 verification commands.
type QualityCommandsConfig struct {
	Verify    string `yaml:"verify"`
	RaceFlake string `yaml:"race_flake"`
	Lint      string `yaml:"lint"`
	DeadCode  string `yaml:"dead_code"`
	SAST      string `yaml:"sast"`
	Mutation  string `yaml:"mutation"`
}

// RepoCodeQualityConfig configures the code quality provider for the repo.
type RepoCodeQualityConfig struct {
	Provider string `yaml:"provider"`
}

// ReviewConfig configures Path A and Path B review behavior.
type ReviewConfig struct {
	Enabled          bool                  `yaml:"enabled"`
	SendBack         SendBackConfig        `yaml:"send_back"`
	MaxRounds        int                   `yaml:"max_rounds"`
	SkipLLMOnLowRisk bool                  `yaml:"skip_llm_on_low_risk"`
	ExternalPRs      ExternalPRsConfig     `yaml:"external_prs"`
	Concerns         []ReviewConcernConfig `yaml:"concerns"`
}

// SendBackConfig defines the severity threshold for sending work back.
type SendBackConfig struct {
	Level string `yaml:"level"`
}

// ExternalPRsConfig configures Path A non-factory PR review behavior.
type ExternalPRsConfig struct {
	Enabled           bool    `yaml:"enabled"`
	TrustPolicy       string  `yaml:"trust_policy"`
	OptInLabel        string  `yaml:"opt_in_label"`
	RunTier0Tests     bool    `yaml:"run_tier0_tests"`
	MaxReviewsPerHour int     `yaml:"max_reviews_per_hour"`
	MaxCostUSDPerDay  float64 `yaml:"max_cost_usd_per_day"`
}

// ReviewConcernConfig defines repo-specific path severity floors.
type ReviewConcernConfig struct {
	Name        string   `yaml:"name"`
	Paths       []string `yaml:"paths"`
	MinSeverity string   `yaml:"min_severity"`
}

// IntakeConfig configures automated intake sources (e.g. Dependabot).
type IntakeConfig struct {
	Dependabot DependabotIntakeConfig `yaml:"dependabot"`
}

// DependabotIntakeConfig configures Dependabot alert grouping and dispatch.
type DependabotIntakeConfig struct {
	Enabled             bool     `yaml:"enabled"`
	MinSeverity         string   `yaml:"min_severity"`
	Grouping            string   `yaml:"grouping"`
	DebounceWindow      Duration `yaml:"debounce_window"`
	AutoDispatch        bool     `yaml:"auto_dispatch"`
	DependencyOnlyGuard bool     `yaml:"dependency_only_guard"`
}

// CoAuthorConfig configures Co-authored-by git trailer formatting.
type CoAuthorConfig struct {
	Enabled bool   `yaml:"enabled"`
	Format  string `yaml:"format"`
}

// SkillsConfig configures skill filtering and SkillOpt calibration.
type SkillsConfig struct {
	Include   []string              `yaml:"include"`
	Exclude   []string              `yaml:"exclude"`
	Calibrate SkillsCalibrateConfig `yaml:"calibrate"`
}

// SkillsCalibrateConfig configures the calibration extractor model.
type SkillsCalibrateConfig struct {
	ExtractorModel string `yaml:"extractor_model"`
}
