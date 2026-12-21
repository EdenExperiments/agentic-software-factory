// Package reviewengine implements the pure Tier-0 review and risk scoring engine:
// ReviewServicePort, deterministic change_risk classification, the 6-lens activation
// matrix, deterministic severity/decision logic, canonical idempotency keys,
// ReviewVerdict JSON schema validation, review-rating parsing, static-prefix bundle
// construction, Lens-1 cache-primer stagger, $0 grounding verification, and Critic
// deduplication orchestration.
package reviewengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

// SchemaVersion is the canonical ReviewVerdict JSON schema version.
const SchemaVersion = "1"

// Severity ranks finding and overall review severities in ascending order.
type Severity string

const (
	SeverityNone     Severity = "none"
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// IsValid reports whether s is a recognized severity value (including SeverityNone).
func (s Severity) IsValid() bool {
	switch s {
	case SeverityNone, SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical:
		return true
	default:
		return false
	}
}

// Rank returns the ordinal rank of s (0 for none .. 4 for critical, -1 for invalid).
func (s Severity) Rank() int {
	switch s {
	case SeverityNone:
		return 0
	case SeverityLow:
		return 1
	case SeverityMedium:
		return 2
	case SeverityHigh:
		return 3
	case SeverityCritical:
		return 4
	default:
		return -1
	}
}

// AtLeast reports whether s is valid and >= threshold in ordinal rank.
func (s Severity) AtLeast(threshold Severity) bool {
	sr := s.Rank()
	tr := threshold.Rank()
	if sr < 0 || tr < 0 {
		return false
	}
	return sr >= tr
}

// ParseSeverity parses and normalizes a raw severity string.
func ParseSeverity(raw string) (Severity, error) {
	sev := Severity(strings.ToLower(strings.TrimSpace(raw)))
	if !sev.IsValid() {
		return "", fmt.Errorf("invalid severity %q", raw)
	}
	return sev, nil
}

// MaxSeverity returns the higher-ranked of a and b.
func MaxSeverity(a, b Severity) Severity {
	if b.Rank() > a.Rank() {
		return b
	}
	return a
}

// RiskTier classifies overall change risk.
type RiskTier string

const (
	RiskTierLow      RiskTier = "low"
	RiskTierMedium   RiskTier = "medium"
	RiskTierHigh     RiskTier = "high"
	RiskTierCritical RiskTier = "critical"
)

// IsValid reports whether t is a recognized risk tier.
func (t RiskTier) IsValid() bool {
	switch t {
	case RiskTierLow, RiskTierMedium, RiskTierHigh, RiskTierCritical:
		return true
	default:
		return false
	}
}

// Rank returns the ordinal rank of t (0 for low .. 3 for critical, -1 for invalid).
func (t RiskTier) Rank() int {
	switch t {
	case RiskTierLow:
		return 0
	case RiskTierMedium:
		return 1
	case RiskTierHigh:
		return 2
	case RiskTierCritical:
		return 3
	default:
		return -1
	}
}

// AtLeast reports whether t is valid and >= threshold in ordinal rank.
func (t RiskTier) AtLeast(threshold RiskTier) bool {
	tr := t.Rank()
	thr := threshold.Rank()
	if tr < 0 || thr < 0 {
		return false
	}
	return tr >= thr
}

// Decision is the deterministic outcome of a review verdict.
type Decision string

const (
	DecisionApprove  Decision = "approve"
	DecisionSendBack Decision = "send_back"
)

// IsValid reports whether d is a recognized decision.
func (d Decision) IsValid() bool {
	switch d {
	case DecisionApprove, DecisionSendBack:
		return true
	default:
		return false
	}
}

// ReviewMode identifies Path A (pr_only) vs Path B (task_contract) review execution.
type ReviewMode string

const (
	ReviewModePROnly       ReviewMode = "pr_only"
	ReviewModeTaskContract ReviewMode = "task_contract"
)

// IsValid reports whether m is a recognized review mode.
func (m ReviewMode) IsValid() bool {
	switch m {
	case ReviewModePROnly, ReviewModeTaskContract:
		return true
	default:
		return false
	}
}

// PublishMode identifies whether the review service or caller publishes PR output.
type PublishMode string

const (
	PublishModeServiceManaged PublishMode = "service_managed"
	PublishModeCallerManaged  PublishMode = "caller_managed"
)

// IsValid reports whether p is a recognized publish mode.
func (p PublishMode) IsValid() bool {
	switch p {
	case PublishModeServiceManaged, PublishModeCallerManaged:
		return true
	default:
		return false
	}
}

// Lens identifies one of the 6 deterministic review lenses.
type Lens string

const (
	LensCorrectness      Lens = "correctness"
	LensSecurity         Lens = "security"
	LensArchitecture     Lens = "architecture"
	LensTestIntegrity    Lens = "test_integrity"
	LensDocsADRFreshness Lens = "docs_adr_freshness"
	LensDependencyRisk   Lens = "dependency_risk"
)

// AllLenses returns the 6 review lenses in canonical deterministic order.
func AllLenses() []Lens {
	return []Lens{
		LensCorrectness,
		LensSecurity,
		LensArchitecture,
		LensTestIntegrity,
		LensDocsADRFreshness,
		LensDependencyRisk,
	}
}

// IsValid reports whether l is one of the 6 canonical lenses.
func (l Lens) IsValid() bool {
	switch l {
	case LensCorrectness, LensSecurity, LensArchitecture,
		LensTestIntegrity, LensDocsADRFreshness, LensDependencyRisk:
		return true
	default:
		return false
	}
}

// FindingType distinguishes defect findings from omission findings during $0 grounding.
type FindingType string

const (
	FindingTypeDefect   FindingType = "defect"
	FindingTypeOmission FindingType = "omission"
)

// IsValid reports whether ft is a recognized finding type.
func (ft FindingType) IsValid() bool {
	switch ft {
	case FindingTypeDefect, FindingTypeOmission:
		return true
	default:
		return false
	}
}

// RiskScore captures the deterministic change_risk output.
type RiskScore struct {
	Tier     RiskTier `json:"tier"`
	Score    int      `json:"score"`
	Triggers []string `json:"triggers"`
}

// Finding describes a single structured review finding inside a ReviewVerdict.
type Finding struct {
	ID            string      `json:"id"`
	FindingType   FindingType `json:"finding_type"`
	Fingerprint   string      `json:"fingerprint"`
	Lens          Lens        `json:"lens"`
	Severity      Severity    `json:"severity"`
	BreaksAC      bool        `json:"breaks_ac"`
	ACID          string      `json:"ac_id"`
	File          string      `json:"file"`
	Line          int         `json:"line"`
	Title         string      `json:"title"`
	Evidence      string      `json:"evidence"`
	SuggestedFix  string      `json:"suggested_fix"`
	EvidenceQuote string      `json:"evidence_quote,omitempty"`
	Symbol        string      `json:"symbol,omitempty"`
}

// UsageSummary aggregates token and USD spend across review lenses and Critic.
type UsageSummary struct {
	InputTokens      int64   `json:"input_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// Add accumulates a single LLMUsage record into u.
func (u *UsageSummary) Add(usage core.LLMUsage) {
	u.InputTokens += usage.InputTokens
	u.CachedTokens += usage.CacheReadTokens
	u.CacheWriteTokens += usage.CacheWriteTokens
	u.OutputTokens += usage.OutputTokens
	u.CostUSD += usage.CostUSD
}

// CacheHitRate returns cached_tokens / (input_tokens + cached_tokens), or 0 if empty.
func (u UsageSummary) CacheHitRate() float64 {
	total := u.InputTokens + u.CachedTokens
	if total <= 0 {
		return 0
	}
	return float64(u.CachedTokens) / float64(total)
}

// ReviewVerdict is the canonical JSON output returned by ReviewServicePort.
type ReviewVerdict struct {
	SchemaVersion        string       `json:"schema_version"`
	IdempotencyKey       string       `json:"idempotency_key"`
	Mode                 ReviewMode   `json:"mode"`
	Risk                 RiskScore    `json:"risk"`
	OverallSeverity      Severity     `json:"overall_severity"`
	Decision             Decision     `json:"decision"`
	SameFamily           bool         `json:"same_family"`
	LensesRun            []Lens       `json:"lenses_run"`
	Findings             []Finding    `json:"findings"`
	Usage                UsageSummary `json:"usage"`
	RepeatedFingerprints []string     `json:"repeated_fingerprints,omitempty"`
	NonConverged         bool         `json:"non_converged,omitempty"`
}

// ReviewRequest carries all pure inputs required to execute a Path A or Path B review.
type ReviewRequest struct {
	RepoFullName           string
	IssueNumber            int
	PRNumber               int
	BaseSHA                string
	PrevHeadSHA            string
	HeadSHA                string
	Round                  int
	Mode                   ReviewMode
	Publish                PublishMode
	ClaimEpoch             int64
	RunID                  string
	Pool                   core.BudgetPool
	Diff                   string
	TouchedFiles           []string
	TouchedFileContents    map[string]string
	TouchedSymbols         []string
	SkillsText             string
	AgentsMD               string
	RepoMap                string
	Tier0SARIF             string
	MutationSurvivors      string
	TaskContractText       string
	UntrustedComments      []string
	RiskInput              RiskInput
	ReviewConfig           config.ReviewConfig
	WriterModel            string
	LensModel              string
	CriticModel            string
	CriticAltModel         string
	ConfiguredProviders    map[string]bool
	PriorFindings          []Finding
	ModelCacheMinTokens    int
	GroundingLineTolerance int
	DeepTraceEligible      bool
}

// ReviewServicePort is the cross-service boundary between internal/factory and
// internal/reviewservice (wired in cmd/factoryd).
type ReviewServicePort interface {
	Review(ctx context.Context, req ReviewRequest) (ReviewVerdict, error)
}

// IdempotencyKey produces the canonical idempotency key for a review invocation:
//   - Path A (round <= 0): {repo}#{number}@{head_sha}
//   - Path B / round >= 1: {repo}#{number}@{head_sha}:r{round}
func IdempotencyKey(repo string, refNumber int, headSHA string, round int) string {
	r := strings.TrimSpace(repo)
	sha := strings.TrimSpace(headSHA)
	if round > 0 {
		return fmt.Sprintf("%s#%d@%s:r%d", r, refNumber, sha, round)
	}
	return fmt.Sprintf("%s#%d@%s", r, refNumber, sha)
}

// PathAIdempotencyKey produces the canonical Path A key: {repo}#{pr}@{head_sha}.
func PathAIdempotencyKey(repo string, prNumber int, headSHA string) string {
	return IdempotencyKey(repo, prNumber, headSHA, 0)
}

// PathBIdempotencyKey produces the canonical Path B key: {repo}#{ref}@{head_sha}:r{round}.
// For pre-push local review ref is the issue number; for post-push revise/ci_fix it is the PR number.
func PathBIdempotencyKey(repo string, refNumber int, headSHA string, round int) string {
	if round < 1 {
		round = 1
	}
	return IdempotencyKey(repo, refNumber, headSHA, round)
}

// FormatIdempotencyKey validates inputs before returning the canonical idempotency key.
func FormatIdempotencyKey(repo string, refNumber int, headSHA string, round int) (string, error) {
	r := strings.TrimSpace(repo)
	sha := strings.TrimSpace(headSHA)
	if r == "" {
		return "", errors.New("idempotency key: repo must not be empty")
	}
	if refNumber <= 0 {
		return "", fmt.Errorf("idempotency key: ref number must be > 0, got %d", refNumber)
	}
	if sha == "" {
		return "", errors.New("idempotency key: head_sha must not be empty")
	}
	if round < 0 {
		return "", fmt.Errorf("idempotency key: round must be >= 0, got %d", round)
	}
	return IdempotencyKey(r, refNumber, sha, round), nil
}

// Validate validates a ReviewVerdict against schema invariants.
func (v ReviewVerdict) Validate() error {
	if v.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %q (want %q)", v.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(v.IdempotencyKey) == "" {
		return errors.New("idempotency_key must not be empty")
	}
	if !v.Mode.IsValid() {
		return fmt.Errorf("invalid mode %q", v.Mode)
	}
	if err := validateRiskScore(v.Risk); err != nil {
		return err
	}
	if !v.OverallSeverity.IsValid() {
		return fmt.Errorf("invalid overall_severity %q", v.OverallSeverity)
	}
	if !v.Decision.IsValid() {
		return fmt.Errorf("invalid decision %q", v.Decision)
	}
	for i, l := range v.LensesRun {
		if !l.IsValid() {
			return fmt.Errorf("lenses_run[%d]: invalid lens %q", i, l)
		}
	}
	for i, f := range v.Findings {
		if err := validateFinding(i, f); err != nil {
			return err
		}
	}
	return validateUsageSummary(v.Usage)
}

func validateRiskScore(r RiskScore) error {
	if !r.Tier.IsValid() {
		return fmt.Errorf("invalid risk.tier %q", r.Tier)
	}
	if r.Score < 0 || r.Score > 100 {
		return fmt.Errorf("risk.score must be in [0..100], got %d", r.Score)
	}
	return nil
}

func validateFinding(idx int, f Finding) error {
	if err := validateFindingIdentity(idx, f); err != nil {
		return err
	}
	return validateFindingLocation(idx, f)
}

func validateFindingIdentity(idx int, f Finding) error {
	if strings.TrimSpace(f.ID) == "" {
		return fmt.Errorf("findings[%d]: id must not be empty", idx)
	}
	if !f.FindingType.IsValid() {
		return fmt.Errorf("findings[%d]: invalid finding_type %q", idx, f.FindingType)
	}
	if strings.TrimSpace(f.Fingerprint) == "" {
		return fmt.Errorf("findings[%d]: fingerprint must not be empty", idx)
	}
	if !f.Lens.IsValid() {
		return fmt.Errorf("findings[%d]: invalid lens %q", idx, f.Lens)
	}
	if !f.Severity.IsValid() || f.Severity == SeverityNone {
		return fmt.Errorf("findings[%d]: invalid finding severity %q", idx, f.Severity)
	}
	return nil
}

func validateFindingLocation(idx int, f Finding) error {
	if strings.TrimSpace(f.File) == "" {
		return fmt.Errorf("findings[%d]: file must not be empty", idx)
	}
	if f.Line < 0 {
		return fmt.Errorf("findings[%d]: line must be >= 0, got %d", idx, f.Line)
	}
	if f.BreaksAC && strings.TrimSpace(f.ACID) == "" {
		return fmt.Errorf("findings[%d]: ac_id must not be empty when breaks_ac is true", idx)
	}
	if strings.TrimSpace(f.Title) == "" {
		return fmt.Errorf("findings[%d]: title must not be empty", idx)
	}
	return nil
}

func validateUsageSummary(u UsageSummary) error {
	if u.InputTokens < 0 || u.CachedTokens < 0 || u.CacheWriteTokens < 0 || u.OutputTokens < 0 {
		return errors.New("usage token counts must be >= 0")
	}
	if u.CostUSD < 0 {
		return errors.New("usage.cost_usd must be >= 0")
	}
	return nil
}

// DecodeReviewVerdict strictly parses and validates a ReviewVerdict JSON document.
func DecodeReviewVerdict(data []byte) (ReviewVerdict, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var v ReviewVerdict
	if err := dec.Decode(&v); err != nil {
		return ReviewVerdict{}, fmt.Errorf("decode review verdict: %w", err)
	}
	if err := ensureTrailingEOF(dec); err != nil {
		return ReviewVerdict{}, err
	}
	if err := v.Validate(); err != nil {
		return ReviewVerdict{}, fmt.Errorf("validate review verdict: %w", err)
	}
	return v, nil
}

func ensureTrailingEOF(dec *json.Decoder) error {
	var extra any
	err := dec.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("decode review verdict: unexpected trailing JSON data")
	}
	return fmt.Errorf("decode review verdict: unexpected trailing content: %w", err)
}

// CloneFindings returns a shallow slice copy so pure helpers never mutate caller slices.
func CloneFindings(in []Finding) []Finding {
	return slices.Clone(in)
}
