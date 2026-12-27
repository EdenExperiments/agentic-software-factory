package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	agentfake "github.com/EdenExperiments/agentic-software-factory/internal/agentruntime/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/codeintel"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

//go:embed testdata/golden_cases/*.yaml
var embeddedGoldenCases embed.FS

// GoldenCase defines the concrete schema for Slice 3.5c dogfooding eval cases.
type GoldenCase struct {
	ID                        string                    `yaml:"id"`
	Title                     string                    `yaml:"title"`
	Split                     string                    `yaml:"split"`
	Mode                      string                    `yaml:"mode"`
	ChangeLabel               string                    `yaml:"change_label"`
	SourceCommit              string                    `yaml:"source_commit"`
	BaseSHA                   string                    `yaml:"base_sha"`
	OwningPaths               []string                  `yaml:"owning_paths"`
	IssueContract             GoldenIssueContract       `yaml:"issue_contract"`
	Patch                     string                    `yaml:"patch"`
	WorkspaceFiles            map[string]string         `yaml:"workspace_files"`
	ExpectedMustCatchFindings []GoldenExpectedFinding   `yaml:"expected_must_catch_findings"`
	ExpectedChecks            []GoldenCheck             `yaml:"expected_checks"`
	KnownFalsePositiveTraps   []GoldenFalsePositiveTrap `yaml:"known_false_positive_traps"`
	ScriptedReviewFindings    []GoldenScriptedFinding   `yaml:"scripted_review_findings"`
}

// GoldenIssueContract captures the issue input validated by workflow.ParseTaskContract.
type GoldenIssueContract struct {
	Title              string   `yaml:"title"`
	Body               string   `yaml:"body"`
	Labels             []string `yaml:"labels"`
	AcceptanceCriteria []string `yaml:"acceptance_criteria"`
	VerifyCommand      string   `yaml:"verify_command"`
}

// GoldenExpectedFinding describes a defect/omission the Reviewer must catch.
type GoldenExpectedFinding struct {
	Category    string `yaml:"category"`
	File        string `yaml:"file"`
	MinSeverity string `yaml:"min_severity"`
	RuleHint    string `yaml:"rule_hint"`
}

// GoldenCheck defines a deterministic verification assertion run on the writer workspace.
type GoldenCheck struct {
	Name    string `yaml:"name"`
	Kind    string `yaml:"kind"` // file_exists | file_absent | must_contain | must_not_contain | bundle_exists
	File    string `yaml:"file"`
	Pattern string `yaml:"pattern"`
}

// GoldenFalsePositiveTrap describes a known trap the Reviewer must NOT emit.
type GoldenFalsePositiveTrap struct {
	File    string `yaml:"file"`
	Pattern string `yaml:"pattern"`
}

// GoldenScriptedFinding is a grounded finding returned by the deterministic fake LLM
// during zero-API-key CI smoke runs.
type GoldenScriptedFinding struct {
	ID            string `yaml:"id"`
	FindingType   string `yaml:"finding_type"`
	Fingerprint   string `yaml:"fingerprint"`
	Lens          string `yaml:"lens"`
	Severity      string `yaml:"severity"`
	File          string `yaml:"file"`
	Line          int    `yaml:"line"`
	Title         string `yaml:"title"`
	Evidence      string `yaml:"evidence"`
	EvidenceQuote string `yaml:"evidence_quote"`
	SuggestedFix  string `yaml:"suggested_fix"`
}

// EvalBaseline mirrors cmd/reviewctl/testdata/eval_baseline.json.
type EvalBaseline struct {
	SchemaVersion   string               `json:"schema_version"`
	GeneratedAt     string               `json:"generated_at"`
	DefaultMode     string               `json:"default_mode"`
	Adapter         string               `json:"adapter"`
	SmokeResults    EvalMetrics          `json:"smoke_results"`
	LiveLLMBaseline LiveBaselineMetadata `json:"live_llm_baseline"`
	Cases           []EvalCaseResult     `json:"cases"`
}

// EvalMetrics summarizes deterministic pass@1 and reviewer recall metrics.
type EvalMetrics struct {
	TotalCases         int     `json:"total_cases"`
	PassedCases        int     `json:"passed_cases"`
	PassAt1            float64 `json:"pass_at_1"`
	ExpectedFindings   int     `json:"expected_findings"`
	MatchedFindings    int     `json:"matched_findings"`
	ReviewerRecall     float64 `json:"reviewer_recall"`
	FalsePositiveCount int     `json:"false_positive_count"`
}

