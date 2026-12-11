package ops

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	// DefaultBudgetReservationTTL is the default lease duration for budget holds.
	DefaultBudgetReservationTTL = 30 * time.Minute

	budgetAdvisoryLockKey = "ops:budget:global"
	usdEpsilon            = 1e-9
)

type reservationStatus string

const (
	statusReserved reservationStatus = "reserved"
	statusSettled  reservationStatus = "settled"
	statusReleased reservationStatus = "released"
	statusExpired  reservationStatus = "expired"
)

// BudgetConfig configures defaults and time/ID injection for MemoryBudgetStore
// and PostgresBudgetStore.
type BudgetConfig struct {
	Clock                    core.Clock
	IDGen                    core.IDGen
	DefaultTTL               time.Duration
	DefaultTaskCapUSD        float64
	DefaultRepoDailyCapUSD   float64
	DefaultGlobalDailyCapUSD float64
}

// BudgetMetricsSnapshot summarizes active holds, daily spend, and ledger state
// for /api/ops/status and Prometheus /metrics exposition.
type BudgetMetricsSnapshot struct {
	ActiveReservations       int            `json:"active_reservations"`
	ActiveReservedUSD        float64        `json:"active_reserved_usd"`
	DailyTotalSpendUSD       float64        `json:"daily_total_spend_usd"`
	DailyFactorySpendUSD     float64        `json:"daily_factory_spend_usd"`
	DailyReviewExternalSpend float64        `json:"daily_review_external_spend_usd"`
	StatusCounts             map[string]int `json:"status_counts"`
}

// BudgetMetricsReader provides read-only budget ledger metrics to Ops endpoints.
type BudgetMetricsReader interface {
	ReadBudgetMetrics(ctx context.Context) (BudgetMetricsSnapshot, error)
}

type normalizedBudgetConfig struct {
	clock                    core.Clock
	idGen                    core.IDGen
	defaultTTL               time.Duration
	defaultTaskCapUSD        float64
	defaultRepoDailyCapUSD   float64
	defaultGlobalDailyCapUSD float64
}

func normalizeBudgetConfig(cfg BudgetConfig) (normalizedBudgetConfig, error) {
	if !isValidNonNegFloat(cfg.DefaultTaskCapUSD) ||
		!isValidNonNegFloat(cfg.DefaultRepoDailyCapUSD) ||
		!isValidNonNegFloat(cfg.DefaultGlobalDailyCapUSD) {
		return normalizedBudgetConfig{}, fmt.Errorf("%w: default caps must be finite and non-negative", ErrInvalidBudgetRequest)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = wallClock{}
	}
	idGen := cfg.IDGen
	if idGen == nil {
		idGen = cryptoIDGen{prefix: "res"}
	}
	ttl := cfg.DefaultTTL
	if ttl <= 0 {
		ttl = DefaultBudgetReservationTTL
	}
	return normalizedBudgetConfig{
		clock:                    clk,
		idGen:                    idGen,
		defaultTTL:               ttl,
		defaultTaskCapUSD:        cfg.DefaultTaskCapUSD,
		defaultRepoDailyCapUSD:   cfg.DefaultRepoDailyCapUSD,
		defaultGlobalDailyCapUSD: cfg.DefaultGlobalDailyCapUSD,
	}, nil
}

type effectiveCaps struct {
	taskCapUSD        float64
	repoDailyCapUSD   float64
	globalDailyCapUSD float64
}

type budgetUsage struct {
	globalDailyUSD float64
	repoDailyUSD   float64
	taskTotalUSD   float64
}

func (c normalizedBudgetConfig) resolveCaps(req core.BudgetReserveRequest) effectiveCaps {
	caps := effectiveCaps{
		taskCapUSD:        req.TaskCapUSD,
		repoDailyCapUSD:   req.RepoDailyCapUSD,
		globalDailyCapUSD: req.GlobalDailyCapUSD,
	}
	if caps.taskCapUSD == 0 {
		caps.taskCapUSD = c.defaultTaskCapUSD
	}
	if caps.repoDailyCapUSD == 0 {
		caps.repoDailyCapUSD = c.defaultRepoDailyCapUSD
	}
	if caps.globalDailyCapUSD == 0 {
		caps.globalDailyCapUSD = c.defaultGlobalDailyCapUSD
	}
	return caps
}

func (c normalizedBudgetConfig) resolveTTL(reqTTL time.Duration) time.Duration {
	if reqTTL > 0 {
		return reqTTL
	}
	return c.defaultTTL
}

