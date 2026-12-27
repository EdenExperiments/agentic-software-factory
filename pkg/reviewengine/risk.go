package reviewengine

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

var defaultSensitivePathPatterns = []string{
	"internal/auth/**",
	"pkg/policy/**",
	"**/auth/**",
	"**/crypto/**",
	"**/secret*/**",
	"**/security/**",
	".github/**",
}

var dependencyManifestFiles = map[string]bool{
	"go.mod":            true,
	"go.sum":            true,
	"go.work":           true,
	"go.work.sum":       true,
	"package.json":      true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"pyproject.toml":    true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"cargo.toml":        true,
	"cargo.lock":        true,
}

var docFreshnessPatterns = []string{
	"docs/**",
	"factory.yml",
	"AGENTS.md",
	"skills/**",
	".agents/skills/**",
}

// RiskInput holds deterministic signals used by ScoreChangeRisk and SelectLenses.
type RiskInput struct {
	FilesChanged             []string
	DiffLines                int
	ExportedAPIChanges       bool
	SchemaMigrationEdits     bool
	SensitivePaths           []string
	Concerns                 []config.ReviewConcernConfig
	SASTFindingsCount        int
	CodeQualityFindingsCount int
	MutationEfficacyDelta    int
	CrossPackageDiff         bool
	ChangeLabel              string
	TestWeakeningFlag        bool
	UnlockedOutOfScopePaths  []string
	SkipLLMOnLowRisk         bool
}

// ScoreChangeRisk deterministically computes the change_risk score [0..100],
// tier (low|medium|high|critical), and sorted deduplicated trigger reasons.
func ScoreChangeRisk(input RiskInput) RiskScore {
	normFiles := normalizeFileList(input.FilesChanged)
	score := 0
	triggers := make([]string, 0, 8)
	add := func(pts int, trigger string) {
		score += pts
		if trigger != "" {
			triggers = append(triggers, trigger)
		}
	}

	scoreDiffSize(input.DiffLines, len(normFiles), add)
	scoreDomainSignals(input, normFiles, add)
	minTier := scorePathSignals(input, normFiles, add)
	scoreQualitySignals(input, add)

	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}

	tier := tierFromScore(score)
	if minTier.Rank() > tier.Rank() {
		tier = minTier
		score = max(score, floorScoreForTier(minTier))
	}

	slices.Sort(triggers)
	triggers = slices.Compact(triggers)
	return RiskScore{
		Tier:     tier,
		Score:    score,
		Triggers: triggers,
	}
}

func scoreDiffSize(diffLines, fileCount int, add func(int, string)) {
	switch {
	case diffLines > 800:
		add(40, "diff_lines:gt_800")
	case diffLines > 400:
		add(25, "diff_lines:gt_400")
	case diffLines > 100:
		add(10, "diff_lines:gt_100")
	}
	switch {
	case fileCount >= 15:
		add(20, "files_changed:gte_15")
	case fileCount >= 5:
		add(10, "files_changed:gte_5")
	}
}

func scoreDomainSignals(input RiskInput, normFiles []string, add func(int, string)) {
	if input.ExportedAPIChanges {
		add(20, "exported_api_change")
	}
	if input.SchemaMigrationEdits || touchesMigration(normFiles) {
		add(25, "schema_migration")
	}
	if touchesDependencyManifest(normFiles) {
		add(10, "dependency_manifest")
	}
	if len(input.UnlockedOutOfScopePaths) > 0 {
		add(10, "out_of_scope_owning_paths")
	}
}

func scorePathSignals(input RiskInput, normFiles []string, add func(int, string)) RiskTier {
	sensitiveHits := matchedSensitiveDirs(normFiles, input.SensitivePaths)
	if len(sensitiveHits) > 0 {
		add(25, "")
		for _, dir := range sensitiveHits {
			add(0, "sensitive_path:"+dir)
		}
	}

	minTier := RiskTierLow
	for _, concern := range input.Concerns {
		if !filesMatchAny(normFiles, concern.Paths) {
			continue
		}
		name := strings.TrimSpace(concern.Name)
		if name == "" {
			name = "unnamed"
		}
		add(15, "concern:"+name)
		if sev, err := ParseSeverity(concern.MinSeverity); err == nil {
			if ct := riskTierFromSeverity(sev); ct.Rank() > minTier.Rank() {
				minTier = ct
			}
		}
	}
	return minTier
}

func scoreQualitySignals(input RiskInput, add func(int, string)) {
	if input.SASTFindingsCount > 0 {
		add(20, fmt.Sprintf("sast_findings:%d", input.SASTFindingsCount))
	}
	if input.CodeQualityFindingsCount > 0 {
		add(15, fmt.Sprintf("code_quality_findings:%d", input.CodeQualityFindingsCount))
	}
	switch {
	case input.MutationEfficacyDelta <= -10:
		add(25, fmt.Sprintf("mutation_efficacy_delta:%d", input.MutationEfficacyDelta))
	case input.MutationEfficacyDelta < 0:
		add(15, fmt.Sprintf("mutation_efficacy_delta:%d", input.MutationEfficacyDelta))
	}
	if input.TestWeakeningFlag {
		add(15, "test_weakening")
	}
}

