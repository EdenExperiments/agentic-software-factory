package durable

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

const (
	// DefaultSlotHeartbeatInterval is the standard lease renewal interval.
	DefaultSlotHeartbeatInterval = 15 * time.Second
	// DefaultSlotLeaseTTL is the default lease duration (3x heartbeat).
	DefaultSlotLeaseTTL = 45 * time.Second
)

const slotLeasesAdvisoryKey = "ops:slot_leases"

var (
	// ErrLeaseNotFound indicates no active slot lease exists for the given run_id.
	ErrLeaseNotFound = errors.New("active slot lease not found")
	// ErrBootIDMismatch indicates an active slot lease belongs to a different daemon_boot_id.
	ErrBootIDMismatch = errors.New("slot lease daemon_boot_id mismatch")
)

// BootIDMismatchError records the expected and observed daemon_boot_id for a run's slot leases.
type BootIDMismatchError struct {
	RunID          string
	ExpectedBootID string
	ActualBootIDs  []string
}

// Error implements the error interface.
func (e *BootIDMismatchError) Error() string {
	return fmt.Sprintf("%s for run %q: expected boot_id %q, actual %v",
		ErrBootIDMismatch, e.RunID, e.ExpectedBootID, e.ActualBootIDs)
}

// Is allows errors.Is(err, ErrBootIDMismatch) matching.
func (e *BootIDMismatchError) Is(target error) bool {
	return target == ErrBootIDMismatch
}

// SlotLeaseConfig configures SlotLeaseManager defaults and boot identity.
type SlotLeaseConfig struct {
	DaemonBootID        string
	MaxActiveContainers int
	PerRepoMaxActive    int
	DefaultTTL          time.Duration
}

// SlotAcquireRequest describes a dual-slot acquisition request for a container run.
type SlotAcquireRequest struct {
	RunID               string
	Repo                string
	Lane                config.Lane
	TTL                 time.Duration
	MaxActiveContainers int
	PerRepoMaxActive    int
}

// SlotLease represents an active dual-slot lease (container:N + repo:owner/name:M).
type SlotLease struct {
	RunID            string
	Repo             string
	ContainerSlotKey string
	RepoSlotKey      string
	DaemonBootID     string
	AcquiredAt       time.Time
	ExpiresAt        time.Time
}

type slotWaiter struct {
	seq      uint64
	priority int
	triedGen uint64
	wakeCh   chan struct{}
	removed  bool
}

type acquireAttemptResult struct {
	lease          SlotLease
	acquired       bool
	earliestExpiry time.Time
	dbNow          time.Time
}

// SlotLeaseManager enforces global and per-repo container concurrency caps via
// ops.slot_leases with single-transaction advisory locking and host-side priority waiting.
type SlotLeaseManager struct {
	pool       *pgxpool.Pool
	bootID     string
	defaultTTL time.Duration

	mu                sync.Mutex
	maxActive         int
	perRepoMax        int
	waiters           []*slotWaiter
	nextSeq           uint64
	notifyGen         uint64
	probing           bool
	pendingMultiSlots int
}

// NewSlotLeaseManager constructs a SlotLeaseManager operating on an ops_role pool.
func NewSlotLeaseManager(pool *pgxpool.Pool, cfg SlotLeaseConfig) (*SlotLeaseManager, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	if strings.TrimSpace(cfg.DaemonBootID) == "" {
		return nil, errors.New("daemon_boot_id must not be empty")
	}
	if cfg.MaxActiveContainers < 0 || cfg.PerRepoMaxActive < 0 {
		return nil, errors.New("concurrency caps must not be negative")
	}
	maxActive := cfg.MaxActiveContainers
	if maxActive == 0 {
		maxActive = 2
	}
	perRepoMax := cfg.PerRepoMaxActive
	if perRepoMax == 0 {
		perRepoMax = 1
	}
	defaultTTL := cfg.DefaultTTL
	if defaultTTL <= 0 {
		defaultTTL = DefaultSlotLeaseTTL
	}
	return &SlotLeaseManager{
		pool:       pool,
		bootID:     cfg.DaemonBootID,
		defaultTTL: defaultTTL,
		maxActive:  maxActive,
		perRepoMax: perRepoMax,
		notifyGen:  1,
	}, nil
}