func validateReserveRequest(req core.BudgetReserveRequest, requireTaskKey bool) error {
	if !req.Pool.IsValid() {
		return fmt.Errorf("%w: invalid budget pool %q", ErrInvalidBudgetRequest, req.Pool)
	}
	if isBlank(req.RepoFullName) {
		return fmt.Errorf("%w: repo_full_name must not be empty", ErrInvalidBudgetRequest)
	}
	if requireTaskKey && isBlank(req.TaskKey) {
		return fmt.Errorf("%w: task_key must not be empty", ErrInvalidBudgetRequest)
	}
	if requireTaskKey && isBlank(req.RunID) {
		return fmt.Errorf("%w: run_id must not be empty", ErrInvalidBudgetRequest)
	}
	if req.ClaimEpoch < 0 {
		return fmt.Errorf("%w: claim_epoch must be >= 0", ErrInvalidBudgetRequest)
	}
	return validateReserveFloats(req)
}

func validateReserveFloats(req core.BudgetReserveRequest) error {
	if !isValidNonNegFloat(req.AmountUSD) {
		return fmt.Errorf("%w: amount_usd must be finite and non-negative", ErrInvalidBudgetRequest)
	}
	if !isValidNonNegFloat(req.TaskCapUSD) ||
		!isValidNonNegFloat(req.RepoDailyCapUSD) ||
		!isValidNonNegFloat(req.GlobalDailyCapUSD) {
		return fmt.Errorf("%w: caps must be finite and non-negative", ErrInvalidBudgetRequest)
	}
	return nil
}

func validateSettleRequest(req core.BudgetSettleRequest) error {
	if isBlank(req.ReservationID) && isBlank(req.RunID) {
		return fmt.Errorf("%w: reservation_id or run_id is required", ErrInvalidBudgetRequest)
	}
	if req.ClaimEpoch < 0 {
		return fmt.Errorf("%w: claim_epoch must be >= 0", ErrInvalidBudgetRequest)
	}
	if !isValidNonNegFloat(req.ActualUSD) {
		return fmt.Errorf("%w: actual_usd must be finite and non-negative", ErrInvalidBudgetRequest)
	}
	return nil
}

func utcDayWindow(now time.Time) (start, end time.Time) {
	u := now.UTC()
	start = time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return start, start.Add(24 * time.Hour)
}

func roundUSD4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func evaluateCaps(caps effectiveCaps, usage budgetUsage, amount float64) (allowed bool, reason string, remaining float64) {
	if caps.globalDailyCapUSD > 0 && usage.globalDailyUSD+amount > caps.globalDailyCapUSD+usdEpsilon {
		return false, "global_daily_cap_exceeded", minRemainingUSD(caps, usage, 0)
	}
	if caps.repoDailyCapUSD > 0 && usage.repoDailyUSD+amount > caps.repoDailyCapUSD+usdEpsilon {
		return false, "repo_daily_cap_exceeded", minRemainingUSD(caps, usage, 0)
	}
	if caps.taskCapUSD > 0 && usage.taskTotalUSD+amount > caps.taskCapUSD+usdEpsilon {
		return false, "per_task_cap_exceeded", minRemainingUSD(caps, usage, 0)
	}
	return true, "ok", minRemainingUSD(caps, usage, amount)
}

func minRemainingUSD(caps effectiveCaps, usage budgetUsage, delta float64) float64 {
	set := false
	minRem := 0.0
	consider := func(capVal, used float64) {
		if capVal <= 0 {
			return
		}
		rem := capVal - used - delta
		if rem < 0 {
			rem = 0
		}
		if !set || rem < minRem {
			minRem = rem
			set = true
		}
	}
	consider(caps.globalDailyCapUSD, usage.globalDailyUSD)
	consider(caps.repoDailyCapUSD, usage.repoDailyUSD)
	consider(caps.taskCapUSD, usage.taskTotalUSD)
	if !set {
		return 0
	}
	return roundUSD4(minRem)
}

func sameReservationShape(
	pool core.BudgetPool,
	repo string,
	taskKey string,
	amount float64,
	req core.BudgetReserveRequest,
) bool {
	return pool == req.Pool &&
		repo == req.RepoFullName &&
		taskKey == req.TaskKey &&
		math.Abs(amount-roundUSD4(req.AmountUSD)) <= usdEpsilon
}

// MemoryBudgetStore is a thread-safe in-memory implementation of core.BudgetPort,
// core.BudgetLeaseRenewer, and BudgetMetricsReader.
type MemoryBudgetStore struct {
	cfg normalizedBudgetConfig

	mu      sync.Mutex
	byID    map[string]*memoryReservation
	byRunID map[string]string
}

type memoryReservation struct {
	reservationID string
	pool          core.BudgetPool
	repo          string
	taskKey       string
	runID         string
	claimEpoch    int64
	status        reservationStatus
	reservedUSD   float64
	actualUSD     float64
	expiresAt     time.Time
	createdAt     time.Time
}

// NewMemoryBudgetStore constructs an in-memory BudgetStore.
func NewMemoryBudgetStore(cfg BudgetConfig) (*MemoryBudgetStore, error) {
	norm, err := normalizeBudgetConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &MemoryBudgetStore{
		cfg:     norm,
		byID:    make(map[string]*memoryReservation),
		byRunID: make(map[string]string),
	}, nil
}

