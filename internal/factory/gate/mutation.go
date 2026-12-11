package gate

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const defaultMutationTimeout = 120 * time.Second

var (
	gremlinsKilledRe     = regexp.MustCompile(`(?i)\bkilled\s*[:=]\s*(\d+)`)
	gremlinsLivedRe      = regexp.MustCompile(`(?i)\blived\s*[:=]\s*(\d+)`)
	gremlinsTimedOutRe   = regexp.MustCompile(`(?i)\btimed[\s_-]*out\s*[:=]\s*(\d+)`)
	gremlinsNotCoveredRe = regexp.MustCompile(`(?i)\bnot[\s_-]*covered\s*[:=]\s*(\d+)`)
	gremlinsEfficacyRe   = regexp.MustCompile(`(?i)(?:test\s+)?efficacy\s*[:=]\s*(\d+(?:\.\d+)?)\s*%?`)
	gremlinsSurvivorRe   = regexp.MustCompile(`(?i)^(?:LIVED|TIMED[\s_-]*OUT|NOT[\s_-]*COVERED)\s+(?:(\S+)\s+at\s+)?([^\s:]+):(\d+)`)
)

// EvaluateStep7Mutation runs Step 7: Tier-0-scoped gremlins mutation testing on
// changed pkg/... packages when risk tier is medium/high/critical and mutation_min_efficacy > 0.
func EvaluateStep7Mutation(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
) (MutationReport, StepOutcome, error) {
	cfg := effectiveQualityConfig(req.Config)
	report := MutationReport{
		MinEfficacy: cfg.MutationMinEfficacy,
		MinMutants:  cfg.MutationMinMutants,
	}

	if reason := mutationSkipReason(req, diff, cfg, pack); reason != "" {
		report.SkippedReason = reason
		report.Passed = true
		return report, StepOutcome{
			Step:    7,
			Name:    "mutation",
			Status:  StepSkipped,
			Message: "mutation skipped: " + reason,
		}, nil
	}
	if runner == nil {
		return report, StepOutcome{}, errors.New("gate command runner is required for step 7")
	}

	args, err := buildMutationCommandArgs(cfg, diff)
	if err != nil {
		return report, *failStep(7, "mutation", VerdictTerminalPolicy, "gate_invalid_mutation_command", err.Error()), nil
	}

	report.Evaluated = true
	report.Packages = slicesClone(diff.ChangedTier0Packages)

	spec := newGateCommandSpec("mutation", req, args, nil)
	spec.Timeout = resolveMutationTimeout(cfg)
	res, err := runner.Run(ctx, spec)
	if err != nil {
		return report, StepOutcome{}, err
	}

	mutReport, outcome := evaluateMutationResult(req, res, report, cfg)
	return mutReport, outcome, nil
}

func mutationSkipReason(req GateRequest, diff DiffSummary, cfg config.QualityConfig, pack string) string {
	if !IsGoLanguagePack(pack) {
		return "non_go"
	}
	if cfg.MutationMinEfficacy <= 0 || strings.TrimSpace(cfg.Commands.Mutation) == "" {
		return "disabled"
	}
	if !isMutationRiskTier(req.RiskTier) {
		return "low_risk"
	}
	if len(diff.ChangedTier0Packages) == 0 {
		return "no_tier0_pkg_changes"
	}
	return ""
}

func isMutationRiskTier(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "medium", "high", "critical":
		return true
	default:
		return false
	}
}

func resolveMutationTimeout(cfg config.QualityConfig) time.Duration {
	if d := cfg.MutationTimeout.Std(); d > 0 {
		return d
	}
	return defaultMutationTimeout
}

func buildMutationCommandArgs(cfg config.QualityConfig, diff DiffSummary) ([]string, error) {
	tmpl := strings.TrimSpace(cfg.Commands.Mutation)
	hasChangedPkgsToken := strings.Contains(tmpl, "{{changed_pkgs}}")
	args, err := expandCommandTemplate(tmpl, templateVars{
		BaseSHA:      diff.BaseSHA,
		HeadSHA:      diff.HeadSHA,
		ChangedPkgs:  diff.ChangedTier0Packages,
		ChangedFiles: diff.ChangedGoFiles,
	})
	if err != nil {
		return nil, err
	}
	if !hasChangedPkgsToken && !hasExplicitPackageTarget(args) {
		args = append(args, diff.ChangedTier0Packages...)
	}
	return args, nil
}

func hasExplicitPackageTarget(args []string) bool {
	for _, a := range args {
		if a == "./..." || strings.HasPrefix(a, "./pkg") {
			return true
		}
	}
	return false
}

