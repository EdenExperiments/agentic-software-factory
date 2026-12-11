package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	// DefaultOpsStateChannel is the PostgreSQL LISTEN/NOTIFY channel for ops.daemon_state.
	DefaultOpsStateChannel = "ops_daemon_state"

	defaultReconnectBackoff = 50 * time.Millisecond
	defaultRefreshInterval  = 30 * time.Second
)

// OpsStateConfig configures MemoryOpsStateStore and PostgresOpsStateStore.
type OpsStateConfig struct {
	Clock             core.Clock
	BootID            string
	InitialState      core.DaemonState
	Channel           string
	SkipBootReconcile bool
	ReconnectBackoff  time.Duration
	RefreshInterval   time.Duration
	Logger            *slog.Logger
}

// OpsStateSnapshot captures the persisted singleton state from ops.daemon_state.
type OpsStateSnapshot struct {
	State     core.DaemonState `json:"state"`
	UpdatedAt time.Time        `json:"updated_at"`
	BootID    string           `json:"boot_id"`
	Reason    string           `json:"reason,omitempty"`
}

// MemoryOpsStateStore is a thread-safe in-memory core.OpsStatePort implementation.
type MemoryOpsStateStore struct {
	clock core.Clock

	mu   sync.RWMutex
	snap OpsStateSnapshot
}

var _ core.OpsStatePort = (*MemoryOpsStateStore)(nil)

// NewMemoryOpsStateStore constructs an in-memory OpsStatePort.
// By default (unless SkipBootReconcile is true), draining reconciles to running
// on startup while preserving paused.
func NewMemoryOpsStateStore(cfg OpsStateConfig) (*MemoryOpsStateStore, error) {
	clk := cfg.Clock
	if clk == nil {
		clk = wallClock{}
	}
	state := cfg.InitialState
	if state == "" {
		state = core.DaemonStateRunning
	}
	if !state.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidOpsState, state)
	}
	bootID := strings.TrimSpace(cfg.BootID)
	if bootID == "" {
		bootID = newRandomID("boot")
	}
	if !cfg.SkipBootReconcile && state == core.DaemonStateDraining {
		state = core.DaemonStateRunning
	}
	return &MemoryOpsStateStore{
		clock: clk,
		snap: OpsStateSnapshot{
			State:     state,
			UpdatedAt: clk.Now().UTC(),
			BootID:    bootID,
		},
	}, nil
}

// State returns the current operational daemon state.
func (s *MemoryOpsStateStore) State(ctx context.Context) (core.DaemonState, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap.State, nil
}

// SetState updates the operational daemon state.
func (s *MemoryOpsStateStore) SetState(ctx context.Context, state core.DaemonState, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !state.IsValid() {
		return fmt.Errorf("%w: %q", ErrInvalidOpsState, state)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.State = state
	s.snap.UpdatedAt = s.clock.Now().UTC()
	s.snap.Reason = strings.TrimSpace(reason)
	return nil
}

// Snapshot returns a consistent copy of the current OpsStateSnapshot.
func (s *MemoryOpsStateStore) Snapshot() OpsStateSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap
}

