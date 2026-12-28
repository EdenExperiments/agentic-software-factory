package reviewservice

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

// PublisherConfig configures ReviewPublisher for Path A forge publishing.
type PublisherConfig struct {
	Forge                   forge.GitForgePort
	Tracker                 forge.WorkTrackerPort
	Redactor                *secretclassifier.Classifier
	UseCommitStatusFallback bool
	CheckRunName            string
	CommitStatusContext     string
}

// ReviewPublisher publishes Path A verdicts as neutral Check Runs (or Commit
// Status fallback), idempotent <!-- factory-review:v1 --> comments, and PR
// inline reviews with HTTP 422 fallback.
type ReviewPublisher struct {
	forge                   forge.GitForgePort
	tracker                 forge.WorkTrackerPort
	redactor                *secretclassifier.Classifier
	useCommitStatusFallback bool
	checkRunName            string
	commitStatusContext     string
}

// NewReviewPublisher constructs a ReviewPublisher with safe defaults.
func NewReviewPublisher(cfg PublisherConfig) *ReviewPublisher {
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = secretclassifier.New()
	}
	checkName := strings.TrimSpace(cfg.CheckRunName)
	if checkName == "" {
		checkName = DefaultCheckRunName
	}
	statusCtx := strings.TrimSpace(cfg.CommitStatusContext)
	if statusCtx == "" {
		statusCtx = DefaultCommitStatusContext
	}
	return &ReviewPublisher{
		forge:                   cfg.Forge,
		tracker:                 cfg.Tracker,
		redactor:                redactor,
		useCommitStatusFallback: cfg.UseCommitStatusFallback,
		checkRunName:            checkName,
		commitStatusContext:     statusCtx,
	}
}

// PublishVerdict publishes check run / commit status, inline review (with 422
// fallback), and idempotent <!-- factory-review:v1 --> marker comment.
func (p *ReviewPublisher) PublishVerdict(
	ctx context.Context,
	repo forge.RepoID,
	prNumber int64,
	headSHA string,
	unifiedDiff string,
	verdict reviewengine.ReviewVerdict,
) (PublishResult, error) {
	if p == nil || p.forge == nil {
		return PublishResult{}, errors.New("reviewservice: forge client is required for publishing")
	}

	inlineComments, preFolded := PartitionInlineComments(unifiedDiff, verdict.Findings)
	inlineComments = p.redactInlineComments(inlineComments)

	baseSummary := p.redact(BuildReviewSummaryMarkdown(verdict, preFolded))
	res := PublishResult{
		CheckRunName:        p.checkRunName,
		CheckRunConclusion:  "neutral",
		FoldedFindingsCount: len(preFolded),
		SummaryBody:         baseSummary,
	}

	if err := p.publishCheckOrStatus(ctx, repo, headSHA, verdict, baseSummary, &res); err != nil {
		return res, err
	}

	reviewBody := baseSummary
	used422, usedSelfReview, reviewID, err := p.submitReviewWithFallback(ctx, repo, prNumber, headSHA, baseSummary, inlineComments)
	if err != nil {
		return res, err
	}
	res.ReviewID = reviewID
	res.UsedInline422Fallback = used422
	res.UsedSelfReviewFallback = usedSelfReview
	if used422 || usedSelfReview {
		if len(inlineComments) > 0 {
			reviewBody = p.redact(FoldInlineCommentsIntoSummary(baseSummary, inlineComments))
			res.FoldedFindingsCount += len(inlineComments)
		}
		res.InlineCommentsPosted = 0
		res.SummaryBody = reviewBody
	} else {
		res.InlineCommentsPosted = len(inlineComments)
	}

	if err := p.publishMarkerAndLabel(ctx, repo, prNumber, reviewBody, verdict.Decision, usedSelfReview, &res); err != nil {
		return res, err
	}
	return res, nil
}