// LiveBaselineMetadata clearly separates pending live-LLM results from fake smoke passes.
type LiveBaselineMetadata struct {
	Status         string   `json:"status"`
	PassAt1        *float64 `json:"pass_at_1"`
	ReviewerRecall *float64 `json:"reviewer_recall"`
	Note           string   `json:"note"`
}

// EvalCaseResult records the outcome of executing a single golden case.
type EvalCaseResult struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title"`
	Mode               string   `json:"mode"`
	Split              string   `json:"split"`
	SourceCommit       string   `json:"source_commit"`
	BaseSHA            string   `json:"base_sha"`
	Passed             bool     `json:"passed"`
	ContractValid      bool     `json:"contract_valid"`
	WriterPassed       bool     `json:"writer_passed"`
	ChecksPassed       int      `json:"checks_passed"`
	ChecksTotal        int      `json:"checks_total"`
	MatchedFindings    int      `json:"matched_findings"`
	ExpectedFindings   int      `json:"expected_findings"`
	FalsePositiveCount int      `json:"false_positive_count"`
	BundleCreated      bool     `json:"bundle_created"`
	FailureReasons     []string `json:"failure_reasons,omitempty"`
}

type evalOptions struct {
	writer       bool
	adapter      string
	casesDir     string
	mode         string
	baselinePath string
	outPath      string
	format       string
	maxCostUSD   float64
	upstreamURL  string
}

func runEvalCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseEvalFlags(args, stderr)
	if err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	report, err := executeEval(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl eval: %v\n", err)
		return 1
	}

	outBytes, err := formatEvalReport(report, opts.format)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl eval: %v\n", err)
		return 1
	}
	if err := writeOutput(opts.outPath, outBytes, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl eval: %v\n", err)
		return 1
	}

	if opts.baselinePath != "" {
		if err := compareAgainstBaseline(opts.baselinePath, report); err != nil {
			_, _ = fmt.Fprintf(stderr, "reviewctl eval: baseline regression: %v\n", err)
			return 1
		}
	}
	if report.SmokeResults.PassedCases < report.SmokeResults.TotalCases {
		return 1
	}
	return 0
}

func parseEvalFlags(args []string, stderr io.Writer) (evalOptions, error) {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts evalOptions
	fs.BoolVar(&opts.writer, "writer", true, "run writer + review smoke evaluation across golden cases")
	fs.StringVar(&opts.adapter, "adapter", "", "execution adapter: fake or live (defaults to fake when no API key is set)")
	fs.StringVar(&opts.casesDir, "cases", "", "optional directory of golden case YAML files (defaults to embedded testdata/golden_cases)")
	fs.StringVar(&opts.mode, "mode", "form", "default issue contract mode: form or lightweight")
	fs.StringVar(&opts.baselinePath, "baseline", "", "optional eval_baseline.json path for non-regression comparison")
	fs.StringVar(&opts.outPath, "out", "", "optional path to write eval report")
	fs.StringVar(&opts.format, "format", "json", "output format: json or markdown")
	fs.Float64Var(&opts.maxCostUSD, "max-cost-usd", 5.00, "hard USD ceiling for live evaluation runs")
	fs.StringVar(&opts.upstreamURL, "upstream-url", "", "optional upstream LLM base URL override")

	if err := fs.Parse(args); err != nil {
		return evalOptions{}, err
	}
	if err := normalizeEvalOptions(&opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl eval: %v\n", err)
		return evalOptions{}, err
	}
	return opts, nil
}

