package gate

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"golang.org/x/mod/modfile"
)

const (
	defaultMaxFilesChanged = 25
	defaultMaxDiffLines    = 1500
)

var allowedDependabotManifests = map[string]struct{}{
	"go.mod":            {},
	"go.sum":            {},
	"package.json":      {},
	"package-lock.json": {},
	"pnpm-lock.yaml":    {},
	"yarn.lock":         {},
	"pyproject.toml":    {},
	"poetry.lock":       {},
	"uv.lock":           {},
	"Cargo.toml":        {},
	"Cargo.lock":        {},
}

// EvaluateStep1DiffPolicy runs Step 1: diff sanity, blast-radius limits,
// binary/gitmodules/submodule checks, and hybrid owning_paths enforcement.
func EvaluateStep1DiffPolicy(req GateRequest, diff DiffSummary, now time.Time) (OwningPathsResult, StepOutcome) {
	cfg := effectiveQualityConfig(req.Config)
	res := OwningPathsResult{
		Enforcement: normalizeOwningEnforcement(cfg.OwningPathsEnforcement),
	}

	if failOutcome := checkDiffSanityAndBlastRadius(cfg, diff, now); failOutcome != nil {
		return res, *failOutcome
	}

	if overlapOutcome := checkActiveClaimOverlaps(req, diff, &res, now); overlapOutcome != nil {
		return res, *overlapOutcome
	}

	if scopeOutcome := checkTaskOwningScope(req, diff, &res, now); scopeOutcome != nil {
		return res, *scopeOutcome
	}

	return res, StepOutcome{
		Step:   1,
		Name:   "diff_policy",
		Status: StepPassed,
	}
}

func checkDiffSanityAndBlastRadius(cfg config.QualityConfig, diff DiffSummary, _ time.Time) *StepOutcome {
	if diff.HasGitmodules {
		return failStep(1, "diff_policy", VerdictTerminalPolicy, "gate_gitmodules_disallowed", ".gitmodules modifications are disallowed")
	}
	if diff.HasSubmoduleGitlink {
		return failStep(1, "diff_policy", VerdictTerminalPolicy, "gate_submodule_disallowed", "gitlink (160000) submodule modifications are disallowed")
	}
	if len(diff.ChangedFiles) == 0 {
		return failStep(1, "diff_policy", VerdictDeterministicGate, "gate_empty_diff", "diff between base_sha and head_sha is empty")
	}
	maxFiles := cfg.MaxFilesChanged
	if maxFiles <= 0 {
		maxFiles = defaultMaxFilesChanged
	}
	if diff.FilesChangedCount > maxFiles {
		return failStep(1, "diff_policy", VerdictDeterministicGate, "gate_max_files_exceeded",
			fmt.Sprintf("changed file count %d exceeds max_files_changed %d", diff.FilesChangedCount, maxFiles))
	}
	maxLines := cfg.MaxDiffLines
	if maxLines <= 0 {
		maxLines = defaultMaxDiffLines
	}
	if diff.TotalDiffLines > maxLines {
		return failStep(1, "diff_policy", VerdictDeterministicGate, "gate_max_diff_lines_exceeded",
			fmt.Sprintf("total diff lines %d exceeds max_diff_lines %d", diff.TotalDiffLines, maxLines))
	}
	if cfg.DisallowBinaryFiles && len(diff.BinaryFiles) > 0 {
		return failStep(1, "diff_policy", VerdictTerminalPolicy, "gate_binary_files_disallowed",
			fmt.Sprintf("binary file modifications disallowed: %s", strings.Join(diff.BinaryFiles, ", ")))
	}
	return nil
}

func checkActiveClaimOverlaps(req GateRequest, diff DiffSummary, res *OwningPathsResult, _ time.Time) *StepOutcome {
	for _, claim := range req.ActiveClaims {
		if req.TaskID != "" && claim.TaskID == req.TaskID {
			continue
		}
		cls := workflow.ClassifyTouchedPaths(claim.OwningPaths, diff.ChangedFiles)
		for _, f := range cls.InScope {
			res.ActiveClaimOverlaps = append(res.ActiveClaimOverlaps, ClaimOverlap{
				TaskID:  claim.TaskID,
				File:    f,
				Pattern: findMatchingPattern(claim.OwningPaths, f),
			})
		}
	}
	if len(res.ActiveClaimOverlaps) == 0 {
		return nil
	}
	first := res.ActiveClaimOverlaps[0]
	return failStep(1, "diff_policy", VerdictDeterministicGate, "gate_active_claim_overlap",
		fmt.Sprintf("modified path %q overlaps active claim %s (%s)", first.File, first.TaskID, first.Pattern))
}

