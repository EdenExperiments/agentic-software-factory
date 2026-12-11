// Package codeintel provides Tier-1 pure-AST Go/repository intelligence and
// $0 git co-change extraction over safe os.OpenRoot and in-memory tree sources.
package codeintel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// TreeReader provides safe read-only access to repository files at a base tree.
type TreeReader interface {
	ReadFile(ctx context.Context, relPath string) ([]byte, error)
	WalkFiles(ctx context.Context, fn func(relPath string) error) error
}

// RootTreeReader reads repository files confined beneath rootDir using os.OpenRoot.
type RootTreeReader struct {
	rootDir string
}

// OpenRootTreeReader constructs a TreeReader backed by os.OpenRoot(rootDir) so
// symlink escapes and parent-directory traversal are rejected by the kernel.
func OpenRootTreeReader(rootDir string) (*RootTreeReader, error) {
	trimmed := strings.TrimSpace(rootDir)
	if trimmed == "" {
		return nil, errors.New("root directory must not be empty")
	}
	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", trimmed, err)
	}
	if err := root.Close(); err != nil {
		return nil, fmt.Errorf("close initial root %q: %w", trimmed, err)
	}
	return &RootTreeReader{rootDir: trimmed}, nil
}

// ReadFile reads relPath beneath the configured root via os.OpenRoot.
func (r *RootTreeReader) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("root tree reader is nil")
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, errors.New("relative path must not be empty")
	}
	if filepath.IsAbs(relPath) || strings.HasPrefix(relPath, "/") {
		return nil, fmt.Errorf("absolute path %q escapes root", relPath)
	}

	root, err := os.OpenRoot(r.rootDir)
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", r.rootDir, err)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(relPath)
	if err != nil {
		return nil, fmt.Errorf("open %q in root: %w", relPath, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %q in root: %w", relPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("read %q: path is a directory", relPath)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", relPath, err)
	}
	return data, nil
}

// WalkFiles walks all regular files under rootDir in deterministic lexical order,
// skipping .git directories and symlinks so escaping links cannot be traversed.
func (r *RootTreeReader) WalkFiles(ctx context.Context, fn func(relPath string) error) error {
	if r == nil {
		return errors.New("root tree reader is nil")
	}
	if fn == nil {
		return errors.New("walk callback must not be nil")
	}
	if err := contextErr(ctx); err != nil {
		return err
	}

	root, err := os.OpenRoot(r.rootDir)
	if err != nil {
		return fmt.Errorf("open root %q: %w", r.rootDir, err)
	}
	defer func() { _ = root.Close() }()

	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := contextErr(ctx); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		return fn(filepath.ToSlash(p))
	})
}

// MemoryTreeReader is a concurrency-safe in-memory TreeReader for tests and
// git cat-file-backed object snapshots.
type MemoryTreeReader struct {
	mu    sync.RWMutex
	files map[string][]byte
}

// NewMemoryTreeReader constructs a MemoryTreeReader by cloning files keyed by
// relative repository path. Invalid or escaping paths are ignored.
func NewMemoryTreeReader(files map[string][]byte) *MemoryTreeReader {
	cloned := make(map[string][]byte, len(files))
	for rawPath, data := range files {
		norm, ok := normalizeTreeRelPath(rawPath)
		if !ok {
			continue
		}
		cloned[norm] = slices.Clone(data)
	}
	return &MemoryTreeReader{files: cloned}
}

// NewMemoryTreeReaderFromStrings constructs a MemoryTreeReader from UTF-8 file contents.
func NewMemoryTreeReaderFromStrings(files map[string]string) *MemoryTreeReader {
	raw := make(map[string][]byte, len(files))
	for p, content := range files {
		raw[p] = []byte(content)
	}
	return NewMemoryTreeReader(raw)
}

// ReadFile returns a cloned copy of relPath from memory or os.ErrNotExist.
func (m *MemoryTreeReader) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	if m == nil {
		return nil, errors.New("memory tree reader is nil")
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	norm, ok := normalizeTreeRelPath(relPath)
	if !ok {
		return nil, fmt.Errorf("invalid relative path %q: %w", relPath, fs.ErrInvalid)
	}

	m.mu.RLock()
	data, exists := m.files[norm]
	m.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("file %q not found: %w", norm, os.ErrNotExist)
	}
	return slices.Clone(data), nil
}

