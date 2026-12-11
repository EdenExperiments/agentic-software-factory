package agentruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func setupShallowBundleTestEnv(t *testing.T) (string, string, string) {
	t.Helper()

	remoteDir, _, commits := initTestRemoteWithCommits(t)
	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}

	baseSHA := commits[2]
	wsDir := filepath.Join(t.TempDir(), "writer-ws")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: wsDir,
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace writer: %v", err)
	}

	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{
		MirrorDir: mirrorDir,
		TargetDir: pristineDir,
		BaseSHA:   baseSHA,
	}); err != nil {
		t.Fatalf("ProvisionWorkspace pristine: %v", err)
	}
	return wsDir, pristineDir, baseSHA
}

func assertTerminalPolicyCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected terminal_policy error (%s), got nil", wantCode)
	}
	if !workflow.IsTerminalPolicy(err) {
		t.Fatalf("expected ErrorClassTerminalPolicy, got %s: %v", workflow.ClassifyError(err), err)
	}
	var wfErr *workflow.WorkflowError
	if !errors.As(err, &wfErr) {
		t.Fatalf("expected *workflow.WorkflowError, got %T: %v", err, err)
	}
	if wfErr.Code != wantCode {
		t.Fatalf("WorkflowError.Code = %q, want %q (err=%v)", wfErr.Code, wantCode, err)
	}
}

func TestIngestBundle_ShallowBaseRoundTripAndMaterialize(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)

	commitTestRepoFile(t, wsDir, "calc.go", "package testrepo\n\nfunc Add(a, b int) int {\n\treturn a + b + 1\n}\n", "feat: update calc")
	commitTestRepoFile(t, wsDir, "calc_test.go", "package testrepo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 6 {\n\t\tt.Fatal(\"bad sum\")\n\t}\n}\n", "test: update calc test")
	bundlePath := filepath.Join(t.TempDir(), "run.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")

	res, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bundlePath,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil {
		t.Fatalf("IngestBundle: %v", err)
	}
	if res.NewObjectCount == 0 || res.BundleBytes <= 0 || res.ValidatedSymlinks != 0 {
		t.Fatalf("unexpected BundleIngestResult: %+v", res)
	}

	diffOut := runTestGit(t, pristineDir, nil, "diff", "--name-only", baseSHA+"..HEAD")
	if !strings.Contains(diffOut, "calc.go") {
		t.Fatalf("shallow diff = %q, want calc.go", diffOut)
	}

	matDir := filepath.Join(t.TempDir(), "materialized-ro")
	if err := MaterializeReadOnlyWorktree(t.Context(), pristineDir, matDir, "HEAD"); err != nil {
		t.Fatalf("MaterializeReadOnlyWorktree: %v", err)
	}
	if pinned := strings.TrimSpace(runTestGit(t, matDir, nil, "rev-parse", factoryBaseRef)); pinned != baseSHA {
		t.Fatalf("materialized %s = %s, want %s", factoryBaseRef, pinned, baseSHA)
	}

	verifyShallowGremlinsDiff(t, matDir, baseSHA)
}

func verifyShallowGremlinsDiff(t *testing.T, matDir, baseSHA string) {
	t.Helper()
	if _, err := exec.LookPath("gremlins"); err != nil {
		return
	}
	cmd := exec.CommandContext(t.Context(), "gremlins", "unleash", "--diff")
	cmd.Args = append(cmd.Args, baseSHA, "./...")
	cmd.Dir = matDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gremlins unleash --diff on shallow base failed: %v\n%s", err, string(out))
	}
}

func TestIngestBundle_FileAndSizeCaps(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)

	// 1. Reject symlink bundle path.
	realTarget := filepath.Join(t.TempDir(), "target.bundle")
	if err := os.WriteFile(realTarget, []byte("dummy"), 0o600); err != nil {
		t.Fatalf("write dummy target: %v", err)
	}
	symBundle := filepath.Join(t.TempDir(), "sym.bundle")
	if err := os.Symlink(realTarget, symBundle); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	_, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      symBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_not_regular_file")

	// 2. Reject empty bundle.
	emptyBundle := filepath.Join(t.TempDir(), "empty.bundle")
	if err := os.WriteFile(emptyBundle, nil, 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      emptyBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_empty")

	// 3. Reject bundle exceeding MaxBundleBytes.
	commitTestRepoFile(t, wsDir, "small.txt", "hello world\n", "small")
	smallBundle := filepath.Join(t.TempDir(), "small.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", smallBundle, factoryBaseRef+"..HEAD")
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      smallBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
		MaxBundleBytes:  10,
	})
	assertTerminalPolicyCode(t, err, "bundle_size_exceeded")

	// 4. Reject single-blob decompression bomb (> MaxSingleBlobBytes).
	bigZeroPayload := strings.Repeat("A", (3<<20)+128)
	commitTestRepoFile(t, wsDir, "bomb.bin", bigZeroPayload, "add 3MiB compressible blob")
	bombBundle := filepath.Join(t.TempDir(), "bomb.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", bombBundle, factoryBaseRef+"..HEAD")
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      bombBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_blob_size_exceeded")
}

