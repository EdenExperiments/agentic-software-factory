package fake

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

var (
	_ forge.GitForgePort    = (*FakeForge)(nil)
	_ forge.WorkTrackerPort = (*FakeForge)(nil)
	_ forge.AlertSourcePort = (*FakeForge)(nil)
	_ forge.CodeQualityPort = (*FakeForge)(nil)
)

const (
	defaultActorID     int64 = 42001
	defaultActorLogin        = "factory-bot[bot]"
	defaultActorType         = "Bot"
	highWaterTieMargin       = 2 * time.Second
)

// DuplicatePRPolicy controls how CreatePullRequest behaves when an open PR
// already exists for the same head branch.
type DuplicatePRPolicy int

const (
	// DuplicatePRReject422 rejects duplicate open head branches with a 422 APIError (default).
	DuplicatePRReject422 DuplicatePRPolicy = iota
	// DuplicatePRReturnExisting returns the existing open PR idempotently.
	DuplicatePRReturnExisting
	// DuplicatePRAllow creates an additional open PR even when one exists for the same head.
	DuplicatePRAllow
)

// StreamKind identifies a conditional polling stream tracked for ETag/304 responses.
type StreamKind string

const (
	StreamIssues           StreamKind = "issues"
	StreamOpenPullRequests StreamKind = "pulls_open"
	StreamIssueComments    StreamKind = "issue_comments"
	StreamPRReviewComments StreamKind = "pulls_comments"
	StreamDependabotAlerts StreamKind = "dependabot_alerts"
)

// Option configures a FakeForge instance.
type Option func(*FakeForge)

// WithClock configures a deterministic Clock for all FakeForge timestamps.
func WithClock(clock core.Clock) Option {
	return func(f *FakeForge) {
		if clock != nil {
			f.clock = clock
		}
	}
}

// WithActor configures the default actor assigned to created issues, PRs, comments, and events.
func WithActor(actor forge.User) Option {
	return func(f *FakeForge) {
		if !isBlank(actor.Login) {
			f.defaultActor = actor
		}
	}
}

// WithDuplicatePRPolicy configures duplicate open head PR handling in CreatePullRequest.
func WithDuplicatePRPolicy(policy DuplicatePRPolicy) Option {
	return func(f *FakeForge) {
		f.duplicatePRPolicy = policy
	}
}

// WithAutoResolveCoAuthor allows ResolveCoAuthor to synthesize deterministic IDs for unseeded logins.
func WithAutoResolveCoAuthor(enabled bool) Option {
	return func(f *FakeForge) {
		f.autoResolveCoAuthor = enabled
	}
}

// WithRequireRepository requires repositories to be explicitly seeded before port operations succeed.
func WithRequireRepository(enabled bool) Option {
	return func(f *FakeForge) {
		f.requireRepo = enabled
	}
}

// WithPollInterval configures the default PollInterval hint (seconds) on conditional responses.
func WithPollInterval(seconds int) Option {
	return func(f *FakeForge) {
		if seconds >= 0 {
			f.defaultPollInterval = seconds
		}
	}
}

