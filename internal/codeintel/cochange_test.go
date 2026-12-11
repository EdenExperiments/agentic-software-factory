package codeintel

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/agentspecs"
)

func TestExtractCoChangeContext_EmptyAndNoOverlap(t *testing.T) {
	t.Parallel()

	files, idioms := ExtractCoChangeContext(nil, []CommitRecord{{SHA: "abc1234", Files: []string{"a.go"}}}, 0)
	if files != nil || idioms != nil {
		t.Fatalf("expected nil for empty owning paths, got files=%v idioms=%v", files, idioms)
	}

	files, idioms = ExtractCoChangeContext([]string{"internal/codeintel/**"}, nil, 0)
	if files != nil || idioms != nil {
		t.Fatalf("expected nil for empty commits, got files=%v idioms=%v", files, idioms)
	}

	files, idioms = ExtractCoChangeContext(
		[]string{"internal/codeintel/**"},
		[]CommitRecord{{SHA: "abc1234", Subject: "other", Files: []string{"cmd/main.go"}}},
		0,
	)
	if files != nil || idioms != nil {
		t.Fatalf("expected nil when no commit touches owning paths, got files=%v idioms=%v", files, idioms)
	}
}

func TestExtractCoChangeContext_ThirtyPercentTop5And200Window(t *testing.T) {
	t.Parallel()

	commits := buildThirtyPercentTestCommits()
	coChanged, idioms := ExtractCoChangeContext([]string{"`./internal/codeintel/`"}, commits, 0)
	assertTop5CoChanged(t, coChanged)
	assertRecentCommitIdioms(t, idioms)
}

func buildThirtyPercentTestCommits() []CommitRecord {
	commits := make([]CommitRecord, 0, 220)
	for i := 0; i < 10; i++ {
		commits = append(commits, CommitRecord{
			SHA:     fmt.Sprintf("%07x1234567890", i+1),
			Subject: fmt.Sprintf("feat(codeintel): commit %d with   extra\twhitespace", i),
			Files:   coChangeSampleFilesForCommit(i),
		})
	}
	for i := 0; i < 190; i++ {
		commits = append(commits, CommitRecord{
			SHA:     fmt.Sprintf("%07xaaaa", i+100),
			Subject: "chore: unrelated",
			Files:   []string{"README.md"},
		})
	}
	// Commits 200..219 are outside the 200-commit window and must be ignored.
	for i := 0; i < 20; i++ {
		commits = append(commits, CommitRecord{
			SHA:     fmt.Sprintf("%07xbbbb", i+300),
			Subject: "old commit beyond 200 window",
			Files:   []string{"internal/codeintel/extractor.go", "stale/outside_window.go"},
		})
	}
	return commits
}

func coChangeSampleFilesForCommit(i int) []string {
	touched := []string{
		"internal/codeintel/extractor.go",
		"internal/codeintel/extractor.go",
		"pkg/agentspecs/types.go", // 10/10 = 100%
	}
	thresholds := []struct {
		limit int
		path  string
	}{
		{9, "internal/codeintel/reader.go"},
		{8, "pkg/agentspecs/writer.go"},                    // 80%
		{6, "docs/architecture/execution-and-security.md"}, // 60%
		{5, "pkg/core/ports.go"},                           // 50% (tie #2)
		{5, "cmd/factoryd/main.go"},                        // 50% (tie #1)
		{3, "z/exact_thirty.go"},                           // 30% (capped by top-5)
		{2, "z/below_thirty.go"},                           // 20%
	}
	for _, th := range thresholds {
		if i < th.limit {
			touched = append(touched, th.path)
		}
	}
	return touched
}

