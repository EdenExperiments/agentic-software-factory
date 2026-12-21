package reviewengine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// NormalizeSendBackLevel parses and validates review.send_back.level (defaults to high if empty).
func NormalizeSendBackLevel(raw string) (Severity, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return SeverityHigh, nil
	}
	sev, err := ParseSeverity(s)
	if err != nil || sev == SeverityNone {
		return "", fmt.Errorf("invalid send_back.level %q: must be low, medium, high, or critical", raw)
	}
	return sev, nil
}

// ApplySeverityFloors returns a copy of findings with repo review.concerns severity
// floors applied (concerns only raise severity, never lower it). Findings with
// breaks_ac == true are floored at SeverityHigh if lower.
func ApplySeverityFloors(findings []Finding, concerns []config.ReviewConcernConfig) []Finding {
	out := make([]Finding, len(findings))
	for i, f := range findings {
		updated := f
		if updated.BreaksAC && !updated.Severity.AtLeast(SeverityHigh) {
			updated.Severity = SeverityHigh
		}
		normFile := workflow.NormalizeOwningPath(updated.File)
		for _, c := range concerns {
			if normFile == "" || !fileMatchesAny(normFile, c.Paths) {
				continue
			}
			minSev, err := ParseSeverity(c.MinSeverity)
			if err != nil || minSev == SeverityNone {
				continue
			}
			updated.Severity = MaxSeverity(updated.Severity, minSev)
		}
		out[i] = updated
	}
	return out
}

// HasBreaksAC reports whether any finding breaks an acceptance criterion.
func HasBreaksAC(findings []Finding) bool {
	for _, f := range findings {
		if f.BreaksAC {
			return true
		}
	}
	return false
}

// ComputeOverallSeverity deterministically computes the overall review severity:
//   - Returns SeverityNone if there are no findings.
//   - Raises matching findings via review.concerns (never lowers).
//   - Floors overall severity at SeverityHigh when any finding has breaks_ac == true.
func ComputeOverallSeverity(findings []Finding, concerns []config.ReviewConcernConfig) Severity {
	if len(findings) == 0 {
		return SeverityNone
	}
	floored := ApplySeverityFloors(findings, concerns)
	overall := SeverityNone
	for _, f := range floored {
		overall = MaxSeverity(overall, f.Severity)
	}
	if HasBreaksAC(floored) {
		overall = MaxSeverity(overall, SeverityHigh)
	}
	return overall
}

// ComputeDecision deterministically maps overall_severity and send_back.level
// to approve vs send_back. It never defers to LLM discretion.
func ComputeDecision(overall, sendBackLevel Severity) Decision {
	if overall == SeverityNone || !overall.IsValid() {
		return DecisionApprove
	}
	if !sendBackLevel.IsValid() || sendBackLevel == SeverityNone {
		sendBackLevel = SeverityHigh
	}
	if overall.AtLeast(sendBackLevel) {
		return DecisionSendBack
	}
	return DecisionApprove
}

// ProviderFamily extracts the lowercased provider family prefix from a canonical
// model ref (e.g. "anthropic/claude-sonnet-4-6" -> "anthropic").
func ProviderFamily(modelOrProvider string) string {
	s := strings.ToLower(strings.TrimSpace(modelOrProvider))
	if s == "" {
		return ""
	}
	if prov, _, ok := strings.Cut(s, "/"); ok {
		return strings.TrimSpace(prov)
	}
	return s
}

// ComputeSameFamily reports whether writer and critic share the same provider family.
// Missing/empty provider info conservatively returns true (single-provider mode).
func ComputeSameFamily(writerModelOrProvider, criticModelOrProvider string) bool {
	wf := ProviderFamily(writerModelOrProvider)
	cf := ProviderFamily(criticModelOrProvider)
	if wf == "" || cf == "" {
		return true
	}
	return wf == cf
}

// ResolveCriticModel selects the Critic model and computes same_family:
//   - If altCriticModel is configured on a second provider family different from
//     writerModel, auto-selects cross-family Critic (same_family: false).
//   - Else if primaryCriticModel is available (or configuredProviders is empty),
//     uses primaryCriticModel and derives same_family from provider prefixes.
//   - Otherwise falls back to writerModel (same_family: true).
func ResolveCriticModel(
	writerModel string,
	primaryCriticModel string,
	altCriticModel string,
	configuredProviders map[string]bool,
) (model string, sameFamily bool) {
	writerFam := ProviderFamily(writerModel)
	alt := strings.TrimSpace(altCriticModel)
	if alt != "" && isProviderEnabled(ProviderFamily(alt), configuredProviders) {
		if writerFam != "" && ProviderFamily(alt) != writerFam {
			return alt, false
		}
	}

	primary := strings.TrimSpace(primaryCriticModel)
	if primary != "" && isProviderEnabled(ProviderFamily(primary), configuredProviders) {
		return primary, ComputeSameFamily(writerModel, primary)
	}

	if alt != "" && isProviderEnabled(ProviderFamily(alt), configuredProviders) {
		return alt, ComputeSameFamily(writerModel, alt)
	}

	return strings.TrimSpace(writerModel), true
}

