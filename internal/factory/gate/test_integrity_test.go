package gate

import "testing"

func TestStep8_DeletedTestFunctionFailsWithoutTrailer(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": `package a

import "testing"

func TestKeep(t *testing.T) {}

func TestDrop(t *testing.T) {
	t.Fatal("boom")
}
`,
	})
	headSHA := commitTestChanges(t, dir, "refactor: drop test", map[string]string{
		"pkg/a/a_test.go": `package a

import "testing"

func TestKeep(t *testing.T) {}
`,
	})

	rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:refactor", Config: testRepoConfig(),
	})
	if err != nil || rep.Verdict != VerdictDeterministicGate || rep.FailureCode != "gate_test_weakening" {
		t.Fatalf("expected gate_test_weakening, got %+v err=%v", rep, err)
	}
	if len(rep.TestIntegrity.DeletedTests) != 1 || rep.TestIntegrity.DeletedTests[0] != "pkg/a/a_test.go:TestDrop" {
		t.Fatalf("unexpected DeletedTests: %+v", rep.TestIntegrity.DeletedTests)
	}
}

func TestStep8_AddedSkipCallsFailWithoutTrailer(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		file    string
		content string
	}{
		{"go_t_skip", "pkg/a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"flaky\")\n}\n"},
		{"go_t_skipf", "pkg/a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Skipf(\"reason %s\", \"x\")\n}\n"},
		{"go_t_skipnow", "pkg/a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.SkipNow()\n}\n"},
		{"js_dot_skip", "web/app.test.ts", "it.skip('works', () => { expect(1).toBe(1); });\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA := initTestRepo(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27.5\n"})
			headSHA := commitTestChanges(t, dir, "test: skip", map[string]string{tc.file: tc.content})
			rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
				RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:feat", Config: testRepoConfig(),
			})
			if err != nil || rep.Verdict != VerdictDeterministicGate || rep.FailureCode != "gate_test_weakening" {
				t.Fatalf("expected gate_test_weakening, got %+v err=%v", rep, err)
			}
			if len(rep.TestIntegrity.AddedSkips) != 1 {
				t.Fatalf("expected 1 added skip, got %+v", rep.TestIntegrity.AddedSkips)
			}
		})
	}
}

func TestStep8_DeletedAssertionFailsWithoutTrailer(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": `package a

import "testing"

func TestCheck(t *testing.T) {
	got := 1
	if got != 1 {
		t.Fatalf("got %d, want 1", got)
	}
}
`,
	})
	headSHA := commitTestChanges(t, dir, "test: weaken check", map[string]string{
		"pkg/a/a_test.go": `package a

import "testing"

func TestCheck(t *testing.T) {
	got := 1
	_ = got
}
`,
	})
	rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, ChangeLabel: "change:feat", Config: testRepoConfig(),
	})
	if err != nil || rep.Verdict != VerdictDeterministicGate || rep.FailureCode != "gate_test_weakening" {
		t.Fatalf("expected gate_test_weakening, got %+v err=%v", rep, err)
	}
	if len(rep.TestIntegrity.DeletedAssertions) != 1 {
		t.Fatalf("expected 1 deleted assertion, got %+v", rep.TestIntegrity.DeletedAssertions)
	}
}

func TestStep8_ChangeFixModifiedAssertionRequiresTrailer(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": `package a

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatalf("old assertion")
	}
}
`,
	})
	headMod := commitTestChanges(t, dir, "fix: alter existing assertion", map[string]string{
		"pkg/a/a_test.go": `package a

import "testing"

