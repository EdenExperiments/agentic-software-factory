package factory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	factoryreview "github.com/EdenExperiments/agentic-software-factory/internal/factory/review"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// PushRequest configures a host-side branch push or ls-remote check.
type PushRequest struct {
	Repo              forge.RepoID
	RepoDir           string
	RemoteURL         string
	Branch            string
	CommitSHA         string
	PendingPushSHA    string
	ExpectedRemoteSHA string
	ForceWithLease    bool
}

// GitPusher abstracts host-side git branch pushes and remote SHA inspection.
type GitPusher interface {
	Push(ctx context.Context, req PushRequest) error
	RemoteBranchSHA(ctx context.Context, req PushRequest) (sha string, exists bool, err error)
}

// AskPassGitPusher executes hardened GIT_ASKPASS pushes with SIGKILL
// pending_push_sha idempotency and --force-with-lease verification.
type AskPassGitPusher struct {
	gitAuthFn     TokenProvider
	repoGitAuthFn RepoTokenProvider
}

// NewAskPassGitPusher constructs a live AskPassGitPusher.
func NewAskPassGitPusher(tokenProvider TokenProvider) *AskPassGitPusher {
	return &AskPassGitPusher{gitAuthFn: tokenProvider}
}

// NewRepoAskPassGitPusher constructs a live AskPassGitPusher with repo-scoped token resolution.
func NewRepoAskPassGitPusher(repoProvider RepoTokenProvider, fallback TokenProvider) *AskPassGitPusher {
	return &AskPassGitPusher{gitAuthFn: fallback, repoGitAuthFn: repoProvider}
}

// Push pushes req.RepoDir HEAD to refs/heads/<branch>, recovering idempotently if
// non-fast-forward / lease mismatch occurs after a SIGKILL when remote SHA == PendingPushSHA.
func (p *AskPassGitPusher) Push(ctx context.Context, req PushRequest) error {
	if strings.TrimSpace(req.RemoteURL) == "" {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "push_missing_remote_url", "repository clone_url is required for git push", nil)
	}
	cred, err := p.resolveCred(ctx, req.Repo)
	if err != nil {
		return err
	}

	leaseSHA := ""
	if req.ForceWithLease {
		leaseSHA = req.ExpectedRemoteSHA
	}
	pushErr := agentruntime.PushWithLease(ctx, req.RepoDir, req.RemoteURL, req.Branch, leaseSHA, cred)
	if pushErr == nil {
		return nil
	}

	if errors.Is(pushErr, agentruntime.ErrPushRejected) || errors.Is(pushErr, agentruntime.ErrPushLeaseMismatch) {
		remoteSHA, exists, lsErr := agentruntime.LsRemoteBranchSHA(ctx, req.RepoDir, req.RemoteURL, req.Branch, cred)
		if lsErr == nil && exists && req.PendingPushSHA != "" && remoteSHA == req.PendingPushSHA {
			return nil
		}
		if errors.Is(pushErr, agentruntime.ErrPushLeaseMismatch) {
			return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "push_lease_mismatch", "remote branch moved unexpectedly (--force-with-lease rejected)", pushErr)
		}
		return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "push_rejected", "git push rejected by remote", pushErr)
	}
	return workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "git_push_failed", "git push failed", pushErr)
}

// RemoteBranchSHA queries the remote branch SHA via hardened GIT_ASKPASS ls-remote.
func (p *AskPassGitPusher) RemoteBranchSHA(ctx context.Context, req PushRequest) (string, bool, error) {
	if strings.TrimSpace(req.RemoteURL) == "" {
		return "", false, nil
	}
	cred, err := p.resolveCred(ctx, req.Repo)
	if err != nil {
		return "", false, err
	}
	return agentruntime.LsRemoteBranchSHA(ctx, req.RepoDir, req.RemoteURL, req.Branch, cred)
}