// LanePriority returns the host-side wait-queue priority rank for lane (smaller = higher priority).
// Priority order: ci_fix / revise (1) > rebase (2) > writer (3) > reviewer/pr_review/critic (4) > intake (5).
func LanePriority(lane config.Lane) int {
	switch lane {
	case config.LaneCIFix, config.LaneRevise:
		return 1
	case config.LaneRebase:
		return 2
	case config.LaneWriter:
		return 3
	case config.LaneReviewer, config.LanePRReview, config.LaneCritic:
		return 4
	case config.LaneIntake:
		return 5
	default:
		return 6
	}
}

// SetCaps dynamically updates global and per-repo concurrency caps and wakes waiters if increased.
func (m *SlotLeaseManager) SetCaps(maxActiveContainers, perRepoMaxActive int) error {
	if maxActiveContainers < 1 || perRepoMaxActive < 1 {
		return errors.New("concurrency caps must be >= 1")
	}
	m.mu.Lock()
	increased := maxActiveContainers > m.maxActive || perRepoMaxActive > m.perRepoMax
	delta := 0
	if maxActiveContainers > m.maxActive {
		delta += maxActiveContainers - m.maxActive
	}
	if perRepoMaxActive > m.perRepoMax {
		delta += perRepoMaxActive - m.perRepoMax
	}
	m.maxActive = maxActiveContainers
	m.perRepoMax = perRepoMaxActive
	if increased {
		m.pendingMultiSlots += delta
		m.notifyGen++
		m.wakeHighestUntriedLocked()
	}
	m.mu.Unlock()
	return nil
}

// SlotWaitQueueStats reports the current host-side slot wait-queue state.
type SlotWaitQueueStats struct {
	Total   int
	Parked  int
	Probing bool
}

// WaitQueueStats returns a consistent snapshot of queued and parked waiters.
func (m *SlotLeaseManager) WaitQueueStats() SlotWaitQueueStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	parked := 0
	for _, w := range m.waiters {
		if w.triedGen > 0 {
			parked++
		}
	}
	return SlotWaitQueueStats{
		Total:   len(m.waiters),
		Parked:  parked,
		Probing: m.probing,
	}
}

// AcquireDualSlot atomically acquires both container:N and repo:<owner/name>:M in ops.slot_leases.
// When saturated, it parks in a host-side priority wait queue until a lease is released/expired
// or ctx is cancelled.
func (m *SlotLeaseManager) AcquireDualSlot(ctx context.Context, req SlotAcquireRequest) (SlotLease, error) {
	if err := ctx.Err(); err != nil {
		return SlotLease{}, err
	}
	ttl, err := m.validateAcquireRequest(req)
	if err != nil {
		return SlotLease{}, err
	}

	w := m.enqueueWaiter(LanePriority(req.Lane))
	expiryTimer := time.NewTimer(time.Hour)
	expiryTimer.Stop()
	defer expiryTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			m.removeAndCascade(w)
			return SlotLease{}, ctx.Err()
		case <-expiryTimer.C:
			m.bumpOnExpiry(w)
		case <-w.wakeCh:
			lease, done, nextDelay, probeErr := m.tryProbeAsWaiter(ctx, w, req, ttl)
			if probeErr != nil {
				return SlotLease{}, probeErr
			}
			if done {
				return lease, nil
			}
			if nextDelay > 0 {
				resetTimer(expiryTimer, nextDelay)
			}
		}
	}
}

func (m *SlotLeaseManager) validateAcquireRequest(req SlotAcquireRequest) (time.Duration, error) {
	if strings.TrimSpace(req.RunID) == "" {
		return 0, errors.New("run_id must not be empty")
	}
	if strings.TrimSpace(req.Repo) == "" {
		return 0, errors.New("repo must not be empty")
	}
	if req.MaxActiveContainers < 0 || req.PerRepoMaxActive < 0 {
		return 0, errors.New("concurrency caps must not be negative")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = m.defaultTTL
	}
	return ttl, nil
}

