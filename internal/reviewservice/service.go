package reviewservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// Service implements Path B (direct reviewengine.ReviewServicePort), Path A
// (non-factory PR review with trust_policy, quotas, neutral Check Run, 422
// fallback, and marker comment), review-rating: feedback ingestion, and
// core.ReviewMetricsReader.
type Service struct {
	store                   Store
	engine                  reviewengine.ReviewServicePort
	llm                     core.LLMCompletionPort
	forge                   forge.GitForgePort
	tracker                 forge.WorkTrackerPort
	budget                  core.BudgetPort
	enqueuerMu              sync.RWMutex
	enqueuer                PathAEnqueuer
	defaultSnapshotReader   reviewengine.FileSnapshotReader
	snapshotReaderFactory   SnapshotReaderFactory
	testRunner              PathATestRunner
	publisher               *ReviewPublisher
	redactor                *secretclassifier.Classifier
	clock                   core.Clock
	idGen                   core.IDGen
	logger                  *slog.Logger
	allowPublicRepos        bool
	pathARuntime            string
	allowPathATests         bool
	factoryBotLogins        []string
	defaultRepoConfig       config.RepoConfig
	maxReviewsPerHour       int
	maxCostUSDPerDay        float64
	reservationUSD          float64
	reservationTTL          time.Duration
	primerConfig            reviewengine.PrimerConfig
	defaultGroundingTolLine int
}

// NewService constructs a Service after validating required dependencies.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, ErrStoreRequired
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = secretclassifier.New()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = systemClock{}
	}
	idGen := cfg.IDGen
	if idGen == nil {
		idGen = &monotonicIDGen{prefix: "rev"}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	pathARuntime := strings.TrimSpace(cfg.PathARuntime)
	if pathARuntime == "" {
		pathARuntime = DefaultPathARuntime
	}
	defaultRepoCfg := cfg.DefaultRepoConfig
	if defaultRepoCfg.Review.SendBack.Level == "" {
		defaultRepoCfg = config.DefaultRepoConfig()
	}
	resTTL := cfg.ReservationTTL
	if resTTL <= 0 {
		resTTL = DefaultReservationTTL
	}
	maxHour := cfg.MaxReviewsPerHour
	if maxHour <= 0 {
		maxHour = DefaultMaxReviewsPerHour
	}
	maxDay := cfg.MaxCostUSDPerDay
	if maxDay <= 0 {
		maxDay = DefaultMaxCostUSDPerDay
	}

	var pub *ReviewPublisher
	if cfg.Forge != nil {
		pub = NewReviewPublisher(PublisherConfig{
			Forge:                   cfg.Forge,
			Tracker:                 cfg.Tracker,
			Redactor:                redactor,
			UseCommitStatusFallback: cfg.UseCommitStatusFallback,
			CheckRunName:            cfg.CheckRunName,
			CommitStatusContext:     cfg.CommitStatusContext,
		})
	}

	return &Service{
		store:                   cfg.Store,
		engine:                  cfg.Engine,
		llm:                     cfg.LLM,
		forge:                   cfg.Forge,
		tracker:                 cfg.Tracker,
		budget:                  cfg.Budget,
		enqueuer:                cfg.Enqueuer,
		defaultSnapshotReader:   cfg.DefaultSnapshotReader,
		snapshotReaderFactory:   cfg.SnapshotReaderFactory,
		testRunner:              cfg.TestRunner,
		publisher:               pub,
		redactor:                redactor,
		clock:                   clock,
		idGen:                   idGen,
		logger:                  logger,
		allowPublicRepos:        cfg.AllowPublicRepos,
		pathARuntime:            pathARuntime,
		allowPathATests:         cfg.AllowPathATests,
		factoryBotLogins:        cfg.FactoryBotLogins,
		defaultRepoConfig:       defaultRepoCfg,
		maxReviewsPerHour:       maxHour,
		maxCostUSDPerDay:        maxDay,
		reservationUSD:          cfg.ReservationUSD,
		reservationTTL:          resTTL,
		primerConfig:            cfg.PrimerConfig,
		defaultGroundingTolLine: DefaultGroundingLineTolerance,
	}, nil
}