// WithStrictDiffValidation enables strict inline comment line checking against SetValidPRDiffLines.
func WithStrictDiffValidation(enabled bool) Option {
	return func(f *FakeForge) {
		f.strictDiffValidation = enabled
	}
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

type userRecord struct {
	user forge.User
	name string
}

type prDiffKey struct {
	repoKey  string
	prNumber int64
}

type codeQualityEntry struct {
	ref   string
	alert forge.CodeQualityAlert
}

type repoStore struct {
	hasMetadata  bool
	repo         forge.Repository
	pollInterval int
	permissions  map[string]forge.PermissionLevel
	files        map[string]map[string][]byte
	branches     map[string]string
	deletedBr    []string
	nextNum      int64
	issues       map[int64]*forge.Issue
	prs          map[int64]*forge.PullRequest
	prDiffs      map[int64]string
	issueCmts    map[int64]*forge.Comment
	prCmts       map[int64]*forge.Comment
	reviews      map[int64][]forge.Review
	timelines    map[int64][]forge.TimelineEvent
	checkRuns    map[string]*forge.CheckRun
	statuses     map[string]*forge.CommitStatus
	statusHist   map[string][]forge.CommitStatus
	dependabot   map[int64]*forge.DependabotAlert
	codeQuality  []codeQualityEntry
	streamVer    map[StreamKind]int64
}

func newRepoStore(repo forge.RepoID, defaultPollInterval int) *repoStore {
	return &repoStore{
		repo: forge.Repository{
			ID:            repo,
			FullName:      repo.String(),
			DefaultBranch: "main",
			Visibility:    forge.VisibilityPrivate,
			Private:       true,
		},
		pollInterval: defaultPollInterval,
		permissions:  make(map[string]forge.PermissionLevel),
		files:        make(map[string]map[string][]byte),
		branches:     make(map[string]string),
		nextNum:      1,
		issues:       make(map[int64]*forge.Issue),
		prs:          make(map[int64]*forge.PullRequest),
		prDiffs:      make(map[int64]string),
		issueCmts:    make(map[int64]*forge.Comment),
		prCmts:       make(map[int64]*forge.Comment),
		reviews:      make(map[int64][]forge.Review),
		timelines:    make(map[int64][]forge.TimelineEvent),
		checkRuns:    make(map[string]*forge.CheckRun),
		statuses:     make(map[string]*forge.CommitStatus),
		statusHist:   make(map[string][]forge.CommitStatus),
		dependabot:   make(map[int64]*forge.DependabotAlert),
		streamVer:    make(map[StreamKind]int64),
	}
}

func (rs *repoStore) bumpStream(stream StreamKind) {
	rs.streamVer[stream]++
}

func (rs *repoStore) etag(stream StreamKind) string {
	return fmt.Sprintf(`"fake-%s-%d"`, stream, rs.streamVer[stream])
}

func (rs *repoStore) defaultBranch() string {
	if !isBlank(rs.repo.DefaultBranch) {
		return rs.repo.DefaultBranch
	}
	return "main"
}

// FakeForge is an in-memory, concurrency-safe implementation of GitForgePort,
// WorkTrackerPort, AlertSourcePort, and CodeQualityPort.
type FakeForge struct {
	mu                   sync.RWMutex
	clock                core.Clock
	defaultActor         forge.User
	duplicatePRPolicy    DuplicatePRPolicy
	autoResolveCoAuthor  bool
	requireRepo          bool
	defaultPollInterval  int
	strictDiffValidation bool

	nextID         int64
	repos          map[string]*repoStore
	users          map[string]userRecord
	blockers       map[forge.BlockerRef][]forge.BlockerRef
	faults         *faultManager
	createPRRaces  map[string][]forge.PullRequest
	inline422Rules []inline422Rule
	validDiffLines map[prDiffKey]map[string]map[int]struct{}
}

// New constructs a FakeForge with optional configuration.
func New(opts ...Option) *FakeForge {
	f := &FakeForge{
		clock: wallClock{},
		defaultActor: forge.User{
			ID:    defaultActorID,
			Login: defaultActorLogin,
			Type:  defaultActorType,
		},
		nextID:         100,
		repos:          make(map[string]*repoStore),
		users:          make(map[string]userRecord),
		blockers:       make(map[forge.BlockerRef][]forge.BlockerRef),
		faults:         newFaultManager(),
		createPRRaces:  make(map[string][]forge.PullRequest),
		validDiffLines: make(map[prDiffKey]map[string]map[int]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

func (f *FakeForge) now() time.Time {
	return f.clock.Now().UTC()
}

func (f *FakeForge) allocIDLocked() int64 {
	f.nextID++
	return f.nextID
}

func (f *FakeForge) observeIDLocked(id int64) {
	if id >= f.nextID {
		f.nextID = id + 1
	}
}

func repoKey(repo forge.RepoID) string {
	return strings.ToLower(strings.TrimSpace(repo.Owner)) + "/" + strings.ToLower(strings.TrimSpace(repo.Name))
}

func (f *FakeForge) ensureRepoLocked(repo forge.RepoID) *repoStore {
	key := repoKey(repo)
	if rs, ok := f.repos[key]; ok {
		return rs
	}
	rs := newRepoStore(repo, f.defaultPollInterval)
	f.repos[key] = rs
	return rs
}

func (f *FakeForge) getRepoForReadLocked(repo forge.RepoID) (*repoStore, error) {
	key := repoKey(repo)
	rs, ok := f.repos[key]
	if !ok {
		if f.requireRepo {
			return nil, newNotFoundError("repository " + repo.String())
		}
		return nil, nil
	}
	if f.requireRepo && !rs.hasMetadata {
		return nil, newNotFoundError("repository " + repo.String())
	}
	return rs, nil
}

func (f *FakeForge) getRepoForWriteLocked(repo forge.RepoID) (*repoStore, error) {
	if f.requireRepo {
		key := repoKey(repo)
		rs, ok := f.repos[key]
		if !ok || !rs.hasMetadata {
			return nil, newNotFoundError("repository " + repo.String())
		}
		return rs, nil
	}
	return f.ensureRepoLocked(repo), nil
}

// SetClock updates the Clock used by FakeForge.
func (f *FakeForge) SetClock(clock core.Clock) {
	if clock == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = clock
}

// SetActor updates the default actor used for created resources.
func (f *FakeForge) SetActor(actor forge.User) {
	if isBlank(actor.Login) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaultActor = actor
}

// SetDuplicatePRPolicy updates duplicate open PR handling policy.
func (f *FakeForge) SetDuplicatePRPolicy(policy DuplicatePRPolicy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.duplicatePRPolicy = policy
}

// SetRepoPollInterval sets the PollInterval hint (seconds) returned for conditional streams on repo.
func (f *FakeForge) SetRepoPollInterval(repo forge.RepoID, seconds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	rs.pollInterval = seconds
}

// SeedRepository seeds or updates repository metadata (visibility, default branch, archived, clone URL).
func (f *FakeForge) SeedRepository(repo forge.Repository) {
	normalized := normalizeSeedRepo(repo)
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(normalized.ID)
	rs.hasMetadata = true
	rs.repo = normalized
}

func normalizeSeedRepo(repo forge.Repository) forge.Repository {
	resolveSeedRepoID(&repo)
	if repo.DefaultBranch == "" {
		repo.DefaultBranch = "main"
	}
	resolveSeedVisibility(&repo)
	return repo
}

func resolveSeedRepoID(repo *forge.Repository) {
	if (repo.ID.Owner == "" || repo.ID.Name == "") && repo.FullName != "" {
		if parsed, err := forge.ParseRepoID(repo.FullName); err == nil {
			repo.ID = parsed
		}
	}
	if repo.FullName == "" && repo.ID.Owner != "" && repo.ID.Name != "" {
		repo.FullName = repo.ID.String()
	}
}

func resolveSeedVisibility(repo *forge.Repository) {
	if repo.Visibility == "" {
		if repo.Private {
			repo.Visibility = forge.VisibilityPrivate
		} else {
			repo.Visibility = forge.VisibilityPublic
		}
	}
	if repo.Visibility == forge.VisibilityPrivate {
		repo.Private = true
	}
}

// SetUserPermission configures a collaborator's permission level on repo.
func (f *FakeForge) SetUserPermission(repo forge.RepoID, username string, level forge.PermissionLevel) {
	norm := strings.ToLower(strings.TrimSpace(username))
	if isBlank(norm) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	if level == forge.PermissionNone {
		delete(rs.permissions, norm)
		return
	}
	rs.permissions[norm] = level
}

// SeedUser registers a user for CoAuthor resolution.
func (f *FakeForge) SeedUser(user forge.User, displayName ...string) {
	norm := strings.ToLower(strings.TrimSpace(user.Login))
	if isBlank(norm) {
		return
	}
	name := ""
	if len(displayName) > 0 {
		name = strings.TrimSpace(displayName[0])
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observeIDLocked(user.ID)
	f.users[norm] = userRecord{user: user, name: name}
}

// SeedCoAuthor registers a CoAuthor profile directly for ResolveCoAuthor.
func (f *FakeForge) SeedCoAuthor(ca forge.CoAuthor) {
	f.SeedUser(forge.User{
		ID:    ca.ID,
		Login: ca.Login,
		Email: ca.Email,
	}, ca.Name)
}

// SeedFile stores file content at (repo, ref, path).
func (f *FakeForge) SeedFile(repo forge.RepoID, ref, path string, content []byte) {
	cleanPath := cleanRepoPath(path)
	if cleanPath == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	if isBlank(ref) {
		ref = rs.defaultBranch()
	}
	refFiles, ok := rs.files[ref]
	if !ok {
		refFiles = make(map[string][]byte)
		rs.files[ref] = refFiles
	}
	refFiles[cleanPath] = cloneBytes(content)
}

// DeleteFile removes a file at (repo, ref, path).
func (f *FakeForge) DeleteFile(repo forge.RepoID, ref, path string) {
	cleanPath := cleanRepoPath(path)
	f.mu.Lock()
	defer f.mu.Unlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return
	}
	if isBlank(ref) {
		ref = rs.defaultBranch()
	}
	if refFiles := rs.files[ref]; refFiles != nil {
		delete(refFiles, cleanPath)
	}
}

// SeedBranch registers a branch ref pointing to sha.
func (f *FakeForge) SeedBranch(repo forge.RepoID, branch, sha string) {
	b := strings.TrimSpace(branch)
	if isBlank(b) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	rs.branches[b] = sha
}

// SeedIssue inserts or replaces an issue in repo and bumps the issues stream ETag.
func (f *FakeForge) SeedIssue(repo forge.RepoID, issue forge.Issue) forge.Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()

	stored := cloneIssue(issue)
	if stored.Number <= 0 {
		stored.Number = rs.nextNum
	}
	if stored.Number >= rs.nextNum {
		rs.nextNum = stored.Number + 1
	}
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	if stored.State == "" {
		stored.State = "open"
	}
	if isBlank(stored.Author.Login) {
		stored.Author = f.defaultActor
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.issues[stored.Number] = &stored
	rs.bumpStream(StreamIssues)
	return cloneIssue(stored)
}

// SeedPullRequest inserts or replaces a PR in repo (syncing its Issue mirror) and bumps stream ETags.
func (f *FakeForge) SeedPullRequest(repo forge.RepoID, pr forge.PullRequest) forge.PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	stored := f.storePullRequestLocked(rs, pr)
	return clonePR(stored)
}

func (f *FakeForge) storePullRequestLocked(rs *repoStore, pr forge.PullRequest) forge.PullRequest {
	stored := f.normalizeStoredPRLocked(rs, pr)
	rs.prs[stored.Number] = &stored
	syncIssueFromPRLocked(rs, stored)
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return stored
}

func (f *FakeForge) normalizeStoredPRLocked(rs *repoStore, pr forge.PullRequest) forge.PullRequest {
	now := f.now()
	stored := clonePR(pr)
	if stored.Number <= 0 {
		stored.Number = rs.nextNum
	}
	if stored.Number >= rs.nextNum {
		rs.nextNum = stored.Number + 1
	}
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	applyPRDefaults(rs, &stored, f.defaultActor, now)
	return stored
}

func applyPRDefaults(rs *repoStore, pr *forge.PullRequest, actor forge.User, now time.Time) {
	if pr.NodeID == "" {
		pr.NodeID = fmt.Sprintf("PR_node_%d", pr.Number)
	}
	if pr.State == "" {
		pr.State = "open"
	}
	if isBlank(pr.Author.Login) {
		pr.Author = actor
	}
	if pr.HeadSHA == "" && pr.HeadRef != "" {
		pr.HeadSHA = fallbackPRHeadSHA(rs, pr.HeadRef, pr.Number)
	}
	if pr.MergeableState == "" {
		pr.MergeableState = "clean"
	}
	if pr.CreatedAt.IsZero() {
		pr.CreatedAt = now
	}
	if pr.UpdatedAt.IsZero() {
		pr.UpdatedAt = pr.CreatedAt
	}
}

func fallbackPRHeadSHA(rs *repoStore, headRef string, number int64) string {
	if sha, ok := rs.branches[headRef]; ok && sha != "" {
		return sha
	}
	return fmt.Sprintf("sha-pr-%d", number)
}

func syncIssueFromPRLocked(rs *repoStore, pr forge.PullRequest) {
	existing := rs.issues[pr.Number]
	labels := cloneStrings(pr.Labels)
	var assignees []forge.User
	if existing != nil {
		assignees = cloneUsers(existing.Assignees)
		if labels == nil && len(existing.Labels) > 0 {
			labels = cloneStrings(existing.Labels)
		}
	}
	rs.issues[pr.Number] = &forge.Issue{
		ID:            pr.ID,
		NodeID:        pr.NodeID,
		Number:        pr.Number,
		Title:         pr.Title,
		Body:          pr.Body,
		State:         pr.State,
		Author:        pr.Author,
		Labels:        labels,
		Assignees:     assignees,
		IsPullRequest: true,
		CreatedAt:     pr.CreatedAt,
		UpdatedAt:     pr.UpdatedAt,
		ClosedAt:      cloneTimePtr(pr.ClosedAt),
		HTMLURL:       pr.HTMLURL,
	}
}

// MergePullRequest transitions an existing PR to merged+closed and updates stream ETags.
func (f *FakeForge) MergePullRequest(repo forge.RepoID, number int64, mergeCommitSHA string) (forge.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return forge.PullRequest{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	pr, ok := rs.prs[number]
	if !ok {
		return forge.PullRequest{}, newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	now := f.now()
	pr.State = "closed"
	pr.Merged = true
	pr.MergeCommitSHA = mergeCommitSHA
	pr.MergedAt = &now
	closedAt := now
	pr.ClosedAt = &closedAt
	pr.UpdatedAt = now
	syncIssueFromPRLocked(rs, *pr)
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return clonePR(*pr), nil
}

// SeedPRDiff stores the unified diff string returned by GetPRDiff for a PR.
func (f *FakeForge) SeedPRDiff(repo forge.RepoID, number int64, diff string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	rs.prDiffs[number] = diff
}

// SetPRMergeable updates a PR's Mergeable and MergeableState and bumps open PR ETag.
func (f *FakeForge) SetPRMergeable(repo forge.RepoID, number int64, mergeable *bool, mergeableState string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	pr, ok := rs.prs[number]
	if !ok {
		return newNotFoundError(fmt.Sprintf("pull request %s#%d", repo.String(), number))
	}
	pr.Mergeable = cloneBoolPtr(mergeable)
	pr.MergeableState = mergeableState
	pr.UpdatedAt = f.now()
	syncIssueFromPRLocked(rs, *pr)
	rs.bumpStream(StreamOpenPullRequests)
	rs.bumpStream(StreamIssues)
	return nil
}

// SeedIssueComment adds or updates an issue conversation comment and bumps issue_comments ETag.
func (f *FakeForge) SeedIssueComment(repo forge.RepoID, number int64, cm forge.Comment) forge.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()
	stored := cm
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	stored.IssueNumber = number
	if isBlank(stored.Author.Login) {
		stored.Author = f.defaultActor
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.issueCmts[stored.ID] = &stored
	rs.bumpStream(StreamIssueComments)
	return stored
}

// SeedPRReviewComment adds or updates an inline PR review comment and bumps pulls_comments ETag.
func (f *FakeForge) SeedPRReviewComment(repo forge.RepoID, number int64, cm forge.Comment) forge.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()
	stored := cm
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	stored.PRNumber = number
	if isBlank(stored.Side) {
		stored.Side = "RIGHT"
	}
	if isBlank(stored.Author.Login) {
		stored.Author = f.defaultActor
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.prCmts[stored.ID] = &stored
	rs.bumpStream(StreamPRReviewComments)
	return stored
}

// SeedPRReview appends a pull request review record without inline validation.
func (f *FakeForge) SeedPRReview(repo forge.RepoID, number int64, rev forge.Review) forge.Review {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	stored := rev
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	stored.PRNumber = number
	if isBlank(stored.Author.Login) {
		stored.Author = f.defaultActor
	}
	if stored.SubmittedAt.IsZero() {
		stored.SubmittedAt = f.now()
	}
	rs.reviews[number] = append(rs.reviews[number], stored)
	if pr, ok := rs.prs[number]; ok {
		pr.UpdatedAt = stored.SubmittedAt
		syncIssueFromPRLocked(rs, *pr)
		rs.bumpStream(StreamOpenPullRequests)
		rs.bumpStream(StreamIssues)
	}
	return stored
}

// SeedTimelineEvent appends a timeline event to an issue or PR.
func (f *FakeForge) SeedTimelineEvent(repo forge.RepoID, number int64, ev forge.TimelineEvent) forge.TimelineEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	stored := ev
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	if isBlank(stored.Actor.Login) {
		stored.Actor = f.defaultActor
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = f.now()
	}
	rs.timelines[number] = append(rs.timelines[number], stored)
	return stored
}

// SeedBlockedBy configures native blocked_by edges for an issue (supports cross-repo blockers).
func (f *FakeForge) SeedBlockedBy(issue forge.BlockerRef, blockers ...forge.BlockerRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := forge.BlockerRef{
		Repo:        forge.RepoID{Owner: strings.TrimSpace(issue.Repo.Owner), Name: strings.TrimSpace(issue.Repo.Name)},
		IssueNumber: issue.IssueNumber,
	}
	copied := make([]forge.BlockerRef, len(blockers))
	copy(copied, blockers)
	f.blockers[key] = copied
}

// ClearBlockedBy removes all configured blocked_by edges for an issue.
func (f *FakeForge) ClearBlockedBy(issue forge.BlockerRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := forge.BlockerRef{
		Repo:        forge.RepoID{Owner: strings.TrimSpace(issue.Repo.Owner), Name: strings.TrimSpace(issue.Repo.Name)},
		IssueNumber: issue.IssueNumber,
	}
	delete(f.blockers, key)
}

// SeedCheckRun inserts or replaces a check run keyed by (head_sha, name).
func (f *FakeForge) SeedCheckRun(repo forge.RepoID, cr forge.CheckRun) forge.CheckRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	stored := cloneCheckRun(cr)
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	rs.checkRuns[checkRunKey(stored.HeadSHA, stored.Name)] = &stored
	return cloneCheckRun(stored)
}

// SeedCommitStatus inserts or replaces a commit status for (sha, context).
func (f *FakeForge) SeedCommitStatus(repo forge.RepoID, sha string, st forge.CommitStatus) forge.CommitStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()
	stored := st
	if stored.ID <= 0 {
		stored.ID = f.allocIDLocked()
	} else {
		f.observeIDLocked(stored.ID)
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.statuses[commitStatusKey(sha, stored.Context)] = &stored
	rs.statusHist[sha] = append(rs.statusHist[sha], stored)
	return stored
}

// SeedDependabotAlert inserts or updates a Dependabot alert and bumps dependabot_alerts ETag.
func (f *FakeForge) SeedDependabotAlert(repo forge.RepoID, alert forge.DependabotAlert) forge.DependabotAlert {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()
	stored := alert
	if stored.Number <= 0 {
		stored.Number = f.allocIDLocked()
	}
	if stored.State == "" {
		stored.State = "open"
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.dependabot[stored.Number] = &stored
	rs.bumpStream(StreamDependabotAlerts)
	return stored
}

// SeedCodeQualityAlert appends a code quality alert for repo (optionally scoped to ref).
func (f *FakeForge) SeedCodeQualityAlert(repo forge.RepoID, ref string, alert forge.CodeQualityAlert) forge.CodeQualityAlert {
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.ensureRepoLocked(repo)
	now := f.now()
	stored := alert
	if stored.Number <= 0 {
		stored.Number = f.allocIDLocked()
	}
	if stored.State == "" {
		stored.State = "open"
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = now
	}
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	rs.codeQuality = append(rs.codeQuality, codeQualityEntry{ref: strings.TrimSpace(ref), alert: stored})
	return stored
}

// InjectError queues one or more one-shot errors to be returned on subsequent calls to op.
func (f *FakeForge) InjectError(op Operation, errs ...error) {
	f.faults.inject(op, errs...)
}

// InjectTransientError queues a one-shot transient APIError (e.g. 502, 503, 429) for op.
func (f *FakeForge) InjectTransientError(op Operation, statusCode int, message string) {
	f.faults.inject(op, &APIError{
		StatusCode: statusCode,
		Code:       "transient_error",
		Message:    message,
		Cause:      ErrTransient,
	})
}

// InjectCreatePRRace queues a one-shot race simulation on the next CreatePullRequest call for repo:
// it atomically inserts winner into the PR store and returns a 422 ErrDuplicateOpenPR error.
func (f *FakeForge) InjectCreatePRRace(repo forge.RepoID, winner forge.PullRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := repoKey(repo)
	f.createPRRaces[key] = append(f.createPRRaces[key], clonePR(winner))
}

// InjectInlineReview422 registers an inline-line 422 error rule for SubmitPRReview.
// Empty path or non-positive line acts as a wildcard matching any path or line on that PR.
func (f *FakeForge) InjectInlineReview422(repo forge.RepoID, prNumber int64, path string, line int, oneShot bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rk := ""
	if repo.Owner != "" || repo.Name != "" {
		rk = repoKey(repo)
	}
	f.inline422Rules = append(f.inline422Rules, inline422Rule{
		repoKey:  rk,
		prNumber: prNumber,
		path:     cleanRepoPath(path),
		line:     line,
		oneShot:  oneShot,
	})
}

// SetValidPRDiffLines registers allowed diff line numbers per file path for SubmitPRReview.
// When non-empty (or strictDiffValidation is enabled), comments outside allowed lines fail with 422.
func (f *FakeForge) SetValidPRDiffLines(repo forge.RepoID, prNumber int64, linesByPath map[string][]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := prDiffKey{repoKey: repoKey(repo), prNumber: prNumber}
	if linesByPath == nil {
		delete(f.validDiffLines, k)
		return
	}
	copied := make(map[string]map[int]struct{}, len(linesByPath))
	for p, lines := range linesByPath {
		cp := cleanRepoPath(p)
		lineSet := make(map[int]struct{}, len(lines))
		for _, ln := range lines {
			lineSet[ln] = struct{}{}
		}
		copied[cp] = lineSet
	}
	f.validDiffLines[k] = copied
}

// SetFaultHook registers a dynamic fault hook for op (nil clears).
func (f *FakeForge) SetFaultHook(op Operation, fn FaultHookFunc) {
	f.faults.setHook(op, fn)
}

// SetGlobalFaultHook registers a dynamic fault hook invoked before every port operation (nil clears).
func (f *FakeForge) SetGlobalFaultHook(fn FaultHookFunc) {
	f.faults.setGlobalHook(fn)
}

// ClearFaults removes all queued errors, hooks, PR race injections, and inline 422 rules.
func (f *FakeForge) ClearFaults() {
	f.faults.clear()
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.createPRRaces)
	f.inline422Rules = nil
}

// CallCount returns how many times op has been invoked.
func (f *FakeForge) CallCount(op Operation) int {
	return f.faults.calls(op)
}

// ResetCallCounts zeroes all per-operation call counters.
func (f *FakeForge) ResetCallCounts() {
	f.faults.resetCalls()
}

// DeletedBranches returns a copy of branch names deleted via DeleteBranch on repo.
func (f *FakeForge) DeletedBranches(repo forge.RepoID) []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	return cloneStrings(rs.deletedBr)
}

// Branches returns a copy of active branch->SHA mappings for repo.
func (f *FakeForge) Branches(repo forge.RepoID) map[string]string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	out := make(map[string]string, len(rs.branches))
	maps.Copy(out, rs.branches)
	return out
}

// Issues returns all non-PR issues in repo sorted by issue number ascending.
func (f *FakeForge) Issues(repo forge.RepoID) []forge.Issue {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	var out []forge.Issue
	for _, iss := range rs.issues {
		if iss.IsPullRequest {
			continue
		}
		out = append(out, cloneIssue(*iss))
	}
	slices.SortFunc(out, func(a, b forge.Issue) int {
		return cmpInt64(a.Number, b.Number)
	})
	return out
}

// PullRequests returns all pull requests in repo sorted by PR number ascending.
func (f *FakeForge) PullRequests(repo forge.RepoID) []forge.PullRequest {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	out := make([]forge.PullRequest, 0, len(rs.prs))
	for _, pr := range rs.prs {
		out = append(out, clonePR(*pr))
	}
	slices.SortFunc(out, func(a, b forge.PullRequest) int {
		return cmpInt64(a.Number, b.Number)
	})
	return out
}

// PRReviewComments returns all inline review comments on PR number sorted by ID ascending.
func (f *FakeForge) PRReviewComments(repo forge.RepoID, number int64) []forge.Comment {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	var out []forge.Comment
	for _, cm := range rs.prCmts {
		if cm.PRNumber == number {
			out = append(out, *cm)
		}
	}
	slices.SortFunc(out, func(a, b forge.Comment) int {
		return cmpInt64(a.ID, b.ID)
	})
	return out
}

// CommitStatusHistory returns all historical commit statuses recorded for sha in insertion order.
func (f *FakeForge) CommitStatusHistory(repo forge.RepoID, sha string) []forge.CommitStatus {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return nil
	}
	hist := rs.statusHist[sha]
	out := make([]forge.CommitStatus, len(hist))
	copy(out, hist)
	return out
}

