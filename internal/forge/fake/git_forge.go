package fake

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

const githubNoreplyDomain = "users.noreply.github.com"

// GetRepository fetches normalized repository metadata or returns 404 if not seeded.
func (f *FakeForge) GetRepository(ctx context.Context, repo forge.RepoID) (forge.Repository, error) {
	if err := f.faults.begin(ctx, OpGetRepository, repo); err != nil {
		return forge.Repository{}, err
	}
	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, ok := f.repos[repoKey(repo)]
	if !ok || !rs.hasMetadata {
		return forge.Repository{}, newNotFoundError("repository " + repo.String())
	}
	return rs.repo, nil
}

// GetUserPermission returns the configured collaborator permission level, defaulting to PermissionNone.
func (f *FakeForge) GetUserPermission(ctx context.Context, repo forge.RepoID, username string) (forge.PermissionLevel, error) {
	if err := f.faults.begin(ctx, OpGetUserPermission, repo); err != nil {
		return forge.PermissionNone, err
	}
	norm := strings.ToLower(strings.TrimSpace(username))

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.PermissionNone, err
	}
	if isBlank(norm) || rs == nil {
		return forge.PermissionNone, nil
	}
	if perm, ok := rs.permissions[norm]; ok {
		return perm, nil
	}
	return forge.PermissionNone, nil
}

// GetFileContent fetches seeded file content at (repo, ref, path) or returns 404.
func (f *FakeForge) GetFileContent(ctx context.Context, repo forge.RepoID, path string, ref string) ([]byte, error) {
	if err := f.faults.begin(ctx, OpGetFileContent, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, newNotFoundError("file " + path)
	}
	targetRef := strings.TrimSpace(ref)
	if isBlank(targetRef) {
		targetRef = rs.defaultBranch()
	}
	refFiles := rs.files[targetRef]
	if refFiles == nil {
		return nil, newNotFoundError("file " + path)
	}
	data, ok := refFiles[cleanRepoPath(path)]
	if !ok {
		return nil, newNotFoundError("file " + path)
	}
	return cloneBytes(data), nil
}

