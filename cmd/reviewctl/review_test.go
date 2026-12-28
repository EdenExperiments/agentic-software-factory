package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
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
		{"review", "--model", "../escape/model"},
		{"review", "--model", "bad model"},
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
	}, config.DefaultRepoConfig(), "abc", "", nil, "", ""))
	b, _ := json.Marshal(v)
	if err := json.Unmarshal(b, &probe); err != nil || probe.SchemaVersion != "1" {
		t.Fatalf("unexpected schema_version: %q err=%v", probe.SchemaVersion, err)
	}
}

func TestReviewCmd_ConfigParityModelOverrideOpenRouterAndOllama(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil || os.WriteFile(p, []byte(content), 0o600) != nil {
			t.Fatalf("write %s failed", rel)
		}
		return p
	}
	mustWrite(filepath.Join("pkg", "billing.go"), "package billing\nfunc Div(a, b int) int { return a / b }\n")
	diffFile := mustWrite("billing.diff", "diff --git a/pkg/billing.go b/pkg/billing.go\n--- a/pkg/billing.go\n+++ b/pkg/billing.go\n@@ -1,2 +1,2 @@\n package billing\n-func Div(a, b int) int { return 0 }\n+func Div(a, b int) int { return a / b }\n")
	cfgFile := mustWrite("custom-factory.yml", "x-team: payments\nversion: 1\nreview:\n  send_back:\n    level: medium\n  concerns:\n    - name: billing\n      paths: [\"pkg/billing.go\"]\n      min_severity: critical\n")
	runRev := func(extra ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		return runCLI(append([]string{"review", "--repo-dir", dir, "--repo", "org/pay", "--diff", diffFile}, extra...), &out, &errBuf), out.String(), errBuf.String()
	}

	// 1. Dry-run honors --config concerns (critical tier) and top-level ^x- extension.
	if code, out, errOut := runRev("--pr", "11", "--head", "deadbeef", "--config", cfgFile, "--model", "frontier", "--dry-run"); code != 0 {
		t.Fatalf("dry-run --config failed (code=%d): %s", code, errOut)
	} else if v, err := reviewengine.DecodeReviewVerdict([]byte(out)); err != nil || v.Risk.Tier != reviewengine.RiskTierCritical {
		t.Fatalf("expected critical risk tier from --config, got v=%+v err=%v", v, err)
	}

	// 2. Malformed explicit --config and malformed auto-discovered factory.yml fail closed.
	badCfg := mustWrite("bad.yml", "version: 1\nunknown_field: 1\n")
	if code, _, _ := runRev("--config", badCfg, "--dry-run"); code != 1 {
		t.Fatalf("expected exit 1 for bad --config, got %d", code)
	}
	mustWrite("factory.yml", "version: 1\nbad_key: true\n")
	if code, _, _ := runRev("--dry-run"); code != 1 {
		t.Fatalf("expected exit 1 for bad auto-discovered factory.yml, got %d", code)
	}

	// 3. Live mock upstream tests keyless local_ollama (zero API keys/auth header) + OpenRouter.
	var mu sync.Mutex
	var seenModels, seenAuths []string
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(b, &reqBody)
		mu.Lock()
		m, _ := reqBody["model"].(string)
		seenModels, seenAuths = append(seenModels, m), append(seenAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		payload := `{"findings":[{"id":"F-1","finding_type":"defect","fingerprint":"div-zero:pkg/billing.go","lens":"correctness","severity":"medium","file":"pkg/billing.go","line":2,"title":"Div by zero","evidence":"unchecked b","evidence_quote":"func Div(a, b int) int { return a / b }","suggested_fix":"check b == 0"}]}`
		chunk, _ := json.Marshal(map[string]any{"model": "m", "choices": []map[string]any{{"delta": map[string]any{"content": payload}, "finish_reason": "stop"}}})
		_, _ = io.WriteString(w, "data: "+string(chunk)+"\n\ndata: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":30}}\n\ndata: [DONE]\n\n")
	}))
	defer mockSrv.Close()

	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY", "OLLAMA_BASE_URL", "VLLM_BASE_URL"} {
		t.Setenv(k, "")
	}
	if code, out, errOut := runRev("--pr", "5", "--head", "abc999", "--config", cfgFile, "--model", "local_ollama/qwen2.5-coder:32b", "--upstream-url", mockSrv.URL+"/v1"); code != 0 {
		t.Fatalf("local_ollama review failed (code=%d): %s", code, errOut)
	} else if v, err := reviewengine.DecodeReviewVerdict([]byte(out)); err != nil || v.Decision != reviewengine.DecisionSendBack {
		t.Fatalf("expected send_back from /factory.yml send_back.level=medium, got %+v err=%v", v, err)
	}
	mu.Lock()
	if len(seenModels) == 0 || seenModels[0] != "qwen2.5-coder:32b" || seenAuths[0] != "" {
		t.Fatalf("unexpected local_ollama request: models=%v auths=%v", seenModels, seenAuths)
	}
	seenModels, seenAuths = nil, nil
	mu.Unlock()

	orKey := "dummy_or_key"
	t.Setenv("OPENROUTER_API_KEY", orKey)
	if code, _, errOut := runRev("--pr", "6", "--head", "def888", "--config", cfgFile, "--model", "openrouter/anthropic/claude-sonnet-4-6", "--upstream-url", mockSrv.URL+"/api/v1"); code != 0 {
		t.Fatalf("openrouter review failed (code=%d): %s", code, errOut)
	}
	mu.Lock()
	if len(seenModels) == 0 || seenModels[0] != "anthropic/claude-sonnet-4-6" || seenAuths[0] != "Bearer "+orKey {
		t.Fatalf("unexpected openrouter request: models=%v auths=%v", seenModels, seenAuths)
	}
	mu.Unlock()
	if criticCfg, err := config.ParseRepoConfig([]byte("version: 1\nexecution:\n  lanes:\n    critic:\n      adapter: llm_direct\n      model: frontier\n      timeout: 5m\n")); err != nil {
		t.Fatalf("ParseRepoConfig critic: %v", err)
	} else {
		req := buildCLIReviewRequest(reviewOptions{repoName: "org/pay", prNumber: 7, headRef: "abc"}, criticCfg, "abc", "", nil, "", "")
		if got, same := reviewengine.ResolveCriticModel(req.WriterModel, req.CriticModel, req.CriticAltModel, map[string]bool{"anthropic": true, "openai": true}); got != "anthropic/claude-opus-4-6" || !same {
			t.Fatalf("expected explicit same-family critic anthropic/claude-opus-4-6, got (%q,%v)", got, same)
		}
	}
}
