package agentruntime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxBundleBytes caps compressed bundle ingestion size at 50 MiB.
	MaxBundleBytes int64 = 50 << 20

	// MaxSingleBlobBytes caps any single unpacked blob introduced by a bundle at 2 MiB.
	MaxSingleBlobBytes int64 = 2 << 20

	// MaxTotalUnpackedBytes caps total unpacked object bytes introduced by a bundle at 100 MiB.
	MaxTotalUnpackedBytes int64 = 100 << 20

	// DefaultBundleInspectTimeout bounds temporary pack indexing and inspection.
	DefaultBundleInspectTimeout = 30 * time.Second

	maxSymlinkResolutionHops = 40
)

// BundleIngestReq configures hardened host-side git bundle verification and fetch.
type BundleIngestReq struct {
	BundlePath            string
	PristineRepoDir       string
	BaseSHA               string
	TargetRef             string
	AllowGitmodules       bool
	MaxBundleBytes        int64
	MaxSingleBlobBytes    int64
	MaxTotalUnpackedBytes int64
	InspectTimeout        time.Duration
}

// BundleIngestResult summarizes the verified bundle fetch into the pristine host clone.
type BundleIngestResult struct {
	FetchHeadSHA       string
	BundleBytes        int64
	NewObjectCount     int
	TotalUnpackedBytes int64
	MaxBlobBytes       int64
	ValidatedSymlinks  int
}

type packInspectSummary struct {
	NewObjectCount     int
	TotalUnpackedBytes int64
	MaxBlobBytes       int64
}

// IngestBundle enforces compressed size caps, pre-inspects pack objects inside an
// isolated temporary object store for single-blob and total-unpacked decompression bombs,
// fetches into the pristine host-owned clone with hardened flags, verifies base ancestry,
// rejects .gitmodules/submodules unless allowed, and validates all 120000 symlink entries.
func IngestBundle(ctx context.Context, req BundleIngestReq) (BundleIngestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := normalizeBundleReq(req)
	if err != nil {
		return BundleIngestResult{}, err
	}

	bundleSize, err := statBundleRegularFile(cfg.BundlePath, cfg.MaxBundleBytes)
	if err != nil {
		return BundleIngestResult{}, err
	}
	if err := ensureCommitExists(ctx, cfg.PristineRepoDir, cfg.BaseSHA); err != nil {
		return BundleIngestResult{}, fmt.Errorf("pristine clone missing base_sha %s: %w", cfg.BaseSHA, err)
	}

	summary, err := inspectBundlePackIsolated(ctx, cfg, bundleSize)
	if err != nil {
		return BundleIngestResult{}, err
	}

	fetchHeadSHA, err := fetchBundleIntoPristine(ctx, cfg)
	if err != nil {
		return BundleIngestResult{}, err
	}
	if !isCommitAncestor(ctx, cfg.PristineRepoDir, cfg.BaseSHA, fetchHeadSHA) {
		_ = os.Remove(filepath.Join(cfg.PristineRepoDir, ".git", "FETCH_HEAD"))
		return BundleIngestResult{}, newTerminalPolicyError(
			"bundle_ancestry_violation",
			fmt.Sprintf("base_sha %s is not an ancestor of FETCH_HEAD %s", cfg.BaseSHA, fetchHeadSHA),
			nil,
		)
	}
	if !cfg.AllowGitmodules {
		if err := verifyNoGitmodulesOrSubmoduleEdits(ctx, cfg.PristineRepoDir, cfg.BaseSHA, fetchHeadSHA); err != nil {
			_ = os.Remove(filepath.Join(cfg.PristineRepoDir, ".git", "FETCH_HEAD"))
			return BundleIngestResult{}, err
		}
	}

	symCount, err := ValidateTreeSymlinks(ctx, cfg.PristineRepoDir, fetchHeadSHA)
	if err != nil {
		_ = os.Remove(filepath.Join(cfg.PristineRepoDir, ".git", "FETCH_HEAD"))
		return BundleIngestResult{}, err
	}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cfg.PristineRepoDir,
		Args: []string{"checkout", "--detach", fetchHeadSHA},
	}); err != nil {
		return BundleIngestResult{}, fmt.Errorf("checkout validated FETCH_HEAD: %w", err)
	}

	return BundleIngestResult{
		FetchHeadSHA:       fetchHeadSHA,
		BundleBytes:        bundleSize,
		NewObjectCount:     summary.NewObjectCount,
		TotalUnpackedBytes: summary.TotalUnpackedBytes,
		MaxBlobBytes:       summary.MaxBlobBytes,
		ValidatedSymlinks:  symCount,
	}, nil
}

