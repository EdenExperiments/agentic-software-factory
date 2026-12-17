package fake_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newMutableClock(t time.Time) *mutableClock {
	return &mutableClock{now: t}
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func mustNoErr(t *testing.T, msg string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", msg, err)
	}
}

func TestFakeForge_OptionsAndRequireRepository(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := newMutableClock(base)
	actor := forge.User{ID: 77, Login: "custom-bot", Type: "Bot"}
	repo := forge.RepoID{Owner: "org", Name: "app"}

	ff := fake.New(
		fake.WithClock(clk),
		fake.WithActor(actor),
		fake.WithDuplicatePRPolicy(fake.DuplicatePRReject422),
		fake.WithAutoResolveCoAuthor(false),
		fake.WithRequireRepository(true),
		fake.WithPollInterval(30),
		fake.WithStrictDiffValidation(true),
	)

	var _ forge.GitForgePort = ff
	var _ forge.WorkTrackerPort = ff
	var _ forge.AlertSourcePort = ff
	var _ forge.CodeQualityPort = ff

	if _, err := ff.CreateIssue(ctx, repo, "No repo yet", "body", nil); !errors.Is(err, fake.ErrNotFound) || !fake.IsStatus(err, 404) {
		t.Fatalf("expected 404 ErrNotFound when requireRepo=true, got %v", err)
	}

	ff.SeedRepository(forge.Repository{
		FullName:   "org/app",
		Visibility: forge.VisibilityInternal,
	})
	iss, err := ff.CreateIssue(ctx, repo, "Seeded", "body", nil)
	mustNoErr(t, "CreateIssue after SeedRepository", err)
	if iss.Author.Login != actor.Login || !iss.CreatedAt.Equal(base) {
		t.Fatalf("unexpected issue actor/time: %+v", iss)
	}

	clk2 := core.FixedClock{Time: base.Add(time.Hour)}
	ff.SetClock(clk2)
	ff.SetActor(forge.User{ID: 88, Login: "reviewer-bot", Type: "Bot"})
	iss2, err := ff.CreateIssue(ctx, repo, "Second", "body", nil)
	mustNoErr(t, "CreateIssue 2", err)
	if iss2.Author.Login != "reviewer-bot" || !iss2.CreatedAt.Equal(clk2.Now()) {
		t.Fatalf("expected updated actor/clock, got %+v", iss2)
	}
}

func TestFakeForge_RepositoryVisibility(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()

	missing := forge.RepoID{Owner: "org", Name: "missing"}
	if _, err := ff.GetRepository(ctx, missing); !fake.IsStatus(err, 404) {
		t.Fatalf("expected 404 for missing repository, got %v", err)
	}

	cases := []struct {
		repo forge.Repository
		want forge.Visibility
		priv bool
	}{
		{forge.Repository{ID: forge.RepoID{Owner: "org", Name: "priv"}, Private: true}, forge.VisibilityPrivate, true},
		{forge.Repository{ID: forge.RepoID{Owner: "org", Name: "intl"}, Visibility: forge.VisibilityInternal}, forge.VisibilityInternal, false},
		{forge.Repository{ID: forge.RepoID{Owner: "org", Name: "pub"}, Visibility: forge.VisibilityPublic}, forge.VisibilityPublic, false},
	}
	for _, tc := range cases {
		ff.SeedRepository(tc.repo)
		got, err := ff.GetRepository(ctx, tc.repo.ID)
		mustNoErr(t, "GetRepository", err)
		if got.Visibility != tc.want || got.Private != tc.priv || got.DefaultBranch != "main" {
			t.Fatalf("unexpected repo metadata: got=%+v want vis=%q priv=%v", got, tc.want, tc.priv)
		}
	}
}

func TestFakeForge_UserPermissions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "priv"}

	cases := []struct {
		user      string
		level     forge.PermissionLevel
		wantWrite bool
	}{
		{"admin-user", forge.PermissionAdmin, true},
		{"maint-user", forge.PermissionMaintain, true},
		{"write-user", forge.PermissionWrite, true},
		{"triage-user", forge.PermissionTriage, false},
		{"read-user", forge.PermissionRead, false},
		{"none-user", forge.PermissionNone, false},
	}
	for _, tc := range cases {
		ff.SetUserPermission(repo, tc.user, tc.level)
		got, err := ff.GetUserPermission(ctx, repo, tc.user)
		mustNoErr(t, "GetUserPermission", err)
		if got != tc.level || got.HasWriteAccess() != tc.wantWrite {
			t.Fatalf("user %q: got=(%q,%v) want=(%q,%v)", tc.user, got, got.HasWriteAccess(), tc.level, tc.wantWrite)
		}
	}

	assertPermission(t, ff, repo, "ADMIN-USER", forge.PermissionAdmin)
	assertPermission(t, ff, repo, "   ", forge.PermissionNone)
	assertPermission(t, ff, repo, "outsider", forge.PermissionNone)
}

