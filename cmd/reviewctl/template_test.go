package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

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
		"TODO: pin 40-char SHA",
		"os.OpenRoot",
		"head.sha",
		"pr_number",
		"ANTHROPIC_API_KEY",
	}
	for _, want := range required {
		if !strings.Contains(body, want) {
			t.Errorf("workflow_run template missing required safety element %q", want)
		}
	}

	// Ensure no active YAML trigger uses pull_request_target (mentions in comments are fine).
	for i, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "pull_request_target") {
			t.Errorf("line %d must not use pull_request_target trigger: %s", i+1, line)
		}
		if strings.Contains(trimmed, "github.event.pull_request.head.sha") && strings.Contains(trimmed, "ref:") {
			t.Errorf("line %d must not check out untrusted PR head ref: %s", i+1, line)
		}
	}

	// Confirm secret is NOT passed to download-artifact or verify_pr steps.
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
