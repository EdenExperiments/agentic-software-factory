package review

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

var addedTestFuncPattern = regexp.MustCompile(`^\+\s*func\s+(Test[A-Za-z0-9_]+)\s*\(`)

// ACEvidence optionally overrides auto-resolved implementation and test mappings for an AC.
type ACEvidence struct {
	Implementation string
	Verification   string
}

// RiskSummary summarizes change_risk tier, score, and triggers for PR rendering.
type RiskSummary struct {
	Tier     string
	Score    int
	Triggers []string
}

// PRBodyInput supplies all deterministic inputs for the full 2-Minute Human Review PR Body.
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
	Verdict              *reviewengine.ReviewVerdict
	WriterUsage          core.LLMUsage
	Model                string
	ModelTier            string
	Attempts             int
	ReviewRounds         int
	SameFamily           bool
	PromptHash           string
	IsDraft              bool
	NeedsAttentionReason string
	Risk                 *RiskSummary
	ACEvidenceMap        map[string]ACEvidence
	AddedTests           []string
	SecretLiterals       []string
}

// RenderPRBody renders the deterministic full 2-Minute Human Review PR Body
// including AC Matrix, Risk Badge, Tier-0/0.5 Receipt (with explicit out-of-scope
// owning_paths callouts), Review Verdict summary/findings, and Cost Breakdown USD,
// redacted through pkg/secretclassifier.
func RenderPRBody(in PRBodyInput) string {
	risk := resolveRiskSummary(in)

	var b strings.Builder
	writeHeader(&b, in)
	writeACMatrix(&b, in)
	writeRiskBadge(&b, risk)
	writeTier0Receipt(&b, in.Gate)
	writeReviewVerdictSection(&b, in)
	writeCostBreakdown(&b, in)

	return redactBody(strings.TrimSpace(b.String()), in.SecretLiterals)
}

// RenderVerdictSummaryMarkdown renders just the Review Verdict summary, decision,
// risk score, and findings table (redacted), suitable for embedding inside existing PR bodies.
func RenderVerdictSummaryMarkdown(verdict reviewengine.ReviewVerdict, roundCount int) string {
	var b strings.Builder
	writeVerdictDetails(&b, verdict, roundCount)
	return redactBody(strings.TrimSpace(b.String()), nil)
}

// RenderCostBreakdownMarkdown renders Writer, Review, and Total USD spend and
// prompt-cache efficiency metrics.
func RenderCostBreakdownMarkdown(writerUsage core.LLMUsage, verdict *reviewengine.ReviewVerdict) string {
	var b strings.Builder
	var reviewUsage reviewengine.UsageSummary
	if verdict != nil {
		reviewUsage = verdict.Usage
	}
	totalUSD := writerUsage.CostUSD + reviewUsage.CostUSD
	fmt.Fprintf(&b, "- **Cost Breakdown (USD):** writer=`$%.4f`, review=`$%.4f`, total=`$%.4f`\n",
		writerUsage.CostUSD, reviewUsage.CostUSD, totalUSD)
	if verdict != nil {
		fmt.Fprintf(&b, "- **Review Tokens:** input=`%d`, cached=`%d`, cache_write=`%d`, output=`%d` (cache_hit=`%.1f%%`)\n",
			reviewUsage.InputTokens, reviewUsage.CachedTokens, reviewUsage.CacheWriteTokens, reviewUsage.OutputTokens,
			reviewUsage.CacheHitRate()*100.0)
	}
	return strings.TrimSpace(b.String())
}

func resolveRiskSummary(in PRBodyInput) RiskSummary {
	if in.Verdict != nil && in.Verdict.Risk.Tier.IsValid() {
		return RiskSummary{
			Tier:     string(in.Verdict.Risk.Tier),
			Score:    in.Verdict.Risk.Score,
			Triggers: slices.Clone(in.Verdict.Risk.Triggers),
		}
	}
	if in.Risk != nil && strings.TrimSpace(in.Risk.Tier) != "" {
		return *in.Risk
	}
	var owning []string
	var label string
	if in.Contract != nil {
		owning = in.Contract.OwningPaths
		label = in.Contract.ChangeLabel
	}
	scored := reviewengine.ScoreChangeRisk(BuildRiskInput(in.Gate, owning, label, config.ReviewConfig{}, nil))
	return RiskSummary{
		Tier:     string(scored.Tier),
		Score:    scored.Score,
		Triggers: scored.Triggers,
	}
}

