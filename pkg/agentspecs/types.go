// Package agentspecs implements pure Tier-0 prompt rendering, token budgeting,
// untrusted data fencing, and SKILL.md filtering for factory agents.
package agentspecs

import (
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// ModelTier identifies the capability/cost tier of an agent model alias.
type ModelTier string

const (
	ModelTierFast     ModelTier = "fast"
	ModelTierStandard ModelTier = "standard"
	ModelTierFrontier ModelTier = "frontier"
)

const (
	// MaxSkillTokens is the strict per-SKILL.md body token ceiling.
	MaxSkillTokens = 2000

	// DefaultCoChangeTokenCap caps git co-change and commit-idiom context per prompt.
	DefaultCoChangeTokenCap = 500

	// DefaultMaxPromptTokens is the default total static-prefix budget when unset.
	DefaultMaxPromptTokens = 24000
)

// AllModelTiers returns the supported model tiers in ascending capability order.
func AllModelTiers() []ModelTier {
	return []ModelTier{
		ModelTierFast,
		ModelTierStandard,
		ModelTierFrontier,
	}
}

// NormalizeModelTier trims whitespace and lowercases a raw model tier string.
func NormalizeModelTier(raw string) ModelTier {
	return ModelTier(strings.ToLower(strings.TrimSpace(raw)))
}

// IsValidModelTier reports whether tier is one of fast, standard, or frontier.
func IsValidModelTier(tier ModelTier) bool {
	switch tier {
	case ModelTierFast, ModelTierStandard, ModelTierFrontier:
		return true
	default:
		return false
	}
}

// AcceptanceCriterion aliases workflow.AcceptanceCriterion so callers share one pure type.
type AcceptanceCriterion = workflow.AcceptanceCriterion

// SkillDoc represents a parsed portable SKILL.md file with frontmatter metadata.
type SkillDoc struct {
	Name           string   `yaml:"name"`
	Description    string   `yaml:"description"`
	AppliesToTiers []string `yaml:"applies_to_tiers"`
	AppliesToLanes []string `yaml:"applies_to_lanes"`
	Body           string   `yaml:"-"`
	TokenCount     int      `yaml:"-"`
}

// ExportedSymbol describes a Go exported declaration extracted by internal/codeintel.
type ExportedSymbol struct {
	Package string
	File    string
	Name    string
	Kind    string
	Decl    string
	Doc     string
}

// PackageImporter records a package-level import relationship from internal/codeintel.
type PackageImporter struct {
	ImporterPkg string
	ImportedPkg string
	File        string
}

// CallSite records a syntactic package-qualified call site (pkg.Symbol) extracted by AST.
type CallSite struct {
	File      string
	Line      int
	CallerPkg string
	TargetPkg string
	Symbol    string
	Snippet   string
}

// ADRDoc holds a touched Architecture Decision Record summary extracted from docs/decisions/.
type ADRDoc struct {
	Path    string
	Title   string
	Summary string
}

// CoChangedFile records a repository file frequently committed alongside owning_paths.
type CoChangedFile struct {
	Path        string
	Frequency   float64
	CommitCount int
}

// CommitIdiom summarizes a recent repository commit relevant to owning_paths conventions.
type CommitIdiom struct {
	SHA     string
	Subject string
	Summary string
}

// TestTarget describes a scoped test package, command, and fixture paths.
type TestTarget struct {
	Package  string
	Command  string
	Fixtures []string
}

// RepoMap captures pure code-intelligence and repository context produced by internal/codeintel.
type RepoMap struct {
	BaseSHA           string
	LanguagePack      string
	Summary           string
	Directories       []string
	ExportedSymbols   []ExportedSymbol
	Importers         []PackageImporter
	CallSites         []CallSite
	ADRs              []ADRDoc
	AgentsMD          string
	CoChangedFiles    []CoChangedFile
	CommitIdioms      []CommitIdiom
	TestTargets       []TestTarget
	ScopedTestCommand string
}

// TaskComment represents a GitHub issue or pull-request comment that must be fenced as untrusted.
type TaskComment struct {
	Author string
	Body   string
}

// TaskSpec describes the task contract and untrusted issue/comment payload for prompt rendering.
type TaskSpec struct {
	IssueNumber        int
	Title              string
	Body               string
	ChangeType         string
	ChangeLabel        string
	OwningPaths        []string
	AcceptanceCriteria []AcceptanceCriterion
	Verification       []string
	OutOfScope         []string
	Comments           []TaskComment
}

// TaskSpecFromContract builds a TaskSpec from an issue snapshot and parsed workflow.TaskContract.
func TaskSpecFromContract(
	issueNumber int,
	title, body string,
	contract *workflow.TaskContract,
	comments []TaskComment,
) TaskSpec {
	spec := TaskSpec{
		IssueNumber: issueNumber,
		Title:       title,
		Body:        body,
		Comments:    slices.Clone(comments),
	}
	if contract == nil {
		return spec
	}
	spec.ChangeType = contract.ChangeType
	spec.ChangeLabel = contract.ChangeLabel
	spec.OwningPaths = slices.Clone(contract.OwningPaths)
	spec.AcceptanceCriteria = slices.Clone(contract.AcceptanceCriteria)
	spec.Verification = slices.Clone(contract.Verification)
	spec.OutOfScope = slices.Clone(contract.OutOfScope)
	return spec
}

// RetryContext conveys attempt counters, remaining budgets, and failure diagnostics across retries.
type RetryContext struct {
	Attempt          int
	MaxAttempts      int
	RemainingRetries int
	RemainingUSD     float64
	RemainingTime    time.Duration
	FailuresSummary  string
}

// WriterPromptRequest configures BuildWriterPrompt for a Writer-family agent invocation.
type WriterPromptRequest struct {
	Lane            config.Lane
	Tier            ModelTier
	Task            TaskSpec
	RepoMap         RepoMap
	Skills          []SkillDoc
	SkillInclude    []string
	SkillExclude    []string
	Retry           RetryContext
	TotalBudget     int
	CoChangeBudget  int
	FactoryCheckCmd string
}

// RenderedPrompt holds the cache-friendly split prompt, canonical SHA-256 hashes, and budget report.
type RenderedPrompt struct {
	StaticPrefix    string
	DynamicPayload  string
	FullPrompt      string
	PromptHash      string
	CacheKey        string
	IncludedSkills  []string
	EstimatedTokens int
	DroppedSections []string
}
