package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

func TestReviewCmd_DryRunJSONAndOutFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	diffFile := filepath.Join(dir, "sample.diff")
	diffContent := `diff --git a/internal/auth/token.go b/internal/auth/token.go
--- a/internal/auth/token.go
+++ b/internal/auth/token.go
@@ -1,2 +1,2 @@
-	return bytes.Equal(a, b)
+	return hmac.Equal(a, b)
`
	if err := os.WriteFile(diffFile, []byte(diffContent), 0o600); err != nil {
		t.Fatalf("write diff: %v", err)
	}
	outFile := filepath.Join(dir, "out", "verdict.json")

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"review",
		"--repo-dir", dir,
		"--repo", "org/sample",
		"--pr", "42",
		"--head", "abc1234",
		"--diff", diffFile,
		"--dry-run",
		"--format", "json",
		"--out", outFile,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", code, stderr.String())
	}

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read verdict outFile: %v", err)
	}
	verdict, err := reviewengine.DecodeReviewVerdict(raw)
	if err != nil {
		t.Fatalf("DecodeReviewVerdict: %v\nraw=%s", err, string(raw))
	}
	if verdict.IdempotencyKey != "org/sample#42@abc1234:r1" {
		t.Fatalf("unexpected idempotency_key: %q", verdict.IdempotencyKey)
	}
	if verdict.Decision != reviewengine.DecisionApprove {
		t.Fatalf("expected dry-run approve, got %q", verdict.Decision)
	}
	if len(verdict.LensesRun) == 0 {
		t.Fatal("expected deterministic lenses to be selected")
	}
}

func TestReviewCmd_MarkdownAndGitRange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(
			t.Context(),
			"git",
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.symlinks=false",
			"-c", "core.fsmonitor=false",
		)
		cmd.Args = append(cmd.Args, "-C", dir)
		cmd.Args = append(cmd.Args, args...)
		cmd.Env = agentruntime.HardenedGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-q", "-m", "add main")

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"review",
		"--repo-dir", dir,
		"--repo", "org/sample",
		"--issue", "7",
		"--base", "HEAD~1",
		"--head", "HEAD",
		"--dry-run",
		"--format", "markdown",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "factory-review") && !strings.Contains(stdout.String(), "Review") {
		t.Fatalf("expected markdown review output, got: %s", stdout.String())
	}
}

func TestReviewCmd_FlagValidation(t *testing.T) {
	t.Parallel()
	cases := [][]string{
		{"unknown-cmd"},
		{"review", "--format", "xml"},
		{"review", "--mode", "docker"},
		{"review", "--max-cost-usd", "0"},
		{"review", "--pr", "0", "--issue", "0"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := runCLI(args, &stdout, &stderr); code != 2 {
			t.Fatalf("args=%v: expected exit 2, got %d stderr=%s", args, code, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version failed: %d %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), reviewctlVersion) {
		t.Fatalf("expected version %s, got %s", reviewctlVersion, stdout.String())
	}

	// Verify verdict JSON marshaling includes schema_version "1".
	var probe struct {
		SchemaVersion string `json:"schema_version"`
	}
	v := executeDryRunReview(buildCLIReviewRequest(reviewOptions{
		repoName: "org/r", prNumber: 1, headRef: "abc",
	}, "abc", "", nil, "", ""))
	b, _ := json.Marshal(v)
	if err := json.Unmarshal(b, &probe); err != nil || probe.SchemaVersion != "1" {
		t.Fatalf("unexpected schema_version: %q err=%v", probe.SchemaVersion, err)
	}
}