// Review implements reviewengine.ReviewServicePort for Path B (direct local
// pre-push review invoked by internal/factory without publishing to GitHub).
func (s *Service) Review(ctx context.Context, req reviewengine.ReviewRequest) (reviewengine.ReviewVerdict, error) {
	req, idemKey, err := normalizePathBRequest(req)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	if existing, ok, err := s.loadVerdictJSON(ctx, idemKey); err != nil {
		return reviewengine.ReviewVerdict{}, err
	} else if ok {
		return existing, nil
	}

	engine, err := s.resolvePathBEngine(req)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	verdict, err := s.runWithBudget(ctx, req, idemKey, DefaultPathBReservationUSD, s.maxCostUSDPerDay, engine)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	verdict.IdempotencyKey = idemKey

	return s.persistOrLoadVerdict(ctx, req.RepoFullName, req.IssueNumber, req.PRNumber, req.BaseSHA, req.HeadSHA, "", verdict)
}

func normalizePathBRequest(req reviewengine.ReviewRequest) (reviewengine.ReviewRequest, string, error) {
	if req.Mode == "" {
		req.Mode = reviewengine.ReviewModeTaskContract
	}
	if req.Publish == "" {
		req.Publish = reviewengine.PublishModeCallerManaged
	}
	if req.Pool == "" {
		req.Pool = core.BudgetPoolFactory
	}
	refNum := req.IssueNumber
	if req.Mode == reviewengine.ReviewModePROnly || refNum <= 0 {
		refNum = req.PRNumber
	}
	idemKey, err := reviewengine.FormatIdempotencyKey(req.RepoFullName, refNum, req.HeadSHA, req.Round)
	if err != nil {
		return req, "", fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return req, idemKey, nil
}

func (s *Service) resolvePathBEngine(req reviewengine.ReviewRequest) (reviewengine.ReviewServicePort, error) {
	if s.engine != nil {
		return s.engine, nil
	}
	if s.llm == nil {
		return nil, errors.New("reviewservice: Engine or LLMCompletionPort is required")
	}
	var reader reviewengine.FileSnapshotReader
	switch {
	case len(req.TouchedFileContents) > 0:
		reader = NewMapSnapshotReader(req.TouchedFileContents)
	case s.defaultSnapshotReader != nil:
		reader = s.defaultSnapshotReader
	default:
		return nil, fmt.Errorf("%w: snapshot reader (DefaultSnapshotReader or TouchedFileContents) is required when Engine is nil", ErrInvalidRequest)
	}
	return &reviewengine.Engine{
		LLM:    s.llm,
		Reader: reader,
		Clock:  s.clock,
		IDGen:  s.idGen,
		Primer: s.primerConfig,
	}, nil
}

func (s *Service) persistOrLoadVerdict(
	ctx context.Context,
	repo string,
	issueNum int,
	prNum int,
	baseSHA string,
	headSHA string,
	promptHash string,
	verdict reviewengine.ReviewVerdict,
) (reviewengine.ReviewVerdict, error) {
	created, err := s.persistVerdictBundle(ctx, repo, issueNum, prNum, baseSHA, headSHA, promptHash, verdict)
	if err != nil {
		return reviewengine.ReviewVerdict{}, err
	}
	if !created {
		if existing, ok, loadErr := s.loadVerdictJSON(ctx, verdict.IdempotencyKey); loadErr == nil && ok {
			return existing, nil
		}
	}
	return verdict, nil
}

// SetEnqueuer binds the PathAEnqueuer used to schedule Path A PR reviews onto review.river_*.
func (s *Service) SetEnqueuer(enqueuer PathAEnqueuer) {
	if s != nil {
		s.enqueuerMu.Lock()
		s.enqueuer = enqueuer
		s.enqueuerMu.Unlock()
	}
}

// EnqueuePathA submits a non-factory PR review request to review.river_*.
func (s *Service) EnqueuePathA(ctx context.Context, req PathAReviewRequest) (int64, error) {
	s.enqueuerMu.RLock()
	enq := s.enqueuer
	s.enqueuerMu.RUnlock()
	if enq == nil {
		return 0, errors.New("reviewservice: PathAEnqueuer is not configured")
	}
	if err := validatePathARequest(req); err != nil {
		return 0, err
	}
	return enq.EnqueuePathAReview(ctx, req)
}

// Emit implements ingress.EventSink for Path A PR review triggers and review-rating: feedback.
func (s *Service) Emit(ctx context.Context, event ingress.DomainEvent) error {
	if s == nil {
		return errors.New("reviewservice: service is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if event.Type == ingress.EventPullRequestOpened || event.Type == ingress.EventPullRequestSynchronize || event.Type == ingress.EventPullRequestLabeled {
		return s.handlePathAPREvent(ctx, event)
	}
	if event.Type == ingress.EventIssueCommentCreated || event.Type == ingress.EventIssueCommentEdited || event.Type == ingress.EventPullRequestReviewCommentAdded || event.Type == ingress.EventPullRequestReviewSubmitted {
		return s.handleReviewRatingEvent(ctx, event)
	}
	return nil
}

func (s *Service) handlePathAPREvent(ctx context.Context, event ingress.DomainEvent) error {
	req, ok := s.buildPathARequestFromEvent(event)
	if !ok {
		return nil
	}
	s.enqueuerMu.RLock()
	hasEnq := s.enqueuer != nil
	s.enqueuerMu.RUnlock()
	if hasEnq {
		_, err := s.EnqueuePathA(ctx, req)
		return err
	}
	if s.engine == nil && s.llm == nil {
		return nil
	}
	if _, err := s.ReviewPathA(ctx, req); err != nil && !isNonRetryableReviewError(err) {
		return err
	}
	return nil
}
func (s *Service) buildPathARequestFromEvent(event ingress.DomainEvent) (PathAReviewRequest, bool) {
	if event.PRNumber <= 0 || (event.PullRequest != nil && isFactoryAuthoredPR(*event.PullRequest, s.factoryBotLogins)) {
		return PathAReviewRequest{}, false
	}
	if event.Type == ingress.EventPullRequestLabeled {
		if lbl := strings.TrimSpace(event.Label); lbl != "" && !strings.EqualFold(lbl, firstNonEmpty(s.defaultRepoConfig.Review.ExternalPRs.OptInLabel, DefaultOptInLabel)) {
			return PathAReviewRequest{}, false
		}
	}
	var prHead, prBase string
	if event.PullRequest != nil {
		prHead, prBase = strings.TrimSpace(event.PullRequest.HeadSHA), strings.TrimSpace(event.PullRequest.BaseSHA)
	}
	return PathAReviewRequest{Repo: event.Repo, PRNumber: event.PRNumber, HeadSHA: firstNonEmpty(event.HeadSHA, prHead), BaseSHA: prBase, TriggerActor: strings.TrimSpace(event.Actor.Login)}, true
}

func (s *Service) handleReviewRatingEvent(ctx context.Context, event ingress.DomainEvent) error {
	prNum, rater, ok, err := s.checkRatingAccess(ctx, event)
	if err != nil || !ok {
		return err
	}
	headSHA, ok, err := s.resolveFeedbackHeadSHA(ctx, event, prNum)
	if err != nil || !ok {
		return err
	}
	ref := event.ID
	if event.CommentID > 0 {
		ref = fmt.Sprintf("comment-%d", event.CommentID)
	}
	if _, err := s.IngestFeedbackComment(ctx, event.Repo, prNum, headSHA, rater, ref, event.CommentBody); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func (s *Service) checkRatingAccess(ctx context.Context, event ingress.DomainEvent) (int64, string, bool, error) {
	if strings.Contains(event.CommentBody, ReviewMarker) || isFactoryAuthoredPR(forge.PullRequest{Author: event.Actor}, s.factoryBotLogins) || len(reviewengine.ParseReviewRatings(event.CommentBody)) == 0 {
		return 0, "", false, nil
	}
	prNum, rater := event.PRNumber, strings.TrimSpace(event.Actor.Login)
	if prNum <= 0 {
		prNum = event.IssueNumber
	}
	if prNum <= 0 || rater == "" {
		return 0, "", false, nil
	}
	if s.forge != nil {
		perm, err := s.forge.GetUserPermission(ctx, event.Repo, rater)
		if err != nil {
			return 0, "", false, fmt.Errorf("check permission for rating actor %q: %w", rater, err)
		}
		if !perm.HasWriteAccess() {
			return 0, "", false, nil
		}
	}
	return prNum, rater, true, nil
}

func (s *Service) resolveFeedbackHeadSHA(ctx context.Context, event ingress.DomainEvent, prNum int64) (string, bool, error) {
	sha := strings.TrimSpace(event.HeadSHA)
	if sha == "" && event.Comment != nil {
		sha = strings.TrimSpace(event.Comment.CommitID)
	}
	if sha == "" && event.PullRequest != nil {
		sha = strings.TrimSpace(event.PullRequest.HeadSHA)
	}
	if sha != "" || s.forge == nil {
		return sha, sha != "", nil
	}
	pr, err := s.forge.GetPullRequest(ctx, event.Repo, prNum)
	if err != nil {
		if isHTTPStatus(err, 404) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("resolve PR #%d head_sha: %w", prNum, err)
	}
	sha = strings.TrimSpace(pr.HeadSHA)
	return sha, sha != "", nil
}

var _ ingress.EventSink = (*Service)(nil)

// ReviewPathA executes a Path A non-factory PR review: loop prevention,
// trust_policy (>= write), public-repo fail-closed guard, idempotency check,
// hourly/daily caps, optional gated test run, engine execution, persistence,
// and forge publishing.
func (s *Service) ReviewPathA(ctx context.Context, req PathAReviewRequest) (PathAReviewResult, error) {
	if err := validatePathARequest(req); err != nil {
		return PathAReviewResult{}, err
	}
	if s.forge == nil {
		return PathAReviewResult{}, errors.New("reviewservice: forge client is required for Path A reviews")
	}

	pr, err := s.resolvePR(ctx, req)
	if err != nil {
		return PathAReviewResult{}, err
	}
	repoCfg := s.effectiveRepoConfig(req.RepoConfig)

	decision := EvaluatePathATrust(ctx, TrustPolicyInput{
		Forge:            s.forge,
		Repo:             req.Repo,
		PR:               pr,
		RepoConfig:       repoCfg,
		TriggerActor:     req.TriggerActor,
		AllowPublicRepos: s.allowPublicRepos,
		FactoryBotLogins: s.factoryBotLogins,
	})
	if !decision.Allowed {
		s.logger.Info("path_a review skipped by trust policy",
			slog.String("repo", req.Repo.String()),
			slog.Int64("pr", pr.Number),
			slog.String("reason", decision.Reason),
		)
		return PathAReviewResult{
			Skipped:    true,
			SkipReason: decision.Reason,
			SkipErr:    decision.Err,
		}, decision.Err
	}

	idemKey, err := reviewengine.FormatIdempotencyKey(req.Repo.String(), int(pr.Number), pr.HeadSHA, 0)
	if err != nil {
		return PathAReviewResult{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if existing, ok, err := s.loadVerdictJSON(ctx, idemKey); err != nil {
		return PathAReviewResult{}, err
	} else if ok {
		return PathAReviewResult{
			IdempotencyKey: idemKey,
			Verdict:        existing,
			ReusedExisting: true,
		}, nil
	}

	maxHour, maxDay := effectivePathACaps(repoCfg, s.maxReviewsPerHour, s.maxCostUSDPerDay)
	if err := checkPathAQuotas(ctx, s.store, s.clock.Now().UTC(), req.Repo.String(), maxHour, maxDay); err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}

	testRes, tier0SARIF, err := s.maybeRunPathATests(ctx, req, pr, repoCfg)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}
	return s.executeAndPublishPathA(ctx, req, pr, repoCfg, idemKey, testRes, tier0SARIF, maxDay)
}

func (s *Service) executeAndPublishPathA(
	ctx context.Context,
	req PathAReviewRequest,
	pr forge.PullRequest,
	repoCfg config.RepoConfig,
	idemKey string,
	testRes *PathATestResult,
	tier0SARIF string,
	dailyCapUSD float64,
) (PathAReviewResult, error) {
	diff, err := s.resolveDiff(ctx, req, pr.Number)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}
	baseSHA := firstNonEmpty(req.BaseSHA, pr.BaseSHA)
	runID := firstNonEmpty(req.RunID, s.idGen.NextID())

	engine, err := s.resolvePathAEngine(ctx, req, pr, baseSHA)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}

	revReq := buildPathAReviewRequest(req, pr, repoCfg, baseSHA, runID, diff, tier0SARIF, s.defaultGroundingTolLine)
	verdict, err := s.runWithBudget(ctx, revReq, idemKey, DefaultPathAReservationUSD, dailyCapUSD, engine)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}
	verdict.IdempotencyKey = idemKey

	created, err := s.persistVerdictBundle(ctx, req.Repo.String(), 0, int(pr.Number), baseSHA, pr.HeadSHA, req.PromptHash, verdict)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey}, err
	}
	if !created {
		if existing, ok, loadErr := s.loadVerdictJSON(ctx, idemKey); loadErr == nil && ok {
			return PathAReviewResult{IdempotencyKey: idemKey, Verdict: existing, ReusedExisting: true}, nil
		}
	}

	pubRes, err := s.publisher.PublishVerdict(ctx, req.Repo, pr.Number, pr.HeadSHA, diff, verdict)
	if err != nil {
		return PathAReviewResult{IdempotencyKey: idemKey, Verdict: verdict, TestResult: testRes, Publish: pubRes}, err
	}
	return PathAReviewResult{
		IdempotencyKey: idemKey,
		Verdict:        verdict,
		Publish:        pubRes,
		TestResult:     testRes,
	}, nil
}

