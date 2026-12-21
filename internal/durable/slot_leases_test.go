package durable_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

func clearSlotLeases(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `DELETE FROM ops.slot_leases`); err != nil {
		t.Fatalf("clear ops.slot_leases: %v", err)
	}
}

func waitUntilParked(t *testing.T, mgr *durable.SlotLeaseManager, wantParked int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.WaitQueueStats()
		if st.Total == wantParked && st.Parked == wantParked && !st.Probing {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d parked waiters; got %+v", wantParked, mgr.WaitQueueStats())
}

func newTestSlotManager(t *testing.T, pool *pgxpool.Pool, bootID string, maxGlobal, perRepo int, ttl time.Duration) *durable.SlotLeaseManager {
	t.Helper()
	mgr, err := durable.NewSlotLeaseManager(pool, durable.SlotLeaseConfig{
		DaemonBootID:        bootID,
		MaxActiveContainers: maxGlobal,
		PerRepoMaxActive:    perRepo,
		DefaultTTL:          ttl,
	})
	if err != nil {
		t.Fatalf("NewSlotLeaseManager: %v", err)
	}
	return mgr
}

func TestSlotLeaseValidationAndLanePriority(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	verifySlotConstructorErrors(t)
	pool := openTestOpsPool(t)
	mgr := newTestSlotManager(t, pool, "boot-val", 2, 1, 30*time.Second)
	verifySlotMethodValidation(ctx, t, mgr)
	verifyLanePriorityOrder(t)
}

func verifySlotConstructorErrors(t *testing.T) {
	t.Helper()
	if _, err := durable.NewSlotLeaseManager(nil, durable.SlotLeaseConfig{DaemonBootID: "b1"}); err == nil {
		t.Fatal("expected error for nil ops pool")
	}
	pool := openTestOpsPool(t)
	badConfigs := []durable.SlotLeaseConfig{
		{DaemonBootID: "  "},
		{DaemonBootID: "b1", MaxActiveContainers: -1},
		{DaemonBootID: "b1", PerRepoMaxActive: -1},
	}
	for _, cfg := range badConfigs {
		if _, err := durable.NewSlotLeaseManager(pool, cfg); err == nil {
			t.Fatalf("expected constructor error for %+v", cfg)
		}
	}
}

func verifySlotMethodValidation(ctx context.Context, t *testing.T, mgr *durable.SlotLeaseManager) {
	t.Helper()
	if err := mgr.SetCaps(0, 1); err == nil {
		t.Fatal("expected SetCaps(0, 1) error")
	}
	if err := mgr.SetCaps(1, 0); err == nil {
		t.Fatal("expected SetCaps(1, 0) error")
	}
	badReqs := []durable.SlotAcquireRequest{
		{Repo: "org/r"},
		{RunID: "r1"},
		{RunID: "r1", Repo: "org/r", MaxActiveContainers: -1},
		{RunID: "r1", Repo: "org/r", PerRepoMaxActive: -1},
	}
	for _, req := range badReqs {
		if _, err := mgr.AcquireDualSlot(ctx, req); err == nil {
			t.Fatalf("expected AcquireDualSlot error for %+v", req)
		}
	}
	if err := mgr.RenewLease(ctx, " ", time.Second); err == nil {
		t.Fatal("expected error for empty run_id in RenewLease")
	}
	if err := mgr.ReleaseRunLeases(ctx, " "); err == nil {
		t.Fatal("expected error for empty run_id in ReleaseRunLeases")
	}
	if _, err := mgr.SweepStaleBootLeases(ctx, " "); err == nil {
		t.Fatal("expected error for empty currentBootID")
	}
	if _, err := mgr.ListStaleBootLeases(ctx, " "); err == nil {
		t.Fatal("expected error for empty currentBootID in ListStaleBootLeases")
	}
	if err := mgr.VerifyRunBootID(ctx, " ", "b1"); err == nil {
		t.Fatal("expected error for empty runID in VerifyRunBootID")
	}
	if err := mgr.VerifyRunBootID(ctx, "r1", " "); err == nil {
		t.Fatal("expected error for empty expectedBootID in VerifyRunBootID")
	}
	cancelledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, err := mgr.AcquireDualSlot(cancelledCtx, durable.SlotAcquireRequest{RunID: "r1", Repo: "org/r"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func verifyLanePriorityOrder(t *testing.T) {
	t.Helper()
	if durable.LanePriority(config.LaneCIFix) != durable.LanePriority(config.LaneRevise) {
		t.Fatal("expected ci_fix and revise to share highest priority")
	}
	ordered := []config.Lane{
		config.LaneCIFix,
		config.LaneRebase,
		config.LaneWriter,
		config.LaneReviewer,
		config.LaneIntake,
		config.Lane("unknown"),
	}
	for i := 1; i < len(ordered); i++ {
		if durable.LanePriority(ordered[i-1]) >= durable.LanePriority(ordered[i]) {
			t.Fatalf("expected %q priority < %q priority", ordered[i-1], ordered[i])
		}
	}
}

func TestSlotLeaseManager(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	clearSlotLeases(ctx, t, opsPool)
	t.Cleanup(func() {
		clearSlotLeases(context.Background(), t, opsPool)
	})

	t.Run("dual_slot_caps_and_idempotent_reacquire", func(t *testing.T) {
		runDualSlotCapsTest(ctx, t, opsPool)
	})
	t.Run("dynamic_cap_reduction_and_increase", func(t *testing.T) {
		runDynamicCapTest(ctx, t, opsPool)
	})
	t.Run("priority_wait_queue_order", func(t *testing.T) {
		runPriorityWaitQueueTest(ctx, t, opsPool)
	})
	t.Run("heartbeat_renew_ttl_expiry_and_boot_sweep", func(t *testing.T) {
		runHeartbeatAndSweepTest(ctx, t, opsPool)
	})
}

func runDualSlotCapsTest(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool) {
	t.Helper()
	clearSlotLeases(ctx, t, opsPool)
	mgr := newTestSlotManager(t, opsPool, "boot-1", 2, 1, 30*time.Second)

	l1, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: "run-a1", Repo: "org/alpha", Lane: config.LaneWriter})
	if err != nil {
		t.Fatalf("AcquireDualSlot run-a1: %v", err)
	}
	if l1.ContainerSlotKey != "container:0" || l1.RepoSlotKey != "repo:org/alpha:0" || l1.DaemonBootID != "boot-1" {
		t.Fatalf("unexpected lease1: %+v", l1)
	}

	l1Again, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: "run-a1", Repo: "org/alpha", Lane: config.LaneWriter})
	if err != nil {
		t.Fatalf("reacquire run-a1: %v", err)
	}
	if l1Again.ContainerSlotKey != l1.ContainerSlotKey || l1Again.RepoSlotKey != l1.RepoSlotKey {
		t.Fatalf("expected reused slots, got %+v vs %+v", l1Again, l1)
	}

	assertAcquireTimeout(ctx, t, mgr, durable.SlotAcquireRequest{RunID: "run-a2", Repo: "org/alpha", Lane: config.LaneWriter})

	l2, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: "run-b1", Repo: "org/beta", Lane: config.LaneWriter})
	if err != nil {
		t.Fatalf("AcquireDualSlot run-b1: %v", err)
	}
	if l2.ContainerSlotKey != "container:1" || l2.RepoSlotKey != "repo:org/beta:0" {
		t.Fatalf("unexpected lease2: %+v", l2)
	}

	assertAcquireTimeout(ctx, t, mgr, durable.SlotAcquireRequest{RunID: "run-c1", Repo: "org/gamma", Lane: config.LaneWriter})
}