func (p *AskPassGitPusher) resolveCred(ctx context.Context, repo forge.RepoID) (string, error) {
	if p == nil {
		return "", nil
	}
	if p.repoGitAuthFn != nil && strings.TrimSpace(repo.Owner) != "" && strings.TrimSpace(repo.Name) != "" {
		tok, err := p.repoGitAuthFn(ctx, repo)
		if err != nil {
			return "", workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "push_token_failed", "failed to fetch repo git push token", err)
		}
		return tok, nil
	}
	if p.gitAuthFn == nil {
		return "", nil
	}
	tok, err := p.gitAuthFn(ctx)
	if err != nil {
		return "", workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "push_token_failed", "failed to fetch git push token", err)
	}
	return tok, nil
}

type fakeBranchSeeder interface {
	SeedBranch(repo forge.RepoID, branch, sha string)
}

// DryRunGitPusher simulates git pushes in memory (updating FakeForge branches)
// for --dry-run execution and deterministic unit tests.
type DryRunGitPusher struct {
	forge    forge.GitForgePort
	mu       sync.Mutex
	branches map[string]string
}

// NewDryRunGitPusher constructs an in-memory DryRunGitPusher optionally syncing FakeForge branches.
func NewDryRunGitPusher(gitForge forge.GitForgePort) *DryRunGitPusher {
	return &DryRunGitPusher{
		forge:    gitForge,
		branches: make(map[string]string),
	}
}

// SeedRemoteBranch pre-populates a simulated remote branch SHA (for idempotency tests).
func (p *DryRunGitPusher) SeedRemoteBranch(repo forge.RepoID, branch, sha string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.branches[dryBranchKey(repo, branch)] = sha
}

// Push records req.CommitSHA for req.Branch, checking lease/non-fast-forward and
// treating remoteSHA == PendingPushSHA as idempotent push success.
func (p *DryRunGitPusher) Push(ctx context.Context, req PushRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := dryBranchKey(req.Repo, req.Branch)

	p.mu.Lock()
	existing, hasExisting := p.branches[key]
	if hasExisting && req.PendingPushSHA != "" && existing == req.PendingPushSHA {
		p.mu.Unlock()
		return nil
	}
	if req.ForceWithLease && req.ExpectedRemoteSHA != "" && hasExisting && existing != req.ExpectedRemoteSHA {
		p.mu.Unlock()
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "push_lease_mismatch", "dry-run force-with-lease mismatch", agentruntime.ErrPushLeaseMismatch)
	}
	targetSHA := req.CommitSHA
	if targetSHA == "" {
		targetSHA = req.PendingPushSHA
	}
	p.branches[key] = targetSHA
	p.mu.Unlock()

	if seeder, ok := p.forge.(fakeBranchSeeder); ok && targetSHA != "" {
		seeder.SeedBranch(req.Repo, req.Branch, targetSHA)
	}
	return nil
}

// RemoteBranchSHA returns the recorded dry-run remote SHA for req.Branch.
func (p *DryRunGitPusher) RemoteBranchSHA(ctx context.Context, req PushRequest) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sha, ok := p.branches[dryBranchKey(req.Repo, req.Branch)]
	return sha, ok, nil
}

func dryBranchKey(repo forge.RepoID, branch string) string {
	return strings.ToLower(repo.String()) + ":" + strings.TrimSpace(branch)
}

