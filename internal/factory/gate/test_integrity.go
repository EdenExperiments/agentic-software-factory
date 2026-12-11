package gate

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strings"
)

var (
	skipCallRe  = regexp.MustCompile(`(?:\b[tbf]\.(?:Skip|Skipf|SkipNow)\s*\(|\.(?:skip)\s*\(|pytest\.mark\.skip|@unittest\.skip|#\[ignore\b)`)
	assertRe    = regexp.MustCompile(`(?:\b[tbf]\.(?:Fatal|Fatalf|Error|Errorf|Fail|FailNow)\s*\(|\b(?:assert|require)\.[A-Za-z0-9_]+\s*\(|\bexpect\s*\(|\bassert(?:Equal|NotEqual|True|False|Raises|In|NotIn|IsNone|IsNotNone)?\s*\(|\bassert_(?:eq|ne)!\s*\(|\bassert!\s*\()`)
	fixExpectRe = regexp.MustCompile(`(?:^\s*(?:want|expected|wantErr|expect)[A-Za-z0-9_]*\s*:|^\s*if\s+.*(?:!=|==).*\b(?:want|expected|err)\b)`)
)

// EvaluateStep8TestIntegrity runs Step 8: detects deleted Test* functions, deleted
// assertions, added t.Skip/.skip calls, and (on change:fix) modified test assertions.
// Justified edits carrying a non-empty Factory-Test-Change: <reason> trailer pass
// with EscalateTestIntegrityLens=true and populated TestChangeCallouts.
func EvaluateStep8TestIntegrity(
	ctx context.Context,
	req GateRequest,
	diff DiffSummary,
) (TestIntegrityReport, StepOutcome, error) {
	cfg := effectiveQualityConfig(req.Config)
	if !cfg.DisallowTestWeakening {
		return TestIntegrityReport{}, StepOutcome{
			Step:    8,
			Name:    "test_integrity",
			Status:  StepSkipped,
			Message: "disallow_test_weakening is false",
		}, nil
	}

	report := TestIntegrityReport{Evaluated: true}
	isFix := isChangeFixLabel(req.ChangeLabel)

	if err := inspectDeletedAndWeakenedGoTestAST(ctx, req, diff, &report); err != nil {
		return report, StepOutcome{}, err
	}
	inspectTestDiffHunks(diff.RawDiff, isFix, &report)

	reasons := collectTestChangeReasons(diff.Commits)
	if len(reasons) > 0 {
		report.HasJustificationTrailer = true
		report.TestChangeReasons = reasons
	}

	if !hasTestIntegrityFindings(report) {
		return report, StepOutcome{
			Step:   8,
			Name:   "test_integrity",
			Status: StepPassed,
		}, nil
	}

	if !report.HasJustificationTrailer {
		return report, *failStep(8, "test_integrity", VerdictDeterministicGate, "gate_test_weakening",
			buildTestWeakeningMessage(report)), nil
	}

	report.EscalateTestIntegrityLens = true
	report.TestChangeCallouts = buildTestChangeCallouts(report)
	return report, StepOutcome{
		Step:    8,
		Name:    "test_integrity",
		Status:  StepPassed,
		Message: "test changes justified via Factory-Test-Change trailer; escalating to Test Integrity lens",
	}, nil
}

func inspectDeletedAndWeakenedGoTestAST(
	ctx context.Context,
	req GateRequest,
	diff DiffSummary,
	report *TestIntegrityReport,
) error {
	candidates := collectChangedGoTestCandidates(diff)
	for _, filePath := range candidates {
		baseSrc, baseExists, err := readGitBlobAtRef(ctx, req.RepoDir, diff.BaseSHA, filePath)
		if err != nil {
			return err
		}
		if !baseExists {
			continue
		}
		headSrc, headExists, err := readGitBlobAtRef(ctx, req.RepoDir, diff.HeadSHA, filePath)
		if err != nil {
			return err
		}
		compareGoTestFileAST(filePath, baseSrc, headSrc, headExists, report)
	}
	return nil
}

func collectChangedGoTestCandidates(diff DiffSummary) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, p := range diff.ChangedFiles {
		if strings.HasSuffix(p, "_test.go") {
			appendUniquePath(&out, seen, p)
		}
	}
	slices.Sort(out)
	return out
}

