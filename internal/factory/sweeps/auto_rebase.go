package sweeps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const defaultRebaseGitTimeout = 2 * time.Minute

var gitSHARegexp = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// AutoRebaseOutcome classifies the deterministic result of a $0 host auto-rebase.
type AutoRebaseOutcome string

const (
	AutoRebaseNoOp                 AutoRebaseOutcome = "no_op"
	AutoRebasePushed               AutoRebaseOutcome = "pushed"
	AutoRebaseAbortedRemoteMoved   AutoRebaseOutcome = "aborted_remote_moved"
	AutoRebaseAbortedConflict      AutoRebaseOutcome = "aborted_conflict"
	AutoRebaseAbortedLeaseRejected AutoRebaseOutcome = "aborted_lease_rejected"
	AutoRebaseSkippedStaleEpoch    AutoRebaseOutcome = "skipped_stale_epoch"
	AutoRebaseSkippedCancelled     AutoRebaseOutcome = "skipped_cancelled"
)

// AutoRebaseResult reports the outcome of a single $0 host auto-rebase run.
type AutoRebaseResult struct {
	Outcome        AutoRebaseOutcome
	PreviousSHA    string
	ObservedSHA    string
	NewHeadSHA     string
	ConflictFiles  []string
	NeedsAttention bool
	Reason         string
}

// AutoRebaseTaskStore reads and updates task state under claim_epoch CAS.
type AutoRebaseTaskStore interface {
	GetTask(ctx context.Context, taskID string) (durable.Task, error)
	TransitionTaskCAS(ctx context.Context, taskID string, expectedEpoch int64, update durable.TaskUpdate) (durable.Task, error)
}

// AutoRebaserConfig configures an AutoRebaser.
type AutoRebaserConfig struct {
	Tasks  AutoRebaseTaskStore
	Git    GitRebaseRunner
	Labels LabelSyncer
}

// AutoRebaser performs $0 host-side rebases onto an updated base branch and pushes
// strictly with --force-with-lease=refs/heads/<branch>:<last_pushed_sha>.
// It aborts cleanly without force-pushing or invoking an LLM whenever remote HEAD
// differs from last_pushed_sha or merge conflicts occur.
type AutoRebaser struct {
	tasks  AutoRebaseTaskStore
	git    GitRebaseRunner
	labels LabelSyncer
}

// NewAutoRebaser validates cfg and constructs an AutoRebaser.
func NewAutoRebaser(cfg AutoRebaserConfig) (*AutoRebaser, error) {
	if cfg.Tasks == nil {
		return nil, errors.New("auto-rebaser: Tasks store is required")
	}
	if cfg.Git == nil {
		return nil, errors.New("auto-rebaser: Git runner is required")
	}
	return &AutoRebaser{
		tasks:  cfg.Tasks,
		git:    cfg.Git,
		labels: cfg.Labels,
	}, nil
}

