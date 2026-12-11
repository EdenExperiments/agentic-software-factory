package codeintel

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// DefaultMaxHistoryCommits bounds the commit window scanned for co-change analysis.
	DefaultMaxHistoryCommits = 200

	// MinCoChangeFrequency is the minimum co-change ratio (>= 30%) required for inclusion.
	MinCoChangeFrequency = 0.30

	// MaxCoChangedFiles caps the number of returned co-changed file hints.
	MaxCoChangedFiles = 5

	// MaxCommitIdioms caps the number of recent commit convention examples.
	MaxCommitIdioms = 2

	maxIdiomSubjectLen = 100
	maxIdiomFilesShown = 3
)

// ExtractCoChangeContext computes $0 git co-change signals and 1-2 recent commit
// idioms across up to DefaultMaxHistoryCommits (200) commits for owningPaths,
// enforcing tokenCap (defaulting to agentspecs.DefaultCoChangeTokenCap = 500).
func ExtractCoChangeContext(
	owningPaths []string,
	commits []CommitRecord,
	tokenCap int,
) ([]agentspecs.CoChangedFile, []agentspecs.CommitIdiom) {
	normOwning := normalizeOwningPatterns(owningPaths)
	if len(normOwning) == 0 || len(commits) == 0 {
		return nil, nil
	}

	budgetLimit := tokenCap
	if budgetLimit <= 0 {
		budgetLimit = agentspecs.DefaultCoChangeTokenCap
	}

	limit := min(len(commits), DefaultMaxHistoryCommits)
	coChangeCounts := make(map[string]int)
	var idioms []agentspecs.CommitIdiom
	baseTouches := 0

	for _, commit := range commits[:limit] {
		uniqueFiles := normalizeCommitFiles(commit.Files)
		touchesOwning, otherFiles := partitionCommitFiles(normOwning, uniqueFiles)
		if !touchesOwning {
			continue
		}
		baseTouches++
		for _, other := range otherFiles {
			coChangeCounts[other]++
		}
		if len(idioms) < MaxCommitIdioms {
			if idiom, ok := buildCommitIdiom(commit, uniqueFiles); ok {
				idioms = append(idioms, idiom)
			}
		}
	}

	if baseTouches == 0 {
		return nil, nil
	}

	coChanged := selectTopCoChanged(coChangeCounts, baseTouches)
	return packCoChangeBudget(coChanged, idioms, budgetLimit)
}

