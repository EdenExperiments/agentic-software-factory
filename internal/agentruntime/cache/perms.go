package cache

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// CacheDirPerm is the mandatory 0755 directory mode so non-root sandbox UIDs can
	// traverse and read :ro cache mounts without world-write access.
	CacheDirPerm os.FileMode = 0o755

	// CacheFilePerm is the mandatory 0644 regular file mode so non-root sandbox UIDs
	// can read :ro cache files (never owner-only 0600 or world-writable 0777).
	CacheFilePerm os.FileMode = 0o644

	// CacheExecFilePerm is used only when a regular file was originally safely
	// executable (owner exec bit set, no setuid/setgid/sticky or world-write bits).
	CacheExecFilePerm os.FileMode = 0o755
)

// IsSafeExecutableMode reports whether origMode represents a regular file with an
// owner execute bit and no unsafe special/world-write permission bits.
func IsSafeExecutableMode(origMode os.FileMode) bool {
	if !origMode.IsRegular() {
		return false
	}
	if origMode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return false
	}
	if origMode&0o002 != 0 {
		return false
	}
	return origMode&0o100 != 0
}

// NormalizedFileMode returns CacheExecFilePerm (0755) for safely executable regular
// files and CacheFilePerm (0644) for all other regular files.
func NormalizedFileMode(origMode os.FileMode) os.FileMode {
	if IsSafeExecutableMode(origMode) {
		return CacheExecFilePerm
	}
	return CacheFilePerm
}

// NormalizeTreePermissions enforces 0755 on all directories and 0644 (or 0755 for
// safe executables) on all regular files under rootDir, rejecting symlinks or
// non-regular/non-directory filesystem entries.
func NormalizeTreePermissions(rootDir string) error {
	cleanRoot, err := validateExistingNonSymlinkDir(rootDir, "cache directory")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return fmt.Errorf("open cache root %s: %w", cleanRoot, err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Chmod(".", CacheDirPerm); err != nil {
		return fmt.Errorf("chmod cache root %s: %w", cleanRoot, err)
	}

	return filepath.WalkDir(cleanRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(cleanRoot, fullPath)
		if err != nil {
			return fmt.Errorf("resolve relative cache path %s: %w", fullPath, err)
		}
		if rel == "." {
			return nil
		}
		return normalizeEntry(root, rel, d)
	})
}

func normalizeEntry(root *os.Root, rel string, d fs.DirEntry) error {
	if d.Type()&os.ModeSymlink != 0 {
		return newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("symlink %q is disallowed inside cache tree", rel),
			ErrUnsafeSymlink,
		)
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("symlink %q is disallowed inside cache tree", rel),
			ErrUnsafeSymlink,
		)
	}
	if info.IsDir() {
		if info.Mode().Perm() != CacheDirPerm {
			if err := root.Chmod(rel, CacheDirPerm); err != nil {
				return fmt.Errorf("chmod dir %s: %w", rel, err)
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: unsupported non-regular entry %q", ErrInvalidPath, rel)
	}
	want := NormalizedFileMode(info.Mode())
	if info.Mode() != want {
		if err := root.Chmod(rel, want); err != nil {
			return fmt.Errorf("chmod file %s: %w", rel, err)
		}
	}
	return nil
}

// CopyTreeNormalized copies all directories and regular files from srcDir to dstDir
// into fresh inodes (never hardlinks or symlinks) using os.OpenRoot containment and
// normalizing permissions to 0755 for directories and 0644/0755 for files.
func CopyTreeNormalized(srcDir, dstDir string) (int, int64, error) {
	cleanSrc, err := validateExistingNonSymlinkDir(srcDir, "source cache directory")
	if err != nil {
		return 0, 0, err
	}
	cleanDst, err := ensureDestinationDir(dstDir, "destination cache directory")
	if err != nil {
		return 0, 0, err
	}
	if PathsOverlap(cleanSrc, cleanDst) {
		return 0, 0, fmt.Errorf("%w: destination %q overlaps source %q", ErrInvalidPath, cleanDst, cleanSrc)
	}

	srcRoot, err := os.OpenRoot(cleanSrc)
	if err != nil {
		return 0, 0, fmt.Errorf("open source root %s: %w", cleanSrc, err)
	}
	defer func() { _ = srcRoot.Close() }()

	dstRoot, err := os.OpenRoot(cleanDst)
	if err != nil {
		return 0, 0, fmt.Errorf("open destination root %s: %w", cleanDst, err)
	}
	defer func() { _ = dstRoot.Close() }()

	return copyRootTree(cleanSrc, srcRoot, dstRoot)
}

func copyRootTree(cleanSrc string, srcRoot, dstRoot *os.Root) (int, int64, error) {
	var filesCopied int
	var bytesCopied int64

	err := filepath.WalkDir(cleanSrc, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(cleanSrc, fullPath)
		if err != nil {
			return fmt.Errorf("resolve relative source path: %w", err)
		}
		if rel == "." {
			return nil
		}
		nBytes, isFile, err := copySingleEntry(srcRoot, dstRoot, rel, d)
		if err != nil {
			return err
		}
		if isFile {
			filesCopied++
			bytesCopied += nBytes
		}
		return nil
	})
	return filesCopied, bytesCopied, err
}