// IngestFeedbackComment parses review-rating: directives from a PR comment body,
// resolves the linked review/verdict/finding records, and persists ratings
// idempotently to review.feedback_ratings.
func (s *Service) IngestFeedbackComment(
	ctx context.Context,
	repo forge.RepoID,
	prNumber int64,
	headSHA string,
	rater string,
	commentRef string,
	commentBody string,
) ([]FeedbackRatingRecord, error) {
	reviewKey, err := validateFeedbackInput(repo, prNumber, headSHA, rater)
	if err != nil {
		return nil, err
	}
	ratings := reviewengine.ParseReviewRatings(commentBody)
	if len(ratings) == 0 {
		return nil, nil
	}
	reviewID, verdictID, findings, err := s.lookupReviewTarget(ctx, reviewKey)
	if err != nil {
		return nil, err
	}
	return s.persistParsedRatings(ctx, reviewID, verdictID, findings, rater, commentRef, commentBody, ratings)
}

func validateFeedbackInput(repo forge.RepoID, prNumber int64, headSHA, rater string) (string, error) {
	if repo.String() == "" || prNumber <= 0 || strings.TrimSpace(headSHA) == "" || strings.TrimSpace(rater) == "" {
		return "", fmt.Errorf("%w: repo, pr_number, head_sha, and rater are required", ErrInvalidRequest)
	}
	reviewKey, err := reviewengine.FormatIdempotencyKey(repo.String(), int(prNumber), headSHA, 0)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return reviewKey, nil
}

