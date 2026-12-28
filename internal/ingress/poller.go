package ingress

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	defaultActivePollInterval = 10 * time.Second
	defaultIdlePollInterval   = 45 * time.Second
	defaultProcessedTTL       = 24 * time.Hour
	defaultCompletedBackoff   = 60 * time.Second
)

// RepoPollIntervals defines per-repository active and idle polling intervals.
type RepoPollIntervals struct {
	Active time.Duration
	Idle   time.Duration
}

// PollerConfig configures the 3+1 static-URL conditional poller.
type PollerConfig struct {
	Repos              []forge.RepoID
	RepoIntervals      map[forge.RepoID]RepoPollIntervals
	Client             ForgePollerClient
	ETagCache          ETagCacheStore
	ProcessedEvents    ProcessedEventStore
	Sink               EventSink
	CommandSink        SlashCommandSink
	Permissions        PermissionChecker
	Wakeup             BlockedTaskWakeup
	Tracker            TrackerStateReader
	Clock              core.Clock
	ActivePollInterval time.Duration
	IdlePollInterval   time.Duration
	CompletedPRBackoff time.Duration
	ProcessedTTL       time.Duration
	JitterFn           func(base time.Duration) time.Duration
	OnPollError        func(repo forge.RepoID, err error)
}

// Poller runs the 3+1 static-URL conditional polling streams for enrolled repositories.
type Poller struct {
	repos              []forge.RepoID
	repoIntervals      map[string]RepoPollIntervals
	client             ForgePollerClient
	etagCache          ETagCacheStore
	processedEvents    ProcessedEventStore
	sink               EventSink
	commandSink        SlashCommandSink
	permissions        PermissionChecker
	wakeup             BlockedTaskWakeup
	tracker            TrackerStateReader
	clock              core.Clock
	activePollInterval time.Duration
	idlePollInterval   time.Duration
	completedPRBackoff time.Duration
	processedTTL       time.Duration
	jitterFn           func(base time.Duration) time.Duration
	onPollError        func(repo forge.RepoID, err error)

	mu            sync.Mutex
	lastActivePol map[string]time.Time
}

// NewPoller constructs a 3+1 conditional poller.
func NewPoller(cfg PollerConfig) (*Poller, error) {
	if cfg.Client == nil {
		return nil, errors.New("ingress poller: forge client is required")
	}
	if cfg.Sink == nil {
		return nil, errors.New("ingress poller: event sink is required")
	}
	repoIntervals := make(map[string]RepoPollIntervals, len(cfg.RepoIntervals))
	for repo, iv := range cfg.RepoIntervals {
		key := strings.ToLower(strings.TrimSpace(repo.String()))
		if key == "" || key == "/" {
			continue
		}
		repoIntervals[key] = iv
	}
	p := &Poller{
		repos:              append([]forge.RepoID(nil), cfg.Repos...),
		repoIntervals:      repoIntervals,
		client:             cfg.Client,
		etagCache:          cfg.ETagCache,
		processedEvents:    cfg.ProcessedEvents,
		sink:               cfg.Sink,
		commandSink:        cfg.CommandSink,
		permissions:        cfg.Permissions,
		wakeup:             cfg.Wakeup,
		tracker:            cfg.Tracker,
		clock:              cfg.Clock,
		activePollInterval: cfg.ActivePollInterval,
		idlePollInterval:   cfg.IdlePollInterval,
		completedPRBackoff: cfg.CompletedPRBackoff,
		processedTTL:       cfg.ProcessedTTL,
		jitterFn:           cfg.JitterFn,
		onPollError:        cfg.OnPollError,
		lastActivePol:      make(map[string]time.Time),
	}
	applyPollerDefaults(p)
	return p, nil
}