func (m *SlotLeaseManager) effectiveCaps(req SlotAcquireRequest) (maxGlobal, maxRepo int) {
	m.mu.Lock()
	maxGlobal = m.maxActive
	maxRepo = m.perRepoMax
	m.mu.Unlock()

	if req.MaxActiveContainers > 0 {
		maxGlobal = req.MaxActiveContainers
	}
	if req.PerRepoMaxActive > 0 {
		maxRepo = req.PerRepoMaxActive
	}
	return maxGlobal, maxRepo
}

func (m *SlotLeaseManager) tryProbeAsWaiter(
	ctx context.Context,
	w *slotWaiter,
	req SlotAcquireRequest,
	ttl time.Duration,
) (lease SlotLease, done bool, retryDelay time.Duration, err error) {
	if err := ctx.Err(); err != nil {
		m.removeAndCascade(w)
		return SlotLease{}, false, 0, err
	}

	probeGen, ok := m.claimProbeTurn(w)
	if !ok {
		return SlotLease{}, false, 0, nil
	}

	attempt, attemptErr := m.tryAcquireOnce(ctx, req, ttl)
	if attemptErr != nil {
		m.finishProbeError(w)
		return SlotLease{}, false, 0, attemptErr
	}
	if attempt.acquired {
		m.finishProbeAcquired(w, probeGen)
		return attempt.lease, true, 0, nil
	}

	m.finishProbeSaturated(w, probeGen)
	delay := computeExpiryWait(attempt.dbNow, attempt.earliestExpiry)
	return SlotLease{}, false, delay, nil
}

func (m *SlotLeaseManager) enqueueWaiter(priority int) *slotWaiter {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.nextSeq++
	w := &slotWaiter{
		seq:      m.nextSeq,
		priority: priority,
		triedGen: 0,
		wakeCh:   make(chan struct{}, 1),
	}
	m.waiters = append(m.waiters, w)
	slices.SortFunc(m.waiters, compareWaiters)
	m.wakeHighestUntriedLocked()
	return w
}

func (m *SlotLeaseManager) removeAndCascade(w *slotWaiter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeWaiterLocked(w)
	m.wakeHighestUntriedLocked()
}

func (m *SlotLeaseManager) claimProbeTurn(w *slotWaiter) (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if w.removed || m.probing {
		return 0, false
	}
	if m.highestUntriedLocked() != w {
		m.wakeHighestUntriedLocked()
		return 0, false
	}
	m.probing = true
	return m.notifyGen, true
}

func (m *SlotLeaseManager) finishProbeError(w *slotWaiter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probing = false
	m.removeWaiterLocked(w)
	m.wakeHighestUntriedLocked()
}

func (m *SlotLeaseManager) finishProbeAcquired(w *slotWaiter, probeGen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probing = false
	m.removeWaiterLocked(w)
	if m.pendingMultiSlots > 0 {
		m.pendingMultiSlots--
		if m.notifyGen == probeGen {
			m.notifyGen++
		}
	}
	m.wakeHighestUntriedLocked()
}

func (m *SlotLeaseManager) finishProbeSaturated(w *slotWaiter, probeGen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probing = false
	m.pendingMultiSlots = 0
	w.triedGen = probeGen
	m.wakeHighestUntriedLocked()
}

func (m *SlotLeaseManager) bumpOnExpiry(w *slotWaiter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.waiters) == 0 {
		return
	}
	if w.triedGen >= m.notifyGen {
		m.notifyGen++
	}
	m.wakeHighestUntriedLocked()
}

func (m *SlotLeaseManager) removeWaiterLocked(w *slotWaiter) {
	if w.removed {
		return
	}
	w.removed = true
	m.waiters = slices.DeleteFunc(m.waiters, func(item *slotWaiter) bool {
		return item == w
	})
}

func (m *SlotLeaseManager) highestUntriedLocked() *slotWaiter {
	for _, w := range m.waiters {
		if w.triedGen < m.notifyGen {
			return w
		}
	}
	return nil
}