func (s *Service) lookupReviewTarget(ctx context.Context, reviewKey string) (string, *string, []FindingRecord, error) {
	rev, ok, err := s.store.GetPRReviewByKey(ctx, reviewKey)
	if err != nil {
		return "", nil, nil, err
	}
	if !ok {
		return "", nil, nil, fmt.Errorf("%w: no review for %s", ErrNotFound, reviewKey)
	}
	v, found, err := s.store.GetVerdictByKey(ctx, reviewKey)
	if err != nil || !found {
		return rev.ReviewID, nil, nil, err
	}
	vid := v.VerdictID
	findings, err := s.store.ListFindingsByVerdict(ctx, v.VerdictID)
	if err != nil {
		return "", nil, nil, err
	}
	return rev.ReviewID, &vid, findings, nil
}

func (s *Service) persistParsedRatings(
	ctx context.Context,
	reviewID string,
	verdictID *string,
	findings []FindingRecord,
	rater string,
	commentRef string,
	commentBody string,
	ratings []reviewengine.ReviewRating,
) ([]FeedbackRatingRecord, error) {
	refBase := strings.TrimSpace(commentRef)
	if refBase == "" {
		sum := sha256.Sum256([]byte(rater + "\x00" + commentBody))
		refBase = "hash-" + hex.EncodeToString(sum[:8])
	}
	cleanBody := s.redact(commentBody)
	now := s.clock.Now().UTC()

	var saved []FeedbackRatingRecord
	for i, r := range ratings {
		fid, fp := matchFindingLink(findings, r.FindingRef, r.Fingerprint)
		idemKey := fmt.Sprintf("%s:%s:%d", reviewID, refBase, i)
		rec := FeedbackRatingRecord{
			RatingID:       s.idGen.NextID(),
			ReviewID:       reviewID,
			VerdictID:      verdictID,
			FindingID:      fid,
			IdempotencyKey: idemKey,
			Fingerprint:    fp,
			Rating:         string(r.Rating),
			Rater:          strings.TrimSpace(rater),
			CommentRef:     strings.TrimSpace(commentRef),
			CommentBody:    cleanBody,
			CreatedAt:      now,
		}
		created, err := s.store.SaveFeedbackRating(ctx, rec)
		if err != nil {
			return saved, err
		}
		if created {
			saved = append(saved, rec)
		}
	}
	return saved, nil
}