// CanReserve reports whether req would fit within global, repo-daily, and per-task caps.
func (s *MemoryBudgetStore) CanReserve(ctx context.Context, req core.BudgetReserveRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateReserveRequest(req, false); err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.cfg.clock.Now().UTC()
	if req.RunID != "" {
		if id, ok := s.byRunID[req.RunID]; ok {
			rec := s.byID[id]
			if rec.status == statusReserved && rec.expiresAt.After(now) &&
				rec.claimEpoch == req.ClaimEpoch && rec.reservedUSD+usdEpsilon >= roundUSD4(req.AmountUSD) {
				return true, nil
			}
		}
	}

	caps := s.cfg.resolveCaps(req)
	usage := s.computeUsageLocked(now, req.Pool, req.RepoFullName, req.TaskKey)
	allowed, _, _ := evaluateCaps(caps, usage, roundUSD4(req.AmountUSD))
	return allowed, nil
}

// Reserve atomically verifies caps, expires stale orphan reservations, and records a hold.
func (s *MemoryBudgetStore) Reserve(ctx context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	if err := ctx.Err(); err != nil {
		return core.BudgetReserveResult{}, err
	}
	if err := validateReserveRequest(req, true); err != nil {
		return core.BudgetReserveResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.cfg.clock.Now().UTC()
	s.expireOrphansLocked(now)

	caps := s.cfg.resolveCaps(req)
	usage := s.computeUsageLocked(now, req.Pool, req.RepoFullName, req.TaskKey)

	if existingID, ok := s.byRunID[req.RunID]; ok {
		return s.handleExistingRunLocked(s.byID[existingID], req, caps, usage, now)
	}

	amount := roundUSD4(req.AmountUSD)
	allowed, reason, remaining := evaluateCaps(caps, usage, amount)
	if !allowed {
		return core.BudgetReserveResult{
			Allowed:      false,
			Reason:       reason,
			RemainingUSD: remaining,
		}, nil
	}

	resID := strings.TrimSpace(s.cfg.idGen.NextID())
	if resID == "" {
		resID = newRandomID("res")
	}
	rec := &memoryReservation{
		reservationID: resID,
		pool:          req.Pool,
		repo:          req.RepoFullName,
		taskKey:       req.TaskKey,
		runID:         req.RunID,
		claimEpoch:    req.ClaimEpoch,
		status:        statusReserved,
		reservedUSD:   amount,
		expiresAt:     now.Add(s.cfg.resolveTTL(req.TTL)),
		createdAt:     now,
	}
	s.byID[resID] = rec
	s.byRunID[req.RunID] = resID

	return core.BudgetReserveResult{
		ReservationID: resID,
		Allowed:       true,
		Reason:        reason,
		RemainingUSD:  remaining,
	}, nil
}

func (s *MemoryBudgetStore) handleExistingRunLocked(
	rec *memoryReservation,
	req core.BudgetReserveRequest,
	caps effectiveCaps,
	usage budgetUsage,
	now time.Time,
) (core.BudgetReserveResult, error) {
	if rec.claimEpoch != req.ClaimEpoch {
		return core.BudgetReserveResult{}, &ClaimEpochMismatchError{
			ReservationID: rec.reservationID,
			ExpectedEpoch: req.ClaimEpoch,
			ActualEpoch:   rec.claimEpoch,
		}
	}
	if rec.status == statusReserved && rec.expiresAt.After(now) &&
		sameReservationShape(rec.pool, rec.repo, rec.taskKey, rec.reservedUSD, req) {
		return core.BudgetReserveResult{
			ReservationID: rec.reservationID,
			Allowed:       true,
			Reason:        "idempotent_existing",
			RemainingUSD:  minRemainingUSD(caps, usage, 0),
		}, nil
	}
	return core.BudgetReserveResult{}, fmt.Errorf("%w: run_id %q (status=%s)", ErrRunAlreadyReserved, req.RunID, rec.status)
}

// Settle finalizes a reserved or expired hold with actual metered spend under claim_epoch CAS.
func (s *MemoryBudgetStore) Settle(ctx context.Context, req core.BudgetSettleRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSettleRequest(req); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.findForSettleLocked(req)
	if err != nil {
		return err
	}
	if rec.claimEpoch != req.ClaimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: rec.reservationID,
			ExpectedEpoch: req.ClaimEpoch,
			ActualEpoch:   rec.claimEpoch,
		}
	}
	if rec.status != statusReserved && rec.status != statusExpired {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, rec.reservationID, rec.status)
	}
	rec.status = statusSettled
	rec.actualUSD = roundUSD4(req.ActualUSD)
	return nil
}