func applyPollerDefaults(p *Poller) {
	if p.etagCache == nil {
		p.etagCache = NewMemoryETagCacheStore()
	}
	if p.clock == nil {
		p.clock = wallClock{}
	}
	if p.processedEvents == nil {
		p.processedEvents = NewMemoryProcessedEventStore(p.clock.Now)
	}
	if p.activePollInterval <= 0 {
		p.activePollInterval = defaultActivePollInterval
	}
	if p.idlePollInterval <= 0 {
		p.idlePollInterval = defaultIdlePollInterval
	}
	if p.completedPRBackoff <= 0 {
		p.completedPRBackoff = defaultCompletedBackoff
	}
	if p.processedTTL <= 0 {
		p.processedTTL = defaultProcessedTTL
	}
	if p.jitterFn == nil {
		p.jitterFn = defaultJitter
	}
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

// Run starts a plain goroutine polling loop per configured repository until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) error {
	if len(p.repos) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}

	var wg sync.WaitGroup
	for _, repo := range p.repos {
		r := repo
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runRepoLoop(ctx, r)
		}()
	}
	wg.Wait()
	return ctx.Err()
}

func (p *Poller) runRepoLoop(ctx context.Context, repo forge.RepoID) {
	for {
		if ctx.Err() != nil {
			return
		}
		nextInterval, err := p.PollRepoOnce(ctx, repo)
		if err != nil && p.onPollError != nil {
			p.onPollError(repo, err)
		}
		if nextInterval <= 0 {
			nextInterval = p.idleIntervalFor(repo)
		}
		wait := p.jitterFn(nextInterval)
		if wait <= 0 {
			wait = nextInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// PollRepoOnce executes one full 3+1 polling cycle for repo and returns the recommended next interval.
func (p *Poller) PollRepoOnce(ctx context.Context, repo forge.RepoID) (time.Duration, error) {
	var maxHintSeconds int

	hint1, err := p.pollIssuesStream(ctx, repo)
	if err != nil {
		return p.errorInterval(repo, err), err
	}
	maxHintSeconds = maxInt(maxHintSeconds, hint1)

	hint2, err := p.pollOpenPullRequestsStream(ctx, repo)
	if err != nil {
		return p.errorInterval(repo, err), err
	}
	maxHintSeconds = maxInt(maxHintSeconds, hint2)

	hint3, err := p.pollIssueCommentsStream(ctx, repo)
	if err != nil {
		return p.errorInterval(repo, err), err
	}
	maxHintSeconds = maxInt(maxHintSeconds, hint3)

	hint4, err := p.pollPRReviewCommentsStream(ctx, repo)
	if err != nil {
		return p.errorInterval(repo, err), err
	}
	maxHintSeconds = maxInt(maxHintSeconds, hint4)

	activeCount, err := p.pollActivePRsStream(ctx, repo)
	if err != nil {
		return p.errorInterval(repo, err), err
	}

	return p.computeNextInterval(ctx, repo, activeCount, maxHintSeconds), nil
}

func (p *Poller) activeIntervalFor(repo forge.RepoID) time.Duration {
	if iv, ok := p.repoIntervals[strings.ToLower(strings.TrimSpace(repo.String()))]; ok && iv.Active > 0 {
		return iv.Active
	}
	return p.activePollInterval
}

func (p *Poller) idleIntervalFor(repo forge.RepoID) time.Duration {
	if iv, ok := p.repoIntervals[strings.ToLower(strings.TrimSpace(repo.String()))]; ok && iv.Idle > 0 {
		return iv.Idle
	}
	return p.idlePollInterval
}

func (p *Poller) errorInterval(repo forge.RepoID, err error) time.Duration {
	base := p.idleIntervalFor(repo)
	var raErr RetryAfterError
	if errors.As(err, &raErr) {
		if d := raErr.RetryAfter(); d > base {
			return d
		}
	}
	return base
}

func (p *Poller) computeNextInterval(ctx context.Context, repo forge.RepoID, activeCount int, hintSeconds int) time.Duration {
	interval := p.idleIntervalFor(repo)
	if activeCount > 0 || p.hasBlockedTasks(ctx, repo) {
		interval = p.activeIntervalFor(repo)
	}
	if hintSeconds > 0 {
		hint := time.Duration(hintSeconds) * time.Second
		if hint > interval {
			interval = hint
		}
	}
	return interval
}

func (p *Poller) pollIssuesStream(ctx context.Context, repo forge.RepoID) (int, error) {
	streamKey := repo.String() + ":issues"
	prev, req, err := p.loadStreamCursor(ctx, streamKey)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.ListIssuesConditional(ctx, repo, req)
	if err != nil {
		return 0, fmt.Errorf("stream 1 issues (%s): %w", repo.String(), err)
	}
	if resp.NotModified {
		return resp.PollInterval, nil
	}

	for i := range resp.Items {
		if err := p.processIssue(ctx, repo, resp.Items[i]); err != nil {
			return resp.PollInterval, err
		}
	}
	if err := p.persistStreamCursor(ctx, streamKey, prev, resp.ETag, resp.MaxUpdatedAt, resp.PollInterval); err != nil {
		return resp.PollInterval, err
	}
	return resp.PollInterval, nil
}

func (p *Poller) processIssue(ctx context.Context, repo forge.RepoID, issue forge.Issue) error {
	key := fmt.Sprintf("issue:%s#%d@%d:%s", repo.String(), issue.Number, issue.UpdatedAt.UTC().UnixNano(), strings.ToLower(issue.State))
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}

	if issue.IsPullRequest {
		if strings.EqualFold(issue.State, "closed") {
			return p.handleClosedPRFromIssues(ctx, repo, issue.Number, issue.UpdatedAt)
		}
		return nil
	}

	evType := classifyIssueEvent(issue)
	ev := DomainEvent{
		ID:          key,
		Type:        evType,
		Source:      SourcePoller,
		Repo:        repo,
		IssueNumber: issue.Number,
		Actor:       issue.Author,
		OccurredAt:  issue.UpdatedAt,
		Issue:       &issue,
	}
	if err := p.sink.Emit(ctx, ev); err != nil {
		return fmt.Errorf("emit issue event: %w", err)
	}
	if evType == EventIssueClosed {
		return p.wakeBlocked(ctx, repo, issue.Number, EventIssueClosed)
	}
	return nil
}

func classifyIssueEvent(issue forge.Issue) EventType {
	if strings.EqualFold(issue.State, "closed") {
		return EventIssueClosed
	}
	if issue.UpdatedAt.Equal(issue.CreatedAt) {
		return EventIssueOpened
	}
	return EventIssueEdited
}

func (p *Poller) handleClosedPRFromIssues(ctx context.Context, repo forge.RepoID, prNumber int64, updatedAt time.Time) error {
	tracked := p.isTrackedPR(ctx, repo, prNumber)
	blocked := p.hasBlockedTasks(ctx, repo)
	if !tracked && !blocked {
		return nil
	}

	pr, err := p.client.GetPullRequest(ctx, repo, prNumber)
	if err != nil {
		return fmt.Errorf("get closed pr #%d: %w", prNumber, err)
	}

	evType := EventPullRequestClosedUnmerged
	if pr.Merged {
		evType = EventPullRequestMerged
	}
	ev := DomainEvent{
		ID:          fmt.Sprintf("pr_closed:%s#%d@%d:%s", repo.String(), prNumber, updatedAt.UTC().UnixNano(), evType),
		Type:        evType,
		Source:      SourcePoller,
		Repo:        repo,
		PRNumber:    prNumber,
		Actor:       pr.Author,
		HeadSHA:     pr.HeadSHA,
		BaseRef:     pr.BaseRef,
		Draft:       pr.Draft,
		OccurredAt:  pr.UpdatedAt,
		PullRequest: &pr,
	}
	if err := p.sink.Emit(ctx, ev); err != nil {
		return fmt.Errorf("emit closed pr event: %w", err)
	}
	if evType == EventPullRequestMerged {
		return p.wakeBlocked(ctx, repo, prNumber, EventPullRequestMerged)
	}
	return nil
}

func (p *Poller) pollOpenPullRequestsStream(ctx context.Context, repo forge.RepoID) (int, error) {
	streamKey := repo.String() + ":pulls_open"
	prev, req, err := p.loadStreamCursor(ctx, streamKey)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.ListOpenPullRequestsConditional(ctx, repo, req)
	if err != nil {
		return 0, fmt.Errorf("stream 1 open pulls (%s): %w", repo.String(), err)
	}
	if resp.NotModified {
		return resp.PollInterval, nil
	}

	for i := range resp.Items {
		if err := p.processOpenPR(ctx, repo, resp.Items[i]); err != nil {
			return resp.PollInterval, err
		}
	}
	if err := p.persistStreamCursor(ctx, streamKey, prev, resp.ETag, resp.MaxUpdatedAt, resp.PollInterval); err != nil {
		return resp.PollInterval, err
	}
	return resp.PollInterval, nil
}

func (p *Poller) processOpenPR(ctx context.Context, repo forge.RepoID, pr forge.PullRequest) error {
	key := fmt.Sprintf("pr_open:%s#%d@%s:%d", repo.String(), pr.Number, pr.HeadSHA, pr.UpdatedAt.UTC().UnixNano())
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}

	evType := EventPullRequestSynchronize
	if pr.UpdatedAt.Equal(pr.CreatedAt) {
		evType = EventPullRequestOpened
	}
	ev := DomainEvent{
		ID:          key,
		Type:        evType,
		Source:      SourcePoller,
		Repo:        repo,
		PRNumber:    pr.Number,
		Actor:       pr.Author,
		HeadSHA:     pr.HeadSHA,
		BaseRef:     pr.BaseRef,
		Draft:       pr.Draft,
		OccurredAt:  pr.UpdatedAt,
		PullRequest: &pr,
	}
	if err := p.sink.Emit(ctx, ev); err != nil {
		return fmt.Errorf("emit open pr event: %w", err)
	}

	if !p.isTrackedPR(ctx, repo, pr.Number) {
		return p.fetchUntrackedPRReviews(ctx, repo, pr.Number)
	}
	return nil
}

func (p *Poller) fetchUntrackedPRReviews(ctx context.Context, repo forge.RepoID, prNumber int64) error {
	reviews, err := p.client.ListPRReviews(ctx, repo, prNumber)
	if err != nil {
		return fmt.Errorf("list untracked pr #%d reviews: %w", prNumber, err)
	}
	for i := range reviews {
		if err := p.emitReviewIfNew(ctx, repo, prNumber, reviews[i]); err != nil {
			return err
		}
	}
	return nil
}

func (p *Poller) pollIssueCommentsStream(ctx context.Context, repo forge.RepoID) (int, error) {
	streamKey := repo.String() + ":issue_comments"
	prev, req, err := p.loadStreamCursor(ctx, streamKey)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.ListIssueCommentsConditional(ctx, repo, req)
	if err != nil {
		return 0, fmt.Errorf("stream 2 issue comments (%s): %w", repo.String(), err)
	}
	if resp.NotModified {
		return resp.PollInterval, nil
	}

	for i := range resp.Items {
		if err := p.processComment(ctx, repo, resp.Items[i], false); err != nil {
			return resp.PollInterval, err
		}
	}
	if err := p.persistStreamCursor(ctx, streamKey, prev, resp.ETag, resp.MaxUpdatedAt, resp.PollInterval); err != nil {
		return resp.PollInterval, err
	}
	return resp.PollInterval, nil
}

func (p *Poller) pollPRReviewCommentsStream(ctx context.Context, repo forge.RepoID) (int, error) {
	streamKey := repo.String() + ":pulls_comments"
	prev, req, err := p.loadStreamCursor(ctx, streamKey)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.ListPRReviewCommentsConditional(ctx, repo, req)
	if err != nil {
		return 0, fmt.Errorf("stream 2 pr comments (%s): %w", repo.String(), err)
	}
	if resp.NotModified {
		return resp.PollInterval, nil
	}

	for i := range resp.Items {
		if err := p.processComment(ctx, repo, resp.Items[i], true); err != nil {
			return resp.PollInterval, err
		}
	}
	if err := p.persistStreamCursor(ctx, streamKey, prev, resp.ETag, resp.MaxUpdatedAt, resp.PollInterval); err != nil {
		return resp.PollInterval, err
	}
	return resp.PollInterval, nil
}

func (p *Poller) processComment(ctx context.Context, repo forge.RepoID, c forge.Comment, isPRReviewComment bool) error {
	key := fmt.Sprintf("comment:%s:%d@%d", repo.String(), c.ID, c.UpdatedAt.UTC().UnixNano())
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}

	evType := EventIssueCommentCreated
	if isPRReviewComment {
		evType = EventPullRequestReviewCommentAdded
	} else if c.UpdatedAt.After(c.CreatedAt) {
		evType = EventIssueCommentEdited
	}

	ev := DomainEvent{
		ID:          key,
		Type:        evType,
		Source:      SourcePoller,
		Repo:        repo,
		IssueNumber: c.IssueNumber,
		PRNumber:    c.PRNumber,
		Actor:       c.Author,
		CommentID:   c.ID,
		CommentBody: c.Body,
		OccurredAt:  c.UpdatedAt,
		Comment:     &c,
	}
	if err := attachAuthorizedCommand(ctx, p.permissions, &ev); err != nil {
		return fmt.Errorf("authorize slash command: %w", err)
	}
	if err := p.sink.Emit(ctx, ev); err != nil {
		return fmt.Errorf("emit comment event: %w", err)
	}
	if err := dispatchCommandSink(ctx, p.commandSink, ev.Command); err != nil {
		return fmt.Errorf("dispatch slash command: %w", err)
	}
	return nil
}