func writeHeader(b *strings.Builder, in PRBodyInput) {
	if in.IssueNumber > 0 {
		fmt.Fprintf(b, "Closes #%d", in.IssueNumber)
		if title := strings.TrimSpace(in.IssueTitle); title != "" {
			fmt.Fprintf(b, " — %s", sanitizeCell(title))
		}
		b.WriteString("\n\n")
	}
	if in.IsDraft {
		reason := strings.TrimSpace(in.NeedsAttentionReason)
		if reason == "" {
			reason = "Review loop halted without convergence; manual attention required."
		}
		fmt.Fprintf(b, "> [!CAUTION]\n> **Draft PR (`%s`):** %s\n\n", workflow.LabelNeedsAttention, sanitizeCell(reason))
	}
	fmt.Fprintf(b, "- **Task:** `%s` | **Run:** `%s`\n", fallback(in.TaskID, "n/a"), fallback(in.RunID, "n/a"))
	fmt.Fprintf(b, "- **Branch:** `%s` → `%s` (`%s` → `%s`)\n\n",
		fallback(in.Branch, "n/a"),
		fallback(in.BaseBranch, "main"),
		shortSHA(in.BaseSHA),
		shortSHA(in.HeadSHA),
	)
}

func writeACMatrix(b *strings.Builder, in PRBodyInput) {
	b.WriteString("## 1. AC Verification Matrix\n\n")
	b.WriteString("| AC | Requirement | Implementation | Verifying Test / Command |\n")
	b.WriteString("| --- | --- | --- | --- |\n")

	if in.Contract == nil || len(in.Contract.AcceptanceCriteria) == 0 {
		fmt.Fprintf(b, "| — | No acceptance criteria specified | %s | %s |\n\n",
			inferImpl(in.Gate.Diff), inferVerify(in.Gate.Diff, in.AddedTests, nil))
		return
	}

	defImpl := inferImpl(in.Gate.Diff)
	defVerify := inferVerify(in.Gate.Diff, in.AddedTests, in.Contract.Verification)
	for _, ac := range in.Contract.AcceptanceCriteria {
		impl, verify := resolveACEvidenceCells(ac.ID, in.ACEvidenceMap, defImpl, defVerify)
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", sanitizeCell(ac.ID), sanitizeCell(ac.Text), impl, verify)
	}
	b.WriteByte('\n')
}

func resolveACEvidenceCells(id string, m map[string]ACEvidence, defImpl, defVerify string) (string, string) {
	ev, ok := m[id]
	if !ok {
		return defImpl, defVerify
	}
	impl, verify := defImpl, defVerify
	if strings.TrimSpace(ev.Implementation) != "" {
		impl = sanitizeCell(ev.Implementation)
	}
	if strings.TrimSpace(ev.Verification) != "" {
		verify = sanitizeCell(ev.Verification)
	}
	return impl, verify
}