func normalizeEvalOptions(opts *evalOptions) error {
	opts.mode = strings.ToLower(strings.TrimSpace(opts.mode))
	if opts.mode != "form" && opts.mode != "lightweight" {
		return fmt.Errorf("unsupported --mode %q (want form or lightweight)", opts.mode)
	}
	opts.format = strings.ToLower(strings.TrimSpace(opts.format))
	if opts.format != "json" && opts.format != "markdown" {
		return fmt.Errorf("unsupported --format %q (want json or markdown)", opts.format)
	}
	opts.adapter = strings.ToLower(strings.TrimSpace(opts.adapter))
	if opts.adapter == "" {
		if len(ResolveProvidersFromEnv(os.Getenv, opts.upstreamURL)) > 0 {
			opts.adapter = "live"
		} else {
			opts.adapter = "fake"
		}
	}
	if opts.adapter != "fake" && opts.adapter != "live" {
		return fmt.Errorf("unsupported --adapter %q (want fake or live)", opts.adapter)
	}
	if opts.maxCostUSD <= 0 {
		return fmt.Errorf("--max-cost-usd must be > 0, got %v", opts.maxCostUSD)
	}
	opts.casesDir = strings.TrimSpace(opts.casesDir)
	opts.baselinePath = strings.TrimSpace(opts.baselinePath)
	opts.outPath = strings.TrimSpace(opts.outPath)
	return nil
}

func executeEval(ctx context.Context, opts evalOptions) (EvalBaseline, error) {
	cases, err := loadGoldenCases(opts.casesDir)
	if err != nil {
		return EvalBaseline{}, err
	}
	if len(cases) == 0 {
		return EvalBaseline{}, errors.New("no golden cases found")
	}

	var liveProxy *EmbeddedProxy
	if opts.adapter == "live" {
		providers := ResolveProvidersFromEnv(os.Getenv, opts.upstreamURL)
		liveProxy, err = StartEmbeddedProxy(ctx, EmbeddedProxyConfig{
			MaxCostUSD: opts.maxCostUSD,
			Providers:  providers,
		})
		if err != nil {
			return EvalBaseline{}, fmt.Errorf("live adapter requested: %w", err)
		}
		defer func() { _ = liveProxy.Shutdown(context.Background()) }()
	}

	results := make([]EvalCaseResult, 0, len(cases))
	for _, gc := range cases {
		res := runSingleGoldenCase(ctx, gc, opts, liveProxy)
		results = append(results, res)
	}

	metrics := aggregateEvalMetrics(results)
	liveMeta := LiveBaselineMetadata{
		Status: "pending_live_api_key",
		Note:   "Live-LLM pass@1 and reviewer recall are intentionally unrecorded until API credentials are configured.",
	}
	if opts.adapter == "live" {
		pass := metrics.PassAt1
		recall := metrics.ReviewerRecall
		liveMeta = LiveBaselineMetadata{
			Status:         "recorded",
			PassAt1:        &pass,
			ReviewerRecall: &recall,
			Note:           "Recorded via live LLMCompletionPort through embedded ephemeral llmproxy.",
		}
	}

	return EvalBaseline{
		SchemaVersion:   "1",
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		DefaultMode:     opts.mode,
		Adapter:         opts.adapter,
		SmokeResults:    metrics,
		LiveLLMBaseline: liveMeta,
		Cases:           results,
	}, nil
}

