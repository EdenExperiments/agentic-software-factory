package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestStep1_EmptyDiffAndBlastRadius(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	repEmpty, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: baseSHA, Config: testRepoConfig(),
	})
	if err != nil || repEmpty.Verdict != VerdictDeterministicGate || repEmpty.FailureCode != "gate_empty_diff" {
		t.Fatalf("expected gate_empty_diff, got %+v err=%v", repEmpty, err)
	}

	headFiles := commitTestChanges(t, dir, "feat: 3 files", map[string]string{
		"a.txt": "1\n",
		"b.txt": "2\n",
		"c.txt": "3\n",
	})
	cfg := testRepoConfig()
	cfg.Quality.MaxFilesChanged = 2
	repFiles, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headFiles, Config: cfg,
	})
	if err != nil || repFiles.Verdict != VerdictDeterministicGate || repFiles.FailureCode != "gate_max_files_exceeded" {
		t.Fatalf("expected gate_max_files_exceeded, got %+v err=%v", repFiles, err)
	}

	cfg2 := testRepoConfig()
	cfg2.Quality.MaxDiffLines = 2
	repLines, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headFiles, Config: cfg2,
	})
	if err != nil || repLines.Verdict != VerdictDeterministicGate || repLines.FailureCode != "gate_max_diff_lines_exceeded" {
		t.Fatalf("expected gate_max_diff_lines_exceeded, got %+v err=%v", repLines, err)
	}
}

func TestStep1_BinaryFileDisallowed(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x00, 0x01, 0x02, 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "add", "blob.bin")
	runTestGit(t, dir, "commit", "-m", "feat: binary")
	headBin := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	repBin, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headBin, Config: testRepoConfig(),
	})
	if err != nil || repBin.Verdict != VerdictTerminalPolicy || repBin.FailureCode != "gate_binary_files_disallowed" {
		t.Fatalf("expected terminal_policy for binary file, got %+v err=%v", repBin, err)
	}
}

func TestStep1_GitmodulesAndEscapingSymlink(t *testing.T) {
	t.Parallel()

	dir2, base2 := initTestRepo(t, map[string]string{"a.txt": "ok\n"})
	headGM := commitTestChanges(t, dir2, "chore: add gitmodules", map[string]string{
		".gitmodules": "[submodule \"evil\"]\n\tpath = evil\n",
	})
	repGM, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir2, BaseSHA: base2, HeadSHA: headGM, Config: testRepoConfig(),
	})
	if err != nil || repGM.Verdict != VerdictTerminalPolicy || repGM.FailureCode != "gate_gitmodules_disallowed" {
		t.Fatalf("expected terminal_policy for .gitmodules, got %+v err=%v", repGM, err)
	}

	dir3, base3 := initTestRepo(t, map[string]string{"a.txt": "ok\n"})
	if err := os.Symlink("../../etc/passwd", filepath.Join(dir3, "leak")); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir3, "add", "leak")
	runTestGit(t, dir3, "commit", "-m", "feat: escaping symlink")
	headSym := strings.TrimSpace(runTestGit(t, dir3, "rev-parse", "HEAD"))
	repSym, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir3, BaseSHA: base3, HeadSHA: headSym, Config: testRepoConfig(),
	})
	if err != nil || repSym.Verdict != VerdictTerminalPolicy || repSym.FailureCode != "bundle_symlink_escape" {
		t.Fatalf("expected terminal_policy for escaping symlink, got %+v err=%v", repSym, err)
	}
}