// PostgresOpsStateStore implements core.OpsStatePort backed by ops.daemon_state
// using an ops_role pgxpool.Pool, atomic in-memory snapshot caching, and a
// Postgres LISTEN/NOTIFY loop with automatic reconnect re-query.
type PostgresOpsStateStore struct {
	pool             *pgxpool.Pool
	channel          string
	listenSQL        string
	bootID           string
	reconnectBackoff time.Duration
	refreshInterval  time.Duration
	logger           *slog.Logger

	snap       atomic.Pointer[OpsStateSnapshot]
	connected  atomic.Bool
	reconnects atomic.Int64
	refreshes  atomic.Int64
	backendPID atomic.Int32

	bgCtx     context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ core.OpsStatePort = (*PostgresOpsStateStore)(nil)

// NewPostgresOpsStateStore reconciles ops.daemon_state on startup (resetting
// draining -> running while preserving paused), establishes a LISTEN subscription,
// and starts background notification/reconnect handling until Close is called.
func NewPostgresOpsStateStore(
	ctx context.Context,
	pool *pgxpool.Pool,
	cfg OpsStateConfig,
) (*PostgresOpsStateStore, error) {
	if pool == nil {
		return nil, errors.New("ops pool must not be nil")
	}
	channel, listenSQL, err := normalizeNotifyChannel(cfg.Channel)
	if err != nil {
		return nil, err
	}
	bootID := strings.TrimSpace(cfg.BootID)
	if bootID == "" {
		bootID = newRandomID("boot")
	}
	backoff := cfg.ReconnectBackoff
	if backoff <= 0 {
		backoff = defaultReconnectBackoff
	}
	refresh := cfg.RefreshInterval
	if refresh <= 0 {
		refresh = defaultRefreshInterval
	}

	bgCtx, cancel := context.WithCancel(context.Background())
	store := &PostgresOpsStateStore{
		pool:             pool,
		channel:          channel,
		listenSQL:        listenSQL,
		bootID:           bootID,
		reconnectBackoff: backoff,
		refreshInterval:  refresh,
		logger:           cfg.Logger,
		bgCtx:            bgCtx,
		cancel:           cancel,
	}

	if err := store.initStateAndListener(ctx, cfg.SkipBootReconcile); err != nil {
		cancel()
		return nil, err
	}
	return store, nil
}

func (s *PostgresOpsStateStore) initStateAndListener(ctx context.Context, skipBootReconcile bool) error {
	if !skipBootReconcile {
		if _, err := s.reconcileBootState(ctx); err != nil {
			return err
		}
	}

	conn, pid, snap, err := s.acquireListenAndQuery(ctx)
	if err != nil {
		return err
	}
	s.storeSnapshot(snap)
	s.connected.Store(true)
	s.backendPID.Store(pid)

	s.wg.Add(1)
	go s.listenLoop(conn)
	return nil
}

func normalizeNotifyChannel(raw string) (channel, listenSQL string, err error) {
	ch := strings.TrimSpace(raw)
	if ch == "" {
		ch = DefaultOpsStateChannel
	}
	if !isValidSQLIdent(ch) {
		return "", "", fmt.Errorf("invalid postgres notify channel %q", ch)
	}
	return ch, "LISTEN " + pgx.Identifier{ch}.Sanitize(), nil
}

func isValidSQLIdent(ident string) bool {
	if len(ident) == 0 || len(ident) > 63 || !isSQLIdentStart(ident[0]) {
		return false
	}
	for i := 1; i < len(ident); i++ {
		if !isSQLIdentChar(ident[i]) {
			return false
		}
	}
	return true
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentChar(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9')
}

func (s *PostgresOpsStateStore) reconcileBootState(ctx context.Context) (OpsStateSnapshot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return OpsStateSnapshot{}, fmt.Errorf("begin boot state reconciliation: %w", err)
	}
	defer rollbackTx(ctx, tx)

	var prevState string
	err = tx.QueryRow(ctx, `SELECT state FROM ops.daemon_state WHERE id = 1 FOR UPDATE`).Scan(&prevState)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return OpsStateSnapshot{}, fmt.Errorf("read ops.daemon_state for boot reconcile: %w", err)
	}

	var stateStr, bootID string
	var updatedAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO ops.daemon_state (id, state, boot_id)
		VALUES (1, 'running', $1)
		ON CONFLICT (id) DO UPDATE
		SET state = CASE
				WHEN ops.daemon_state.state = 'draining' THEN 'running'
				ELSE ops.daemon_state.state
			END,
			boot_id = EXCLUDED.boot_id,
			updated_at = now()
		RETURNING state, updated_at, boot_id
	`, s.bootID).Scan(&stateStr, &updatedAt, &bootID)
	if err != nil {
		return OpsStateSnapshot{}, fmt.Errorf("reconcile ops.daemon_state: %w", err)
	}

	snap := OpsStateSnapshot{
		State:     core.DaemonState(stateStr),
		UpdatedAt: updatedAt.UTC(),
		BootID:    bootID,
	}
	if prevState == string(core.DaemonStateDraining) && snap.State == core.DaemonStateRunning {
		if err := s.notifyTx(ctx, tx, snap, "boot_reconcile"); err != nil {
			return OpsStateSnapshot{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return OpsStateSnapshot{}, fmt.Errorf("commit boot state reconciliation: %w", err)
	}
	return snap, nil
}

// State returns the cached operational state when the LISTEN connection is active,
// falling back to a direct query against ops.daemon_state while disconnected.
func (s *PostgresOpsStateStore) State(ctx context.Context) (core.DaemonState, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.connected.Load() {
		if cached := s.snap.Load(); cached != nil {
			return cached.State, nil
		}
	}

	snap, err := queryDaemonStateSnapshot(ctx, s.pool)
	if err == nil {
		s.storeSnapshot(snap)
		return snap.State, nil
	}
	if cached := s.snap.Load(); cached != nil && !s.connected.Load() {
		return cached.State, err
	}
	return "", err
}

// SetState atomically updates ops.daemon_state, emits a Postgres NOTIFY, and
// refreshes the local atomic snapshot.
func (s *PostgresOpsStateStore) SetState(ctx context.Context, state core.DaemonState, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !state.IsValid() {
		return fmt.Errorf("%w: %q", ErrInvalidOpsState, state)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin SetState tx: %w", err)
	}
	defer rollbackTx(ctx, tx)

	var stateStr, bootID string
	var updatedAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO ops.daemon_state (id, state, boot_id)
		VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE
		SET state = EXCLUDED.state,
			updated_at = now()
		RETURNING state, updated_at, boot_id
	`, string(state), s.bootID).Scan(&stateStr, &updatedAt, &bootID)
	if err != nil {
		return fmt.Errorf("update ops.daemon_state to %q: %w", state, err)
	}

	snap := OpsStateSnapshot{
		State:     core.DaemonState(stateStr),
		UpdatedAt: updatedAt.UTC(),
		BootID:    bootID,
		Reason:    strings.TrimSpace(reason),
	}
	if err := s.notifyTx(ctx, tx, snap, snap.Reason); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit SetState tx: %w", err)
	}
	s.storeSnapshot(snap)
	return nil
}