func TestIngestBundle_TotalUnpackedCapAndExistingBaseExclusion(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupLargeBaseBundleEnv(t)

	// Add two 1.2 MiB blobs (~2.4 MiB total): each < 2 MiB, total > 2 MiB custom cap.
	commitTestRepoFile(t, wsDir, "part1.bin", strings.Repeat("X", 1200<<10), "part1")
	commitTestRepoFile(t, wsDir, "part2.bin", strings.Repeat("Y", 1200<<10), "part2")
	multiBundle := filepath.Join(t.TempDir(), "multi.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", multiBundle, factoryBaseRef+"..HEAD")

	_, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:            multiBundle,
		PristineRepoDir:       pristineDir,
		BaseSHA:               baseSHA,
		MaxSingleBlobBytes:    MaxSingleBlobBytes,
		MaxTotalUnpackedBytes: 2 << 20,
	})
	assertTerminalPolicyCode(t, err, "bundle_unpacked_size_exceeded")

	// Small edit on top of baseSHA succeeds even though baseSHA has a 3 MiB blob.
	runTestGit(t, wsDir, nil, "checkout", "--detach", baseSHA)
	commitTestRepoFile(t, wsDir, "note.txt", "tiny change\n", "tiny")
	okBundle := filepath.Join(t.TempDir(), "ok.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", okBundle, factoryBaseRef+"..HEAD")
	res, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      okBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil {
		t.Fatalf("IngestBundle with large base blob failed: %v", err)
	}
	if res.MaxBlobBytes >= MaxSingleBlobBytes {
		t.Fatalf("expected new MaxBlobBytes < %d, got %d", MaxSingleBlobBytes, res.MaxBlobBytes)
	}
}

func setupLargeBaseBundleEnv(t *testing.T) (string, string, string) {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatalf("mkdir remote: %v", err)
	}
	runTestGit(t, remoteDir, nil, "init", "--bare", "--initial-branch=main")
	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	runTestGit(t, seedDir, nil, "init", "--initial-branch=main")
	baseSHA := commitTestRepoFile(t, seedDir, "existing_big.bin", strings.Repeat("B", 3<<20), "base big blob")
	runTestGit(t, seedDir, nil, "push", "--", remoteDir, "main:refs/heads/main")

	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	if err := EnsureBareMirror(t.Context(), mirrorDir, remoteDir, nil); err != nil {
		t.Fatalf("EnsureBareMirror: %v", err)
	}
	wsDir := filepath.Join(t.TempDir(), "ws")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{MirrorDir: mirrorDir, TargetDir: wsDir, BaseSHA: baseSHA}); err != nil {
		t.Fatalf("ProvisionWorkspace ws: %v", err)
	}
	pristineDir := filepath.Join(t.TempDir(), "pristine")
	if _, err := ProvisionWorkspace(t.Context(), ProvisionReq{MirrorDir: mirrorDir, TargetDir: pristineDir, BaseSHA: baseSHA}); err != nil {
		t.Fatalf("ProvisionWorkspace pristine: %v", err)
	}
	return wsDir, pristineDir, baseSHA
}