// WalkFiles invokes fn for every stored file path in sorted order.
func (m *MemoryTreeReader) WalkFiles(ctx context.Context, fn func(relPath string) error) error {
	if m == nil {
		return errors.New("memory tree reader is nil")
	}
	if fn == nil {
		return errors.New("walk callback must not be nil")
	}
	if err := contextErr(ctx); err != nil {
		return err
	}

	m.mu.RLock()
	paths := make([]string, 0, len(m.files))
	for p := range m.files {
		paths = append(paths, p)
	}
	m.mu.RUnlock()

	slices.Sort(paths)
	for _, p := range paths {
		if err := contextErr(ctx); err != nil {
			return err
		}
		if err := fn(p); err != nil {
			return err
		}
	}
	return nil
}

// CommitRecord represents one commit parsed from bare-mirror git history.
type CommitRecord struct {
	SHA     string
	Subject string
	Files   []string
}

// CommitHistorySource provides recent repository commits without invoking os/exec
// inside internal/codeintel.
type CommitHistorySource interface {
	RecentCommits(ctx context.Context, limit int) ([]CommitRecord, error)
}

// MemoryCommitHistorySource serves an in-memory slice of CommitRecord values.
type MemoryCommitHistorySource struct {
	commits []CommitRecord
}

// NewMemoryCommitHistorySource clones commits into an immutable CommitHistorySource.
func NewMemoryCommitHistorySource(commits []CommitRecord) *MemoryCommitHistorySource {
	return &MemoryCommitHistorySource{commits: cloneCommits(commits)}
}

// RecentCommits returns up to limit commits (or all commits when limit <= 0).
func (s *MemoryCommitHistorySource) RecentCommits(ctx context.Context, limit int) ([]CommitRecord, error) {
	if s == nil {
		return nil, nil
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	n := len(s.commits)
	if limit > 0 && limit < n {
		n = limit
	}
	return cloneCommits(s.commits[:n]), nil
}

type numstatParserState struct {
	commits      []CommitRecord
	current      *CommitRecord
	seenFiles    map[string]struct{}
	awaitingSubj bool
	inHeaderMeta bool
}

// ParseGitLogNumstat parses raw git log --numstat output produced by the host
// bare mirror into CommitRecord slices. Supported formats include default
// `git log --numstat`, `--oneline --numstat`, and `--format="%H%x00%s"` /
// `--format="%H%x1f%s"` / `--format="%H%x09%s"` / `--format="%H %s"` with `--numstat`.
func ParseGitLogNumstat(raw string) ([]CommitRecord, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil, nil
	}

	var st numstatParserState
	for _, line := range strings.Split(normalized, "\n") {
		if err := st.consumeLine(line); err != nil {
			return nil, err
		}
	}
	st.flushCurrent()
	return st.commits, nil
}

func (s *numstatParserState) consumeLine(rawLine string) error {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		if s.inHeaderMeta {
			s.inHeaderMeta = false
		}
		return nil
	}
	if filePath, ok := parseNumstatFileLine(rawLine); ok {
		if s.current == nil {
			return fmt.Errorf("numstat entry %q appeared before any commit header", trimmed)
		}
		s.awaitingSubj = false
		s.inHeaderMeta = false
		s.addFile(filePath)
		return nil
	}
	if s.current != nil && s.awaitingSubj && !isStrictCommitHeader(rawLine) {
		if isGitMetadataLine(trimmed) {
			return nil
		}
		s.current.Subject = trimmed
		s.awaitingSubj = false
		s.inHeaderMeta = false
		return nil
	}
	if sha, subj, isDefaultHeader, ok := parseCommitHeaderLine(rawLine); ok {
		s.flushCurrent()
		s.current = &CommitRecord{SHA: sha, Subject: subj}
		s.seenFiles = make(map[string]struct{})
		s.awaitingSubj = isDefaultHeader && subj == ""
		s.inHeaderMeta = isDefaultHeader
		return nil
	}
	return nil
}