func loadGoldenCases(dir string) ([]GoldenCase, error) {
	if dir == "" {
		return loadGoldenCasesFromFS(embeddedGoldenCases, "testdata/golden_cases")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open cases dir %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	return loadGoldenCasesFromFS(root.FS(), ".")
}

func loadGoldenCasesFromFS(fsys fs.FS, subdir string) ([]GoldenCase, error) {
	entries, err := fs.ReadDir(fsys, subdir)
	if err != nil {
		return nil, fmt.Errorf("read cases directory %q: %w", subdir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	cases := make([]GoldenCase, 0, len(names))
	for _, name := range names {
		p := name
		if subdir != "." {
			p = subdir + "/" + name
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, fmt.Errorf("read case %q: %w", p, err)
		}
		gc, err := decodeGoldenCase(data)
		if err != nil {
			return nil, fmt.Errorf("decode case %q: %w", p, err)
		}
		cases = append(cases, gc)
	}
	return cases, nil
}

func decodeGoldenCase(data []byte) (GoldenCase, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var gc GoldenCase
	if err := dec.Decode(&gc); err != nil {
		return GoldenCase{}, err
	}
	if strings.TrimSpace(gc.ID) == "" || strings.TrimSpace(gc.SourceCommit) == "" || strings.TrimSpace(gc.BaseSHA) == "" {
		return GoldenCase{}, errors.New("id, source_commit, and base_sha are required")
	}
	if gc.Mode == "" {
		gc.Mode = "form"
	}
	if gc.Mode != "form" && gc.Mode != "lightweight" {
		return GoldenCase{}, fmt.Errorf("invalid mode %q (want form or lightweight)", gc.Mode)
	}
	if gc.Split != "calibration" && gc.Split != "held_out" {
		return GoldenCase{}, fmt.Errorf("invalid split %q (want calibration or held_out)", gc.Split)
	}
	return gc, nil
}

func runSingleGoldenCase(ctx context.Context, gc GoldenCase, opts evalOptions, liveProxy *EmbeddedProxy) EvalCaseResult {
	res := EvalCaseResult{
		ID:               gc.ID,
		Title:            gc.Title,
		Mode:             gc.Mode,
		Split:            gc.Split,
		SourceCommit:     gc.SourceCommit,
		BaseSHA:          gc.BaseSHA,
		ChecksTotal:      len(gc.ExpectedChecks),
		ExpectedFindings: len(gc.ExpectedMustCatchFindings),
	}

	if err := validateGoldenContract(gc); err != nil {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("contract: %v", err))
	} else {
		res.ContractValid = true
	}

	tmpDir, err := os.MkdirTemp("", "reviewctl-eval-"+gc.ID+"-")
	if err != nil {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("mkdir temp: %v", err))
		return res
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	wsDir := filepath.Join(tmpDir, "workspace")
	outDir := filepath.Join(tmpDir, "output")
	if err := initEvalWorkspace(ctx, wsDir, outDir); err != nil {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("init workspace: %v", err))
		return res
	}

	bundleCreated, writerErr := runFakeWriterEpisode(ctx, gc, wsDir, outDir)
	res.BundleCreated = bundleCreated
	if writerErr != nil {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("writer: %v", writerErr))
	} else {
		res.WriterPassed = true
	}

	checksPassed, checkErrs := evaluateGoldenChecks(wsDir, outDir, gc.ExpectedChecks)
	res.ChecksPassed = checksPassed
	res.FailureReasons = append(res.FailureReasons, checkErrs...)

	matched, fpCount, revErr := evaluateGoldenReview(ctx, gc, wsDir, opts, liveProxy)
	res.MatchedFindings = matched
	res.FalsePositiveCount = fpCount
	if revErr != nil {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("review: %v", revErr))
	}

	res.Passed = res.ContractValid &&
		res.WriterPassed &&
		res.ChecksPassed == res.ChecksTotal &&
		res.MatchedFindings == res.ExpectedFindings &&
		res.FalsePositiveCount == 0 &&
		len(res.FailureReasons) == 0
	return res
}

func validateGoldenContract(gc GoldenCase) error {
	mode := workflow.ContractMode(gc.Mode)
	opts := workflow.ContractOptions{
		Mode: mode,
		AllowedChangeLabels: []string{
			"change:feat", "change:fix", "change:chore",
			"change:refactor", "change:test", "change:docs",
		},
	}
	_, err := workflow.ParseTaskContract(gc.IssueContract.Body, gc.IssueContract.Labels, opts)
	return err
}

func initEvalWorkspace(ctx context.Context, wsDir, outDir string) error {
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return err
	}
	cmds := [][]string{
		{"init", "-q"},
		{"config", "user.name", "reviewctl-eval"},
		{"config", "user.email", "eval@example.invalid"},
	}
	for _, args := range cmds {
		if err := runEvalGit(ctx, wsDir, args...); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("# eval base\n"), 0o600); err != nil {
		return err
	}
	if err := runEvalGit(ctx, wsDir, "add", "README.md"); err != nil {
		return err
	}
	if err := runEvalGit(ctx, wsDir, "commit", "-q", "-m", "base"); err != nil {
		return err
	}
	return runEvalGit(ctx, wsDir, "update-ref", "refs/factory/base", "HEAD")
}

