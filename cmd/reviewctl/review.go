package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/codeintel"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type reviewOptions struct {
	repoDir     string
	repoName    string
	prNumber    int
	issueNumber int
	baseRef     string
	headRef     string
	diffPath    string
	configPath  string
	model       string
	mode        string
	format      string
	outPath     string
	maxCostUSD  float64
	upstreamURL string
	dryRun      bool
}

func runReviewCmd(args []string, stdout, stderr io.Writer) int {
	opts, err := parseReviewFlags(args, stderr)
	if err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	verdict, err := executeReview(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl review: %v\n", err)
		return 1
	}
	rendered, err := formatVerdict(verdict, opts.format)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl review: %v\n", err)
		return 1
	}
	redacted := secretclassifier.New().Redact(string(rendered))
	if err := writeOutput(opts.outPath, []byte(redacted), stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl review: %v\n", err)
		return 1
	}
	return 0
}

func parseReviewFlags(args []string, stderr io.Writer) (reviewOptions, error) {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts reviewOptions
	fs.StringVar(&opts.repoDir, "repo-dir", ".", "path to local git repository")
	fs.StringVar(&opts.repoName, "repo", "local/repo", "repository owner/name for idempotency keys")
	fs.IntVar(&opts.prNumber, "pr", 1, "PR number for idempotency key (Path A / pr_only)")
	fs.IntVar(&opts.issueNumber, "issue", 0, "issue number for idempotency key (Path B / task_contract)")
	fs.StringVar(&opts.baseRef, "base", "", "base git ref/SHA for range diff")
	fs.StringVar(&opts.headRef, "head", "HEAD", "head git ref/SHA for range diff and idempotency key")
	fs.StringVar(&opts.diffPath, "diff", "", "path to unified diff file (skips running git diff)")
	fs.StringVar(&opts.configPath, "config", "", "path to /factory.yml repo config (auto-loads <repo-dir>/factory.yml when present)")
	fs.StringVar(&opts.model, "model", "", "optional model alias or <provider>/<model> override (e.g. frontier, openai/gpt-5.2, openrouter/anthropic/claude-sonnet-4-6)")
	fs.StringVar(&opts.mode, "mode", "llm_direct", "execution mode (llm_direct)")
	fs.StringVar(&opts.format, "format", "json", "output format: json or markdown")
	fs.StringVar(&opts.outPath, "out", "", "optional file path to write rendered verdict")
	fs.Float64Var(&opts.maxCostUSD, "max-cost-usd", 1.00, "hard USD spend ceiling enforced by in-memory BudgetPort")
	fs.StringVar(&opts.upstreamURL, "upstream-url", "", "optional override upstream LLM base URL")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "run deterministic risk scoring and lens selection without calling an LLM")

	if err := fs.Parse(args); err != nil {
		return reviewOptions{}, err
	}
	if err := validateReviewOptions(&opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl review: %v\n", err)
		return reviewOptions{}, err
	}
	return opts, nil
}

func validateReviewOptions(opts *reviewOptions) error {
	opts.format = strings.ToLower(strings.TrimSpace(opts.format))
	if opts.format != "json" && opts.format != "markdown" {
		return fmt.Errorf("unsupported --format %q (want json or markdown)", opts.format)
	}
	opts.mode = strings.ToLower(strings.TrimSpace(opts.mode))
	if opts.mode != "llm_direct" {
		return fmt.Errorf("unsupported --mode %q (stateless reviewctl supports llm_direct)", opts.mode)
	}
	if opts.maxCostUSD <= 0 {
		return fmt.Errorf("--max-cost-usd must be > 0, got %v", opts.maxCostUSD)
	}
	if opts.prNumber <= 0 && opts.issueNumber <= 0 {
		return errors.New("at least one of --pr or --issue must be > 0")
	}
	opts.outPath = strings.TrimSpace(opts.outPath)
	opts.diffPath = strings.TrimSpace(opts.diffPath)
	opts.configPath = strings.TrimSpace(opts.configPath)
	opts.model = strings.TrimSpace(opts.model)
	if opts.model != "" && !isValidCLIModelOverride(opts.model) {
		return fmt.Errorf("invalid --model %q", opts.model)
	}
	opts.repoName = strings.TrimSpace(opts.repoName)
	opts.headRef = strings.TrimSpace(opts.headRef)
	return nil
}

