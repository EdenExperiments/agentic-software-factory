package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const (
	defaultGitTimeout      = 2 * time.Minute
	testChangeTrailerKey   = "Factory-Test-Change"
	gitmodulesBasename     = ".gitmodules"
	gitSubmoduleMode       = "160000"
	goPackageRootMarker    = "."
	tier0PackagePrefix     = "pkg/"
	tier0ExactPackageDir   = "pkg"
	defaultHeadFallbackRef = "HEAD"
)

// InspectDiff inspects baseRef..headRef in a pristine host repository clone
// using hardened git commands and validates symlinks and submodule additions.
func InspectDiff(ctx context.Context, repoDir, baseRef, headRef string) (DiffSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cleanRepo, err := cleanExistingDir(repoDir)
	if err != nil {
		return DiffSummary{}, err
	}
	baseSHA, headSHA, err := resolveBaseAndHeadSHAs(ctx, cleanRepo, baseRef, headRef)
	if err != nil {
		return DiffSummary{}, err
	}

	summary := DiffSummary{
		BaseSHA: baseSHA,
		HeadSHA: headSHA,
	}
	if baseSHA == headSHA {
		return summary, nil
	}

	if err := populateNumstat(ctx, cleanRepo, baseSHA, headSHA, &summary); err != nil {
		return DiffSummary{}, err
	}
	if err := populateNameStatus(ctx, cleanRepo, baseSHA, headSHA, &summary); err != nil {
		return DiffSummary{}, err
	}
	if err := populateRawDiffAndModes(ctx, cleanRepo, baseSHA, headSHA, &summary); err != nil {
		return DiffSummary{}, err
	}
	if err := populateSymlinkCheck(ctx, cleanRepo, headSHA, &summary); err != nil {
		return DiffSummary{}, err
	}
	if err := populateCommits(ctx, cleanRepo, baseSHA, headSHA, &summary); err != nil {
		return DiffSummary{}, err
	}
	populateDerivedGoTargets(&summary)
	return summary, nil
}

// ScanSecrets scans unified diff hunks, commit messages, and commit trailers using
// pkg/secretclassifier and returns structured findings without raw secret values.
func ScanSecrets(summary DiffSummary, extraLiterals []string) []SecretFindingSummary {
	classifier := secretclassifier.New()
	for idx, lit := range extraLiterals {
		if strings.TrimSpace(lit) != "" {
			classifier.RegisterLiteral(fmt.Sprintf("gate_lit_%d", idx), lit)
		}
	}

	var findings []SecretFindingSummary
	for _, f := range classifier.ScanDiff(summary.RawDiff) {
		findings = append(findings, SecretFindingSummary{
			Location: "diff",
			Rule:     f.Rule,
			Line:     f.Line,
		})
	}
	for _, c := range summary.Commits {
		msg := formatCommitScanText(c)
		for _, f := range classifier.Scan(msg) {
			findings = append(findings, SecretFindingSummary{
				Location: "commit:" + c.SHA,
				Rule:     f.Rule,
				Line:     f.Line,
			})
		}
	}
	return findings
}

func formatCommitScanText(c CommitInfo) string {
	if c.Body == "" {
		return c.Subject
	}
	return c.Subject + "\n\n" + c.Body
}

func cleanExistingDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("repo directory is required")
	}
	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve repo directory: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat repo directory %s: %w", abs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("repo path %s is not a directory", abs)
	}
	return abs, nil
}

func resolveBaseAndHeadSHAs(ctx context.Context, repoDir, baseRef, headRef string) (string, string, error) {
	bRef := strings.TrimSpace(baseRef)
	if bRef == "" {
		return "", "", errors.New("base_sha is required")
	}
	hRef := strings.TrimSpace(headRef)
	if hRef == "" {
		hRef = defaultHeadFallbackRef
	}
	baseSHA, err := resolveGitCommit(ctx, repoDir, bRef)
	if err != nil {
		return "", "", fmt.Errorf("resolve base ref %q: %w", bRef, err)
	}
	headSHA, err := resolveGitCommit(ctx, repoDir, hRef)
	if err != nil {
		return "", "", fmt.Errorf("resolve head ref %q: %w", hRef, err)
	}
	return baseSHA, headSHA, nil
}

