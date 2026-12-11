package agentruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMirrorGitHistory_RecentCommitsLogAndFiles(t *testing.T) {
	t.Parallel()

	mirrorDir, c2, c3 := setupHistoryMirrorFixture(t)
	hist, err := NewMirrorGitHistory(mirrorDir)
	if err != nil {
		t.Fatalf("NewMirrorGitHistory: %v", err)
	}

	assertRecentCommitsHistory(t, hist, c2, c3)
	assertLogAndTreeFilesHistory(t, hist)
}

func setupHistoryMirrorFixture(t *testing.T) (string, string, string) {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runTestGit(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")

	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runTestGit(t, seedDir, nil, "init", "--initial-branch=main")

	c1 := commitTestRepoFile(t, seedDir, "a.go", "package demo\n", "feat: add a")
	c2 := commitTestRepoFile(t, seedDir, "dir/old name.txt", "rename me\n", "feat: add old name")

	if err := os.MkdirAll(filepath.Join(seedDir, "dir"), 0o750); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}
	runTestGit(t, seedDir, nil, "mv", "dir/old name.txt", "dir/new name.txt")
	writeTestRepoFile(t, seedDir, "a.go", "package demo\n// updated\n")
	runTestGit(t, seedDir, nil, "add", "a.go")
	runTestGit(t, seedDir, testAuthorEnv(), "commit", "--no-verify", "-m", "refactor: rename file and touch a")
	c3 := strings.TrimSpace(runTestGit(t, seedDir, nil, "rev-parse", "HEAD"))

	commitTestRepoSymlink(t, seedDir, "docs/sym", "../a.go", "chore: add symlink")
	commitTestRepoSubmodule(t, seedDir, "submod", c1, "chore: add gitlink")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}
	return mirrorDir, c2, c3
}

func assertRecentCommitsHistory(t *testing.T, hist *MirrorGitHistory, c2, c3 string) {
	t.Helper()
	commits, err := hist.RecentCommits(t.Context(), "main", 4)
	if err != nil {
		t.Fatalf("RecentCommits: %v", err)
	}
	if len(commits) != 4 {
		t.Fatalf("len(commits) = %d, want 4", len(commits))
	}
	if commits[2].SHA != c3 || commits[2].Subject != "refactor: rename file and touch a" {
		t.Fatalf("unexpected commit[2]: %+v (want sha=%s)", commits[2], c3)
	}
	gotC3Files := strings.Join(commits[2].Files, "|")
	if !strings.Contains(gotC3Files, "a.go") || !strings.Contains(gotC3Files, "dir/new name.txt") {
		t.Fatalf("commit[2].Files = %v, want a.go and dir/new name.txt", commits[2].Files)
	}
	if commits[3].SHA != c2 {
		t.Fatalf("commit[3].SHA = %s, want %s", commits[3].SHA, c2)
	}
}

func assertLogAndTreeFilesHistory(t *testing.T, hist *MirrorGitHistory) {
	t.Helper()
	rawLog, err := hist.LogNumstat(t.Context(), "main", 2)
	if err != nil {
		t.Fatalf("LogNumstat: %v", err)
	}
	if !strings.Contains(rawLog, "commit ") || !strings.Contains(rawLog, "chore: add gitlink") {
		t.Fatalf("unexpected LogNumstat output:\n%s", rawLog)
	}

	files, err := hist.ListFilesAtRef(t.Context(), "main")
	if err != nil {
		t.Fatalf("ListFilesAtRef: %v", err)
	}
	if strings.Join(files, "|") != "a.go|dir/new name.txt" {
		t.Fatalf("ListFilesAtRef = %v, want [a.go dir/new name.txt]", files)
	}

	data, err := hist.ReadFileAtRef(t.Context(), "main", "a.go")
	if err != nil || !strings.Contains(string(data), "// updated") {
		t.Fatalf("ReadFileAtRef(a.go) = (%q, %v)", data, err)
	}
	for _, badPath := range []string{
		"docs/sym",
		"dir",
		"submod",
		"missing.go",
		"/etc/passwd",
		"../a.go",
		"dir\\new name.txt",
		"",
	} {
		if _, err := hist.ReadFileAtRef(t.Context(), "main", badPath); err == nil {
			t.Errorf("ReadFileAtRef(%q) unexpectedly succeeded", badPath)
		}
	}
}

func TestMirrorGitHistory_Errors(t *testing.T) {
	t.Parallel()

	if _, err := NewMirrorGitHistory(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatalf("expected error for missing mirror dir")
	}
	var nilHist *MirrorGitHistory
	if _, err := nilHist.RecentCommits(t.Context(), "HEAD", 10); err == nil {
		t.Fatalf("expected error on nil MirrorGitHistory")
	}
	if _, err := nilHist.LogNumstat(t.Context(), "HEAD", 10); err == nil {
		t.Fatalf("expected error on nil MirrorGitHistory LogNumstat")
	}
	if _, err := nilHist.ListFilesAtRef(t.Context(), "HEAD"); err == nil {
		t.Fatalf("expected error on nil MirrorGitHistory ListFilesAtRef")
	}
	if _, err := nilHist.ReadFileAtRef(t.Context(), "HEAD", "a.go"); err == nil {
		t.Fatalf("expected error on nil MirrorGitHistory ReadFileAtRef")
	}
}