func (p *ReviewPublisher) publishMarkerAndLabel(ctx context.Context, repo forge.RepoID, prNumber int64, body string, decision reviewengine.Decision, usedSelfReview bool, res *PublishResult) error {
	if usedSelfReview && p.tracker == nil {
		return errors.New("pat self-review fallback requires tracker for marker comment and label")
	}
	if p.tracker == nil {
		return nil
	}
	cm, err := p.tracker.UpsertMarkerComment(ctx, repo, prNumber, ReviewMarker, body)
	if err != nil {
		return fmt.Errorf("upsert marker comment: %w", err)
	}
	res.MarkerCommentID = cm.ID
	if !usedSelfReview {
		return nil
	}
	addLbl, remLbl := LabelReviewApproved, LabelChangesRequested
	if decision == reviewengine.DecisionSendBack {
		addLbl, remLbl = LabelChangesRequested, LabelReviewApproved
	}
	if err := p.tracker.AddLabels(ctx, repo, prNumber, []string{addLbl}); err != nil {
		return fmt.Errorf("apply pat self-review fallback label: %w", err)
	}
	_ = p.tracker.RemoveLabel(ctx, repo, prNumber, remLbl)
	res.SelfReviewLabel = addLbl
	return nil
}

func (p *ReviewPublisher) publishCheckOrStatus(
	ctx context.Context,
	repo forge.RepoID,
	headSHA string,
	verdict reviewengine.ReviewVerdict,
	summary string,
	res *PublishResult,
) error {
	title := formatCheckTitle(verdict)
	if p.useCommitStatusFallback {
		return p.publishCommitStatus(ctx, repo, headSHA, title, res)
	}

	cr, err := p.forge.UpsertCheckRun(ctx, repo, forge.CheckRunInput{
		Name:       p.checkRunName,
		HeadSHA:    headSHA,
		Status:     "completed",
		Conclusion: "neutral",
		Title:      title,
		Summary:    summary,
		ExternalID: verdict.IdempotencyKey,
	})
	if err == nil {
		res.CheckRunID = cr.ID
		res.CheckRunConclusion = cr.Conclusion
		if res.CheckRunConclusion == "" {
			res.CheckRunConclusion = "neutral"
		}
		return nil
	}
	if !isCheckRunUnsupportedError(err) {
		return fmt.Errorf("upsert check run: %w", err)
	}
	return p.publishCommitStatus(ctx, repo, headSHA, title, res)
}

func (p *ReviewPublisher) publishCommitStatus(
	ctx context.Context,
	repo forge.RepoID,
	headSHA string,
	description string,
	res *PublishResult,
) error {
	cs, err := p.forge.CreateCommitStatus(ctx, repo, forge.CommitStatusInput{
		SHA:         headSHA,
		State:       "success",
		Context:     p.commitStatusContext,
		Description: truncateRunes(description, 140),
	})
	if err != nil {
		return fmt.Errorf("create commit status fallback: %w", err)
	}
	res.UsedCommitStatusFallback = true
	res.CommitStatusID = cs.ID
	res.CheckRunConclusion = "neutral"
	return nil
}

func (p *ReviewPublisher) submitReviewWithFallback(
	ctx context.Context,
	repo forge.RepoID,
	prNumber int64,
	headSHA string,
	summaryBody string,
	inline []forge.InlineComment,
) (used422 bool, usedSelfReview bool, reviewID int64, err error) {
	rev, err := p.forge.SubmitPRReview(ctx, repo, prNumber, forge.PRReviewInput{
		CommitID: headSHA,
		Event:    "COMMENT",
		Body:     summaryBody,
		Comments: inline,
	})
	if err == nil {
		return false, false, rev.ID, nil
	}
	if p.useCommitStatusFallback && isSelfReviewError(err) {
		return false, true, 0, nil
	}
	if !isHTTPStatus(err, 422) || len(inline) == 0 {
		return false, false, 0, fmt.Errorf("submit pr review: %w", err)
	}

	fallbackBody := p.redact(FoldInlineCommentsIntoSummary(summaryBody, inline))
	retried, retryErr := p.forge.SubmitPRReview(ctx, repo, prNumber, forge.PRReviewInput{
		CommitID: headSHA,
		Event:    "COMMENT",
		Body:     fallbackBody,
	})
	if retryErr != nil {
		if p.useCommitStatusFallback && isSelfReviewError(retryErr) {
			return true, true, 0, nil
		}
		return true, false, 0, fmt.Errorf("submit pr review 422 fallback: %w", retryErr)
	}
	return true, false, retried.ID, nil
}