// Snapshot returns the most recently observed OpsStateSnapshot.
func (s *PostgresOpsStateStore) Snapshot() OpsStateSnapshot {
	if cached := s.snap.Load(); cached != nil {
		return *cached
	}
	return OpsStateSnapshot{}
}

// BootID returns the boot identifier configured on this store instance.
func (s *PostgresOpsStateStore) BootID() string {
	return s.bootID
}

// ListenerConnected reports whether the background LISTEN connection is healthy.
func (s *PostgresOpsStateStore) ListenerConnected() bool {
	return s.connected.Load()
}

// ReconnectCount returns how many times the LISTEN loop has reconnected and re-queried.
func (s *PostgresOpsStateStore) ReconnectCount() int64 {
	return s.reconnects.Load()
}

// RefreshCount returns how many notification or reconnect state re-queries completed.
func (s *PostgresOpsStateStore) RefreshCount() int64 {
	return s.refreshes.Load()
}

// BackendPID returns the PostgreSQL backend PID of the active LISTEN connection, or 0.
func (s *PostgresOpsStateStore) BackendPID() int32 {
	return s.backendPID.Load()
}

// Close stops the background LISTEN/NOTIFY loop and waits for it to exit.
func (s *PostgresOpsStateStore) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
	return nil
}

func (s *PostgresOpsStateStore) notifyTx(ctx context.Context, tx pgx.Tx, snap OpsStateSnapshot, reason string) error {
	payloadBytes, err := json.Marshal(OpsStateSnapshot{
		State:     snap.State,
		UpdatedAt: snap.UpdatedAt,
		BootID:    snap.BootID,
		Reason:    reason,
	})
	if err != nil {
		return fmt.Errorf("marshal ops state notify payload: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, s.channel, string(payloadBytes)); err != nil {
		return fmt.Errorf("emit pg_notify on %q: %w", s.channel, err)
	}
	return nil
}

func (s *PostgresOpsStateStore) storeSnapshot(snap OpsStateSnapshot) {
	copySnap := snap
	s.snap.Store(&copySnap)
}

func (s *PostgresOpsStateStore) listenLoop(initialConn *pgxpool.Conn) {
	defer s.wg.Done()
	conn := initialConn
	defer func() {
		s.releaseConn(conn)
		s.connected.Store(false)
		s.backendPID.Store(0)
	}()

	for s.bgCtx.Err() == nil {
		if conn == nil {
			var pid int32
			var err error
			conn, pid, err = s.reconnectAndSync()
			if err != nil {
				if !s.sleepBackoff() {
					return
				}
				continue
			}
			s.connected.Store(true)
			s.backendPID.Store(pid)
		}

		if err := s.waitAndRefresh(conn); err != nil {
			s.connected.Store(false)
			s.backendPID.Store(0)
			s.releaseConn(conn)
			conn = nil
			if s.bgCtx.Err() != nil {
				return
			}
			s.logWarn("ops state listener lost connection; reconnecting", "err", err)
			if !s.sleepBackoff() {
				return
			}
		}
	}
}

func (s *PostgresOpsStateStore) reconnectAndSync() (*pgxpool.Conn, int32, error) {
	conn, pid, snap, err := s.acquireListenAndQuery(s.bgCtx)
	if err != nil {
		return nil, 0, err
	}
	s.storeSnapshot(snap)
	s.reconnects.Add(1)
	s.refreshes.Add(1)
	return conn, pid, nil
}

func (s *PostgresOpsStateStore) waitAndRefresh(conn *pgxpool.Conn) error {
	waitCtx, cancel := context.WithTimeout(s.bgCtx, s.refreshInterval)
	_, err := conn.Conn().WaitForNotification(waitCtx)
	cancel()

	if s.bgCtx.Err() != nil {
		return s.bgCtx.Err()
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	snap, qErr := queryDaemonStateSnapshot(s.bgCtx, conn)
	if qErr != nil {
		return qErr
	}
	s.storeSnapshot(snap)
	s.refreshes.Add(1)
	return nil
}

func (s *PostgresOpsStateStore) acquireListenAndQuery(ctx context.Context) (*pgxpool.Conn, int32, OpsStateSnapshot, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, 0, OpsStateSnapshot{}, fmt.Errorf("acquire ops listener conn: %w", err)
	}

	if _, err := conn.Exec(ctx, s.listenSQL); err != nil {
		s.releaseConn(conn)
		return nil, 0, OpsStateSnapshot{}, fmt.Errorf("listen on %q: %w", s.channel, err)
	}

	var pid int32
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		s.releaseConn(conn)
		return nil, 0, OpsStateSnapshot{}, fmt.Errorf("read listener backend pid: %w", err)
	}

	// Query AFTER LISTEN so concurrent updates between query and LISTEN cannot be missed.
	snap, err := queryDaemonStateSnapshot(ctx, conn)
	if err != nil {
		s.releaseConn(conn)
		return nil, 0, OpsStateSnapshot{}, err
	}
	return conn, pid, snap, nil
}

