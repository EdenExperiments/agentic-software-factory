package fake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
)

// ListIssuesConditional polls issues (including PR issue mirrors) with ETag/304 and HighWaterAt support.
func (f *FakeForge) ListIssuesConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Issue], error) {
	if err := f.faults.begin(ctx, OpListIssuesConditional, repo); err != nil {
		return forge.ConditionalResponse[forge.Issue]{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.ConditionalResponse[forge.Issue]{}, err
	}
	if rs == nil {
		return emptyConditionalResponse[forge.Issue](StreamIssues, req, f.defaultPollInterval), nil
	}

	items := make([]forge.Issue, 0, len(rs.issues))
	for _, iss := range rs.issues {
		items = append(items, cloneIssue(*iss))
	}
	return evalConditional(
		rs,
		StreamIssues,
		req,
		items,
		func(i forge.Issue) time.Time { return i.UpdatedAt },
		func(a, b forge.Issue) int { return cmpInt64(a.Number, b.Number) },
	), nil
}

// ListIssueCommentsConditional polls issue conversation comments with ETag/304 and HighWaterAt support.
func (f *FakeForge) ListIssueCommentsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.Comment], error) {
	if err := f.faults.begin(ctx, OpListIssueCommentsConditional, repo); err != nil {
		return forge.ConditionalResponse[forge.Comment]{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.ConditionalResponse[forge.Comment]{}, err
	}
	if rs == nil {
		return emptyConditionalResponse[forge.Comment](StreamIssueComments, req, f.defaultPollInterval), nil
	}

	items := make([]forge.Comment, 0, len(rs.issueCmts))
	for _, cm := range rs.issueCmts {
		items = append(items, *cm)
	}
	return evalConditional(
		rs,
		StreamIssueComments,
		req,
		items,
		func(c forge.Comment) time.Time { return c.UpdatedAt },
		func(a, b forge.Comment) int { return cmpInt64(a.ID, b.ID) },
	), nil
}

// GetIssue fetches an issue (or PR issue mirror) by number, or returns 404.
func (f *FakeForge) GetIssue(ctx context.Context, repo forge.RepoID, number int64) (forge.Issue, error) {
	if err := f.faults.begin(ctx, OpGetIssue, repo); err != nil {
		return forge.Issue{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.Issue{}, err
	}
	if rs == nil {
		return forge.Issue{}, newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	iss, ok := rs.issues[number]
	if !ok {
		return forge.Issue{}, newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	return cloneIssue(*iss), nil
}

// CreateIssue creates an open issue in repo and records initial label timeline events.
func (f *FakeForge) CreateIssue(ctx context.Context, repo forge.RepoID, title, body string, labels []string) (forge.Issue, error) {
	if err := f.faults.begin(ctx, OpCreateIssue, repo); err != nil {
		return forge.Issue{}, err
	}
	if isBlank(title) {
		return forge.Issue{}, newValidationError("issue title is required")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.Issue{}, err
	}
	now := f.now()
	num := rs.nextNum
	rs.nextNum++

	dedupedLabels := dedupeLabels(nil, labels)
	iss := forge.Issue{
		ID:        f.allocIDLocked(),
		NodeID:    fmt.Sprintf("I_node_%d", num),
		Number:    num,
		Title:     title,
		Body:      body,
		State:     "open",
		Author:    f.defaultActor,
		Labels:    dedupedLabels,
		CreatedAt: now,
		UpdatedAt: now,
		HTMLURL:   fmt.Sprintf("https://github.com/%s/issues/%d", repo.String(), num),
	}
	rs.issues[num] = &iss
	for _, lbl := range dedupedLabels {
		rs.timelines[num] = append(rs.timelines[num], forge.TimelineEvent{
			ID:        f.allocIDLocked(),
			Event:     "labeled",
			Actor:     f.defaultActor,
			Label:     lbl,
			CreatedAt: now,
		})
	}
	rs.bumpStream(StreamIssues)
	return cloneIssue(iss), nil
}

// CloseIssue closes an existing issue (and synced PR if applicable).
func (f *FakeForge) CloseIssue(ctx context.Context, repo forge.RepoID, number int64) error {
	if err := f.faults.begin(ctx, OpCloseIssue, repo); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	iss, ok := rs.issues[number]
	if !ok {
		return newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	now := f.now()
	iss.State = "closed"
	iss.ClosedAt = &now
	iss.UpdatedAt = now
	if pr, hasPR := rs.prs[number]; hasPR {
		pr.State = "closed"
		closedAt := now
		pr.ClosedAt = &closedAt
		pr.UpdatedAt = now
		rs.bumpStream(StreamOpenPullRequests)
	}
	rs.timelines[number] = append(rs.timelines[number], forge.TimelineEvent{
		ID:        f.allocIDLocked(),
		Event:     "closed",
		Actor:     f.defaultActor,
		CreatedAt: now,
	})
	rs.bumpStream(StreamIssues)
	return nil
}

// ListIssueComments lists conversation comments for issue or PR number sorted ascending by CreatedAt, ID.
func (f *FakeForge) ListIssueComments(ctx context.Context, repo forge.RepoID, number int64) ([]forge.Comment, error) {
	if err := f.faults.begin(ctx, OpListIssueComments, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil || !hasIssueOrPRLocked(rs, number) {
		return nil, newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	return listIssueCommentsLocked(rs, number), nil
}

// UpsertMarkerComment updates the first existing comment containing marker in-place, or creates one.
func (f *FakeForge) UpsertMarkerComment(
	ctx context.Context,
	repo forge.RepoID,
	number int64,
	marker string,
	body string,
) (forge.Comment, error) {
	if err := f.faults.begin(ctx, OpUpsertMarkerComment, repo); err != nil {
		return forge.Comment{}, err
	}
	if isBlank(marker) {
		return forge.Comment{}, newValidationError("marker is required")
	}
	if !strings.Contains(body, marker) {
		body = marker + "\n" + body
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return forge.Comment{}, err
	}
	if !hasIssueOrPRLocked(rs, number) {
		return forge.Comment{}, newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}

	now := f.now()
	if existing := findMarkerCommentLocked(rs, number, marker); existing != nil {
		existing.Body = body
		existing.UpdatedAt = now
		rs.bumpStream(StreamIssueComments)
		return *existing, nil
	}

	id := f.allocIDLocked()
	created := &forge.Comment{
		ID:          id,
		NodeID:      fmt.Sprintf("IC_node_%d", id),
		IssueNumber: number,
		Author:      f.defaultActor,
		Body:        body,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	rs.issueCmts[id] = created
	rs.bumpStream(StreamIssueComments)
	return *created, nil
}

// AddLabels adds labels to an issue or PR using the default actor and records timeline events.
func (f *FakeForge) AddLabels(ctx context.Context, repo forge.RepoID, number int64, labels []string) error {
	f.mu.RLock()
	actor := f.defaultActor
	f.mu.RUnlock()
	return f.AddLabelsAs(ctx, repo, number, actor, labels)
}

// AddLabelsAs adds labels to an issue or PR attributed to actor (useful for permission/timeline tests).
func (f *FakeForge) AddLabelsAs(
	ctx context.Context,
	repo forge.RepoID,
	number int64,
	actor forge.User,
	labels []string,
) error {
	if err := f.faults.begin(ctx, OpAddLabels, repo); err != nil {
		return err
	}
	if len(labels) == 0 {
		return nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	iss, ok := rs.issues[number]
	if !ok {
		return newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	if isBlank(actor.Login) {
		actor = f.defaultActor
	}
	now := f.now()
	added := addUniqueLabels(&iss.Labels, labels)
	if len(added) > 0 {
		iss.UpdatedAt = now
		if pr, hasPR := rs.prs[number]; hasPR {
			pr.Labels = cloneStrings(iss.Labels)
			pr.UpdatedAt = now
			rs.bumpStream(StreamOpenPullRequests)
		}
		rs.bumpStream(StreamIssues)
	}
	for _, lbl := range added {
		rs.timelines[number] = append(rs.timelines[number], forge.TimelineEvent{
			ID:        f.allocIDLocked(),
			Event:     "labeled",
			Actor:     actor,
			Label:     lbl,
			CreatedAt: now,
		})
	}
	return nil
}

// RemoveLabel removes label from an issue or PR idempotently (no error if label absent).
func (f *FakeForge) RemoveLabel(ctx context.Context, repo forge.RepoID, number int64, label string) error {
	if err := f.faults.begin(ctx, OpRemoveLabel, repo); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	rs, err := f.getRepoForWriteLocked(repo)
	if err != nil {
		return err
	}
	iss, ok := rs.issues[number]
	if !ok {
		return newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	removedName, removed := removeLabelFold(&iss.Labels, label)
	if !removed {
		return nil
	}
	now := f.now()
	iss.UpdatedAt = now
	if pr, hasPR := rs.prs[number]; hasPR {
		pr.Labels = cloneStrings(iss.Labels)
		pr.UpdatedAt = now
		rs.bumpStream(StreamOpenPullRequests)
	}
	rs.timelines[number] = append(rs.timelines[number], forge.TimelineEvent{
		ID:        f.allocIDLocked(),
		Event:     "unlabeled",
		Actor:     f.defaultActor,
		Label:     removedName,
		CreatedAt: now,
	})
	rs.bumpStream(StreamIssues)
	return nil
}

// ListIssueTimeline returns timeline events for an issue or PR.
func (f *FakeForge) ListIssueTimeline(ctx context.Context, repo forge.RepoID, number int64) ([]forge.TimelineEvent, error) {
	if err := f.faults.begin(ctx, OpListIssueTimeline, repo); err != nil {
		return nil, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return nil, err
	}
	if rs == nil || !hasIssueOrPRLocked(rs, number) {
		return nil, newNotFoundError(fmt.Sprintf("issue %s#%d", repo.String(), number))
	}
	events := rs.timelines[number]
	out := make([]forge.TimelineEvent, len(events))
	copy(out, events)
	return out, nil
}

// ListBlockedBy resolves native blocked_by relationships (including cross-repo blockers).
func (f *FakeForge) ListBlockedBy(
	ctx context.Context,
	repo forge.RepoID,
	issues []forge.BlockerRef,
) (map[forge.BlockerRef][]forge.BlockerRef, error) {
	if err := f.faults.begin(ctx, OpListBlockedBy, repo); err != nil {
		return nil, err
	}
	normalized, err := normalizeBlockerKeys(repo, issues)
	if err != nil {
		return nil, err
	}
	result := make(map[forge.BlockerRef][]forge.BlockerRef, len(normalized))
	if len(normalized) == 0 {
		return result, nil
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	for _, key := range normalized {
		rawBlockers := f.lookupBlockersLocked(key)
		resolved := make([]forge.BlockerRef, len(rawBlockers))
		for i, b := range rawBlockers {
			resolved[i] = f.refreshBlockerStateLocked(b)
		}
		result[key] = resolved
	}
	return result, nil
}

// ListDependabotAlertsConditional polls Dependabot alerts with ETag/304 and HighWaterAt support.
func (f *FakeForge) ListDependabotAlertsConditional(
	ctx context.Context,
	repo forge.RepoID,
	req forge.ConditionalRequest,
) (forge.ConditionalResponse[forge.DependabotAlert], error) {
	if err := f.faults.begin(ctx, OpListDependabotAlertsConditional, repo); err != nil {
		return forge.ConditionalResponse[forge.DependabotAlert]{}, err
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	rs, err := f.getRepoForReadLocked(repo)
	if err != nil {
		return forge.ConditionalResponse[forge.DependabotAlert]{}, err
	}
	if rs == nil {
		return emptyConditionalResponse[forge.DependabotAlert](StreamDependabotAlerts, req, f.defaultPollInterval), nil
	}

	items := make([]forge.DependabotAlert, 0, len(rs.dependabot))
	for _, alert := range rs.dependabot {
		items = append(items, *alert)
	}
	return evalConditional(
		rs,
		StreamDependabotAlerts,
		req,
		items,
		func(a forge.DependabotAlert) time.Time { return a.UpdatedAt },
		func(a, b forge.DependabotAlert) int { return cmpInt64(a.Number, b.Number) },
	), nil
}

// ListCodeQualityAlerts lists seeded code quality / code scanning alerts for repo and optional ref.
func (f *FakeForge) ListCodeQualityAlerts(ctx context.Context, repo forge.RepoID, ref string) ([]forge.CodeQualityAlert, error) {
	if err := f.faults.begin(ctx, OpListCodeQualityAlerts, repo); err != nil {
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

	wantRef := strings.TrimSpace(ref)
	var out []forge.CodeQualityAlert
	for _, entry := range rs.codeQuality {
		if wantRef == "" || entry.ref == "" || entry.ref == wantRef {
			out = append(out, entry.alert)
		}
	}
	slices.SortFunc(out, func(a, b forge.CodeQualityAlert) int {
		return cmpInt64(a.Number, b.Number)
	})
	return out, nil
}

func hasIssueOrPRLocked(rs *repoStore, number int64) bool {
	if _, ok := rs.issues[number]; ok {
		return true
	}
	_, ok := rs.prs[number]
	return ok
}

func listIssueCommentsLocked(rs *repoStore, number int64) []forge.Comment {
	var out []forge.Comment
	for _, cm := range rs.issueCmts {
		if cm.IssueNumber == number {
			out = append(out, *cm)
		}
	}
	slices.SortFunc(out, func(a, b forge.Comment) int {
		if a.CreatedAt.Before(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.After(b.CreatedAt) {
			return 1
		}
		return cmpInt64(a.ID, b.ID)
	})
	return out
}

func findMarkerCommentLocked(rs *repoStore, number int64, marker string) *forge.Comment {
	sorted := listIssueCommentsLocked(rs, number)
	for _, cm := range sorted {
		if strings.Contains(cm.Body, marker) {
			return rs.issueCmts[cm.ID]
		}
	}
	return nil
}

func dedupeLabels(existing []string, incoming []string) []string {
	out := cloneStrings(existing)
	_ = addUniqueLabels(&out, incoming)
	return out
}

func addUniqueLabels(dst *[]string, labels []string) []string {
	seen := make(map[string]struct{}, len(*dst))
	for _, lbl := range *dst {
		seen[strings.ToLower(strings.TrimSpace(lbl))] = struct{}{}
	}
	var added []string
	for _, raw := range labels {
		trimmed := strings.TrimSpace(raw)
		if isBlank(trimmed) {
			continue
		}
		norm := strings.ToLower(trimmed)
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		*dst = append(*dst, trimmed)
		added = append(added, trimmed)
	}
	return added
}

func removeLabelFold(labels *[]string, target string) (string, bool) {
	want := strings.ToLower(strings.TrimSpace(target))
	if isBlank(want) {
		return "", false
	}
	for i, lbl := range *labels {
		if strings.ToLower(strings.TrimSpace(lbl)) == want {
			*labels = slices.Delete(*labels, i, i+1)
			return lbl, true
		}
	}
	return "", false
}

func normalizeBlockerKeys(defaultRepo forge.RepoID, issues []forge.BlockerRef) ([]forge.BlockerRef, error) {
	if len(issues) == 0 {
		return nil, nil
	}
	seen := make(map[forge.BlockerRef]struct{}, len(issues))
	out := make([]forge.BlockerRef, 0, len(issues))
	for _, ref := range issues {
		repo := ref.Repo
		if isBlank(repo.Owner) {
			repo.Owner = defaultRepo.Owner
		}
		if isBlank(repo.Name) {
			repo.Name = defaultRepo.Name
		}
		if isBlank(repo.Owner) || isBlank(repo.Name) {
			return nil, fmt.Errorf("list blocked by: repository owner and name are required for issue #%d", ref.IssueNumber)
		}
		if ref.IssueNumber <= 0 {
			return nil, fmt.Errorf("list blocked by: issue number must be positive, got %d", ref.IssueNumber)
		}
		key := forge.BlockerRef{Repo: repo, IssueNumber: ref.IssueNumber}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

func (f *FakeForge) lookupBlockersLocked(key forge.BlockerRef) []forge.BlockerRef {
	if blockers, ok := f.blockers[key]; ok {
		return blockers
	}
	wantRepo := repoKey(key.Repo)
	for k, blockers := range f.blockers {
		if k.IssueNumber == key.IssueNumber && repoKey(k.Repo) == wantRepo {
			return blockers
		}
	}
	return nil
}

func (f *FakeForge) refreshBlockerStateLocked(b forge.BlockerRef) forge.BlockerRef {
	rs, ok := f.repos[repoKey(b.Repo)]
	if !ok {
		return b
	}
	iss, ok := rs.issues[b.IssueNumber]
	if !ok {
		return b
	}
	b.State = strings.ToLower(strings.TrimSpace(iss.State))
	if iss.Title != "" {
		b.Title = iss.Title
	}
	return b
}

func emptyConditionalResponse[T any](stream StreamKind, req forge.ConditionalRequest, pollInterval int) forge.ConditionalResponse[T] {
	etag := fmt.Sprintf(`"fake-%s-0"`, stream)
	if !isBlank(req.ETag) && req.ETag == etag {
		return forge.ConditionalResponse[T]{
			NotModified:  true,
			ETag:         etag,
			PollInterval: pollInterval,
		}
	}
	return forge.ConditionalResponse[T]{
		ETag:         etag,
		PollInterval: pollInterval,
	}
}

func evalConditional[T any](
	rs *repoStore,
	stream StreamKind,
	req forge.ConditionalRequest,
	items []T,
	updatedAtFn func(T) time.Time,
	tieBreakFn func(a, b T) int,
) forge.ConditionalResponse[T] {
	etag := rs.etag(stream)
	if !isBlank(req.ETag) && req.ETag == etag {
		return forge.ConditionalResponse[T]{
			NotModified:  true,
			ETag:         etag,
			PollInterval: rs.pollInterval,
		}
	}

	slices.SortFunc(items, func(a, b T) int {
		at, bt := updatedAtFn(a), updatedAtFn(b)
		if at.After(bt) {
			return -1
		}
		if bt.After(at) {
			return 1
		}
		return tieBreakFn(a, b)
	})

	filtered := filterByHighWater(items, req.HighWaterAt, updatedAtFn)
	maxTS := maxUpdatedAt(filtered, updatedAtFn)
	return forge.ConditionalResponse[T]{
		Items:        filtered,
		NotModified:  false,
		ETag:         etag,
		PollInterval: rs.pollInterval,
		MaxUpdatedAt: maxTS,
	}
}

func filterByHighWater[T any](items []T, highWaterAt *time.Time, updatedAtFn func(T) time.Time) []T {
	if highWaterAt == nil || len(items) == 0 {
		return items
	}
	cutoff := highWaterAt.Add(-highWaterTieMargin)
	out := make([]T, 0, len(items))
	for _, item := range items {
		ts := updatedAtFn(item)
		if !ts.Before(cutoff) {
			out = append(out, item)
		}
	}
	return out
}

func maxUpdatedAt[T any](items []T, updatedAtFn func(T) time.Time) *time.Time {
	var maxTS *time.Time
	for _, item := range items {
		ts := updatedAtFn(item)
		if maxTS == nil || ts.After(*maxTS) {
			t := ts
			maxTS = &t
		}
	}
	return maxTS
}