// ReadReviewMetrics implements core.ReviewMetricsReader.
func (s *Service) ReadReviewMetrics(ctx context.Context) (core.ReviewMetricsSnapshot, error) {
	return s.store.ReadReviewMetrics(ctx)
}

func (s *Service) runWithBudget(
	ctx context.Context,
	req reviewengine.ReviewRequest,
	idemKey string,
	defaultHold float64,
	dailyCapUSD float64,
	engine reviewengine.ReviewServicePort,
) (reviewengine.ReviewVerdict, error) {
	if s.budget == nil {
		return engine.Review(ctx, req)
	}
	hold := s.reservationUSD
	if hold <= 0 {
		hold = defaultHold
	}
	runID := firstNonEmpty(req.RunID, s.idGen.NextID())
	req.RunID = runID
	res, err := s.budget.Reserve(ctx, core.BudgetReserveRequest{
		RunID:             runID,
		RepoFullName:      req.RepoFullName,
		TaskKey:           idemKey,
		Pool:              req.Pool,
		ClaimEpoch:        req.ClaimEpoch,
		AmountUSD:         hold,
		RepoDailyCapUSD:   dailyCapUSD,
		GlobalDailyCapUSD: s.maxCostUSDPerDay,
		TTL:               s.reservationTTL,
	})
	if err != nil {
		return reviewengine.ReviewVerdict{}, fmt.Errorf("reserve review budget: %w", err)
	}
	if !res.Allowed {
		return reviewengine.ReviewVerdict{}, fmt.Errorf("%w: %s", ErrDailyBudgetExceeded, res.Reason)
	}

	verdict, revErr := engine.Review(ctx, req)
	if revErr != nil {
		_ = s.budget.Release(ctx, res.ReservationID, req.ClaimEpoch)
		return reviewengine.ReviewVerdict{}, revErr
	}
	if settleErr := s.budget.Settle(ctx, core.BudgetSettleRequest{
		ReservationID: res.ReservationID,
		RunID:         runID,
		ClaimEpoch:    req.ClaimEpoch,
		ActualUSD:     verdict.Usage.CostUSD,
	}); settleErr != nil {
		return verdict, fmt.Errorf("settle review budget: %w", settleErr)
	}
	return verdict, nil
}