func tierFromScore(score int) RiskTier {
	switch {
	case score >= 75:
		return RiskTierCritical
	case score >= 50:
		return RiskTierHigh
	case score >= 25:
		return RiskTierMedium
	default:
		return RiskTierLow
	}
}

func floorScoreForTier(t RiskTier) int {
	switch t {
	case RiskTierCritical:
		return 75
	case RiskTierHigh:
		return 50
	case RiskTierMedium:
		return 25
	case RiskTierLow:
		return 0
	default:
		return 0
	}
}

func riskTierFromSeverity(s Severity) RiskTier {
	switch s {
	case SeverityCritical:
		return RiskTierCritical
	case SeverityHigh:
		return RiskTierHigh
	case SeverityMedium:
		return RiskTierMedium
	case SeverityLow, SeverityNone:
		return RiskTierLow
	default:
		return RiskTierLow
	}
}

// SelectLenses deterministically selects the active review lenses from the
// 6-lens activation matrix documented in docs/architecture/review-and-intake.md.
func SelectLenses(input RiskInput, risk RiskScore) []Lens {
	if input.SkipLLMOnLowRisk && risk.Tier == RiskTierLow {
		return nil
	}

	normFiles := normalizeFileList(input.FilesChanged)
	isMediumOrHigher := risk.Tier.AtLeast(RiskTierMedium)

	lenses := []Lens{LensCorrectness}
	if shouldEnableSecurityLens(input, normFiles, isMediumOrHigher) {
		lenses = append(lenses, LensSecurity)
	}
	if shouldEnableArchitectureLens(input, normFiles, isMediumOrHigher) {
		lenses = append(lenses, LensArchitecture)
	}
	if shouldEnableTestIntegrityLens(input, isMediumOrHigher) {
		lenses = append(lenses, LensTestIntegrity)
	}
	if shouldEnableDocsFreshnessLens(input, normFiles) {
		lenses = append(lenses, LensDocsADRFreshness)
	}
	if touchesDependencyManifest(normFiles) {
		lenses = append(lenses, LensDependencyRisk)
	}
	return lenses
}

func shouldEnableSecurityLens(input RiskInput, normFiles []string, isMediumOrHigher bool) bool {
	return isMediumOrHigher ||
		len(matchedSensitiveDirs(normFiles, input.SensitivePaths)) > 0 ||
		anyConcernMatches(normFiles, input.Concerns) ||
		input.SASTFindingsCount > 0 ||
		input.CodeQualityFindingsCount > 0
}

func shouldEnableArchitectureLens(input RiskInput, normFiles []string, isMediumOrHigher bool) bool {
	return isMediumOrHigher ||
		input.CrossPackageDiff ||
		isCrossPackage(normFiles) ||
		len(input.UnlockedOutOfScopePaths) > 0
}

func shouldEnableTestIntegrityLens(input RiskInput, isMediumOrHigher bool) bool {
	isFix := strings.EqualFold(strings.TrimSpace(input.ChangeLabel), "change:fix")
	return isFix || input.TestWeakeningFlag || isMediumOrHigher
}

func shouldEnableDocsFreshnessLens(input RiskInput, normFiles []string) bool {
	return input.ExportedAPIChanges || filesMatchAny(normFiles, docFreshnessPatterns)
}

func normalizeFileList(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		if n := workflow.NormalizeOwningPath(f); n != "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func matchedSensitiveDirs(normFiles, extraPatterns []string) []string {
	patterns := make([]string, 0, len(defaultSensitivePathPatterns)+len(extraPatterns))
	patterns = append(patterns, defaultSensitivePathPatterns...)
	patterns = append(patterns, extraPatterns...)
	dirs := make([]string, 0)
	for _, f := range normFiles {
		if !fileMatchesAny(f, patterns) {
			continue
		}
		dir := path.Dir(f)
		if dir == "." {
			dir = f
		}
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

func anyConcernMatches(normFiles []string, concerns []config.ReviewConcernConfig) bool {
	for _, c := range concerns {
		if filesMatchAny(normFiles, c.Paths) {
			return true
		}
	}
	return false
}

func filesMatchAny(normFiles, patterns []string) bool {
	for _, f := range normFiles {
		if fileMatchesAny(f, patterns) {
			return true
		}
	}
	return false
}

func fileMatchesAny(normFile string, patterns []string) bool {
	for _, p := range patterns {
		if workflow.MatchesOwningPath(p, normFile) {
			return true
		}
	}
	return false
}

func touchesMigration(normFiles []string) bool {
	for _, f := range normFiles {
		lower := strings.ToLower(f)
		if strings.Contains(lower, "/migrations/") || strings.HasPrefix(lower, "migrations/") || strings.HasSuffix(lower, ".sql") {
			return true
		}
	}
	return false
}

func touchesDependencyManifest(normFiles []string) bool {
	for _, f := range normFiles {
		base := strings.ToLower(path.Base(f))
		if dependencyManifestFiles[base] {
			return true
		}
		if strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt") {
			return true
		}
	}
	return false
}

func isCrossPackage(normFiles []string) bool {
	if len(normFiles) < 2 {
		return false
	}
	first := path.Dir(normFiles[0])
	for _, f := range normFiles[1:] {
		if path.Dir(f) != first {
			return true
		}
	}
	return false
}