func (m *SlotLeaseManager) wakeHighestUntriedLocked() {
	if m.probing {
		return
	}
	w := m.highestUntriedLocked()
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (m *SlotLeaseManager) notifyWaiters(multiSlots int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if multiSlots > 0 {
		m.pendingMultiSlots += multiSlots
	}
	m.notifyGen++
	m.wakeHighestUntriedLocked()
}

func compareWaiters(a, b *slotWaiter) int {
	if a.priority < b.priority {
		return -1
	}
	if a.priority > b.priority {
		return 1
	}
	if a.seq < b.seq {
		return -1
	}
	if a.seq > b.seq {
		return 1
	}
	return 0
}

func computeExpiryWait(dbNow, earliestExpiry time.Time) time.Duration {
	if earliestExpiry.IsZero() || dbNow.IsZero() {
		return 0
	}
	delay := earliestExpiry.Sub(dbNow) + 10*time.Millisecond
	if delay < 15*time.Millisecond {
		return 15 * time.Millisecond
	}
	return delay
}

func resetTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func (m *SlotLeaseManager) beginLockedSlotTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin slot lease transaction: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, slotLeasesAdvisoryKey); err != nil {
		rollbackTx(ctx, tx)
		return nil, fmt.Errorf("acquire slot_leases advisory lock: %w", err)
	}
	return tx, nil
}

func (m *SlotLeaseManager) tryAcquireOnce(
	ctx context.Context,
	req SlotAcquireRequest,
	ttl time.Duration,
) (acquireAttemptResult, error) {
	maxGlobal, maxRepo := m.effectiveCaps(req)

	tx, err := m.beginLockedSlotTx(ctx)
	if err != nil {
		return acquireAttemptResult{}, err
	}
	defer rollbackTx(ctx, tx)

	if _, err := tx.Exec(ctx, `DELETE FROM ops.slot_leases WHERE expires_at <= now()`); err != nil {
		return acquireAttemptResult{}, fmt.Errorf("prune expired slot leases: %w", err)
	}
	return m.acquireOrReuseInTx(ctx, tx, req, maxGlobal, maxRepo, ttl)
}

func (m *SlotLeaseManager) acquireOrReuseInTx(
	ctx context.Context,
	tx pgx.Tx,
	req SlotAcquireRequest,
	maxGlobal, maxRepo int,
	ttl time.Duration,
) (acquireAttemptResult, error) {
	existing, ok, err := m.reuseExistingRunLeaseTx(ctx, tx, req, ttl)
	if err != nil {
		return acquireAttemptResult{}, err
	}
	if ok {
		if err := tx.Commit(ctx); err != nil {
			return acquireAttemptResult{}, fmt.Errorf("commit renewed slot lease: %w", err)
		}
		return acquireAttemptResult{lease: existing, acquired: true}, nil
	}
	return m.allocateDualLeaseTx(ctx, tx, req, maxGlobal, maxRepo, ttl)
}

func (m *SlotLeaseManager) allocateDualLeaseTx(
	ctx context.Context,
	tx pgx.Tx,
	req SlotAcquireRequest,
	maxGlobal, maxRepo int,
	ttl time.Duration,
) (acquireAttemptResult, error) {
	snap, err := inspectActiveLeasesTx(ctx, tx, req.Repo)
	if err != nil {
		return acquireAttemptResult{}, err
	}
	if snap.activeGlobal >= maxGlobal || snap.activeRepo >= maxRepo {
		return acquireAttemptResult{
			acquired:       false,
			earliestExpiry: snap.earliestExpiry,
			dbNow:          snap.dbNow,
		}, nil
	}

	containerKey, repoKey, err := pickFreeSlotKeys(snap.occupied, req.Repo, maxGlobal, maxRepo)
	if err != nil {
		return acquireAttemptResult{}, err
	}

	lease, err := m.insertDualLeaseTx(ctx, tx, req, containerKey, repoKey, ttl)
	if err != nil {
		return acquireAttemptResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return acquireAttemptResult{}, fmt.Errorf("commit dual slot lease: %w", err)
	}
	return acquireAttemptResult{lease: lease, acquired: true}, nil
}