func normalizeBundleReq(req BundleIngestReq) (BundleIngestReq, error) {
	if strings.TrimSpace(req.BundlePath) == "" || strings.ContainsRune(req.BundlePath, '\x00') {
		return BundleIngestReq{}, errors.New("bundle path is required")
	}
	absBundle, err := filepath.Abs(filepath.Clean(req.BundlePath))
	if err != nil {
		return BundleIngestReq{}, fmt.Errorf("resolve bundle path: %w", err)
	}
	cleanRepo, err := cleanRequiredDirPath(req.PristineRepoDir, "pristine repo directory")
	if err != nil {
		return BundleIngestReq{}, err
	}
	if err := validateGitSHA(req.BaseSHA); err != nil {
		return BundleIngestReq{}, fmt.Errorf("invalid base_sha: %w", err)
	}
	targetRef := strings.TrimSpace(req.TargetRef)
	if targetRef == "" {
		targetRef = "HEAD"
	}
	if err := validateGitRef(targetRef); err != nil {
		return BundleIngestReq{}, fmt.Errorf("invalid target_ref: %w", err)
	}

	out := req
	out.BundlePath = absBundle
	out.PristineRepoDir = cleanRepo
	out.TargetRef = targetRef
	if out.MaxBundleBytes <= 0 {
		out.MaxBundleBytes = MaxBundleBytes
	}
	if out.MaxSingleBlobBytes <= 0 {
		out.MaxSingleBlobBytes = MaxSingleBlobBytes
	}
	if out.MaxTotalUnpackedBytes <= 0 {
		out.MaxTotalUnpackedBytes = MaxTotalUnpackedBytes
	}
	if out.InspectTimeout <= 0 {
		out.InspectTimeout = DefaultBundleInspectTimeout
	}
	return out, nil
}

func statBundleRegularFile(bundlePath string, maxBytes int64) (int64, error) {
	info, err := os.Lstat(bundlePath)
	if err != nil {
		return 0, fmt.Errorf("lstat bundle %s: %w", bundlePath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, newTerminalPolicyError("bundle_not_regular_file", "bundle path must be a regular non-symlink file", nil)
	}
	if info.Size() <= 0 {
		return 0, newTerminalPolicyError("bundle_empty", "bundle file must not be empty", nil)
	}
	if info.Size() > maxBytes {
		return 0, newTerminalPolicyError(
			"bundle_size_exceeded",
			fmt.Sprintf("bundle size %d exceeds cap %d bytes", info.Size(), maxBytes),
			nil,
		)
	}
	return info.Size(), nil
}

func inspectBundlePackIsolated(ctx context.Context, cfg BundleIngestReq, bundleSize int64) (packInspectSummary, error) {
	rootDir := filepath.Dir(cfg.BundlePath)
	fileName := filepath.Base(cfg.BundlePath)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return packInspectSummary{}, fmt.Errorf("open bundle root: %w", err)
	}
	defer func() { _ = root.Close() }()

	bf, err := root.Open(fileName)
	if err != nil {
		return packInspectSummary{}, fmt.Errorf("open bundle file: %w", err)
	}
	defer func() { _ = bf.Close() }()

	reader := bufio.NewReader(io.LimitReader(bf, cfg.MaxBundleBytes+1))
	if err := validateBundleHeader(reader, cfg.TargetRef); err != nil {
		return packInspectSummary{}, err
	}

	stageDir, err := os.MkdirTemp("", "factory-bundle-stage-*")
	if err != nil {
		return packInspectSummary{}, fmt.Errorf("create bundle stage dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:     stageDir,
		Args:    []string{"init", "--bare"},
		Timeout: cfg.InspectTimeout,
	}); err != nil {
		return packInspectSummary{}, fmt.Errorf("init bundle stage repo: %w", err)
	}

	altObjDir := filepath.Join(cfg.PristineRepoDir, ".git", "objects")
	packPath := filepath.Join(stageDir, "objects", "pack", "bundle.pack")
	idxPath := filepath.Join(stageDir, "objects", "pack", "bundle.idx")
	altEnv := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + altObjDir}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:          stageDir,
		Env:          altEnv,
		ExtraConfigs: []string{"-c", "pack.threads=1", "-c", "pack.deltaCacheLimit=32m"},
		Stdin:        io.LimitReader(reader, bundleSize+1),
		Timeout:      cfg.InspectTimeout,
		Args: []string{
			"index-pack", "--stdin", "--fix-thin", "--strict", "--fsck-objects", packPath,
		},
	}); err != nil {
		return packInspectSummary{}, newTerminalPolicyError("bundle_pack_invalid", "bundle pack verification failed", err)
	}

	oids, err := listPackOIDs(ctx, stageDir, idxPath, altEnv, cfg.InspectTimeout)
	if err != nil {
		return packInspectSummary{}, err
	}
	return checkUnpackedCaps(ctx, cfg, stageDir, altEnv, oids)
}

