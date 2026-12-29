package factory

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

var addedGoTestFuncPattern = regexp.MustCompile(`^\+\s*func\s+(Test[A-Za-z0-9_]+)\s*\(`)

// RiskAssessment summarizes deterministic change_risk tier, score, and triggers.
type RiskAssessment struct {
	Tier     string
	Score    int
	Triggers []string
}

// ACEvidence optionally overrides auto-resolved implementation and test mappings for an AC.
type ACEvidence struct {
	Implementation string
	Verification   string
}

// PRBodyInput provides all deterministic inputs used to render the Slice-2 Ready PR Body.
type PRBodyInput struct {
	TaskID               string
	RunID                string
	Repo                 string
	IssueNumber          int64
	IssueTitle           string
	Branch               string
	BaseBranch           string
	BaseSHA              string
	HeadSHA              string
	Contract             *workflow.TaskContract
	Gate                 gate.GateReport
	Evidence             *EvidenceReceiptMeta
	Usage                core.LLMUsage
	Model                string
	ModelTier            string
	Attempts             int
	ReviewRounds         int
	SameFamily           bool
	PromptHash           string
	Risk                 *RiskAssessment
	ACEvidenceMap        map[string]ACEvidence
	AddedTests           []string
	SecretLiterals       []string
	Verdict              *reviewengine.ReviewVerdict
	IsDraft              bool
	NeedsAttentionReason string
}

// ComputeDeterministicRisk computes a 0..100 change_risk tier and trigger list
// from diff size, sensitive paths, and gate reports.
func ComputeDeterministicRisk(diff gate.DiffSummary, owningPaths []string, changeLabel string) RiskAssessment {
	score := 10
	var triggers []string

	score += scoreSizeRisk(diff, &triggers)
	score += scorePathRisk(diff.ChangedFiles, &triggers)
	score += scoreLabelAndScopeRisk(diff, owningPaths, changeLabel, &triggers)

	if score > 100 {
		score = 100
	}
	tier := tierFromRiskScore(score)
	if len(triggers) == 0 {
		triggers = append(triggers, "baseline_bounded_diff")
	}
	return RiskAssessment{
		Tier:     tier,
		Score:    score,
		Triggers: triggers,
	}
}

func scoreSizeRisk(diff gate.DiffSummary, triggers *[]string) int {
	delta := 0
	if diff.FilesChangedCount >= 10 {
		delta += 25
		*triggers = append(*triggers, fmt.Sprintf("files_changed:%d", diff.FilesChangedCount))
	} else if diff.FilesChangedCount >= 4 {
		delta += 10
	}
	if diff.TotalDiffLines >= 500 {
		delta += 25
		*triggers = append(*triggers, fmt.Sprintf("diff_lines:%d", diff.TotalDiffLines))
	} else if diff.TotalDiffLines >= 150 {
		delta += 10
	}
	return delta
}

func scorePathRisk(changedFiles []string, triggers *[]string) int {
	delta := 0
	for _, f := range changedFiles {
		lower := strings.ToLower(f)
		switch {
		case strings.Contains(lower, "migration") || strings.HasSuffix(lower, ".sql"):
			delta += 25
			appendUniqueTrigger(triggers, "schema_or_migration:"+f)
		case strings.Contains(lower, "auth") || strings.Contains(lower, "security") || strings.Contains(lower, "secret"):
			delta += 20
			appendUniqueTrigger(triggers, "sensitive_path:"+f)
		case strings.HasPrefix(lower, "pkg/core/"):
			delta += 10
			appendUniqueTrigger(triggers, "core_domain:"+f)
		}
	}
	return min(delta, 45)
}