func isValidCLIModelOverride(model string) bool {
	lower := strings.ToLower(model)
	return !strings.Contains(model, "..") && !strings.Contains(model, `\`) &&
		!strings.ContainsAny(model, " \t\r\n#?") && !strings.Contains(lower, "%2e") &&
		!strings.Contains(lower, "%2f") && !strings.Contains(lower, "%5c") &&
		!strings.HasPrefix(model, "/") && !strings.HasSuffix(model, "/")
}

func loadReviewRepoConfig(opts reviewOptions) (config.RepoConfig, error) {
	if opts.configPath != "" {
		raw, err := readFileSafely(opts.configPath)
		if err != nil {
			return config.RepoConfig{}, fmt.Errorf("read --config %q: %w", opts.configPath, err)
		}
		return config.ParseRepoConfig(raw)
	}
	root, err := os.OpenRoot(opts.repoDir)
	if err != nil {
		return config.DefaultRepoConfig(), nil
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile("factory.yml")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.DefaultRepoConfig(), nil
		}
		return config.RepoConfig{}, fmt.Errorf("read repo factory.yml: %w", err)
	}
	return config.ParseRepoConfig(raw)
}

func executeReview(ctx context.Context, opts reviewOptions) (reviewengine.ReviewVerdict, error) {
	repoCfg, err := loadReviewRepoConfig(opts)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	diff, touchedFiles, err := loadDiffAndFiles(ctx, opts)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	headSHA := resolveHeadSHA(ctx, opts)
	repoMapSummary, agentsMD, treeReader := loadRepoIntel(ctx, opts.repoDir, opts.baseRef, touchedFiles)
	req := buildCLIReviewRequest(opts, repoCfg, headSHA, diff, touchedFiles, repoMapSummary, agentsMD)

	if opts.dryRun {
		return executeDryRunReview(req), nil
	}

	providers := ResolveReviewProviders(os.Getenv, opts.upstreamURL, req.LensModel)
	embedded, err := StartEmbeddedProxy(ctx, EmbeddedProxyConfig{
		MaxCostUSD: opts.maxCostUSD,
		Providers:  providers,
	})
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	defer func() { _ = embedded.Shutdown(context.Background()) }()

	req.ConfiguredProviders = ConfiguredProviderMap(providers)
	var snapReader reviewengine.FileSnapshotReader
	if treeReader != nil {
		snapReader = &reviewservice.TreeReaderSnapshotAdapter{Head: treeReader}
	} else {
		snapReader = reviewservice.NewMapSnapshotReader(nil)
	}

	store := reviewservice.NewMemoryStore()
	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:                 store,
		LLM:                   embedded.Direct,
		DefaultSnapshotReader: snapReader,
		DefaultRepoConfig:     repoCfg,
		MaxCostUSDPerDay:      opts.maxCostUSD,
	})
	if err != nil {
		return reviewengine.ReviewVerdict{}, fmt.Errorf("init review service: %w", err)
	}
	return svc.Review(ctx, req)
}

func buildCLIReviewRequest(
	opts reviewOptions,
	repoCfg config.RepoConfig,
	headSHA string,
	diff string,
	touchedFiles []string,
	repoMap string,
	agentsMD string,
) reviewengine.ReviewRequest {
	mode := reviewengine.ReviewModePROnly
	if opts.issueNumber > 0 {
		mode = reviewengine.ReviewModeTaskContract
	}
	writerModel, lensModel, criticModel, criticAltModel := resolveReviewModels(opts, repoCfg, mode)
	return reviewengine.ReviewRequest{
		RepoFullName: opts.repoName,
		PRNumber:     opts.prNumber,
		IssueNumber:  opts.issueNumber,
		BaseSHA:      opts.baseRef,
		HeadSHA:      headSHA,
		Round:        1,
		Mode:         mode,
		Publish:      reviewengine.PublishModeCallerManaged,
		Pool:         core.BudgetPoolReviewExternal,
		Diff:         diff,
		TouchedFiles: touchedFiles,
		RepoMap:      repoMap,
		AgentsMD:     agentsMD,
		RiskInput: reviewengine.RiskInput{
			FilesChanged:     touchedFiles,
			DiffLines:        countDiffLines(diff),
			Concerns:         repoCfg.Review.Concerns,
			SkipLLMOnLowRisk: repoCfg.Review.SkipLLMOnLowRisk,
		},
		ReviewConfig:   repoCfg.Review,
		WriterModel:    writerModel,
		LensModel:      lensModel,
		CriticModel:    criticModel,
		CriticAltModel: criticAltModel,
	}
}

func resolveReviewModels(opts reviewOptions, repoCfg config.RepoConfig, mode reviewengine.ReviewMode) (writerModel, lensModel, criticModel, criticAltModel string) {
	aliases := DefaultModelAliases()
	if opts.model != "" {
		resolved := ResolveModelAlias(opts.model, aliases)
		return resolved, resolved, resolved, ""
	}
	lensLane := config.LanePRReview
	if mode == reviewengine.ReviewModeTaskContract {
		lensLane = config.LaneReviewer
	}
	writerModel = ResolveModelAlias(firstNonEmptyStr(repoCfg.Execution.Lanes[config.LaneWriter].Model, repoCfg.Execution.DefaultModel, "standard"), aliases)
	lensModel = ResolveModelAlias(firstNonEmptyStr(repoCfg.Execution.Lanes[lensLane].Model, repoCfg.Execution.DefaultModel, "standard"), aliases)
	criticRaw := strings.TrimSpace(repoCfg.Execution.Lanes[config.LaneCritic].Model)
	if criticRaw == "" || criticRaw == "critic_alt" {
		return writerModel, lensModel, lensModel, ResolveModelAlias("critic_alt", aliases)
	}
	return writerModel, lensModel, ResolveModelAlias(criticRaw, aliases), ""
}

func executeDryRunReview(req reviewengine.ReviewRequest) reviewengine.ReviewVerdict {
	risk := reviewengine.ScoreChangeRisk(req.RiskInput)
	lenses := reviewengine.SelectLenses(req.RiskInput, risk)
	refNum := req.IssueNumber
	if req.Mode == reviewengine.ReviewModePROnly || refNum <= 0 {
		refNum = req.PRNumber
	}
	return reviewengine.ReviewVerdict{
		SchemaVersion:   reviewengine.SchemaVersion,
		IdempotencyKey:  reviewengine.IdempotencyKey(req.RepoFullName, refNum, req.HeadSHA, req.Round),
		Mode:            req.Mode,
		Risk:            risk,
		OverallSeverity: reviewengine.SeverityNone,
		Decision:        reviewengine.DecisionApprove,
		SameFamily:      true,
		LensesRun:       lenses,
		Findings:        []reviewengine.Finding{},
	}
}

func loadDiffAndFiles(ctx context.Context, opts reviewOptions) (string, []string, error) {
	var diff string
	if opts.diffPath != "" {
		data, err := readFileSafely(opts.diffPath)
		if err != nil {
			return "", nil, fmt.Errorf("read --diff %q: %w", opts.diffPath, err)
		}
		diff = string(data)
	} else {
		var err error
		diff, err = runHardenedGitDiff(ctx, opts.repoDir, opts.baseRef, opts.headRef)
		if err != nil {
			return "", nil, err
		}
	}
	return diff, extractTouchedFilesFromDiff(diff), nil
}

func readFileSafely(filePath string) ([]byte, error) {
	clean := filepath.Clean(filePath)
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(clean))
}

func runHardenedGitDiff(ctx context.Context, repoDir, baseRef, headRef string) (string, error) {
	// First 6 args MUST remain literal "-c core.hooksPath=/dev/null -c core.symlinks=false -c core.fsmonitor=false"
	// to satisfy Semgrep rule go-hardened-git-flags-reminder on every git invocation.
	cmd := exec.CommandContext(
		ctx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, "-C", repoDir, "diff", "--no-color")
	if strings.TrimSpace(baseRef) != "" {
		target := strings.TrimSpace(headRef)
		if target == "" {
			target = "HEAD"
		}
		cmd.Args = append(cmd.Args, baseRef+".."+target)
	}
	cmd.Env = agentruntime.HardenedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git diff: %w", err)
	}
	return string(out), nil
}

func resolveHeadSHA(ctx context.Context, opts reviewOptions) string {
	if opts.headRef != "" && opts.headRef != "HEAD" {
		return opts.headRef
	}
	// First 6 args MUST remain literal "-c core.hooksPath=/dev/null -c core.symlinks=false -c core.fsmonitor=false"
	// to satisfy Semgrep rule go-hardened-git-flags-reminder on every git invocation.
	cmd := exec.CommandContext(
		ctx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, "-C", opts.repoDir, "rev-parse", "HEAD")
	cmd.Env = agentruntime.HardenedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "HEAD"
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "HEAD"
	}
	return sha
}

func loadRepoIntel(ctx context.Context, repoDir, baseRef string, touched []string) (repoMap, agentsMD string, reader codeintel.TreeReader) {
	tree, err := codeintel.OpenRootTreeReader(repoDir)
	if err != nil {
		return "", "", nil
	}
	pc, err := reviewservice.BuildPromptContext(ctx, tree, baseRef, touched)
	if err != nil {
		return "", "", tree
	}
	return pc.Summary, pc.AgentsMD, tree
}

func extractTouchedFilesFromDiff(diff string) []string {
	seen := make(map[string]struct{})
	var files []string
	for _, line := range strings.Split(strings.ReplaceAll(diff, "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "+++ ") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		if raw == "/dev/null" {
			continue
		}
		raw = strings.TrimPrefix(raw, "b/")
		if raw == "" {
			continue
		}
		if _, ok := seen[raw]; !ok {
			seen[raw] = struct{}{}
			files = append(files, raw)
		}
	}
	return files
}

func countDiffLines(diff string) int {
	n := 0
	for _, line := range strings.Split(strings.ReplaceAll(diff, "\r\n", "\n"), "\n") {
		if (strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++")) ||
			(strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---")) {
			n++
		}
	}
	return n
}

func formatVerdict(v reviewengine.ReviewVerdict, format string) ([]byte, error) {
	if format == "markdown" {
		md := reviewservice.BuildReviewSummaryMarkdown(v, nil)
		return []byte(md + "\n"), nil
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal verdict json: %w", err)
	}
	return append(data, '\n'), nil
}
