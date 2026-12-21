package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/agentruntime"
	"github.com/EdenExperiments/agentic-software-factory/internal/factory/gate"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const defaultGitDiffTimeout = 2 * time.Minute

// Coordinator orchestrates local pre-push Path B review rounds against a
// ReviewServicePort, narrowing round >= 2 diffs to prev_head..head, tracking
// convergence across prior findings, and routing outcomes to approve, send_back,
// or needs_attention (Draft PR + factory:needs-attention).
type Coordinator struct {
	port             reviewengine.ReviewServicePort
	diffFn           DiffFunc
	snapshotFn       SnapshotFunc
	defaultMaxRounds int
}

// NewCoordinator validates cfg and returns a ready Coordinator.
func NewCoordinator(cfg CoordinatorConfig) (*Coordinator, error) {
	if cfg.Port == nil {
		return nil, errors.New("factory review: ReviewServicePort is required")
	}
	diffFn := cfg.DiffFn
	if diffFn == nil {
		diffFn = defaultLocalDiff
	}
	snapshotFn := cfg.SnapshotFn
	if snapshotFn == nil {
		snapshotFn = readSnapshotsViaOpenRoot
	}
	maxRounds := cfg.DefaultMaxRounds
	if maxRounds <= 0 {
		maxRounds = DefaultMaxRounds
	}
	return &Coordinator{
		port:             cfg.Port,
		diffFn:           diffFn,
		snapshotFn:       snapshotFn,
		defaultMaxRounds: maxRounds,
	}, nil
}

// ReviewRound executes one pre-push Path B review round on the pristine clone.
func (c *Coordinator) ReviewRound(ctx context.Context, req RoundRequest) (RoundResult, error) {
	if err := validateRoundRequest(c, req); err != nil {
		return RoundResult{}, err
	}

	round := max(1, req.Round)
	maxRounds := resolveMaxRounds(req.ReviewConfig.MaxRounds, c.defaultMaxRounds)
	diffFrom, incremental := resolveDiffBase(round, req.BaseSHA, req.PrevHeadSHA)
	diffTo := strings.TrimSpace(req.HeadSHA)

	diffText, touched, err := c.diffFn(ctx, req.RepoDir, diffFrom, diffTo)
	if err != nil {
		return RoundResult{}, fmt.Errorf("factory review: collect diff %s..%s: %w", diffFrom, diffTo, err)
	}
	contents, err := c.snapshotFn(ctx, req.RepoDir, diffTo, touched)
	if err != nil {
		return RoundResult{}, fmt.Errorf("factory review: read pristine snapshots: %w", err)
	}

	revReq := buildReviewRequest(req, round, diffFrom, diffTo, incremental, diffText, touched, contents)
	verdict, err := c.port.Review(ctx, revReq)
	if err != nil {
		return RoundResult{}, fmt.Errorf("factory review: round %d review call: %w", round, err)
	}
	if err := verdict.Validate(); err != nil {
		return RoundResult{}, fmt.Errorf("factory review: invalid verdict from port: %w", err)
	}

	return routeVerdict(req.PriorFindings, verdict, round, maxRounds, diffFrom, diffTo, incremental), nil
}

func validateRoundRequest(c *Coordinator, req RoundRequest) error {
	if c == nil || c.port == nil {
		return errors.New("factory review: coordinator is not initialized")
	}
	if strings.TrimSpace(req.RepoFullName) == "" {
		return errors.New("factory review: RepoFullName is required")
	}
	if req.IssueNumber <= 0 && req.PRNumber <= 0 {
		return errors.New("factory review: IssueNumber or PRNumber must be > 0")
	}
	if strings.TrimSpace(req.HeadSHA) == "" {
		return errors.New("factory review: HeadSHA is required")
	}
	return nil
}

func resolveMaxRounds(repoMax, fallback int) int {
	if repoMax > 0 {
		return repoMax
	}
	if fallback > 0 {
		return fallback
	}
	return DefaultMaxRounds
}

func resolveDiffBase(round int, baseSHA, prevHeadSHA string) (fromSHA string, incremental bool) {
	prev := strings.TrimSpace(prevHeadSHA)
	if round >= 2 && prev != "" {
		return prev, true
	}
	return strings.TrimSpace(baseSHA), false
}