func checkTaskOwningScope(req GateRequest, diff DiffSummary, res *OwningPathsResult, _ time.Time) *StepOutcome {
	if len(req.OwningPaths) == 0 {
		res.InScopeFiles = slicesClone(diff.ChangedFiles)
		return nil
	}
	cls := workflow.ClassifyTouchedPaths(req.OwningPaths, diff.ChangedFiles)
	res.InScopeFiles = cls.InScope
	res.UnlockedOutOfScopeFiles = cls.OutOfScope
	if len(cls.OutOfScope) == 0 {
		return nil
	}
	if res.Enforcement == "strict" {
		return failStep(1, "diff_policy", VerdictDeterministicGate, "gate_owning_paths_out_of_scope",
			fmt.Sprintf("out-of-scope modifications under strict owning_paths: %s", strings.Join(cls.OutOfScope, ", ")))
	}
	res.EscalateArchitectureLens = true
	res.PRBodyCallout = fmt.Sprintf(
		"Unlocked out-of-scope edits outside declared owning_paths (%d file(s)): %s",
		len(cls.OutOfScope),
		strings.Join(cls.OutOfScope, ", "),
	)
	return nil
}

func findMatchingPattern(patterns []string, filePath string) string {
	for _, pat := range patterns {
		if workflow.MatchesOwningPath(pat, filePath) {
			return workflow.NormalizeOwningPath(pat)
		}
	}
	return ""
}

// EvaluateStep2ProtectedAndManifests runs Step 2: built-in + repo protected_paths
// enforcement and deterministic go.mod section guards (replace/exclude/tool/toolchain).
func EvaluateStep2ProtectedAndManifests(ctx context.Context, req GateRequest, diff DiffSummary) StepOutcome {
	if req.HasAllowGateChange {
		if err := workflow.CheckTaintedPrivilegedAction(req.Taint, workflow.PrivilegedActionProtectedPathEdit, req.TaintApprovals); err != nil {
			return *failStep(2, "protected_paths", VerdictTerminalPolicy, "gate_tainted_privilege_denied", err.Error())
		}
		return StepOutcome{
			Step:    2,
			Name:    "protected_paths",
			Status:  StepPassed,
			Message: "allowed by factory:allow-gate-change",
		}
	}

	cfg := effectiveQualityConfig(req.Config)
	protected := mergeAllProtectedPaths(cfg.ProtectedPaths)
	if violated, pat := findProtectedPathViolation(diff.ChangedFiles, protected); violated != "" {
		return *failStep(2, "protected_paths", VerdictTerminalPolicy, "gate_protected_path_violation",
			fmt.Sprintf("protected path %q (matched %q) modified without factory:allow-gate-change", violated, pat))
	}

	if cfg.GuardedManifests.Enabled {
		if outcome := checkGoModSectionGuards(ctx, req, diff); outcome != nil {
			return *outcome
		}
	}

	return StepOutcome{
		Step:   2,
		Name:   "protected_paths",
		Status: StepPassed,
	}
}