func validateBundleHeader(reader *bufio.Reader, targetRef string) error {
	header, err := readBundleHeaderLine(reader, "unable to read bundle header")
	if err != nil {
		return err
	}
	if header != "# v2 git bundle" && header != "# v3 git bundle" {
		return newTerminalPolicyError("bundle_invalid_header", fmt.Sprintf("unsupported bundle header %q", header), nil)
	}

	foundTarget := false
	for {
		trimmed, err := readBundleHeaderLine(reader, "bundle header truncated before pack stream")
		if err != nil {
			return err
		}
		if trimmed == "" {
			break
		}
		if isTargetBundleRefLine(trimmed, targetRef) {
			foundTarget = true
		}
	}
	if !foundTarget {
		return newTerminalPolicyError("bundle_missing_target_ref", fmt.Sprintf("bundle does not advertise ref %q", targetRef), nil)
	}
	return nil
}

func isTargetBundleRefLine(trimmed, targetRef string) bool {
	if strings.HasPrefix(trimmed, "@") || strings.HasPrefix(trimmed, "-") {
		return false
	}
	fields := strings.Fields(trimmed)
	return len(fields) == 2 && validateGitSHA(fields[0]) == nil && fields[1] == targetRef
}

func readBundleHeaderLine(reader *bufio.Reader, readErrMsg string) (string, error) {
	const maxHeaderLineBytes = 64 << 10
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", newTerminalPolicyError("bundle_invalid_header", readErrMsg, err)
	}
	if len(line) > maxHeaderLineBytes {
		return "", newTerminalPolicyError("bundle_invalid_header", "bundle header line exceeds limit", nil)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func listPackOIDs(
	ctx context.Context,
	stageDir, idxPath string,
	altEnv []string,
	timeout time.Duration,
) ([]string, error) {
	vpOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:     stageDir,
		Env:     altEnv,
		Timeout: timeout,
		Args:    []string{"verify-pack", "-v", "--", idxPath},
	})
	if err != nil {
		return nil, newTerminalPolicyError("bundle_verify_pack_failed", "verify-pack failed on bundle", err)
	}
	var oids []string
	for _, line := range strings.Split(string(vpOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if validateGitSHA(fields[0]) == nil && isGitObjectType(fields[1]) {
			oids = append(oids, fields[0])
		}
	}
	return oids, nil
}

func isGitObjectType(kind string) bool {
	switch kind {
	case "blob", "tree", "commit", "tag":
		return true
	default:
		return false
	}
}

func checkUnpackedCaps(
	ctx context.Context,
	cfg BundleIngestReq,
	stageDir string,
	altEnv []string,
	oids []string,
) (packInspectSummary, error) {
	if len(oids) == 0 {
		return packInspectSummary{}, nil
	}
	input := strings.Join(oids, "\n") + "\n"

	existingSet, err := queryExistingObjects(ctx, cfg.PristineRepoDir, input, cfg.InspectTimeout)
	if err != nil {
		return packInspectSummary{}, err
	}

	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:     stageDir,
		Env:     altEnv,
		Stdin:   strings.NewReader(input),
		Timeout: cfg.InspectTimeout,
		Args:    []string{"cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)"},
	})
	if err != nil {
		return packInspectSummary{}, fmt.Errorf("inspect unpacked object sizes: %w", err)
	}

	return evaluateObjectSizeCaps(string(out), existingSet, cfg)
}