func resolveGitCommit(ctx context.Context, repoDir, ref string) (string, error) {
	if err := validateSafeGitRef(ref); err != nil {
		return "", err
	}
	out, err := runHardenedGit(ctx, repoDir, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if err := validateHexSHA(sha); err != nil {
		return "", err
	}
	return sha, nil
}

func validateSafeGitRef(ref string) error {
	if ref == "" || strings.ContainsRune(ref, '\x00') {
		return errors.New("git ref is empty")
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") {
		return fmt.Errorf("git ref %q has invalid prefix", ref)
	}
	if strings.ContainsAny(ref, " \t\r\n\\~^:?*[") {
		return fmt.Errorf("git ref %q contains forbidden characters", ref)
	}
	if hasForbiddenGitRefSeq(ref) {
		return fmt.Errorf("git ref %q has invalid syntax", ref)
	}
	return nil
}

func hasForbiddenGitRefSeq(ref string) bool {
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") || strings.Contains(ref, "/.") {
		return true
	}
	return strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock")
}

func validateHexSHA(sha string) error {
	if len(sha) != 40 && len(sha) != 64 {
		return fmt.Errorf("expected 40 or 64 hex chars, got %d", len(sha))
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("invalid lowercase hex character in sha %q", sha)
		}
	}
	return nil
}

func runHardenedGit(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultGitTimeout)
	defer cancel()

	// Literal leading hardened git flags keep Semgrep go-hardened-git-flags-reminder happy.
	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = agentruntime.HardenedGitEnv()
	if stdin != nil {
		cmd.Stdin = stdin
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		sub := "git"
		if len(args) > 0 {
			sub = "git " + args[0]
		}
		redacted := redactReportText(stderrBuf.String(), nil)
		if redacted == "" {
			return stdoutBuf.Bytes(), fmt.Errorf("%s failed: %w", sub, err)
		}
		return stdoutBuf.Bytes(), fmt.Errorf("%s failed: %s: %w", sub, redacted, err)
	}
	return stdoutBuf.Bytes(), nil
}

func populateNumstat(ctx context.Context, repoDir, baseSHA, headSHA string, summary *DiffSummary) error {
	out, err := runHardenedGit(ctx, repoDir, nil, "diff", "--numstat", "-z", baseSHA, headSHA)
	if err != nil {
		return fmt.Errorf("git diff --numstat: %w", err)
	}
	parseNumstatZ(out, summary)
	summary.TotalDiffLines = summary.AddedLines + summary.DeletedLines
	return nil
}

func parseNumstatZ(raw []byte, summary *DiffSummary) {
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		filePath := parts[2]
		if filePath == "" && i+2 < len(tokens) {
			filePath = string(tokens[i+2])
			i += 2
		}
		filePath = normalizeRepoPath(filePath)
		if filePath == "" {
			continue
		}
		recordNumstatEntry(parts[0], parts[1], filePath, summary)
	}
}

func recordNumstatEntry(addedStr, deletedStr, filePath string, summary *DiffSummary) {
	summary.FilesChangedCount++
	if addedStr == "-" || deletedStr == "-" {
		summary.BinaryFiles = append(summary.BinaryFiles, filePath)
		return
	}
	if a, err := strconv.Atoi(addedStr); err == nil && a > 0 {
		summary.AddedLines += a
	}
	if d, err := strconv.Atoi(deletedStr); err == nil && d > 0 {
		summary.DeletedLines += d
	}
}

func populateNameStatus(ctx context.Context, repoDir, baseSHA, headSHA string, summary *DiffSummary) error {
	out, err := runHardenedGit(ctx, repoDir, nil, "diff", "--name-status", "-z", "-M", baseSHA, headSHA)
	if err != nil {
		return fmt.Errorf("git diff --name-status: %w", err)
	}
	parseNameStatusZ(out, summary)
	return nil
}