func (s *Service) persistVerdictBundle(
	ctx context.Context,
	repo string,
	issueNum int,
	prNum int,
	baseSHA string,
	headSHA string,
	promptHash string,
	verdict reviewengine.ReviewVerdict,
) (bool, error) {
	now := s.clock.Now().UTC()
	reviewID := s.idGen.NextID()
	verdictID := s.idGen.NextID()

	rawJSON, err := json.Marshal(verdict)
	if err != nil {
		return false, fmt.Errorf("marshal verdict payload: %w", err)
	}
	lenses := make([]string, len(verdict.LensesRun))
	for i, l := range verdict.LensesRun {
		lenses[i] = string(l)
	}

	prRec := PRReviewRecord{
		ReviewID:        reviewID,
		IdempotencyKey:  verdict.IdempotencyKey,
		Repo:            repo,
		IssueNumber:     ptrInt64(issueNum),
		PRNumber:        ptrInt64(prNum),
		HeadSHA:         headSHA,
		OverallSeverity: string(verdict.OverallSeverity),
		Decision:        string(verdict.Decision),
		CreatedAt:       now,
	}
	vRec := VerdictRecord{
		VerdictID:        verdictID,
		ReviewID:         reviewID,
		IdempotencyKey:   verdict.IdempotencyKey,
		Repo:             repo,
		IssueNumber:      ptrInt64(issueNum),
		PRNumber:         ptrInt64(prNum),
		Mode:             string(verdict.Mode),
		BaseSHA:          baseSHA,
		HeadSHA:          headSHA,
		RiskTier:         string(verdict.Risk.Tier),
		RiskScore:        verdict.Risk.Score,
		OverallSeverity:  string(verdict.OverallSeverity),
		Decision:         string(verdict.Decision),
		SameFamily:       verdict.SameFamily,
		LensesRun:        lenses,
		CostUSD:          verdict.Usage.CostUSD,
		InputTokens:      verdict.Usage.InputTokens,
		CachedTokens:     verdict.Usage.CachedTokens,
		CacheWriteTokens: verdict.Usage.CacheWriteTokens,
		OutputTokens:     verdict.Usage.OutputTokens,
		PromptHash:       promptHash,
		PayloadJSON:      rawJSON,
		CreatedAt:        now,
	}
	fRecs := make([]FindingRecord, len(verdict.Findings))
	for i, f := range verdict.Findings {
		ft := string(f.FindingType)
		if ft == "" {
			ft = string(reviewengine.FindingTypeDefect)
		}
		fRecs[i] = FindingRecord{
			FindingID:       s.idGen.NextID(),
			VerdictID:       verdictID,
			ExternalID:      f.ID,
			Fingerprint:     f.Fingerprint,
			Lens:            string(f.Lens),
			Severity:        string(f.Severity),
			FindingType:     ft,
			IsOmission:      ft == string(reviewengine.FindingTypeOmission),
			BreaksAC:        f.BreaksAC,
			ACID:            f.ACID,
			File:            f.File,
			Line:            f.Line,
			Title:           s.redact(f.Title),
			Message:         s.redact(firstNonEmpty(f.Evidence, f.Title)),
			Evidence:        s.redact(f.Evidence),
			SuggestedFix:    s.redact(f.SuggestedFix),
			Grounded:        true,
			GroundingStatus: "grounded",
			CreatedAt:       now,
		}
	}
	return s.store.SaveReviewBundle(ctx, prRec, vRec, fRecs)
}