func (p *Poller) pollActivePRsStream(ctx context.Context, repo forge.RepoID) (int, error) {
	if p.tracker == nil {
		return 0, nil
	}
	activePRs, err := p.tracker.ListActivePRs(ctx, repo)
	if err != nil {
		return 0, fmt.Errorf("list active prs (%s): %w", repo.String(), err)
	}
	activeCount := 0
	for i := range activePRs {
		if !activePRs[i].Active {
			continue
		}
		activeCount++
		if p.shouldBackoffActivePR(activePRs[i]) {
			continue
		}
		if err := p.pollSingleActivePR(ctx, repo, activePRs[i]); err != nil {
			return activeCount, err
		}
		p.recordActivePRPoll(activePRs[i])
	}
	return activeCount, nil
}

func (p *Poller) shouldBackoffActivePR(pr TrackedPR) bool {
	if !pr.ChecksCompleted {
		return false
	}
	key := fmt.Sprintf("%s#%d", pr.Repo.String(), pr.Number)
	p.mu.Lock()
	last, ok := p.lastActivePol[key]
	p.mu.Unlock()
	if !ok {
		return false
	}
	return p.clock.Now().UTC().Sub(last) < p.completedPRBackoff
}

func (p *Poller) recordActivePRPoll(pr TrackedPR) {
	key := fmt.Sprintf("%s#%d", pr.Repo.String(), pr.Number)
	p.mu.Lock()
	p.lastActivePol[key] = p.clock.Now().UTC()
	p.mu.Unlock()
}