func assertAcquireTimeout(ctx context.Context, t *testing.T, mgr *durable.SlotLeaseManager, req durable.SlotAcquireRequest) {
	t.Helper()
	shortCtx, shortCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer shortCancel()
	if _, err := mgr.AcquireDualSlot(shortCtx, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for %s, got %v", req.RunID, err)
	}
}

func spawnAcquireAsync(ctx context.Context, mgr *durable.SlotLeaseManager, req durable.SlotAcquireRequest) (<-chan durable.SlotLease, <-chan error) {
	leaseCh := make(chan durable.SlotLease, 1)
	errCh := make(chan error, 1)
	go func() {
		l, err := mgr.AcquireDualSlot(ctx, req)
		if err != nil {
			errCh <- err
			return
		}
		leaseCh <- l
	}()
	return leaseCh, errCh
}

func awaitLeaseResult(t *testing.T, label string, leaseCh <-chan durable.SlotLease, errCh <-chan error) durable.SlotLease {
	t.Helper()
	select {
	case l := <-leaseCh:
		return l
	case e := <-errCh:
		t.Fatalf("%s errored: %v", label, e)
		return durable.SlotLease{}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return durable.SlotLease{}
	}
}

func assertStillBlocked(t *testing.T, label string, leaseCh <-chan durable.SlotLease, errCh <-chan error) {
	t.Helper()
	select {
	case l := <-leaseCh:
		t.Fatalf("%s unexpectedly acquired while saturated: %+v", label, l)
	case e := <-errCh:
		t.Fatalf("%s errored: %v", label, e)
	case <-time.After(100 * time.Millisecond):
	}
}

