package reviewservice

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

var unifiedHunkRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseDiffRightLines extracts all valid RIGHT-side line numbers per normalized
// repository-relative path from a unified git diff.
func ParseDiffRightLines(unifiedDiff string) map[string]map[int]bool {
	result := make(map[string]map[int]bool)
	if strings.TrimSpace(unifiedDiff) == "" {
		return result
	}

	var (
		curFile  string
		inHunk   bool
		rightPos int
	)

	normalized := strings.ReplaceAll(unifiedDiff, "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if nextFile, handled := consumeDiffHeaderLine(line); handled {
			curFile = nextFile
			inHunk = false
			continue
		}
		if start, ok := parseHunkStart(line); ok {
			rightPos = start
			inHunk = curFile != ""
			continue
		}
		if !inHunk || curFile == "" {
			continue
		}
		rightPos = consumeHunkBodyLine(result, curFile, line, rightPos)
	}
	return result
}

func consumeDiffHeaderLine(line string) (string, bool) {
	if strings.HasPrefix(line, "diff --git ") {
		return "", true
	}
	if strings.HasPrefix(line, "+++ ") {
		raw := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		if raw == "/dev/null" {
			return "", true
		}
		raw = strings.TrimPrefix(raw, "b/")
		return normalizeRelPath(raw), true
	}
	return "", false
}

func parseHunkStart(line string) (int, bool) {
	m := unifiedHunkRE.FindStringSubmatch(line)
	if len(m) < 2 {
		return 0, false
	}
	start, err := strconv.Atoi(m[1])
	if err != nil || start < 0 {
		return 0, false
	}
	return start, true
}

func consumeHunkBodyLine(result map[string]map[int]bool, curFile, line string, rightPos int) int {
	if line == "" || strings.HasPrefix(line, `\`) || strings.HasPrefix(line, "-") {
		return rightPos
	}
	if strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ") {
		if result[curFile] == nil {
			result[curFile] = make(map[int]bool)
		}
		result[curFile][rightPos] = true
		return rightPos + 1
	}
	return rightPos
}

// PartitionInlineComments separates findings that can be placed inline on valid
// RIGHT-side diff lines from findings that must be folded into the review summary.
func PartitionInlineComments(unifiedDiff string, findings []reviewengine.Finding) ([]forge.InlineComment, []reviewengine.Finding) {
	rightLines := ParseDiffRightLines(unifiedDiff)
	var (
		inline []forge.InlineComment
		folded []reviewengine.Finding
	)
	for _, f := range findings {
		cleanPath := normalizeRelPath(f.File)
		if canPlaceInline(rightLines, cleanPath, f.Line) {
			inline = append(inline, forge.InlineComment{
				Path: cleanPath,
				Line: f.Line,
				Side: "RIGHT",
				Body: FormatInlineFindingBody(f),
			})
			continue
		}
		folded = append(folded, f)
	}
	return inline, folded
}

func canPlaceInline(rightLines map[string]map[int]bool, cleanPath string, line int) bool {
	if cleanPath == "" || line <= 0 {
		return false
	}
	fileLines := rightLines[cleanPath]
	if len(fileLines) == 0 {
		return false
	}
	return fileLines[line]
}

// FormatInlineFindingBody formats a single structured finding for an inline PR review comment.
func FormatInlineFindingBody(f reviewengine.Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**[%s | %s] %s**", strings.ToUpper(string(f.Severity)), f.Lens, strings.TrimSpace(f.Title))
	if f.BreaksAC && strings.TrimSpace(f.ACID) != "" {
		fmt.Fprintf(&b, " (breaks `%s`)", strings.TrimSpace(f.ACID))
	}
	if f.Fingerprint != "" {
		fmt.Fprintf(&b, "\nFingerprint: `%s`", strings.TrimSpace(f.Fingerprint))
	}
	if f.FindingType == reviewengine.FindingTypeOmission {
		b.WriteString("\nType: `omission`")
	}
	if strings.TrimSpace(f.Evidence) != "" {
		fmt.Fprintf(&b, "\n\n%s", strings.TrimSpace(f.Evidence))
	}
	if strings.TrimSpace(f.SuggestedFix) != "" {
		fmt.Fprintf(&b, "\n\nSuggested fix: %s", strings.TrimSpace(f.SuggestedFix))
	}
	return b.String()
}

// FoldFindingsIntoSummary appends unplaceable or 422-rejected findings cleanly into the summary body.
func FoldFindingsIntoSummary(summaryBody string, findings []reviewengine.Finding) string {
	if len(findings) == 0 {
		return summaryBody
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(summaryBody, "\n"))
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString("### Additional Findings (Outside Diff / 422 Fallback)\n")
	for _, f := range findings {
		loc := normalizeRelPath(f.File)
		if loc == "" {
			loc = strings.TrimSpace(f.File)
		}
		if f.Line > 0 {
			fmt.Fprintf(&b, "- **`%s:%d`** — %s\n", loc, f.Line, singleLineSummary(f))
		} else {
			fmt.Fprintf(&b, "- **`%s`** — %s\n", loc, singleLineSummary(f))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// FoldInlineCommentsIntoSummary folds rejected forge.InlineComment entries into the review body on HTTP 422.
func FoldInlineCommentsIntoSummary(summaryBody string, comments []forge.InlineComment) string {
	if len(comments) == 0 {
		return summaryBody
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(summaryBody, "\n"))
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString("### Inline Findings (422 Fallback)\n")
	for _, cm := range comments {
		fmt.Fprintf(&b, "- **`%s:%d`**:\n%s\n", cm.Path, cm.Line, strings.TrimSpace(cm.Body))
	}
	return strings.TrimRight(b.String(), "\n")
}

func singleLineSummary(f reviewengine.Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s | %s] %s", strings.ToUpper(string(f.Severity)), f.Lens, strings.TrimSpace(f.Title))
	if f.Fingerprint != "" {
		fmt.Fprintf(&b, " (`%s`)", strings.TrimSpace(f.Fingerprint))
	}
	if strings.TrimSpace(f.Evidence) != "" {
		fmt.Fprintf(&b, " — %s", strings.ReplaceAll(strings.TrimSpace(f.Evidence), "\n", " "))
	}
	return b.String()
}

func normalizeRelPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return ""
	}
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return ""
		}
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}