func isStrictCommitHeader(rawLine string) bool {
	line := strings.TrimPrefix(rawLine, "\x1e")
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return false
	}
	if rest, hasPrefix := strings.CutPrefix(line, "commit "); hasPrefix {
		fields := strings.Fields(rest)
		return len(fields) > 0 && isHexSHA(fields[0])
	}
	for _, sep := range []string{"\x00", "\x1f", "\t"} {
		if left, _, found := strings.Cut(line, sep); found {
			return isHexSHA(strings.TrimSpace(left))
		}
	}
	firstWord, _, _ := strings.Cut(strings.TrimSpace(line), " ")
	return len(firstWord) >= 40 && isHexSHA(firstWord)
}

func (s *numstatParserState) addFile(filePath string) {
	if filePath == "" {
		return
	}
	if _, exists := s.seenFiles[filePath]; exists {
		return
	}
	s.seenFiles[filePath] = struct{}{}
	s.current.Files = append(s.current.Files, filePath)
}

func (s *numstatParserState) flushCurrent() {
	if s.current == nil {
		return
	}
	s.commits = append(s.commits, *s.current)
	s.current = nil
	s.seenFiles = nil
	s.awaitingSubj = false
	s.inHeaderMeta = false
}

func parseCommitHeaderLine(rawLine string) (sha, subject string, isDefaultHeader, ok bool) {
	line := strings.TrimPrefix(rawLine, "\x1e")
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return "", "", false, false
	}
	if rest, hasPrefix := strings.CutPrefix(line, "commit "); hasPrefix {
		fields := strings.Fields(rest)
		if len(fields) > 0 && isHexSHA(fields[0]) {
			return fields[0], "", true, true
		}
	}
	for _, sep := range []string{"\x00", "\x1f", "\t"} {
		if left, right, found := strings.Cut(line, sep); found {
			cand := strings.TrimSpace(left)
			if isHexSHA(cand) {
				return cand, strings.TrimSpace(right), false, true
			}
		}
	}
	if left, right, found := strings.Cut(line, " "); found {
		cand := strings.TrimSpace(left)
		if isHexSHA(cand) {
			return cand, strings.TrimSpace(right), false, true
		}
	}
	if isHexSHA(strings.TrimSpace(line)) {
		return strings.TrimSpace(line), "", true, true
	}
	return "", "", false, false
}

func parseNumstatFileLine(line string) (string, bool) {
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) != 3 {
		return "", false
	}
	if !isNumstatCount(parts[0]) || !isNumstatCount(parts[1]) {
		return "", false
	}
	cleaned := normalizeNumstatPath(parts[2])
	return cleaned, cleaned != ""
}

func isNumstatCount(s string) bool {
	if s == "-" {
		return true
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isGitMetadataLine(trimmed string) bool {
	for _, prefix := range []string{"Author:", "AuthorDate:", "Commit:", "CommitDate:", "Date:", "Merge:"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func isHexSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func normalizeNumstatPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = expandGitRename(s)
	s = unquoteGitPath(s)
	norm, ok := normalizeTreeRelPath(s)
	if !ok {
		return ""
	}
	return norm
}

func expandGitRename(raw string) string {
	openIdx := strings.IndexByte(raw, '{')
	closeIdx := strings.IndexByte(raw, '}')
	if openIdx >= 0 && closeIdx > openIdx {
		inner := raw[openIdx+1 : closeIdx]
		if _, after, found := strings.Cut(inner, " => "); found {
			prefix := raw[:openIdx]
			suffix := raw[closeIdx+1:]
			joined := strings.ReplaceAll(prefix+after+suffix, "//", "/")
			return strings.TrimSpace(joined)
		}
	}
	if _, after, found := strings.Cut(raw, " => "); found {
		return strings.TrimSpace(after)
	}
	return raw
}

func unquoteGitPath(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		if unquoted, err := strconv.Unquote(raw); err == nil {
			return unquoted
		}
	}
	return raw
}

func normalizeTreeRelPath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", false
	}
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	if s == "" || s == "." {
		return "", false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func cloneCommits(commits []CommitRecord) []CommitRecord {
	if len(commits) == 0 {
		return nil
	}
	out := make([]CommitRecord, len(commits))
	for i, c := range commits {
		out[i] = CommitRecord{
			SHA:     c.SHA,
			Subject: c.Subject,
			Files:   slices.Clone(c.Files),
		}
	}
	return out
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