func parseNameStatusZ(raw []byte, summary *DiffSummary) {
	tokens := bytes.Split(raw, []byte{0})
	changedSeen := make(map[string]struct{})
	existingSeen := make(map[string]struct{})

	for i := 0; i < len(tokens); {
		status := string(tokens[i])
		if status == "" {
			i++
			continue
		}
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+2 >= len(tokens) {
				break
			}
			fromPath := normalizeRepoPath(string(tokens[i+1]))
			toPath := normalizeRepoPath(string(tokens[i+2]))
			i += 3
			recordRenameEntry(status, fromPath, toPath, changedSeen, existingSeen, summary)
			continue
		}
		if i+1 >= len(tokens) {
			break
		}
		filePath := normalizeRepoPath(string(tokens[i+1]))
		i += 2
		recordSingleStatusEntry(status, filePath, changedSeen, existingSeen, summary)
	}
}

func recordRenameEntry(
	status, fromPath, toPath string,
	changedSeen, existingSeen map[string]struct{},
	summary *DiffSummary,
) {
	if strings.HasPrefix(status, "R") && fromPath != "" && toPath != "" {
		summary.RenamedFiles = append(summary.RenamedFiles, RenamedFile{From: fromPath, To: toPath})
	}
	markGitmodulesIfMatch(fromPath, summary)
	markGitmodulesIfMatch(toPath, summary)
	if toPath != "" {
		appendUniquePath(&summary.ChangedFiles, changedSeen, toPath)
		appendUniquePath(&summary.ExistingChangedFiles, existingSeen, toPath)
	}
	if fromPath != "" && strings.HasPrefix(status, "R") {
		appendUniquePath(&summary.ChangedFiles, changedSeen, fromPath)
	}
}

func recordSingleStatusEntry(
	status, filePath string,
	changedSeen, existingSeen map[string]struct{},
	summary *DiffSummary,
) {
	if filePath == "" {
		return
	}
	markGitmodulesIfMatch(filePath, summary)
	appendUniquePath(&summary.ChangedFiles, changedSeen, filePath)

	switch {
	case strings.HasPrefix(status, "A"):
		summary.AddedFiles = append(summary.AddedFiles, filePath)
		appendUniquePath(&summary.ExistingChangedFiles, existingSeen, filePath)
	case strings.HasPrefix(status, "D"):
		summary.DeletedFiles = append(summary.DeletedFiles, filePath)
	default:
		summary.ModifiedFiles = append(summary.ModifiedFiles, filePath)
		appendUniquePath(&summary.ExistingChangedFiles, existingSeen, filePath)
	}
}

func markGitmodulesIfMatch(filePath string, summary *DiffSummary) {
	if filePath != "" && strings.EqualFold(path.Base(filePath), gitmodulesBasename) {
		summary.HasGitmodules = true
	}
}

func appendUniquePath(dst *[]string, seen map[string]struct{}, p string) {
	if _, ok := seen[p]; ok {
		return
	}
	seen[p] = struct{}{}
	*dst = append(*dst, p)
}

func populateRawDiffAndModes(ctx context.Context, repoDir, baseSHA, headSHA string, summary *DiffSummary) error {
	rawOut, err := runHardenedGit(ctx, repoDir, nil, "diff", "--raw", "-z", baseSHA, headSHA)
	if err != nil {
		return fmt.Errorf("git diff --raw: %w", err)
	}
	for _, token := range bytes.Split(rawOut, []byte{0}) {
		fields := strings.Fields(string(token))
		if len(fields) >= 5 && strings.HasPrefix(fields[0], ":") && fields[1] == gitSubmoduleMode {
			summary.HasSubmoduleGitlink = true
			break
		}
	}

	diffOut, err := runHardenedGit(ctx, repoDir, nil, "diff", "--no-color", "-U3", "--no-ext-diff", baseSHA, headSHA)
	if err != nil {
		return fmt.Errorf("git diff unified: %w", err)
	}
	summary.RawDiff = string(diffOut)
	return nil
}

func populateSymlinkCheck(ctx context.Context, repoDir, headSHA string, summary *DiffSummary) error {
	symCount, err := agentruntime.ValidateTreeSymlinks(ctx, repoDir, headSHA)
	if err == nil {
		summary.SymlinkCount = symCount
		return nil
	}
	var wfErr *workflow.WorkflowError
	if errors.As(err, &wfErr) && wfErr.Class == workflow.ErrorClassTerminalPolicy {
		return err
	}
	return fmt.Errorf("validate tree symlinks: %w", err)
}

