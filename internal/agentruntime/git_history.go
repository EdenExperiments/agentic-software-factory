package agentruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const defaultMirrorHistoryLimit = 200

// MirrorCommitRecord represents one commit's SHA, subject, and touched file paths
// extracted from a host bare mirror for internal/codeintel co-change analysis.
type MirrorCommitRecord struct {
	SHA     string
	Subject string
	Files   []string
}

// MirrorGitHistory queries a host-managed bare git mirror exclusively using
// hardened git CLI flags (git log --numstat, git ls-tree, git cat-file).
type MirrorGitHistory struct {
	mirrorDir string
}

// NewMirrorGitHistory constructs a MirrorGitHistory reader backed by mirrorDir.
func NewMirrorGitHistory(mirrorDir string) (*MirrorGitHistory, error) {
	cleanMirror, err := cleanRequiredDirPath(mirrorDir, "mirror directory")
	if err != nil {
		return nil, err
	}
	if !dirExists(cleanMirror) {
		return nil, fmt.Errorf("mirror directory does not exist: %s", cleanMirror)
	}
	return &MirrorGitHistory{mirrorDir: cleanMirror}, nil
}

// RecentCommits returns up to limit commits reachable from ref (default HEAD)
// with deduplicated touched file paths and commit subjects.
func (h *MirrorGitHistory) RecentCommits(ctx context.Context, ref string, limit int) ([]MirrorCommitRecord, error) {
	if h == nil {
		return nil, errors.New("mirror history is nil")
	}
	targetRef, maxCount, err := normalizeHistoryArgs(ref, limit)
	if err != nil {
		return nil, err
	}
	if _, err := resolveCommitSHA(ctx, h.mirrorDir, targetRef); err != nil {
		return nil, err
	}

	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir: h.mirrorDir,
		Args: []string{
			"log",
			"-n", strconv.Itoa(maxCount),
			"--numstat",
			"--format=%x1e%H%x00%s%x00",
			"-z",
			targetRef,
			"--",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("git log numstat: %w", err)
	}
	return parseHardenedLogNumstatZ(out), nil
}

// LogNumstat returns raw `git log -n <limit> --numstat --format=commit %H%n%s`
// output for ref inside the bare mirror.
func (h *MirrorGitHistory) LogNumstat(ctx context.Context, ref string, limit int) (string, error) {
	if h == nil {
		return "", errors.New("mirror history is nil")
	}
	targetRef, maxCount, err := normalizeHistoryArgs(ref, limit)
	if err != nil {
		return "", err
	}
	if _, err := resolveCommitSHA(ctx, h.mirrorDir, targetRef); err != nil {
		return "", err
	}

	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir: h.mirrorDir,
		Args: []string{
			"log",
			"-n", strconv.Itoa(maxCount),
			"--numstat",
			"--format=commit %H%n%s",
			targetRef,
			"--",
		},
	})
	if err != nil {
		return "", fmt.Errorf("git log numstat text: %w", err)
	}
	return string(out), nil
}

// ListFilesAtRef returns sorted regular-file (non-symlink, non-submodule) paths
// at ref in the bare mirror using git ls-tree.
func (h *MirrorGitHistory) ListFilesAtRef(ctx context.Context, ref string) ([]string, error) {
	if h == nil {
		return nil, errors.New("mirror history is nil")
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = "HEAD"
	}
	commitSHA, err := resolveCommitSHA(ctx, h.mirrorDir, targetRef)
	if err != nil {
		return nil, err
	}

	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  h.mirrorDir,
		Args: []string{"ls-tree", "-r", "-z", commitSHA},
	})
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %w", commitSHA, err)
	}

	var files []string
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, entryPath, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) >= 3 && (fields[0] == "100644" || fields[0] == "100755") {
			files = append(files, entryPath)
		}
	}
	sort.Strings(files)
	return files, nil
}