func (s *MemoryBudgetStore) findForSettleLocked(req core.BudgetSettleRequest) (*memoryReservation, error) {
	if !isBlank(req.ReservationID) {
		rec, ok := s.byID[req.ReservationID]
		if !ok {
			return nil, ErrReservationNotFound
		}
		if !isBlank(req.RunID) && rec.runID != req.RunID {
			return nil, fmt.Errorf("%w: reservation %q belongs to %q, got %q", ErrReservationRunMismatch, req.ReservationID, rec.runID, req.RunID)
		}
		return rec, nil
	}
	resID, ok := s.byRunID[req.RunID]
	if !ok {
		return nil, ErrReservationNotFound
	}
	return s.byID[resID], nil
}

// Release frees an unused reserved or expired hold under claim_epoch CAS.
func (s *MemoryBudgetStore) Release(ctx context.Context, reservationID string, claimEpoch int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isBlank(reservationID) || claimEpoch < 0 {
		return fmt.Errorf("%w: non-empty reservation_id and claim_epoch >= 0 required", ErrInvalidBudgetRequest)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.byID[reservationID]
	if !ok {
		return ErrReservationNotFound
	}
	if rec.claimEpoch != claimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: rec.reservationID,
			ExpectedEpoch: claimEpoch,
			ActualEpoch:   rec.claimEpoch,
		}
	}
	if rec.status != statusReserved && rec.status != statusExpired {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, reservationID, rec.status)
	}
	rec.status = statusReleased
	return nil
}

// Renew extends the TTL of an active unexpired reservation under claim_epoch CAS.
func (s *MemoryBudgetStore) Renew(ctx context.Context, reservationID string, claimEpoch int64, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isBlank(reservationID) || claimEpoch < 0 {
		return fmt.Errorf("%w: non-empty reservation_id and claim_epoch >= 0 required", ErrInvalidBudgetRequest)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.cfg.clock.Now().UTC()
	rec, ok := s.byID[reservationID]
	if !ok {
		return ErrReservationNotFound
	}
	if rec.claimEpoch != claimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: rec.reservationID,
			ExpectedEpoch: claimEpoch,
			ActualEpoch:   rec.claimEpoch,
		}
	}
	if rec.status == statusExpired || (rec.status == statusReserved && !rec.expiresAt.After(now)) {
		rec.status = statusExpired
		return fmt.Errorf("%w: %w", ErrReservationNotActive, ErrReservationExpired)
	}
	if rec.status != statusReserved {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, reservationID, rec.status)
	}
	rec.expiresAt = now.Add(s.cfg.resolveTTL(ttl))
	return nil
}

// ExpireStaleReservations transitions expired 'reserved' holds to 'expired'.
func (s *MemoryBudgetStore) ExpireStaleReservations(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expireOrphansLocked(s.cfg.clock.Now().UTC()), nil
}

// ReadBudgetMetrics returns a snapshot of active reservations, UTC daily spend, and status counts.
func (s *MemoryBudgetStore) ReadBudgetMetrics(ctx context.Context) (BudgetMetricsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return BudgetMetricsSnapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.cfg.clock.Now().UTC()
	dayStart, dayEnd := utcDayWindow(now)
	snap := BudgetMetricsSnapshot{
		StatusCounts: make(map[string]int),
	}
	for _, rec := range s.byID {
		snap.StatusCounts[string(rec.status)]++
		if rec.status == statusReserved && rec.expiresAt.After(now) {
			snap.ActiveReservations++
			snap.ActiveReservedUSD += rec.reservedUSD
		}
		if !rec.createdAt.Before(dayStart) && rec.createdAt.Before(dayEnd) && rec.status == statusSettled {
			snap.DailyTotalSpendUSD += rec.actualUSD
			switch rec.pool {
			case core.BudgetPoolFactory:
				snap.DailyFactorySpendUSD += rec.actualUSD
			case core.BudgetPoolReviewExternal:
				snap.DailyReviewExternalSpend += rec.actualUSD
			}
		}
	}
	snap.ActiveReservedUSD = roundUSD4(snap.ActiveReservedUSD)
	snap.DailyTotalSpendUSD = roundUSD4(snap.DailyTotalSpendUSD)
	snap.DailyFactorySpendUSD = roundUSD4(snap.DailyFactorySpendUSD)
	snap.DailyReviewExternalSpend = roundUSD4(snap.DailyReviewExternalSpend)
	return snap, nil
}

func (s *MemoryBudgetStore) expireOrphansLocked(now time.Time) int64 {
	var expired int64
	for _, rec := range s.byID {
		if rec.status == statusReserved && !rec.expiresAt.After(now) {
			rec.status = statusExpired
			expired++
		}
	}
	return expired
}

func (s *MemoryBudgetStore) computeUsageLocked(
	now time.Time,
	pool core.BudgetPool,
	repo string,
	taskKey string,
) budgetUsage {
	dayStart, dayEnd := utcDayWindow(now)
	var usage budgetUsage
	for _, rec := range s.byID {
		spend, active := activeSpendValue(rec, now)
		if !active {
			continue
		}
		if !rec.createdAt.Before(dayStart) && rec.createdAt.Before(dayEnd) {
			usage.globalDailyUSD += spend
			if rec.pool == pool && rec.repo == repo {
				usage.repoDailyUSD += spend
			}
		}
		if taskKey != "" && rec.pool == pool && rec.taskKey == taskKey {
			usage.taskTotalUSD += spend
		}
	}
	return usage
}

