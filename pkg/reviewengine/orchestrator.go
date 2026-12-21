package reviewengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

const (
	// DefaultPrimerStaggerTimeout is the Lens-1 header-ready wait before fanning out
	// remaining lenses in parallel (never cancelling Lens 1 on timeout).
	DefaultPrimerStaggerTimeout = 5 * time.Second
	// DefaultBackoffBase is the base delay used on 429/529/transport fallback retries.
	DefaultBackoffBase = 500 * time.Millisecond
	// DefaultPrimerMaxRetries bounds retry attempts on 429/529/transport errors.
	DefaultPrimerMaxRetries = 2
)

// WaitHook blocks for d or until ctx is cancelled. Injected so unit tests stay instant.
type WaitHook func(ctx context.Context, d time.Duration) error

// HeaderWaitHook waits for Lens 1's header-ready signal (or timeout / ctx cancel).
// Returns timedOut=true if timeout elapsed before ready closed.
type HeaderWaitHook func(ctx context.Context, ready <-chan struct{}, timeout time.Duration) (timedOut bool, err error)

// PrimerConfig tunes Lens-1 cache-primer stagger and 429/529 fallback behavior.
type PrimerConfig struct {
	StaggerTimeout      time.Duration
	ModelCacheMinTokens int
	MaxRetries          int
	BackoffBase         time.Duration
}

// LensRunOutcome captures the aggregated output of running the selected lenses.
type LensRunOutcome struct {
	LensesRun          []Lens
	Findings           []Finding
	Usage              UsageSummary
	PrimerTimedOut     bool
	PrimerSkipped      bool
	FallbackSequential bool
	Errors             []error
}

// StatusError is an optional error wrapper carrying an HTTP status code (e.g. 429, 529).
type StatusError struct {
	StatusCode int
	Message    string
	Err        error
}