func mergeAllProtectedPaths(repoPatterns []string) []string {
	defaults := config.DefaultProtectedPaths()
	seen := make(map[string]struct{}, len(defaults)+len(repoPatterns))
	out := make([]string, 0, len(defaults)+len(repoPatterns))
	for _, p := range defaults {
		if norm := workflow.NormalizeOwningPath(p); norm != "" {
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	for _, p := range repoPatterns {
		if norm := workflow.NormalizeOwningPath(p); norm != "" {
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	return out
}

func findProtectedPathViolation(changedFiles, protectedPatterns []string) (string, string) {
	for _, filePath := range changedFiles {
		normFile := workflow.NormalizeOwningPath(filePath)
		if normFile == "" {
			continue
		}
		for _, pat := range protectedPatterns {
			if matchesProtectedPattern(pat, normFile) {
				return normFile, pat
			}
		}
	}
	return "", ""
}

func matchesProtectedPattern(normPat, normFile string) bool {
	if workflow.MatchesOwningPath(normPat, normFile) {
		return true
	}
	// Handle patterns like ".semgrep*" or ".env*" matching files inside ".semgrep/rules.yml".
	if !strings.Contains(normPat, "/") && strings.HasSuffix(normPat, "*") {
		firstSeg, _, hasSlash := strings.Cut(normFile, "/")
		if hasSlash && workflow.MatchesOwningPath(normPat, firstSeg) {
			return true
		}
	}
	return false
}

func checkGoModSectionGuards(ctx context.Context, req GateRequest, diff DiffSummary) *StepOutcome {
	for _, filePath := range diff.ChangedFiles {
		if path.Base(filePath) != "go.mod" {
			continue
		}
		baseData, _, err := readGitBlobAtRef(ctx, req.RepoDir, diff.BaseSHA, filePath)
		if err != nil {
			return failStep(2, "protected_paths", VerdictTerminalPolicy, "gate_guarded_manifest_read_error", err.Error())
		}
		headData, _, err := readGitBlobAtRef(ctx, req.RepoDir, diff.HeadSHA, filePath)
		if err != nil {
			return failStep(2, "protected_paths", VerdictTerminalPolicy, "gate_guarded_manifest_read_error", err.Error())
		}
		if err := CheckGoModGuard(filePath, baseData, headData); err != nil {
			return failStep(2, "protected_paths", VerdictTerminalPolicy, "gate_guarded_manifest_violation", err.Error())
		}
	}
	return nil
}

type goModGuardedSections struct {
	replaces  []string
	excludes  []string
	tools     []string
	toolchain string
}

// CheckGoModGuard parses baseData and headData with golang.org/x/mod/modfile and
// returns an error if replace, exclude, tool, or toolchain directives changed.
// Regular require, module, go, and retract edits are permitted.
func CheckGoModGuard(filePath string, baseData, headData []byte) error {
	baseSec, err := parseGoModGuardedSections(filePath, baseData)
	if err != nil {
		return fmt.Errorf("parse base %s: %w", filePath, err)
	}
	headSec, err := parseGoModGuardedSections(filePath, headData)
	if err != nil {
		return fmt.Errorf("parse head %s: %w", filePath, err)
	}
	return compareGoModSections(filePath, baseSec, headSec)
}

func parseGoModGuardedSections(filePath string, data []byte) (goModGuardedSections, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return goModGuardedSections{}, nil
	}
	f, err := modfile.Parse(filePath, data, nil)
	if err != nil {
		return goModGuardedSections{}, err
	}
	sec := goModGuardedSections{
		replaces: formatReplaces(f.Replace),
		excludes: formatExcludes(f.Exclude),
		tools:    formatTools(f.Tool),
	}
	if f.Toolchain != nil {
		sec.toolchain = f.Toolchain.Name
	}
	return sec, nil
}

func formatReplaces(replaces []*modfile.Replace) []string {
	if len(replaces) == 0 {
		return nil
	}
	out := make([]string, 0, len(replaces))
	for _, r := range replaces {
		out = append(out, fmt.Sprintf("%s@%s=>%s@%s", r.Old.Path, r.Old.Version, r.New.Path, r.New.Version))
	}
	slices.Sort(out)
	return out
}

func formatExcludes(excludes []*modfile.Exclude) []string {
	if len(excludes) == 0 {
		return nil
	}
	out := make([]string, 0, len(excludes))
	for _, e := range excludes {
		out = append(out, fmt.Sprintf("%s@%s", e.Mod.Path, e.Mod.Version))
	}
	slices.Sort(out)
	return out
}

func formatTools(tools []*modfile.Tool) []string {
	if len(tools) == 0 {
		return nil
	}
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Path)
	}
	slices.Sort(out)
	return out
}

func compareGoModSections(filePath string, baseSec, headSec goModGuardedSections) error {
	var changed []string
	if !slices.Equal(baseSec.replaces, headSec.replaces) {
		changed = append(changed, "replace")
	}
	if !slices.Equal(baseSec.excludes, headSec.excludes) {
		changed = append(changed, "exclude")
	}
	if !slices.Equal(baseSec.tools, headSec.tools) {
		changed = append(changed, "tool")
	}
	if baseSec.toolchain != headSec.toolchain {
		changed = append(changed, "toolchain")
	}
	if len(changed) > 0 {
		return fmt.Errorf("%s modified guarded section(s) [%s] without factory:allow-gate-change", filePath, strings.Join(changed, ", "))
	}
	return nil
}

// EvaluateStep3DependabotGuard runs Step 3: when IsDependabotIntake is true,
// rejects any modified path outside recognized dependency manifests and lockfiles.
func EvaluateStep3DependabotGuard(req GateRequest, diff DiffSummary) StepOutcome {
	if !req.IsDependabotIntake {
		return StepOutcome{
			Step:    3,
			Name:    "dependabot_guard",
			Status:  StepSkipped,
			Message: "not a dependabot intake run",
		}
	}

	var disallowed []string
	for _, filePath := range diff.ChangedFiles {
		if !IsAllowedDependabotFile(filePath) {
			disallowed = append(disallowed, filePath)
		}
	}
	if len(disallowed) > 0 {
		return *failStep(3, "dependabot_guard", VerdictTerminalPolicy, "gate_dependabot_non_manifest_edit",
			fmt.Sprintf("dependabot intake modified non-manifest path(s): %s", strings.Join(disallowed, ", ")))
	}

	return StepOutcome{
		Step:   3,
		Name:   "dependabot_guard",
		Status: StepPassed,
	}
}

// IsAllowedDependabotFile reports whether relPath's basename is a recognized
// dependency manifest or lockfile for Dependabot intake tasks.
func IsAllowedDependabotFile(relPath string) bool {
	base := path.Base(normalizeRepoPath(relPath))
	_, ok := allowedDependabotManifests[base]
	return ok
}

func effectiveQualityConfig(cfg config.RepoConfig) config.QualityConfig {
	def := config.DefaultRepoConfig().Quality
	if cfg.Version == 0 && isZeroQualityConfig(cfg.Quality) {
		return def
	}
	q := cfg.Quality
	if q.OwningPathsEnforcement == "" {
		q.OwningPathsEnforcement = def.OwningPathsEnforcement
	}
	if q.MaxFilesChanged <= 0 {
		q.MaxFilesChanged = def.MaxFilesChanged
	}
	if q.MaxDiffLines <= 0 {
		q.MaxDiffLines = def.MaxDiffLines
	}
	if q.MutationTimeout <= 0 {
		q.MutationTimeout = def.MutationTimeout
	}
	return q
}

func isZeroQualityConfig(q config.QualityConfig) bool {
	return isZeroQualityModeAndFlags(q) &&
		isZeroQualityLimits(q) &&
		len(q.ProtectedPaths) == 0 &&
		len(q.AutoFixers.Commands) == 0 &&
		q.Commands == (config.QualityCommandsConfig{})
}

func isZeroQualityModeAndFlags(q config.QualityConfig) bool {
	return !q.AutoDetect &&
		q.LanguagePack == "" &&
		q.OwningPathsEnforcement == "" &&
		!q.AutoFixers.Enabled &&
		!q.DisallowBinaryFiles &&
		!q.GuardedManifests.Enabled &&
		!q.RedToGreenOnFix &&
		!q.DisallowTestWeakening &&
		q.CodeQuality.Provider == ""
}

func isZeroQualityLimits(q config.QualityConfig) bool {
	return q.MaxTier0Retries == 0 &&
		q.MaxFilesChanged == 0 &&
		q.MaxDiffLines == 0 &&
		q.MutationMinEfficacy == 0 &&
		q.MutationMinMutants == 0 &&
		q.MutationTimeout == 0 &&
		q.DiffCoverageMin == 0
}

func normalizeOwningEnforcement(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "strict") {
		return "strict"
	}
	return "advisory"
}

func failStep(step int, name string, verdict GateVerdict, code, msg string) *StepOutcome {
	return &StepOutcome{
		Step:    step,
		Name:    name,
		Status:  StepFailed,
		Verdict: verdict,
		Code:    code,
		Message: msg,
	}
}