func activeSpendValue(rec *memoryReservation, now time.Time) (float64, bool) {
	switch rec.status {
	case statusSettled:
		return rec.actualUSD, true
	case statusReserved:
		if rec.expiresAt.After(now) {
			return rec.reservedUSD, true
		}
		return 0, false
	case statusReleased, statusExpired:
		return 0, false
	default:
		return 0, false
	}
}

// PostgresBudgetStore implements core.BudgetPort, core.BudgetLeaseRenewer, and
// BudgetMetricsReader against ops.budget_ledger using an ops_role pgxpool.Pool
// serialized via pg_advisory_xact_lock.
type PostgresBudgetStore struct {
	pool *pgxpool.Pool
	cfg  normalizedBudgetConfig
}

// NewPostgresBudgetStore constructs a PostgresBudgetStore backed by an ops_role pool.
func NewPostgresBudgetStore(pool *pgxpool.Pool, cfg BudgetConfig) (*PostgresBudgetStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	norm, err := normalizeBudgetConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &PostgresBudgetStore{
		pool: pool,
		cfg:  norm,
	}, nil
}

func (s *PostgresBudgetStore) beginLockedTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin budget transaction: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, budgetAdvisoryLockKey); err != nil {
		rollbackTx(ctx, tx)
		return nil, fmt.Errorf("acquire budget advisory lock: %w", err)
	}
	return tx, nil
}

// CanReserve checks global, repo-daily, and per-task budget caps under pg_advisory_xact_lock.
func (s *PostgresBudgetStore) CanReserve(ctx context.Context, req core.BudgetReserveRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateReserveRequest(req, false); err != nil {
		return false, err
	}

	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return false, err
	}
	defer rollbackTx(ctx, tx)

	now := s.cfg.clock.Now().UTC()
	if req.RunID != "" {
		existing, found, err := loadReservationByRunIDTx(ctx, tx, req.RunID)
		if err != nil {
			return false, err
		}
		if found && existing.status == statusReserved && existing.expiresAt.After(now) &&
			existing.claimEpoch == req.ClaimEpoch && existing.reservedUSD+usdEpsilon >= roundUSD4(req.AmountUSD) {
			return true, nil
		}
	}

	usage, err := queryBudgetUsageTx(ctx, tx, now, req.Pool, req.RepoFullName, req.TaskKey)
	if err != nil {
		return false, err
	}
	allowed, _, _ := evaluateCaps(s.cfg.resolveCaps(req), usage, roundUSD4(req.AmountUSD))
	return allowed, nil
}

// Reserve serializes via pg_advisory_xact_lock, expires stale holds, verifies caps,
// and inserts a reservation into ops.budget_ledger.
func (s *PostgresBudgetStore) Reserve(ctx context.Context, req core.BudgetReserveRequest) (core.BudgetReserveResult, error) {
	if err := ctx.Err(); err != nil {
		return core.BudgetReserveResult{}, err
	}
	if err := validateReserveRequest(req, true); err != nil {
		return core.BudgetReserveResult{}, err
	}

	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return core.BudgetReserveResult{}, err
	}
	defer rollbackTx(ctx, tx)

	now := s.cfg.clock.Now().UTC()
	if _, err := expireOrphansTx(ctx, tx, now); err != nil {
		return core.BudgetReserveResult{}, err
	}

	usage, err := queryBudgetUsageTx(ctx, tx, now, req.Pool, req.RepoFullName, req.TaskKey)
	if err != nil {
		return core.BudgetReserveResult{}, err
	}

	caps := s.cfg.resolveCaps(req)
	existing, found, err := loadReservationByRunIDTx(ctx, tx, req.RunID)
	if err != nil {
		return core.BudgetReserveResult{}, err
	}
	if found {
		return handleExistingPostgresRun(ctx, tx, existing, req, caps, usage, now)
	}

	amount := roundUSD4(req.AmountUSD)
	allowed, reason, remaining := evaluateCaps(caps, usage, amount)
	if !allowed {
		if err := tx.Commit(ctx); err != nil {
			return core.BudgetReserveResult{}, fmt.Errorf("commit orphan expiry on denied reserve: %w", err)
		}
		return core.BudgetReserveResult{
			Allowed:      false,
			Reason:       reason,
			RemainingUSD: remaining,
		}, nil
	}

	resID, err := s.insertReservationTx(ctx, tx, req, amount, now)
	if err != nil {
		return core.BudgetReserveResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return core.BudgetReserveResult{}, fmt.Errorf("commit budget reservation: %w", err)
	}
	return core.BudgetReserveResult{
		ReservationID: resID,
		Allowed:       true,
		Reason:        reason,
		RemainingUSD:  remaining,
	}, nil
}