func (s *Service) publishConvergedEpisode(ctx context.Context, st *episodeState, payload episodeArtifactPayload) error {
	if st.task.Status == workflow.StateTier0Gate {
		if err := s.transitionTier0Passed(ctx, st); err != nil {
			return err
		}
	}
	if err := s.assertTaskPublishable(ctx, st.task.TaskID, st.args.ClaimEpoch); err != nil {
		return err
	}

	branchName := resolveTaskBranchName(&st.task, st.issue, st.contract)
	baseBranch := resolveBaseBranchName(st.task, st.repoMeta)

	pushedSHA, err := s.prepareAndPushCommit(ctx, st, payload, branchName, baseBranch)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}

	if err := s.assertTaskPublishable(ctx, st.task.TaskID, st.args.ClaimEpoch); err != nil {
		return err
	}

	runID := st.currentRunID
	if runID == "" {
		runID = stringValue(st.task.ActiveRunID)
	}
	evidenceMeta, err := s.emitEvidenceReceipt(ctx, st, payload, runID, pushedSHA)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}
	sameFamily := false
	if st.lastVerdict != nil {
		sameFamily = st.lastVerdict.SameFamily
	}
	prBody := BuildPRBody(PRBodyInput{
		TaskID:         st.task.TaskID,
		RunID:          runID,
		Repo:           st.repo.String(),
		IssueNumber:    st.issue.Number,
		IssueTitle:     st.issue.Title,
		Branch:         branchName,
		BaseBranch:     baseBranch,
		BaseSHA:        payload.BaseSHA,
		HeadSHA:        pushedSHA,
		Contract:       st.contract,
		Gate:           payload.GateReport,
		Evidence:       evidenceMeta,
		Usage:          st.totalUsage,
		Model:          st.modelRef,
		ModelTier:      string(st.modelTier),
		Attempts:       st.attemptsRun,
		ReviewRounds:   st.reviewRounds,
		SameFamily:     sameFamily,
		Verdict:        st.lastVerdict,
		PromptHash:     st.promptHash,
		AddedTests:     payload.AddedTests,
		SecretLiterals: slicesClone(st.runCreds),
	})

	pr, err := s.upsertReadyPullRequest(ctx, st, branchName, baseBranch, prBody)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}

	if err := s.finalizePublishedState(ctx, st, pr, branchName, baseBranch, pushedSHA, payload.GateReport.Diff.TotalDiffLines); err != nil {
		return err
	}
	return nil
}

func (s *Service) publishDraftNeedsAttentionEpisode(
	ctx context.Context,
	st *episodeState,
	payload episodeArtifactPayload,
	res factoryreview.RoundResult,
) error {
	if err := s.assertTaskPublishable(ctx, st.task.TaskID, st.args.ClaimEpoch); err != nil {
		return err
	}
	branchName := resolveTaskBranchName(&st.task, st.issue, st.contract)
	baseBranch := resolveBaseBranchName(st.task, st.repoMeta)
	pushedSHA, err := s.prepareAndPushCommit(ctx, st, payload, branchName, baseBranch)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}

	runID := st.currentRunID
	if runID == "" {
		runID = stringValue(st.task.ActiveRunID)
	}
	evidenceMeta, err := s.emitEvidenceReceipt(ctx, st, payload, runID, pushedSHA)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}
	prBody := BuildPRBody(PRBodyInput{
		TaskID:               st.task.TaskID,
		RunID:                runID,
		Repo:                 st.repo.String(),
		IssueNumber:          st.issue.Number,
		IssueTitle:           st.issue.Title,
		Branch:               branchName,
		BaseBranch:           baseBranch,
		BaseSHA:              payload.BaseSHA,
		HeadSHA:              pushedSHA,
		Contract:             st.contract,
		Gate:                 payload.GateReport,
		Evidence:             evidenceMeta,
		Usage:                st.totalUsage,
		Model:                st.modelRef,
		ModelTier:            string(st.modelTier),
		Attempts:             st.attemptsRun,
		ReviewRounds:         st.reviewRounds,
		SameFamily:           res.Verdict.SameFamily,
		Verdict:              st.lastVerdict,
		IsDraft:              true,
		NeedsAttentionReason: res.Reason,
		PromptHash:           st.promptHash,
		AddedTests:           payload.AddedTests,
		SecretLiterals:       slicesClone(st.runCreds),
	})

	pr, err := s.upsertDraftPullRequest(ctx, st, branchName, baseBranch, prBody)
	if err != nil {
		return s.handleEpisodeClassifiedError(ctx, st, err)
	}

	tr, err := workflow.Transition(st.task.Status, workflow.EventReviewNonConvergence, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status:           &tr.To,
		PRNumber:         &pr.Number,
		PRNodeID:         nonEmptyPtr(pr.NodeID),
		BranchName:       &branchName,
		BaseBranch:       &baseBranch,
		ClearActiveRunID: true,
	})
	if err != nil {
		return err
	}
	st.task = updated
	s.syncIssueLabels(ctx, st.repo, st.issue.Number, tr.AddLabels, tr.RemoveLabels)
	note := fmt.Sprintf("%s\n**Draft PR #%d (`%s`):** %s", statusMarker, pr.Number, workflow.LabelNeedsAttention, res.Reason)
	_, _ = s.workTracker.UpsertMarkerComment(ctx, st.repo, st.issue.Number, statusMarker, note)
	s.settleOrReleaseEpisodeBudget(ctx, st, false)
	_, _ = s.backend.FailClaimCAS(ctx, st.args.ClaimID, st.task.ClaimEpoch)
	_ = s.notifier.Notify(ctx, Notification{
		Event:   NotifyEventNeedsAttention,
		Repo:    st.args.Repo,
		TaskID:  st.task.TaskID,
		Issue:   st.issue.Number,
		Title:   fmt.Sprintf("Review needs attention for %s#%d (Draft PR #%d)", st.args.Repo, st.issue.Number, pr.Number),
		Message: res.Reason,
	})
	return nil
}