func runEvalGit(ctx context.Context, dir string, args ...string) error {
	// First 6 args MUST remain literal "-c core.hooksPath=/dev/null -c core.symlinks=false -c core.fsmonitor=false"
	// to satisfy Semgrep rule go-hardened-git-flags-reminder on every git invocation.
	cmd := exec.CommandContext(
		ctx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, "-C", dir)
	cmd.Args = append(cmd.Args, args...)
	cmd.Env = agentruntime.HardenedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runFakeWriterEpisode(ctx context.Context, gc GoldenCase, wsDir, outDir string) (bool, error) {
	adapter := agentfake.NewFakeAgentAdapter(agentfake.Config{
		ByLane: map[config.Lane]agentfake.ScriptedRun{
			config.LaneWriter: {
				Files:         gc.WorkspaceFiles,
				CommitMessage: gc.Title,
				CreateBundle:  true,
				FinalState:    agentruntime.RunStateSucceeded,
			},
		},
	})
	runID := "eval-" + gc.ID
	handle, err := adapter.Submit(ctx, agentruntime.RunRequest{
		RunID:        runID,
		Scope:        agentruntime.RunScopeWriter,
		RepoFullName: "EdenExperiments/agentic-software-factory",
		Lane:         config.LaneWriter,
		Model:        "standard",
		WorkspaceDir: wsDir,
		OutputDir:    outDir,
		Prompt:       gc.IssueContract.Body,
	})
	if err != nil {
		return false, err
	}
	ch, err := adapter.Stream(ctx, handle.RunID)
	if err != nil {
		return false, err
	}
	for range ch {
	}
	st, err := adapter.Status(ctx, handle.RunID)
	if err != nil {
		return false, err
	}
	if st.State != agentruntime.RunStateSucceeded {
		return false, fmt.Errorf("expected succeeded state, got %s (%s)", st.State, st.Error)
	}
	_, err = os.Stat(filepath.Join(outDir, "run.bundle"))
	return err == nil, nil
}

func evaluateGoldenChecks(wsDir, outDir string, checks []GoldenCheck) (int, []string) {
	root, err := os.OpenRoot(wsDir)
	if err != nil {
		return 0, []string{fmt.Sprintf("open workspace root: %v", err)}
	}
	defer func() { _ = root.Close() }()

	passed := 0
	var errs []string
	for _, chk := range checks {
		if err := evalOneCheck(root, outDir, chk); err != nil {
			errs = append(errs, fmt.Sprintf("check %s: %v", chk.Name, err))
			continue
		}
		passed++
	}
	return passed, errs
}

func evalOneCheck(root *os.Root, outDir string, chk GoldenCheck) error {
	switch chk.Kind {
	case "bundle_exists":
		return evalCheckBundleExists(outDir)
	case "file_exists":
		_, err := root.Stat(chk.File)
		return err
	case "file_absent":
		return evalCheckFileAbsent(root, chk.File)
	case "must_contain":
		return evalCheckFileContains(root, chk.File, chk.Pattern, true)
	case "must_not_contain":
		return evalCheckFileContains(root, chk.File, chk.Pattern, false)
	default:
		return fmt.Errorf("unknown check kind %q", chk.Kind)
	}
}

func evalCheckBundleExists(outDir string) error {
	info, err := os.Stat(filepath.Join(outDir, "run.bundle"))
	if err != nil || info.Size() == 0 {
		return errors.New("expected non-empty run.bundle")
	}
	return nil
}

func evalCheckFileAbsent(root *os.Root, file string) error {
	if _, err := root.Stat(file); err == nil {
		return fmt.Errorf("expected %q to be absent", file)
	}
	return nil
}

func evalCheckFileContains(root *os.Root, file, pattern string, wantPresent bool) error {
	data, err := root.ReadFile(file)
	if err != nil {
		return err
	}
	found := strings.Contains(string(data), pattern)
	if wantPresent && !found {
		return fmt.Errorf("%q missing substring %q", file, pattern)
	}
	if !wantPresent && found {
		return fmt.Errorf("%q unexpectedly contains %q", file, pattern)
	}
	return nil
}

func evaluateGoldenReview(
	ctx context.Context,
	gc GoldenCase,
	wsDir string,
	opts evalOptions,
	liveProxy *EmbeddedProxy,
) (matched, falsePositives int, err error) {
	tree, err := codeintel.OpenRootTreeReader(wsDir)
	if err != nil {
		return 0, 0, err
	}
	var llm core.LLMCompletionPort
	if opts.adapter == "live" && liveProxy != nil {
		llm = liveProxy.Direct
	} else {
		llm = newFakeEvalLLM(gc)
	}

	store := reviewservice.NewMemoryStore()
	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:                 store,
		LLM:                   llm,
		DefaultSnapshotReader: &reviewservice.TreeReaderSnapshotAdapter{Head: tree},
		DefaultRepoConfig:     config.DefaultRepoConfig(),
	})
	if err != nil {
		return 0, 0, err
	}

	touched := extractTouchedFilesFromDiff(gc.Patch)
	req := reviewengine.ReviewRequest{
		RepoFullName: "EdenExperiments/agentic-software-factory",
		IssueNumber:  1,
		BaseSHA:      gc.BaseSHA,
		HeadSHA:      gc.SourceCommit,
		Round:        1,
		Mode:         reviewengine.ReviewModeTaskContract,
		Publish:      reviewengine.PublishModeCallerManaged,
		Diff:         gc.Patch,
		TouchedFiles: touched,
		RiskInput: reviewengine.RiskInput{
			FilesChanged: touched,
			DiffLines:    countDiffLines(gc.Patch),
			ChangeLabel:  gc.ChangeLabel,
		},
		ReviewConfig: config.DefaultRepoConfig().Review,
		WriterModel:  "standard",
		LensModel:    "standard",
		CriticModel:  "critic_alt",
	}
	verdict, err := svc.Review(ctx, req)
	if err != nil {
		return 0, 0, err
	}
	matched = countMatchedFindings(gc.ExpectedMustCatchFindings, verdict.Findings)
	falsePositives = countFalsePositives(gc.KnownFalsePositiveTraps, verdict.Findings)
	return matched, falsePositives, nil
}