func (s *Service) maybeRunPathATests(
	ctx context.Context,
	req PathAReviewRequest,
	pr forge.PullRequest,
	repoCfg config.RepoConfig,
) (*PathATestResult, string, error) {
	sarif := req.Tier0SARIF
	wantTests := req.RunTests || repoCfg.Review.ExternalPRs.RunTier0Tests
	if !wantTests {
		return nil, sarif, nil
	}
	if req.RunTests && !repoCfg.Review.ExternalPRs.RunTier0Tests {
		return nil, sarif, ErrPathATestsDisabled
	}
	if err := CanExecutePathATests(s.allowPathATests, s.pathARuntime, repoCfg); err != nil {
		return nil, sarif, err
	}
	if s.testRunner == nil {
		return nil, sarif, errors.New("reviewservice: PathATestRunner is nil despite run_tier0_tests enabled")
	}
	res, err := s.testRunner.RunTier0Tests(ctx, PathATestRequest{
		Repo:    req.Repo,
		PRNum:   pr.Number,
		BaseSHA: firstNonEmpty(req.BaseSHA, pr.BaseSHA),
		HeadSHA: pr.HeadSHA,
		RunID:   firstNonEmpty(req.RunID, s.idGen.NextID()),
	})
	if err != nil {
		return nil, sarif, fmt.Errorf("run Path A tier-0 tests: %w", err)
	}
	if res.SARIF != "" {
		if sarif == "" {
			sarif = res.SARIF
		} else {
			sarif = sarif + "\n" + res.SARIF
		}
	}
	return &res, sarif, nil
}

func (s *Service) resolvePR(ctx context.Context, req PathAReviewRequest) (forge.PullRequest, error) {
	pr, err := s.forge.GetPullRequest(ctx, req.Repo, req.PRNumber)
	if err != nil {
		return forge.PullRequest{}, fmt.Errorf("fetch pull request %s#%d: %w", req.Repo.String(), req.PRNumber, err)
	}
	if strings.TrimSpace(req.HeadSHA) != "" {
		pr.HeadSHA = strings.TrimSpace(req.HeadSHA)
	}
	if strings.TrimSpace(pr.HeadSHA) == "" {
		return forge.PullRequest{}, fmt.Errorf("%w: pull request %s#%d has empty head_sha", ErrInvalidRequest, req.Repo.String(), req.PRNumber)
	}
	return pr, nil
}

func (s *Service) resolveDiff(ctx context.Context, req PathAReviewRequest, prNumber int64) (string, error) {
	if req.Diff != "" {
		return req.Diff, nil
	}
	diff, err := s.forge.GetPRDiff(ctx, req.Repo, prNumber)
	if err != nil {
		return "", fmt.Errorf("fetch pr diff %s#%d: %w", req.Repo.String(), prNumber, err)
	}
	return diff, nil
}

func (s *Service) resolvePathAEngine(
	ctx context.Context,
	req PathAReviewRequest,
	pr forge.PullRequest,
	baseSHA string,
) (reviewengine.ReviewServicePort, error) {
	if s.engine != nil {
		return s.engine, nil
	}
	if s.llm == nil {
		return nil, errors.New("reviewservice: Engine or LLMCompletionPort is required")
	}
	var reader reviewengine.FileSnapshotReader
	if s.snapshotReaderFactory != nil {
		var err error
		reader, err = s.snapshotReaderFactory(ctx, req, pr)
		if err != nil {
			return nil, fmt.Errorf("build snapshot reader: %w", err)
		}
	} else {
		reader = &ForgeSnapshotReader{
			Forge:   s.forge,
			Repo:    req.Repo,
			HeadSHA: pr.HeadSHA,
			BaseSHA: baseSHA,
		}
	}
	return &reviewengine.Engine{
		LLM:    s.llm,
		Reader: reader,
		Clock:  s.clock,
		IDGen:  s.idGen,
		Primer: s.primerConfig,
	}, nil
}

