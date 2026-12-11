package agentruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHardenedGitFlagsAndEnv(t *testing.T) {
	flags := HardenedGitFlags()
	wantFlags := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	}
	if strings.Join(flags, "|") != strings.Join(wantFlags, "|") {
		t.Fatalf("HardenedGitFlags() = %v, want %v", flags, wantFlags)
	}

	t.Setenv("GIT_CONFIG", "/tmp/evil.gitconfig")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", "/tmp/evil.global")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.fsmonitor=evil'")
	t.Setenv("GIT_SSH_COMMAND", "evil-ssh")
	t.Setenv("GIT_ASKPASS", "/tmp/evil-askpass")
	t.Setenv("GIT_AUTHOR_NAME", "Spoofed")

	env := HardenedGitEnv(
		"GIT_CONFIG_NOSYSTEM=0",
		"GIT_CONFIG_GLOBAL=/tmp/override",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_VALUE_0=evil",
		"FACTORY_CUSTOM=ok",
	)
	assertEnvStrippedAndPinned(t, env)
}

func assertEnvStrippedAndPinned(t *testing.T, env []string) {
	t.Helper()
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, banned := range []string{
		"\nGIT_CONFIG=/tmp/evil.gitconfig\n",
		"\nGIT_CONFIG_NOSYSTEM=0\n",
		"\nGIT_CONFIG_GLOBAL=/tmp/evil.global\n",
		"\nGIT_CONFIG_GLOBAL=/tmp/override\n",
		"\nGIT_CONFIG_PARAMETERS=",
		"\nGIT_CONFIG_COUNT=1\n",
		"\nGIT_SSH_COMMAND=",
		"\nGIT_ASKPASS=/tmp/evil-askpass\n",
		"\nGIT_AUTHOR_NAME=Spoofed\n",
	} {
		if strings.Contains(joined, banned) {
			t.Fatalf("HardenedGitEnv leaked %q in env", banned)
		}
	}
	if !strings.HasSuffix(strings.Join(env, "\n"), "GIT_CONFIG_NOSYSTEM=1\nGIT_CONFIG_GLOBAL=/dev/null") {
		t.Fatalf("HardenedGitEnv did not pin NOSYSTEM/GLOBAL at tail: %v", env[len(env)-3:])
	}
	if !strings.Contains(joined, "\nFACTORY_CUSTOM=ok\n") {
		t.Fatalf("HardenedGitEnv dropped custom env var")
	}
}

func TestEnsureBareMirrorAndProvisionShallowBase(t *testing.T) {
	t.Parallel()

	remoteDir, seedDir, commits := initTestRemoteWithCommits(t)
	runTestGit(t, seedDir, nil, "branch", "stale-branch")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "stale-branch:refs/heads/stale-branch")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror initial: %v", err)
	}
	assertMirrorSettingsAndPrune(t, remoteDir, mirrorDir)

	wsDir := filepath.Join(t.TempDir(), "ws")
	res, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: wsDir,
		BaseSHA:   commits[2],
	})
	if err != nil {
		t.Fatalf("ProvisionWorkspace shallow base: %v", err)
	}
	if res.FetchDepth != 1 || res.CheckedOutSHA != commits[2] || res.BaseSHA != commits[2] {
		t.Fatalf("unexpected ProvisionResult: %+v", res)
	}
	assertShallowWorkspaceClean(t, wsDir, commits[2])
}

func assertMirrorSettingsAndPrune(t *testing.T, remoteDir, mirrorDir string) {
	t.Helper()
	gotAllow := strings.TrimSpace(runTestGit(t, mirrorDir, nil, "config", "--local", "--get", "uploadpack.allowReachableSHA1InWant"))
	if gotAllow != "true" {
		t.Fatalf("allowReachableSHA1InWant = %q, want true", gotAllow)
	}
	gotGC := strings.TrimSpace(runTestGit(t, mirrorDir, nil, "config", "--local", "--get", "gc.auto"))
	if gotGC != "0" {
		t.Fatalf("gc.auto = %q, want 0", gotGC)
	}
	if !strings.Contains(runTestGit(t, mirrorDir, nil, "branch"), "stale-branch") {
		t.Fatalf("expected stale-branch in initial bare mirror")
	}

	runTestGit(t, remoteDir, nil, "branch", "-D", "stale-branch")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror refresh: %v", err)
	}
	if strings.Contains(runTestGit(t, mirrorDir, nil, "branch"), "stale-branch") {
		t.Fatalf("expected stale-branch to be pruned from bare mirror")
	}
}

func assertShallowWorkspaceClean(t *testing.T, wsDir, baseSHA string) {
	t.Helper()
	if cnt := strings.TrimSpace(runTestGit(t, wsDir, nil, "rev-list", "--count", "HEAD")); cnt != "1" {
		t.Fatalf("expected 1 shallow commit, got %s", cnt)
	}
	if baseRef := strings.TrimSpace(runTestGit(t, wsDir, nil, "rev-parse", factoryBaseRef)); baseRef != baseSHA {
		t.Fatalf("%s = %s, want %s", factoryBaseRef, baseRef, baseSHA)
	}
	if remotes := strings.TrimSpace(runTestGit(t, wsDir, nil, "remote")); remotes != "" {
		t.Fatalf("expected origin stripped, got remotes %q", remotes)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, ".git", "FETCH_HEAD")); !os.IsNotExist(statErr) {
		t.Fatalf("expected FETCH_HEAD removed, stat err = %v", statErr)
	}
}

