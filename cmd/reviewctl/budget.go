package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const epsilonUSD = 1e-9

type reservationEntry struct {
	id           string
	runID        string
	repo         string
	taskKey      string
	pool         core.BudgetPool
	claimEpoch   int64
	reservedUSD  float64
	settledUSD   float64
	expiresAt    time.Time
	settled      bool
	released     bool
	createdAtUTC time.Time
}

// BudgetSnapshot captures a point-in-time summary of in-memory budget accounting.
type BudgetSnapshot struct {
	TaskCapUSD        float64
	RepoDailyCapUSD   float64
	GlobalDailyCapUSD float64
	ReservedUSD       float64
	SettledUSD        float64
	ActiveHolds       int
	SettledCount      int
	ReleasedCount     int
	DeniedCount       int
}

// MemoryBudgetPort implements core.BudgetPort and core.BudgetLeaseRenewer purely
// in memory with zero database dependencies, enforcing task, repo-daily, and
// global-daily USD caps for stateless reviewctl executions.
type MemoryBudgetPort struct {
	taskCapUSD        float64
	repoDailyCapUSD   float64
	globalDailyCapUSD float64
	clock             core.Clock
	seq               atomic.Uint64

	mu           sync.Mutex
	reservations map[string]*reservationEntry
	deniedCount  int
}

// MemoryBudgetConfig configures hard USD ceilings for MemoryBudgetPort.
type MemoryBudgetConfig struct {
	TaskCapUSD        float64
	RepoDailyCapUSD   float64
	GlobalDailyCapUSD float64
	Clock             core.Clock
}

// NewMemoryBudgetPort constructs a validated in-memory BudgetPort.
func NewMemoryBudgetPort(cfg MemoryBudgetConfig) (*MemoryBudgetPort, error) {
	if err := validateCap("task_cap_usd", cfg.TaskCapUSD); err != nil {
		return nil, err
	}
	if err := validateCap("repo_daily_cap_usd", cfg.RepoDailyCapUSD); err != nil {
		return nil, err
	}
	if err := validateCap("global_daily_cap_usd", cfg.GlobalDailyCapUSD); err != nil {
		return nil, err
	}
	clk := cfg.Clock
	if clk == nil {
		clk = utcSystemClock{}
	}
	return &MemoryBudgetPort{
		taskCapUSD:        cfg.TaskCapUSD,
		repoDailyCapUSD:   cfg.RepoDailyCapUSD,
		globalDailyCapUSD: cfg.GlobalDailyCapUSD,
		clock:             clk,
		reservations:      make(map[string]*reservationEntry),
	}, nil
}

type utcSystemClock struct{}

func (utcSystemClock) Now() time.Time { return time.Now().UTC() }

func validateCap(name string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return fmt.Errorf("memory budget %s must be finite and >= 0, got %v", name, v)
	}
	return nil
}

// CanReserve reports whether req would fit within active task, repo, and global caps.
func (m *MemoryBudgetPort) CanReserve(ctx context.Context, req core.BudgetReserveRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateCap("amount_usd", req.AmountUSD); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	allowed, _, _ := m.checkCapsLocked(req, m.clock.Now().UTC())
	return allowed, nil
}

