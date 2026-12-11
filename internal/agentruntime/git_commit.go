package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultBotName is the canonical author/committer name for host-prepared commits.
	DefaultBotName = "Factory Bot"
	// DefaultBotEmail is the canonical author/committer email for host-prepared commits.
	DefaultBotEmail = "factory-bot@users.noreply.github.com"
	// TestChangeTrailerKey is the required justification trailer for test edits/skips.
	TestChangeTrailerKey = "Factory-Test-Change"
	// CoAuthorTrailerKey is the git trailer attributing the triggering human issue author.
	CoAuthorTrailerKey = "Co-authored-by"
)

// CommitPrepReq configures deterministic host-side commit preparation on top of
// BaseSHA (squash for new PRs) or HeadSHA (append for open PRs).
type CommitPrepReq struct {
	RepoDir       string
	BaseSHA       string
	SourceRef     string
	HeadSHA       string
	IsOpenPR      bool
	CommitTitle   string
	CommitBody    string
	BotName       string
	BotEmail      string
	CommitTime    time.Time
	CoAuthorName  string
	CoAuthorEmail string
	SkipCoAuthor  bool
}

// CommitPrepResult summarizes the deterministically prepared commit (pending_push_sha).
type CommitPrepResult struct {
	CommitSHA          string
	ParentSHA          string
	TreeSHA            string
	Message            string
	TestChangeTrailers []string
	CoAuthorApplied    bool
}

// PreparePushCommit builds a single deterministic commit in RepoDir:
//   - When IsOpenPR is false, squashes BaseSHA..SourceRef into one clean commit on BaseSHA.
//   - When IsOpenPR is true, appends one clean commit on top of HeadSHA.
//
// It uses CommitTime + BotName/BotEmail so CommitSHA (pending_push_sha) is identical
// across retries, preserves validated Factory-Test-Change trailers from ingested commits,
// and appends Co-authored-by via git interpret-trailers unless SkipCoAuthor is true.
func PreparePushCommit(ctx context.Context, req CommitPrepReq) (CommitPrepResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cleanRepo, parentSHA, sourceSHA, err := validateAndResolveCommitParents(ctx, req)
	if err != nil {
		return CommitPrepResult{}, err
	}

	testTrailers, err := extractValidatedTestChangeTrailers(ctx, cleanRepo, parentSHA, sourceSHA)
	if err != nil {
		return CommitPrepResult{}, err
	}

	formattedMsg, coAuthorApplied, err := formatCommitMessageWithTrailers(ctx, cleanRepo, req, testTrailers)
	if err != nil {
		return CommitPrepResult{}, err
	}

	treeOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanRepo,
		Args: []string{"rev-parse", "--verify", sourceSHA + "^{tree}"},
	})
	if err != nil {
		return CommitPrepResult{}, fmt.Errorf("resolve source tree: %w", err)
	}
	treeSHA := strings.TrimSpace(string(treeOut))
	if err := validateGitSHA(treeSHA); err != nil {
		return CommitPrepResult{}, fmt.Errorf("invalid tree sha: %w", err)
	}

	botName, botEmail, err := resolveBotIdentity(req.BotName, req.BotEmail)
	if err != nil {
		return CommitPrepResult{}, err
	}
	commitDate := req.CommitTime.UTC().Format("2006-01-02T15:04:05Z")

	commitOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:   cleanRepo,
		Stdin: strings.NewReader(formattedMsg),
		Env: []string{
			"GIT_AUTHOR_NAME=" + botName,
			"GIT_AUTHOR_EMAIL=" + botEmail,
			"GIT_AUTHOR_DATE=" + commitDate,
			"GIT_COMMITTER_NAME=" + botName,
			"GIT_COMMITTER_EMAIL=" + botEmail,
			"GIT_COMMITTER_DATE=" + commitDate,
		},
		Args: []string{"commit-tree", treeSHA, "-p", parentSHA},
	})
	if err != nil {
		return CommitPrepResult{}, fmt.Errorf("commit-tree: %w", err)
	}
	commitSHA := strings.TrimSpace(string(commitOut))
	if err := validateGitSHA(commitSHA); err != nil {
		return CommitPrepResult{}, fmt.Errorf("invalid commit-tree sha: %w", err)
	}

	if _, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  cleanRepo,
		Args: []string{"checkout", "--detach", commitSHA},
	}); err != nil {
		return CommitPrepResult{}, fmt.Errorf("checkout prepared commit: %w", err)
	}

	return CommitPrepResult{
		CommitSHA:          commitSHA,
		ParentSHA:          parentSHA,
		TreeSHA:            treeSHA,
		Message:            formattedMsg,
		TestChangeTrailers: testTrailers,
		CoAuthorApplied:    coAuthorApplied,
	}, nil
}

func resolveBotIdentity(rawName, rawEmail string) (string, string, error) {
	botName := strings.TrimSpace(rawName)
	if botName == "" {
		botName = DefaultBotName
	}
	botEmail := strings.TrimSpace(rawEmail)
	if botEmail == "" {
		botEmail = DefaultBotEmail
	}
	if strings.ContainsAny(botName+botEmail, "\r\n\x00<>") {
		return "", "", errors.New("bot name or email contains invalid characters")
	}
	return botName, botEmail, nil
}