func assertPermission(t *testing.T, ff *fake.FakeForge, repo forge.RepoID, user string, want forge.PermissionLevel) {
	t.Helper()
	got, err := ff.GetUserPermission(context.Background(), repo, user)
	mustNoErr(t, "GetUserPermission("+user+")", err)
	if got != want {
		t.Fatalf("user %q: got %q, want %q", user, got, want)
	}
}

func TestFakeForge_FileContents(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "priv"}

	ff.SeedFile(repo, "", "/factory.yml", []byte("version: 1\n"))
	ff.SeedFile(repo, "feat/x", "pkg/a.go", []byte("package a\n"))

	content, err := ff.GetFileContent(ctx, repo, "factory.yml", "")
	mustNoErr(t, "GetFileContent default ref", err)
	if string(content) != "version: 1\n" {
		t.Fatalf("GetFileContent default ref: got=%q", string(content))
	}

	content[0] = 'X' // Mutating returned slice must not affect store.
	content2, err := ff.GetFileContent(ctx, repo, "factory.yml", "main")
	mustNoErr(t, "GetFileContent main ref", err)
	if string(content2) != "version: 1\n" {
		t.Fatalf("expected immutable stored file bytes, got=%q", string(content2))
	}

	gotBranch, err := ff.GetFileContent(ctx, repo, "/pkg/a.go", "feat/x")
	mustNoErr(t, "GetFileContent branch ref", err)
	if string(gotBranch) != "package a\n" {
		t.Fatalf("GetFileContent branch ref: got=%q", string(gotBranch))
	}

	ff.DeleteFile(repo, "main", "factory.yml")
	if _, err := ff.GetFileContent(ctx, repo, "factory.yml", "main"); !fake.IsStatus(err, 404) {
		t.Fatalf("expected 404 after DeleteFile, got %v", err)
	}
}

func TestFakeForge_IssuesAndLabels(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}

	iss, err := ff.CreateIssue(ctx, repo, "Fix bug", "Details", []string{"bug", "BUG", "change:fix"})
	mustNoErr(t, "CreateIssue", err)
	if iss.Number != 1 || len(iss.Labels) != 2 {
		t.Fatalf("unexpected created issue: %+v", iss)
	}

	triager := forge.User{ID: 5, Login: "triager", Type: "User"}
	mustNoErr(t, "AddLabelsAs", ff.AddLabelsAs(ctx, repo, iss.Number, triager, []string{"factory:ready", "bug"}))
	mustNoErr(t, "AddLabels", ff.AddLabels(ctx, repo, iss.Number, []string{"priority:p1"}))
	mustNoErr(t, "RemoveLabel", ff.RemoveLabel(ctx, repo, iss.Number, "BUG"))
	mustNoErr(t, "RemoveLabel missing", ff.RemoveLabel(ctx, repo, iss.Number, "nonexistent"))

	gotIss, err := ff.GetIssue(ctx, repo, iss.Number)
	mustNoErr(t, "GetIssue", err)
	if len(gotIss.Labels) != 3 {
		t.Fatalf("expected 3 labels after add/remove, got %v", gotIss.Labels)
	}

	ff.SeedTimelineEvent(repo, iss.Number, forge.TimelineEvent{Event: "commented", Actor: triager})
	timeline, err := ff.ListIssueTimeline(ctx, repo, iss.Number)
	mustNoErr(t, "ListIssueTimeline", err)
	if len(timeline) < 5 {
		t.Fatalf("expected >= 5 timeline events recorded, got %+v", timeline)
	}
	if issues := ff.Issues(repo); len(issues) != 1 {
		t.Fatalf("expected 1 non-PR issue in repo, got %d", len(issues))
	}
}

func TestFakeForge_UpsertMarkerComment(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}

	iss, err := ff.CreateIssue(ctx, repo, "Status tracker", "Details", nil)
	mustNoErr(t, "CreateIssue", err)

	t1 := clk.Advance(time.Minute)
	c1, err := ff.UpsertMarkerComment(ctx, repo, iss.Number, "<!-- factory-status:v1 -->", "Initial status")
	mustNoErr(t, "UpsertMarkerComment 1", err)
	if c1.Body != "<!-- factory-status:v1 -->\nInitial status" || !c1.CreatedAt.Equal(t1) {
		t.Fatalf("unexpected first marker comment: %+v", c1)
	}

	t2 := clk.Advance(time.Minute)
	c1Updated, err := ff.UpsertMarkerComment(ctx, repo, iss.Number, "<!-- factory-status:v1 -->", "Header\n<!-- factory-status:v1 -->\nUpdated")
	mustNoErr(t, "UpsertMarkerComment 2", err)
	if c1Updated.ID != c1.ID || !c1Updated.CreatedAt.Equal(t1) || !c1Updated.UpdatedAt.Equal(t2) {
		t.Fatalf("expected in-place update preserving ID/CreatedAt, got old=%+v new=%+v", c1, c1Updated)
	}

	c2, err := ff.UpsertMarkerComment(ctx, repo, iss.Number, "<!-- factory-review:v1 -->", "Review body")
	mustNoErr(t, "UpsertMarkerComment distinct", err)
	if c2.ID == c1.ID {
		t.Fatalf("expected separate comment ID for distinct marker")
	}
	if _, err := ff.UpsertMarkerComment(ctx, repo, iss.Number, "   ", "body"); !fake.IsStatus(err, 422) {
		t.Fatalf("expected 422 on blank marker, got %v", err)
	}

	comments, err := ff.ListIssueComments(ctx, repo, iss.Number)
	mustNoErr(t, "ListIssueComments", err)
	if len(comments) != 2 || comments[0].ID != c1.ID || comments[1].ID != c2.ID {
		t.Fatalf("unexpected issue comments: %+v", comments)
	}
}