func TestStep1_HybridOwningPathsActiveOverlapAndAdvisory(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go":      "package a\n",
		"pkg/b/b.go":      "package b\n",
		"internal/c/c.go": "package c\n",
	})
	headSHA := commitTestChanges(t, dir, "feat: cross package", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc A() {}\n",
		"pkg/b/b.go": "package b\n\nfunc B() {}\n",
	})

	cfgAdv := testRepoConfig()
	cfgAdv.Quality.OwningPathsEnforcement = "advisory"
	repOverlap, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, TaskID: "task-1", OwningPaths: []string{"pkg/a/**"},
		ActiveClaims: []workflow.ActiveClaim{
			{TaskID: "task-1", OwningPaths: []string{"pkg/a/**"}},
			{TaskID: "task-2", OwningPaths: []string{"pkg/b/**"}},
		},
		Config: cfgAdv,
	})
	if err != nil || repOverlap.Verdict != VerdictDeterministicGate || repOverlap.FailureCode != "gate_active_claim_overlap" {
		t.Fatalf("expected gate_active_claim_overlap, got %+v err=%v", repOverlap, err)
	}

	repAdv, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, TaskID: "task-1", OwningPaths: []string{"pkg/a/**"},
		ActiveClaims: []workflow.ActiveClaim{{TaskID: "task-3", OwningPaths: []string{"internal/c/**"}}},
		Config:       cfgAdv,
	})
	if err != nil || !repAdv.Passed || !repAdv.EscalateArchitectureLens {
		t.Fatalf("expected advisory pass + escalation, got %+v err=%v", repAdv, err)
	}
	if len(repAdv.OwningPaths.UnlockedOutOfScopeFiles) != 1 || len(repAdv.OutOfScopeCallouts) == 0 {
		t.Fatalf("unexpected out-of-scope details: %+v", repAdv.OwningPaths)
	}
}

func TestStep1_HybridOwningPathsStrictMode(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a.go": "package a\n",
		"pkg/b/b.go": "package b\n",
	})
	headSHA := commitTestChanges(t, dir, "feat: cross package", map[string]string{
		"pkg/a/a.go": "package a\n\nfunc A() {}\n",
		"pkg/b/b.go": "package b\n\nfunc B() {}\n",
	})

	cfgStrict := testRepoConfig()
	cfgStrict.Quality.OwningPathsEnforcement = "strict"
	repStrict, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, OwningPaths: []string{"pkg/a/**"}, Config: cfgStrict,
	})
	if err != nil || repStrict.Verdict != VerdictDeterministicGate || repStrict.FailureCode != "gate_owning_paths_out_of_scope" {
		t.Fatalf("expected strict out-of-scope failure, got %+v err=%v", repStrict, err)
	}
}

func TestStep2_ProtectedPathsEnforcementAndBypass(t *testing.T) {
	t.Parallel()

	paths := []string{
		".github/workflows/ci.yml",
		".golangci.yml",
		".arch-lint.yml",
		".semgrep/rules.yml",
		"AGENTS.md",
		"skills/foo/SKILL.md",
		"Makefile",
		"Dockerfile",
		".env.local",
		"crates/foo/build.rs",
		"deploy/prod.yaml",
	}
	for _, p := range paths {
		dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
		headSHA := commitTestChanges(t, dir, "chore: modify protected", map[string]string{p: "# modified\n"})
		cfg := testRepoConfig()
		cfg.Quality.ProtectedPaths = append(cfg.Quality.ProtectedPaths, "deploy/**")

		rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
			RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: cfg,
		})
		if err != nil || rep.Verdict != VerdictTerminalPolicy || rep.FailureCode != "gate_protected_path_violation" {
			t.Fatalf("path %q: expected terminal_policy gate_protected_path_violation, got %+v err=%v", p, rep, err)
		}

		repAllow, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
			RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, HasAllowGateChange: true, Config: cfg,
		})
		if err != nil || !repAllow.Passed {
			t.Fatalf("path %q: expected pass with HasAllowGateChange, got %+v err=%v", p, repAllow, err)
		}
	}
}