func inferImpl(diff gate.DiffSummary) string {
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

func inferVerify(diff gate.DiffSummary, addedTests, verifyCmds []string) string {
	tests := addedTests
	if len(tests) == 0 {
		tests = extractAddedTests(diff.RawDiff)
	}
	if len(tests) > 0 {
		if len(tests) > 3 {
			return strings.Join(tests[:3], ", ") + fmt.Sprintf(" (+%d more)", len(tests)-3)
		}
		return strings.Join(tests, ", ")
	}
	if len(verifyCmds) > 0 {
		return "`" + sanitizeCell(verifyCmds[0]) + "`"
	}
	return "`go test ./...`"
}

func extractAddedTests(rawDiff string) []string {
	var out []string
	for _, line := range strings.Split(rawDiff, "\n") {
		if m := addedTestFuncPattern.FindStringSubmatch(line); m != nil {
			name := "`" + m[1] + "`"
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

func writeRiskBadge(b *strings.Builder, risk RiskSummary) {
	b.WriteString("## 2. Risk Badge & Triggers\n\n")
	fmt.Fprintf(b, "- **Risk Tier:** `%s` (score `%d/100`)\n", strings.ToUpper(fallback(risk.Tier, "low")), risk.Score)
	if len(risk.Triggers) > 0 {
		fmt.Fprintf(b, "- **Triggers:** %s\n", strings.Join(risk.Triggers, ", "))
	} else {
		b.WriteString("- **Triggers:** none\n")
	}
	b.WriteByte('\n')
}

func writeTier0Receipt(b *strings.Builder, g gate.GateReport) {
	b.WriteString("## 3. Tamper-Proof Tier-0 / Tier-0.5 Receipt\n\n")
	verdict := strings.ToUpper(fallback(string(g.Verdict), "unknown"))
	fmt.Fprintf(b, "- **Verdict:** `%s` | **Diff:** %d file(s), +%d / -%d lines\n",
		verdict, g.Diff.FilesChangedCount, g.Diff.AddedLines, g.Diff.DeletedLines)

	if len(g.Steps) > 0 {
		b.WriteString("\n| Step | Check | Status |\n| --- | --- | --- |\n")
		for _, st := range g.Steps {
			fmt.Fprintf(b, "| %d | `%s` | `%s` |\n", st.Step, sanitizeCell(st.Name), sanitizeCell(string(st.Status)))
		}
		b.WriteByte('\n')
	}
	writeRedToGreen(b, g.RedToGreen)
	writeMutation(b, g.Mutation)
	fmt.Fprintf(b, "- **Offline SAST & Secret Scan:** %d SAST finding(s) (errors=%d, warnings=%d)\n",
		g.SAST.TotalResults, g.SAST.ErrorCount, g.SAST.WarningCount)
	writeOutOfScopeAndTestCallouts(b, g)
	b.WriteByte('\n')
}

func writeRedToGreen(b *strings.Builder, r2g gate.RedToGreenStatus) {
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

func writeMutation(b *strings.Builder, m gate.MutationReport) {
	if !m.Evaluated {
		if m.SkippedReason != "" {
			fmt.Fprintf(b, "- **Mutation (gremlins):** skipped (%s)\n", sanitizeCell(m.SkippedReason))
		}
		return
	}
	fmt.Fprintf(b, "- **Mutation (gremlins):** %.1f%% efficacy (%d killed / %d total, min %d%%)\n",
		m.Efficacy, m.KilledMutants, m.TotalMutants, m.MinEfficacy)
}

func writeOutOfScopeAndTestCallouts(b *strings.Builder, g gate.GateReport) {
	if len(g.OutOfScopeCallouts) > 0 {
		b.WriteString("\n> [!WARNING]\n> **Out-of-Scope `owning_paths` Callouts:**\n")
		for _, c := range g.OutOfScopeCallouts {
			fmt.Fprintf(b, "> - %s\n", strings.TrimSpace(c))
		}
	} else if len(g.OwningPaths.UnlockedOutOfScopeFiles) > 0 {
		fmt.Fprintf(b, "\n> [!WARNING]\n> **Out-of-Scope `owning_paths` Callouts:** %s\n",
			strings.Join(g.OwningPaths.UnlockedOutOfScopeFiles, ", "))
	}
	if len(g.TestChangeCallouts) > 0 {
		b.WriteString("\n> [!NOTE]\n> **`Factory-Test-Change:` Callouts:**\n")
		for _, c := range g.TestChangeCallouts {
			fmt.Fprintf(b, "> - %s\n", strings.TrimSpace(c))
		}
	}
}

func writeReviewVerdictSection(b *strings.Builder, in PRBodyInput) {
	b.WriteString("## 4. Review Verdict & Findings\n\n")
	if in.Verdict == nil {
		b.WriteString("- **Decision:** `skipped` (no Path B review verdict recorded)\n\n")
		return
	}
	writeVerdictDetails(b, *in.Verdict, max(1, in.ReviewRounds))
	b.WriteByte('\n')
}

func writeVerdictDetails(b *strings.Builder, v reviewengine.ReviewVerdict, rounds int) {
	lenses := make([]string, 0, len(v.LensesRun))
	for _, l := range v.LensesRun {
		lenses = append(lenses, string(l))
	}
	lensList := "none"
	if len(lenses) > 0 {
		lensList = strings.Join(lenses, ", ")
	}
	fmt.Fprintf(b, "- **Decision:** `%s` | **Overall Severity:** `%s` | **Risk:** `%s` (`%d/100`)\n",
		v.Decision, v.OverallSeverity, v.Risk.Tier, v.Risk.Score)
	fmt.Fprintf(b, "- **Rounds:** `%d` | **Same Family:** `%s` | **Lenses Run:** %s\n",
		max(0, rounds), strconv.FormatBool(v.SameFamily), lensList)
	if v.NonConverged {
		fmt.Fprintf(b, "- **Convergence:** `NON_CONVERGED` (repeated: %s)\n", formatRepeatedFingerprints(v.RepeatedFingerprints))
	}
	if len(v.Findings) == 0 {
		b.WriteString("- **Findings:** none\n")
		return
	}
	b.WriteString("\n| ID | Type | Lens | Severity | Location | Title | Breaks AC |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, f := range v.Findings {
		loc := fmt.Sprintf("`%s:%d`", sanitizeCell(f.File), f.Line)
		ac := "no"
		if f.BreaksAC {
			ac = "yes (`" + sanitizeCell(f.ACID) + "`)"
		}
		fmt.Fprintf(b, "| `%s` | `%s` | `%s` | `%s` | %s | %s | %s |\n",
			sanitizeCell(f.ID), sanitizeCell(string(f.FindingType)), sanitizeCell(string(f.Lens)),
			sanitizeCell(string(f.Severity)), loc, sanitizeCell(f.Title), ac)
	}
}

func formatRepeatedFingerprints(fps []string) string {
	formatted := make([]string, 0, len(fps))
	for _, fp := range fps {
		if trimmed := sanitizeCell(fp); trimmed != "" {
			formatted = append(formatted, "`"+trimmed+"`")
		}
	}
	if len(formatted) == 0 {
		return "none"
	}
	return strings.Join(formatted, ", ")
}

func writeCostBreakdown(b *strings.Builder, in PRBodyInput) {
	b.WriteString("## 5. Cost Breakdown USD\n\n")
	attempts := max(1, in.Attempts)
	hitPct, writeRatio := computeCacheMetrics(in.WriterUsage)
	fmt.Fprintf(b, "- **Writer:** model=`%s`, tier=`%s`, attempts=`%d`, prompt_hash=`%s`\n",
		fallback(in.Model, "standard"), fallback(in.ModelTier, "standard"), attempts, shortSHA(in.PromptHash))
	fmt.Fprintf(b, "- **Writer Tokens:** input=`%d`, output=`%d`, cache_read=`%d`, cache_write=`%d` (hit=`%.1f%%`, cache_write_ratio=`%.2f`)\n",
		in.WriterUsage.InputTokens, in.WriterUsage.OutputTokens, in.WriterUsage.CacheReadTokens, in.WriterUsage.CacheWriteTokens,
		hitPct, writeRatio)
	b.WriteString(RenderCostBreakdownMarkdown(in.WriterUsage, in.Verdict))
	b.WriteByte('\n')
}

func computeCacheMetrics(u core.LLMUsage) (hitPct, writeRatio float64) {
	denom := max(0, u.InputTokens) + max(0, u.CacheReadTokens) + max(0, u.CacheWriteTokens)
	if denom == 0 {
		return 0, 0
	}
	return (float64(max(0, u.CacheReadTokens)) / float64(denom)) * 100.0,
		float64(max(0, u.CacheWriteTokens)) / float64(denom)
}

func shortSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if trimmed == "" {
		return "n/a"
	}
	if len(trimmed) > 7 {
		return trimmed[:7]
	}
	return trimmed
}

func fallback(s, def string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return def
	}
	return trimmed
}

func sanitizeCell(s string) string {
	cleaned := secretclassifier.NeutralizeEngineMarkers(s)
	cleaned = strings.ReplaceAll(cleaned, "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "|", "\\|")
	return strings.TrimSpace(cleaned)
}

func redactBody(raw string, literals []string) string {
	c := secretclassifier.New()
	for idx, lit := range literals {
		if strings.TrimSpace(lit) != "" {
			c.RegisterLiteral(fmt.Sprintf("pr_lit_%d", idx), lit)
		}
	}
	return c.Redact(raw)
}