func isSelfReviewError(err error) bool {
	return isHTTPStatus(err, 422) && strings.Contains(strings.ToLower(err.Error()), "own pull request")
}

// BuildReviewSummaryMarkdown formats a scannable Path A PR review summary body
// prefixed with ReviewMarker for idempotent comment upserts.
func BuildReviewSummaryMarkdown(verdict reviewengine.ReviewVerdict, folded []reviewengine.Finding) string {
	var b strings.Builder
	b.WriteString(ReviewMarker)
	b.WriteString("\n## Factory Review Summary\n\n")
	fmt.Fprintf(&b, "- **Risk:** `%s` (score %d)\n", verdict.Risk.Tier, verdict.Risk.Score)
	fmt.Fprintf(&b, "- **Severity / Decision:** `%s` / `%s`\n", verdict.OverallSeverity, verdict.Decision)
	fmt.Fprintf(&b, "- **Findings:** %d\n", len(verdict.Findings))
	fmt.Fprintf(&b, "- **Critic `same_family`:** `%t`\n", verdict.SameFamily)
	if len(verdict.LensesRun) > 0 {
		names := make([]string, len(verdict.LensesRun))
		for i, l := range verdict.LensesRun {
			names[i] = string(l)
		}
		fmt.Fprintf(&b, "- **Lenses Run:** `%s`\n", strings.Join(names, "`, `"))
	}
	fmt.Fprintf(&b, "- **Cache Hit:** %.1f%% | **Cost:** $%.4f\n", verdict.Usage.CacheHitRate()*100, verdict.Usage.CostUSD)
	fmt.Fprintf(&b, "- **Idempotency Key:** `%s`\n", verdict.IdempotencyKey)
	if len(verdict.Risk.Triggers) > 0 {
		fmt.Fprintf(&b, "- **Risk Triggers:** `%s`\n", strings.Join(verdict.Risk.Triggers, "`, `"))
	}
	if len(folded) > 0 {
		return FoldFindingsIntoSummary(b.String(), folded)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (p *ReviewPublisher) redact(s string) string {
	if p.redactor == nil || s == "" {
		return s
	}
	return p.redactor.Redact(s)
}

func (p *ReviewPublisher) redactInlineComments(in []forge.InlineComment) []forge.InlineComment {
	if len(in) == 0 {
		return nil
	}
	out := make([]forge.InlineComment, len(in))
	for i, cm := range in {
		cm.Body = p.redact(cm.Body)
		out[i] = cm
	}
	return out
}

func formatCheckTitle(v reviewengine.ReviewVerdict) string {
	return fmt.Sprintf("Factory Review: %s (%d findings, risk=%s)", v.OverallSeverity, len(v.Findings), v.Risk.Tier)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

type httpStatusCoder interface {
	HTTPStatusCode() int
}

type statusCoder interface {
	StatusCode() int
}

func isHTTPStatus(err error, want int) bool {
	code, ok := extractHTTPStatus(err)
	return ok && code == want
}

func isCheckRunUnsupportedError(err error) bool {
	code, ok := extractHTTPStatus(err)
	if ok && (code == 403 || code == 404 || code == 501) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "resource not accessible by personal access token") ||
		strings.Contains(msg, "check runs not supported")
}

func extractHTTPStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var hsc httpStatusCoder
	if errors.As(err, &hsc) {
		return hsc.HTTPStatusCode(), true
	}
	var sc statusCoder
	if errors.As(err, &sc) {
		return sc.StatusCode(), true
	}
	msg := err.Error()
	for _, pair := range []struct {
		sub  string
		code int
	}{
		{"status 403", 403},
		{"status 404", 404},
		{"status 422", 422},
		{"status 501", 501},
	} {
		if strings.Contains(msg, pair.sub) {
			return pair.code, true
		}
	}
	return 0, false
}