func validateAndResolveCommitParents(ctx context.Context, req CommitPrepReq) (string, string, string, error) {
	cleanRepo, err := cleanRequiredDirPath(req.RepoDir, "repo directory")
	if err != nil {
		return "", "", "", err
	}
	if err := validateGitSHA(req.BaseSHA); err != nil {
		return "", "", "", fmt.Errorf("invalid base_sha: %w", err)
	}
	if req.CommitTime.IsZero() {
		return "", "", "", errors.New("commit_time must be non-zero for deterministic commit SHA")
	}
	title := strings.TrimSpace(req.CommitTitle)
	if title == "" || strings.ContainsAny(title, "\r\n\x00") {
		return "", "", "", errors.New("commit_title must be a non-empty single line")
	}

	sourceRef := strings.TrimSpace(req.SourceRef)
	if sourceRef == "" {
		sourceRef = "FETCH_HEAD"
	}
	sourceSHA, err := resolveCommitSHA(ctx, cleanRepo, sourceRef)
	if err != nil {
		return "", "", "", err
	}

	parentSHA := req.BaseSHA
	if req.IsOpenPR {
		if err := validateGitSHA(req.HeadSHA); err != nil {
			return "", "", "", fmt.Errorf("open PR append requires valid head_sha: %w", err)
		}
		parentSHA = req.HeadSHA
	}
	if err := ensureCommitExists(ctx, cleanRepo, parentSHA); err != nil {
		return "", "", "", fmt.Errorf("missing parent commit %s: %w", parentSHA, err)
	}
	if !isCommitAncestor(ctx, cleanRepo, parentSHA, sourceSHA) {
		return "", "", "", newTerminalPolicyError(
			"commit_prep_ancestry_mismatch",
			fmt.Sprintf("parent commit %s is not an ancestor of %s", parentSHA, sourceSHA),
			nil,
		)
	}
	return cleanRepo, parentSHA, sourceSHA, nil
}

func extractValidatedTestChangeTrailers(ctx context.Context, repoDir, parentSHA, sourceSHA string) ([]string, error) {
	revOut, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:  repoDir,
		Args: []string{"rev-list", "--reverse", parentSHA + ".." + sourceSHA},
	})
	if err != nil {
		return nil, fmt.Errorf("list ingested commits: %w", err)
	}

	seen := make(map[string]struct{})
	var reasons []string
	for _, line := range strings.Split(string(revOut), "\n") {
		sha := strings.TrimSpace(line)
		if sha == "" {
			continue
		}
		msgOut, _, err := runHardenedGit(ctx, gitExecOpts{
			Dir:  repoDir,
			Args: []string{"log", "-1", "--format=%B", sha},
		})
		if err != nil {
			return nil, fmt.Errorf("read commit message %s: %w", sha, err)
		}
		parsedOut, _, err := runHardenedGit(ctx, gitExecOpts{
			Dir:   repoDir,
			Stdin: strings.NewReader(string(msgOut)),
			Args:  []string{"interpret-trailers", "--parse"},
		})
		if err != nil {
			return nil, fmt.Errorf("parse trailers for %s: %w", sha, err)
		}
		reasons = appendValidatedTrailers(reasons, seen, string(parsedOut))
	}
	return reasons, nil
}

func appendValidatedTrailers(dst []string, seen map[string]struct{}, parsed string) []string {
	prefix := strings.ToLower(TestChangeTrailerKey) + ":"
	for _, line := range strings.Split(parsed, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			continue
		}
		reason := strings.TrimSpace(trimmed[len(prefix):])
		if reason == "" || strings.ContainsAny(reason, "\r\n\x00") {
			continue
		}
		if _, exists := seen[reason]; exists {
			continue
		}
		seen[reason] = struct{}{}
		dst = append(dst, reason)
	}
	return dst
}

func formatCommitMessageWithTrailers(
	ctx context.Context,
	repoDir string,
	req CommitPrepReq,
	testTrailers []string,
) (string, bool, error) {
	var msgBuilder strings.Builder
	msgBuilder.WriteString(strings.TrimSpace(req.CommitTitle))
	body := strings.TrimSpace(req.CommitBody)
	if body != "" {
		msgBuilder.WriteString("\n\n")
		msgBuilder.WriteString(body)
	}
	msgBuilder.WriteByte('\n')

	args := []string{"interpret-trailers", "--if-exists", "addIfDifferent"}
	for _, reason := range testTrailers {
		args = append(args, "--trailer", fmt.Sprintf("%s: %s", TestChangeTrailerKey, reason))
	}

	coAuthorApplied := false
	if !req.SkipCoAuthor && strings.TrimSpace(req.CoAuthorEmail) != "" {
		name := strings.TrimSpace(req.CoAuthorName)
		email := strings.TrimSpace(req.CoAuthorEmail)
		if strings.ContainsAny(name+email, "\r\n\x00<>") {
			return "", false, errors.New("co-author name or email contains invalid characters")
		}
		if name == "" {
			name = email
		}
		args = append(args, "--trailer", fmt.Sprintf("%s: %s <%s>", CoAuthorTrailerKey, name, email))
		coAuthorApplied = true
	}

	if len(args) == 3 {
		return msgBuilder.String(), false, nil
	}
	out, _, err := runHardenedGit(ctx, gitExecOpts{
		Dir:   repoDir,
		Stdin: strings.NewReader(msgBuilder.String()),
		Args:  args,
	})
	if err != nil {
		return "", false, fmt.Errorf("interpret-trailers: %w", err)
	}
	return string(out), coAuthorApplied, nil
}