func TestFakeForge_BlockedByGraph(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "app"}
	otherRepo := forge.RepoID{Owner: "org", Name: "shared"}

	iss, err := ff.CreateIssue(ctx, repo, "Child task", "Details", nil)
	mustNoErr(t, "CreateIssue", err)
	depLocal := ff.SeedIssue(repo, forge.Issue{Number: 10, Title: "Parent task", State: "open"})
	depCross := ff.SeedIssue(otherRepo, forge.Issue{Number: 5, Title: "Shared dep", State: "open"})

	ff.SeedBlockedBy(
		forge.BlockerRef{Repo: repo, IssueNumber: iss.Number},
		forge.BlockerRef{Repo: repo, IssueNumber: depLocal.Number},
		forge.BlockerRef{Repo: otherRepo, IssueNumber: depCross.Number},
	)
	mustNoErr(t, "CloseIssue cross repo", ff.CloseIssue(ctx, otherRepo, depCross.Number))

	blockMap, err := ff.ListBlockedBy(ctx, repo, []forge.BlockerRef{{IssueNumber: iss.Number}, {Repo: repo, IssueNumber: iss.Number}})
	mustNoErr(t, "ListBlockedBy", err)
	gotBlockers := blockMap[forge.BlockerRef{Repo: repo, IssueNumber: iss.Number}]
	if len(gotBlockers) != 2 || gotBlockers[0].State != "open" || gotBlockers[1].State != "closed" {
		t.Fatalf("expected live blocker states [open, closed], got %+v", gotBlockers)
	}

	ff.ClearBlockedBy(forge.BlockerRef{Repo: repo, IssueNumber: iss.Number})
	clearedMap, err := ff.ListBlockedBy(ctx, repo, []forge.BlockerRef{{IssueNumber: iss.Number}})
	mustNoErr(t, "ListBlockedBy after clear", err)
	if len(clearedMap[forge.BlockerRef{Repo: repo, IssueNumber: iss.Number}]) != 0 {
		t.Fatalf("expected cleared blockers, got %+v", clearedMap)
	}
	if _, err := ff.ListBlockedBy(ctx, repo, []forge.BlockerRef{{IssueNumber: 0}}); err == nil {
		t.Fatal("expected error for non-positive blocker issue number")
	}
}

func TestFakeForge_PullRequestCreateAndDuplicate422(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}

	ff.SeedBranch(repo, "feat/x", "abc111")
	if got := ff.Branches(repo)["feat/x"]; got != "abc111" {
		t.Fatalf("expected seeded branch SHA abc111, got %q", got)
	}

	pr1, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{
		Title: "Draft PR", Body: "Initial body", Head: "feat/x", Base: "main", Draft: true,
	})
	mustNoErr(t, "CreatePullRequest 1", err)
	if pr1.HeadSHA != "abc111" || !pr1.Draft || pr1.State != "open" {
		t.Fatalf("unexpected created PR: %+v", pr1)
	}

	assertFindOpenPRByHead(ctx, t, ff, repo, pr1.Number)
	assertDuplicatePRPolicies(ctx, t, ff, repo, pr1.Number)
}

func assertFindOpenPRByHead(ctx context.Context, t *testing.T, ff *fake.FakeForge, repo forge.RepoID, wantPR int64) {
	t.Helper()
	found, err := ff.FindOpenPullRequestByHead(ctx, repo, "org:feat/x")
	mustNoErr(t, "FindOpenPullRequestByHead org:feat/x", err)
	if found == nil || found.Number != wantPR {
		t.Fatalf("expected PR #%d for org:feat/x, got %+v", wantPR, found)
	}
	foundOther, err := ff.FindOpenPullRequestByHead(ctx, repo, "fork:feat/x")
	mustNoErr(t, "FindOpenPullRequestByHead fork:feat/x", err)
	if foundOther != nil {
		t.Fatalf("expected nil for fork:feat/x, got %+v", foundOther)
	}
}