func populateCommits(ctx context.Context, repoDir, baseSHA, headSHA string, summary *DiffSummary) error {
	revOut, err := runHardenedGit(ctx, repoDir, nil, "rev-list", "--reverse", baseSHA+".."+headSHA)
	if err != nil {
		return fmt.Errorf("git rev-list: %w", err)
	}
	for _, line := range strings.Split(string(revOut), "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		info, err := readSingleCommitInfo(ctx, repoDir, sha)
		if err != nil {
			return err
		}
		summary.Commits = append(summary.Commits, info)
	}
	return nil
}

func readSingleCommitInfo(ctx context.Context, repoDir, sha string) (CommitInfo, error) {
	msgOut, err := runHardenedGit(ctx, repoDir, nil, "log", "-1", "--format=%B", sha)
	if err != nil {
		return CommitInfo{}, fmt.Errorf("read commit %s: %w", sha, err)
	}
	rawMsg := strings.ReplaceAll(string(msgOut), "\r\n", "\n")
	subject, body, _ := strings.Cut(rawMsg, "\n")

	parsedOut, err := runHardenedGit(ctx, repoDir, strings.NewReader(rawMsg), "interpret-trailers", "--parse")
	if err != nil {
		return CommitInfo{}, fmt.Errorf("parse trailers for %s: %w", sha, err)
	}
	trailers, reasons := parseCommitTrailers(string(parsedOut))
	return CommitInfo{
		SHA:               sha,
		Subject:           strings.TrimSpace(subject),
		Body:              strings.TrimSpace(body),
		Trailers:          trailers,
		TestChangeReasons: reasons,
	}, nil
}

func parseCommitTrailers(raw string) ([]string, []string) {
	var trailers []string
	var reasons []string
	prefix := strings.ToLower(testChangeTrailerKey) + ":"

	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		trailers = append(trailers, trimmed)
		if strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			reason := strings.TrimSpace(trimmed[len(prefix):])
			if reason != "" {
				reasons = append(reasons, reason)
			}
		}
	}
	return trailers, reasons
}

func populateDerivedGoTargets(summary *DiffSummary) {
	pkgSeen := make(map[string]struct{})
	t0Seen := make(map[string]struct{})
	var goFiles []string
	var goPkgs []string
	var tier0Pkgs []string

	for _, p := range summary.ExistingChangedFiles {
		if !strings.HasSuffix(p, ".go") || isIgnoredGoPath(p) {
			continue
		}
		goFiles = append(goFiles, p)
		pkgSpec := goPackageForFile(p)
		appendUniquePath(&goPkgs, pkgSeen, pkgSpec)
		if isTier0Path(p) {
			appendUniquePath(&tier0Pkgs, t0Seen, pkgSpec)
		}
	}

	slices.Sort(goFiles)
	slices.Sort(goPkgs)
	slices.Sort(tier0Pkgs)
	summary.ChangedGoFiles = goFiles
	summary.ChangedGoPackages = goPkgs
	summary.ChangedTier0Packages = tier0Pkgs
}

func isIgnoredGoPath(relPath string) bool {
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" {
			continue
		}
		if seg == "testdata" || seg == "vendor" || strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

func goPackageForFile(relPath string) string {
	dir := path.Dir(relPath)
	if dir == "." || dir == "" {
		return goPackageRootMarker
	}
	return "./" + dir
}

func isTier0Path(relPath string) bool {
	return strings.HasPrefix(relPath, tier0PackagePrefix) || path.Dir(relPath) == tier0ExactPackageDir
}

func normalizeRepoPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimLeft(s, "/")
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func readGitBlobAtRef(ctx context.Context, repoDir, ref, relPath string) ([]byte, bool, error) {
	cleanRel := normalizeRepoPath(relPath)
	if cleanRel == "" {
		return nil, false, fmt.Errorf("invalid repo relative path %q", relPath)
	}
	if _, err := runHardenedGit(ctx, repoDir, nil, "cat-file", "-e", ref+":"+cleanRel); err != nil {
		return nil, false, nil
	}
	out, err := runHardenedGit(ctx, repoDir, nil, "show", ref+":"+cleanRel)
	if err != nil {
		return nil, false, fmt.Errorf("git show %s:%s: %w", ref, cleanRel, err)
	}
	return out, true, nil
}
