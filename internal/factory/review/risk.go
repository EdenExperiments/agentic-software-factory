package review

import (
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

// BuildRiskInput maps a Tier-0/0.5 GateReport, task contract metadata, and repo
// ReviewConfig onto the pure Tier-0 reviewengine.RiskInput used for deterministic
// change_risk scoring and 6-lens activation.
func BuildRiskInput(
	report gate.GateReport,
	owningPaths []string,
	changeLabel string,
	reviewCfg config.ReviewConfig,
	touchedFiles []string,
) reviewengine.RiskInput {
	files := collectRiskFiles(report.Diff, touchedFiles)
	outOfScope := collectOutOfScopeFiles(report, owningPaths, files)
	testWeakened := isTestWeakened(report)
	crossPkg := len(report.Diff.ChangedGoPackages) > 1 || hasMultipleDirs(files)

	return reviewengine.RiskInput{
		FilesChanged:            files,
		DiffLines:               report.Diff.TotalDiffLines,
		SchemaMigrationEdits:    hasSchemaOrMigrationFile(files),
		Concerns:                reviewCfg.Concerns,
		SASTFindingsCount:       report.SAST.TotalResults,
		MutationEfficacyDelta:   computeMutationDelta(report.Mutation),
		CrossPackageDiff:        crossPkg,
		ChangeLabel:             strings.TrimSpace(changeLabel),
		TestWeakeningFlag:       testWeakened,
		UnlockedOutOfScopePaths: outOfScope,
		SkipLLMOnLowRisk:        reviewCfg.SkipLLMOnLowRisk,
	}
}

func hasSchemaOrMigrationFile(files []string) bool {
	for _, f := range files {
		lower := strings.ToLower(f)
		if strings.Contains(lower, "migration") || strings.HasSuffix(lower, ".sql") {
			return true
		}
	}
	return false
}

func collectRiskFiles(diff gate.DiffSummary, touchedFiles []string) []string {
	var out []string
	appendUnique := func(items []string) {
		for _, item := range items {
			norm := workflow.NormalizeOwningPath(item)
			if norm == "" {
				norm = strings.TrimSpace(item)
			}
			if norm != "" && !slices.Contains(out, norm) {
				out = append(out, norm)
			}
		}
	}
	appendUnique(diff.ChangedFiles)
	appendUnique(touchedFiles)
	slices.Sort(out)
	return out
}

func collectOutOfScopeFiles(report gate.GateReport, owningPaths, files []string) []string {
	if len(report.OwningPaths.UnlockedOutOfScopeFiles) > 0 {
		out := slices.Clone(report.OwningPaths.UnlockedOutOfScopeFiles)
		slices.Sort(out)
		return slices.Compact(out)
	}
	if len(owningPaths) == 0 || len(files) == 0 {
		return nil
	}
	cls := workflow.ClassifyTouchedPaths(owningPaths, files)
	if len(cls.OutOfScope) == 0 {
		return nil
	}
	out := slices.Clone(cls.OutOfScope)
	slices.Sort(out)
	return slices.Compact(out)
}

func isTestWeakened(report gate.GateReport) bool {
	if report.EscalateTestIntegrityLens {
		return true
	}
	ti := report.TestIntegrity
	return len(ti.DeletedTests) > 0 ||
		len(ti.DeletedAssertions) > 0 ||
		len(ti.AddedSkips) > 0 ||
		len(ti.ModifiedAssertionsOnFix) > 0 ||
		ti.HasJustificationTrailer
}

func computeMutationDelta(m gate.MutationReport) int {
	if !m.Evaluated || m.MinEfficacy <= 0 {
		return 0
	}
	return int(m.Efficacy) - m.MinEfficacy
}

func hasMultipleDirs(files []string) bool {
	first := ""
	for _, f := range files {
		dir := f
		if idx := strings.LastIndex(f, "/"); idx >= 0 {
			dir = f[:idx]
		} else {
			dir = "."
		}
		if first == "" {
			first = dir
			continue
		}
		if dir != first {
			return true
		}
	}
	return false
}