func assertDuplicatePRPolicies(ctx context.Context, t *testing.T, ff *fake.FakeForge, repo forge.RepoID, wantPR int64) {
	t.Helper()
	_, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "Duplicate", Head: "org:feat/x", Base: "main"})
	if !fake.IsStatus(err, 422) || !errors.Is(err, fake.ErrDuplicateOpenPR) || !errors.Is(err, fake.ErrUnprocessableEntity) {
		t.Fatalf("expected 422 ErrDuplicateOpenPR, got %v", err)
	}

	ff.SetDuplicatePRPolicy(fake.DuplicatePRReturnExisting)
	prDup, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "Idempotent retry", Head: "feat/x", Base: "main"})
	mustNoErr(t, "CreatePullRequest DuplicatePRReturnExisting", err)
	if prDup.Number != wantPR {
		t.Fatalf("expected existing PR #%d, got #%d", wantPR, prDup.Number)
	}

	ff.SetDuplicatePRPolicy(fake.DuplicatePRAllow)
	pr2, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "Second target branch", Head: "feat/x", Base: "release"})
	mustNoErr(t, "CreatePullRequest DuplicatePRAllow", err)
	if pr2.Number == wantPR {
		t.Fatalf("expected new PR under DuplicatePRAllow, got #%d", pr2.Number)
	}
}

func TestFakeForge_PullRequestLifecycleAndBranchDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 12, 30, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}

	ff.SeedBranch(repo, "feat/x", "abc111")
	pr1, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "Draft", Head: "feat/x", Base: "main", Draft: true})
	mustNoErr(t, "CreatePullRequest 1", err)

	newTitle := "Ready PR"
	newBody := "Updated body"
	updated, err := ff.UpdatePullRequest(ctx, repo, pr1.Number, &newTitle, &newBody, nil)
	mustNoErr(t, "UpdatePullRequest", err)
	if updated.Title != newTitle || updated.Body != newBody {
		t.Fatalf("UpdatePullRequest mismatch: %+v", updated)
	}
	mustNoErr(t, "MarkPRReadyForReview", ff.MarkPRReadyForReview(ctx, repo, pr1.Number, pr1.NodeID))

	got, err := ff.GetPullRequest(ctx, repo, pr1.Number)
	mustNoErr(t, "GetPullRequest", err)
	if got.Draft {
		t.Fatalf("expected Draft=false after MarkPRReadyForReview, got %+v", got)
	}

	mergeable := false
	mustNoErr(t, "SetPRMergeable", ff.SetPRMergeable(repo, pr1.Number, &mergeable, "dirty"))
	_, err = ff.MergePullRequest(repo, pr1.Number, "merge-sha-1")
	mustNoErr(t, "MergePullRequest", err)

	pr2, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "Follow-up PR", Head: "feat/x", Base: "main"})
	mustNoErr(t, "CreatePullRequest after merge", err)
	mustNoErr(t, "ClosePullRequest", ff.ClosePullRequest(ctx, repo, pr2.Number))

	mustNoErr(t, "DeleteBranch", ff.DeleteBranch(ctx, repo, "feat/x"))
	mustNoErr(t, "DeleteBranch idempotent", ff.DeleteBranch(ctx, repo, "already-deleted"))
	if deleted := ff.DeletedBranches(repo); len(deleted) != 2 {
		t.Fatalf("expected 2 deleted branches recorded, got %v", deleted)
	}
	if prs := ff.PullRequests(repo); len(prs) != 2 {
		t.Fatalf("expected 2 PRs in repo, got %d", len(prs))
	}
}

func TestFakeForge_PRReviewsAndInline422(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}

	ff.SeedBranch(repo, "feat/review", "sha-rev-1")
	pr := ff.SeedPullRequest(repo, forge.PullRequest{Number: 42, Title: "Review target", HeadRef: "feat/review", BaseRef: "main"})
	ff.SeedPRDiff(repo, pr.Number, "diff --git a/pkg/a.go b/pkg/a.go\n+line12\n")
	diff, err := ff.GetPRDiff(ctx, repo, pr.Number)
	mustNoErr(t, "GetPRDiff", err)
	if diff == "" {
		t.Fatal("expected non-empty PR diff")
	}

	if _, err := ff.SubmitPRReview(ctx, repo, pr.Number, forge.PRReviewInput{
		Event: "COMMENT", Body: "Bad line", Comments: []forge.InlineComment{{Path: "pkg/a.go", Line: 0, Body: "invalid"}},
	}); !fake.IsStatus(err, 422) || !errors.Is(err, fake.ErrInvalidInlineComment) {
		t.Fatalf("expected 422 ErrInvalidInlineComment, got %v", err)
	}
	revs, err := ff.ListPRReviews(ctx, repo, pr.Number)
	mustNoErr(t, "ListPRReviews", err)
	if len(revs) != 0 {
		t.Fatalf("expected atomic rollback leaving 0 reviews, got %+v", revs)
	}

	ff.InjectInlineReview422(repo, pr.Number, "pkg/a.go", 42, true)
	if _, err := ff.SubmitPRReview(ctx, repo, pr.Number, forge.PRReviewInput{
		Event: "REQUEST_CHANGES", Body: "Needs fix", Comments: []forge.InlineComment{{Path: "pkg/a.go", Line: 42, Body: "Check nil"}},
	}); !fake.IsStatus(err, 422) {
		t.Fatalf("expected injected 422 on first attempt, got %v", err)
	}

	ff.SetValidPRDiffLines(repo, pr.Number, map[string][]int{"pkg/a.go": {12, 42}})
	if _, err := ff.SubmitPRReview(ctx, repo, pr.Number, forge.PRReviewInput{
		Event: "COMMENT", Body: "Out of diff", Comments: []forge.InlineComment{{Path: "pkg/a.go", Line: 99, Body: "Not in hunk"}},
	}); !fake.IsStatus(err, 422) {
		t.Fatalf("expected 422 for line outside diff, got %v", err)
	}

	rev, err := ff.SubmitPRReview(ctx, repo, pr.Number, forge.PRReviewInput{
		Event: "REQUEST_CHANGES", Body: "Needs fix", Comments: []forge.InlineComment{{Path: "pkg/a.go", Line: 42, Body: "Check nil"}},
	})
	mustNoErr(t, "SubmitPRReview retry", err)
	if rev.State != "CHANGES_REQUESTED" || rev.CommitID != pr.HeadSHA {
		t.Fatalf("unexpected review: %+v", rev)
	}
	if inline := ff.PRReviewComments(repo, pr.Number); len(inline) != 1 || inline[0].Side != "RIGHT" {
		t.Fatalf("expected 1 inline review comment with RIGHT side, got %+v", inline)
	}
}