func copySingleEntry(srcRoot, dstRoot *os.Root, rel string, d fs.DirEntry) (int64, bool, error) {
	if d.Type()&os.ModeSymlink != 0 {
		return 0, false, newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("symlink %q disallowed during cache copy", rel),
			ErrUnsafeSymlink,
		)
	}
	info, err := srcRoot.Lstat(rel)
	if err != nil {
		return 0, false, fmt.Errorf("lstat source %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, false, newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("symlink %q disallowed during cache copy", rel),
			ErrUnsafeSymlink,
		)
	}
	if info.IsDir() {
		if err := ensureRootSubdir(dstRoot, rel); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}
	if !info.Mode().IsRegular() {
		return 0, false, fmt.Errorf("%w: non-regular file %q disallowed", ErrInvalidPath, rel)
	}
	nBytes, err := copyRootRegularFile(srcRoot, dstRoot, rel, NormalizedFileMode(info.Mode()))
	if err != nil {
		return 0, false, err
	}
	return nBytes, true, nil
}

func ensureRootSubdir(dstRoot *os.Root, rel string) error {
	if err := dstRoot.MkdirAll(rel, CacheDirPerm); err != nil {
		return fmt.Errorf("create subdir %s: %w", rel, err)
	}
	if err := dstRoot.Chmod(rel, CacheDirPerm); err != nil {
		return fmt.Errorf("chmod subdir %s: %w", rel, err)
	}
	return nil
}

func copyRootRegularFile(srcRoot, dstRoot *os.Root, rel string, mode os.FileMode) (int64, error) {
	srcFile, err := srcRoot.Open(rel)
	if err != nil {
		return 0, fmt.Errorf("open source file %s: %w", rel, err)
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := dstRoot.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, fmt.Errorf("create destination file %s: %w", rel, err)
	}
	n, copyErr := io.Copy(dstFile, srcFile)
	chmodErr := dstFile.Chmod(mode)
	closeErr := dstFile.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("copy file %s: %w", rel, copyErr)
	}
	if chmodErr != nil {
		return 0, fmt.Errorf("chmod destination file %s: %w", rel, chmodErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close destination file %s: %w", rel, closeErr)
	}
	return n, nil
}

// ValidateAbsoluteCleanDir validates raw directory path syntax without creating it.
func ValidateAbsoluteCleanDir(raw, label string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidPath, label)
	}
	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %w", ErrInvalidPath, label, err)
	}
	return abs, nil
}

func validateExistingNonSymlinkDir(raw, label string) (string, error) {
	abs, err := ValidateAbsoluteCleanDir(raw, label)
	if err != nil {
		return "", err
	}
	if err := rejectAncestorSymlink(abs); err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("stat %s %s: %w", label, abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("%s %q must not be a symlink", label, abs),
			ErrUnsafeSymlink,
		)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s %q is not a directory", ErrInvalidPath, label, abs)
	}
	return abs, nil
}

func setDirPermViaRoot(absDir string) error {
	if absDir == string(filepath.Separator) {
		return nil
	}
	parent, err := os.OpenRoot(filepath.Dir(absDir))
	if err != nil {
		return fmt.Errorf("open parent root for %s: %w", absDir, err)
	}
	defer func() { _ = parent.Close() }()

	if err := parent.Chmod(filepath.Base(absDir), CacheDirPerm); err != nil {
		return fmt.Errorf("chmod %s: %w", absDir, err)
	}
	return nil
}

func ensureDestinationDir(raw, label string) (string, error) {
	abs, err := ValidateAbsoluteCleanDir(raw, label)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %s %s: %w", label, abs, err)
		}
		if mkErr := os.MkdirAll(abs, 0o750); mkErr != nil {
			return "", fmt.Errorf("create %s %s: %w", label, abs, mkErr)
		}
		if chErr := setDirPermViaRoot(abs); chErr != nil {
			return "", chErr
		}
		return abs, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("%s %q must not be a symlink", label, abs),
			ErrUnsafeSymlink,
		)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s %q is not a directory", ErrInvalidPath, label, abs)
	}
	if chErr := setDirPermViaRoot(abs); chErr != nil {
		return "", chErr
	}
	return abs, nil
}

func rejectAncestorSymlink(abs string) error {
	info, err := os.Lstat(abs)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return newTerminalPolicyError(
			"cache_unsafe_symlink",
			fmt.Sprintf("path %q must not be a symlink", abs),
			ErrUnsafeSymlink,
		)
	}
	return nil
}

// PathsOverlap reports whether a and b are identical or one is an ancestor of the other.
func PathsOverlap(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	return isSameOrSubpath(ca, cb) || isSameOrSubpath(cb, ca)
}

func isSameOrSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func makeTreeRemovable(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	_ = setDirPermViaRoot(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil || rel == "." {
			return nil
		}
		_ = root.Chmod(rel, CacheDirPerm)
		return nil
	})
}