func buildReviewRequest(
	req RoundRequest,
	round int,
	diffFrom, diffTo string,
	incremental bool,
	diffText string,
	touched []string,
	contents map[string]string,
) reviewengine.ReviewRequest {
	prevHead := ""
	if incremental {
		prevHead = diffFrom
	}
	riskInput := BuildRiskInput(req.Gate, req.OwningPaths, req.ChangeLabel, req.ReviewConfig, touched)

	return reviewengine.ReviewRequest{
		RepoFullName:           strings.TrimSpace(req.RepoFullName),
		IssueNumber:            req.IssueNumber,
		PRNumber:               req.PRNumber,
		BaseSHA:                strings.TrimSpace(req.BaseSHA),
		PrevHeadSHA:            prevHead,
		HeadSHA:                diffTo,
		Round:                  round,
		Mode:                   reviewengine.ReviewModeTaskContract,
		Publish:                reviewengine.PublishModeCallerManaged,
		ClaimEpoch:             req.ClaimEpoch,
		RunID:                  strings.TrimSpace(req.RunID),
		Pool:                   core.BudgetPoolFactory,
		Diff:                   diffText,
		TouchedFiles:           slices.Clone(touched),
		TouchedFileContents:    contents,
		SkillsText:             req.SkillsText,
		AgentsMD:               req.AgentsMD,
		RepoMap:                req.RepoMap,
		MutationSurvivors:      formatMutationSurvivors(req.Gate.Mutation),
		TaskContractText:       req.TaskContractText,
		UntrustedComments:      slices.Clone(req.UntrustedComments),
		RiskInput:              riskInput,
		ReviewConfig:           req.ReviewConfig,
		WriterModel:            strings.TrimSpace(req.WriterModel),
		LensModel:              strings.TrimSpace(req.LensModel),
		CriticModel:            strings.TrimSpace(req.CriticModel),
		CriticAltModel:         strings.TrimSpace(req.CriticAltModel),
		ConfiguredProviders:    req.ConfiguredProviders,
		PriorFindings:          reviewengine.CloneFindings(req.PriorFindings),
		ModelCacheMinTokens:    req.ModelCacheMinTokens,
		GroundingLineTolerance: req.GroundingLineTolerance,
		DeepTraceEligible:      req.DeepTraceEligible,
	}
}

func routeVerdict(
	prior []reviewengine.Finding,
	verdict reviewengine.ReviewVerdict,
	round, maxRounds int,
	diffFrom, diffTo string,
	incremental bool,
) RoundResult {
	repeated, nonConverged := evaluateConvergence(prior, verdict)
	verdict.RepeatedFingerprints = repeated
	verdict.NonConverged = nonConverged

	res := RoundResult{
		Round:                round,
		MaxRounds:            maxRounds,
		DiffFromSHA:          diffFrom,
		DiffToSHA:            diffTo,
		Incremental:          incremental,
		Verdict:              verdict,
		RepeatedFingerprints: repeated,
		NonConverged:         nonConverged,
	}

	if verdict.Decision == reviewengine.DecisionApprove {
		res.Outcome = OutcomeApproved
		res.ReadyToPush = true
		return res
	}

	maxReached := round >= maxRounds
	res.MaxRoundsReached = maxReached
	if nonConverged || maxReached {
		res.Outcome = OutcomeNeedsAttention
		res.MarkDraft = true
		res.AddLabels = []string{workflow.LabelNeedsAttention}
		res.RemoveLabels = []string{workflow.LabelReady}
		res.Reason = needsAttentionReason(nonConverged, repeated, round, maxRounds)
		res.FeedbackSummary = FormatNeedsAttentionFeedback(res.Reason, verdict)
		return res
	}

	res.Outcome = OutcomeSendBack
	res.FeedbackSummary = FormatSendBackFeedback(verdict)
	return res
}

func evaluateConvergence(prior []reviewengine.Finding, verdict reviewengine.ReviewVerdict) ([]string, bool) {
	detected, detNonConv := reviewengine.DetectNonConvergence(prior, verdict.Findings)
	if !detNonConv && !verdict.NonConverged && len(verdict.RepeatedFingerprints) == 0 {
		return nil, false
	}
	merged := make([]string, 0, len(detected)+len(verdict.RepeatedFingerprints))
	merged = append(merged, detected...)
	merged = append(merged, verdict.RepeatedFingerprints...)
	slices.Sort(merged)
	merged = slices.Compact(merged)
	return merged, true
}

func needsAttentionReason(nonConverged bool, repeated []string, round, maxRounds int) string {
	if nonConverged {
		if len(repeated) > 0 {
			return fmt.Sprintf("review non-convergence detected on round %d (repeated findings: %s)", round, strings.Join(repeated, ", "))
		}
		return fmt.Sprintf("review non-convergence detected on round %d", round)
	}
	return fmt.Sprintf("review reached maximum %d round(s) without approval", maxRounds)
}

