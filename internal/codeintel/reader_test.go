package codeintel

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestOpenRootTreeReader_Validation(t *testing.T) {
	t.Parallel()

	if _, err := OpenRootTreeReader(""); err == nil {
		t.Fatal("expected error for empty root directory")
	}
	if _, err := OpenRootTreeReader("   "); err == nil {
		t.Fatal("expected error for whitespace root directory")
	}

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := OpenRootTreeReader(missing); err == nil {
		t.Fatal("expected error for missing root directory")
	}

	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := OpenRootTreeReader(filePath); err == nil {
		t.Fatal("expected error when root path is a regular file")
	}
}

func setupSymlinkEscapeFixture(t *testing.T) (rootDir, outsideSecret string) {
	t.Helper()

	outsideDir := t.TempDir()
	outsideSecret = filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET_OUTSIDE"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	rootDir = t.TempDir()
	mustMkdirAll(t, filepath.Join(rootDir, "pkg", "sub"))
	mustWriteFile(t, filepath.Join(rootDir, "go.mod"), "module example.com/repo\n")
	mustWriteFile(t, filepath.Join(rootDir, "pkg", "sub", "code.go"), "package sub\n")

	if err := os.Symlink(outsideSecret, filepath.Join(rootDir, "abs_escape.txt")); err != nil {
		t.Fatalf("symlink abs_escape: %v", err)
	}
	relOutside, err := filepath.Rel(rootDir, outsideSecret)
	if err != nil {
		t.Fatalf("filepath.Rel: %v", err)
	}
	if err := os.Symlink(relOutside, filepath.Join(rootDir, "rel_escape.txt")); err != nil {
		t.Fatalf("symlink rel_escape: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape_dir")); err != nil {
		t.Fatalf("symlink escape_dir: %v", err)
	}
	return rootDir, outsideSecret
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func mustWriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}