func TestFakeForge_CheckRunsAndCommitStatuses(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := newMutableClock(time.Date(2026, 12, 11, 13, 30, 0, 0, time.UTC))
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}
	ff.SeedBranch(repo, "feat/review", "sha-rev-1")

	cr1, err := ff.UpsertCheckRun(ctx, repo, forge.CheckRunInput{
		Name: "factory/tier0", HeadSHA: "sha-rev-1", Status: "in_progress", Title: "Running",
	})
	mustNoErr(t, "UpsertCheckRun in_progress", err)
	if cr1.CompletedAt != nil {
		t.Fatalf("expected nil CompletedAt while in_progress: %+v", cr1)
	}

	clk.Advance(10 * time.Second)
	cr1Updated, err := ff.UpsertCheckRun(ctx, repo, forge.CheckRunInput{
		Name: "factory/tier0", HeadSHA: "sha-rev-1", Status: "completed", Conclusion: "success", Title: "Passed",
	})
	mustNoErr(t, "UpsertCheckRun completed", err)
	if cr1Updated.ID != cr1.ID || cr1Updated.CompletedAt == nil {
		t.Fatalf("expected in-place check run upsert, got old=%+v new=%+v", cr1, cr1Updated)
	}
	_, err = ff.UpsertCheckRun(ctx, repo, forge.CheckRunInput{Name: "factory/tier0", HeadSHA: "other-sha", Status: "queued"})
	mustNoErr(t, "UpsertCheckRun other sha", err)

	checks, err := ff.ListCheckRuns(ctx, repo, "feat/review")
	mustNoErr(t, "ListCheckRuns", err)
	if len(checks) != 1 || checks[0].ID != cr1.ID {
		t.Fatalf("ListCheckRuns by branch ref: got=%+v", checks)
	}

	_, err = ff.CreateCommitStatus(ctx, repo, forge.CommitStatusInput{SHA: "sha-rev-1", State: "pending", Context: "ci/build"})
	mustNoErr(t, "CreateCommitStatus pending", err)
	clk.Advance(time.Second)
	_, err = ff.CreateCommitStatus(ctx, repo, forge.CommitStatusInput{SHA: "sha-rev-1", State: "success", Context: "ci/build"})
	mustNoErr(t, "CreateCommitStatus success", err)

	statuses, err := ff.ListCommitStatuses(ctx, repo, "sha-rev-1")
	mustNoErr(t, "ListCommitStatuses", err)
	if len(statuses) != 1 || statuses[0].State != "success" {
		t.Fatalf("ListCommitStatuses latest per context: got=%+v", statuses)
	}
	if hist := ff.CommitStatusHistory(repo, "sha-rev-1"); len(hist) != 2 {
		t.Fatalf("expected 2 historical statuses, got %d", len(hist))
	}
}

