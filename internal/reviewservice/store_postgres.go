package reviewservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

// PostgresStore persists review records strictly inside the review.* schema
// using a review_role-scoped *pgxpool.Pool (matching 0001_slice2_core.sql and
// 0002_slice3_review.sql).
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore constructs a PostgresStore backed by a review_role pool.
func NewPostgresStore(pool *pgxpool.Pool) (*PostgresStore, error) {
	if pool == nil {
		return nil, errors.New("reviewservice: postgres pool must not be nil")
	}
	return &PostgresStore{pool: pool}, nil
}

// GetPRReviewByKey looks up a review.pr_reviews row by idempotency_key.
func (s *PostgresStore) GetPRReviewByKey(ctx context.Context, idempotencyKey string) (PRReviewRecord, bool, error) {
	const q = `
		SELECT review_id, idempotency_key, repo, issue_number, pr_number, head_sha, overall_severity, decision, created_at
		FROM review.pr_reviews
		WHERE idempotency_key = $1`
	var rec PRReviewRecord
	err := s.pool.QueryRow(ctx, q, idempotencyKey).Scan(
		&rec.ReviewID,
		&rec.IdempotencyKey,
		&rec.Repo,
		&rec.IssueNumber,
		&rec.PRNumber,
		&rec.HeadSHA,
		&rec.OverallSeverity,
		&rec.Decision,
		&rec.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PRReviewRecord{}, false, nil
	}
	if err != nil {
		return PRReviewRecord{}, false, fmt.Errorf("query review.pr_reviews: %w", err)
	}
	return rec, true, nil
}

// SaveReviewBundle atomically inserts review.pr_reviews, review.verdicts, and
// review.findings within one review_role transaction. Returns (false, nil) on
// duplicate idempotency_key without failing.
func (s *PostgresStore) SaveReviewBundle(
	ctx context.Context,
	review PRReviewRecord,
	verdict VerdictRecord,
	findings []FindingRecord,
) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin review bundle tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	inserted, err := insertPRReviewTx(ctx, tx, review)
	if err != nil {
		return false, err
	}
	if !inserted {
		return false, nil
	}
	if err := insertVerdictTx(ctx, tx, verdict); err != nil {
		return false, err
	}
	for _, f := range findings {
		if err := insertFindingTx(ctx, tx, f); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit review bundle tx: %w", err)
	}
	return true, nil
}