func TestRootTreeReader_ReadFileAndSymlinkContainment(t *testing.T) {
	t.Parallel()

	rootDir, outsideSecret := setupSymlinkEscapeFixture(t)
	reader, err := OpenRootTreeReader(rootDir)
	if err != nil {
		t.Fatalf("OpenRootTreeReader: %v", err)
	}
	ctx := context.Background()

	got, err := reader.ReadFile(ctx, "pkg/sub/code.go")
	if err != nil || string(got) != "package sub\n" {
		t.Fatalf("ReadFile valid nested path = %q (err=%v)", string(got), err)
	}

	escapeCases := []string{
		"", "   ", "/etc/passwd", outsideSecret,
		"../outside.txt", "pkg/../../outside.txt",
		"pkg", ".", "abs_escape.txt", "rel_escape.txt", "escape_dir/outside.txt",
	}
	for _, relPath := range escapeCases {
		data, readErr := reader.ReadFile(ctx, relPath)
		if readErr == nil || strings.Contains(string(data), "TOP_SECRET_OUTSIDE") {
			t.Fatalf("ReadFile(%q) failed containment: data=%q err=%v", relPath, string(data), readErr)
		}
	}

	var nilReader *RootTreeReader
	if _, err := nilReader.ReadFile(ctx, "go.mod"); err == nil {
		t.Fatal("expected error on nil RootTreeReader")
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reader.ReadFile(canceledCtx, "go.mod"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func setupWalkFixtureDir(t *testing.T) string {
	t.Helper()

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	mustWriteFile(t, outsideFile, "secret")

	rootDir := t.TempDir()
	for _, dir := range []string{".git/objects", "b", "a/nested"} {
		mustMkdirAll(t, filepath.Join(rootDir, dir))
	}
	files := map[string]string{
		".git/config":      "[core]\n",
		"b/file.go":        "package b\n",
		"a/nested/file.go": "package nested\n",
		"AGENTS.md":        "# Rules\n",
	}
	for rel, body := range files {
		mustWriteFile(t, filepath.Join(rootDir, rel), body)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "escape.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	return rootDir
}

func TestRootTreeReader_WalkFilesSkipsGitAndSymlinks(t *testing.T) {
	t.Parallel()

	reader, err := OpenRootTreeReader(setupWalkFixtureDir(t))
	if err != nil {
		t.Fatalf("OpenRootTreeReader: %v", err)
	}

	var walked []string
	if err := reader.WalkFiles(context.Background(), func(relPath string) error {
		walked = append(walked, relPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkFiles: %v", err)
	}

	want := []string{"AGENTS.md", "a/nested/file.go", "b/file.go"}
	if !reflect.DeepEqual(walked, want) {
		t.Fatalf("WalkFiles = %v, want %v", walked, want)
	}

	stopErr := errors.New("stop early")
	if err := reader.WalkFiles(context.Background(), func(string) error {
		return stopErr
	}); !errors.Is(err, stopErr) {
		t.Fatalf("expected callback error %v, got %v", stopErr, err)
	}

	if err := reader.WalkFiles(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil walk callback")
	}
	var nilReader *RootTreeReader
	if err := nilReader.WalkFiles(context.Background(), func(string) error { return nil }); err == nil {
		t.Fatal("expected error for nil RootTreeReader")
	}
}

func TestMemoryTreeReader_ReadAndClone(t *testing.T) {
	t.Parallel()

	rawInput := map[string][]byte{
		"./pkg/a.go":   []byte("package a"),
		`cmd\main.go`:  []byte("package main"),
		"../escape":    []byte("bad"),
		"/etc/passwd":  []byte("bad"),
		".":            []byte("bad"),
		"  ":           []byte("bad"),
		"sub/../ok.go": []byte("bad"),
	}
	reader := NewMemoryTreeReader(rawInput)
	rawInput["./pkg/a.go"][0] = 'X'

	ctx := context.Background()
	got, err := reader.ReadFile(ctx, "pkg/a.go")
	if err != nil || string(got) != "package a" {
		t.Fatalf("ReadFile pkg/a.go = %q (err=%v)", string(got), err)
	}
	got[0] = 'Y'
	gotAgain, err := reader.ReadFile(ctx, "./pkg/a.go")
	if err != nil || string(gotAgain) != "package a" {
		t.Fatalf("expected immutable clone on re-read, got %q (err=%v)", string(gotAgain), err)
	}
	if _, err := reader.ReadFile(ctx, "missing.go"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist, got %v", err)
	}
	if _, err := reader.ReadFile(ctx, "../escape"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("expected fs.ErrInvalid, got %v", err)
	}
}

func TestMemoryTreeReader_WalkAndNilGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	reader := NewMemoryTreeReaderFromStrings(map[string]string{
		"./pkg/a.go":  "package a",
		`cmd\main.go`: "package main",
		"../escape":   "bad",
	})

	var paths []string
	if err := reader.WalkFiles(ctx, func(relPath string) error {
		paths = append(paths, relPath)
		return nil
	}); err != nil {
		t.Fatalf("WalkFiles: %v", err)
	}
	wantPaths := []string{"cmd/main.go", "pkg/a.go"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("WalkFiles = %v, want %v", paths, wantPaths)
	}

	var nilMem *MemoryTreeReader
	if _, err := nilMem.ReadFile(ctx, "pkg/a.go"); err == nil {
		t.Fatal("expected error for nil MemoryTreeReader.ReadFile")
	}
	if err := nilMem.WalkFiles(ctx, func(string) error { return nil }); err == nil {
		t.Fatal("expected error for nil MemoryTreeReader.WalkFiles")
	}
	if err := reader.WalkFiles(ctx, nil); err == nil {
		t.Fatal("expected error for nil callback")
	}
}

func TestMemoryCommitHistorySource(t *testing.T) {
	t.Parallel()

	input := []CommitRecord{
		{SHA: "aaa1111", Subject: "first", Files: []string{"a.go"}},
		{SHA: "bbb2222", Subject: "second", Files: []string{"b.go"}},
		{SHA: "ccc3333", Subject: "third", Files: []string{"c.go"}},
	}
	src := NewMemoryCommitHistorySource(input)
	input[0].Files[0] = "mutated.go"

	ctx := context.Background()
	limited, err := src.RecentCommits(ctx, 2)
	if err != nil {
		t.Fatalf("RecentCommits(2): %v", err)
	}
	if len(limited) != 2 || limited[0].Files[0] != "a.go" || limited[1].SHA != "bbb2222" {
		t.Fatalf("unexpected RecentCommits(2): %+v", limited)
	}

	all, err := src.RecentCommits(ctx, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("RecentCommits(0) = %d, err=%v", len(all), err)
	}

	var nilSrc *MemoryCommitHistorySource
	if got, err := nilSrc.RecentCommits(ctx, 5); err != nil || got != nil {
		t.Fatalf("nil source expected (nil, nil), got (%v, %v)", got, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := src.RecentCommits(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestParseGitLogNumstat_FormatsAndRenames(t *testing.T) {
	t.Parallel()

	if recs, err := ParseGitLogNumstat("   \n\t\r\n"); err != nil || recs != nil {
		t.Fatalf("empty log expected (nil, nil), got (%v, %v)", recs, err)
	}

	defaultLog := strings.Join([]string{
		"commit 0123456789abcdef0123456789abcdef01234567 (HEAD -> main)",
		"Author: Alice <alice@example.com>",
		"Date:   Mon Dec 10 10:00:00 2026 -0800",
		"",
		"    feat: support {old => new} renames",
		"",
		"    Extra body paragraph that should not overwrite subject.",
		"",
		"10\t2\tinternal/{old => new}/reader.go",
		"5\t0\tinternal/new/reader.go",
		"-\t-\t{ => docs}/diagram.png",
		"3\t1\tpkg/{sub => }/util.go",
		"1\t1\told_root.go => new_root.go",
		"2\t0\t\"dir/space file.go\"",
		"1\t0\t\"old space.go\" => \"dir/new space.go\"",
		"1\t0\t../escaping/ignored.go",
		"",
		"commit fedcba9876543210fedcba9876543210fedcba98",
		"Author: Bob <bob@example.com>",
		"Date:   Mon Dec 10 09:00:00 2026 -0800",
		"",
		"    chore: empty commit",
	}, "\n")

	recs, err := ParseGitLogNumstat(defaultLog)
	if err != nil {
		t.Fatalf("ParseGitLogNumstat defaultLog: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 commits, got %d: %+v", len(recs), recs)
	}
	if recs[0].SHA != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected SHA: %q", recs[0].SHA)
	}
	if recs[0].Subject != "feat: support {old => new} renames" {
		t.Fatalf("unexpected Subject: %q", recs[0].Subject)
	}
	wantFiles := []string{
		"internal/new/reader.go",
		"docs/diagram.png",
		"pkg/util.go",
		"new_root.go",
		"dir/space file.go",
		"dir/new space.go",
	}
	if !slices.Equal(recs[0].Files, wantFiles) {
		t.Fatalf("files = %v, want %v", recs[0].Files, wantFiles)
	}
	if recs[1].Subject != "chore: empty commit" || len(recs[1].Files) != 0 {
		t.Fatalf("unexpected second commit: %+v", recs[1])
	}
}

func TestParseGitLogNumstat_CompactHeadersAndHexSubject(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		raw         string
		wantSHA     string
		wantSubject string
		wantFiles   []string
	}{
		{
			name:        "format_commit_sha_newline_subject_with_hex_prefix",
			raw:         "commit 0123456789abcdef0123456789abcdef01234567\ndeadbeef fix nil deref\n\n4\t1\ta.go\n",
			wantSHA:     "0123456789abcdef0123456789abcdef01234567",
			wantSubject: "deadbeef fix nil deref",
			wantFiles:   []string{"a.go"},
		},
		{
			name:        "oneline_numstat",
			raw:         "abc1234 fix: short sha header\r\n2\t1\t./pkg/x.go\r\n",
			wantSHA:     "abc1234",
			wantSubject: "fix: short sha header",
			wantFiles:   []string{"pkg/x.go"},
		},
		{
			name:        "nul_delimited_header",
			raw:         "\x1e1122334455667788\x00feat: nul header\n1\t0\tb.go\n",
			wantSHA:     "1122334455667788",
			wantSubject: "feat: nul header",
			wantFiles:   []string{"b.go"},
		},
		{
			name:        "unit_separator_header",
			raw:         "aabbccdd\x1ffeat: unit sep\n1\t0\tc.go\n",
			wantSHA:     "aabbccdd",
			wantSubject: "feat: unit sep",
			wantFiles:   []string{"c.go"},
		},
		{
			name:        "tab_header",
			raw:         "aabbccdd\tfeat: tab header\n1\t0\td.go\n",
			wantSHA:     "aabbccdd",
			wantSubject: "feat: tab header",
			wantFiles:   []string{"d.go"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recs, err := ParseGitLogNumstat(tc.raw)
			if err != nil {
				t.Fatalf("ParseGitLogNumstat error: %v", err)
			}
			if len(recs) != 1 {
				t.Fatalf("expected 1 commit, got %d: %+v", len(recs), recs)
			}
			if recs[0].SHA != tc.wantSHA || recs[0].Subject != tc.wantSubject || !slices.Equal(recs[0].Files, tc.wantFiles) {
				t.Fatalf("got %+v, want SHA=%q Subject=%q Files=%v", recs[0], tc.wantSHA, tc.wantSubject, tc.wantFiles)
			}
		})
	}

	if _, err := ParseGitLogNumstat("10\t2\torphan.go\n"); err == nil {
		t.Fatal("expected error when numstat line precedes commit header")
	}
}