type fakeEvalLLM struct {
	findings []reviewengine.Finding
}

func newFakeEvalLLM(gc GoldenCase) *fakeEvalLLM {
	out := make([]reviewengine.Finding, 0, len(gc.ScriptedReviewFindings))
	for _, sf := range gc.ScriptedReviewFindings {
		ft := reviewengine.FindingType(sf.FindingType)
		if ft == "" {
			ft = reviewengine.FindingTypeDefect
		}
		out = append(out, reviewengine.Finding{
			ID:            sf.ID,
			FindingType:   ft,
			Fingerprint:   sf.Fingerprint,
			Lens:          reviewengine.Lens(sf.Lens),
			Severity:      reviewengine.Severity(sf.Severity),
			File:          sf.File,
			Line:          sf.Line,
			Title:         sf.Title,
			Evidence:      sf.Evidence,
			EvidenceQuote: sf.EvidenceQuote,
			SuggestedFix:  sf.SuggestedFix,
		})
	}
	return &fakeEvalLLM{findings: out}
}

func (f *fakeEvalLLM) CompleteJSON(_ context.Context, req core.LLMCompletionRequest) (core.LLMCompletionResponse, error) {
	if req.OnHeadersReady != nil {
		req.OnHeadersReady()
	}
	raw, err := json.Marshal(struct {
		Findings []reviewengine.Finding `json:"findings"`
	}{Findings: f.findings})
	if err != nil {
		return core.LLMCompletionResponse{}, err
	}
	return core.LLMCompletionResponse{
		RawJSON:      raw,
		Model:        req.ModelAlias,
		Provider:     "fake",
		FinishReason: "stop",
	}, nil
}

func countMatchedFindings(expected []GoldenExpectedFinding, actual []reviewengine.Finding) int {
	matched := 0
	for _, exp := range expected {
		minSev, err := reviewengine.ParseSeverity(exp.MinSeverity)
		if err != nil {
			minSev = reviewengine.SeverityMedium
		}
		if hasMatchingFinding(exp, minSev, actual) {
			matched++
		}
	}
	return matched
}

func hasMatchingFinding(exp GoldenExpectedFinding, minSev reviewengine.Severity, actual []reviewengine.Finding) bool {
	hint := strings.ToLower(strings.TrimSpace(exp.RuleHint))
	cat := strings.ToLower(strings.TrimSpace(exp.Category))
	for _, f := range actual {
		if f.File != exp.File || !f.Severity.AtLeast(minSev) {
			continue
		}
		if cat != "" && strings.ToLower(string(f.Lens)) != cat {
			continue
		}
		blob := strings.ToLower(f.Title + " " + f.Evidence + " " + f.SuggestedFix + " " + f.Fingerprint)
		if hint == "" || strings.Contains(blob, hint) {
			return true
		}
	}
	return false
}