func TestProvisionWorkspace_OpenPRAndDivergedRebase(t *testing.T) {
	t.Parallel()

	remoteDir, seedDir, commits := initTestRemoteWithCommits(t)
	baseSHA := commits[2]

	runTestGit(t, seedDir, nil, "checkout", "-b", "pr-branch", baseSHA)
	commitTestRepoFile(t, seedDir, "f1.go", "package testrepo\n", "pr commit 1")
	commitTestRepoFile(t, seedDir, "f2.go", "package testrepo\n", "pr commit 2")
	headSHA := commitTestRepoFile(t, seedDir, "f3.go", "package testrepo\n", "pr commit 3")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "pr-branch:refs/pull/7/head")

	runTestGit(t, seedDir, nil, "checkout", "main")
	newMainSHA := commitTestRepoFile(t, seedDir, "main_advance.go", "package testrepo\n", "main advance")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}

	openPRDir := filepath.Join(t.TempDir(), "open-pr")
	res, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: openPRDir,
		BaseSHA:   baseSHA,
		HeadSHA:   headSHA,
	})
	if err != nil {
		t.Fatalf("ProvisionWorkspace open PR: %v", err)
	}
	if res.FetchDepth != 4 || res.CheckedOutSHA != headSHA {
		t.Fatalf("open PR ProvisionResult = %+v, want FetchDepth=4 CheckedOutSHA=%s", res, headSHA)
	}
	if dist := strings.TrimSpace(runTestGit(t, openPRDir, nil, "rev-list", "--count", baseSHA+"..HEAD")); dist != "3" {
		t.Fatalf("expected 3 commits between base and HEAD, got %s", dist)
	}
	if !isCommitAncestor(t.Context(), openPRDir, baseSHA, headSHA) {
		t.Fatalf("expected baseSHA %s to be ancestor of headSHA %s in shallow clone", baseSHA, headSHA)
	}

	rebaseDir := filepath.Join(t.TempDir(), "rebase-pr")
	rebaseRes, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir:  mirrorDir,
		TargetDir:  rebaseDir,
		BaseSHA:    newMainSHA,
		HeadSHA:    headSHA,
		OldBaseSHA: baseSHA,
	})
	if err != nil {
		t.Fatalf("ProvisionWorkspace rebase: %v", err)
	}
	if rebaseRes.CheckedOutSHA != headSHA {
		t.Fatalf("CheckedOutSHA = %s, want %s", rebaseRes.CheckedOutSHA, headSHA)
	}
	mb, hasMB := findMergeBase(t.Context(), rebaseDir, newMainSHA, headSHA)
	if !hasMB || mb != baseSHA {
		t.Fatalf("merge-base(newMainSHA, headSHA) = (%q, %v), want %s", mb, hasMB, baseSHA)
	}
}

func TestReadRepoFileSafe_OpenRootSymlinkDefense(t *testing.T) {
	t.Parallel()

	rootDir := setupReadRepoFileFixture(t)

	data, err := ReadRepoFileSafe(rootDir, "inside.txt")
	if err != nil || string(data) != "safe-content" {
		t.Fatalf("ReadRepoFileSafe(inside.txt) = (%q, %v), want safe-content", data, err)
	}
	okData, err := ReadRepoFileSafe(rootDir, "sub/ok-link.txt")
	if err != nil || string(okData) != "safe-content" {
		t.Fatalf("ReadRepoFileSafe(sub/ok-link.txt) = (%q, %v), want safe-content", okData, err)
	}

	badPaths := []string{
		"escape-abs.txt",
		"sub/escape-rel.txt",
		"sub/escape-dir/host-secret.txt",
		"../outside",
		"/etc/passwd",
		"sub\\inside.txt",
		"bad\x00path",
		".",
		"sub",
		"",
	}
	for _, p := range badPaths {
		if _, err := ReadRepoFileSafe(rootDir, p); err == nil {
			t.Errorf("ReadRepoFileSafe(%q) unexpectedly succeeded", p)
		}
	}
}

func setupReadRepoFileFixture(t *testing.T) string {
	t.Helper()
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET-HOST-DATA"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	writeTestRepoFile(t, rootDir, "inside.txt", "safe-content")
	if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o750); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	for link, target := range map[string]string{
		filepath.Join(rootDir, "escape-abs.txt"):         outsideFile,
		filepath.Join(rootDir, "sub", "escape-rel.txt"):  filepath.Join("..", filepath.Base(outsideDir), "host-secret.txt"),
		filepath.Join(rootDir, "sub", "escape-dir"):      outsideDir,
		filepath.Join(rootDir, "sub", "ok-link.txt"):     "../inside.txt",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}
	return rootDir
}

func TestValidateRemoteURLAndGitRefRejection(t *testing.T) {
	t.Parallel()

	for _, badURL := range []string{
		"",
		"-upload-pack=evil",
		"ext::sh -c id",
		"fd::17/foo",
		"https://example.com\nnewline",
		"https://example.com/\x00repo",
	} {
		if err := validateRemoteURL(badURL); err == nil {
			t.Errorf("validateRemoteURL(%q) unexpectedly succeeded", badURL)
		}
	}
	for _, goodURL := range []string{
		"https://github.com/org/repo.git",
		"http://[::1]:8080/repo.git",
		"file:///var/lib/factory/mirrors/org/repo.git",
	} {
		if err := validateRemoteURL(goodURL); err != nil {
			t.Errorf("validateRemoteURL(%q) failed: %v", goodURL, err)
		}
	}

	for _, badRef := range []string{
		"",
		"-evil",
		"/leading-slash",
		"a//b",
		"a..b",
		"refs/heads/main.lock",
		"refs/heads/.hidden",
		"refs/heads/trailing/",
		"refs/heads/trailing.",
		"HEAD@{0}",
		"bad ref",
	} {
		if err := validateGitRef(badRef); err == nil {
			t.Errorf("validateGitRef(%q) unexpectedly succeeded", badRef)
		}
	}
}