func scoreLabelAndScopeRisk(diff gate.DiffSummary, owningPaths []string, changeLabel string, triggers *[]string) int {
	delta := 0
	if strings.EqualFold(strings.TrimSpace(changeLabel), "change:docs") && diff.FilesChangedCount <= 2 {
		return 0
	}
	if len(diff.ChangedTier0Packages) > 0 {
		delta += 10
		*triggers = append(*triggers, "tier0_pure_pkg")
	}
	if len(owningPaths) > 0 {
		cls := workflow.ClassifyTouchedPaths(owningPaths, diff.ChangedFiles)
		if len(cls.OutOfScope) > 0 {
			delta += 15
			*triggers = append(*triggers, fmt.Sprintf("out_of_scope_files:%d", len(cls.OutOfScope)))
		}
	}
	return delta
}

func appendUniqueTrigger(triggers *[]string, val string) {
	if !slices.Contains(*triggers, val) {
		*triggers = append(*triggers, val)
	}
}

func tierFromRiskScore(score int) string {
	switch {
	case score >= 80:
		return "critical"
	case score >= 55:
		return "high"
	case score >= 30:
		return "medium"
	default:
		return "low"
	}
}

// BuildPRBody renders the deterministic 2-Minute Human Review Slice-2 Ready PR Body
// and redacts any secret literals via pkg/secretclassifier before returning.
func BuildPRBody(in PRBodyInput) string {
	risk := resolveBodyRisk(in)

	var b strings.Builder
	writePRHeader(&b, in)
	writeACMatrixSection(&b, in)
	writeRiskBadgeSection(&b, risk)
	writeTier0ReceiptSection(&b, in.Gate, in.Evidence)
	writeCostReceiptSection(&b, in)

	return redactPRBody(strings.TrimSpace(b.String()), in.SecretLiterals)
}

func resolveBodyRisk(in PRBodyInput) RiskAssessment {
	if in.Risk != nil && strings.TrimSpace(in.Risk.Tier) != "" {
		return *in.Risk
	}
	var owning []string
	var label string
	if in.Contract != nil {
		owning = in.Contract.OwningPaths
		label = in.Contract.ChangeLabel
	}
	return ComputeDeterministicRisk(in.Gate.Diff, owning, label)
}

func writePRHeader(b *strings.Builder, in PRBodyInput) {
	if in.IssueNumber > 0 {
		fmt.Fprintf(b, "Closes #%d", in.IssueNumber)
		if title := strings.TrimSpace(in.IssueTitle); title != "" {
			fmt.Fprintf(b, " — %s", sanitizeTableCell(title))
		}
		b.WriteString("\n\n")
	}
	if in.IsDraft {
		reason := strings.TrimSpace(in.NeedsAttentionReason)
		if reason == "" {
			reason = "Review loop halted without convergence; manual attention required."
		}
		fmt.Fprintf(b, "> [!CAUTION]\n> **Draft PR (`%s`):** %s\n\n", workflow.LabelNeedsAttention, sanitizeTableCell(reason))
	}
	fmt.Fprintf(b, "- **Task:** `%s` | **Run:** `%s`\n", fallbackVal(in.TaskID, "n/a"), fallbackVal(in.RunID, "n/a"))
	fmt.Fprintf(b, "- **Branch:** `%s` → `%s` (`%s` → `%s`)\n\n",
		fallbackVal(in.Branch, "n/a"),
		fallbackVal(in.BaseBranch, "main"),
		shortSHALabel(in.BaseSHA),
		shortSHALabel(in.HeadSHA),
	)
}

func writeACMatrixSection(b *strings.Builder, in PRBodyInput) {
	b.WriteString("## 1. AC Verification Matrix\n\n")
	b.WriteString("| AC | Requirement | Implementation | Verifying Test / Command |\n")
	b.WriteString("| --- | --- | --- | --- |\n")

	if in.Contract == nil || len(in.Contract.AcceptanceCriteria) == 0 {
		b.WriteString("| — | No acceptance criteria specified | " + inferImplCell(in.Gate.Diff) + " | " + inferVerifyCell(in.Gate.Diff, in.AddedTests, nil) + " |\n\n")
		return
	}

	defaultImpl := inferImplCell(in.Gate.Diff)
	defaultTest := inferVerifyCell(in.Gate.Diff, in.AddedTests, in.Contract.Verification)
	for _, ac := range in.Contract.AcceptanceCriteria {
		impl := defaultImpl
		verify := defaultTest
		if ev, ok := in.ACEvidenceMap[ac.ID]; ok {
			if strings.TrimSpace(ev.Implementation) != "" {
				impl = sanitizeTableCell(ev.Implementation)
			}
			if strings.TrimSpace(ev.Verification) != "" {
				verify = sanitizeTableCell(ev.Verification)
			}
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n",
			sanitizeTableCell(ac.ID),
			sanitizeTableCell(ac.Text),
			impl,
			verify,
		)
	}
	b.WriteByte('\n')
}