func normalizeOwningPatterns(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, pat := range raw {
		if norm := workflow.NormalizeOwningPath(pat); norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func normalizeCommitFiles(rawFiles []string) []string {
	if len(rawFiles) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawFiles))
	out := make([]string, 0, len(rawFiles))
	for _, raw := range rawFiles {
		norm := workflow.NormalizeOwningPath(raw)
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func partitionCommitFiles(owningPatterns, uniqueFiles []string) (bool, []string) {
	touchesOwning := false
	var others []string
	for _, filePath := range uniqueFiles {
		if matchesAnyOwningPattern(owningPatterns, filePath) {
			touchesOwning = true
			continue
		}
		others = append(others, filePath)
	}
	return touchesOwning, others
}

func matchesAnyOwningPattern(patterns []string, filePath string) bool {
	for _, pat := range patterns {
		if workflow.MatchesOwningPath(pat, filePath) {
			return true
		}
	}
	return false
}

func selectTopCoChanged(counts map[string]int, baseTouches int) []agentspecs.CoChangedFile {
	if len(counts) == 0 || baseTouches <= 0 {
		return nil
	}
	var qualified []agentspecs.CoChangedFile
	for filePath, count := range counts {
		if count*100 < baseTouches*30 {
			continue
		}
		qualified = append(qualified, agentspecs.CoChangedFile{
			Path:        filePath,
			Frequency:   float64(count) / float64(baseTouches),
			CommitCount: count,
		})
	}
	slices.SortFunc(qualified, func(a, b agentspecs.CoChangedFile) int {
		if c := cmp.Compare(b.CommitCount, a.CommitCount); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(qualified) > MaxCoChangedFiles {
		qualified = qualified[:MaxCoChangedFiles]
	}
	return qualified
}

func buildCommitIdiom(commit CommitRecord, uniqueFiles []string) (agentspecs.CommitIdiom, bool) {
	sha := shortCommitSHA(commit.SHA)
	subject := compactSingleLine(commit.Subject, maxIdiomSubjectLen)
	if sha == "" && subject == "" {
		return agentspecs.CommitIdiom{}, false
	}
	summary := summarizeCommitFiles(uniqueFiles)
	return agentspecs.CommitIdiom{
		SHA:     sha,
		Subject: subject,
		Summary: summary,
	}, true
}

func shortCommitSHA(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 7 {
		return trimmed[:7]
	}
	return trimmed
}

func compactSingleLine(raw string, maxChars int) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	joined := strings.Join(fields, " ")
	if maxChars > 3 && len(joined) > maxChars {
		cut := maxChars - 3
		for cut > 0 && !utf8.RuneStart(joined[cut]) {
			cut--
		}
		return strings.TrimSpace(joined[:cut]) + "..."
	}
	return joined
}

func summarizeCommitFiles(files []string) string {
	if len(files) == 0 {
		return ""
	}
	if len(files) <= maxIdiomFilesShown {
		return "files: " + strings.Join(files, ", ")
	}
	shown := strings.Join(files[:maxIdiomFilesShown], ", ")
	return fmt.Sprintf("files: %s (+%d more)", shown, len(files)-maxIdiomFilesShown)
}

func packCoChangeBudget(
	files []agentspecs.CoChangedFile,
	idioms []agentspecs.CommitIdiom,
	budgetLimit int,
) ([]agentspecs.CoChangedFile, []agentspecs.CommitIdiom) {
	keptFiles := slices.Clone(files)
	keptIdioms := slices.Clone(idioms)
	if withinCoChangeBudget(keptFiles, keptIdioms, budgetLimit) {
		return keptFiles, keptIdioms
	}

	for i := range keptIdioms {
		keptIdioms[i].Summary = ""
		keptIdioms[i].Subject = compactSingleLine(keptIdioms[i].Subject, 64)
	}
	if withinCoChangeBudget(keptFiles, keptIdioms, budgetLimit) {
		return keptFiles, keptIdioms
	}

	for !withinCoChangeBudget(keptFiles, keptIdioms, budgetLimit) {
		if len(keptIdioms) > 1 {
			keptIdioms = keptIdioms[:len(keptIdioms)-1]
			continue
		}
		if len(keptFiles) > 0 {
			keptFiles = keptFiles[:len(keptFiles)-1]
			continue
		}
		if len(keptIdioms) > 0 {
			keptIdioms = keptIdioms[:len(keptIdioms)-1]
			continue
		}
		break
	}
	return keptFiles, keptIdioms
}

func withinCoChangeBudget(files []agentspecs.CoChangedFile, idioms []agentspecs.CommitIdiom, budgetLimit int) bool {
	rendered := renderCoChangeText(files, idioms)
	if rendered == "" {
		return true
	}
	return agentspecs.EstimateTokens(rendered) <= budgetLimit
}

// renderCoChangeText mirrors pkg/agentspecs.renderCoChangeSection so token budget
// checks match the downstream prompt packer byte-for-byte.
func renderCoChangeText(files []agentspecs.CoChangedFile, idioms []agentspecs.CommitIdiom) string {
	if len(files) == 0 && len(idioms) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Git History Context (Co-Changed Files & Commit Idioms)")
	for _, cf := range files {
		pct := int(math.Round(cf.Frequency * 100))
		fmt.Fprintf(&b, "\n- Co-changed: `%s` (%d%%, %d commits)",
			strings.TrimSpace(cf.Path),
			pct,
			cf.CommitCount,
		)
	}
	for _, ci := range idioms {
		fmt.Fprintf(&b, "\n- Commit `%s`: %s",
			strings.TrimSpace(ci.SHA),
			strings.TrimSpace(ci.Subject),
		)
		if sum := strings.TrimSpace(ci.Summary); sum != "" {
			fmt.Fprintf(&b, " — %s", sum)
		}
	}
	return b.String()
}