func TestExisting(t *testing.T) {
	if 2 != 2 {
		t.Fatalf("rewritten assertion")
	}
}
`,
	})

	repFeat, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headMod, ChangeLabel: "change:feat", Config: testRepoConfig(),
	})
	if err != nil || !repFeat.Passed || repFeat.EscalateTestIntegrityLens {
		t.Fatalf("expected change:feat assertion rewrite to pass, got %+v err=%v", repFeat, err)
	}

	rFix := newFakeGateRunner()
	rFix.onStep("red_to_green_run", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 1}, nil
	})
	repFixFail, err := NewPipeline(rFix).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headMod, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || repFixFail.Verdict != VerdictDeterministicGate || len(repFixFail.TestIntegrity.ModifiedAssertionsOnFix) == 0 {
		t.Fatalf("expected change:fix assertion modification failure, got %+v err=%v", repFixFail, err)
	}

	headBlank := commitTestChanges(t, dir, "fix: update assertion\n\nFactory-Test-Change:   ", map[string]string{
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestExisting(t *testing.T) {\n\tif 3 != 3 {\n\t\tt.Fatalf(\"rewritten again\")\n\t}\n}\n",
	})
	repBlank, err := NewPipeline(rFix).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headBlank, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || repBlank.Verdict != VerdictDeterministicGate {
		t.Fatalf("expected blank trailer to fail, got %+v err=%v", repBlank, err)
	}
}

func TestStep8_ChangeFixJustifiedTrailerAndPureAddition(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": `package a

import "testing"

func TestExisting(t *testing.T) {
	if 1 != 1 {
		t.Fatalf("old assertion")
	}
}
`,
	})
	rFix := newFakeGateRunner()
	rFix.onStep("red_to_green_run", func(GateCommandSpec) (GateCommandResult, error) {
		return GateCommandResult{ExitCode: 1}, nil
	})

	headJustified := commitTestChanges(
		t, dir,
		"fix: align test expectation with RFC spec\n\nFactory-Test-Change: Prior assertion checked buggy pre-fix behavior",
		map[string]string{
			"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestExisting(t *testing.T) {\n\tif 4 != 4 {\n\t\tt.Fatalf(\"RFC-aligned assertion\")\n\t}\n}\n",
		},
	)
	repPass, err := NewPipeline(rFix).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headJustified, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || !repPass.Passed || !repPass.EscalateTestIntegrityLens || !repPass.TestIntegrity.HasJustificationTrailer || len(repPass.TestChangeCallouts) == 0 {
		t.Fatalf("expected justified test change pass+escalation, got %+v err=%v", repPass, err)
	}

	dir2, base2 := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif 1 != 1 {\n\t\tt.Fatal(\"old\")\n\t}\n}\n",
	})
	headAdd := commitTestChanges(t, dir2, "fix: add regression test", map[string]string{
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif 1 != 1 {\n\t\tt.Fatal(\"old\")\n\t}\n}\n\nfunc TestRegression(t *testing.T) {\n\tif 2 != 2 {\n\t\tt.Fatal(\"regression\")\n\t}\n}\n",
	})
	repAdd, err := NewPipeline(rFix).Run(t.Context(), GateRequest{
		RepoDir: dir2, BaseSHA: base2, HeadSHA: headAdd, ChangeLabel: "change:fix", Config: testRepoConfig(),
	})
	if err != nil || !repAdd.Passed || repAdd.EscalateTestIntegrityLens {
		t.Fatalf("expected pure regression test addition to pass cleanly, got %+v err=%v", repAdd, err)
	}
}

func TestStep8_DisabledTestWeakeningSkips(t *testing.T) {
	t.Parallel()

	dir, baseSHA := initTestRepo(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27.5\n",
		"pkg/a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestDrop(t *testing.T) {}\n",
	})
	headSHA := commitTestChanges(t, dir, "test: drop", map[string]string{}, "pkg/a/a_test.go")

	cfg := testRepoConfig()
	cfg.Quality.DisallowTestWeakening = false
	rep, err := NewPipeline(newFakeGateRunner()).Run(t.Context(), GateRequest{
		RepoDir: dir, BaseSHA: baseSHA, HeadSHA: headSHA, Config: cfg,
	})
	if err != nil || !rep.Passed {
		t.Fatalf("expected skip & pass when disallow_test_weakening=false, got %+v err=%v", rep, err)
	}
}