func (m *SlotLeaseManager) reuseExistingRunLeaseTx(
	ctx context.Context,
	tx pgx.Tx,
	req SlotAcquireRequest,
	ttl time.Duration,
) (SlotLease, bool, error) {
	rows, err := tx.Query(ctx, `
		UPDATE ops.slot_leases
		SET daemon_boot_id = $2,
			expires_at = now() + ($3::double precision * interval '1 second')
		WHERE run_id = $1 AND expires_at > now()
		RETURNING slot_key, acquired_at, expires_at
	`, req.RunID, m.bootID, ttl.Seconds())
	if err != nil {
		return SlotLease{}, false, fmt.Errorf("check existing leases for run %q: %w", req.RunID, err)
	}
	defer rows.Close()

	lease := SlotLease{
		RunID:        req.RunID,
		Repo:         req.Repo,
		DaemonBootID: m.bootID,
	}
	repoPrefix := "repo:" + req.Repo + ":"
	for rows.Next() {
		var slotKey string
		var acquiredAt, expiresAt time.Time
		if scanErr := rows.Scan(&slotKey, &acquiredAt, &expiresAt); scanErr != nil {
			return SlotLease{}, false, fmt.Errorf("scan existing lease for %q: %w", req.RunID, scanErr)
		}
		lease.AcquiredAt = acquiredAt
		lease.ExpiresAt = expiresAt
		if strings.HasPrefix(slotKey, "container:") {
			lease.ContainerSlotKey = slotKey
		} else if strings.HasPrefix(slotKey, repoPrefix) {
			lease.RepoSlotKey = slotKey
		}
	}
	if err := rows.Err(); err != nil {
		return SlotLease{}, false, fmt.Errorf("iterate existing leases for %q: %w", req.RunID, err)
	}
	if lease.ContainerSlotKey != "" && lease.RepoSlotKey != "" {
		return lease, true, nil
	}
	return SlotLease{}, false, nil
}

type activeLeaseSnapshot struct {
	occupied       map[string]struct{}
	activeGlobal   int
	activeRepo     int
	earliestExpiry time.Time
	dbNow          time.Time
}

func inspectActiveLeasesTx(ctx context.Context, tx pgx.Tx, repo string) (activeLeaseSnapshot, error) {
	rows, err := tx.Query(ctx, `
		SELECT slot_key, expires_at, now()
		FROM ops.slot_leases
		WHERE expires_at > now()
	`)
	if err != nil {
		return activeLeaseSnapshot{}, fmt.Errorf("query active slot leases: %w", err)
	}
	defer rows.Close()

	snap := activeLeaseSnapshot{
		occupied: make(map[string]struct{}),
	}
	repoPrefix := "repo:" + repo + ":"
	for rows.Next() {
		var slotKey string
		var expiresAt, nowTS time.Time
		if scanErr := rows.Scan(&slotKey, &expiresAt, &nowTS); scanErr != nil {
			return activeLeaseSnapshot{}, fmt.Errorf("scan active slot lease: %w", scanErr)
		}
		snap.occupied[slotKey] = struct{}{}
		snap.dbNow = nowTS
		if snap.earliestExpiry.IsZero() || expiresAt.Before(snap.earliestExpiry) {
			snap.earliestExpiry = expiresAt
		}
		if strings.HasPrefix(slotKey, "container:") {
			snap.activeGlobal++
		} else if strings.HasPrefix(slotKey, repoPrefix) {
			snap.activeRepo++
		}
	}
	if err := rows.Err(); err != nil {
		return activeLeaseSnapshot{}, fmt.Errorf("iterate active slot leases: %w", err)
	}
	return snap, nil
}

func pickFreeSlotKeys(occupied map[string]struct{}, repo string, maxGlobal, maxRepo int) (string, string, error) {
	var containerKey string
	for i := range maxGlobal {
		candidate := fmt.Sprintf("container:%d", i)
		if _, busy := occupied[candidate]; !busy {
			containerKey = candidate
			break
		}
	}
	if containerKey == "" {
		return "", "", errors.New("no free container slot found despite active count below cap")
	}

	var repoKey string
	for j := range maxRepo {
		candidate := fmt.Sprintf("repo:%s:%d", repo, j)
		if _, busy := occupied[candidate]; !busy {
			repoKey = candidate
			break
		}
	}
	if repoKey == "" {
		return "", "", errors.New("no free repo slot found despite active count below cap")
	}
	return containerKey, repoKey, nil
}

