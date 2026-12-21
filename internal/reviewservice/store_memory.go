package reviewservice

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

// MemoryStore is a concurrency-safe in-memory implementation of Store for unit
// tests and dry-run execution without PostgreSQL.
type MemoryStore struct {
	mu            sync.RWMutex
	reviewsByKey  map[string]PRReviewRecord
	reviewsByID   map[string]PRReviewRecord
	verdictsByKey map[string]VerdictRecord
	verdictsByID  map[string]VerdictRecord
	findingsByVID map[string][]FindingRecord
	ratingsByKey  map[string]FeedbackRatingRecord
	ratingsByRID  map[string][]FeedbackRatingRecord
}

// NewMemoryStore initializes an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		reviewsByKey:  make(map[string]PRReviewRecord),
		reviewsByID:   make(map[string]PRReviewRecord),
		verdictsByKey: make(map[string]VerdictRecord),
		verdictsByID:  make(map[string]VerdictRecord),
		findingsByVID: make(map[string][]FindingRecord),
		ratingsByKey:  make(map[string]FeedbackRatingRecord),
		ratingsByRID:  make(map[string][]FeedbackRatingRecord),
	}
}

// GetPRReviewByKey looks up a review.pr_reviews record by idempotency_key.
func (m *MemoryStore) GetPRReviewByKey(ctx context.Context, idempotencyKey string) (PRReviewRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return PRReviewRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.reviewsByKey[idempotencyKey]
	if !ok {
		return PRReviewRecord{}, false, nil
	}
	return clonePRReview(rec), true, nil
}

// SaveReviewBundle atomically stores review, verdict, and findings, returning
// (false, nil) if idempotency_key already exists.
func (m *MemoryStore) SaveReviewBundle(
	ctx context.Context,
	review PRReviewRecord,
	verdict VerdictRecord,
	findings []FindingRecord,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.reviewsByKey[review.IdempotencyKey]; exists {
		return false, nil
	}
	if _, exists := m.verdictsByKey[verdict.IdempotencyKey]; exists {
		return false, nil
	}

	rCopy := clonePRReview(review)
	vCopy := cloneVerdict(verdict)
	m.reviewsByKey[rCopy.IdempotencyKey] = rCopy
	m.reviewsByID[rCopy.ReviewID] = rCopy
	m.verdictsByKey[vCopy.IdempotencyKey] = vCopy
	m.verdictsByID[vCopy.VerdictID] = vCopy

	fCopies := make([]FindingRecord, len(findings))
	for i, f := range findings {
		f.IsOmission = f.FindingType == "omission"
		fCopies[i] = f
	}
	m.findingsByVID[vCopy.VerdictID] = fCopies
	return true, nil
}

// GetVerdictByKey looks up a review.verdicts record by idempotency_key.
func (m *MemoryStore) GetVerdictByKey(ctx context.Context, idempotencyKey string) (VerdictRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return VerdictRecord{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.verdictsByKey[idempotencyKey]
	if !ok {
		return VerdictRecord{}, false, nil
	}
	return cloneVerdict(rec), true, nil
}

// ListFindingsByVerdict returns all stored findings for a verdict_id.
func (m *MemoryStore) ListFindingsByVerdict(ctx context.Context, verdictID string) ([]FindingRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.findingsByVID[verdictID]), nil
}

// SaveFeedbackRating stores a feedback rating idempotently by idempotency_key.
func (m *MemoryStore) SaveFeedbackRating(ctx context.Context, rec FeedbackRatingRecord) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.ratingsByKey[rec.IdempotencyKey]; exists {
		return false, nil
	}
	cp := cloneFeedbackRating(rec)
	m.ratingsByKey[cp.IdempotencyKey] = cp
	m.ratingsByRID[cp.ReviewID] = append(m.ratingsByRID[cp.ReviewID], cp)
	return true, nil
}

// ListFeedbackRatingsByReview returns all stored feedback ratings for a review_id.
func (m *MemoryStore) ListFeedbackRatingsByReview(ctx context.Context, reviewID string) ([]FeedbackRatingRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.ratingsByRID[reviewID]
	out := make([]FeedbackRatingRecord, len(src))
	for i, r := range src {
		out[i] = cloneFeedbackRating(r)
	}
	return out, nil
}

// CountReviewsSince counts Path A (pr_only) reviews recorded for repo at or after since.
func (m *MemoryStore) CountReviewsSince(ctx context.Context, repo string, since time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var count int64
	for _, v := range m.verdictsByID {
		if v.Repo == repo && v.Mode == "pr_only" && !v.CreatedAt.Before(since) {
			count++
		}
	}
	return count, nil
}

// SumSpendSince sums Path A (pr_only) review USD spend for repo at or after since.
func (m *MemoryStore) SumSpendSince(ctx context.Context, repo string, since time.Time) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var total float64
	for _, v := range m.verdictsByID {
		if v.Repo == repo && v.Mode == "pr_only" && !v.CreatedAt.Before(since) {
			total += v.CostUSD
		}
	}
	return total, nil
}

// ReadReviewMetrics computes aggregated ReviewMetricsSnapshot across all verdicts.
func (m *MemoryStore) ReadReviewMetrics(ctx context.Context) (core.ReviewMetricsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return core.ReviewMetricsSnapshot{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var (
		snap         core.ReviewMetricsSnapshot
		totalInput   int64
		totalCached  int64
		reviewsCount int64
	)
	for _, v := range m.verdictsByID {
		reviewsCount++
		if v.Decision == "send_back" {
			snap.SendBacks++
		}
		snap.TotalSpendUSD += v.CostUSD
		totalInput += v.InputTokens
		totalCached += v.CachedTokens
	}
	snap.TotalReviews = reviewsCount
	if denom := totalInput + totalCached; denom > 0 {
		snap.CacheHitRate = float64(totalCached) / float64(denom)
	}
	if reviewsCount > 0 {
		snap.AvgRounds = 1
	}
	return snap, nil
}

func clonePRReview(r PRReviewRecord) PRReviewRecord {
	r.IssueNumber = cloneInt64Ptr(r.IssueNumber)
	r.PRNumber = cloneInt64Ptr(r.PRNumber)
	return r
}

func cloneVerdict(v VerdictRecord) VerdictRecord {
	v.IssueNumber = cloneInt64Ptr(v.IssueNumber)
	v.PRNumber = cloneInt64Ptr(v.PRNumber)
	v.LensesRun = slices.Clone(v.LensesRun)
	if v.PayloadJSON != nil {
		v.PayloadJSON = json.RawMessage(slices.Clone(v.PayloadJSON))
	}
	return v
}

func cloneFeedbackRating(r FeedbackRatingRecord) FeedbackRatingRecord {
	r.VerdictID = cloneStringPtr(r.VerdictID)
	r.FindingID = cloneStringPtr(r.FindingID)
	return r
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Compile-time checks.
var (
	_ Store                    = (*MemoryStore)(nil)
	_ core.ReviewMetricsReader = (*MemoryStore)(nil)
)