func (s *PostgresOpsStateStore) releaseConn(conn *pgxpool.Conn) {
	if conn == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = conn.Conn().Close(closeCtx)
	cancel()
	conn.Release()
}

func (s *PostgresOpsStateStore) sleepBackoff() bool {
	timer := time.NewTimer(s.reconnectBackoff)
	defer timer.Stop()
	select {
	case <-s.bgCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *PostgresOpsStateStore) logWarn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.WarnContext(s.bgCtx, msg, args...)
	}
}

type stateRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryDaemonStateSnapshot(ctx context.Context, q stateRowQuerier) (OpsStateSnapshot, error) {
	var stateStr, bootID string
	var updatedAt time.Time
	err := q.QueryRow(ctx, `
		SELECT state, updated_at, boot_id
		FROM ops.daemon_state
		WHERE id = 1
	`).Scan(&stateStr, &updatedAt, &bootID)
	if err != nil {
		return OpsStateSnapshot{}, fmt.Errorf("query ops.daemon_state: %w", err)
	}
	state := core.DaemonState(stateStr)
	if !state.IsValid() {
		return OpsStateSnapshot{}, fmt.Errorf("%w: %q", ErrInvalidOpsState, stateStr)
	}
	return OpsStateSnapshot{
		State:     state,
		UpdatedAt: updatedAt.UTC(),
		BootID:    bootID,
	}, nil
}
