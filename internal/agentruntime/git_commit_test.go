package agentruntime

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPreparePushCommit_SquashDeterministicAndTrailers(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)
	ingestTwoWIPCommitsWithTrailers(t, wsDir, pristineDir, baseSHA)

	fixedTime := time.Date(2026, 5, 1, 14, 30, 0, 0, time.UTC)
	req := CommitPrepReq{
		RepoDir:       pristineDir,
		BaseSHA:       baseSHA,
		SourceRef:     "FETCH_HEAD",
		IsOpenPR:      false,
		CommitTitle:   "feat: add Sub helper (#42)",
		CommitBody:    "Implements Sub helper cleanly.",
		CommitTime:    fixedTime,
		CoAuthorName:  "Alice Contributor",
		CoAuthorEmail: "12345+alice@users.noreply.github.com",
	}
	res1, err := PreparePushCommit(t.Context(), req)
	if err != nil {
		t.Fatalf("PreparePushCommit #1: %v", err)
	}
	assertSquashedCommitResult(t, pristineDir, baseSHA, res1)

	// Deterministic replay on a second independent pristine clone yields identical CommitSHA.
	wsDir2, pristineDir2, baseSHA2 := setupShallowBundleTestEnv(t)
	ingestTwoWIPCommitsWithTrailers(t, wsDir2, pristineDir2, baseSHA2)
	req2 := req
	req2.RepoDir = pristineDir2
	req2.BaseSHA = baseSHA2
	res2, err := PreparePushCommit(t.Context(), req2)
	if err != nil {
		t.Fatalf("PreparePushCommit #2: %v", err)
	}
	if res2.CommitSHA != res1.CommitSHA {
		t.Fatalf("non-deterministic CommitSHA: %s != %s", res2.CommitSHA, res1.CommitSHA)
	}
}

func ingestTwoWIPCommitsWithTrailers(t *testing.T, wsDir, pristineDir, baseSHA string) {
	t.Helper()
	commitTestRepoFile(t, wsDir, "feat.go", "package testrepo\n\nfunc Sub(a, b int) int { return a - b }\n",
		"wip: part 1\n\nFactory-Test-Change: update assertion for new behavior\nFactory-Test-Change:\n")
	commitTestRepoFile(t, wsDir, "feat_test.go", "package testrepo\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {}\n",
		"wip: part 2\n\nFactory-Test-Change: update assertion for new behavior\nFactory-Test-Change: add coverage for Sub\n")

	bundlePath := filepath.Join(t.TempDir(), "squash.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")
	if _, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	}); err != nil {
		t.Fatalf("IngestBundle: %v", err)
	}
}

func assertSquashedCommitResult(t *testing.T, pristineDir, baseSHA string, res CommitPrepResult) {
	t.Helper()
	if res.ParentSHA != baseSHA || !res.CoAuthorApplied {
		t.Fatalf("unexpected squash result: %+v", res)
	}
	if len(res.TestChangeTrailers) != 2 {
		t.Fatalf("TestChangeTrailers = %v, want 2 deduplicated reasons", res.TestChangeTrailers)
	}
	if count := strings.TrimSpace(runTestGit(t, pristineDir, nil, "rev-list", "--count", baseSHA+".."+res.CommitSHA)); count != "1" {
		t.Fatalf("expected squashed 1 commit on top of baseSHA, got %s", count)
	}
	meta := runTestGit(t, pristineDir, nil, "log", "-1", "--format=%an|%ae|%cn|%ce|%B", res.CommitSHA)
	if !strings.HasPrefix(meta, DefaultBotName+"|"+DefaultBotEmail+"|"+DefaultBotName+"|"+DefaultBotEmail+"|") {
		t.Fatalf("unexpected author/committer metadata:\n%s", meta)
	}
	for _, wantLine := range []string{
		"Factory-Test-Change: update assertion for new behavior",
		"Factory-Test-Change: add coverage for Sub",
		"Co-authored-by: Alice Contributor <12345+alice@users.noreply.github.com>",
	} {
		if !strings.Contains(meta, wantLine) {
			t.Fatalf("commit message missing %q:\n%s", wantLine, meta)
		}
	}
}