func (p *Poller) pollSingleActivePR(ctx context.Context, repo forge.RepoID, tracked TrackedPR) error {
	pr, err := p.client.GetPullRequest(ctx, repo, tracked.Number)
	if err != nil {
		return fmt.Errorf("stream 3 get pr #%d: %w", tracked.Number, err)
	}
	if err := p.emitMergeableIfKnown(ctx, repo, tracked, pr); err != nil {
		return err
	}

	headSHA := pr.HeadSHA
	if isBlank(headSHA) {
		headSHA = tracked.HeadSHA
	}
	if err := p.pollActivePRChecksAndStatuses(ctx, repo, pr.Number, headSHA); err != nil {
		return err
	}
	return p.fetchUntrackedPRReviews(ctx, repo, pr.Number)
}

func (p *Poller) emitMergeableIfKnown(ctx context.Context, repo forge.RepoID, tracked TrackedPR, pr forge.PullRequest) error {
	state := strings.TrimSpace(strings.ToLower(pr.MergeableState))
	if state == "" || state == "unknown" || state == strings.ToLower(tracked.MergeableState) {
		return nil
	}
	key := fmt.Sprintf("mergeable:%s#%d@%s:%s", repo.String(), pr.Number, pr.HeadSHA, state)
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}
	return p.sink.Emit(ctx, DomainEvent{
		ID:             key,
		Type:           EventMergeableStateUpdated,
		Source:         SourcePoller,
		Repo:           repo,
		PRNumber:       pr.Number,
		HeadSHA:        pr.HeadSHA,
		BaseRef:        pr.BaseRef,
		Draft:          pr.Draft,
		MergeableState: state,
		OccurredAt:     pr.UpdatedAt,
		PullRequest:    &pr,
	})
}