func compareGoTestFileAST(
	filePath string,
	baseSrc, headSrc []byte,
	headExists bool,
	report *TestIntegrityReport,
) {
	baseFuncs := extractGoTestFuncNames(filePath, baseSrc)
	if len(baseFuncs) == 0 {
		return
	}
	if !headExists {
		for _, fn := range baseFuncs {
			report.DeletedTests = append(report.DeletedTests, filePath+":"+fn)
		}
		return
	}
	headFuncs := extractGoTestFuncNames(filePath, headSrc)
	headSet := make(map[string]struct{}, len(headFuncs))
	for _, fn := range headFuncs {
		headSet[fn] = struct{}{}
	}
	for _, fn := range baseFuncs {
		if _, ok := headSet[fn]; !ok {
			report.DeletedTests = append(report.DeletedTests, filePath+":"+fn)
		}
	}
}

func extractGoTestFuncNames(filePath string, src []byte) []string {
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, filePath, src, parser.SkipObjectResolution)
	if err != nil || fileAST == nil {
		return nil
	}
	var names []string
	for _, decl := range fileAST.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil {
			continue
		}
		if isGoTestFuncName(fn.Name.Name) {
			names = append(names, fn.Name.Name)
		}
	}
	return names
}

func isGoTestFuncName(name string) bool {
	return strings.HasPrefix(name, "Test") ||
		strings.HasPrefix(name, "Fuzz") ||
		strings.HasPrefix(name, "Benchmark")
}

type testHunkState struct {
	file              string
	newLine           int
	oldLine           int
	inHunk            bool
	isTest            bool
	removedAssertions []TestFinding
	removedFixExpects []TestFinding
	addedAssertionCnt int
}

func inspectTestDiffHunks(rawDiff string, isFix bool, report *TestIntegrityReport) {
	if strings.TrimSpace(rawDiff) == "" {
		return
	}
	var st testHunkState
	flush := func() {
		flushTestHunk(&st, isFix, report)
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(rawDiff, "\r\n", "\n"), "\n") {
		if nextFile, handled := parseTestDiffHeader(rawLine); handled {
			flush()
			st = testHunkState{
				file:   nextFile,
				isTest: isTestFilePath(nextFile),
			}
			continue
		}
		if oldStart, newStart, ok := parseHunkLineRanges(rawLine); ok {
			flush()
			st.oldLine = oldStart
			st.newLine = newStart
			st.inHunk = true
			continue
		}
		if !st.inHunk || !st.isTest {
			continue
		}
		processTestHunkLine(rawLine, &st, isFix, report)
	}
	flush()
}

func parseTestDiffHeader(line string) (string, bool) {
	if strings.HasPrefix(line, "diff --git ") {
		return "", true
	}
	if strings.HasPrefix(line, "--- ") {
		target := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		if target != "/dev/null" {
			return normalizeRepoPath(strings.TrimPrefix(target, "a/")), true
		}
		return "", true
	}
	if strings.HasPrefix(line, "+++ ") {
		target := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		if target != "/dev/null" {
			return normalizeRepoPath(strings.TrimPrefix(target, "b/")), true
		}
		return "", true
	}
	return "", false
}

func parseHunkLineRanges(line string) (int, int, bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, false
	}
	newStart, ok := parseHunkNewStart(line)
	if !ok {
		return 0, 0, false
	}
	_, afterMinus, ok := strings.Cut(line, "-")
	if !ok {
		return 1, newStart, true
	}
	span, _, ok := strings.Cut(afterMinus, " ")
	if !ok {
		return 1, newStart, true
	}
	oldStr, _, _ := strings.Cut(span, ",")
	oldStart := 1
	for i := 0; i < len(oldStr); i++ {
		if oldStr[i] < '0' || oldStr[i] > '9' {
			return 1, newStart, true
		}
	}
	if oldStr != "" {
		var parsed int
		_, _ = fmt.Sscanf(oldStr, "%d", &parsed)
		oldStart = parsed
	}
	return oldStart, newStart, true
}