func (s *Service) loadVerdictJSON(ctx context.Context, idemKey string) (reviewengine.ReviewVerdict, bool, error) {
	rec, ok, err := s.store.GetVerdictByKey(ctx, idemKey)
	if err != nil || !ok {
		return reviewengine.ReviewVerdict{}, ok, err
	}
	if len(rec.PayloadJSON) == 0 {
		return reviewengine.ReviewVerdict{}, false, nil
	}
	var v reviewengine.ReviewVerdict
	if err := json.Unmarshal(rec.PayloadJSON, &v); err != nil {
		return reviewengine.ReviewVerdict{}, false, fmt.Errorf("decode stored verdict %s: %w", idemKey, err)
	}
	return v, true, nil
}

func (s *Service) effectiveRepoConfig(override *config.RepoConfig) config.RepoConfig {
	if override != nil {
		return *override
	}
	return s.defaultRepoConfig
}

func (s *Service) redact(text string) string {
	if s.redactor == nil || text == "" {
		return text
	}
	return s.redactor.Redact(text)
}

func buildPathAReviewRequest(
	req PathAReviewRequest,
	pr forge.PullRequest,
	repoCfg config.RepoConfig,
	baseSHA string,
	runID string,
	diff string,
	tier0SARIF string,
	tol int,
) reviewengine.ReviewRequest {
	writerModel := firstNonEmpty(req.WriterModel, DefaultPathAModel)
	criticModel := firstNonEmpty(req.CriticModel, writerModel)
	return reviewengine.ReviewRequest{
		RepoFullName:           req.Repo.String(),
		PRNumber:               int(pr.Number),
		BaseSHA:                baseSHA,
		HeadSHA:                pr.HeadSHA,
		Mode:                   reviewengine.ReviewModePROnly,
		Publish:                reviewengine.PublishModeServiceManaged,
		RunID:                  runID,
		Pool:                   core.BudgetPoolReviewExternal,
		Diff:                   diff,
		TouchedFiles:           req.TouchedFiles,
		TouchedFileContents:    req.TouchedFileContents,
		TouchedSymbols:         req.TouchedSymbols,
		SkillsText:             req.SkillsText,
		AgentsMD:               req.AgentsMD,
		RepoMap:                req.RepoMap,
		Tier0SARIF:             tier0SARIF,
		UntrustedComments:      req.UntrustedComments,
		RiskInput:              req.RiskInput,
		ReviewConfig:           repoCfg.Review,
		WriterModel:            writerModel,
		LensModel:              firstNonEmpty(req.LensModel, writerModel),
		CriticModel:            criticModel,
		CriticAltModel:         req.CriticAltModel,
		ConfiguredProviders:    req.ConfiguredProviders,
		GroundingLineTolerance: tol,
	}
}

func matchFindingLink(findings []FindingRecord, findingRef, fingerprint string) (*string, string) {
	ref := strings.TrimSpace(findingRef)
	fp := strings.TrimSpace(fingerprint)
	for _, f := range findings {
		if ref != "" && strings.EqualFold(f.ExternalID, ref) {
			id := f.FindingID
			if fp == "" {
				fp = f.Fingerprint
			}
			return &id, fp
		}
		if fp != "" && f.Fingerprint == fp {
			id := f.FindingID
			return &id, fp
		}
	}
	return nil, fp
}

func validatePathARequest(req PathAReviewRequest) error {
	if strings.TrimSpace(req.Repo.Owner) == "" || strings.TrimSpace(req.Repo.Name) == "" {
		return fmt.Errorf("%w: repo owner and name are required", ErrInvalidRequest)
	}
	if req.PRNumber <= 0 {
		return fmt.Errorf("%w: pr_number must be > 0", ErrInvalidRequest)
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// Compile-time interface checks.
var (
	_ reviewengine.ReviewServicePort = (*Service)(nil)
	_ core.ReviewMetricsReader       = (*Service)(nil)
)
