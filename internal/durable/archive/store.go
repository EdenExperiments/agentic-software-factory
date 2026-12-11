// Package archive implements a containment-safe, secret-redacting filesystem
// artifact store (core.ArtifactStorePort) and River-scheduled WSL2 retention/GC
// across artifacts, clones, active-claim/human-wait-exempt sessions, River jobs,
// and lock-coordinated build/package cache volumes.
package archive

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
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultDirPerm  os.FileMode = 0o750
	defaultFilePerm os.FileMode = 0o600
)

var (
	// ErrInvalidSegment indicates an artifact repo, runID, or name violated segment validation.
	ErrInvalidSegment = errors.New("invalid artifact path segment")
	// ErrSymlinkEscape indicates a symlink was encountered where only regular directories/files are allowed.
	ErrSymlinkEscape = errors.New("symlink disallowed in artifact store")
)

var _ core.ArtifactStorePort = (*FSArtifactStore)(nil)

type literalEntry struct {
	name  string
	value string
}

// FSArtifactStoreOption configures optional FSArtifactStore behavior.
type FSArtifactStoreOption func(*FSArtifactStore)

// WithArtifactPerms overrides directory and file permissions used when creating artifacts.
func WithArtifactPerms(dirPerm, filePerm os.FileMode) FSArtifactStoreOption {
	return func(s *FSArtifactStore) {
		if dirPerm != 0 {
			s.dirPerm = dirPerm & 0o777
		}
		if filePerm != 0 {
			s.filePerm = filePerm & 0o777
		}
	}
}

// FSArtifactStore persists and reads per-run redacted artifacts under
// <rootDir>/<repoFullName>/<runID>/<name> using os.OpenRoot containment and
// sliding-window secretclassifier.NewRedactingWriter redaction.
type FSArtifactStore struct {
	rootDir  string
	dirPerm  os.FileMode
	filePerm os.FileMode

	mu             sync.Mutex
	globalLiterals []literalEntry
	runClassifiers map[string]*secretclassifier.Classifier
	tmpSeq         atomic.Uint64
}

// NewFSArtifactStore constructs an FSArtifactStore rooted at rootDir.
func NewFSArtifactStore(rootDir string, opts ...FSArtifactStoreOption) (*FSArtifactStore, error) {
	trimmed := strings.TrimSpace(rootDir)
	if len(trimmed) == 0 || strings.ContainsRune(trimmed, '\x00') {
		return nil, errors.New("artifact root directory must be non-empty and valid")
	}
	cleanRoot := filepath.Clean(trimmed)
	if err := os.MkdirAll(cleanRoot, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("create artifact root %q: %w", cleanRoot, err)
	}
	root, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, fmt.Errorf("open artifact root %q: %w", cleanRoot, err)
	}
	if err := root.Close(); err != nil {
		return nil, fmt.Errorf("close initial artifact root %q: %w", cleanRoot, err)
	}

	s := &FSArtifactStore{
		rootDir:        cleanRoot,
		dirPerm:        defaultDirPerm,
		filePerm:       defaultFilePerm,
		runClassifiers: make(map[string]*secretclassifier.Classifier),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// RootDir returns the cleaned root directory path of this artifact store.
func (s *FSArtifactStore) RootDir() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// RegisterRunSecret registers an exact-match per-run credential or ephemeral literal
// so all artifact writes for runID redact it alongside baseline secretclassifier rules.
func (s *FSArtifactStore) RegisterRunSecret(runID, name, literal string) error {
	if s == nil {
		return errors.New("artifact store is nil")
	}
	if _, err := validateSingleSegment("run_id", runID); err != nil {
		return err
	}
	if len(literal) == 0 {
		return nil
	}
	c := s.classifierForRun(runID)
	c.RegisterLiteral(name, literal)
	return nil
}

// RegisterGlobalSecret registers an exact-match literal redacted across all runs.
func (s *FSArtifactStore) RegisterGlobalSecret(name, literal string) error {
	if s == nil {
		return errors.New("artifact store is nil")
	}
	if len(literal) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalLiterals = append(s.globalLiterals, literalEntry{name: name, value: literal})
	for _, c := range s.runClassifiers {
		c.RegisterLiteral(name, literal)
	}
	return nil
}

// ClearRunSecrets releases the cached per-run classifier state for runID.
func (s *FSArtifactStore) ClearRunSecrets(runID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.runClassifiers, runID)
	s.mu.Unlock()
}