// Rebase performs one guarded $0 host auto-rebase attempt for req.
func (a *AutoRebaser) Rebase(ctx context.Context, req RebaseRequest) (AutoRebaseResult, error) {
	if a == nil {
		return AutoRebaseResult{}, errors.New("auto-rebaser: instance is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	task, remoteSHA, doneRes, err := a.prepareRebase(ctx, req)
	if err != nil {
		return AutoRebaseResult{}, err
	}
	if doneRes != nil {
		return *doneRes, nil
	}

	rebaseRes, err := a.git.RebaseOntoBase(ctx, req)
	if err != nil && !errors.Is(err, ErrRebaseConflict) {
		return AutoRebaseResult{}, err
	}
	if out := a.interpretRebaseOutcome(ctx, task, req, remoteSHA, rebaseRes, err); out != nil {
		return *out, nil
	}
	return a.pushRebasedHead(ctx, task, req, remoteSHA, rebaseRes.NewHeadSHA)
}

func (a *AutoRebaser) prepareRebase(ctx context.Context, req RebaseRequest) (durable.Task, string, *AutoRebaseResult, error) {
	if err := validateRebaseRequest(req); err != nil {
		return durable.Task{}, "", nil, err
	}
	task, skip, err := a.checkTaskEligible(ctx, req.TaskID, req.ExpectedEpoch)
	if err != nil || skip != nil {
		return task, "", skip, err
	}
	remoteSHA, abortRes, err := a.checkRemoteMatchesLease(ctx, task, req)
	return task, remoteSHA, abortRes, err
}

func (a *AutoRebaser) checkRemoteMatchesLease(
	ctx context.Context,
	task durable.Task,
	req RebaseRequest,
) (string, *AutoRebaseResult, error) {
	remoteSHA, exists, err := a.git.RemoteBranchSHA(ctx, req)
	if err != nil {
		return "", nil, err
	}
	if exists && strings.EqualFold(remoteSHA, req.LastPushedSHA) {
		return remoteSHA, nil, nil
	}
	res := AutoRebaseResult{
		Outcome:        AutoRebaseAbortedRemoteMoved,
		PreviousSHA:    req.LastPushedSHA,
		ObservedSHA:    remoteSHA,
		NeedsAttention: true,
		Reason:         formatRemoteMovedReason(exists, req.LastPushedSHA, remoteSHA),
	}
	a.flagNeedsAttention(ctx, task)
	return remoteSHA, &res, nil
}

func (a *AutoRebaser) interpretRebaseOutcome(
	ctx context.Context,
	task durable.Task,
	req RebaseRequest,
	remoteSHA string,
	rebaseRes RebaseResult,
	rebaseErr error,
) *AutoRebaseResult {
	if rebaseRes.Conflict || errors.Is(rebaseErr, ErrRebaseConflict) {
		a.flagNeedsAttention(ctx, task)
		return &AutoRebaseResult{
			Outcome:        AutoRebaseAbortedConflict,
			PreviousSHA:    req.LastPushedSHA,
			ObservedSHA:    remoteSHA,
			ConflictFiles:  rebaseRes.ConflictFiles,
			NeedsAttention: true,
			Reason:         "merge conflict during $0 host auto-rebase; aborted without force-push or LLM",
		}
	}
	if rebaseRes.UpToDate || strings.EqualFold(rebaseRes.NewHeadSHA, req.LastPushedSHA) {
		return &AutoRebaseResult{
			Outcome:     AutoRebaseNoOp,
			PreviousSHA: req.LastPushedSHA,
			ObservedSHA: remoteSHA,
			NewHeadSHA:  req.LastPushedSHA,
			Reason:      "branch already rebased onto base",
		}
	}
	return nil
}

func (a *AutoRebaser) pushRebasedHead(
	ctx context.Context,
	task durable.Task,
	req RebaseRequest,
	observedRemoteSHA, newHeadSHA string,
) (AutoRebaseResult, error) {
	if _, skip, err := a.checkTaskEligible(ctx, req.TaskID, req.ExpectedEpoch); err != nil || skip != nil {
		if skip != nil {
			return *skip, nil
		}
		return AutoRebaseResult{}, err
	}

	pushErr := a.git.PushWithLease(ctx, PushLeaseRequest{
		Repo:              req.Repo,
		RepoDir:           req.RepoDir,
		RemoteURL:         req.RemoteURL,
		Branch:            req.Branch,
		ExpectedRemoteSHA: req.LastPushedSHA,
		NewHeadSHA:        newHeadSHA,
	})
	if errors.Is(pushErr, ErrLeaseMismatch) || errors.Is(pushErr, agentruntime.ErrPushLeaseMismatch) {
		res := AutoRebaseResult{
			Outcome:        AutoRebaseAbortedLeaseRejected,
			PreviousSHA:    req.LastPushedSHA,
			ObservedSHA:    observedRemoteSHA,
			NeedsAttention: true,
			Reason:         "force-with-lease rejected because remote ref moved before push",
		}
		a.flagNeedsAttention(ctx, task)
		return res, nil
	}
	if pushErr != nil {
		return AutoRebaseResult{}, pushErr
	}

	baseBranch := strings.TrimSpace(req.BaseBranch)
	_, err := a.tasks.TransitionTaskCAS(ctx, task.TaskID, req.ExpectedEpoch, durable.TaskUpdate{
		LastPushedSHA:       &newHeadSHA,
		BaseBranch:          &baseBranch,
		ClearPendingPushSHA: true,
	})
	if errors.Is(err, durable.ErrClaimEpochMismatch) {
		return AutoRebaseResult{
			Outcome:     AutoRebaseSkippedStaleEpoch,
			PreviousSHA: req.LastPushedSHA,
			ObservedSHA: observedRemoteSHA,
			NewHeadSHA:  newHeadSHA,
			Reason:      "claim_epoch advanced after push",
		}, nil
	}
	if err != nil {
		return AutoRebaseResult{}, err
	}
	return AutoRebaseResult{
		Outcome:     AutoRebasePushed,
		PreviousSHA: req.LastPushedSHA,
		ObservedSHA: observedRemoteSHA,
		NewHeadSHA:  newHeadSHA,
	}, nil
}

func (a *AutoRebaser) checkTaskEligible(ctx context.Context, taskID string, expectedEpoch int64) (durable.Task, *AutoRebaseResult, error) {
	task, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return durable.Task{}, nil, err
	}
	if task.ClaimEpoch != expectedEpoch {
		return task, &AutoRebaseResult{
			Outcome: AutoRebaseSkippedStaleEpoch,
			Reason:  "claim_epoch mismatch",
		}, nil
	}
	switch task.Status {
	case workflow.StateCancelling, workflow.StateCancelled, workflow.StateCompleted:
		return task, &AutoRebaseResult{
			Outcome: AutoRebaseSkippedCancelled,
			Reason:  fmt.Sprintf("task in terminal/cancelling state %s", task.Status),
		}, nil
	case workflow.StateAwaitingReady, workflow.StateBlocked, workflow.StateQueued, workflow.StateNeedsHumanInput,
		workflow.StateReadyForReview, workflow.StateFailed, workflow.StateNeedsAttention,
		workflow.StatePreWriteTriage, workflow.StateWriting, workflow.StateTier0Gate,
		workflow.StateReviewing, workflow.StateSendBack, workflow.StateRevising,
		workflow.StateCIFix, workflow.StateRebasing:
		return task, nil, nil
	default:
		return task, nil, nil
	}
}

func (a *AutoRebaser) flagNeedsAttention(ctx context.Context, task durable.Task) {
	target := workflow.StateNeedsAttention
	if task.Status == workflow.StateTier0Gate {
		if tr, err := workflow.Transition(task.Status, workflow.EventAutoRebaseLeaseRejected, workflow.TransitionContext{
			ClaimEpoch:  task.ClaimEpoch,
			OriginLane:  task.OriginLane,
			PendingLane: task.PendingLane,
		}); err == nil {
			target = tr.To
		}
	}
	_, err := a.tasks.TransitionTaskCAS(ctx, task.TaskID, task.ClaimEpoch, durable.TaskUpdate{
		Status:              &target,
		ClearPendingPushSHA: true,
	})
	if err == nil && a.labels != nil {
		_ = a.labels.SyncLabels(ctx, task.Repo, task.IssueNumber, []string{workflow.LabelNeedsAttention}, nil)
	}
}

func formatRemoteMovedReason(exists bool, expected, observed string) string {
	if !exists {
		return fmt.Sprintf("remote branch missing (expected %s); aborted without force-push", expected)
	}
	return fmt.Sprintf("remote HEAD %s != last_pushed_sha %s; aborted without force-push", observed, expected)
}

func validateRebaseRequest(req RebaseRequest) error {
	if strings.TrimSpace(req.TaskID) == "" {
		return errors.New("auto-rebaser: task_id is required")
	}
	if strings.TrimSpace(req.Branch) == "" {
		return errors.New("auto-rebaser: branch is required")
	}
	if strings.TrimSpace(req.BaseBranch) == "" {
		return errors.New("auto-rebaser: base_branch is required")
	}
	if !gitSHARegexp.MatchString(strings.TrimSpace(req.LastPushedSHA)) {
		return errors.New("auto-rebaser: last_pushed_sha must be a 40-char hex git SHA")
	}
	return nil
}

// LocalGitRebaseRunner executes hardened host-side git rebase and --force-with-lease
// pushes using ephemeral GIT_ASKPASS auth and optional CommitSigner config.
type LocalGitRebaseRunner struct {
	tokenProvider     func(ctx context.Context) (string, error)
	repoTokenProvider func(ctx context.Context, repo forge.RepoID) (string, error)
	signer            *CommitSigner
}

// NewLocalGitRebaseRunner constructs a LocalGitRebaseRunner.
func NewLocalGitRebaseRunner(tokenProvider func(ctx context.Context) (string, error), signer *CommitSigner) *LocalGitRebaseRunner {
	return &LocalGitRebaseRunner{
		tokenProvider: tokenProvider,
		signer:        signer,
	}
}

// NewRepoLocalGitRebaseRunner constructs a LocalGitRebaseRunner with repo-scoped token resolution.
func NewRepoLocalGitRebaseRunner(repoProvider func(ctx context.Context, repo forge.RepoID) (string, error), fallback func(ctx context.Context) (string, error), signer *CommitSigner) *LocalGitRebaseRunner {
	return &LocalGitRebaseRunner{tokenProvider: fallback, repoTokenProvider: repoProvider, signer: signer}
}

// RemoteBranchSHA inspects refs/heads/<branch> on req.RemoteURL via hardened ls-remote.
func (g *LocalGitRebaseRunner) RemoteBranchSHA(ctx context.Context, req RebaseRequest) (string, bool, error) {
	cred, err := g.resolveCred(ctx, req.Repo)
	if err != nil {
		return "", false, err
	}
	return agentruntime.LsRemoteBranchSHA(ctx, req.RepoDir, req.RemoteURL, req.Branch, cred)
}

// RebaseOntoBase fetches base_branch and rebases local HEAD onto it, aborting
// cleanly with git rebase --abort on merge conflicts.
func (g *LocalGitRebaseRunner) RebaseOntoBase(ctx context.Context, req RebaseRequest) (RebaseResult, error) {
	repoDir := filepath.Clean(strings.TrimSpace(req.RepoDir))
	if repoDir == "" || repoDir == "." {
		return RebaseResult{}, errors.New("local rebase: RepoDir is required")
	}
	if g.signer != nil {
		if err := g.signer.Validate(); err != nil {
			return RebaseResult{}, err
		}
	}

	headBefore, err := g.revParse(ctx, repoDir, "HEAD")
	if err != nil {
		return RebaseResult{}, err
	}
	baseRef := "refs/heads/" + strings.TrimPrefix(strings.TrimSpace(req.BaseBranch), "refs/heads/")
	if err := g.fetchBase(ctx, req.Repo, repoDir, req.RemoteURL, baseRef); err != nil {
		return RebaseResult{}, err
	}
	baseSHA, err := g.revParse(ctx, repoDir, "FETCH_HEAD")
	if err != nil {
		return RebaseResult{}, err
	}

	if isAncestor(ctx, repoDir, baseSHA, headBefore) {
		return RebaseResult{NewHeadSHA: headBefore, BaseSHA: baseSHA, UpToDate: true}, nil
	}

	rebaseArgs, extraEnv := g.buildRebaseCommandArgsAndEnv(baseSHA, req.CommitTime)
	if _, rebaseErr := runHardenedRebaseGit(ctx, repoDir, extraEnv, rebaseArgs...); rebaseErr != nil {
		conflicts := listConflictFiles(ctx, repoDir)
		_, _ = runHardenedRebaseGit(ctx, repoDir, nil, "rebase", "--abort")
		return RebaseResult{BaseSHA: baseSHA, Conflict: true, ConflictFiles: conflicts}, ErrRebaseConflict
	}

	headAfter, err := g.revParse(ctx, repoDir, "HEAD")
	if err != nil {
		return RebaseResult{}, err
	}
	return RebaseResult{
		NewHeadSHA: headAfter,
		BaseSHA:    baseSHA,
		UpToDate:   strings.EqualFold(headAfter, headBefore),
	}, nil
}

func (g *LocalGitRebaseRunner) buildRebaseCommandArgsAndEnv(baseSHA string, commitTime time.Time) (args, env []string) {
	if g.signer != nil {
		args = append(args, g.signer.GitConfigArgs()...)
		env = append(env, g.signer.GitEnv()...)
	}
	args = append(args, "rebase", baseSHA)
	if !commitTime.IsZero() {
		ts := commitTime.UTC().Format("2006-01-02T15:04:05Z")
		env = append(env, "GIT_COMMITTER_DATE="+ts)
	}
	return args, env
}

// PushWithLease pushes HEAD strictly with --force-with-lease=refs/heads/<branch>:<expected>.
func (g *LocalGitRebaseRunner) PushWithLease(ctx context.Context, req PushLeaseRequest) error {
	if !gitSHARegexp.MatchString(strings.TrimSpace(req.ExpectedRemoteSHA)) {
		return errors.New("local rebase push: expected_remote_sha must be a 40-char hex git SHA")
	}
	cred, err := g.resolveCred(ctx, req.Repo)
	if err != nil {
		return err
	}
	err = agentruntime.PushWithLease(ctx, req.RepoDir, req.RemoteURL, req.Branch, req.ExpectedRemoteSHA, cred)
	if errors.Is(err, agentruntime.ErrPushLeaseMismatch) {
		return fmt.Errorf("%w: %w", ErrLeaseMismatch, err)
	}
	return err
}

func (g *LocalGitRebaseRunner) resolveCred(ctx context.Context, rawRepo string) (string, error) {
	if g == nil {
		return "", nil
	}
	if owner, name, ok := strings.Cut(strings.TrimSpace(rawRepo), "/"); ok && g.repoTokenProvider != nil && strings.TrimSpace(owner) != "" && strings.TrimSpace(name) != "" {
		return g.repoTokenProvider(ctx, forge.RepoID{Owner: strings.TrimSpace(owner), Name: strings.TrimSpace(name)})
	}
	if g.tokenProvider == nil {
		return "", nil
	}
	return g.tokenProvider(ctx)
}

func (g *LocalGitRebaseRunner) fetchBase(ctx context.Context, rawRepo, repoDir, remoteURL, baseRef string) error {
	cred, err := g.resolveCred(ctx, rawRepo)
	if err != nil {
		return err
	}
	runFetch := func(askEnv []string) error {
		_, err := runHardenedRebaseGit(ctx, repoDir, askEnv, "fetch", "--", remoteURL, baseRef)
		return err
	}
	if strings.TrimSpace(cred) != "" {
		return agentruntime.RunWithAskPass(ctx, cred, runFetch)
	}
	return runFetch(nil)
}

func (g *LocalGitRebaseRunner) revParse(ctx context.Context, repoDir, ref string) (string, error) {
	out, err := runHardenedRebaseGit(ctx, repoDir, nil, "rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !gitSHARegexp.MatchString(sha) {
		return "", fmt.Errorf("local rebase: invalid SHA %q for %s", sha, ref)
	}
	return sha, nil
}

func isAncestor(ctx context.Context, repoDir, ancestor, descendant string) bool {
	_, err := runHardenedRebaseGit(ctx, repoDir, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

func listConflictFiles(ctx context.Context, repoDir string) []string {
	out, err := runHardenedRebaseGit(ctx, repoDir, nil, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}
	return files
}

func runHardenedRebaseGit(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultRebaseGitTimeout)
	defer cancel()

	// Literal leading hardened git flags satisfy Semgrep go-hardened-git-flags-reminder.
	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv(extraEnv...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(secretclassifier.New().Redact(stderr.String()))
		if errText == "" {
			return stdout.Bytes(), err
		}
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, errText)
	}
	return stdout.Bytes(), nil
}