func (m *SlotLeaseManager) insertDualLeaseTx(
	ctx context.Context,
	tx pgx.Tx,
	req SlotAcquireRequest,
	containerKey string,
	repoKey string,
	ttl time.Duration,
) (SlotLease, error) {
	rows, err := tx.Query(ctx, `
		INSERT INTO ops.slot_leases (slot_key, run_id, daemon_boot_id, acquired_at, expires_at)
		VALUES
			($1, $3, $4, now(), now() + ($5::double precision * interval '1 second')),
			($2, $3, $4, now(), now() + ($5::double precision * interval '1 second'))
		RETURNING acquired_at, expires_at
	`, containerKey, repoKey, req.RunID, m.bootID, ttl.Seconds())
	if err != nil {
		return SlotLease{}, fmt.Errorf("insert dual slot lease (%s, %s): %w", containerKey, repoKey, err)
	}
	defer rows.Close()

	var acquiredAt, expiresAt time.Time
	for rows.Next() {
		if scanErr := rows.Scan(&acquiredAt, &expiresAt); scanErr != nil {
			return SlotLease{}, fmt.Errorf("scan inserted slot lease: %w", scanErr)
		}
	}
	if err := rows.Err(); err != nil {
		return SlotLease{}, fmt.Errorf("iterate inserted slot lease: %w", err)
	}
	return SlotLease{
		RunID:            req.RunID,
		Repo:             req.Repo,
		ContainerSlotKey: containerKey,
		RepoSlotKey:      repoKey,
		DaemonBootID:     m.bootID,
		AcquiredAt:       acquiredAt,
		ExpiresAt:        expiresAt,
	}, nil
}