// ListOpenPullRequestsConditional returns open pull requests with ETag/304 and HighWaterAt support.
func (f *FakeForge) ListOpenPullRequestsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.PullRequest], error) {
	if err := f.faults.begin(ctx, OpListOpenPullRequestsConditional, repo); err != nil {
		return forge.ConditionalResponse[forge.PullRequest]{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.ConditionalResponse[forge.PullRequest]{}, err
	}
	if rs == nil {
		return emptyConditionalResponse[forge.PullRequest](StreamOpenPullRequests, req, f.defaultPollInterval), nil
	}

	var openPRs []forge.PullRequest
	for _, pr := range rs.prs {
		if strings.EqualFold(pr.State, "open") {
			openPRs = append(openPRs, clonePR(*pr))
		}
	}
	return evalConditional(
		rs,
		StreamOpenPullRequests,
		req,
		openPRs,
		func(p forge.PullRequest) time.Time { return p.UpdatedAt },
		func(a, b forge.PullRequest) int { return cmpInt64(a.Number, b.Number) },
	), nil
}

// GetPullRequest fetches a single pull request by number or returns 404.
func (f *FakeForge) GetPullRequest(ctx context.Context, repo forge.RepoID, number int64) (forge.PullRequest, error) {
	if err := f.faults.begin(ctx, OpGetPullRequest, repo); err != nil {
		return forge.PullRequest{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.PullRequest{}, err
	}
	if rs == nil {
		return forge.PullRequest{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	pr, ok := rs.prs[number]
	if !ok {
		return forge.PullRequest{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	return clonePR(*pr), nil
}

// FindOpenPullRequestByHead finds an open pull request matching head ("owner:branch" or "branch").
func (f *FakeForge) FindOpenPullRequestByHead(ctx context.Context, repo forge.RepoID, head string) (*forge.PullRequest, error) {
	if err := f.faults.begin(ctx, OpFindOpenPullRequestByHead, repo); err != nil {
		return nil, err
	}
	if isBlank(head) {
		return nil, nil
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, nil
	}
	pr := findOpenPRByHeadLocked(rs, repo, head)
	if pr == nil {
		return nil, nil
	}
	cp := clonePR(*pr)
	return &cp, nil
}

// CreatePullRequest creates a pull request, rejecting duplicate open heads with 422 unless configured.
func (f *FakeForge) CreatePullRequest(ctx context.Context, repo forge.RepoID, input forge.CreatePRInput) (forge.PullRequest, error) {
	if err := f.faults.begin(ctx, OpCreatePullRequest, repo); err != nil {
		return forge.PullRequest{}, err
	}
	if err := validateCreatePRInput(input); err != nil {
		return forge.PullRequest{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.PullRequest{}, err
	}
	if raceWinner, ok := f.popCreatePRRaceLocked(repo); ok {
		if findOpenPRByHeadLocked(rs, repo, input.Head) == nil {
			f.storePullRequestLocked(rs, raceWinner)
		}
		return forge.PullRequest{}, newDuplicatePRError(input.Head)
	}
	if existing := findOpenPRByHeadLocked(rs, repo, input.Head); existing != nil {
		if res, handled, err := f.resolveDuplicateOpenPR(input.Head, existing); handled {
			return res, err
		}
	}

	pr := f.buildCreatedPRLocked(rs, repo, input)
	stored := f.storePullRequestLocked(rs, pr)
	return clonePR(stored), nil
}

func validateCreatePRInput(input forge.CreatePRInput) error {
	if isBlank(input.Title) || isBlank(input.Head) || isBlank(input.Base) {
		return newValidationError("title, head, and base are required")
	}
	return nil
}

func (f *FakeForge) resolveDuplicateOpenPR(head string, existing *forge.PullRequest) (forge.PullRequest, bool, error) {
	switch f.duplicatePRPolicy {
	case DuplicatePRReturnExisting:
		return clonePR(*existing), true, nil
	case DuplicatePRAllow:
		return forge.PullRequest{}, false, nil
	case DuplicatePRReject422:
		return forge.PullRequest{}, true, newDuplicatePRError(head)
	default:
		return forge.PullRequest{}, true, newDuplicatePRError(head)
	}
}

func (f *FakeForge) popCreatePRRaceLocked(repo forge.RepoID) (forge.PullRequest, bool) {
	key := repoKey(repo)
	q := f.createPRRaces[key]
	if len(q) == 0 {
		return forge.PullRequest{}, false
	}
	winner := q[0]
	if len(q) == 1 {
		delete(f.createPRRaces, key)
	} else {
		f.createPRRaces[key] = q[1:]
	}
	return winner, true
}

func (f *FakeForge) buildCreatedPRLocked(rs *repoStore, repo forge.RepoID, input forge.CreatePRInput) forge.PullRequest {
	headOwner, headBranch := splitHeadRef(repo, input.Head)
	num := rs.nextNum
	headSHA := rs.branches[headBranch]
	if headSHA == "" {
		headSHA = fmt.Sprintf("sha-%s-%d", sanitizeRefSlug(headBranch), num)
	}
	baseSHA := rs.branches[input.Base]
	if baseSHA == "" {
		baseSHA = "sha-base-" + sanitizeRefSlug(input.Base)
	}
	mergeable := true
	now := f.now()
	return forge.PullRequest{
		Number:         num,
		Title:          input.Title,
		Body:           input.Body,
		State:          "open",
		Draft:          input.Draft,
		Mergeable:      &mergeable,
		MergeableState: "clean",
		HeadRef:        headBranch,
		HeadSHA:        headSHA,
		HeadRepo:       headOwner + "/" + repo.Name,
		BaseRef:        input.Base,
		BaseSHA:        baseSHA,
		Author:         f.defaultActor,
		CreatedAt:      now,
		UpdatedAt:      now,
		HTMLURL:        fmt.Sprintf("https://github.com/%s/pull/%d", repo.String(), num),
	}
}

// UpdatePullRequest updates mutable fields (title, body, base) on a pull request.
func (f *FakeForge) UpdatePullRequest(
	ctx context.Context,
	repo forge.RepoID,
	number int64,
	title, body, base *string,
) (forge.PullRequest, error) {
	if err := f.faults.begin(ctx, OpUpdatePullRequest, repo); err != nil {
		return forge.PullRequest{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.PullRequest{}, err
	}
	pr, ok := rs.prs[number]
	if !ok {
		return forge.PullRequest{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	if title != nil {
		pr.Title = *title
	}
	if body != nil {
		pr.Body = *body
	}
	if base != nil {
		pr.BaseRef = *base
	}
	pr.UpdatedAt = f.now()
	syncIssueFromPRLocked(rs, *pr)
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return clonePR(*pr), nil
}

// MarkPRReadyForReview transitions a draft pull request to ready for review.
func (f *FakeForge) MarkPRReadyForReview(ctx context.Context, repo forge.RepoID, number int64, nodeID string) error {
	if err := f.faults.begin(ctx, OpMarkPRReadyForReview, repo); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	pr := findPRByNumberOrNodeLocked(rs, number, nodeID)
	if pr == nil {
		return newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	now := f.now()
	pr.Draft = false
	pr.UpdatedAt = now
	syncIssueFromPRLocked(rs, *pr)
	rs.timelines[pr.Number] = append(rs.timelines[pr.Number], forge.TimelineEvent{
		ID:        f.allocIDLocked(),
		Event:     "ready_for_review",
		Actor:     f.defaultActor,
		CreatedAt: now,
	})
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return nil
}

// ClosePullRequest closes an existing pull request.
func (f *FakeForge) ClosePullRequest(ctx context.Context, repo forge.RepoID, number int64) error {
	if err := f.faults.begin(ctx, OpClosePullRequest, repo); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	pr, ok := rs.prs[number]
	if !ok {
		return newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	now := f.now()
	pr.State = "closed"
	pr.ClosedAt = &now
	pr.UpdatedAt = now
	syncIssueFromPRLocked(rs, *pr)
	rs.timelines[pr.Number] = append(rs.timelines[pr.Number], forge.TimelineEvent{
		ID:        f.allocIDLocked(),
		Event:     "closed",
		Actor:     f.defaultActor,
		CreatedAt: now,
	})
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return nil
}

// DeleteBranch deletes a branch ref idempotently (no error if absent).
func (f *FakeForge) DeleteBranch(ctx context.Context, repo forge.RepoID, branch string) error {
	if err := f.faults.begin(ctx, OpDeleteBranch, repo); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return nil
	}
	delete(rs.branches, trimmed)
	rs.deletedBr = append(rs.deletedBr, trimmed)
	return nil
}

// ListPRReviews lists all submitted reviews on a pull request.
func (f *FakeForge) ListPRReviews(ctx context.Context, repo forge.RepoID, number int64) ([]forge.Review, error) {
	if err := f.faults.begin(ctx, OpListPRReviews, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	if _, ok := rs.prs[number]; !ok {
		return nil, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	revs := rs.reviews[number]
	out := make([]forge.Review, len(revs))
	copy(out, revs)
	return out, nil
}

// ListPRReviewCommentsConditional polls inline PR review comments with ETag/304 and HighWaterAt support.
func (f *FakeForge) ListPRReviewCommentsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Comment], error) {
	if err := f.faults.begin(ctx, OpListPRReviewCommentsConditional, repo); err != nil {
		return forge.ConditionalResponse[forge.Comment]{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.ConditionalResponse[forge.Comment]{}, err
	}
	if rs == nil {
		return emptyConditionalResponse[forge.Comment](StreamPRReviewComments, req, f.defaultPollInterval), nil
	}

	comments := make([]forge.Comment, 0, len(rs.prCmts))
	for _, cm := range rs.prCmts {
		comments = append(comments, *cm)
	}
	return evalConditional(
		rs,
		StreamPRReviewComments,
		req,
		comments,
		func(c forge.Comment) time.Time { return c.UpdatedAt },
		func(a, b forge.Comment) int { return cmpInt64(a.ID, b.ID) },
	), nil
}

// SubmitPRReview submits a pull request review and optional inline review comments.
// Inline validation errors (e.g. Line <= 0, injected 422, or strict diff mismatch) fail atomically with 422.
func (f *FakeForge) SubmitPRReview(ctx context.Context, repo forge.RepoID, number int64, input forge.PRReviewInput) (forge.Review, error) {
	if err := f.faults.begin(ctx, OpSubmitPRReview, repo); err != nil {
		return forge.Review{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.Review{}, err
	}
	pr, ok := rs.prs[number]
	if !ok {
		return forge.Review{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	if err := f.validateInlineCommentsLocked(repo, number, input.Comments); err != nil {
		return forge.Review{}, err
	}

	now := f.now()
	commitID := strings.TrimSpace(input.CommitID)
	if isBlank(commitID) {
		commitID = pr.HeadSHA
	}
	rev := forge.Review{
		ID:          f.allocIDLocked(),
		PRNumber:    number,
		Author:      f.defaultActor,
		State:       normalizeReviewState(input.Event),
		Body:        input.Body,
		CommitID:    commitID,
		SubmittedAt: now,
	}
	rev.NodeID = fmt.Sprintf("PRR_node_%d", rev.ID)
	rs.reviews[number] = append(rs.reviews[number], rev)
	f.storeInlineCommentsLocked(rs, number, commitID, now, input.Comments)

	pr.UpdatedAt = now
	syncIssueFromPRLocked(rs, *pr)
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return rev, nil
}

func (f *FakeForge) validateInlineCommentsLocked(repo forge.RepoID, number int64, comments []forge.InlineComment) error {
	rk := repoKey(repo)
	diffLines := f.validDiffLines[prDiffKey{repoKey: rk, prNumber: number}]
	hasDiffRules := diffLines != nil || f.strictDiffValidation

	for _, cm := range comments {
		cleanPath := cleanRepoPath(cm.Path)
		if isBlank(cleanPath) || cm.Line <= 0 {
			return newInvalidInlineError(cm.Path, cm.Line, "path must be non-empty and line must be positive")
		}
		if matched, reason := f.matchInline422RuleLocked(rk, number, cm); matched {
			return newInvalidInlineError(cm.Path, cm.Line, reason)
		}
		if hasDiffRules {
			lines := diffLines[cleanPath]
			if _, ok := lines[cm.Line]; !ok {
				return newInvalidInlineError(cm.Path, cm.Line, "line is not part of pull request diff")
			}
		}
	}
	return nil
}

func (f *FakeForge) matchInline422RuleLocked(rk string, number int64, cm forge.InlineComment) (bool, string) {
	for i, rule := range f.inline422Rules {
		if !rule.matches(rk, number, cm) {
			continue
		}
		if rule.oneShot {
			f.inline422Rules = slices.Delete(f.inline422Rules, i, i+1)
		}
		return true, "injected 422 inline review error"
	}
	return false, ""
}

func (f *FakeForge) storeInlineCommentsLocked(
	rs *repoStore,
	prNumber int64,
	commitID string,
	now time.Time,
	comments []forge.InlineComment,
) {
	if len(comments) == 0 {
		return
	}
	for _, cm := range comments {
		side := strings.TrimSpace(cm.Side)
		if isBlank(side) {
			side = "RIGHT"
		}
		id := f.allocIDLocked()
		rs.prCmts[id] = &forge.Comment{
			ID:        id,
			NodeID:    fmt.Sprintf("PRRC_node_%d", id),
			PRNumber:  prNumber,
			Author:    f.defaultActor,
			Body:      cm.Body,
			Path:      cleanRepoPath(cm.Path),
			Line:      cm.Line,
			Side:      side,
			CommitID:  commitID,
			CreatedAt: now,
			UpdatedAt: now,
		}
	}
	rs.bumpStream(StreamPRReviewComments)
}

// GetPRDiff returns the seeded unified diff for PR number, or 404 if the PR does not exist.
func (f *FakeForge) GetPRDiff(ctx context.Context, repo forge.RepoID, number int64) (string, error) {
	if err := f.faults.begin(ctx, OpGetPRDiff, repo); err != nil {
		return "", err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return "", err
	}
	if rs == nil {
		return "", newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	if _, ok := rs.prs[number]; !ok {
		return "", newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	return rs.prDiffs[number], nil
}

// ListCheckRuns lists check runs for a commit SHA or branch ref.
func (f *FakeForge) ListCheckRuns(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CheckRun, error) {
	if err := f.faults.begin(ctx, OpListCheckRuns, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, nil
	}
	sha := resolveRefLocked(rs, ref)
	var out []forge.CheckRun
	for _, cr := range rs.checkRuns {
		if cr.HeadSHA == sha {
			out = append(out, cloneCheckRun(*cr))
		}
	}
	slices.SortFunc(out, func(a, b forge.CheckRun) int {
		return cmpInt64(a.ID, b.ID)
	})
	return out, nil
}

// UpsertCheckRun creates or updates a check run keyed deterministically by (head_sha, name).
func (f *FakeForge) UpsertCheckRun(ctx context.Context, repo forge.RepoID, input forge.CheckRunInput) (forge.CheckRun, error) {
	if err := f.faults.begin(ctx, OpUpsertCheckRun, repo); err != nil {
		return forge.CheckRun{}, err
	}
	if isBlank(input.Name) || isBlank(input.HeadSHA) {
		return forge.CheckRun{}, newValidationError("check run name and head_sha are required")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.CheckRun{}, err
	}
	now := f.now()
	key := checkRunKey(input.HeadSHA, input.Name)
	existing, ok := rs.checkRuns[key]
	if !ok {
		existing = &forge.CheckRun{
			ID:        f.allocIDLocked(),
			Name:      input.Name,
			HeadSHA:   input.HeadSHA,
			StartedAt: &now,
		}
		rs.checkRuns[key] = existing
	}
	if existing.StartedAt == nil {
		started := now
		existing.StartedAt = &started
	}
	existing.Status = input.Status
	existing.Conclusion = input.Conclusion
	existing.Title = input.Title
	existing.Summary = input.Summary
	existing.DetailsURL = input.DetailsURL
	if strings.EqualFold(input.Status, "completed") {
		completed := now
		existing.CompletedAt = &completed
	} else {
		existing.CompletedAt = nil
	}
	return cloneCheckRun(*existing), nil
}

// ListCommitStatuses lists the latest commit statuses per context for ref (SHA or branch).
func (f *FakeForge) ListCommitStatuses(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CommitStatus, error) {
	if err := f.faults.begin(ctx, OpListCommitStatuses, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, nil
	}
	sha := resolveRefLocked(rs, ref)
	prefix := sha + "\x00"
	var out []forge.CommitStatus
	for k, st := range rs.statuses {
		if strings.HasPrefix(k, prefix) {
			out = append(out, *st)
		}
	}
	slices.SortFunc(out, func(a, b forge.CommitStatus) int {
		if a.UpdatedAt.After(b.UpdatedAt) {
			return -1
		}
		if b.UpdatedAt.After(a.UpdatedAt) {
			return 1
		}
		return cmpInt64(a.ID, b.ID)
	})
	return out, nil
}

// CreateCommitStatus records a commit status for (sha, context).
func (f *FakeForge) CreateCommitStatus(ctx context.Context, repo forge.RepoID, input forge.CommitStatusInput) (forge.CommitStatus, error) {
	if err := f.faults.begin(ctx, OpCreateCommitStatus, repo); err != nil {
		return forge.CommitStatus{}, err
	}
	if isBlank(input.SHA) || isBlank(input.State) || isBlank(input.Context) {
		return forge.CommitStatus{}, newValidationError("sha, state, and context are required")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.CommitStatus{}, err
	}
	now := f.now()
	st := forge.CommitStatus{
		ID:          f.allocIDLocked(),
		State:       input.State,
		Context:     input.Context,
		Description: input.Description,
		TargetURL:   input.TargetURL,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	rs.statuses[commitStatusKey(input.SHA, input.Context)] = &st
	rs.statusHist[input.SHA] = append(rs.statusHist[input.SHA], st)
	return st, nil
}

// ResolveCoAuthor resolves a GitHub login to an immutable `<id>+<login>@users.noreply.github.com` CoAuthor.
func (f *FakeForge) ResolveCoAuthor(ctx context.Context, login string) (forge.CoAuthor, error) {
	if err := f.faults.begin(ctx, OpResolveCoAuthor, forge.RepoID{}); err != nil {
		return forge.CoAuthor{}, err
	}
	trimmed := strings.TrimSpace(login)
	if isBlank(trimmed) {
		return forge.CoAuthor{}, errors.New("resolve co-author: login is required")
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	norm := strings.ToLower(trimmed)
	rec, ok := f.users[norm]
	if !ok {
		if !f.autoResolveCoAuthor {
			return forge.CoAuthor{}, newNotFoundError("user " + trimmed)
		}
		id := syntheticUserID(norm)
		return forge.CoAuthor{
			ID:    id,
			Login: trimmed,
			Name:  trimmed,
			Email: fmt.Sprintf("%d+%s@%s", id, trimmed, githubNoreplyDomain),
		}, nil
	}
	if rec.user.ID <= 0 {
		return forge.CoAuthor{}, fmt.Errorf("resolve co-author %q: missing positive user id", trimmed)
	}
	resolvedLogin := strings.TrimSpace(rec.user.Login)
	if isBlank(resolvedLogin) {
		resolvedLogin = trimmed
	}
	name := strings.TrimSpace(rec.name)
	if isBlank(name) {
		name = resolvedLogin
	}
	return forge.CoAuthor{
		ID:    rec.user.ID,
		Login: resolvedLogin,
		Name:  name,
		Email: fmt.Sprintf("%d+%s@%s", rec.user.ID, resolvedLogin, githubNoreplyDomain),
	}, nil
}

func syntheticUserID(normLogin string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(normLogin))
	return int64(h.Sum32()) + 1
}

func splitHeadRef(repo forge.RepoID, head string) (owner, branch string) {
	trimmed := strings.TrimSpace(head)
	if o, b, ok := strings.Cut(trimmed, ":"); ok {
		return strings.TrimSpace(o), strings.TrimSpace(b)
	}
	return repo.Owner, trimmed
}

func headRepoOwner(headRepo string) string {
	owner, _, ok := strings.Cut(strings.TrimSpace(headRepo), "/")
	if ok {
		return strings.ToLower(owner)
	}
	return strings.ToLower(strings.TrimSpace(headRepo))
}

func findOpenPRByHeadLocked(rs *repoStore, repo forge.RepoID, head string) *forge.PullRequest {
	wantOwner, wantBranch := splitHeadRef(repo, head)
	wantOwner = strings.ToLower(wantOwner)

	var matched *forge.PullRequest
	for _, pr := range rs.prs {
		if !strings.EqualFold(pr.State, "open") || pr.HeadRef != wantBranch {
			continue
		}
		if !headOwnerMatches(pr.HeadRepo, repo.Owner, wantOwner) {
			continue
		}
		if matched == nil || pr.Number < matched.Number {
			matched = pr
		}
	}
	return matched
}

func headOwnerMatches(prHeadRepo, defaultOwner, wantOwner string) bool {
	if isBlank(prHeadRepo) {
		return strings.EqualFold(wantOwner, defaultOwner)
	}
	return headRepoOwner(prHeadRepo) == wantOwner
}

func findPRByNumberOrNodeLocked(rs *repoStore, number int64, nodeID string) *forge.PullRequest {
	if pr, ok := rs.prs[number]; ok {
		return pr
	}
	if !isBlank(nodeID) {
		for _, pr := range rs.prs {
			if pr.NodeID == nodeID {
				return pr
			}
		}
	}
	return nil
}

func resolveRefLocked(rs *repoStore, ref string) string {
	trimmed := strings.TrimSpace(ref)
	if sha, ok := rs.branches[trimmed]; ok && !isBlank(sha) {
		return sha
	}
	return trimmed
}

func normalizeReviewState(event string) string {
	switch strings.ToUpper(strings.TrimSpace(event)) {
	case "APPROVE":
		return "APPROVED"
	case "REQUEST_CHANGES":
		return "CHANGES_REQUESTED"
	case "DISMISS":
		return "DISMISSED"
	case "", "COMMENT":
		return "COMMENTED"
	default:
		return strings.ToUpper(strings.TrimSpace(event))
	}
}

func sanitizeRefSlug(ref string) string {
	replacer := strings.NewReplacer("/", "-", ":", "-", " ", "-")
	return replacer.Replace(strings.TrimSpace(ref))
}