func TestStep2_CheckGoModGuardAllDirectiveForms(t *testing.T) {
	t.Parallel()

	baseMod := []byte("module example.com/app\n\ngo 1.27.5\n\nrequire (\n\texample.com/dep v1.0.0\n)\n")
	reqUpdate := []byte("module example.com/app\n\ngo 1.27.5\n\nrequire (\n\texample.com/dep v1.1.0\n\texample.com/newdep v0.2.0\n)\n")
	if err := CheckGoModGuard("go.mod", baseMod, reqUpdate); err != nil {
		t.Fatalf("expected regular require edit to pass, got %v", err)
	}

	baseWithReplace := append(slicesCloneBytes(baseMod), []byte("\nreplace example.com/dep => ../dep\n")...)
	headWithReplaceAndReq := append(slicesCloneBytes(reqUpdate), []byte("\nreplace (\n\texample.com/dep => ../dep\n)\n")...)
	if err := CheckGoModGuard("go.mod", baseWithReplace, headWithReplaceAndReq); err != nil {
		t.Fatalf("expected untouched replace block to pass, got %v", err)
	}

	blockedCases := []struct {
		name string
		head string
	}{
		{"single_line_replace", string(baseMod) + "\nreplace example.com/dep => ../evil\n"},
		{"block_replace", string(baseMod) + "\nreplace (\n\texample.com/dep v1.0.0 => example.com/evil v1.0.0\n)\n"},
		{"single_line_exclude", string(baseMod) + "\nexclude example.com/dep v1.0.0\n"},
		{"block_exclude", string(baseMod) + "\nexclude (\n\texample.com/dep v1.0.0\n)\n"},
		{"single_line_tool", string(baseMod) + "\ntool example.com/cmd/mytool\n"},
		{"block_tool", string(baseMod) + "\ntool (\n\texample.com/cmd/mytool\n)\n"},
		{"toolchain_directive", string(baseMod) + "\ntoolchain go1.27.5\n"},
		{"malformed_gomod", "module example.com/app\nreplace (\n"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := CheckGoModGuard("go.mod", baseMod, []byte(tc.head)); err == nil {
				t.Fatalf("%s: expected CheckGoModGuard to fail", tc.name)
			}
		})
	}
}

func TestStep2_GoModGuardInPipeline(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
	headReq := commitTestChanges(t, dir, "chore: add dep", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n\nrequire example.com/pkg v1.0.0\n",
	})
	repAllow, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headReq, Config: testRepoConfig(),
	})
	if err != nil || !repAllow.Passed {
		t.Fatalf("expected require update to pass, got %+v err=%v", repAllow, err)
	}

	headReplace := commitTestChanges(t, dir, "chore: sneak replace", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n\nreplace example.com/pkg => ../local\n",
	})
	repBlock, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headReplace, Config: testRepoConfig(),
	})
	if err != nil || repBlock.Verdict != VerdictTerminalPolicy || repBlock.FailureCode != "gate_guarded_manifest_violation" {
		t.Fatalf("expected terminal_policy for go.mod replace, got %+v err=%v", repBlock, err)
	}

	repBypass, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headReplace, HasAllowGateChange: true, Config: testRepoConfig(),
	})
	if err != nil || !repBypass.Passed {
		t.Fatalf("expected pass with HasAllowGateChange, got %+v err=%v", repBypass, err)
	}
}

func TestStep3_DependabotDependencyOnlyGuard(t *testing.T) {
	t.Parallel()

	allowed := []string{
		"go.mod", "go.sum", "sub/package.json", "package-lock.json",
		"pnpm-lock.yaml", "yarn.lock", "pyproject.toml", "poetry.lock",
		"uv.lock", "Cargo.toml", "Cargo.lock",
	}
	for i, f := range allowed {
		baseContent := fmt.Sprintf("# base %d\n", i)
		headContent := fmt.Sprintf("# bump %d\n", i)
		if f == "go.mod" {
			baseContent = "module example.com/app\n\ngo 1.27.5\n\nrequire example.com/x v1.0.0\n"
			headContent = "module example.com/app\n\ngo 1.27.5\n\nrequire example.com/x v1.1.0\n"
		}
		dir, baseSHA := initTestRepo(t, map[string]string{f: baseContent})
		headSHA := commitTestChanges(t, dir, "chore(deps): bump", map[string]string{f: headContent})
		rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
			RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, IsDependabotIntake: true, Config: testRepoConfig(),
		})
		if err != nil || !rep.Passed {
			t.Fatalf("manifest %q: expected pass, got %+v err=%v", f, rep, err)
		}
	}

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n",
		"app.go": "package main\n",
	})
	headBad := commitTestChanges(t, dir, "chore(deps): bump + code", map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n\nrequire example.com/x v1.0.0\n",
		"app.go": "package main\n\nfunc main() {}\n",
	})
	repBad, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headBad, IsDependabotIntake: true, Config: testRepoConfig(),
	})
	if err != nil || repBad.Verdict != VerdictTerminalPolicy || repBad.FailureCode != "gate_dependabot_non_manifest_edit" {
		t.Fatalf("expected gate_dependabot_non_manifest_edit, got %+v err=%v", repBad, err)
	}
}

func slicesCloneBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