// RenewLease extends expires_at for all unexpired leases owned by runID (15s heartbeat).
func (m *SlotLeaseManager) RenewLease(ctx context.Context, runID string, ttl time.Duration) error {
	if strings.TrimSpace(runID) == "" {
		return errors.New("run_id must not be empty")
	}
	if ttl <= 0 {
		ttl = m.defaultTTL
	}
	tag, err := m.pool.Exec(ctx, `
		UPDATE ops.slot_leases
		SET expires_at = now() + ($2::double precision * interval '1 second')
		WHERE run_id = $1 AND expires_at > now()
	`, runID, ttl.Seconds())
	if err != nil {
		return fmt.Errorf("renew slot lease for %q: %w", runID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseNotFound
	}
	return nil
}

// ReleaseRunLeases deletes all slot leases owned by runID and wakes the highest-priority waiter.
func (m *SlotLeaseManager) ReleaseRunLeases(ctx context.Context, runID string) error {
	if strings.TrimSpace(runID) == "" {
		return errors.New("run_id must not be empty")
	}
	tag, err := m.pool.Exec(ctx, `DELETE FROM ops.slot_leases WHERE run_id = $1`, runID)
	if err != nil {
		return fmt.Errorf("release slot leases for %q: %w", runID, err)
	}
	if tag.RowsAffected() > 0 {
		m.notifyWaiters(0)
	}
	return nil
}

// SweepStaleBootLeases removes all leases whose daemon_boot_id differs from currentBootID
// or whose expires_at has elapsed, waking waiting acquisitions if any slots were freed.
func (m *SlotLeaseManager) SweepStaleBootLeases(ctx context.Context, currentBootID string) (int64, error) {
	if strings.TrimSpace(currentBootID) == "" {
		return 0, errors.New("currentBootID must not be empty")
	}
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin stale lease sweep tx: %w", err)
	}
	defer rollbackTx(ctx, tx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, slotLeasesAdvisoryKey); err != nil {
		return 0, fmt.Errorf("acquire slot_leases lock for sweep: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM ops.slot_leases
		WHERE daemon_boot_id <> $1 OR expires_at <= now()
	`, currentBootID)
	if err != nil {
		return 0, fmt.Errorf("delete stale slot leases: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit stale lease sweep: %w", err)
	}

	deleted := tag.RowsAffected()
	if deleted > 0 {
		extraRuns := int(deleted / 2)
		if extraRuns > 0 {
			extraRuns--
		}
		m.notifyWaiters(extraRuns)
	}
	return deleted, nil
}

// ListStaleBootLeases returns leases whose daemon_boot_id differs from currentBootID
// or whose expires_at has elapsed without deleting them, grouped deterministically
// by (daemon_boot_id, run_id) so recovery sweeps can inspect orphaned runs before reaping.
func (m *SlotLeaseManager) ListStaleBootLeases(ctx context.Context, currentBootID string) ([]SlotLease, error) {
	if strings.TrimSpace(currentBootID) == "" {
		return nil, errors.New("currentBootID must not be empty")
	}
	rows, err := m.pool.Query(ctx, `
		SELECT slot_key, run_id, daemon_boot_id, acquired_at, expires_at
		FROM ops.slot_leases
		WHERE daemon_boot_id <> $1 OR expires_at <= now()
		ORDER BY daemon_boot_id ASC, run_id ASC, slot_key ASC
	`, currentBootID)
	if err != nil {
		return nil, fmt.Errorf("query stale slot leases: %w", err)
	}
	defer rows.Close()

	return collectGroupedLeases(rows)
}

// VerifyRunBootID confirms that runID holds unexpired slot lease(s) owned exclusively
// by expectedBootID. It returns ErrLeaseNotFound when no active lease exists, or
// *BootIDMismatchError (matching ErrBootIDMismatch) if owned by another boot ID.
func (m *SlotLeaseManager) VerifyRunBootID(ctx context.Context, runID, expectedBootID string) error {
	if strings.TrimSpace(runID) == "" {
		return errors.New("run_id must not be empty")
	}
	if strings.TrimSpace(expectedBootID) == "" {
		return errors.New("expectedBootID must not be empty")
	}
	rows, err := m.pool.Query(ctx, `
		SELECT DISTINCT daemon_boot_id
		FROM ops.slot_leases
		WHERE run_id = $1 AND expires_at > now()
		ORDER BY daemon_boot_id ASC
	`, runID)
	if err != nil {
		return fmt.Errorf("verify slot lease boot_id for %q: %w", runID, err)
	}
	defer rows.Close()

	var bootIDs []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return fmt.Errorf("scan slot lease boot_id for %q: %w", runID, scanErr)
		}
		bootIDs = append(bootIDs, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate slot lease boot_id for %q: %w", runID, err)
	}
	if len(bootIDs) == 0 {
		return ErrLeaseNotFound
	}
	if len(bootIDs) == 1 && bootIDs[0] == expectedBootID {
		return nil
	}
	return &BootIDMismatchError{
		RunID:          runID,
		ExpectedBootID: expectedBootID,
		ActualBootIDs:  bootIDs,
	}
}

type leaseGroupKey struct {
	bootID string
	runID  string
}

func collectGroupedLeases(rows pgx.Rows) ([]SlotLease, error) {
	var leases []SlotLease
	indexByKey := make(map[leaseGroupKey]int)

	for rows.Next() {
		var slotKey, runID, bootID string
		var acquiredAt, expiresAt time.Time
		if scanErr := rows.Scan(&slotKey, &runID, &bootID, &acquiredAt, &expiresAt); scanErr != nil {
			return nil, fmt.Errorf("scan stale slot lease: %w", scanErr)
		}
		key := leaseGroupKey{bootID: bootID, runID: runID}
		idx, exists := indexByKey[key]
		if !exists {
			idx = len(leases)
			indexByKey[key] = idx
			leases = append(leases, SlotLease{
				RunID:        runID,
				DaemonBootID: bootID,
				AcquiredAt:   acquiredAt,
				ExpiresAt:    expiresAt,
			})
		}
		applySlotRowToLease(&leases[idx], slotKey, acquiredAt, expiresAt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale slot leases: %w", err)
	}
	return leases, nil
}

func applySlotRowToLease(lease *SlotLease, slotKey string, acquiredAt, expiresAt time.Time) {
	if acquiredAt.Before(lease.AcquiredAt) {
		lease.AcquiredAt = acquiredAt
	}
	if expiresAt.Before(lease.ExpiresAt) {
		lease.ExpiresAt = expiresAt
	}
	if strings.HasPrefix(slotKey, "container:") {
		lease.ContainerSlotKey = slotKey
		return
	}
	if rest, ok := strings.CutPrefix(slotKey, "repo:"); ok {
		lease.RepoSlotKey = slotKey
		if lastColon := strings.LastIndexByte(rest, ':'); lastColon > 0 {
			lease.Repo = rest[:lastColon]
		}
	}
}
