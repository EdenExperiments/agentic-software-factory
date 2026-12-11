package ops_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

func resetDaemonStateRow(ctx context.Context, t *testing.T, pool *pgxpool.Pool, state core.DaemonState, bootID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO ops.daemon_state (id, state, boot_id)
		VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE
		SET state = EXCLUDED.state,
			boot_id = EXCLUDED.boot_id,
			updated_at = now()
	`, string(state), bootID); err != nil {
		t.Fatalf("reset ops.daemon_state: %v", err)
	}
}

func waitUntilCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestMemoryOpsStateStore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if _, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{InitialState: core.DaemonState("bogus")}); !errors.Is(err, ops.ErrInvalidOpsState) {
		t.Fatalf("expected ErrInvalidOpsState, got %v", err)
	}

	clk := newFakeClock(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))
	verifyMemoryBootReconcile(ctx, t, clk, core.DaemonStateDraining, "boot-mem-1", core.DaemonStateRunning)
	pausedBoot := verifyMemoryBootReconcile(ctx, t, clk, core.DaemonStatePaused, "boot-mem-2", core.DaemonStatePaused)

	if err := pausedBoot.SetState(ctx, core.DaemonState("invalid"), "bad"); !errors.Is(err, ops.ErrInvalidOpsState) {
		t.Fatalf("SetState invalid err = %v, want ErrInvalidOpsState", err)
	}
	if err := pausedBoot.SetState(ctx, core.DaemonStateRunning, "resume"); err != nil {
		t.Fatalf("SetState(running): %v", err)
	}
	snap := pausedBoot.Snapshot()
	if snap.State != core.DaemonStateRunning || snap.Reason != "resume" || snap.BootID != "boot-mem-2" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	runConcurrentMemoryStateChecks(ctx, t, pausedBoot)
}

func verifyMemoryBootReconcile(
	ctx context.Context,
	t *testing.T,
	clk *fakeClock,
	initial core.DaemonState,
	bootID string,
	want core.DaemonState,
) *ops.MemoryOpsStateStore {
	t.Helper()
	store, err := ops.NewMemoryOpsStateStore(ops.OpsStateConfig{
		Clock:        clk,
		BootID:       bootID,
		InitialState: initial,
	})
	if err != nil {
		t.Fatalf("NewMemoryOpsStateStore(%q): %v", initial, err)
	}
	if st, err := store.State(ctx); err != nil || st != want {
		t.Fatalf("boot reconcile %q -> (%q, %v), want %q", initial, st, err, want)
	}
	return store
}

func runConcurrentMemoryStateChecks(ctx context.Context, t *testing.T, store *ops.MemoryOpsStateStore) {
	t.Helper()
	var wg sync.WaitGroup
	states := []core.DaemonState{core.DaemonStateRunning, core.DaemonStatePaused, core.DaemonStateDraining}
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := range 20 {
				target := states[(idx+j)%len(states)]
				if err := store.SetState(ctx, target, "race"); err != nil {
					t.Errorf("concurrent SetState: %v", err)
				}
				if _, err := store.State(ctx); err != nil {
					t.Errorf("concurrent State: %v", err)
				}
				_ = store.Snapshot()
			}
		}(i)
	}
	wg.Wait()
}

func TestPostgresOpsStateStoreValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := ops.NewPostgresOpsStateStore(ctx, nil, ops.OpsStateConfig{}); err == nil {
		t.Fatal("expected error for nil ops pool")
	}
	opsPool := openTestOpsPool(t)
	if _, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{Channel: "bad channel!"}); err == nil {
		t.Fatal("expected error for invalid notify channel")
	}
}

func TestPostgresOpsStateStoreBootReconcileAndNotify(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	adminPool := openTestAdminPool(t)
	t.Cleanup(func() {
		resetDaemonStateRow(context.Background(), t, opsPool, core.DaemonStateRunning, "")
	})

	verifyPostgresBootReconcile(ctx, t, opsPool, core.DaemonStateDraining, "boot-reconcile-1", core.DaemonStateRunning)

	resetDaemonStateRow(ctx, t, opsPool, core.DaemonStatePaused, "old-boot-paused")
	observer, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{
		BootID:           "boot-paused-2",
		ReconnectBackoff: 30 * time.Millisecond,
		RefreshInterval:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPostgresOpsStateStore(paused): %v", err)
	}
	t.Cleanup(func() { _ = observer.Close() })
	if observer.BootID() != "boot-paused-2" {
		t.Fatalf("BootID() = %q, want boot-paused-2", observer.BootID())
	}
	if st, err := observer.State(ctx); err != nil || st != core.DaemonStatePaused {
		t.Fatalf("expected paused preserved on boot, got (%q, %v)", st, err)
	}

	verifyNotifyPush(ctx, t, opsPool, observer)
	verifyReconnectRequery(ctx, t, opsPool, adminPool, observer)
}

func verifyPostgresBootReconcile(
	ctx context.Context,
	t *testing.T,
	opsPool *pgxpool.Pool,
	initial core.DaemonState,
	bootID string,
	want core.DaemonState,
) {
	t.Helper()
	resetDaemonStateRow(ctx, t, opsPool, initial, "old-boot")
	store, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{
		BootID:          bootID,
		RefreshInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPostgresOpsStateStore(%q): %v", initial, err)
	}
	defer func() { _ = store.Close() }()

	if st, err := store.State(ctx); err != nil || st != want {
		t.Fatalf("expected %q reconciled to %q, got (%q, %v)", initial, want, st, err)
	}
	if snap := store.Snapshot(); snap.BootID != bootID {
		t.Fatalf("expected boot_id=%q, got %q", bootID, snap.BootID)
	}
}

func verifyNotifyPush(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool, observer *ops.PostgresOpsStateStore) {
	t.Helper()
	writer, err := ops.NewPostgresOpsStateStore(ctx, opsPool, ops.OpsStateConfig{
		BootID:            "boot-writer",
		SkipBootReconcile: true,
		RefreshInterval:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPostgresOpsStateStore(writer): %v", err)
	}
	defer func() { _ = writer.Close() }()

	prevRefreshes := observer.RefreshCount()
	if err := writer.SetState(ctx, core.DaemonStateDraining, "deploying"); err != nil {
		t.Fatalf("writer.SetState(draining): %v", err)
	}
	waitUntilCondition(t, 5*time.Second, "observer updated to draining via NOTIFY", func() bool {
		st, err := observer.State(ctx)
		return err == nil && st == core.DaemonStateDraining && observer.RefreshCount() > prevRefreshes
	})
}

func verifyReconnectRequery(
	ctx context.Context,
	t *testing.T,
	opsPool *pgxpool.Pool,
	adminPool *pgxpool.Pool,
	observer *ops.PostgresOpsStateStore,
) {
	t.Helper()
	initialReconnects := observer.ReconnectCount()
	pid := observer.BackendPID()
	if pid <= 0 {
		t.Fatalf("expected positive observer BackendPID, got %d", pid)
	}

	var terminated bool
	if err := adminPool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("pg_terminate_backend(%d) = (%v, %v)", pid, terminated, err)
	}

	resetDaemonStateRow(ctx, t, opsPool, core.DaemonStateRunning, "direct-update-during-disconnect")

	waitUntilCondition(t, 5*time.Second, "observer reconnect + re-query to running", func() bool {
		if observer.ReconnectCount() <= initialReconnects || !observer.ListenerConnected() {
			return false
		}
		st, err := observer.State(ctx)
		return err == nil && st == core.DaemonStateRunning
	})
}