func (s *Service) upsertDraftPullRequest(
	ctx context.Context,
	st *episodeState,
	branchName, baseBranch, prBody string,
) (forge.PullRequest, error) {
	headLookup := st.repo.Owner + ":" + branchName
	existing, err := s.gitForge.FindOpenPullRequestByHead(ctx, st.repo, headLookup)
	if err != nil {
		return forge.PullRequest{}, classifyForgeError(err, "find open pull request")
	}
	prTitle := formatPRCommitTitle(st.contract, st.issue)
	if existing == nil {
		created, createErr := s.gitForge.CreatePullRequest(ctx, st.repo, forge.CreatePRInput{
			Title: prTitle,
			Body:  prBody,
			Head:  branchName,
			Base:  baseBranch,
			Draft: true,
		})
		if createErr == nil {
			return created, nil
		}
		if isForge422(createErr) {
			if recovered, recErr := s.gitForge.FindOpenPullRequestByHead(ctx, st.repo, headLookup); recErr == nil && recovered != nil {
				existing = recovered
			} else {
				return forge.PullRequest{}, createErr
			}
		} else {
			return forge.PullRequest{}, classifyForgeError(createErr, "create draft pull request")
		}
	}
	if updatedPR, updErr := s.gitForge.UpdatePullRequest(ctx, st.repo, existing.Number, &prTitle, &prBody, &baseBranch); updErr == nil {
		return updatedPR, nil
	}
	return *existing, nil
}

func (s *Service) transitionTier0Passed(ctx context.Context, st *episodeState) error {
	tr, err := workflow.Transition(st.task.Status, workflow.EventTier0Passed, workflow.TransitionContext{
		ClaimEpoch:  st.task.ClaimEpoch,
		OriginLane:  st.task.OriginLane,
		PendingLane: st.task.PendingLane,
	})
	if err != nil {
		return err
	}
	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		Status: &tr.To,
	})
	if err != nil {
		return err
	}
	st.task = updated
	return nil
}

func (s *Service) assertTaskPublishable(ctx context.Context, taskID string, expectedEpoch int64) error {
	fresh, err := s.backend.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if fresh.ClaimEpoch != expectedEpoch {
		actual := fresh.ClaimEpoch
		return &durable.ClaimEpochMismatchError{
			TaskID:        taskID,
			ExpectedEpoch: expectedEpoch,
			ActualEpoch:   &actual,
		}
	}
	if fresh.Status == workflow.StateCancelling || fresh.Status == workflow.StateCancelled {
		return workflow.NewWorkflowError(workflow.ErrorClassTerminalPolicy, "publish_aborted_cancelled", "task cancelled before publish", nil)
	}
	return nil
}