// Reserve atomically places an in-memory budget hold if all configured caps allow it.
func (m *MemoryBudgetPort) Reserve(ctx context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	if err := ctx.Err(); err != nil {
		return core.BudgetReserveResult{}, err
	}
	if err := validateCap("amount_usd", req.AmountUSD); err != nil {
		return core.BudgetReserveResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now().UTC()
	allowed, reason, remaining := m.checkCapsLocked(req, now)
	if !allowed {
		m.deniedCount++
		return core.BudgetReserveResult{
			Allowed:      false,
			Reason:       reason,
			RemainingUSD: remaining,
		}, nil
	}

	ttl := req.TTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	id := fmt.Sprintf("mem-res-%d", m.seq.Add(1))
	pool := req.Pool
	if pool == "" {
		pool = core.BudgetPoolReviewExternal
	}
	m.reservations[id] = &reservationEntry{
		id:           id,
		runID:        req.RunID,
		repo:         req.RepoFullName,
		taskKey:      req.TaskKey,
		pool:         pool,
		claimEpoch:   req.ClaimEpoch,
		reservedUSD:  req.AmountUSD,
		expiresAt:    now.Add(ttl),
		createdAtUTC: now,
	}
	return core.BudgetReserveResult{
		ReservationID: id,
		Allowed:       true,
		RemainingUSD:  clampNonNegative(remaining - req.AmountUSD),
	}, nil
}

// Settle finalizes a reservation with actual metered USD spend.
func (m *MemoryBudgetPort) Settle(ctx context.Context, req core.BudgetSettleRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateCap("actual_usd", req.ActualUSD); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.reservations[req.ReservationID]
	if !ok {
		return fmt.Errorf("memory budget reservation %q not found", req.ReservationID)
	}
	if entry.released {
		return fmt.Errorf("memory budget reservation %q already released", req.ReservationID)
	}
	if req.ClaimEpoch != 0 && entry.claimEpoch != 0 && entry.claimEpoch != req.ClaimEpoch {
		return errors.New("memory budget claim_epoch mismatch")
	}
	entry.settled = true
	entry.settledUSD += req.ActualUSD
	return nil
}

// Release cancels an active hold so its reserved funds return to the pool.
func (m *MemoryBudgetPort) Release(ctx context.Context, reservationID string, claimEpoch int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.reservations[reservationID]
	if !ok {
		return fmt.Errorf("memory budget reservation %q not found", reservationID)
	}
	if entry.settled {
		return nil
	}
	if claimEpoch != 0 && entry.claimEpoch != 0 && entry.claimEpoch != claimEpoch {
		return errors.New("memory budget claim_epoch mismatch")
	}
	entry.released = true
	return nil
}

// Renew extends the TTL of an active in-memory reservation.
func (m *MemoryBudgetPort) Renew(ctx context.Context, reservationID string, claimEpoch int64, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ttl <= 0 {
		return errors.New("memory budget renew ttl must be > 0")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.reservations[reservationID]
	if !ok {
		return fmt.Errorf("memory budget reservation %q not found", reservationID)
	}
	if entry.released || entry.settled {
		return fmt.Errorf("memory budget reservation %q is no longer active", reservationID)
	}
	if claimEpoch != 0 && entry.claimEpoch != 0 && entry.claimEpoch != claimEpoch {
		return errors.New("memory budget claim_epoch mismatch")
	}
	entry.expiresAt = m.clock.Now().UTC().Add(ttl)
	return nil
}

// Snapshot returns current totals across all reservations.
func (m *MemoryBudgetPort) Snapshot() BudgetSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now().UTC()
	snap := BudgetSnapshot{
		TaskCapUSD:        m.taskCapUSD,
		RepoDailyCapUSD:   m.repoDailyCapUSD,
		GlobalDailyCapUSD: m.globalDailyCapUSD,
		DeniedCount:       m.deniedCount,
	}
	for _, e := range m.reservations {
		switch {
		case e.released:
			snap.ReleasedCount++
		case e.settled:
			snap.SettledCount++
			snap.SettledUSD += e.settledUSD
		case !e.expiresAt.Before(now):
			snap.ActiveHolds++
			snap.ReservedUSD += e.reservedUSD
		}
	}
	return snap
}

func (m *MemoryBudgetPort) checkCapsLocked(req core.BudgetReserveRequest, now time.Time) (bool, string, float64) {
	taskSpent, repoSpent, globalSpent := m.sumExposureLocked(req, now)
	remaining := math.Inf(1)

	if capVal := effectiveCap(m.taskCapUSD, req.TaskCapUSD); capVal > 0 {
		rem := capVal - taskSpent
		remaining = math.Min(remaining, rem)
		if taskSpent+req.AmountUSD > capVal+epsilonUSD {
			return false, fmt.Sprintf("task budget cap exceeded (spent=%.4f req=%.4f cap=%.4f)", taskSpent, req.AmountUSD, capVal), clampNonNegative(rem)
		}
	}
	if capVal := effectiveCap(m.repoDailyCapUSD, req.RepoDailyCapUSD); capVal > 0 {
		rem := capVal - repoSpent
		remaining = math.Min(remaining, rem)
		if repoSpent+req.AmountUSD > capVal+epsilonUSD {
			return false, fmt.Sprintf("repo daily budget cap exceeded (spent=%.4f req=%.4f cap=%.4f)", repoSpent, req.AmountUSD, capVal), clampNonNegative(rem)
		}
	}
	if capVal := effectiveCap(m.globalDailyCapUSD, req.GlobalDailyCapUSD); capVal > 0 {
		rem := capVal - globalSpent
		remaining = math.Min(remaining, rem)
		if globalSpent+req.AmountUSD > capVal+epsilonUSD {
			return false, fmt.Sprintf("global daily budget cap exceeded (spent=%.4f req=%.4f cap=%.4f)", globalSpent, req.AmountUSD, capVal), clampNonNegative(rem)
		}
	}
	if math.IsInf(remaining, 1) {
		remaining = 0
	}
	return true, "", clampNonNegative(remaining)
}

func (m *MemoryBudgetPort) sumExposureLocked(req core.BudgetReserveRequest, now time.Time) (task, repo, global float64) {
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for _, e := range m.reservations {
		amt := activeExposureUSD(e, now, dayStart)
		if amt == 0 {
			continue
		}
		global += amt
		if req.RepoFullName != "" && e.repo == req.RepoFullName {
			repo += amt
		}
		if req.TaskKey != "" && e.taskKey == req.TaskKey {
			task += amt
		}
	}
	return task, repo, global
}

func activeExposureUSD(e *reservationEntry, now, dayStart time.Time) float64 {
	if e.released {
		return 0
	}
	if e.settled {
		if e.createdAtUTC.Before(dayStart) {
			return 0
		}
		return e.settledUSD
	}
	if e.expiresAt.Before(now) {
		return 0
	}
	return e.reservedUSD
}

func effectiveCap(configured, requested float64) float64 {
	switch {
	case configured > 0 && requested > 0:
		return math.Min(configured, requested)
	case configured > 0:
		return configured
	default:
		return requested
	}
}

func clampNonNegative(v float64) float64 {
	if v > 0 {
		return v
	}
	return 0
}

// Compile-time interface verification.
var (
	_ core.BudgetPort         = (*MemoryBudgetPort)(nil)
	_ core.BudgetLeaseRenewer = (*MemoryBudgetPort)(nil)
)