func inferImplCell(diff gate.DiffSummary) string {
	var prod []string
	for _, f := range diff.ExistingChangedFiles {
		if !strings.HasSuffix(f, "_test.go") {
			prod = append(prod, "`"+f+"`")
		}
	}
	if len(prod) == 0 {
		for _, f := range diff.ChangedFiles {
			prod = append(prod, "`"+f+"`")
		}
	}
	if len(prod) == 0 {
		return "—"
	}
	if len(prod) > 3 {
		return strings.Join(prod[:3], ", ") + fmt.Sprintf(" (+%d more)", len(prod)-3)
	}
	return strings.Join(prod, ", ")
}

func inferVerifyCell(diff gate.DiffSummary, addedTests, verifyCmds []string) string {
	tests := addedTests
	if len(tests) == 0 {
		tests = extractAddedTestNames(diff.RawDiff)
	}
	if len(tests) > 0 {
		if len(tests) > 3 {
			return strings.Join(tests[:3], ", ") + fmt.Sprintf(" (+%d more)", len(tests)-3)
		}
		return strings.Join(tests, ", ")
	}
	var testFiles []string
	for _, f := range diff.ExistingChangedFiles {
		if strings.HasSuffix(f, "_test.go") {
			testFiles = append(testFiles, "`"+f+"`")
		}
	}
	if len(testFiles) > 0 {
		if len(testFiles) > 2 {
			return strings.Join(testFiles[:2], ", ") + fmt.Sprintf(" (+%d more)", len(testFiles)-2)
		}
		return strings.Join(testFiles, ", ")
	}
	if len(verifyCmds) > 0 {
		return "`" + sanitizeTableCell(verifyCmds[0]) + "`"
	}
	return "`go test ./...`"
}

func extractAddedTestNames(rawDiff string) []string {
	if strings.TrimSpace(rawDiff) == "" {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, line := range strings.Split(rawDiff, "\n") {
		if m := addedGoTestFuncPattern.FindStringSubmatch(line); m != nil {
			name := "`" + m[1] + "`"
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				out = append(out, name)
			}
		}
	}
	return out
}

func writeRiskBadgeSection(b *strings.Builder, risk RiskAssessment) {
	b.WriteString("## 2. Risk Badge & Triggers\n\n")
	fmt.Fprintf(b, "- **Risk Tier:** `%s` (score `%d/100`)\n", strings.ToUpper(fallbackVal(risk.Tier, "low")), risk.Score)
	if len(risk.Triggers) > 0 {
		fmt.Fprintf(b, "- **Triggers:** %s\n", strings.Join(risk.Triggers, ", "))
	} else {
		b.WriteString("- **Triggers:** none\n")
	}
	b.WriteByte('\n')
}

func writeTier0ReceiptSection(b *strings.Builder, g gate.GateReport, ev *EvidenceReceiptMeta) {
	b.WriteString("## 3. Tamper-Proof Tier-0 / Tier-0.5 Receipt\n\n")
	verdict := strings.ToUpper(fallbackVal(string(g.Verdict), "unknown"))
	fmt.Fprintf(b, "- **Verdict:** `%s` | **Diff:** %d file(s), +%d / -%d lines\n",
		verdict, g.Diff.FilesChangedCount, g.Diff.AddedLines, g.Diff.DeletedLines)

	writeGateStepsSummary(b, g)
	writeRedToGreenReceipt(b, g.RedToGreen)
	writeMutationReceipt(b, g.Mutation)
	writeSASTReceipt(b, g.SAST)
	writeEvidenceReceiptLine(b, ev)
	writeScopeAndTestCallouts(b, g)
	b.WriteByte('\n')
}