func TestIngestBundle_HeaderAncestryAndGitmodules(t *testing.T) {
	t.Parallel()

	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)

	// 1. Header missing TargetRef.
	commitTestRepoFile(t, wsDir, "a.txt", "a\n", "a")
	runTestGit(t, wsDir, nil, "branch", "other-branch")
	otherBundle := filepath.Join(t.TempDir(), "other.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", otherBundle, factoryBaseRef+"..other-branch")
	_, err := IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      otherBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
		TargetRef:       "HEAD",
	})
	assertTerminalPolicyCode(t, err, "bundle_missing_target_ref")

	// 2. Ancestry violation (orphan commit).
	orphanDir := filepath.Join(t.TempDir(), "orphan")
	if err := os.MkdirAll(orphanDir, 0o750); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}
	runTestGit(t, orphanDir, nil, "init")
	commitTestRepoFile(t, orphanDir, "orphan.txt", "orphan\n", "orphan commit")
	orphanBundle := filepath.Join(t.TempDir(), "orphan.bundle")
	runTestGit(t, orphanDir, nil, "bundle", "create", orphanBundle, "HEAD")
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      orphanBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_ancestry_violation")
	if _, statErr := os.Stat(filepath.Join(pristineDir, ".git", "FETCH_HEAD")); !os.IsNotExist(statErr) {
		t.Fatalf("expected FETCH_HEAD cleaned up on ancestry violation, statErr=%v", statErr)
	}

	// 3. Reject .gitmodules addition.
	runTestGit(t, wsDir, nil, "checkout", "--detach", baseSHA)
	commitTestRepoFile(t, wsDir, ".gitmodules", "[submodule \"evil\"]\n\tpath = evil\n\turl = https://evil.example/repo.git\n", "add gitmodules")
	gmBundle := filepath.Join(t.TempDir(), "gitmodules.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", gmBundle, factoryBaseRef+"..HEAD")
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      gmBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_gitmodules_disallowed")

	// 4. Reject 160000 submodule gitlink addition.
	runTestGit(t, wsDir, nil, "checkout", "--detach", baseSHA)
	commitTestRepoSubmodule(t, wsDir, "vendor/sub", baseSHA, "add submodule gitlink")
	subBundle := filepath.Join(t.TempDir(), "submodule.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", subBundle, factoryBaseRef+"..HEAD")
	_, err = IngestBundle(t.Context(), BundleIngestReq{
		BundlePath:      subBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	assertTerminalPolicyCode(t, err, "bundle_submodule_disallowed")
}

func TestIngestBundle_SymlinkAttacksAndSafeMaterialize(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		symlinks map[string]string
		wantCode string
	}{
		{
			name:     "absolute target",
			symlinks: map[string]string{"leak": "/etc/passwd"},
			wantCode: "bundle_symlink_escape",
		},
		{
			name:     "relative escape",
			symlinks: map[string]string{"sub/leak": "../../etc/passwd"},
			wantCode: "bundle_symlink_escape",
		},
		{
			name: "chained symlink escape",
			symlinks: map[string]string{
				"a/b/up":     "../..",
				"a/b/jump":   "up",
				"a/b/escape": "jump/..",
			},
			wantCode: "bundle_symlink_escape",
		},
		{
			name: "symlink loop",
			symlinks: map[string]string{
				"loop/a": "b",
				"loop/b": "a",
			},
			wantCode: "bundle_symlink_loop",
		},
		{
			name:     "backslash target",
			symlinks: map[string]string{"bad": `dir\file`},
			wantCode: "bundle_symlink_invalid",
		},
		{
			name:     "newline target",
			symlinks: map[string]string{"bad": "dir\nfile"},
			wantCode: "bundle_symlink_invalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)
			for linkPath, target := range tc.symlinks {
				commitTestRepoSymlink(t, wsDir, linkPath, target, "add symlink "+linkPath)
			}
			bundlePath := filepath.Join(t.TempDir(), "sym-attack.bundle")
			runTestGit(t, wsDir, nil, "bundle", "create", bundlePath, factoryBaseRef+"..HEAD")

			_, err := IngestBundle(t.Context(), BundleIngestReq{
				BundlePath:      bundlePath,
				PristineRepoDir: pristineDir,
				BaseSHA:         baseSHA,
			})
			assertTerminalPolicyCode(t, err, tc.wantCode)
		})
	}

	assertSafeSymlinkMaterialized(t)
}

func assertSafeSymlinkMaterialized(t *testing.T) {
	t.Helper()
	wsDir, pristineDir, baseSHA := setupShallowBundleTestEnv(t)
	commitTestRepoFile(t, wsDir, "README.md", "docs target\n", "add README")
	commitTestRepoSymlink(t, wsDir, "docs/latest.md", "../README.md", "add safe in-repo symlink")
	validBundle := filepath.Join(t.TempDir(), "safe-sym.bundle")
	runTestGit(t, wsDir, nil, "bundle", "create", validBundle, factoryBaseRef+"..HEAD")

	res, err := IngestBundle(context.Background(), BundleIngestReq{
		BundlePath:      validBundle,
		PristineRepoDir: pristineDir,
		BaseSHA:         baseSHA,
	})
	if err != nil {
		t.Fatalf("IngestBundle safe symlink: %v", err)
	}
	if res.ValidatedSymlinks != 1 {
		t.Fatalf("ValidatedSymlinks = %d, want 1", res.ValidatedSymlinks)
	}
	pristineSymInfo, err := os.Lstat(filepath.Join(pristineDir, "docs", "latest.md"))
	if err != nil || pristineSymInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected core.symlinks=false placeholder in pristine clone, err=%v mode=%v", err, pristineSymInfo)
	}

	matDir := filepath.Join(t.TempDir(), "mat-safe-sym")
	if err := MaterializeReadOnlyWorktree(t.Context(), pristineDir, matDir, "HEAD"); err != nil {
		t.Fatalf("MaterializeReadOnlyWorktree: %v", err)
	}
	matSymInfo, err := os.Lstat(filepath.Join(matDir, "docs", "latest.md"))
	if err != nil || matSymInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected materialized OS symlink with core.symlinks=true, err=%v", err)
	}
	target, err := os.Readlink(filepath.Join(matDir, "docs", "latest.md"))
	if err != nil || target != "../README.md" {
		t.Fatalf("Readlink = (%q, %v), want ../README.md", target, err)
	}
}