func (s *Service) prepareAndPushCommit(
	ctx context.Context,
	st *episodeState,
	payload episodeArtifactPayload,
	branchName, baseBranch string,
) (string, error) {
	isDependabot := hasLabelFold(st.issue.Labels, workflow.LabelDependabot)
	coAuthor := s.resolveIssueCoAuthor(ctx, st, isDependabot)

	commitTime := deterministicCommitTime(st.task, st.args.Round, s.clock)
	prep, err := agentruntime.PreparePushCommit(ctx, agentruntime.CommitPrepReq{
		RepoDir:       payload.PristineDir,
		BaseSHA:       payload.BaseSHA,
		SourceRef:     payload.HeadSHA,
		HeadSHA:       stringValue(st.task.LastPushedSHA),
		IsOpenPR:      st.task.PRNumber != nil && st.task.LastPushedSHA != nil,
		CommitTitle:   formatPRCommitTitle(st.contract, st.issue),
		CommitBody:    fmt.Sprintf("Refs #%d", st.issue.Number),
		CommitTime:    commitTime,
		CoAuthorName:  coAuthor.Name,
		CoAuthorEmail: coAuthor.Email,
		SkipCoAuthor:  !st.repoCfg.CoAuthor.Enabled || isDependabot,
	})
	if err != nil {
		return "", err
	}

	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		PendingPushSHA: &prep.CommitSHA,
		BranchName:     &branchName,
		BaseBranch:     &baseBranch,
	})
	if err != nil {
		return "", err
	}
	st.task = updated

	if err := s.assertTaskPublishable(ctx, st.task.TaskID, st.args.ClaimEpoch); err != nil {
		return "", err
	}

	pushReq := PushRequest{
		Repo:              st.repo,
		RepoDir:           payload.PristineDir,
		RemoteURL:         st.repoMeta.CloneURL,
		Branch:            branchName,
		CommitSHA:         prep.CommitSHA,
		PendingPushSHA:    prep.CommitSHA,
		ExpectedRemoteSHA: stringValue(st.task.LastPushedSHA),
		ForceWithLease:    st.args.Lane == workflow.OriginLaneRebase || st.args.Lane == workflow.OriginLaneAutoRebase,
	}
	if err := s.gitPusher.Push(ctx, pushReq); err != nil {
		return "", err
	}

	updatedAfterPush, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, durable.TaskUpdate{
		LastPushedSHA:       &prep.CommitSHA,
		ClearPendingPushSHA: true,
	})
	if err != nil {
		return "", err
	}
	st.task = updatedAfterPush
	return prep.CommitSHA, nil
}

func (s *Service) resolveIssueCoAuthor(ctx context.Context, st *episodeState, isDependabot bool) forge.CoAuthor {
	if !st.repoCfg.CoAuthor.Enabled || isDependabot || strings.TrimSpace(st.issue.Author.Login) == "" {
		return forge.CoAuthor{}
	}
	ca, err := s.gitForge.ResolveCoAuthor(ctx, st.issue.Author.Login)
	if err != nil {
		return forge.CoAuthor{}
	}
	return ca
}

func (s *Service) upsertReadyPullRequest(
	ctx context.Context,
	st *episodeState,
	branchName, baseBranch, prBody string,
) (forge.PullRequest, error) {
	headLookup := st.repo.Owner + ":" + branchName
	existing, err := s.gitForge.FindOpenPullRequestByHead(ctx, st.repo, headLookup)
	if err != nil {
		return forge.PullRequest{}, classifyForgeError(err, "find open pull request")
	}

	prTitle := formatPRCommitTitle(st.contract, st.issue)
	if existing == nil {
		created, createErr := s.gitForge.CreatePullRequest(ctx, st.repo, forge.CreatePRInput{
			Title: prTitle,
			Body:  prBody,
			Head:  branchName,
			Base:  baseBranch,
			Draft: false,
		})
		if createErr == nil {
			return created, nil
		}
		if isForge422(createErr) {
			if recovered, recErr := s.gitForge.FindOpenPullRequestByHead(ctx, st.repo, headLookup); recErr == nil && recovered != nil {
				existing = recovered
			} else {
				return forge.PullRequest{}, createErr
			}
		} else {
			return forge.PullRequest{}, classifyForgeError(createErr, "create pull request")
		}
	}

	updatedPR, updErr := s.gitForge.UpdatePullRequest(ctx, st.repo, existing.Number, &prTitle, &prBody, &baseBranch)
	if updErr == nil {
		existing = &updatedPR
	}
	if existing.Draft {
		if readyErr := s.gitForge.MarkPRReadyForReview(ctx, st.repo, existing.Number, existing.NodeID); readyErr != nil {
			return forge.PullRequest{}, classifyForgeError(readyErr, "mark PR ready for review")
		}
		existing.Draft = false
	}
	return *existing, nil
}