// WriteArtifact atomically writes data to <repoFullName>/<runID>/<name>, scrubbing
// all baseline and per-run secrets via sliding-window secretclassifier.NewRedactingWriter.
func (s *FSArtifactStore) WriteArtifact(ctx context.Context, repoFullName, runID, name string, data []byte) error {
	if s == nil {
		return errors.New("artifact store is nil")
	}
	if err := contextErr(ctx); err != nil {
		return err
	}
	repoSegs, runSeg, nameSegs, err := validateArtifactTarget(repoFullName, runID, name)
	if err != nil {
		return err
	}

	baseRoot, err := os.OpenRoot(s.rootDir)
	if err != nil {
		return fmt.Errorf("open artifact root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()

	runRoot, relName, err := s.openRunRootForWrite(baseRoot, repoSegs, runSeg, nameSegs)
	if err != nil {
		return err
	}
	defer func() { _ = runRoot.Close() }()

	return s.writeAtomicRedacted(runRoot, runSeg, relName, data)
}

// OpenWriter opens a streaming artifact writer at <repoFullName>/<runID>/<name>
// wrapped in a sliding-window secretclassifier.NewRedactingWriter.
func (s *FSArtifactStore) OpenWriter(ctx context.Context, repoFullName, runID, name string) (io.WriteCloser, error) {
	if s == nil {
		return nil, errors.New("artifact store is nil")
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	repoSegs, runSeg, nameSegs, err := validateArtifactTarget(repoFullName, runID, name)
	if err != nil {
		return nil, err
	}

	baseRoot, err := os.OpenRoot(s.rootDir)
	if err != nil {
		return nil, fmt.Errorf("open artifact root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()

	runRoot, relName, err := s.openRunRootForWrite(baseRoot, repoSegs, runSeg, nameSegs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = runRoot.Close() }()

	f, err := runRoot.OpenFile(relName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, s.filePerm)
	if err != nil {
		return nil, fmt.Errorf("open artifact %q for write: %w", relName, err)
	}

	rw := secretclassifier.NewRedactingWriter(f, s.classifierForRun(runSeg))
	return &artifactWriteCloser{
		redactor: rw,
		file:     f,
	}, nil
}

// ReadArtifact reads <repoFullName>/<runID>/<name> inside os.OpenRoot containment.
func (s *FSArtifactStore) ReadArtifact(ctx context.Context, repoFullName, runID, name string) ([]byte, error) {
	if s == nil {
		return nil, errors.New("artifact store is nil")
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	repoSegs, runSeg, nameSegs, err := validateArtifactTarget(repoFullName, runID, name)
	if err != nil {
		return nil, err
	}

	baseRoot, err := os.OpenRoot(s.rootDir)
	if err != nil {
		return nil, fmt.Errorf("open artifact root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()

	runRoot, err := openRunRootForRead(baseRoot, repoSegs, runSeg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = runRoot.Close() }()

	if err := ensureNoSymlinks(runRoot, nameSegs, true); err != nil {
		return nil, err
	}
	relName := path.Join(nameSegs...)
	f, err := runRoot.Open(relName)
	if err != nil {
		return nil, fmt.Errorf("open artifact %q: %w", relName, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat artifact %q: %w", relName, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("read artifact %q: path is a directory", relName)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read artifact %q: %w", relName, err)
	}
	return data, nil
}

// ListArtifacts lists all regular artifact paths under <repoFullName>/<runID>
// in deterministic lexical order, returning nil when the run directory does not exist.
func (s *FSArtifactStore) ListArtifacts(ctx context.Context, repoFullName, runID string) ([]string, error) {
	if s == nil {
		return nil, errors.New("artifact store is nil")
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	repoSegs, err := validateMultiSegments("repo_full_name", repoFullName)
	if err != nil {
		return nil, err
	}
	runSeg, err := validateSingleSegment("run_id", runID)
	if err != nil {
		return nil, err
	}

	baseRoot, err := os.OpenRoot(s.rootDir)
	if err != nil {
		return nil, fmt.Errorf("open artifact root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()

	runRoot, err := openRunRootForRead(baseRoot, repoSegs, runSeg)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = runRoot.Close() }()

	artifacts, err := collectRunArtifacts(ctx, runRoot)
	if err != nil {
		return nil, fmt.Errorf("list artifacts for %s/%s: %w", repoFullName, runID, err)
	}
	return artifacts, nil
}

func collectRunArtifacts(ctx context.Context, runRoot *os.Root) ([]string, error) {
	var artifacts []string
	walkErr := fs.WalkDir(runRoot.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return ctxErr
		}
		if p == "." || d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		artifacts = append(artifacts, p)
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	slices.Sort(artifacts)
	return artifacts, nil
}

func (s *FSArtifactStore) classifierForRun(runID string) *secretclassifier.Classifier {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.runClassifiers[runID]
	if !ok {
		c = secretclassifier.New()
		for _, lit := range s.globalLiterals {
			c.RegisterLiteral(lit.name, lit.value)
		}
		s.runClassifiers[runID] = c
	}
	return c
}

func (s *FSArtifactStore) openRunRootForWrite(
	baseRoot *os.Root,
	repoSegs []string,
	runSeg string,
	nameSegs []string,
) (*os.Root, string, error) {
	dirSegs := append(slices.Clone(repoSegs), runSeg)
	if err := ensureNoSymlinks(baseRoot, dirSegs, false); err != nil {
		return nil, "", err
	}
	runRelDir := path.Join(dirSegs...)
	if err := baseRoot.MkdirAll(runRelDir, s.dirPerm); err != nil {
		return nil, "", fmt.Errorf("create run artifact directory %q: %w", runRelDir, err)
	}
	runRoot, err := baseRoot.OpenRoot(runRelDir)
	if err != nil {
		return nil, "", fmt.Errorf("open run artifact root %q: %w", runRelDir, err)
	}

	if err := ensureNoSymlinks(runRoot, nameSegs, true); err != nil {
		_ = runRoot.Close()
		return nil, "", err
	}
	relName := path.Join(nameSegs...)
	if parent := path.Dir(relName); parent != "." {
		if err := runRoot.MkdirAll(parent, s.dirPerm); err != nil {
			_ = runRoot.Close()
			return nil, "", fmt.Errorf("create artifact subdirectory %q: %w", parent, err)
		}
	}
	return runRoot, relName, nil
}

func (s *FSArtifactStore) writeAtomicRedacted(runRoot *os.Root, runID, relName string, data []byte) error {
	parent := path.Dir(relName)
	tmpBase := fmt.Sprintf(".%s.tmp.%d", path.Base(relName), s.tmpSeq.Add(1))
	tmpName := tmpBase
	if parent != "." {
		tmpName = path.Join(parent, tmpBase)
	}

	f, err := runRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, s.filePerm)
	if err != nil {
		return fmt.Errorf("create temp artifact %q: %w", tmpName, err)
	}

	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = runRoot.Remove(tmpName)
		}
	}()

	rw := secretclassifier.NewRedactingWriter(f, s.classifierForRun(runID))
	var writeErr error
	if len(data) > 0 {
		_, writeErr = rw.Write(data)
	}
	redactCloseErr := rw.Close()
	fileCloseErr := f.Close()
	if err := errors.Join(writeErr, redactCloseErr, fileCloseErr); err != nil {
		return fmt.Errorf("write redacted artifact %q: %w", relName, err)
	}
	if err := runRoot.Rename(tmpName, relName); err != nil {
		return fmt.Errorf("commit artifact %q: %w", relName, err)
	}
	cleanupTmp = false
	return nil
}

func openRunRootForRead(baseRoot *os.Root, repoSegs []string, runSeg string) (*os.Root, error) {
	dirSegs := append(slices.Clone(repoSegs), runSeg)
	if err := ensureNoSymlinks(baseRoot, dirSegs, false); err != nil {
		return nil, err
	}
	runRelDir := path.Join(dirSegs...)
	runRoot, err := baseRoot.OpenRoot(runRelDir)
	if err != nil {
		return nil, fmt.Errorf("open run artifact root %q: %w", runRelDir, err)
	}
	return runRoot, nil
}

func ensureNoSymlinks(root *os.Root, segs []string, leafAllowedFile bool) error {
	cur := ""
	for i, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = path.Join(cur, seg)
		}
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect path %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlinkEscape, cur)
		}
		isLeaf := i == len(segs)-1
		if (!isLeaf || !leafAllowedFile) && !info.IsDir() {
			return fmt.Errorf("expected directory at %q", cur)
		}
	}
	return nil
}

func validateArtifactTarget(repoFullName, runID, name string) (repoSegs []string, runSeg string, nameSegs []string, err error) {
	repoSegs, err = validateMultiSegments("repo_full_name", repoFullName)
	if err != nil {
		return nil, "", nil, err
	}
	runSeg, err = validateSingleSegment("run_id", runID)
	if err != nil {
		return nil, "", nil, err
	}
	nameSegs, err = validateMultiSegments("artifact_name", name)
	if err != nil {
		return nil, "", nil, err
	}
	return repoSegs, runSeg, nameSegs, nil
}

func validateSingleSegment(field, raw string) (string, error) {
	if err := checkRawSegmentInput(field, raw); err != nil {
		return "", err
	}
	if strings.ContainsRune(raw, '/') {
		return "", fmt.Errorf("%w: %s must be a single path segment", ErrInvalidSegment, field)
	}
	if err := validateSegmentToken(field, raw); err != nil {
		return "", err
	}
	return raw, nil
}

func validateMultiSegments(field, raw string) ([]string, error) {
	if err := checkRawSegmentInput(field, raw); err != nil {
		return nil, err
	}
	if strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") {
		return nil, fmt.Errorf("%w: %s must not have leading or trailing '/'", ErrInvalidSegment, field)
	}
	segs := strings.Split(raw, "/")
	for _, seg := range segs {
		if err := validateSegmentToken(field, seg); err != nil {
			return nil, err
		}
	}
	return segs, nil
}

func checkRawSegmentInput(field, raw string) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: %s must not be empty", ErrInvalidSegment, field)
	}
	if strings.ContainsRune(raw, '\x00') {
		return fmt.Errorf("%w: %s contains null byte", ErrInvalidSegment, field)
	}
	if strings.ContainsRune(raw, '\\') {
		return fmt.Errorf("%w: %s must not contain backslash", ErrInvalidSegment, field)
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s contains control character", ErrInvalidSegment, field)
		}
	}
	return nil
}

func validateSegmentToken(field, seg string) error {
	if len(seg) == 0 {
		return fmt.Errorf("%w: %s contains empty segment", ErrInvalidSegment, field)
	}
	if strings.TrimSpace(seg) != seg {
		return fmt.Errorf("%w: %s segment %q has leading or trailing whitespace", ErrInvalidSegment, field, seg)
	}
	if seg == "." || seg == ".." {
		return fmt.Errorf("%w: %s contains traversal segment %q", ErrInvalidSegment, field, seg)
	}
	return nil
}

type artifactWriteCloser struct {
	mu       sync.Mutex
	redactor *secretclassifier.RedactingWriter
	file     *os.File
	closed   bool
}

func (w *artifactWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	return w.redactor.Write(p)
}

func (w *artifactWriteCloser) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	redactErr := w.redactor.Close()
	fileErr := w.file.Close()
	return errors.Join(redactErr, fileErr)
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