func processTestHunkLine(rawLine string, st *testHunkState, isFix bool, report *TestIntegrityReport) {
	switch {
	case strings.HasPrefix(rawLine, "+"):
		content := rawLine[1:]
		if skipCallRe.MatchString(content) {
			report.AddedSkips = append(report.AddedSkips, TestFinding{
				File:   st.file,
				Line:   st.newLine,
				Detail: strings.TrimSpace(content),
			})
		}
		if assertRe.MatchString(content) {
			st.addedAssertionCnt++
		}
		st.newLine++
	case strings.HasPrefix(rawLine, "-"):
		content := rawLine[1:]
		if assertRe.MatchString(content) {
			st.removedAssertions = append(st.removedAssertions, TestFinding{
				File:   st.file,
				Line:   st.oldLine,
				Detail: strings.TrimSpace(content),
			})
		} else if isFix && fixExpectRe.MatchString(content) {
			st.removedFixExpects = append(st.removedFixExpects, TestFinding{
				File:   st.file,
				Line:   st.oldLine,
				Detail: strings.TrimSpace(content),
			})
		}
		st.oldLine++
	case strings.HasPrefix(rawLine, `\`):
	default:
		st.oldLine++
		st.newLine++
	}
}

func flushTestHunk(st *testHunkState, isFix bool, report *TestIntegrityReport) {
	if !st.inHunk || !st.isTest {
		st.removedAssertions = nil
		st.removedFixExpects = nil
		st.addedAssertionCnt = 0
		return
	}
	if len(st.removedAssertions) > st.addedAssertionCnt {
		excess := st.removedAssertions[st.addedAssertionCnt:]
		report.DeletedAssertions = append(report.DeletedAssertions, excess...)
	}
	if isFix {
		// On change:fix, any modification to existing assertions or expectations is flagged.
		if len(st.removedAssertions) > 0 {
			kept := min(len(st.removedAssertions), st.addedAssertionCnt)
			report.ModifiedAssertionsOnFix = append(report.ModifiedAssertionsOnFix, st.removedAssertions[:kept]...)
		}
		report.ModifiedAssertionsOnFix = append(report.ModifiedAssertionsOnFix, st.removedFixExpects...)
	}
	st.removedAssertions = nil
	st.removedFixExpects = nil
	st.addedAssertionCnt = 0
}

func isTestFilePath(relPath string) bool {
	if relPath == "" {
		return false
	}
	base := path.Base(relPath)
	if strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_test.rs") {
		return true
	}
	if strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return true
	}
	return strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")
}

func collectTestChangeReasons(commits []CommitInfo) []string {
	seen := make(map[string]struct{})
	var reasons []string
	for _, c := range commits {
		for _, r := range c.TestChangeReasons {
			trimmed := strings.TrimSpace(r)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			reasons = append(reasons, trimmed)
		}
	}
	return reasons
}

func hasTestIntegrityFindings(r TestIntegrityReport) bool {
	return len(r.DeletedTests) > 0 ||
		len(r.DeletedAssertions) > 0 ||
		len(r.AddedSkips) > 0 ||
		len(r.ModifiedAssertionsOnFix) > 0
}

func buildTestWeakeningMessage(r TestIntegrityReport) string {
	var parts []string
	if len(r.DeletedTests) > 0 {
		parts = append(parts, fmt.Sprintf("deleted tests: %s", strings.Join(r.DeletedTests, ", ")))
	}
	if len(r.DeletedAssertions) > 0 {
		parts = append(parts, fmt.Sprintf("%d deleted assertion(s) (first at %s:%d)",
			len(r.DeletedAssertions), r.DeletedAssertions[0].File, r.DeletedAssertions[0].Line))
	}
	if len(r.AddedSkips) > 0 {
		parts = append(parts, fmt.Sprintf("%d added test skip(s) (first at %s:%d)",
			len(r.AddedSkips), r.AddedSkips[0].File, r.AddedSkips[0].Line))
	}
	if len(r.ModifiedAssertionsOnFix) > 0 {
		parts = append(parts, fmt.Sprintf("%d modified test assertion(s) on change:fix (first at %s:%d)",
			len(r.ModifiedAssertionsOnFix), r.ModifiedAssertionsOnFix[0].File, r.ModifiedAssertionsOnFix[0].Line))
	}
	return fmt.Sprintf("test weakening detected without Factory-Test-Change trailer (%s)", strings.Join(parts, "; "))
}

func buildTestChangeCallouts(r TestIntegrityReport) []string {
	var callouts []string
	for _, reason := range r.TestChangeReasons {
		callouts = append(callouts, fmt.Sprintf("Factory-Test-Change: %s", reason))
	}
	if len(r.DeletedTests) > 0 {
		callouts = append(callouts, fmt.Sprintf("Deleted tests: %s", strings.Join(r.DeletedTests, ", ")))
	}
	if len(r.AddedSkips) > 0 {
		callouts = append(callouts, fmt.Sprintf("Added test skips: %d", len(r.AddedSkips)))
	}
	if len(r.DeletedAssertions) > 0 {
		callouts = append(callouts, fmt.Sprintf("Deleted assertions: %d", len(r.DeletedAssertions)))
	}
	if len(r.ModifiedAssertionsOnFix) > 0 {
		callouts = append(callouts, fmt.Sprintf("Modified existing assertions on change:fix: %d", len(r.ModifiedAssertionsOnFix)))
	}
	return callouts
}