func runDynamicCapTest(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool) {
	t.Helper()
	clearSlotLeases(ctx, t, opsPool)
	mgr := newTestSlotManager(t, opsPool, "boot-dyn", 2, 2, 30*time.Second)

	for _, id := range []string{"r1", "r2"} {
		if _, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: id, Repo: "org/app", Lane: config.LaneWriter}); err != nil {
			t.Fatalf("acquire %s: %v", id, err)
		}
	}
	if err := mgr.SetCaps(1, 1); err != nil {
		t.Fatalf("SetCaps(1, 1): %v", err)
	}

	r3Lease, r3Err := spawnAcquireAsync(ctx, mgr, durable.SlotAcquireRequest{RunID: "r3", Repo: "org/other", Lane: config.LaneWriter})
	waitUntilParked(t, mgr, 1)

	if err := mgr.ReleaseRunLeases(ctx, "r1"); err != nil {
		t.Fatalf("ReleaseRunLeases(r1): %v", err)
	}
	assertStillBlocked(t, "r3", r3Lease, r3Err)

	if err := mgr.ReleaseRunLeases(ctx, "r2"); err != nil {
		t.Fatalf("ReleaseRunLeases(r2): %v", err)
	}
	l3 := awaitLeaseResult(t, "r3", r3Lease, r3Err)
	if l3.ContainerSlotKey != "container:0" || l3.RepoSlotKey != "repo:org/other:0" {
		t.Fatalf("unexpected r3 lease: %+v", l3)
	}

	r4Lease, r4Err := spawnAcquireAsync(ctx, mgr, durable.SlotAcquireRequest{RunID: "r4", Repo: "org/other", Lane: config.LaneWriter})
	waitUntilParked(t, mgr, 1)
	if err := mgr.SetCaps(2, 2); err != nil {
		t.Fatalf("SetCaps(2, 2): %v", err)
	}
	l4 := awaitLeaseResult(t, "r4", r4Lease, r4Err)
	if l4.ContainerSlotKey != "container:1" || l4.RepoSlotKey != "repo:org/other:1" {
		t.Fatalf("unexpected r4 lease: %+v", l4)
	}
}