func queryExistingObjects(
	ctx context.Context,
	repoDir, input string,
	timeout time.Duration,
) (map[string]struct{}, error) {
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:     repoDir,
		Stdin:   strings.NewReader(input),
		Timeout: timeout,
		Args:    []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
	})
	if err != nil {
		return nil, fmt.Errorf("check existing base objects: %w", err)
	}
	existing := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] != "missing" {
			existing[fields[0]] = struct{}{}
		}
	}
	return existing, nil
}

func evaluateObjectSizeCaps(
	raw string,
	existingSet map[string]struct{},
	cfg BundleIngestReq,
) (packInspectSummary, error) {
	var summary packInspectSummary
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		oid, objType := fields[0], fields[1]
		if _, alreadyInBase := existingSet[oid]; alreadyInBase {
			continue
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return packInspectSummary{}, newTerminalPolicyError("bundle_invalid_object_size", fmt.Sprintf("invalid size for %s", oid), err)
		}
		summary.NewObjectCount++
		if objType == "blob" && size > summary.MaxBlobBytes {
			summary.MaxBlobBytes = size
		}
		if objType == "blob" && size > cfg.MaxSingleBlobBytes {
			return packInspectSummary{}, newTerminalPolicyError(
				"bundle_blob_size_exceeded",
				fmt.Sprintf("blob %s unpacked size %d exceeds cap %d bytes", oid, size, cfg.MaxSingleBlobBytes),
				nil,
			)
		}
		summary.TotalUnpackedBytes += size
		if summary.TotalUnpackedBytes > cfg.MaxTotalUnpackedBytes {
			return packInspectSummary{}, newTerminalPolicyError(
				"bundle_unpacked_size_exceeded",
				fmt.Sprintf("total unpacked bundle bytes %d exceeds cap %d bytes", summary.TotalUnpackedBytes, cfg.MaxTotalUnpackedBytes),
				nil,
			)
		}
	}
	return summary, nil
}

func fetchBundleIntoPristine(ctx context.Context, cfg BundleIngestReq) (string, error) {
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir: cfg.PristineRepoDir,
		ExtraConfigs: []string{
			"-c", "fetch.fsckObjects=true",
			"-c", "transfer.fsckObjects=true",
			"-c", "gc.auto=0",
			"-c", "protocol.allow=never",
			"-c", "protocol.file.allow=always",
		},
		Args: []string{"fetch", "--", cfg.BundlePath, cfg.TargetRef},
	}); err != nil {
		return "", newTerminalPolicyError("bundle_fetch_failed", "hardened bundle fetch failed", err)
	}
	return resolveCommitSHA(ctx, cfg.PristineRepoDir, "FETCH_HEAD")
}

func verifyNoGitmodulesOrSubmoduleEdits(ctx context.Context, repoDir, baseSHA, headSHA string) error {
	nameOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"diff", "--name-only", "-z", baseSHA + ".." + headSHA},
	})
	if err != nil {
		return fmt.Errorf("diff changed files: %w", err)
	}
	for _, entry := range bytes.Split(nameOut, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		p := string(entry)
		if p == ".gitmodules" || strings.EqualFold(path.Base(p), ".gitmodules") {
			return newTerminalPolicyError("bundle_gitmodules_disallowed", fmt.Sprintf("changes to %s are disallowed", p), nil)
		}
	}

	rawOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"diff", "--raw", "-z", baseSHA + ".." + headSHA},
	})
	if err != nil {
		return fmt.Errorf("diff raw tree modes: %w", err)
	}
	for _, token := range bytes.Split(rawOut, []byte{0}) {
		fields := strings.Fields(string(token))
		if len(fields) >= 5 && strings.HasPrefix(fields[0], ":") && len(fields[0]) == 7 && fields[1] == "160000" {
			return newTerminalPolicyError("bundle_submodule_disallowed", "gitlink (160000) submodule changes are disallowed", nil)
		}
	}
	return nil
}

type treeSymlinkEntry struct {
	Path   string
	Target string
}

