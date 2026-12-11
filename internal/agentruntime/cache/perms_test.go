package cache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestNormalizedFileMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		orig os.FileMode
		want os.FileMode
	}{
		{name: "owner_only_0600_to_0644", orig: 0o600, want: 0o644},
		{name: "readonly_0444_to_0644", orig: 0o444, want: 0o644},
		{name: "group_only_0640_to_0644", orig: 0o640, want: 0o644},
		{name: "world_writable_0666_to_0644", orig: 0o666, want: 0o644},
		{name: "safe_exec_0755_preserved", orig: 0o755, want: 0o755},
		{name: "owner_exec_0700_to_0755", orig: 0o700, want: 0o755},
		{name: "group_exec_0750_to_0755", orig: 0o750, want: 0o755},
		{name: "world_writable_exec_0777_stripped_to_0644", orig: 0o777, want: 0o644},
		{name: "setuid_exec_stripped_to_0644", orig: os.ModeSetuid | 0o755, want: 0o644},
		{name: "setgid_exec_stripped_to_0644", orig: os.ModeSetgid | 0o755, want: 0o644},
		{name: "sticky_exec_stripped_to_0644", orig: os.ModeSticky | 0o755, want: 0o644},
		{name: "other_exec_without_owner_exec_to_0644", orig: 0o601, want: 0o644},
		{name: "non_regular_dir_false", orig: os.ModeDir | 0o755, want: 0o644},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NormalizedFileMode(tc.orig)
			if got != tc.want {
				t.Fatalf("NormalizedFileMode(%#o) = %#o, want %#o", tc.orig, got, tc.want)
			}
		})
	}
}

func TestNormalizeTreePermissionsAcrossSubdirs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	subReadOnly := filepath.Join(root, "mod", "pkg@v1.0.0")
	subWorldWrite := filepath.Join(root, "mod", "wide")
	mustMkdir(t, subReadOnly)
	mustMkdir(t, subWorldWrite)

	writeWithMode(t, filepath.Join(subReadOnly, "go.mod"), []byte("module example.com/a\n"), 0o444)
	writeWithMode(t, filepath.Join(subReadOnly, "private.a"), []byte("archive-bytes"), 0o600)
	writeWithMode(t, filepath.Join(subWorldWrite, "tool"), []byte("#!/bin/sh\n"), 0o700)
	writeWithMode(t, filepath.Join(subWorldWrite, "world_exec"), []byte("bad"), 0o777)
	writeWithMode(t, filepath.Join(subWorldWrite, "world_data"), []byte("data"), 0o666)

	chmodViaRoot(t, subReadOnly, 0o555)
	chmodViaRoot(t, subWorldWrite, 0o777)
	t.Cleanup(func() {
		_ = makeTreeRemovable(root)
	})

	if err := NormalizeTreePermissions(root); err != nil {
		t.Fatalf("NormalizeTreePermissions() error = %v", err)
	}

	assertMode(t, root, 0o755)
	assertMode(t, filepath.Join(root, "mod"), 0o755)
	assertMode(t, subReadOnly, 0o755)
	assertMode(t, subWorldWrite, 0o755)
	assertMode(t, filepath.Join(subReadOnly, "go.mod"), 0o644)
	assertMode(t, filepath.Join(subReadOnly, "private.a"), 0o644)
	assertMode(t, filepath.Join(subWorldWrite, "tool"), 0o755)
	assertMode(t, filepath.Join(subWorldWrite, "world_exec"), 0o644)
	assertMode(t, filepath.Join(subWorldWrite, "world_data"), 0o644)
}

func TestNormalizeTreePermissionsRejectsSymlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "host.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	err := NormalizeTreePermissions(root)
	if !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("expected ErrUnsafeSymlink, got %v", err)
	}
	if !workflow.IsTerminalPolicy(err) {
		t.Fatalf("expected terminal_policy class, got %v", workflow.ClassifyError(err))
	}

	// Also reject a symlinked root directory itself.
	symRoot := filepath.Join(t.TempDir(), "sym-root")
	if err := os.Symlink(t.TempDir(), symRoot); err != nil {
		t.Fatalf("symlink root: %v", err)
	}
	if err := NormalizeTreePermissions(symRoot); !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("expected ErrUnsafeSymlink for symlinked root, got %v", err)
	}
}

func TestCopyTreeNormalizedRejectsOverlapAndSymlinks(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	writeWithMode(t, filepath.Join(src, "00", "abc-d"), []byte("cached"), 0o600)

	if _, _, err := CopyTreeNormalized(src, filepath.Join(src, "nested")); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected overlap ErrInvalidPath, got %v", err)
	}

	if err := os.Symlink("/etc/passwd", filepath.Join(src, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "out")
	if _, _, err := CopyTreeNormalized(src, dst); !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("expected ErrUnsafeSymlink on copy, got %v", err)
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func chmodViaRoot(t *testing.T, target string, mode os.FileMode) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(target))
	if err != nil {
		t.Fatalf("open root %s: %v", filepath.Dir(target), err)
	}
	defer func() { _ = root.Close() }()
	if err := root.Chmod(filepath.Base(target), mode); err != nil {
		t.Fatalf("chmod %s %#o: %v", target, mode, err)
	}
}

func writeWithMode(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	mustMkdir(t, filepath.Dir(p))
	root, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		t.Fatalf("open root %s: %v", filepath.Dir(p), err)
	}
	defer func() { _ = root.Close() }()

	base := filepath.Base(p)
	if err := root.WriteFile(base, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := root.Chmod(base, mode); err != nil {
		t.Fatalf("chmod %s %#o: %v", p, mode, err)
	}
}

func assertMode(t *testing.T, p string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	if got := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky); got != want {
		t.Fatalf("mode(%s) = %#o, want %#o", p, got, want)
	}
}