func runPriorityWaitQueueTest(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool) {
	t.Helper()
	clearSlotLeases(ctx, t, opsPool)
	mgr := newTestSlotManager(t, opsPool, "boot-prio", 1, 1, 30*time.Second)

	if _, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: "holder", Repo: "org/holder", Lane: config.LaneWriter}); err != nil {
		t.Fatalf("acquire holder: %v", err)
	}

	type acquiredEvent struct {
		runID string
		lane  config.Lane
	}
	events := make(chan acquiredEvent)
	errCh := make(chan error, 4)

	enqueueOrder := []struct {
		runID string
		lane  config.Lane
	}{
		{runID: "w-intake", lane: config.LaneIntake},
		{runID: "w-writer", lane: config.LaneWriter},
		{runID: "w-rebase", lane: config.LaneRebase},
		{runID: "w-cifix", lane: config.LaneCIFix},
	}

	var wg sync.WaitGroup
	for i, item := range enqueueOrder {
		wg.Add(1)
		go func(id string, lane config.Lane) {
			defer wg.Done()
			l, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{RunID: id, Repo: "org/shared", Lane: lane})
			if err != nil {
				errCh <- err
				return
			}
			events <- acquiredEvent{runID: l.RunID, lane: lane}
		}(item.runID, item.lane)
		waitUntilParked(t, mgr, i+1)
	}

	if err := mgr.ReleaseRunLeases(ctx, "holder"); err != nil {
		t.Fatalf("release holder: %v", err)
	}

	wantOrder := []config.Lane{config.LaneCIFix, config.LaneRebase, config.LaneWriter, config.LaneIntake}
	for _, wantLane := range wantOrder {
		select {
		case ev := <-events:
			if ev.lane != wantLane {
				t.Fatalf("priority wakeup got lane %q (run=%s), want %q", ev.lane, ev.runID, wantLane)
			}
			if err := mgr.ReleaseRunLeases(ctx, ev.runID); err != nil {
				t.Fatalf("release %s: %v", ev.runID, err)
			}
		case e := <-errCh:
			t.Fatalf("waiter errored: %v", e)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %q", wantLane)
		}
	}
	wg.Wait()
}

func runHeartbeatAndSweepTest(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool) {
	t.Helper()
	clearSlotLeases(ctx, t, opsPool)
	mgr := newTestSlotManager(t, opsPool, "boot-old", 1, 1, 200*time.Millisecond)

	if err := mgr.RenewLease(ctx, "missing-run", time.Second); !errors.Is(err, durable.ErrLeaseNotFound) {
		t.Fatalf("expected ErrLeaseNotFound, got %v", err)
	}

	l1, err := mgr.AcquireDualSlot(ctx, durable.SlotAcquireRequest{
		RunID: "short-run",
		Repo:  "org/ttl",
		Lane:  config.LaneWriter,
		TTL:   180 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AcquireDualSlot short-run: %v", err)
	}
	if err := mgr.RenewLease(ctx, "short-run", 250*time.Millisecond); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}

	var renewedExpiry time.Time
	if err := opsPool.QueryRow(ctx, `SELECT expires_at FROM ops.slot_leases WHERE slot_key = $1`, l1.ContainerSlotKey).Scan(&renewedExpiry); err != nil {
		t.Fatalf("query renewed expiry: %v", err)
	}
	if !renewedExpiry.After(l1.ExpiresAt) {
		t.Fatalf("expected renewed expiry (%v) > initial expiry (%v)", renewedExpiry, l1.ExpiresAt)
	}

	waiterLease, waiterErr := spawnAcquireAsync(ctx, mgr, durable.SlotAcquireRequest{
		RunID: "ttl-waiter",
		Repo:  "org/ttl",
		Lane:  config.LaneWriter,
		TTL:   30 * time.Second,
	})
	l2 := awaitLeaseResult(t, "ttl-waiter", waiterLease, waiterErr)
	if l2.RunID != "ttl-waiter" || l2.ContainerSlotKey != "container:0" {
		t.Fatalf("unexpected ttl-waiter lease: %+v", l2)
	}

	verifyBootSweep(ctx, t, opsPool, mgr)
}

