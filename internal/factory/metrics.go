package factory

import (
	"context"
	"sync"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

// MetricsTracker tracks in-process North-Star Factory execution, cache,
// Tier-0 first-pass rate, and PR lifecycle metrics.
type MetricsTracker struct {
	mu               sync.Mutex
	mergedPRs        int64
	closedUnmergedPR int64
	tier0Total       int64
	tier0FirstPass   int64
	totalInput       int64
	totalCacheRead   int64
	totalCacheWrite  int64
	totalSpendUSD    float64
}

// NewMetricsTracker constructs an empty MetricsTracker.
func NewMetricsTracker() *MetricsTracker {
	return &MetricsTracker{}
}

// RecordTier0Outcome records a Tier-0 gate evaluation for FirstPassTier0Rate tracking.
func (m *MetricsTracker) RecordTier0Outcome(attempt int, passed bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if attempt <= 1 {
		m.tier0Total++
		if passed {
			m.tier0FirstPass++
		}
	}
}

// RecordUsage records 4-bucket LLM token counts and USD spend.
func (m *MetricsTracker) RecordUsage(u core.LLMUsage) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if u.InputTokens > 0 {
		m.totalInput += u.InputTokens
	}
	if u.CacheReadTokens > 0 {
		m.totalCacheRead += u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		m.totalCacheWrite += u.CacheWriteTokens
	}
	if u.CostUSD > 0 {
		m.totalSpendUSD += u.CostUSD
	}
}

// RecordPRMerged increments the merged PR counter.
func (m *MetricsTracker) RecordPRMerged() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mergedPRs++
}

// RecordPRClosedUnmerged increments the closed-unmerged PR counter.
func (m *MetricsTracker) RecordPRClosedUnmerged() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closedUnmergedPR++
}

// Snapshot combines persisted store counts with runtime token, cache, and Tier-0 counters.
func (m *MetricsTracker) Snapshot(storeStats MetricsStoreStats) core.FactoryMetricsSnapshot {
	snap := core.FactoryMetricsSnapshot{
		ActiveRuns:        storeStats.ActiveRuns,
		QueuedTasks:       storeStats.QueuedTasks,
		BlockedTasks:      storeStats.BlockedTasks,
		MergedPRs:         storeStats.MergedPRs,
		ClosedUnmergedPRs: storeStats.ClosedUnmergedPRs,
		TotalSpendUSD:     storeStats.TotalSpendUSD,
	}
	if m == nil {
		return snap
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mergedPRs > snap.MergedPRs {
		snap.MergedPRs = m.mergedPRs
	}
	if m.closedUnmergedPR > snap.ClosedUnmergedPRs {
		snap.ClosedUnmergedPRs = m.closedUnmergedPR
	}
	if m.totalSpendUSD > snap.TotalSpendUSD {
		snap.TotalSpendUSD = m.totalSpendUSD
	}
	if m.tier0Total > 0 {
		snap.FirstPassTier0Rate = float64(m.tier0FirstPass) / float64(m.tier0Total)
	}
	denom := m.totalInput + m.totalCacheRead + m.totalCacheWrite
	if denom > 0 {
		snap.CacheHitRate = float64(m.totalCacheRead) / float64(denom)
		snap.CacheWriteRatio = float64(m.totalCacheWrite) / float64(denom)
	}
	return snap
}

// ReadFactoryMetrics implements core.FactoryMetricsReader for Ops status and Prometheus metrics.
func (s *Service) ReadFactoryMetrics(ctx context.Context) (core.FactoryMetricsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return core.FactoryMetricsSnapshot{}, err
	}
	var storeStats MetricsStoreStats
	if s.backend != nil {
		var err error
		storeStats, err = s.backend.ReadMetricsStats(ctx)
		if err != nil {
			return core.FactoryMetricsSnapshot{}, err
		}
	}
	return s.metrics.Snapshot(storeStats), nil
}