// ValidateTreeSymlinks inspects every 120000 symlink entry in ref inside repoDir
// via git ls-tree and git cat-file -p, rejecting absolute targets, backslash/NUL
// payloads, escaping relative paths, escaping symlink chains, and symlink loops.
func ValidateTreeSymlinks(ctx context.Context, repoDir, ref string) (int, error) {
	cleanRepo, err := cleanRequiredDirPath(repoDir, "repo directory")
	if err != nil {
		return 0, err
	}
	if err := validateGitRef(ref); err != nil {
		return 0, err
	}

	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanRepo,
		Args: []string{"ls-tree", "-r", "-z", ref},
	})
	if err != nil {
		return 0, fmt.Errorf("ls-tree %s: %w", ref, err)
	}

	entries, err := readSymlinkEntries(ctx, cleanRepo, out)
	if err != nil {
		return 0, err
	}
	symlinkTargets := make(map[string]string, len(entries))
	for _, e := range entries {
		symlinkTargets[e.Path] = e.Target
	}
	for _, e := range entries {
		if err := validateSingleSymlink(e.Path, e.Target, symlinkTargets); err != nil {
			return 0, err
		}
	}
	return len(entries), nil
}

func readSymlinkEntries(ctx context.Context, repoDir string, lsTreeOut []byte) ([]treeSymlinkEntry, error) {
	var entries []treeSymlinkEntry
	for _, rec := range bytes.Split(lsTreeOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, entryPath, ok := strings.Cut(string(rec), "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 || fields[0] != "120000" {
			continue
		}
		oid := fields[2]
		if err := validateGitSHA(oid); err != nil {
			return nil, fmt.Errorf("invalid symlink object id %q: %w", oid, err)
		}
		targetBytes, _, err := runHardenedGit(ctx, gitExecOpts{
			Dir:  repoDir,
			Args: []string{"cat-file", "-p", oid},
		})
		if err != nil {
			return nil, fmt.Errorf("read symlink target %s (%s): %w", entryPath, oid, err)
		}
		entries = append(entries, treeSymlinkEntry{
			Path:   entryPath,
			Target: string(targetBytes),
		})
	}
	return entries, nil
}

func validateSingleSymlink(entryPath, target string, allSymlinks map[string]string) error {
	if err := checkSymlinkTargetSyntax(entryPath, target); err != nil {
		return err
	}
	parent := path.Dir(entryPath)
	if parent == "." {
		parent = ""
	}
	_, err := resolveRepoSymlink(parent, target, allSymlinks, 0, entryPath)
	return err
}

func checkSymlinkTargetSyntax(entryPath, target string) error {
	if target == "" || strings.ContainsAny(target, "\x00\r\n\\") {
		return newTerminalPolicyError("bundle_symlink_invalid", fmt.Sprintf("invalid symlink target on %q", entryPath), nil)
	}
	if strings.HasPrefix(target, "/") {
		return newTerminalPolicyError("bundle_symlink_escape", fmt.Sprintf("absolute symlink target %q on %q disallowed", target, entryPath), nil)
	}
	return nil
}

func resolveRepoSymlink(
	startDir, target string,
	allSymlinks map[string]string,
	depth int,
	originPath string,
) (string, error) {
	if depth > maxSymlinkResolutionHops {
		return "", newTerminalPolicyError("bundle_symlink_loop", fmt.Sprintf("symlink resolution loop from %q", originPath), nil)
	}
	stack := initSymlinkStack(startDir)
	for _, seg := range strings.Split(target, "/") {
		nextStack, err := advanceSymlinkSegment(stack, seg, allSymlinks, depth, originPath, target)
		if err != nil {
			return "", err
		}
		stack = nextStack
	}
	return strings.Join(stack, "/"), nil
}

func initSymlinkStack(startDir string) []string {
	if startDir == "" || startDir == "." {
		return nil
	}
	return strings.Split(startDir, "/")
}