func TestFakeForge_CoAuthorResolution(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	ff.SeedCoAuthor(forge.CoAuthor{ID: 583231, Login: "octocat", Name: "The Octocat"})
	ff.SeedUser(forge.User{ID: 9001, Login: "nameless"})
	ff.SeedUser(forge.User{ID: 0, Login: "zero-id"})

	ca, err := ff.ResolveCoAuthor(ctx, "octocat")
	mustNoErr(t, "ResolveCoAuthor(octocat)", err)
	if ca.Email != "583231+octocat@users.noreply.github.com" || ca.Name != "The Octocat" {
		t.Fatalf("unexpected CoAuthor: %+v", ca)
	}

	caNameless, err := ff.ResolveCoAuthor(ctx, "nameless")
	mustNoErr(t, "ResolveCoAuthor(nameless)", err)
	if caNameless.Name != "nameless" || caNameless.Email != "9001+nameless@users.noreply.github.com" {
		t.Fatalf("unexpected nameless CoAuthor: %+v", caNameless)
	}

	if _, err := ff.ResolveCoAuthor(ctx, "zero-id"); err == nil {
		t.Fatal("expected error for zero user ID")
	}
	if _, err := ff.ResolveCoAuthor(ctx, "missing"); !fake.IsStatus(err, 404) {
		t.Fatalf("expected 404 for unknown co-author, got %v", err)
	}
	if _, err := ff.ResolveCoAuthor(ctx, "  "); err == nil {
		t.Fatal("expected error for blank login")
	}

	autoFF := fake.New(fake.WithAutoResolveCoAuthor(true))
	autoCA, err := autoFF.ResolveCoAuthor(ctx, "alice")
	mustNoErr(t, "auto ResolveCoAuthor(alice)", err)
	if autoCA.ID <= 0 || autoCA.Email != fmt.Sprintf("%d+alice@users.noreply.github.com", autoCA.ID) {
		t.Fatalf("unexpected auto-resolved CoAuthor: %+v", autoCA)
	}
}

func TestFakeForge_ConditionalIssuesETagAndHighWater(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	clk := newMutableClock(t0)
	ff := fake.New(fake.WithClock(clk))
	repo := forge.RepoID{Owner: "org", Name: "app"}
	ff.SetRepoPollInterval(repo, 45)

	emptyResp, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListIssuesConditional empty", err)
	if emptyResp.NotModified || emptyResp.PollInterval != 45 {
		t.Fatalf("unexpected initial empty issues response: %+v", emptyResp)
	}
	empty304, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{ETag: emptyResp.ETag})
	mustNoErr(t, "ListIssuesConditional empty 304", err)
	if !empty304.NotModified {
		t.Fatalf("expected 304 on unchanged empty issues stream, got %+v", empty304)
	}

	ff.SeedIssue(repo, forge.Issue{Number: 1, Title: "Old", CreatedAt: t0.Add(-10 * time.Second), UpdatedAt: t0.Add(-10 * time.Second)})
	ff.SeedIssue(repo, forge.Issue{Number: 2, Title: "Tie", CreatedAt: t0, UpdatedAt: t0})
	r1, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListIssuesConditional r1", err)
	if len(r1.Items) != 2 || r1.NotModified || r1.ETag != ff.StreamETag(repo, fake.StreamIssues) {
		t.Fatalf("unexpected issues poll 1: %+v", r1)
	}
	r304, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{ETag: r1.ETag, HighWaterAt: r1.MaxUpdatedAt})
	mustNoErr(t, "ListIssuesConditional r304", err)
	if !r304.NotModified {
		t.Fatalf("expected 304 on unchanged issues stream, got %+v", r304)
	}

	clk.Advance(5 * time.Second)
	_, err = ff.CreateIssue(ctx, repo, "New", "body", nil)
	mustNoErr(t, "CreateIssue 3", err)
	r2, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{ETag: r1.ETag, HighWaterAt: r1.MaxUpdatedAt})
	mustNoErr(t, "ListIssuesConditional r2", err)
	if r2.NotModified || len(r2.Items) != 2 {
		t.Fatalf("expected 2 items (#3 + tie #2 within -2s margin), got %+v", r2)
	}
}