func insertPRReviewTx(ctx context.Context, tx pgx.Tx, r PRReviewRecord) (bool, error) {
	const q = `
		INSERT INTO review.pr_reviews (
			review_id, idempotency_key, repo, issue_number, pr_number, head_sha, overall_severity, decision, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (idempotency_key) DO NOTHING`
	tag, err := tx.Exec(ctx, q,
		r.ReviewID,
		r.IdempotencyKey,
		r.Repo,
		r.IssueNumber,
		r.PRNumber,
		r.HeadSHA,
		r.OverallSeverity,
		r.Decision,
		nonZeroTime(r.CreatedAt),
	)
	if err != nil {
		return false, fmt.Errorf("insert review.pr_reviews: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func insertVerdictTx(ctx context.Context, tx pgx.Tx, v VerdictRecord) error {
	payload := v.PayloadJSON
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	lenses := v.LensesRun
	if lenses == nil {
		lenses = []string{}
	}
	const q = `
		INSERT INTO review.verdicts (
			verdict_id, review_id, idempotency_key, repo, issue_number, pr_number, mode,
			base_sha, head_sha, risk_tier, risk_score, overall_severity, decision, same_family,
			lenses_run, cost_usd, input_tokens, cached_tokens, cache_write_tokens, output_tokens,
			prompt_hash, payload_json, created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13, $14,
			$15, $16, $17, $18, $19, $20,
			$21, $22::jsonb, $23
		)`
	_, err := tx.Exec(ctx, q,
		v.VerdictID,
		v.ReviewID,
		v.IdempotencyKey,
		v.Repo,
		v.IssueNumber,
		v.PRNumber,
		v.Mode,
		v.BaseSHA,
		v.HeadSHA,
		v.RiskTier,
		v.RiskScore,
		v.OverallSeverity,
		v.Decision,
		v.SameFamily,
		lenses,
		v.CostUSD,
		v.InputTokens,
		v.CachedTokens,
		v.CacheWriteTokens,
		v.OutputTokens,
		v.PromptHash,
		[]byte(payload),
		nonZeroTime(v.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert review.verdicts: %w", err)
	}
	return nil
}

func insertFindingTx(ctx context.Context, tx pgx.Tx, f FindingRecord) error {
	// Note: is_omission is GENERATED ALWAYS AS (finding_type = 'omission') STORED in 0002_slice3_review.sql.
	findingType := f.FindingType
	if findingType == "" {
		findingType = "defect"
	}
	groundingStatus := f.GroundingStatus
	if groundingStatus == "" {
		if f.Grounded {
			groundingStatus = "grounded"
		} else {
			groundingStatus = "pending"
		}
	}
	const q = `
		INSERT INTO review.findings (
			finding_id, verdict_id, external_id, fingerprint, lens, severity, finding_type,
			breaks_ac, ac_id, file, line, title, message, evidence, suggested_fix,
			grounded, grounding_status, created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13, $14, $15,
			$16, $17, $18
		)`
	_, err := tx.Exec(ctx, q,
		f.FindingID,
		f.VerdictID,
		f.ExternalID,
		f.Fingerprint,
		f.Lens,
		f.Severity,
		findingType,
		f.BreaksAC,
		f.ACID,
		f.File,
		f.Line,
		f.Title,
		f.Message,
		f.Evidence,
		f.SuggestedFix,
		f.Grounded,
		groundingStatus,
		nonZeroTime(f.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert review.findings: %w", err)
	}
	return nil
}

// GetVerdictByKey looks up a review.verdicts row by idempotency_key.
func (s *PostgresStore) GetVerdictByKey(ctx context.Context, idempotencyKey string) (VerdictRecord, bool, error) {
	const q = `
		SELECT verdict_id, review_id, idempotency_key, repo, issue_number, pr_number, mode,
		       base_sha, head_sha, risk_tier, risk_score, overall_severity, decision, same_family,
		       lenses_run, cost_usd::double precision, input_tokens, cached_tokens, cache_write_tokens, output_tokens,
		       prompt_hash, payload_json, created_at
		FROM review.verdicts
		WHERE idempotency_key = $1`
	var (
		rec     VerdictRecord
		payload []byte
	)
	err := s.pool.QueryRow(ctx, q, idempotencyKey).Scan(
		&rec.VerdictID,
		&rec.ReviewID,
		&rec.IdempotencyKey,
		&rec.Repo,
		&rec.IssueNumber,
		&rec.PRNumber,
		&rec.Mode,
		&rec.BaseSHA,
		&rec.HeadSHA,
		&rec.RiskTier,
		&rec.RiskScore,
		&rec.OverallSeverity,
		&rec.Decision,
		&rec.SameFamily,
		&rec.LensesRun,
		&rec.CostUSD,
		&rec.InputTokens,
		&rec.CachedTokens,
		&rec.CacheWriteTokens,
		&rec.OutputTokens,
		&rec.PromptHash,
		&payload,
		&rec.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return VerdictRecord{}, false, nil
	}
	if err != nil {
		return VerdictRecord{}, false, fmt.Errorf("query review.verdicts: %w", err)
	}
	rec.PayloadJSON = json.RawMessage(payload)
	return rec, true, nil
}

// ListFindingsByVerdict returns all review.findings rows for verdictID ordered by created_at.
func (s *PostgresStore) ListFindingsByVerdict(ctx context.Context, verdictID string) ([]FindingRecord, error) {
	const q = `
		SELECT finding_id, verdict_id, external_id, fingerprint, lens, severity, finding_type, is_omission,
		       breaks_ac, ac_id, file, line, title, message, evidence, suggested_fix,
		       grounded, grounding_status, created_at
		FROM review.findings
		WHERE verdict_id = $1
		ORDER BY created_at ASC, finding_id ASC`
	rows, err := s.pool.Query(ctx, q, verdictID)
	if err != nil {
		return nil, fmt.Errorf("query review.findings: %w", err)
	}
	defer rows.Close()

	var out []FindingRecord
	for rows.Next() {
		var f FindingRecord
		if err := rows.Scan(
			&f.FindingID,
			&f.VerdictID,
			&f.ExternalID,
			&f.Fingerprint,
			&f.Lens,
			&f.Severity,
			&f.FindingType,
			&f.IsOmission,
			&f.BreaksAC,
			&f.ACID,
			&f.File,
			&f.Line,
			&f.Title,
			&f.Message,
			&f.Evidence,
			&f.SuggestedFix,
			&f.Grounded,
			&f.GroundingStatus,
			&f.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan review.findings: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review.findings: %w", err)
	}
	return out, nil
}

// SaveFeedbackRating idempotently inserts a parsed review-rating: row into review.feedback_ratings.
func (s *PostgresStore) SaveFeedbackRating(ctx context.Context, rec FeedbackRatingRecord) (bool, error) {
	const q = `
		INSERT INTO review.feedback_ratings (
			rating_id, review_id, verdict_id, finding_id, idempotency_key,
			fingerprint, rating, rater, comment_ref, comment_body, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (idempotency_key) DO NOTHING`
	tag, err := s.pool.Exec(ctx, q,
		rec.RatingID,
		rec.ReviewID,
		rec.VerdictID,
		rec.FindingID,
		rec.IdempotencyKey,
		rec.Fingerprint,
		rec.Rating,
		rec.Rater,
		rec.CommentRef,
		rec.CommentBody,
		nonZeroTime(rec.CreatedAt),
	)
	if err != nil {
		return false, fmt.Errorf("insert review.feedback_ratings: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ListFeedbackRatingsByReview returns all ratings linked to reviewID.
func (s *PostgresStore) ListFeedbackRatingsByReview(ctx context.Context, reviewID string) ([]FeedbackRatingRecord, error) {
	const q = `
		SELECT rating_id, review_id, verdict_id, finding_id, idempotency_key,
		       fingerprint, rating, rater, comment_ref, comment_body, created_at
		FROM review.feedback_ratings
		WHERE review_id = $1
		ORDER BY created_at ASC, rating_id ASC`
	rows, err := s.pool.Query(ctx, q, reviewID)
	if err != nil {
		return nil, fmt.Errorf("query review.feedback_ratings: %w", err)
	}
	defer rows.Close()

	var out []FeedbackRatingRecord
	for rows.Next() {
		var r FeedbackRatingRecord
		if err := rows.Scan(
			&r.RatingID,
			&r.ReviewID,
			&r.VerdictID,
			&r.FindingID,
			&r.IdempotencyKey,
			&r.Fingerprint,
			&r.Rating,
			&r.Rater,
			&r.CommentRef,
			&r.CommentBody,
			&r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan review.feedback_ratings: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review.feedback_ratings: %w", err)
	}
	return out, nil
}

// CountReviewsSince counts Path A (pr_only) verdicts recorded for repo since the given timestamp.
func (s *PostgresStore) CountReviewsSince(ctx context.Context, repo string, since time.Time) (int64, error) {
	const q = `
		SELECT COUNT(*)::bigint
		FROM review.verdicts
		WHERE repo = $1 AND mode = 'pr_only' AND created_at >= $2`
	var count int64
	if err := s.pool.QueryRow(ctx, q, repo, since).Scan(&count); err != nil {
		return 0, fmt.Errorf("count review.verdicts since: %w", err)
	}
	return count, nil
}

// SumSpendSince sums Path A (pr_only) verdict cost_usd for repo since the given timestamp.
func (s *PostgresStore) SumSpendSince(ctx context.Context, repo string, since time.Time) (float64, error) {
	const q = `
		SELECT COALESCE(SUM(cost_usd), 0)::double precision
		FROM review.verdicts
		WHERE repo = $1 AND mode = 'pr_only' AND created_at >= $2`
	var total float64
	if err := s.pool.QueryRow(ctx, q, repo, since).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum review.verdicts cost since: %w", err)
	}
	return total, nil
}

// ReadReviewMetrics implements core.ReviewMetricsReader strictly over review.verdicts.
func (s *PostgresStore) ReadReviewMetrics(ctx context.Context) (core.ReviewMetricsSnapshot, error) {
	const q = `
		SELECT
			COUNT(*)::bigint,
			COUNT(*) FILTER (WHERE decision = 'send_back')::bigint,
			COALESCE(SUM(cost_usd), 0)::double precision,
			COALESCE(SUM(input_tokens), 0)::bigint,
			COALESCE(SUM(cached_tokens), 0)::bigint
		FROM review.verdicts`
	var (
		snap        core.ReviewMetricsSnapshot
		totalInput  int64
		totalCached int64
	)
	if err := s.pool.QueryRow(ctx, q).Scan(
		&snap.TotalReviews,
		&snap.SendBacks,
		&snap.TotalSpendUSD,
		&totalInput,
		&totalCached,
	); err != nil {
		return core.ReviewMetricsSnapshot{}, fmt.Errorf("read review metrics: %w", err)
	}
	if denom := totalInput + totalCached; denom > 0 {
		snap.CacheHitRate = float64(totalCached) / float64(denom)
	}
	if snap.TotalReviews > 0 {
		snap.AvgRounds = 1
	}
	return snap, nil
}

func nonZeroTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// Compile-time checks.
var (
	_ Store                    = (*PostgresStore)(nil)
	_ core.ReviewMetricsReader = (*PostgresStore)(nil)
)