func assertTop5CoChanged(t *testing.T, coChanged []agentspecs.CoChangedFile) {
	t.Helper()

	if len(coChanged) != MaxCoChangedFiles {
		t.Fatalf("expected top-%d co-changed files, got %d: %+v", MaxCoChangedFiles, len(coChanged), coChanged)
	}
	wantOrder := []struct {
		path  string
		count int
		freq  float64
	}{
		{path: "pkg/agentspecs/types.go", count: 10, freq: 1.0},
		{path: "pkg/agentspecs/writer.go", count: 8, freq: 0.8},
		{path: "docs/architecture/execution-and-security.md", count: 6, freq: 0.6},
		{path: "cmd/factoryd/main.go", count: 5, freq: 0.5},
		{path: "pkg/core/ports.go", count: 5, freq: 0.5},
	}
	for i, w := range wantOrder {
		got := coChanged[i]
		if got.Path != w.path || got.CommitCount != w.count || math.Abs(got.Frequency-w.freq) > 1e-9 {
			t.Errorf("coChanged[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func assertRecentCommitIdioms(t *testing.T, idioms []agentspecs.CommitIdiom) {
	t.Helper()

	if len(idioms) != MaxCommitIdioms {
		t.Fatalf("expected %d commit idioms, got %d: %+v", MaxCommitIdioms, len(idioms), idioms)
	}
	if idioms[0].SHA != "0000001" {
		t.Errorf("expected 7-char short SHA 0000001, got %q", idioms[0].SHA)
	}
	if idioms[0].Subject != "feat(codeintel): commit 0 with extra whitespace" {
		t.Errorf("unexpected compacted subject: %q", idioms[0].Subject)
	}
	if !strings.Contains(idioms[0].Summary, "(+") || !strings.Contains(idioms[0].Summary, "more)") {
		t.Errorf("expected truncated file summary for >3 files, got %q", idioms[0].Summary)
	}
}

func TestExtractCoChangeContext_ExactThresholdInclusion(t *testing.T) {
	t.Parallel()

	var commits []CommitRecord
	for i := 0; i < 10; i++ {
		files := []string{"pkg/a/main.go"}
		if i < 3 {
			files = append(files, "pkg/b/exact30.go")
		}
		if i < 2 {
			files = append(files, "pkg/b/twenty.go")
		}
		commits = append(commits, CommitRecord{
			SHA:     fmt.Sprintf("deadbe%x", i),
			Subject: fmt.Sprintf("commit %d", i),
			Files:   files,
		})
	}

	coChanged, _ := ExtractCoChangeContext([]string{"pkg/a/**"}, commits, 0)
	if len(coChanged) != 1 || coChanged[0].Path != "pkg/b/exact30.go" || coChanged[0].CommitCount != 3 {
		t.Fatalf("expected only exact 30%% file, got %+v", coChanged)
	}
}

func TestExtractCoChangeContext_EnforcesTokenBudget(t *testing.T) {
	t.Parallel()

	var commits []CommitRecord
	longSubject := strings.Repeat("refactor ", 20) + "日本語テスト"
	for i := 0; i < 4; i++ {
		commits = append(commits, CommitRecord{
			SHA:     fmt.Sprintf("123456%d", i),
			Subject: longSubject,
			Files: []string{
				"internal/codeintel/target.go",
				"very/long/path/" + strings.Repeat("segment_", 35) + "one.go",
				"very/long/path/" + strings.Repeat("segment_", 35) + "two.go",
				"very/long/path/" + strings.Repeat("segment_", 35) + "three.go",
				"very/long/path/" + strings.Repeat("segment_", 35) + "four.go",
				"very/long/path/" + strings.Repeat("segment_", 35) + "five.go",
			},
		})
	}

	// Default cap (500 tokens)
	files, idioms := ExtractCoChangeContext([]string{"internal/codeintel/**"}, commits, 0)
	rendered := renderCoChangeText(files, idioms)
	est := agentspecs.EstimateTokens(rendered)
	if est > agentspecs.DefaultCoChangeTokenCap {
		t.Fatalf("default cap exceeded: est=%d > %d\n%s", est, agentspecs.DefaultCoChangeTokenCap, rendered)
	}
	if len(files) == 0 {
		t.Fatal("expected some co-changed files retained under 500-token cap")
	}

	// Tight custom cap (90 tokens)
	tightFiles, tightIdioms := ExtractCoChangeContext([]string{"internal/codeintel/**"}, commits, 90)
	tightRendered := renderCoChangeText(tightFiles, tightIdioms)
	tightEst := agentspecs.EstimateTokens(tightRendered)
	if tightEst > 90 {
		t.Fatalf("tight cap exceeded: est=%d > 90\n%s", tightEst, tightRendered)
	}

	// Ultra-tight cap where nothing fits (10 tokens) -> returns empty cleanly
	emptyFiles, emptyIdioms := ExtractCoChangeContext([]string{"internal/codeintel/**"}, commits, 10)
	if len(emptyFiles) != 0 || len(emptyIdioms) != 0 {
		t.Fatalf("expected empty output for 10-token cap, got files=%v idioms=%v", emptyFiles, emptyIdioms)
	}
}