// FormatSendBackFeedback renders structured ReviewVerdict findings as JSON for
// injection into the next fresh Writer retry session.
func FormatSendBackFeedback(verdict reviewengine.ReviewVerdict) string {
	payload := struct {
		Decision        reviewengine.Decision  `json:"decision"`
		OverallSeverity reviewengine.Severity  `json:"overall_severity"`
		Risk            reviewengine.RiskScore `json:"risk"`
		Findings        []reviewengine.Finding `json:"findings"`
	}{
		Decision:        verdict.Decision,
		OverallSeverity: verdict.OverallSeverity,
		Risk:            verdict.Risk,
		Findings:        verdict.Findings,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Sprintf("Review send_back (severity=%s, findings=%d)", verdict.OverallSeverity, len(verdict.Findings))
	}
	return "Pre-push review requested changes (send_back). Address every grounded finding below:\n" +
		secretclassifier.New().Redact(string(data))
}

// FormatNeedsAttentionFeedback renders a concise diagnostic explaining why the
// review loop halted into Draft PR + factory:needs-attention.
func FormatNeedsAttentionFeedback(reason string, verdict reviewengine.ReviewVerdict) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(reason))
	if len(verdict.Findings) > 0 {
		fmt.Fprintf(&b, " — %d open finding(s), overall severity=%s", len(verdict.Findings), verdict.OverallSeverity)
	}
	return secretclassifier.New().Redact(b.String())
}

func formatMutationSurvivors(m gate.MutationReport) string {
	if len(m.Survivors) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range m.Survivors {
		fmt.Fprintf(&b, "%s:%d %s (%s)\n", s.File, s.Line, s.Mutator, s.Status)
	}
	return strings.TrimSpace(b.String())
}

func defaultLocalDiff(ctx context.Context, repoDir, fromSHA, toSHA string) (string, []string, error) {
	if strings.TrimSpace(repoDir) == "" || strings.TrimSpace(toSHA) == "" {
		return "", nil, nil
	}
	diffArgs := buildGitDiffArgs(fromSHA, toSHA, false)
	diffOut, err := runHardenedGit(ctx, repoDir, diffArgs...)
	if err != nil {
		return "", nil, err
	}
	namesArgs := buildGitDiffArgs(fromSHA, toSHA, true)
	namesOut, err := runHardenedGit(ctx, repoDir, namesArgs...)
	if err != nil {
		return "", nil, err
	}
	return string(diffOut), parseChangedFileLines(string(namesOut)), nil
}

func buildGitDiffArgs(fromSHA, toSHA string, nameOnly bool) []string {
	args := []string{"diff", "--no-color", "--no-ext-diff"}
	if nameOnly {
		args = append(args, "--name-only", "-z")
	}
	from := strings.TrimSpace(fromSHA)
	to := strings.TrimSpace(toSHA)
	if from != "" {
		args = append(args, from+".."+to)
	} else {
		args = append(args, to)
	}
	args = append(args, "--")
	return args
}

func parseChangedFileLines(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	var out []string
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" && !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return out
}

func runHardenedGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, defaultGitDiffTimeout)
	defer cancel()

	// Literal leading hardened git flags satisfy Semgrep go-hardened-git-flags-reminder.
	cmd := exec.CommandContext(
		runCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "core.fsmonitor=false",
	)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = agentruntime.HardenedGitEnv()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(secretclassifier.New().Redact(stderr.String()))
		if msg == "" {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", err, msg)
	}
	return stdout.Bytes(), nil
}

func readSnapshotsViaOpenRoot(ctx context.Context, repoDir, _ string, touched []string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(repoDir) == "" || len(touched) == 0 {
		return map[string]string{}, nil
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil, fmt.Errorf("open pristine root: %w", err)
	}
	defer func() { _ = root.Close() }()

	out := make(map[string]string, len(touched))
	for _, rel := range touched {
		content, ok := readSingleRootFile(root, rel)
		if ok {
			out[rel] = content
		}
	}
	return out, nil
}

func readSingleRootFile(root *os.Root, rel string) (string, bool) {
	clean := normalizeSafeRelPath(rel)
	if clean == "" {
		return "", false
	}
	info, err := root.Lstat(clean)
	if err != nil || info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || info.Size() > DefaultMaxSnapshotBytes {
		return "", false
	}
	data, err := root.ReadFile(clean)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func normalizeSafeRelPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.ContainsRune(trimmed, 0) {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(trimmed))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return ""
	}
	return clean
}