// Error implements error.
func (e *StatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("status %d: %s", e.StatusCode, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("status %d: %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("status %d", e.StatusCode)
}

// Unwrap returns the wrapped error.
func (e *StatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// HTTPStatusCode returns the HTTP status code.
func (e *StatusError) HTTPStatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

var status429Or529RE = regexp.MustCompile(`(?i)\b(?:status|http)\s*(429|529)\b|\b(?:rate[_\s-]?limit|overloaded)\b`)

type httpStatusCoder interface {
	HTTPStatusCode() int
}

type statusCoder interface {
	StatusCode() int
}

// IsThrottleOrOverloadError reports whether err indicates an HTTP 429/529 or transient
// transport/overload condition that should trigger sequential/backoff fallback.
func IsThrottleOrOverloadError(err error) bool {
	if err == nil {
		return false
	}
	var hsc httpStatusCoder
	if errors.As(err, &hsc) {
		code := hsc.HTTPStatusCode()
		return code == 429 || code == 529
	}
	var sc statusCoder
	if errors.As(err, &sc) {
		code := sc.StatusCode()
		return code == 429 || code == 529
	}
	if workflow.ShouldRetryWithoutConsumingTier0(err) {
		return true
	}
	return status429Or529RE.MatchString(err.Error())
}

// Engine executes the pure review pipeline using injected ports and timing hooks.
type Engine struct {
	LLM        core.LLMCompletionPort
	Reader     FileSnapshotReader
	Clock      core.Clock
	IDGen      core.IDGen
	Primer     PrimerConfig
	Wait       WaitHook
	HeaderWait HeaderWaitHook
}

func (e *Engine) effectivePrimer() PrimerConfig {
	p := e.Primer
	if p.StaggerTimeout <= 0 {
		p.StaggerTimeout = DefaultPrimerStaggerTimeout
	}
	if p.BackoffBase <= 0 {
		p.BackoffBase = DefaultBackoffBase
	}
	if p.MaxRetries <= 0 {
		p.MaxRetries = DefaultPrimerMaxRetries
	}
	return p
}

func (e *Engine) wait(ctx context.Context, d time.Duration) error {
	if e.Wait != nil {
		return e.Wait(ctx, d)
	}
	return defaultWait(ctx, d)
}

func (e *Engine) waitHeaders(ctx context.Context, ready <-chan struct{}, timeout time.Duration) (bool, error) {
	if e.HeaderWait != nil {
		return e.HeaderWait(ctx, ready, timeout)
	}
	return defaultHeaderWait(ctx, ready, timeout)
}

func defaultWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func defaultHeaderWait(ctx context.Context, ready <-chan struct{}, timeout time.Duration) (bool, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-ready:
		return false, nil
	case <-t.C:
		return true, nil
	}
}

type singleLensResult struct {
	lens     Lens
	findings []Finding
	usage    core.LLMUsage
	err      error
}

// RunLensesWithCachePrimer dispatches Lens 1 ahead of parallel lenses so Lenses 2..N
// hit the warmed prompt cache:
//   - Skips the primer wait when EstimatedPrefixTokens < ModelCacheMinTokens.
//   - Awaits OnHeadersReady up to StaggerTimeout (default 5s); never cancels Lens 1 on timeout.
//   - Falls back to sequential backoff execution on 429/529/transport errors from Lens 1.
func (e *Engine) RunLensesWithCachePrimer(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lenses []Lens,
	baseOpts LensRequestOptions,
) (LensRunOutcome, error) {
	return e.runLensesWithPrimer(ctx, bundle, lenses, baseOpts, e.effectivePrimer())
}

func (e *Engine) runLensesWithPrimer(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lenses []Lens,
	baseOpts LensRequestOptions,
	cfg PrimerConfig,
) (LensRunOutcome, error) {
	if e.LLM == nil {
		return LensRunOutcome{}, errors.New("reviewengine: LLMCompletionPort must not be nil")
	}
	if len(lenses) == 0 {
		return LensRunOutcome{}, nil
	}

	if len(lenses) == 1 || bundle.EstimatedPrefixTokens < cfg.ModelCacheMinTokens {
		out := e.runParallel(ctx, bundle, lenses, baseOpts, cfg)
		out.PrimerSkipped = true
		return out, firstError(out.Errors)
	}

	ready := make(chan struct{})
	var once sync.Once
	signalReady := func() { once.Do(func() { close(ready) }) }
	lens1Failed := make(chan error, 1)
	lens1Done := make(chan singleLensResult, 1)

	lens1Opts := baseOpts
	lens1Opts.OnHeadersReady = signalReady
	go func() {
		res := e.callLensOnce(ctx, bundle, lenses[0], lens1Opts)
		if res.err != nil {
			lens1Failed <- res.err
		}
		signalReady()
		lens1Done <- res
	}()

	timedOut, err := e.waitHeaders(ctx, ready, cfg.StaggerTimeout)
	if err != nil {
		// Context cancelled before fan-out.
		return LensRunOutcome{LensesRun: []Lens{lenses[0]}}, err
	}

	// Check if Lens 1 already failed with 429/529/transport error before headers arrived.
	var earlyErr error
	select {
	case earlyErr = <-lens1Failed:
	default:
	}

	if earlyErr != nil && IsThrottleOrOverloadError(earlyErr) {
		lens1Res := <-lens1Done
		return e.runSequentialFallback(ctx, bundle, lenses, lens1Res, baseOpts, cfg)
	}

	rest := e.runParallel(ctx, bundle, lenses[1:], baseOpts, cfg)
	lens1Res := <-lens1Done

	outcome := LensRunOutcome{
		LensesRun:      make([]Lens, 0, len(lenses)),
		PrimerTimedOut: timedOut,
	}
	appendLensResult(&outcome, lens1Res)
	mergeOutcome(&outcome, rest)
	return outcome, firstError(outcome.Errors)
}

func mergeOutcome(dst *LensRunOutcome, src LensRunOutcome) {
	dst.Findings = append(dst.Findings, src.Findings...)
	dst.Usage.InputTokens += src.Usage.InputTokens
	dst.Usage.CachedTokens += src.Usage.CachedTokens
	dst.Usage.CacheWriteTokens += src.Usage.CacheWriteTokens
	dst.Usage.OutputTokens += src.Usage.OutputTokens
	dst.Usage.CostUSD += src.Usage.CostUSD
	dst.LensesRun = append(dst.LensesRun, src.LensesRun...)
	dst.Errors = append(dst.Errors, src.Errors...)
	if src.FallbackSequential {
		dst.FallbackSequential = true
	}
}

func (e *Engine) runSequentialFallback(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lenses []Lens,
	initial singleLensResult,
	baseOpts LensRequestOptions,
	cfg PrimerConfig,
) (LensRunOutcome, error) {
	outcome := LensRunOutcome{
		LensesRun:          make([]Lens, 0, len(lenses)),
		FallbackSequential: true,
	}
	// Retry Lens 1 with backoff first.
	retryOpts := baseOpts
	retryOpts.OnHeadersReady = nil
	res1 := e.callLensWithRetry(ctx, bundle, lenses[0], retryOpts, cfg, initial)
	appendLensResult(&outcome, res1)

	for _, lens := range lenses[1:] {
		if err := ctx.Err(); err != nil {
			outcome.Errors = append(outcome.Errors, err)
			break
		}
		if waitErr := e.wait(ctx, cfg.BackoffBase); waitErr != nil {
			outcome.Errors = append(outcome.Errors, waitErr)
			break
		}
		res := e.callLensWithRetry(ctx, bundle, lens, retryOpts, cfg, singleLensResult{})
		appendLensResult(&outcome, res)
	}
	return outcome, firstError(outcome.Errors)
}

func (e *Engine) runParallel(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lenses []Lens,
	baseOpts LensRequestOptions,
	cfg PrimerConfig,
) LensRunOutcome {
	results := make([]singleLensResult, len(lenses))
	var wg sync.WaitGroup
	wg.Add(len(lenses))
	for i, lens := range lenses {
		go func(idx int, l Lens) {
			defer wg.Done()
			opts := baseOpts
			opts.OnHeadersReady = nil
			first := e.callLensOnce(ctx, bundle, l, opts)
			if first.err != nil && IsThrottleOrOverloadError(first.err) {
				results[idx] = e.callLensWithRetry(ctx, bundle, l, opts, cfg, first)
				return
			}
			results[idx] = first
		}(i, lens)
	}
	wg.Wait()

	outcome := LensRunOutcome{LensesRun: make([]Lens, 0, len(lenses))}
	for _, r := range results {
		appendLensResult(&outcome, r)
	}
	return outcome
}

func (e *Engine) callLensWithRetry(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lens Lens,
	opts LensRequestOptions,
	cfg PrimerConfig,
	initial singleLensResult,
) singleLensResult {
	res := initial
	startAttempt := 0
	if res.lens == "" {
		res = e.callLensOnce(ctx, bundle, lens, opts)
	}
	for attempt := startAttempt; attempt < cfg.MaxRetries && res.err != nil && IsThrottleOrOverloadError(res.err); attempt++ {
		delay := cfg.BackoffBase << attempt
		if err := e.wait(ctx, delay); err != nil {
			res.err = err
			return res
		}
		next := e.callLensOnce(ctx, bundle, lens, opts)
		next.usage.InputTokens += res.usage.InputTokens
		next.usage.OutputTokens += res.usage.OutputTokens
		next.usage.CacheReadTokens += res.usage.CacheReadTokens
		next.usage.CacheWriteTokens += res.usage.CacheWriteTokens
		next.usage.CostUSD += res.usage.CostUSD
		res = next
	}
	return res
}

func (e *Engine) callLensOnce(
	ctx context.Context,
	bundle StaticPrefixBundle,
	lens Lens,
	opts LensRequestOptions,
) singleLensResult {
	req := bundle.LensRequest(lens, opts)
	resp, err := e.LLM.CompleteJSON(ctx, req)
	if err != nil {
		return singleLensResult{lens: lens, usage: resp.Usage, err: err}
	}
	findings, err := parseFindingsJSON(resp.RawJSON)
	if err != nil {
		return singleLensResult{lens: lens, usage: resp.Usage, err: fmt.Errorf("lens %s: %w", lens, err)}
	}
	for i := range findings {
		if findings[i].Lens == "" {
			findings[i].Lens = lens
		}
		if findings[i].FindingType == "" {
			findings[i].FindingType = FindingTypeDefect
		}
	}
	return singleLensResult{lens: lens, findings: findings, usage: resp.Usage}
}

func appendLensResult(outcome *LensRunOutcome, res singleLensResult) {
	outcome.LensesRun = append(outcome.LensesRun, res.lens)
	outcome.Usage.Add(res.usage)
	if res.err != nil {
		outcome.Errors = append(outcome.Errors, res.err)
		return
	}
	outcome.Findings = append(outcome.Findings, res.findings...)
}

// RunCritic executes Critic deduplication via LLMCompletionPort (adapter: llm_direct),
// resolving same_family vs cross-family Critic automatically based on configured providers.
func (e *Engine) RunCritic(
	ctx context.Context,
	bundle StaticPrefixBundle,
	grounded []Finding,
	opts CriticRequestOptions,
) ([]Finding, UsageSummary, error) {
	if e.LLM == nil {
		return nil, UsageSummary{}, errors.New("reviewengine: LLMCompletionPort must not be nil")
	}
	var usage UsageSummary
	if len(grounded) == 0 {
		return []Finding{}, usage, nil
	}
	req := bundle.CriticRequest(grounded, opts)
	resp, err := e.LLM.CompleteJSON(ctx, req)
	usage.Add(resp.Usage)
	if err != nil {
		return nil, usage, fmt.Errorf("critic completion: %w", err)
	}
	deduped, err := parseFindingsJSON(resp.RawJSON)
	if err != nil {
		return nil, usage, fmt.Errorf("critic decode: %w", err)
	}
	e.ensureFindingIDs(deduped)
	return deduped, usage, nil
}

func (e *Engine) ensureFindingIDs(findings []Finding) {
	for i := range findings {
		if strings.TrimSpace(findings[i].ID) == "" {
			if e.IDGen != nil {
				findings[i].ID = e.IDGen.NextID()
			} else {
				findings[i].ID = fmt.Sprintf("F-%02d", i+1)
			}
		}
		if findings[i].FindingType == "" {
			findings[i].FindingType = FindingTypeDefect
		}
		if strings.TrimSpace(findings[i].Fingerprint) == "" {
			findings[i].Fingerprint = CanonicalFindingKey(findings[i])
		}
	}
}

type preparedReview struct {
	riskIn      RiskInput
	mode        ReviewMode
	idemKey     string
	sendBack    Severity
	primerCfg   PrimerConfig
	lensModel   string
	criticModel string
	sameFamily  bool
}

func (e *Engine) prepareReview(req ReviewRequest) (preparedReview, error) {
	riskIn := req.RiskInput
	if len(riskIn.FilesChanged) == 0 {
		riskIn.FilesChanged = req.TouchedFiles
	}
	if len(riskIn.Concerns) == 0 {
		riskIn.Concerns = req.ReviewConfig.Concerns
	}
	if !riskIn.SkipLLMOnLowRisk {
		riskIn.SkipLLMOnLowRisk = req.ReviewConfig.SkipLLMOnLowRisk
	}

	mode := req.Mode
	if mode == "" {
		mode = ReviewModeTaskContract
	}
	refNum := req.IssueNumber
	if mode == ReviewModePROnly || refNum <= 0 {
		refNum = req.PRNumber
	}

	sendBack, err := NormalizeSendBackLevel(req.ReviewConfig.SendBack.Level)
	if err != nil {
		return preparedReview{}, err
	}

	primerCfg := e.effectivePrimer()
	if req.ModelCacheMinTokens > 0 {
		primerCfg.ModelCacheMinTokens = req.ModelCacheMinTokens
	}
	lensModel := strings.TrimSpace(req.LensModel)
	if lensModel == "" {
		lensModel = req.WriterModel
	}
	criticModel, sameFamily := ResolveCriticModel(
		req.WriterModel,
		req.CriticModel,
		req.CriticAltModel,
		req.ConfiguredProviders,
	)

	idemKey, err := FormatIdempotencyKey(req.RepoFullName, refNum, req.HeadSHA, req.Round)
	if err != nil {
		return preparedReview{}, err
	}

	return preparedReview{
		riskIn:      riskIn,
		mode:        mode,
		idemKey:     idemKey,
		sendBack:    sendBack,
		primerCfg:   primerCfg,
		lensModel:   lensModel,
		criticModel: criticModel,
		sameFamily:  sameFamily,
	}, nil
}

func addUsage(dst *UsageSummary, src UsageSummary) {
	dst.InputTokens += src.InputTokens
	dst.CachedTokens += src.CachedTokens
	dst.CacheWriteTokens += src.CacheWriteTokens
	dst.OutputTokens += src.OutputTokens
	dst.CostUSD += src.CostUSD
}

// Review implements ReviewServicePort by executing the full deterministic pipeline:
// change_risk -> 6-lens matrix -> static-prefix bundle -> cache-primer lenses ->
// $0 grounding verifier -> Critic deduplication -> deterministic verdict.
func (e *Engine) Review(ctx context.Context, req ReviewRequest) (ReviewVerdict, error) {
	prep, err := e.prepareReview(req)
	if err != nil {
		return ReviewVerdict{}, err
	}

	risk := ScoreChangeRisk(prep.riskIn)
	lenses := SelectLenses(prep.riskIn, risk)
	if len(lenses) == 0 {
		return BuildVerdict(VerdictInput{
			IdempotencyKey: prep.idemKey,
			Mode:           prep.mode,
			Risk:           risk,
			SendBackLevel:  prep.sendBack,
			Concerns:       req.ReviewConfig.Concerns,
			SameFamily:     prep.sameFamily,
			LensesRun:      []Lens{},
			Findings:       []Finding{},
			PriorFindings:  req.PriorFindings,
		})
	}

	bundle := BuildStaticPrefixBundle(BundleInput{
		BaseSHA:           req.BaseSHA,
		SkillsText:        req.SkillsText,
		AgentsMD:          req.AgentsMD,
		RepoMap:           req.RepoMap,
		Diff:              req.Diff,
		TouchedFiles:      req.TouchedFiles,
		TouchedContents:   req.TouchedFileContents,
		Tier0SARIF:        req.Tier0SARIF,
		MutationSurvivors: req.MutationSurvivors,
		Concerns:          req.ReviewConfig.Concerns,
		TaskContractText:  req.TaskContractText,
		UntrustedComments: req.UntrustedComments,
	})

	lensOut, err := e.runLensesWithPrimer(ctx, bundle, lenses, LensRequestOptions{
		ModelAlias:    prep.lensModel,
		RunID:         req.RunID,
		RepoFullName:  req.RepoFullName,
		TaskKey:       prep.idemKey,
		Pool:          req.Pool,
		ClaimEpoch:    req.ClaimEpoch,
		PriorFindings: req.PriorFindings,
	}, prep.primerCfg)
	if err != nil {
		return ReviewVerdict{}, err
	}

	grounding, err := VerifyGrounding(ctx, e.Reader, lensOut.Findings, GroundingConfig{
		HeadRef:        RefHEAD,
		BaseRef:        req.BaseSHA,
		LineTolerance:  req.GroundingLineTolerance,
		TouchedFiles:   req.TouchedFiles,
		TouchedSymbols: req.TouchedSymbols,
	})
	if err != nil {
		return ReviewVerdict{}, err
	}

	deduped, criticUsage, err := e.RunCritic(ctx, bundle, grounding.Grounded, CriticRequestOptions{
		ModelAlias:    prep.criticModel,
		SameFamily:    prep.sameFamily,
		RunID:         req.RunID,
		RepoFullName:  req.RepoFullName,
		TaskKey:       prep.idemKey,
		Pool:          req.Pool,
		ClaimEpoch:    req.ClaimEpoch,
		PriorFindings: req.PriorFindings,
	})
	if err != nil {
		return ReviewVerdict{}, err
	}

	totalUsage := lensOut.Usage
	addUsage(&totalUsage, criticUsage)

	return BuildVerdict(VerdictInput{
		IdempotencyKey: prep.idemKey,
		Mode:           prep.mode,
		Risk:           risk,
		SendBackLevel:  prep.sendBack,
		Concerns:       req.ReviewConfig.Concerns,
		SameFamily:     prep.sameFamily,
		LensesRun:      lensOut.LensesRun,
		Findings:       deduped,
		PriorFindings:  req.PriorFindings,
		Usage:          totalUsage,
	})
}

type findingsEnvelope struct {
	Findings []Finding `json:"findings"`
}

func parseFindingsJSON(raw json.RawMessage) ([]Finding, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty completion JSON")
	}
	var env findingsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unmarshal findings envelope: %w", err)
	}
	if env.Findings == nil {
		return []Finding{}, nil
	}
	return env.Findings, nil
}

func firstError(errs []error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Compile-time check that *Engine satisfies ReviewServicePort.
var _ ReviewServicePort = (*Engine)(nil)
