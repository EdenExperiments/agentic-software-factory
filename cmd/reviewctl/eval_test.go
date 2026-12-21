package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvalCmd_FakeAdapterPassesAllGoldenCases(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"eval",
		"--writer",
		"--adapter", "fake",
		"--format", "json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected eval exit 0, got %d\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}

	var report EvalBaseline
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode eval report: %v", err)
	}
	if report.DefaultMode != "form" {
		t.Fatalf("expected default mode 'form', got %q", report.DefaultMode)
	}
	if report.SmokeResults.TotalCases < 5 {
		t.Fatalf("expected >= 5 golden cases, got %d", report.SmokeResults.TotalCases)
	}
	if report.SmokeResults.PassedCases != report.SmokeResults.TotalCases {
		t.Fatalf("expected 100%% fake smoke pass, got %d/%d (%+v)",
			report.SmokeResults.PassedCases, report.SmokeResults.TotalCases, report.Cases)
	}
	if report.SmokeResults.PassAt1 != 1.0 {
		t.Fatalf("expected pass@1 = 1.0, got %.3f", report.SmokeResults.PassAt1)
	}
	if report.SmokeResults.ReviewerRecall != 1.0 {
		t.Fatalf("expected reviewer recall = 1.0, got %.3f", report.SmokeResults.ReviewerRecall)
	}
	if report.SmokeResults.FalsePositiveCount != 0 {
		t.Fatalf("expected 0 false positives, got %d", report.SmokeResults.FalsePositiveCount)
	}
	if report.LiveLLMBaseline.Status != "pending_live_api_key" || report.LiveLLMBaseline.PassAt1 != nil {
		t.Fatalf("live baseline must remain pending without fabricating numbers: %+v", report.LiveLLMBaseline)
	}
}

func TestEvalCmd_BaselineNonRegressionAndRegressionDetection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.json")

	// Save passing baseline.
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{
		"eval", "--writer", "--adapter", "fake", "--out", baselinePath,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("seed baseline failed: %d stderr=%s", code, stderr.String())
	}

	// Same run passes non-regression check.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{
		"eval", "--writer", "--adapter", "fake", "--baseline", baselinePath, "--format", "markdown",
	}, &stdout, &stderr); code != 0 {
		t.Fatalf("expected baseline match pass, got %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "pending_live_api_key") {
		t.Fatalf("expected markdown report to show pending_live_api_key, got %s", stdout.String())
	}

	// Inject a regression directly into compareAgainstBaseline.
	regressed := EvalBaseline{
		SmokeResults: EvalMetrics{
			TotalCases:         5,
			PassedCases:        4,
			PassAt1:            0.8,
			ReviewerRecall:     0.8,
			FalsePositiveCount: 1,
		},
	}
	if err := compareAgainstBaseline(baselinePath, regressed); err == nil {
		t.Fatal("expected compareAgainstBaseline to fail on injected regression")
	}

	// Inject a failing golden case via --cases to verify CLI exits non-zero.
	badDir := filepath.Join(dir, "bad_cases")
	if err := os.MkdirAll(badDir, 0o750); err != nil {
		t.Fatal(err)
	}
	badCase := `id: bad-case-01
title: "Injected regression"
split: held_out
mode: lightweight
change_label: "change:fix"
source_commit: "0000000000000000000000000000000000000001"
base_sha: "0000000000000000000000000000000000000000"
issue_contract:
  title: "bad"
  labels: ["change:fix"]
  body: "Simple fix"
workspace_files:
  a.go: "package a\n"
expected_checks:
  - name: missing-symbol
    kind: must_contain
    file: a.go
    pattern: "DoesNotExist"
`
	if err := os.WriteFile(filepath.Join(badDir, "bad.yaml"), []byte(badCase), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{
		"eval", "--writer", "--adapter", "fake", "--cases", badDir, "--baseline", baselinePath,
	}, &stdout, &stderr); code == 0 {
		t.Fatal("expected non-zero exit when injected case regresses against baseline")
	}
}

func TestEvalCmd_LiveAdapterWithoutCredentialsFailsCleanly(t *testing.T) {
	// Ensure no provider keys are visible for this subtest.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"eval", "--writer", "--adapter", "live"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("expected live adapter without API keys to fail cleanly")
	}
	if !strings.Contains(stderr.String(), "no LLM provider credentials") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}
