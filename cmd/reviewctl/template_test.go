package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var pinnedActionRefPattern = regexp.MustCompile(`^uses:\s+[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@([0-9a-f]{40})(\s+#.*)?$`)

func TestTemplateCmd_ForkSafeWorkflowRunInvariants(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"template"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", code, stderr.String())
	}
	body := stdout.String()

	// Must parse cleanly as YAML.
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("embedded workflow template is invalid YAML: %v", err)
	}

	// Must trigger on workflow_run (never pull_request_target executing untrusted code).
	required := []string{
		"workflow_run:",
		"permissions: {}",
		"contents: read",
		"pull-requests: write",
		"checks: write",
		"persist-credentials: false",
		"github.event.repository.default_branch",
		"go install \"github.com/EdenExperiments/agentic-software-factory/cmd/reviewctl@",
		"/tmp/bin/reviewctl review",
		"os.OpenRoot",
		"head.sha",
		"pr_number",
		"ANTHROPIC_API_KEY",
	}
	forbidden := []string{
		"0000000000000000000000000000000000000000",
		"TODO: pin 40-char SHA",
		"go run ./cmd/reviewctl",
	}
	assertTemplateSubstrings(t, body, required, forbidden)
	assertPinnedActionsAndSafeTriggers(t, body)
	assertSecretScopedToReviewStep(t, body)
}

func assertTemplateSubstrings(t *testing.T, body string, required, forbidden []string) {
	t.Helper()
	for _, want := range required {
		if !strings.Contains(body, want) {
			t.Errorf("workflow_run template missing required safety element %q", want)
		}
	}
	for _, bad := range forbidden {
		if strings.Contains(body, bad) {
			t.Errorf("workflow_run template must not contain %q", bad)
		}
	}
}

func assertPinnedActionRef(t *testing.T, lineNum int, line string) bool {
	t.Helper()
	m := pinnedActionRefPattern.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		t.Errorf("line %d action ref must be pinned to a 40-char commit SHA: %s", lineNum, line)
		return false
	}
	if strings.Trim(m[1], "0") == "" {
		t.Errorf("line %d action ref must not use a zero placeholder SHA: %s", lineNum, line)
		return false
	}
	return true
}

func assertPinnedActionsAndSafeTriggers(t *testing.T, body string) {
	t.Helper()
	// Ensure every Action uses: ref is pinned to a real non-zero 40-char commit SHA,
	// and no active YAML trigger uses pull_request_target (mentions in comments are fine).
	pinnedActions := 0
	for i, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "uses:") && assertPinnedActionRef(t, i+1, line) {
			pinnedActions++
		}
		if strings.Contains(trimmed, "pull_request_target") {
			t.Errorf("line %d must not use pull_request_target trigger: %s", i+1, line)
		}
		if strings.Contains(trimmed, "github.event.pull_request.head.sha") && strings.Contains(trimmed, "ref:") {
			t.Errorf("line %d must not check out untrusted PR head ref: %s", i+1, line)
		}
	}
	if pinnedActions < 4 {
		t.Fatalf("expected at least 4 pinned GitHub Actions, got %d", pinnedActions)
	}
}

func assertSecretScopedToReviewStep(t *testing.T, body string) {
	t.Helper()
	// Confirm secret is NOT passed to download-artifact, verify_pr, or install steps.
	idxDownload := strings.Index(body, "Download PR metadata artifact")
	idxReview := strings.Index(body, "Run stateless reviewctl review")
	if idxDownload < 0 || idxReview <= idxDownload {
		t.Fatal("expected download step before review step")
	}
	if strings.Contains(body[idxDownload:idxReview], "FACTORY_ANTHROPIC_API_KEY") {
		t.Fatal("LLM API key must be scoped strictly to the reviewctl review step")
	}
}

func TestTemplateCmd_AliasAndOutFile(t *testing.T) {
	t.Parallel()
	outPath := filepath.Join(t.TempDir(), "workflows", "factory-review.yml")
	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"init-workflow", "--out", outPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("init-workflow failed: %d stderr=%s", code, stderr.String())
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read written template: %v", err)
	}
	if !strings.Contains(string(data), "workflow_run:") {
		t.Fatal("written template missing workflow_run trigger")
	}
}