// StreamETag returns the current ETag value for (repo, stream).
func (f *FakeForge) StreamETag(repo forge.RepoID, stream StreamKind) string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs, ok := f.repos[repoKey(repo)]
	if !ok {
		return fmt.Sprintf(`"fake-%s-0"`, stream)
	}
	return rs.etag(stream)
}

func isBlank(s string) bool {
	return len(strings.TrimSpace(s)) == 0
}

func cleanRepoPath(path string) string {
	return strings.TrimPrefix(strings.TrimSpace(path), "/")
}

func checkRunKey(headSHA, name string) string {
	return headSHA + "\x00" + name
}

func commitStatusKey(sha, context string) string {
	return sha + "\x00" + context
}

func cmpInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	cp := make([]string, len(s))
	copy(cp, s)
	return cp
}

func cloneUsers(u []forge.User) []forge.User {
	if u == nil {
		return nil
	}
	cp := make([]forge.User, len(u))
	copy(cp, u)
	return cp
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

func cloneIssue(i forge.Issue) forge.Issue {
	i.Labels = cloneStrings(i.Labels)
	i.Assignees = cloneUsers(i.Assignees)
	i.ClosedAt = cloneTimePtr(i.ClosedAt)
	return i
}

func clonePR(p forge.PullRequest) forge.PullRequest {
	p.Labels = cloneStrings(p.Labels)
	p.Mergeable = cloneBoolPtr(p.Mergeable)
	p.ClosedAt = cloneTimePtr(p.ClosedAt)
	p.MergedAt = cloneTimePtr(p.MergedAt)
	return p
}

func cloneCheckRun(cr forge.CheckRun) forge.CheckRun {
	cr.StartedAt = cloneTimePtr(cr.StartedAt)
	cr.CompletedAt = cloneTimePtr(cr.CompletedAt)
	return cr
}