func TestPreparePushCommit_AppendOpenPRAndSkipCoAuthor(t *testing.T) {
	t.Parallel()

	remoteDir, seedDir, commits := initTestRemoteWithCommits(t)
	baseSHA := commits[2]
	runTestGit(t, seedDir, nil, "checkout", "-b", "open-pr", baseSHA)
	prHeadSHA := commitTestRepoFile(t, seedDir, "initial_pr.go", "package testrepo\n\nfunc One() int { return 1 }\n", "feat: initial PR commit")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "open-pr:refs/heads/open-pr")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}

	wsDir := filepath.Join(t.TempDir(), "ws")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: wsDir,
		BaseSHA:   baseSHA,
		HeadSHA:   prHeadSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace ws: %v", err)
	}
	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   baseSHA,
		HeadSHA:   prHeadSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace pristine: %v", err)
	}

	commitTestRepoFile(t, wsDir, "revise1.go", "package testrepo\n\nfunc Two() int { return 2 }\n", "wip: revise 1")
	commitTestRepoFile(t, wsDir, "revise2.go", "package testrepo\n\nfunc Three() int { return 3 }\n", "wip: revise 2")
	bundlePath := filepath.Join(t.TempDir(), "revise.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, prHeadSHA+"..HEAD")
	if _, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	}); err != nil {
		t.Fatalf("IngestBundle revise: %v", err)
	}

	res, err := PreparePushCommit(t.Context(), CommitPrepReq{
		RepoDir:       pristineDir,
		BaseSHA:       baseSHA,
		SourceRef:     "FETCH_HEAD",
		HeadSHA:       prHeadSHA,
		IsOpenPR:      true,
		CommitTitle:   "fix: address review feedback",
		CommitTime:    time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC),
		CoAuthorName:  "Ignored When Skipped",
		CoAuthorEmail: "ignored@example.com",
		SkipCoAuthor:  true,
	})
	if err != nil {
		t.Fatalf("PreparePushCommit open PR append: %v", err)
	}
	if res.ParentSHA != prHeadSHA || res.CoAuthorApplied || strings.Contains(res.Message, CoAuthorTrailerKey) {
		t.Fatalf("unexpected open-PR append result: %+v", res)
	}
	if cnt := strings.TrimSpace(runTestGit(t, pristineDir, nil, "rev-list", "--count", baseSHA+".."+res.CommitSHA)); cnt != "2" {
		t.Fatalf("expected 2 commits above baseSHA (original + appended), got %s", cnt)
	}
}

func TestPreparePushCommit_ValidationErrors(t *testing.T) {
	t.Parallel()

	_, pristineDir, baseSHA := setupShallowBundleTestEnv(t)
	validTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	badReqs := []CommitPrepReq{
		{RepoDir: pristineDir, BaseSHA: baseSHA, SourceRef: "HEAD", CommitTitle: "ok", CommitTime: time.Time{}},
		{RepoDir: pristineDir, BaseSHA: baseSHA, SourceRef: "HEAD", CommitTitle: "line1\nline2", CommitTime: validTime},
		{RepoDir: pristineDir, BaseSHA: baseSHA, SourceRef: "HEAD", IsOpenPR: true, HeadSHA: "", CommitTitle: "ok", CommitTime: validTime},
		{RepoDir: pristineDir, BaseSHA: baseSHA, SourceRef: "HEAD", CommitTitle: "ok", CommitTime: validTime, BotName: "Bad<Bot>", BotEmail: "bot@example.com"},
		{RepoDir: pristineDir, BaseSHA: baseSHA, SourceRef: "HEAD", CommitTitle: "ok", CommitTime: validTime, CoAuthorName: "Bad\nName", CoAuthorEmail: "a@example.com"},
	}
	for idx, req := range badReqs {
		if _, err := PreparePushCommit(t.Context(), req); err == nil {
			t.Errorf("case %d unexpectedly succeeded", idx)
		}
	}
}