func TestFakeForge_ConditionalPRsCommentsAndAlerts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "app"}

	pr, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: "PR", Head: "feat/etag", Base: "main"})
	mustNoErr(t, "CreatePullRequest", err)

	prResp1, err := ff.ListOpenPullRequestsConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListOpenPullRequestsConditional 1", err)
	if len(prResp1.Items) != 1 || prResp1.NotModified {
		t.Fatalf("ListOpenPullRequestsConditional 1: %+v", prResp1)
	}
	pr304, err := ff.ListOpenPullRequestsConditional(ctx, repo, forge.ConditionalRequest{ETag: prResp1.ETag})
	mustNoErr(t, "ListOpenPullRequestsConditional 304", err)
	if !pr304.NotModified {
		t.Fatalf("expected 304 for open PRs, got %+v", pr304)
	}

	_, err = ff.UpsertMarkerComment(ctx, repo, pr.Number, "<!-- m:v1 -->", "hello")
	mustNoErr(t, "UpsertMarkerComment", err)
	ic1, err := ff.ListIssueCommentsConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListIssueCommentsConditional", err)
	ic304, err := ff.ListIssueCommentsConditional(ctx, repo, forge.ConditionalRequest{ETag: ic1.ETag})
	mustNoErr(t, "ListIssueCommentsConditional 304", err)
	if len(ic1.Items) != 1 || !ic304.NotModified {
		t.Fatalf("unexpected issue comments conditional: ic1=%+v ic304=%+v", ic1, ic304)
	}

	_, err = ff.SubmitPRReview(ctx, repo, pr.Number, forge.PRReviewInput{
		Event: "COMMENT", Body: "Inline", Comments: []forge.InlineComment{{Path: "main.go", Line: 5, Body: "note"}},
	})
	mustNoErr(t, "SubmitPRReview", err)
	prc1, err := ff.ListPRReviewCommentsConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListPRReviewCommentsConditional", err)
	prc304, err := ff.ListPRReviewCommentsConditional(ctx, repo, forge.ConditionalRequest{ETag: prc1.ETag})
	mustNoErr(t, "ListPRReviewCommentsConditional 304", err)
	if len(prc1.Items) != 1 || !prc304.NotModified {
		t.Fatalf("unexpected PR review comments conditional: prc1=%+v prc304=%+v", prc1, prc304)
	}

	prResp2, err := ff.ListOpenPullRequestsConditional(ctx, repo, forge.ConditionalRequest{ETag: prResp1.ETag})
	mustNoErr(t, "ListOpenPullRequestsConditional after review", err)
	if prResp2.NotModified {
		t.Fatalf("expected open PR ETag invalidated after review, got %+v", prResp2)
	}

	ff.SeedDependabotAlert(repo, forge.DependabotAlert{
		Number: 1, State: "open", Severity: "high", Ecosystem: "gomod", PackageName: "example.com/vuln",
	})
	dep1, err := ff.ListDependabotAlertsConditional(ctx, repo, forge.ConditionalRequest{})
	mustNoErr(t, "ListDependabotAlertsConditional", err)
	dep304, err := ff.ListDependabotAlertsConditional(ctx, repo, forge.ConditionalRequest{ETag: dep1.ETag})
	mustNoErr(t, "ListDependabotAlertsConditional 304", err)
	if len(dep1.Items) != 1 || dep1.NotModified || !dep304.NotModified {
		t.Fatalf("unexpected dependabot conditional: dep1=%+v dep304=%+v", dep1, dep304)
	}
}

func TestFakeForge_CodeQualityAlerts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "app"}

	ff.SeedCodeQualityAlert(repo, "", forge.CodeQualityAlert{Number: 1, RuleID: "go/sql-injection", Severity: "error"})
	ff.SeedCodeQualityAlert(repo, "refs/heads/feat/etag", forge.CodeQualityAlert{Number: 2, RuleID: "go/nil-deref", Severity: "warning"})

	cqMain, err := ff.ListCodeQualityAlerts(ctx, repo, "refs/heads/main")
	mustNoErr(t, "ListCodeQualityAlerts main", err)
	if len(cqMain) != 1 {
		t.Fatalf("expected 1 repo-wide alert on main, got %+v", cqMain)
	}

	cqFeat, err := ff.ListCodeQualityAlerts(ctx, repo, "refs/heads/feat/etag")
	mustNoErr(t, "ListCodeQualityAlerts feat/etag", err)
	if len(cqFeat) != 2 {
		t.Fatalf("expected 2 alerts on feat/etag, got %+v", cqFeat)
	}
}

func TestFakeForge_TransientFaultsAndCancellation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "app"}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ff.GetRepository(cancelCtx, repo); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	ff.InjectTransientError(fake.OpCreateIssue, 503, "upstream unavailable")
	if _, err := ff.CreateIssue(ctx, repo, "Retry me", "body", nil); !fake.IsStatus(err, 503) || !errors.Is(err, fake.ErrTransient) {
		t.Fatalf("expected 503 ErrTransient, got %v", err)
	}
	iss, err := ff.CreateIssue(ctx, repo, "Retry me", "body", nil)
	mustNoErr(t, "CreateIssue retry", err)
	if iss.Number != 1 {
		t.Fatalf("expected issue #1, got %+v", iss)
	}

	rateErr := &fake.APIError{StatusCode: 429, Message: "slow down", RetryAfterDelay: 15 * time.Second}
	if code, ok := fake.StatusCode(rateErr); !ok || code != 429 || rateErr.RetryAfter() != 15*time.Second || !errors.Is(rateErr, fake.ErrRateLimited) {
		t.Fatalf("unexpected APIError metadata: code=%d ok=%v retry=%v", code, ok, rateErr.RetryAfter())
	}
	ff.InjectError(fake.OpGetIssue, rateErr)
	if _, err := ff.GetIssue(ctx, repo, 1); !errors.Is(err, fake.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
}