func writeEvidenceReceiptLine(b *strings.Builder, ev *EvidenceReceiptMeta) {
	if ev == nil {
		return
	}
	name := fallbackVal(ev.ArtifactName, "evidence-receipt.dsse.json")
	if ev.UnsignedLocal {
		fmt.Fprintf(b, "- **Evidence Receipt:** `%s` (`unsigned_local` dev mode, sha256=`%s`, rejected by strict `reviewctl verify`)\n",
			sanitizeTableCell(name), sanitizeTableCell(ev.Digest))
		return
	}
	fmt.Fprintf(b, "- **Signed Evidence Receipt:** `%s` (kid=`%s`, sha256=`%s`, verify via `reviewctl verify`)\n",
		sanitizeTableCell(name), sanitizeTableCell(ev.KeyID), sanitizeTableCell(ev.Digest))
}

func writeGateStepsSummary(b *strings.Builder, g gate.GateReport) {
	if len(g.Steps) == 0 {
		return
	}
	b.WriteString("\n| Step | Check | Status |\n| --- | --- | --- |\n")
	for _, st := range g.Steps {
		fmt.Fprintf(b, "| %d | `%s` | `%s` |\n", st.Step, sanitizeTableCell(st.Name), sanitizeTableCell(string(st.Status)))
	}
	b.WriteByte('\n')
}

func writeRedToGreenReceipt(b *strings.Builder, r2g gate.RedToGreenStatus) {
	if !r2g.Evaluated {
		return
	}
	switch {
	case r2g.RedToGreenVerified:
		b.WriteString("- **Badge:** Verified Red→Green Reproduction\n")
	case r2g.CompileErrorAdvisory:
		b.WriteString("- **Red→Green:** Advisory (new test helper did not compile against base_sha)\n")
	case r2g.AlreadyPassingOnBase:
		b.WriteString("- **Red→Green:** FAILED (regression test already passed on base_sha)\n")
	}
}

func writeMutationReceipt(b *strings.Builder, m gate.MutationReport) {
	if !m.Evaluated {
		if m.SkippedReason != "" {
			fmt.Fprintf(b, "- **Mutation (gremlins):** skipped (%s)\n", sanitizeTableCell(m.SkippedReason))
		}
		return
	}
	fmt.Fprintf(b, "- **Mutation (gremlins):** %.1f%% efficacy (%d killed / %d total, min %d%%)\n",
		m.Efficacy, m.KilledMutants, m.TotalMutants, m.MinEfficacy)
}

func writeSASTReceipt(b *strings.Builder, sast gate.SARIFSummary) {
	fmt.Fprintf(b, "- **Offline SAST & Secret Scan:** %d SAST finding(s) (errors=%d, warnings=%d)\n",
		sast.TotalResults, sast.ErrorCount, sast.WarningCount)
}

func writeScopeAndTestCallouts(b *strings.Builder, g gate.GateReport) {
	if len(g.OutOfScopeCallouts) > 0 {
		b.WriteString("\n> [!WARNING]\n> **Out-of-Scope `owning_paths` Callouts:**\n")
		for _, c := range g.OutOfScopeCallouts {
			fmt.Fprintf(b, "> - %s\n", secretclassifier.NeutralizeEngineMarkers(strings.TrimSpace(c)))
		}
	} else if len(g.OwningPaths.UnlockedOutOfScopeFiles) > 0 {
		fmt.Fprintf(b, "\n> [!WARNING]\n> **Out-of-Scope `owning_paths`:** %s\n",
			secretclassifier.NeutralizeEngineMarkers(strings.Join(g.OwningPaths.UnlockedOutOfScopeFiles, ", ")))
	}

	reasons := collectTestChangeCallouts(g)
	if len(reasons) > 0 {
		b.WriteString("\n> [!NOTE]\n> **`Factory-Test-Change:` Callouts:**\n")
		for _, r := range reasons {
			fmt.Fprintf(b, "> - %s\n", strings.TrimSpace(r))
		}
	}
}