func countFalsePositives(traps []GoldenFalsePositiveTrap, actual []reviewengine.Finding) int {
	count := 0
	for _, trap := range traps {
		pat := strings.ToLower(strings.TrimSpace(trap.Pattern))
		for _, f := range actual {
			if trap.File != "" && f.File != trap.File {
				continue
			}
			blob := strings.ToLower(f.Title + " " + f.Evidence + " " + f.SuggestedFix + " " + f.Fingerprint)
			if pat != "" && strings.Contains(blob, pat) {
				count++
			}
		}
	}
	return count
}

func aggregateEvalMetrics(results []EvalCaseResult) EvalMetrics {
	m := EvalMetrics{TotalCases: len(results)}
	for _, r := range results {
		if r.Passed {
			m.PassedCases++
		}
		m.ExpectedFindings += r.ExpectedFindings
		m.MatchedFindings += r.MatchedFindings
		m.FalsePositiveCount += r.FalsePositiveCount
	}
	if m.TotalCases > 0 {
		m.PassAt1 = float64(m.PassedCases) / float64(m.TotalCases)
	}
	if m.ExpectedFindings > 0 {
		m.ReviewerRecall = float64(m.MatchedFindings) / float64(m.ExpectedFindings)
	} else {
		m.ReviewerRecall = 1.0
	}
	return m
}

func compareAgainstBaseline(baselinePath string, current EvalBaseline) error {
	data, err := readFileSafely(baselinePath)
	if err != nil {
		return fmt.Errorf("read baseline %q: %w", baselinePath, err)
	}
	var base EvalBaseline
	if err := json.Unmarshal(data, &base); err != nil {
		return fmt.Errorf("decode baseline %q: %w", baselinePath, err)
	}
	if current.SmokeResults.PassAt1+1e-9 < base.SmokeResults.PassAt1 {
		return fmt.Errorf("pass@1 regressed: got %.3f, baseline %.3f", current.SmokeResults.PassAt1, base.SmokeResults.PassAt1)
	}
	if current.SmokeResults.PassedCases < base.SmokeResults.PassedCases {
		return fmt.Errorf("passed_cases regressed: got %d, baseline %d", current.SmokeResults.PassedCases, base.SmokeResults.PassedCases)
	}
	if current.SmokeResults.ReviewerRecall+1e-9 < base.SmokeResults.ReviewerRecall {
		return fmt.Errorf("reviewer_recall regressed: got %.3f, baseline %.3f", current.SmokeResults.ReviewerRecall, base.SmokeResults.ReviewerRecall)
	}
	if current.SmokeResults.FalsePositiveCount > base.SmokeResults.FalsePositiveCount {
		return fmt.Errorf("false_positive_count regressed: got %d, baseline %d", current.SmokeResults.FalsePositiveCount, base.SmokeResults.FalsePositiveCount)
	}
	return nil
}

func formatEvalReport(report EvalBaseline, format string) ([]byte, error) {
	if format == "markdown" {
		var b strings.Builder
		fmt.Fprintf(&b, "## reviewctl eval (%s, adapter=%s)\n\n", report.DefaultMode, report.Adapter)
		fmt.Fprintf(&b, "- **Smoke pass@1:** %.2f (%d/%d)\n", report.SmokeResults.PassAt1, report.SmokeResults.PassedCases, report.SmokeResults.TotalCases)
		fmt.Fprintf(&b, "- **Reviewer recall:** %.2f (%d/%d)\n", report.SmokeResults.ReviewerRecall, report.SmokeResults.MatchedFindings, report.SmokeResults.ExpectedFindings)
		fmt.Fprintf(&b, "- **False positives:** %d\n", report.SmokeResults.FalsePositiveCount)
		fmt.Fprintf(&b, "- **Live LLM baseline:** `%s`\n\n", report.LiveLLMBaseline.Status)
		b.WriteString("| Case | Mode | Split | Status | Checks | Findings |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, c := range report.Cases {
			status := "PASS"
			if !c.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %d/%d | %d/%d |\n",
				c.ID, c.Mode, c.Split, status, c.ChecksPassed, c.ChecksTotal, c.MatchedFindings, c.ExpectedFindings)
		}
		return []byte(b.String()), nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal eval report: %w", err)
	}
	return append(data, '\n'), nil
}