func handleExistingPostgresRun(
	ctx context.Context,
	tx pgx.Tx,
	existing ledgerRow,
	req core.BudgetReserveRequest,
	caps effectiveCaps,
	usage budgetUsage,
	now time.Time,
) (core.BudgetReserveResult, error) {
	if existing.claimEpoch != req.ClaimEpoch {
		return core.BudgetReserveResult{}, &ClaimEpochMismatchError{
			ReservationID: existing.reservationID,
			ExpectedEpoch: req.ClaimEpoch,
			ActualEpoch:   existing.claimEpoch,
		}
	}
	if existing.status == statusReserved && existing.expiresAt.After(now) &&
		sameReservationShape(existing.pool, existing.repo, existing.taskKey, existing.reservedUSD, req) {
		if err := tx.Commit(ctx); err != nil {
			return core.BudgetReserveResult{}, fmt.Errorf("commit idempotent budget reserve: %w", err)
		}
		return core.BudgetReserveResult{
			ReservationID: existing.reservationID,
			Allowed:       true,
			Reason:        "idempotent_existing",
			RemainingUSD:  minRemainingUSD(caps, usage, 0),
		}, nil
	}
	return core.BudgetReserveResult{}, fmt.Errorf("%w: run_id %q (status=%s)", ErrRunAlreadyReserved, req.RunID, existing.status)
}

func (s *PostgresBudgetStore) insertReservationTx(
	ctx context.Context,
	tx pgx.Tx,
	req core.BudgetReserveRequest,
	amount float64,
	now time.Time,
) (string, error) {
	resID := strings.TrimSpace(s.cfg.idGen.NextID())
	if resID == "" {
		resID = newRandomID("res")
	}
	expiresAt := now.Add(s.cfg.resolveTTL(req.TTL))
	_, err := tx.Exec(ctx, `
		INSERT INTO ops.budget_ledger (
			reservation_id, pool, repo, task_key, run_id, claim_epoch, status, reserved_usd, expires_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'reserved', $7, $8, $9)
	`, resID, string(req.Pool), req.RepoFullName, req.TaskKey, req.RunID, req.ClaimEpoch, amount, expiresAt, now)
	if err != nil {
		return "", fmt.Errorf("insert budget reservation %q: %w", resID, err)
	}
	return resID, nil
}

// Settle updates a reserved or expired reservation to settled with actual_usd under claim_epoch CAS.
func (s *PostgresBudgetStore) Settle(ctx context.Context, req core.BudgetSettleRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSettleRequest(req); err != nil {
		return err
	}

	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return err
	}
	defer rollbackTx(ctx, tx)

	row, err := findReservationForSettleTx(ctx, tx, req)
	if err != nil {
		return err
	}
	if row.claimEpoch != req.ClaimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: row.reservationID,
			ExpectedEpoch: req.ClaimEpoch,
			ActualEpoch:   row.claimEpoch,
		}
	}
	if row.status != statusReserved && row.status != statusExpired {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, row.reservationID, row.status)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE ops.budget_ledger
		SET status = 'settled', actual_usd = $2
		WHERE reservation_id = $1 AND claim_epoch = $3 AND status IN ('reserved', 'expired')
	`, row.reservationID, roundUSD4(req.ActualUSD), req.ClaimEpoch); err != nil {
		return fmt.Errorf("settle reservation %q: %w", row.reservationID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit budget settle: %w", err)
	}
	return nil
}

func findReservationForSettleTx(ctx context.Context, tx pgx.Tx, req core.BudgetSettleRequest) (ledgerRow, error) {
	if !isBlank(req.ReservationID) {
		row, found, err := loadReservationByIDTx(ctx, tx, req.ReservationID)
		if err != nil {
			return ledgerRow{}, err
		}
		if !found {
			return ledgerRow{}, ErrReservationNotFound
		}
		if !isBlank(req.RunID) && row.runID != req.RunID {
			return ledgerRow{}, fmt.Errorf("%w: reservation %q belongs to %q, got %q", ErrReservationRunMismatch, req.ReservationID, row.runID, req.RunID)
		}
		return row, nil
	}
	row, found, err := loadReservationByRunIDTx(ctx, tx, req.RunID)
	if err != nil {
		return ledgerRow{}, err
	}
	if !found {
		return ledgerRow{}, ErrReservationNotFound
	}
	return row, nil
}

// Release marks a reserved or expired reservation as released under claim_epoch CAS.
func (s *PostgresBudgetStore) Release(ctx context.Context, reservationID string, claimEpoch int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isBlank(reservationID) || claimEpoch < 0 {
		return fmt.Errorf("%w: non-empty reservation_id and claim_epoch >= 0 required", ErrInvalidBudgetRequest)
	}

	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return err
	}
	defer rollbackTx(ctx, tx)

	row, found, err := loadReservationByIDTx(ctx, tx, reservationID)
	if err != nil {
		return err
	}
	if !found {
		return ErrReservationNotFound
	}
	if row.claimEpoch != claimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: row.reservationID,
			ExpectedEpoch: claimEpoch,
			ActualEpoch:   row.claimEpoch,
		}
	}
	if row.status != statusReserved && row.status != statusExpired {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, reservationID, row.status)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE ops.budget_ledger
		SET status = 'released'
		WHERE reservation_id = $1 AND claim_epoch = $2 AND status IN ('reserved', 'expired')
	`, reservationID, claimEpoch); err != nil {
		return fmt.Errorf("release reservation %q: %w", reservationID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit budget release: %w", err)
	}
	return nil
}