// ReadFileAtRef reads the exact bytes of regular file relPath at ref via
// git ls-tree + git cat-file blob, rejecting symlinks (120000), directories,
// submodules (160000), and path traversal.
func (h *MirrorGitHistory) ReadFileAtRef(ctx context.Context, ref, relPath string) ([]byte, error) {
	if h == nil {
		return nil, errors.New("mirror history is nil")
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = "HEAD"
	}
	commitSHA, err := resolveCommitSHA(ctx, h.mirrorDir, targetRef)
	if err != nil {
		return nil, err
	}
	cleanRel, err := cleanMirrorRelPath(relPath)
	if err != nil {
		return nil, err
	}

	lsOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  h.mirrorDir,
		Args: []string{"ls-tree", "-z", commitSHA, "--", cleanRel},
	})
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s:%s: %w", commitSHA, cleanRel, err)
	}
	oid, err := extractRegularBlobOID(lsOut, cleanRel)
	if err != nil {
		return nil, err
	}

	data, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  h.mirrorDir,
		Args: []string{"cat-file", "blob", oid},
	})
	if err != nil {
		return nil, fmt.Errorf("cat-file %s (%s): %w", cleanRel, oid, err)
	}
	return data, nil
}

func extractRegularBlobOID(lsOut []byte, cleanRel string) (string, error) {
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, entryPath, ok := strings.Cut(string(rec), "\t")
		if !ok || entryPath != cleanRel {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		mode, objType, oid := fields[0], fields[1], fields[2]
		if mode == "120000" {
			return "", fmt.Errorf("refuse to read symlink entry %q via mirror cat-file", cleanRel)
		}
		if objType != "blob" || (mode != "100644" && mode != "100755") {
			return "", fmt.Errorf("path %q is not a regular file (mode=%s type=%s)", cleanRel, mode, objType)
		}
		if err := validateGitSHA(oid); err != nil {
			return "", fmt.Errorf("invalid blob oid for %q: %w", cleanRel, err)
		}
		return oid, nil
	}
	return "", fmt.Errorf("file %q not found in tree", cleanRel)
}

func normalizeHistoryArgs(ref string, limit int) (string, int, error) {
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = "HEAD"
	}
	if err := validateGitRef(targetRef); err != nil {
		return "", 0, err
	}
	if limit <= 0 {
		limit = defaultMirrorHistoryLimit
	}
	return targetRef, limit, nil
}

func cleanMirrorRelPath(relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" || strings.ContainsRune(relPath, '\x00') || strings.Contains(relPath, "\\") {
		return "", errors.New("mirror file path is invalid")
	}
	if strings.HasPrefix(relPath, "/") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("absolute mirror path %q disallowed", relPath)
	}
	clean := path.Clean(relPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("mirror path %q escapes root", relPath)
	}
	return clean, nil
}

func parseHardenedLogNumstatZ(raw []byte) []MirrorCommitRecord {
	var records []MirrorCommitRecord
	chunks := bytes.Split(raw, []byte{0x1e})
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			continue
		}
		tokens := bytes.Split(chunk, []byte{0})
		if len(tokens) < 2 {
			continue
		}
		sha := strings.TrimSpace(string(tokens[0]))
		if validateGitSHA(sha) != nil {
			continue
		}
		subject := string(tokens[1])
		files := parseNumstatZFileTokens(tokens[2:])
		records = append(records, MirrorCommitRecord{
			SHA:     sha,
			Subject: subject,
			Files:   files,
		})
	}
	return records
}

func parseNumstatZFileTokens(tokens [][]byte) []string {
	var files []string
	seen := make(map[string]struct{})
	addFile := func(p string) {
		clean := strings.TrimSpace(p)
		if clean == "" {
			return
		}
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		files = append(files, clean)
	}

	for i := 0; i < len(tokens); i++ {
		tok := strings.TrimLeft(string(tokens[i]), "\r\n")
		if tok == "" {
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		if parts[0] != "" && parts[1] != "" && parts[2] == "" {
			// Git -z rename entry: "<add>\t<del>\t\x00<old>\x00<new>\x00"
			if i+2 < len(tokens) {
				addFile(string(tokens[i+2]))
				i += 2
			}
			continue
		}
		addFile(parts[2])
	}
	return files
}