func (s *Service) finalizePublishedState(
	ctx context.Context,
	st *episodeState,
	pr forge.PullRequest,
	branchName, baseBranch, pushedSHA string,
	diffLines int,
) error {
	statusComment := fmt.Sprintf("%s\nReady for review on PR #%d (`%s` @ `%s`).",
		statusMarker, pr.Number, branchName, shortSHALabel(pushedSHA))
	_, _ = s.workTracker.UpsertMarkerComment(ctx, st.repo, st.issue.Number, statusMarker, statusComment)

	nextState := workflow.StateReadyForReview
	var addLabels, removeLabels []string
	if st.task.Status == workflow.StateReviewing {
		tr, err := workflow.Transition(st.task.Status, workflow.EventReviewApproved, workflow.TransitionContext{
			ClaimEpoch:          st.task.ClaimEpoch,
			OriginLane:          st.task.OriginLane,
			PendingLane:         st.task.PendingLane,
			PendingRevise:       st.task.PendingRevise,
			NeedsRetargetRebase: st.task.NeedsRetargetRebase,
		})
		if err != nil {
			return err
		}
		nextState = tr.To
		addLabels = tr.AddLabels
		removeLabels = tr.RemoveLabels
	} else {
		addLabels = []string{workflow.LabelReadyForReview}
		removeLabels = []string{workflow.LabelInProgress}
	}

	upd := durable.TaskUpdate{
		Status:           &nextState,
		PRNumber:         &pr.Number,
		PRNodeID:         nonEmptyPtr(pr.NodeID),
		BranchName:       &branchName,
		BaseBranch:       &baseBranch,
		ClearActiveRunID: true,
	}
	if st.task.InitialReadySHA == nil {
		upd.InitialReadySHA = &pushedSHA
		upd.InitialDiffLines = &diffLines
	}

	updated, err := s.backend.TransitionTaskCAS(ctx, st.task.TaskID, st.task.ClaimEpoch, upd)
	if err != nil {
		return err
	}
	st.task = updated
	s.syncIssueLabels(ctx, st.repo, st.issue.Number, addLabels, removeLabels)
	s.settleOrReleaseEpisodeBudget(ctx, st, false)
	if _, err := s.backend.CompleteClaimCAS(ctx, st.args.ClaimID, st.task.ClaimEpoch); err != nil {
		return err
	}
	s.logInfo(ctx, "published ready PR for task", "task_id", st.task.TaskID, "repo", st.repo.String(), "pr", pr.Number, "sha", pushedSHA)
	return nil
}

func resolveBaseBranchName(task durable.Task, repoMeta forge.Repository) string {
	if task.BaseBranch != nil && strings.TrimSpace(*task.BaseBranch) != "" {
		return strings.TrimSpace(*task.BaseBranch)
	}
	if strings.TrimSpace(repoMeta.DefaultBranch) != "" {
		return strings.TrimSpace(repoMeta.DefaultBranch)
	}
	return "main"
}

func formatPRCommitTitle(contract *workflow.TaskContract, issue forge.Issue) string {
	ct := "feat"
	if contract != nil && contract.ChangeType != "" {
		ct = contract.ChangeType
	}
	title := strings.TrimSpace(issue.Title)
	title = strings.TrimPrefix(title, "[Task]:")
	title = strings.TrimPrefix(title, "[Feature]:")
	title = strings.TrimSpace(title)
	if title == "" {
		title = fmt.Sprintf("implement issue #%d", issue.Number)
	}
	return fmt.Sprintf("%s(#%d): %s", ct, issue.Number, title)
}

func deterministicCommitTime(task durable.Task, round int, clk interface{ Now() time.Time }) time.Time {
	base := task.CreatedAt
	if base.IsZero() {
		base = clk.Now()
	}
	offset := time.Duration(task.ClaimEpoch*100+int64(max(1, round))) * time.Second
	return base.UTC().Truncate(time.Second).Add(offset)
}

func nonEmptyPtr(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func slicesClone(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}