// Renew extends expires_at on an active unexpired reservation under claim_epoch CAS.
func (s *PostgresBudgetStore) Renew(ctx context.Context, reservationID string, claimEpoch int64, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isBlank(reservationID) || claimEpoch < 0 {
		return fmt.Errorf("%w: non-empty reservation_id and claim_epoch >= 0 required", ErrInvalidBudgetRequest)
	}

	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return err
	}
	defer rollbackTx(ctx, tx)

	row, found, err := loadReservationByIDTx(ctx, tx, reservationID)
	if err != nil {
		return err
	}
	if !found {
		return ErrReservationNotFound
	}
	if row.claimEpoch != claimEpoch {
		return &ClaimEpochMismatchError{
			ReservationID: row.reservationID,
			ExpectedEpoch: claimEpoch,
			ActualEpoch:   row.claimEpoch,
		}
	}

	now := s.cfg.clock.Now().UTC()
	if err := s.renewOrExpireTx(ctx, tx, row, now, ttl); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit budget renew: %w", err)
	}
	return nil
}

func (s *PostgresBudgetStore) renewOrExpireTx(
	ctx context.Context,
	tx pgx.Tx,
	row ledgerRow,
	now time.Time,
	ttl time.Duration,
) error {
	if row.status == statusExpired || (row.status == statusReserved && !row.expiresAt.After(now)) {
		if row.status == statusReserved {
			if _, err := tx.Exec(ctx, `UPDATE ops.budget_ledger SET status = 'expired' WHERE reservation_id = $1`, row.reservationID); err != nil {
				return fmt.Errorf("mark reservation %q expired: %w", row.reservationID, err)
			}
			_ = tx.Commit(ctx)
		}
		return fmt.Errorf("%w: %w", ErrReservationNotActive, ErrReservationExpired)
	}
	if row.status != statusReserved {
		return fmt.Errorf("%w: reservation %q has status %q", ErrReservationNotActive, row.reservationID, row.status)
	}

	nextExpiry := now.Add(s.cfg.resolveTTL(ttl))
	if _, err := tx.Exec(ctx, `
		UPDATE ops.budget_ledger
		SET expires_at = $2
		WHERE reservation_id = $1 AND claim_epoch = $3 AND status = 'reserved'
	`, row.reservationID, nextExpiry, row.claimEpoch); err != nil {
		return fmt.Errorf("renew reservation %q: %w", row.reservationID, err)
	}
	return nil
}

// ExpireStaleReservations transitions expired 'reserved' holds to 'expired'.
func (s *PostgresBudgetStore) ExpireStaleReservations(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tx, err := s.beginLockedTx(ctx)
	if err != nil {
		return 0, err
	}
	defer rollbackTx(ctx, tx)

	n, err := expireOrphansTx(ctx, tx, s.cfg.clock.Now().UTC())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit expire stale reservations: %w", err)
	}
	return n, nil
}