func (p *Poller) pollActivePRChecksAndStatuses(ctx context.Context, repo forge.RepoID, prNumber int64, headSHA string) error {
	if isBlank(headSHA) {
		return nil
	}
	checks, err := p.client.ListCheckRuns(ctx, repo, headSHA)
	if err != nil {
		return fmt.Errorf("stream 3 check-runs #%d: %w", prNumber, err)
	}
	for i := range checks {
		if err := p.emitCheckRunIfCompleted(ctx, repo, prNumber, checks[i]); err != nil {
			return err
		}
	}

	statuses, err := p.client.ListCommitStatuses(ctx, repo, headSHA)
	if err != nil {
		return fmt.Errorf("stream 3 statuses #%d: %w", prNumber, err)
	}
	for i := range statuses {
		if err := p.emitCommitStatusIfNew(ctx, repo, prNumber, headSHA, statuses[i]); err != nil {
			return err
		}
	}
	return nil
}

func (p *Poller) emitCheckRunIfCompleted(ctx context.Context, repo forge.RepoID, prNumber int64, cr forge.CheckRun) error {
	if !strings.EqualFold(cr.Status, "completed") {
		return nil
	}
	key := fmt.Sprintf("check_run:%s#%d@%s:%d:%s", repo.String(), prNumber, cr.HeadSHA, cr.ID, cr.Conclusion)
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}
	occurred := p.clock.Now().UTC()
	if cr.CompletedAt != nil {
		occurred = *cr.CompletedAt
	}
	return p.sink.Emit(ctx, DomainEvent{
		ID:              key,
		Type:            EventCheckRunCompleted,
		Source:          SourcePoller,
		Repo:            repo,
		PRNumber:        prNumber,
		HeadSHA:         cr.HeadSHA,
		CheckName:       cr.Name,
		CheckConclusion: cr.Conclusion,
		OccurredAt:      occurred,
		CheckRun:        &cr,
	})
}