func collectTestChangeCallouts(g gate.GateReport) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, item := range g.TestChangeCallouts {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			if _, ok := seen[trimmed]; !ok {
				seen[trimmed] = struct{}{}
				out = append(out, trimmed)
			}
		}
	}
	for _, reason := range g.TestIntegrity.TestChangeReasons {
		formatted := "Factory-Test-Change: " + strings.TrimSpace(reason)
		if _, ok := seen[formatted]; !ok {
			seen[formatted] = struct{}{}
			out = append(out, formatted)
		}
	}
	return out
}

func writeCostReceiptSection(b *strings.Builder, in PRBodyInput) {
	b.WriteString("## 4. Review & Cost Receipt\n\n")
	attempts := max(1, in.Attempts)
	rounds := max(0, in.ReviewRounds)
	hitPct, writeRatio := computeCacheMetrics(in.Usage)

	reviewMode := "Direct Mode (local Tier-0/0.5 converged)"
	if rounds > 0 {
		reviewMode = fmt.Sprintf("%d review round(s), same_family=%s", rounds, strconv.FormatBool(in.SameFamily))
	}
	fmt.Fprintf(b, "- **Review Status:** %s\n", reviewMode)
	fmt.Fprintf(b, "- **Writer:** model=`%s`, tier=`%s`, attempts=`%d`, prompt_hash=`%s`\n",
		fallbackVal(in.Model, "standard"),
		fallbackVal(in.ModelTier, "standard"),
		attempts,
		shortSHALabel(in.PromptHash),
	)
	fmt.Fprintf(b, "- **Tokens:** input=`%d`, output=`%d`, cache_read=`%d`, cache_write=`%d`\n",
		in.Usage.InputTokens, in.Usage.OutputTokens, in.Usage.CacheReadTokens, in.Usage.CacheWriteTokens)
	fmt.Fprintf(b, "- **Prompt Cache:** hit=`%.1f%%`, cache_write_ratio=`%.2f` | **Total Cost:** `$%.4f`\n",
		hitPct, writeRatio, in.Usage.CostUSD)
	if in.Verdict != nil {
		b.WriteByte('\n')
		b.WriteString(factoryreview.RenderCostBreakdownMarkdown(in.Usage, in.Verdict))
		b.WriteString("\n\n")
		b.WriteString(factoryreview.RenderVerdictSummaryMarkdown(*in.Verdict, max(1, rounds)))
		b.WriteByte('\n')
	}
}

func computeCacheMetrics(u core.LLMUsage) (hitPct, writeRatio float64) {
	denom := max(0, u.InputTokens) + max(0, u.CacheReadTokens) + max(0, u.CacheWriteTokens)
	if denom == 0 {
		return 0, 0
	}
	hitPct = (float64(max(0, u.CacheReadTokens)) / float64(denom)) * 100.0
	writeRatio = float64(max(0, u.CacheWriteTokens)) / float64(denom)
	return hitPct, writeRatio
}

func shortSHALabel(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if trimmed == "" {
		return "n/a"
	}
	if len(trimmed) > 7 {
		return trimmed[:7]
	}
	return trimmed
}

func fallbackVal(s, def string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return def
	}
	return trimmed
}

func sanitizeTableCell(s string) string {
	cleaned := secretclassifier.NeutralizeEngineMarkers(s)
	cleaned = strings.ReplaceAll(cleaned, "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "|", "\\|")
	return strings.TrimSpace(cleaned)
}

func redactPRBody(raw string, literals []string) string {
	c := secretclassifier.New()
	for idx, lit := range literals {
		if strings.TrimSpace(lit) != "" {
			c.RegisterLiteral(fmt.Sprintf("pr_lit_%d", idx), lit)
		}
	}
	return c.Redact(raw)
}