func advanceSymlinkSegment(
	stack []string,
	seg string,
	allSymlinks map[string]string,
	depth int,
	originPath, fullTarget string,
) ([]string, error) {
	switch seg {
	case "", ".":
		return stack, nil
	case "..":
		if len(stack) == 0 {
			return nil, newTerminalPolicyError(
				"bundle_symlink_escape",
				fmt.Sprintf("symlink %q target %q escapes repository root", originPath, fullTarget),
				nil,
			)
		}
		return stack[:len(stack)-1], nil
	default:
		next := make([]string, len(stack)+1)
		copy(next, stack)
		next[len(stack)] = seg
		candidate := strings.Join(next, "/")
		nextTarget, isSym := allSymlinks[candidate]
		if !isSym {
			return next, nil
		}
		if err := checkSymlinkTargetSyntax(candidate, nextTarget); err != nil {
			return nil, err
		}
		nextStart := strings.Join(stack, "/")
		resolved, err := resolveRepoSymlink(nextStart, nextTarget, allSymlinks, depth+1, originPath)
		if err != nil {
			return nil, err
		}
		return initSymlinkStack(resolved), nil
	}
}

// MaterializeReadOnlyWorktree validates all tree symlinks at ref in repoDir, then
// creates a self-contained checkout in targetDir using core.symlinks=true only after
// symlink validation has passed, preserving shallow base history for Tier-0 tools.
func MaterializeReadOnlyWorktree(ctx context.Context, repoDir, targetDir, ref string) error {
	cleanRepo, cleanTarget, targetSHA, err := prepareMaterializeTarget(ctx, repoDir, targetDir, ref)
	if err != nil {
		return err
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanTarget,
		Args: []string{"init"},
	}); err != nil {
		return fmt.Errorf("init materialized worktree: %w", err)
	}

	baseSHA, hasBase, depth := resolveMaterializeBaseDepth(ctx, cleanRepo, targetSHA)
	repoURL := (&url.URL{Scheme: "file", Path: cleanRepo}).String()
	if err := fetchShallowFromLocal(ctx, cleanTarget, repoURL, targetSHA, depth); err != nil {
		return err
	}
	if hasBase {
		if err := pinMaterializedBase(ctx, cleanTarget, repoURL, baseSHA); err != nil {
			return err
		}
	}

	// Only enable core.symlinks=true AFTER ValidateTreeSymlinks passed above.
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:          cleanTarget,
		ExtraConfigs: []string{"-c", "core.symlinks=true"},
		Args:         []string{"checkout", "--detach", targetSHA},
	}); err != nil {
		return fmt.Errorf("checkout materialized worktree: %w", err)
	}

	stripOriginAndFetchHead(ctx, cleanTarget)
	return nil
}

func prepareMaterializeTarget(ctx context.Context, repoDir, targetDir, ref string) (string, string, string, error) {
	cleanRepo, err := cleanRequiredDirPath(repoDir, "repo directory")
	if err != nil {
		return "", "", "", err
	}
	cleanTarget, err := cleanRequiredDirPath(targetDir, "target directory")
	if err != nil {
		return "", "", "", err
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = "HEAD"
	}
	targetSHA, err := resolveCommitSHA(ctx, cleanRepo, targetRef)
	if err != nil {
		return "", "", "", err
	}
	if _, err := ValidateTreeSymlinks(ctx, cleanRepo, targetSHA); err != nil {
		return "", "", "", err
	}
	if err := ensureFreshGitTargetDir(cleanTarget); err != nil {
		return "", "", "", err
	}
	return cleanRepo, cleanTarget, targetSHA, nil
}

func pinMaterializedBase(ctx context.Context, targetDir, repoURL, baseSHA string) error {
	if err := ensureCommitExists(ctx, targetDir, baseSHA); err != nil {
		if fetchErr := fetchShallowFromLocal(ctx, targetDir, repoURL, baseSHA, 1); fetchErr != nil {
			return fetchErr
		}
	}
	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  targetDir,
		Args: []string{"update-ref", factoryBaseRef, baseSHA},
	}); err != nil {
		return fmt.Errorf("pin materialized %s: %w", factoryBaseRef, err)
	}
	return nil
}

func resolveMaterializeBaseDepth(ctx context.Context, repoDir, targetSHA string) (string, bool, int) {
	baseSHA, err := resolveCommitSHA(ctx, repoDir, factoryBaseRef)
	if err != nil || !isCommitAncestor(ctx, repoDir, baseSHA, targetSHA) {
		return "", false, 1
	}
	dist, err := revListCount(ctx, repoDir, baseSHA+".."+targetSHA)
	if err != nil {
		return baseSHA, true, 1
	}
	return baseSHA, true, dist + 1
}