func verifyBootSweep(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool, mgr *durable.SlotLeaseManager) {
	t.Helper()
	if _, err := opsPool.Exec(ctx, `
		INSERT INTO ops.slot_leases (slot_key, run_id, daemon_boot_id, expires_at)
		VALUES
			('container:1', 'current-boot-run', 'boot-new', now() + interval '1 minute'),
			('repo:org/keep:0', 'current-boot-run', 'boot-new', now() + interval '1 minute'),
			('container:2', 'expired-same-boot', 'boot-new', now() - interval '10 seconds')
	`); err != nil {
		t.Fatalf("seed boot-new leases: %v", err)
	}

	// VerifyRunBootID: active matching boot succeeds, wrong boot returns BootIDMismatchError,
	// expired or missing run returns ErrLeaseNotFound.
	if err := mgr.VerifyRunBootID(ctx, "current-boot-run", "boot-new"); err != nil {
		t.Fatalf("VerifyRunBootID matching boot failed: %v", err)
	}
	err := mgr.VerifyRunBootID(ctx, "current-boot-run", "boot-other")
	if !errors.Is(err, durable.ErrBootIDMismatch) {
		t.Fatalf("expected ErrBootIDMismatch, got %v", err)
	}
	var mismatchErr *durable.BootIDMismatchError
	if !errors.As(err, &mismatchErr) || len(mismatchErr.ActualBootIDs) != 1 || mismatchErr.ActualBootIDs[0] != "boot-new" {
		t.Fatalf("unexpected BootIDMismatchError payload: %+v", mismatchErr)
	}
	if err := mgr.VerifyRunBootID(ctx, "expired-same-boot", "boot-new"); !errors.Is(err, durable.ErrLeaseNotFound) {
		t.Fatalf("expected ErrLeaseNotFound for expired lease, got %v", err)
	}
	if err := mgr.VerifyRunBootID(ctx, "does-not-exist", "boot-new"); !errors.Is(err, durable.ErrLeaseNotFound) {
		t.Fatalf("expected ErrLeaseNotFound for missing lease, got %v", err)
	}

	// ListStaleBootLeases inspects orphaned/expired leases without deleting them.
	stale, err := mgr.ListStaleBootLeases(ctx, "boot-new")
	if err != nil {
		t.Fatalf("ListStaleBootLeases: %v", err)
	}
	if len(stale) != 2 {
		t.Fatalf("expected 2 grouped stale runs (expired-same-boot + ttl-waiter), got %d: %+v", len(stale), stale)
	}
	if stale[0].RunID != "expired-same-boot" || stale[0].DaemonBootID != "boot-new" || stale[0].ContainerSlotKey != "container:2" || stale[0].RepoSlotKey != "" {
		t.Fatalf("unexpected stale[0]: %+v", stale[0])
	}
	if stale[1].RunID != "ttl-waiter" || stale[1].DaemonBootID != "boot-old" || stale[1].ContainerSlotKey != "container:0" || stale[1].RepoSlotKey != "repo:org/ttl:0" || stale[1].Repo != "org/ttl" {
		t.Fatalf("unexpected stale[1]: %+v", stale[1])
	}

	deleted, err := mgr.SweepStaleBootLeases(ctx, "boot-new")
	if err != nil {
		t.Fatalf("SweepStaleBootLeases: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("expected 3 stale rows swept (2 boot-old + 1 expired), got %d", deleted)
	}

	remainingStale, err := mgr.ListStaleBootLeases(ctx, "boot-new")
	if err != nil {
		t.Fatalf("ListStaleBootLeases after sweep: %v", err)
	}
	if len(remainingStale) != 0 {
		t.Fatalf("expected 0 stale leases after sweep, got %+v", remainingStale)
	}

	var remaining int
	if err := opsPool.QueryRow(ctx, `SELECT count(*) FROM ops.slot_leases`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining slot_leases: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("expected 2 boot-new rows preserved, got %d", remaining)
	}
}