func isProviderEnabled(provider string, configured map[string]bool) bool {
	if provider == "" {
		return false
	}
	if len(configured) == 0 {
		return true
	}
	return configured[provider]
}

// CanonicalFindingKey returns the Round >= 2 non-convergence key:
// (lens, normalized_file, normalized_rule_or_symbol).
func CanonicalFindingKey(f Finding) string {
	normFile := workflow.NormalizeOwningPath(f.File)
	if normFile == "" {
		normFile = strings.ToLower(strings.TrimSpace(f.File))
	}
	rule := normalizeRuleOrSymbol(f)
	return fmt.Sprintf("%s|%s|%s", strings.ToLower(string(f.Lens)), normFile, rule)
}

func normalizeRuleOrSymbol(f Finding) string {
	if sym := strings.TrimSpace(f.Symbol); sym != "" {
		return strings.ToLower(sym)
	}
	fp := strings.TrimSpace(f.Fingerprint)
	if prefix, _, ok := strings.Cut(fp, ":"); ok && strings.TrimSpace(prefix) != "" {
		return strings.ToLower(strings.TrimSpace(prefix))
	}
	return strings.ToLower(strings.Join(strings.Fields(f.Title), "-"))
}

// DetectNonConvergence compares Round >= 2 current findings against prior round
// findings using both exact fingerprint reuse and canonical
// (lens, file, normalized_rule_or_symbol) matching.
func DetectNonConvergence(prior, current []Finding) ([]string, bool) {
	if len(prior) == 0 || len(current) == 0 {
		return nil, false
	}
	priorFP := make(map[string]bool, len(prior))
	priorCanon := make(map[string]string, len(prior))
	for _, p := range prior {
		if fp := strings.TrimSpace(p.Fingerprint); fp != "" {
			priorFP[fp] = true
		}
		priorCanon[CanonicalFindingKey(p)] = p.Fingerprint
	}

	var repeated []string
	for _, c := range current {
		fp := strings.TrimSpace(c.Fingerprint)
		if fp != "" && priorFP[fp] {
			repeated = append(repeated, fp)
			continue
		}
		if matchedFP, ok := priorCanon[CanonicalFindingKey(c)]; ok {
			if matchedFP != "" {
				repeated = append(repeated, matchedFP)
			} else {
				repeated = append(repeated, CanonicalFindingKey(c))
			}
		}
	}
	if len(repeated) == 0 {
		return nil, false
	}
	slices.Sort(repeated)
	repeated = slices.Compact(repeated)
	return repeated, true
}

// VerdictInput supplies the deterministic inputs for BuildVerdict.
type VerdictInput struct {
	IdempotencyKey string
	Mode           ReviewMode
	Risk           RiskScore
	SendBackLevel  Severity
	Concerns       []config.ReviewConcernConfig
	SameFamily     bool
	LensesRun      []Lens
	Findings       []Finding
	PriorFindings  []Finding
	Usage          UsageSummary
}

// BuildVerdict constructs a validated ReviewVerdict using 100% deterministic
// severity floor, decision, and non-convergence rules.
func BuildVerdict(in VerdictInput) (ReviewVerdict, error) {
	floored := ApplySeverityFloors(in.Findings, in.Concerns)
	overall := ComputeOverallSeverity(floored, in.Concerns)
	sendBack := in.SendBackLevel
	if sendBack == "" {
		sendBack = SeverityHigh
	}
	decision := ComputeDecision(overall, sendBack)
	repeated, nonConverged := DetectNonConvergence(in.PriorFindings, floored)

	verdict := ReviewVerdict{
		SchemaVersion:        SchemaVersion,
		IdempotencyKey:       strings.TrimSpace(in.IdempotencyKey),
		Mode:                 in.Mode,
		Risk:                 in.Risk,
		OverallSeverity:      overall,
		Decision:             decision,
		SameFamily:           in.SameFamily,
		LensesRun:            slices.Clone(in.LensesRun),
		Findings:             floored,
		Usage:                in.Usage,
		RepeatedFingerprints: repeated,
		NonConverged:         nonConverged,
	}
	if verdict.Findings == nil {
		verdict.Findings = []Finding{}
	}
	if verdict.LensesRun == nil {
		verdict.LensesRun = []Lens{}
	}
	if err := verdict.Validate(); err != nil {
		return ReviewVerdict{}, err
	}
	return verdict, nil
}