func evaluateMutationResult(
	req GateRequest,
	res GateCommandResult,
	report MutationReport,
	cfg config.QualityConfig,
) (MutationReport, StepOutcome) {
	combined := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	parsedAny := parseGremlinsOutput(combined, &report)

	if !parsedAny && res.ExitCode != 0 {
		return report, *failStep(7, "mutation", VerdictDeterministicGate, "gate_mutation_failed",
			redactReportText("gremlins failed:\n"+combined, req.SecretLiterals))
	}

	if report.TotalMutants == 0 {
		report.Passed = true
		report.SkippedReason = "zero_mutants"
		return report, StepOutcome{
			Step:    7,
			Name:    "mutation",
			Status:  StepPassed,
			Message: "0 mutants generated in changed Tier-0 packages",
		}
	}

	if cfg.MutationMinMutants > 0 && report.TotalMutants < cfg.MutationMinMutants {
		report.Passed = true
		return report, StepOutcome{
			Step:   7,
			Name:   "mutation",
			Status: StepPassed,
			Message: fmt.Sprintf("generated %d mutant(s) below mutation_min_mutants=%d; efficacy floor waived",
				report.TotalMutants, cfg.MutationMinMutants),
		}
	}

	if report.Efficacy < float64(cfg.MutationMinEfficacy) {
		return report, *failStep(7, "mutation", VerdictDeterministicGate, "gate_mutation_efficacy_below_floor",
			fmt.Sprintf("Tier-0 mutation efficacy %.2f%% is below minimum %d%% (%d/%d killed)",
				report.Efficacy, cfg.MutationMinEfficacy, report.KilledMutants, report.TotalMutants))
	}

	if res.ExitCode != 0 {
		return report, *failStep(7, "mutation", VerdictDeterministicGate, "gate_mutation_failed",
			redactReportText("gremlins failed:\n"+combined, req.SecretLiterals))
	}

	report.Passed = true
	return report, StepOutcome{
		Step:   7,
		Name:   "mutation",
		Status: StepPassed,
	}
}

func parseGremlinsOutput(output string, report *MutationReport) bool {
	if output == "" {
		return false
	}
	parsedAny := parseGremlinsCounters(output, report)
	parseGremlinsSurvivors(output, report)
	computeGremlinsTotals(output, report, parsedAny)
	return parsedAny
}

func parseGremlinsCounters(output string, report *MutationReport) bool {
	parsed := false
	if n, ok := extractRegexInt(gremlinsKilledRe, output); ok {
		report.KilledMutants = n
		parsed = true
	}
	if n, ok := extractRegexInt(gremlinsLivedRe, output); ok {
		report.LivedMutants = n
		parsed = true
	}
	if n, ok := extractRegexInt(gremlinsTimedOutRe, output); ok {
		report.TimedOutMutants = n
		parsed = true
	}
	if n, ok := extractRegexInt(gremlinsNotCoveredRe, output); ok {
		report.NotCoveredMutants = n
		parsed = true
	}
	return parsed
}

func computeGremlinsTotals(output string, report *MutationReport, parsedCounters bool) {
	covered := report.KilledMutants + report.LivedMutants + report.TimedOutMutants
	if covered > 0 {
		report.TotalMutants = covered
	} else {
		report.TotalMutants = report.NotCoveredMutants
	}

	if m := gremlinsEfficacyRe.FindStringSubmatch(output); len(m) == 2 {
		if val, err := strconv.ParseFloat(m[1], 64); err == nil {
			report.Efficacy = val
			return
		}
	}
	if parsedCounters && covered > 0 {
		report.Efficacy = float64(report.KilledMutants) * 100.0 / float64(covered)
	}
}

func parseGremlinsSurvivors(output string, report *MutationReport) {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		m := gremlinsSurvivorRe.FindStringSubmatch(trimmed)
		if len(m) != 4 {
			continue
		}
		lineNum, _ := strconv.Atoi(m[3])
		status := strings.ToLower(strings.Fields(trimmed)[0])
		report.Survivors = append(report.Survivors, MutationSurvivor{
			File:    normalizeRepoPath(m[2]),
			Line:    lineNum,
			Mutator: strings.TrimSpace(m[1]),
			Status:  status,
		})
	}
}

func extractRegexInt(re *regexp.Regexp, s string) (int, bool) {
	m := re.FindStringSubmatch(s)
	if len(m) != 2 {
		return 0, false
	}
	v, err := strconv.Atoi(m[1])
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}