func (p *Poller) emitCommitStatusIfNew(ctx context.Context, repo forge.RepoID, prNumber int64, headSHA string, st forge.CommitStatus) error {
	key := fmt.Sprintf("status:%s#%d@%s:%s:%s:%d", repo.String(), prNumber, headSHA, st.Context, st.State, st.UpdatedAt.UTC().UnixNano())
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}
	return p.sink.Emit(ctx, DomainEvent{
		ID:                key,
		Type:              EventCommitStatusUpdated,
		Source:            SourcePoller,
		Repo:              repo,
		PRNumber:          prNumber,
		HeadSHA:           headSHA,
		CommitStatusState: st.State,
		OccurredAt:        st.UpdatedAt,
		CommitStatus:      &st,
	})
}

func (p *Poller) emitReviewIfNew(ctx context.Context, repo forge.RepoID, prNumber int64, rev forge.Review) error {
	key := fmt.Sprintf("review:%s#%d:%d:%d", repo.String(), prNumber, rev.ID, rev.SubmittedAt.UTC().UnixNano())
	dup, err := p.markProcessed(ctx, key)
	if err != nil || dup {
		return err
	}
	return p.sink.Emit(ctx, DomainEvent{
		ID:          key,
		Type:        EventPullRequestReviewSubmitted,
		Source:      SourcePoller,
		Repo:        repo,
		PRNumber:    prNumber,
		Actor:       rev.Author,
		HeadSHA:     rev.CommitID,
		ReviewState: rev.State,
		CommentBody: rev.Body,
		OccurredAt:  rev.SubmittedAt,
		Review:      &rev,
	})
}