func TestFakeForge_CreatePRRaceAndHooks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "app"}

	iss, err := ff.CreateIssue(ctx, repo, "Target", "body", nil)
	mustNoErr(t, "CreateIssue", err)

	ff.InjectCreatePRRace(repo, forge.PullRequest{
		Number: 99, Title: "Concurrent winner", HeadRef: "feat/race", BaseRef: "main", State: "open",
	})
	found, err := ff.FindOpenPullRequestByHead(ctx, repo, "feat/race")
	mustNoErr(t, "FindOpenPullRequestByHead before race", err)
	if found != nil {
		t.Fatalf("expected nil before race, got %+v", found)
	}
	if _, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{
		Title: "Loser", Head: "feat/race", Base: "main",
	}); !fake.IsStatus(err, 422) || !errors.Is(err, fake.ErrDuplicateOpenPR) {
		t.Fatalf("expected 422 ErrDuplicateOpenPR from race, got %v", err)
	}
	winner, err := ff.FindOpenPullRequestByHead(ctx, repo, "feat/race")
	mustNoErr(t, "FindOpenPullRequestByHead after race", err)
	if winner == nil || winner.Number != 99 {
		t.Fatalf("expected race winner PR #99 after 422, got %+v", winner)
	}

	ff.SetGlobalFaultHook(func(_ context.Context, op fake.Operation, _ forge.RepoID) error {
		if op == fake.OpCloseIssue {
			return fake.NewAPIError(502, "bad gateway")
		}
		return nil
	})
	ff.SetFaultHook(fake.OpListCheckRuns, func(context.Context, fake.Operation, forge.RepoID) error {
		return fake.NewAPIError(500, "internal error")
	})
	if err := ff.CloseIssue(ctx, repo, iss.Number); !fake.IsStatus(err, 502) {
		t.Fatalf("expected 502 from global hook, got %v", err)
	}
	if _, err := ff.ListCheckRuns(ctx, repo, "main"); !fake.IsStatus(err, 500) {
		t.Fatalf("expected 500 from op hook, got %v", err)
	}

	ff.ClearFaults()
	mustNoErr(t, "CloseIssue after ClearFaults", ff.CloseIssue(ctx, repo, iss.Number))
	if ff.CallCount(fake.OpCloseIssue) != 2 {
		t.Fatalf("expected CallCount(OpCloseIssue)=2, got %d", ff.CallCount(fake.OpCloseIssue))
	}
	ff.ResetCallCounts()
	if ff.CallCount(fake.OpCloseIssue) != 0 {
		t.Fatalf("expected ResetCallCounts to zero counters")
	}
}

func TestFakeForge_SeedHelpersAndConcurrentAccessRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ff := fake.New()
	repo := forge.RepoID{Owner: "org", Name: "concurrent"}
	ff.SeedRepository(forge.Repository{ID: repo, Visibility: forge.VisibilityPrivate})
	ff.SeedIssueComment(repo, 1, forge.Comment{Body: "seeded"})
	ff.SeedPRReviewComment(repo, 2, forge.Comment{Body: "seeded inline", Path: "a.go", Line: 1})
	ff.SeedPRReview(repo, 2, forge.Review{State: "APPROVED", Body: "lgtm"})
	ff.SeedCheckRun(repo, forge.CheckRun{Name: "lint", HeadSHA: "sha-0", Status: "completed", Conclusion: "success"})
	ff.SeedCommitStatus(repo, "sha-0", forge.CommitStatus{State: "success", Context: "ci"})

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			runConcurrentWorker(ctx, ff, repo, id, errs)
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent worker error: %v", err)
	}
	if len(ff.Issues(repo)) != workers || len(ff.PullRequests(repo)) != workers {
		t.Fatalf("expected %d issues and %d PRs, got %d / %d", workers, workers, len(ff.Issues(repo)), len(ff.PullRequests(repo)))
	}
}

func runConcurrentWorker(ctx context.Context, ff *fake.FakeForge, repo forge.RepoID, id int, errs chan<- error) {
	head := fmt.Sprintf("feat/w-%d", id)
	iss, err := ff.CreateIssue(ctx, repo, fmt.Sprintf("Issue %d", id), "body", []string{"concurrent"})
	if err != nil {
		errs <- err
		return
	}
	if _, err := ff.UpsertMarkerComment(ctx, repo, iss.Number, "<!-- worker:v1 -->", fmt.Sprintf("run %d", id)); err != nil {
		errs <- err
		return
	}
	pr, err := ff.CreatePullRequest(ctx, repo, forge.CreatePRInput{Title: fmt.Sprintf("PR %d", id), Head: head, Base: "main"})
	if err != nil {
		errs <- err
		return
	}
	if _, err := ff.UpsertCheckRun(ctx, repo, forge.CheckRunInput{Name: "gate", HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "success"}); err != nil {
		errs <- err
		return
	}
	if _, err := ff.ListIssuesConditional(ctx, repo, forge.ConditionalRequest{}); err != nil {
		errs <- err
		return
	}
	if _, err := ff.ListOpenPullRequestsConditional(ctx, repo, forge.ConditionalRequest{}); err != nil {
		errs <- err
		return
	}
	if _, err := ff.ListIssueCommentsConditional(ctx, repo, forge.ConditionalRequest{}); err != nil {
		errs <- err
	}
}