// ReadBudgetMetrics queries active holds, UTC daily settled spend, and ledger counts.
func (s *PostgresBudgetStore) ReadBudgetMetrics(ctx context.Context) (BudgetMetricsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return BudgetMetricsSnapshot{}, err
	}
	now := s.cfg.clock.Now().UTC()
	dayStart, dayEnd := utcDayWindow(now)

	snap := BudgetMetricsSnapshot{
		StatusCounts: make(map[string]int),
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status = 'reserved' AND expires_at > $1),
			COALESCE(SUM(reserved_usd) FILTER (WHERE status = 'reserved' AND expires_at > $1), 0)::double precision,
			COALESCE(SUM(COALESCE(actual_usd, 0)) FILTER (WHERE status = 'settled' AND created_at >= $2 AND created_at < $3), 0)::double precision,
			COALESCE(SUM(COALESCE(actual_usd, 0)) FILTER (WHERE status = 'settled' AND pool = 'factory' AND created_at >= $2 AND created_at < $3), 0)::double precision,
			COALESCE(SUM(COALESCE(actual_usd, 0)) FILTER (WHERE status = 'settled' AND pool = 'review_external' AND created_at >= $2 AND created_at < $3), 0)::double precision
		FROM ops.budget_ledger
	`, now, dayStart, dayEnd).Scan(
		&snap.ActiveReservations,
		&snap.ActiveReservedUSD,
		&snap.DailyTotalSpendUSD,
		&snap.DailyFactorySpendUSD,
		&snap.DailyReviewExternalSpend,
	); err != nil {
		return BudgetMetricsSnapshot{}, fmt.Errorf("query budget summary metrics: %w", err)
	}

	rows, err := s.pool.Query(ctx, `SELECT status, COUNT(*) FROM ops.budget_ledger GROUP BY status`)
	if err != nil {
		return BudgetMetricsSnapshot{}, fmt.Errorf("query budget status counts: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var count int
		if scanErr := rows.Scan(&status, &count); scanErr != nil {
			return BudgetMetricsSnapshot{}, fmt.Errorf("scan budget status count: %w", scanErr)
		}
		snap.StatusCounts[status] = count
	}
	if err := rows.Err(); err != nil {
		return BudgetMetricsSnapshot{}, fmt.Errorf("iterate budget status counts: %w", err)
	}
	return snap, nil
}

type ledgerRow struct {
	reservationID string
	pool          core.BudgetPool
	repo          string
	taskKey       string
	runID         string
	claimEpoch    int64
	status        reservationStatus
	reservedUSD   float64
	expiresAt     time.Time
}

func loadReservationByIDTx(ctx context.Context, tx pgx.Tx, reservationID string) (ledgerRow, bool, error) {
	return loadReservationTx(ctx, tx, `
		SELECT reservation_id, pool, repo, task_key, run_id, claim_epoch, status, reserved_usd::double precision, expires_at
		FROM ops.budget_ledger
		WHERE reservation_id = $1
	`, reservationID)
}

func loadReservationByRunIDTx(ctx context.Context, tx pgx.Tx, runID string) (ledgerRow, bool, error) {
	return loadReservationTx(ctx, tx, `
		SELECT reservation_id, pool, repo, task_key, run_id, claim_epoch, status, reserved_usd::double precision, expires_at
		FROM ops.budget_ledger
		WHERE run_id = $1
	`, runID)
}

func loadReservationTx(ctx context.Context, tx pgx.Tx, sql, arg string) (ledgerRow, bool, error) {
	var row ledgerRow
	var poolStr, statusStr string
	err := tx.QueryRow(ctx, sql, arg).Scan(
		&row.reservationID, &poolStr, &row.repo, &row.taskKey, &row.runID,
		&row.claimEpoch, &statusStr, &row.reservedUSD, &row.expiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledgerRow{}, false, nil
	}
	if err != nil {
		return ledgerRow{}, false, fmt.Errorf("query budget reservation: %w", err)
	}
	row.pool = core.BudgetPool(poolStr)
	row.status = reservationStatus(statusStr)
	row.expiresAt = row.expiresAt.UTC()
	return row, true, nil
}

func expireOrphansTx(ctx context.Context, tx pgx.Tx, now time.Time) (int64, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE ops.budget_ledger
		SET status = 'expired'
		WHERE status = 'reserved' AND expires_at <= $1
	`, now)
	if err != nil {
		return 0, fmt.Errorf("expire stale budget reservations: %w", err)
	}
	return tag.RowsAffected(), nil
}

func queryBudgetUsageTx(
	ctx context.Context,
	tx pgx.Tx,
	now time.Time,
	pool core.BudgetPool,
	repo string,
	taskKey string,
) (budgetUsage, error) {
	dayStart, dayEnd := utcDayWindow(now)
	var usage budgetUsage
	err := tx.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(
				CASE
					WHEN status = 'settled' THEN COALESCE(actual_usd, 0)
					WHEN status = 'reserved' AND expires_at > $1 THEN reserved_usd
					ELSE 0
				END
			) FILTER (WHERE created_at >= $2 AND created_at < $3), 0)::double precision,
			COALESCE(SUM(
				CASE
					WHEN status = 'settled' THEN COALESCE(actual_usd, 0)
					WHEN status = 'reserved' AND expires_at > $1 THEN reserved_usd
					ELSE 0
				END
			) FILTER (WHERE pool = $4 AND repo = $5 AND created_at >= $2 AND created_at < $3), 0)::double precision,
			COALESCE(SUM(
				CASE
					WHEN status = 'settled' THEN COALESCE(actual_usd, 0)
					WHEN status = 'reserved' AND expires_at > $1 THEN reserved_usd
					ELSE 0
				END
			) FILTER (WHERE pool = $4 AND task_key = $6), 0)::double precision
		FROM ops.budget_ledger
		WHERE status IN ('settled', 'reserved')
	`, now, dayStart, dayEnd, string(pool), repo, taskKey).Scan(
		&usage.globalDailyUSD,
		&usage.repoDailyUSD,
		&usage.taskTotalUSD,
	)
	if err != nil {
		return budgetUsage{}, fmt.Errorf("query budget ledger usage: %w", err)
	}
	return usage, nil
}