func (p *Poller) loadStreamCursor(ctx context.Context, streamKey string) (ETagCacheEntry, forge.ConditionalRequest, error) {
	prev, ok, err := p.etagCache.Get(ctx, streamKey)
	if err != nil {
		return ETagCacheEntry{}, forge.ConditionalRequest{}, fmt.Errorf("load etag cursor %s: %w", streamKey, err)
	}
	if !ok {
		return ETagCacheEntry{StreamKey: streamKey}, forge.ConditionalRequest{}, nil
	}
	return prev, forge.ConditionalRequest{
		ETag:        prev.ETag,
		HighWaterAt: prev.HighWaterAt,
	}, nil
}

func (p *Poller) persistStreamCursor(
	ctx context.Context,
	streamKey string,
	prev ETagCacheEntry,
	newETag string,
	maxUpdatedAt *time.Time,
	pollIntervalS int,
) error {
	hw := prev.HighWaterAt
	if maxUpdatedAt != nil && (hw == nil || maxUpdatedAt.After(*hw)) {
		t := *maxUpdatedAt
		hw = &t
	}
	etag := newETag
	if isBlank(etag) {
		etag = prev.ETag
	}
	return p.etagCache.Put(ctx, ETagCacheEntry{
		StreamKey:           streamKey,
		ETag:                etag,
		HighWaterAt:         hw,
		PollIntervalSeconds: pollIntervalS,
		UpdatedAt:           p.clock.Now().UTC(),
	})
}

func (p *Poller) markProcessed(ctx context.Context, key string) (bool, error) {
	if p.processedEvents == nil {
		return false, nil
	}
	return p.processedEvents.MarkProcessed(ctx, key, SourcePoller, p.clock.Now().UTC().Add(p.processedTTL))
}

func (p *Poller) isTrackedPR(ctx context.Context, repo forge.RepoID, number int64) bool {
	if p.tracker == nil {
		return true
	}
	tracked, err := p.tracker.IsTrackedPR(ctx, repo, number)
	return err == nil && tracked
}

func (p *Poller) hasBlockedTasks(ctx context.Context, repo forge.RepoID) bool {
	if p.tracker == nil {
		return false
	}
	has, err := p.tracker.HasBlockedTasks(ctx, repo)
	return err == nil && has
}

func (p *Poller) wakeBlocked(ctx context.Context, repo forge.RepoID, number int64, reason EventType) error {
	if p.wakeup == nil {
		return nil
	}
	if err := p.wakeup.WakeBlockedBy(ctx, repo, number, reason); err != nil {
		return fmt.Errorf("wake blocked tasks for %s#%d: %w", repo.String(), number, err)
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func defaultJitter(base time.Duration) time.Duration {
	if base <= 0 {
		return base
	}
	spread := base / 5 // +/-10%
	if spread <= 0 {
		return base
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(spread)))
	if err != nil {
		return base
	}
	offset := time.Duration(n.Int64()) - (spread / 2)
	return base + offset
}
