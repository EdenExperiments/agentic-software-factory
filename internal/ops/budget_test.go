package ops_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

type testBudgetStore interface {
	core.BudgetPort
	core.BudgetLeaseRenewer
	ops.BudgetMetricsReader
	ExpireStaleReservations(ctx context.Context) (int64, error)
}

func clearBudgetLedger(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `DELETE FROM ops.budget_ledger`); err != nil {
		t.Fatalf("clear ops.budget_ledger: %v", err)
	}
}

func TestBudgetValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if _, err := ops.NewPostgresBudgetStore(nil, ops.BudgetConfig{}); err == nil {
		t.Fatal("expected error for nil ops pool")
	}
	if _, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{DefaultTaskCapUSD: -1}); err == nil {
		t.Fatal("expected error for negative default cap")
	}
	if _, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{DefaultGlobalDailyCapUSD: math.NaN()}); err == nil {
		t.Fatal("expected error for NaN default cap")
	}

	store, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{})
	if err != nil {
		t.Fatalf("NewMemoryBudgetStore: %v", err)
	}

	badReqs := []core.BudgetReserveRequest{
		{RepoFullName: "org/app", TaskKey: "org/app#1", RunID: "r1", Pool: core.BudgetPool("bad")},
		{RepoFullName: "", TaskKey: "org/app#1", RunID: "r1", Pool: core.BudgetPoolFactory},
		{RepoFullName: "org/app", TaskKey: "", RunID: "r1", Pool: core.BudgetPoolFactory},
		{RepoFullName: "org/app", TaskKey: "org/app#1", RunID: "", Pool: core.BudgetPoolFactory},
		{RepoFullName: "org/app", TaskKey: "org/app#1", RunID: "r1", Pool: core.BudgetPoolFactory, ClaimEpoch: -1},
		{RepoFullName: "org/app", TaskKey: "org/app#1", RunID: "r1", Pool: core.BudgetPoolFactory, AmountUSD: -0.01},
		{RepoFullName: "org/app", TaskKey: "org/app#1", RunID: "r1", Pool: core.BudgetPoolFactory, TaskCapUSD: math.Inf(1)},
	}
	for i, req := range badReqs {
		if _, err := store.Reserve(ctx, req); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
			t.Fatalf("case %d: expected ErrInvalidBudgetRequest, got %v", i, err)
		}
	}

	assertInvalidSettleReleaseRenew(ctx, t, store)
}

func assertInvalidSettleReleaseRenew(ctx context.Context, t *testing.T, store testBudgetStore) {
	t.Helper()
	if err := store.Settle(ctx, core.BudgetSettleRequest{ActualUSD: 1}); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
		t.Fatalf("expected ErrInvalidBudgetRequest on empty IDs, got %v", err)
	}
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: "r1", ClaimEpoch: -1}); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
		t.Fatalf("expected ErrInvalidBudgetRequest on negative epoch, got %v", err)
	}
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: "r1", ActualUSD: -1}); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
		t.Fatalf("expected ErrInvalidBudgetRequest on negative actual_usd, got %v", err)
	}
	if err := store.Release(ctx, "", 0); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
		t.Fatalf("expected ErrInvalidBudgetRequest on empty Release ID, got %v", err)
	}
	if err := store.Renew(ctx, "", 0, time.Minute); !errors.Is(err, ops.ErrInvalidBudgetRequest) {
		t.Fatalf("expected ErrInvalidBudgetRequest on empty Renew ID, got %v", err)
	}
}

func TestMemoryBudgetStoreContract(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 12, 10, 23, 50, 0, 0, time.UTC))
	store, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{
		Clock:      clk,
		IDGen:      &seqIDGen{prefix: "memres"},
		DefaultTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewMemoryBudgetStore: %v", err)
	}
	runBudgetContractSuite(t, store, clk)
}

func TestPostgresBudgetStoreContract(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	clearBudgetLedger(ctx, t, opsPool)
	t.Cleanup(func() {
		clearBudgetLedger(context.Background(), t, opsPool)
	})

	clk := newFakeClock(time.Date(2026, 12, 10, 23, 50, 0, 0, time.UTC))
	store, err := ops.NewPostgresBudgetStore(opsPool, ops.BudgetConfig{
		Clock:      clk,
		IDGen:      &seqIDGen{prefix: "pgres"},
		DefaultTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewPostgresBudgetStore: %v", err)
	}
	runBudgetContractSuite(t, store, clk)
}

func runBudgetContractSuite(t *testing.T, store testBudgetStore, clk *fakeClock) {
	t.Helper()
	ctx := context.Background()

	verifyReserveIdempotencyAndSettle(ctx, t, store)
	verifyPoolsAndUTCDayRollover(ctx, t, store, clk)
	verifyOrphanTTLRenewAndCAS(ctx, t, store, clk)
	verifyBudgetMetricsSnapshot(ctx, t, store)
}

func mustReserveAllowed(ctx context.Context, t *testing.T, store testBudgetStore, req core.BudgetReserveRequest) core.BudgetReserveResult {
	t.Helper()
	res, err := store.Reserve(ctx, req)
	if err != nil || !res.Allowed || res.ReservationID == "" {
		t.Fatalf("Reserve(%s) = (%+v, %v), want allowed", req.RunID, res, err)
	}
	return res
}

func verifyReserveIdempotencyAndSettle(ctx context.Context, t *testing.T, store testBudgetStore) {
	t.Helper()
	req1 := core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#1",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        1,
		AmountUSD:         3.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   6.00,
		GlobalDailyCapUSD: 8.00,
	}
	ok, err := store.CanReserve(ctx, req1)
	if err != nil || !ok {
		t.Fatalf("CanReserve(req1) = (%v, %v), want (true, nil)", ok, err)
	}

	res1 := mustReserveAllowed(ctx, t, store, req1)
	if res1.RemainingUSD != 2.00 {
		t.Fatalf("RemainingUSD = %v, want 2.00", res1.RemainingUSD)
	}

	// Idempotent duplicate reserve reuses hold without double-counting.
	res1Dup, err := store.Reserve(ctx, req1)
	if err != nil || !res1Dup.Allowed || res1Dup.ReservationID != res1.ReservationID || res1Dup.RemainingUSD != 2.00 {
		t.Fatalf("duplicate Reserve = (%+v, %v), want ID %q rem 2.00", res1Dup, err, res1.ReservationID)
	}

	verifySettleEpochAndPostSettleErrors(ctx, t, store, req1, res1.ReservationID)
}

func verifySettleEpochAndPostSettleErrors(
	ctx context.Context,
	t *testing.T,
	store testBudgetStore,
	req1 core.BudgetReserveRequest,
	reservationID string,
) {
	t.Helper()
	req1BadEpoch := req1
	req1BadEpoch.ClaimEpoch = 2
	if _, err := store.Reserve(ctx, req1BadEpoch); !errors.Is(err, ops.ErrClaimEpochMismatch) || !errors.Is(err, durable.ErrClaimEpochMismatch) {
		t.Fatalf("expected ErrClaimEpochMismatch, got %v", err)
	}

	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: reservationID, RunID: req1.RunID, ClaimEpoch: 99, ActualUSD: 1.25}); !errors.Is(err, ops.ErrClaimEpochMismatch) {
		t.Fatalf("Settle wrong epoch err = %v, want ErrClaimEpochMismatch", err)
	}
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: reservationID, RunID: req1.RunID, ClaimEpoch: 1, ActualUSD: 1.25}); err != nil {
		t.Fatalf("Settle(res1): %v", err)
	}
	if err := store.Release(ctx, reservationID, 1); !errors.Is(err, ops.ErrReservationNotActive) {
		t.Fatalf("Release settled err = %v, want ErrReservationNotActive", err)
	}
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: reservationID, ClaimEpoch: 1, ActualUSD: 1.0}); !errors.Is(err, ops.ErrReservationNotActive) {
		t.Fatalf("second Settle err = %v, want ErrReservationNotActive", err)
	}
}

func verifyPoolsAndUTCDayRollover(ctx context.Context, t *testing.T, store testBudgetStore, clk *fakeClock) {
	t.Helper()
	req2 := core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#2",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        0,
		AmountUSD:         4.50,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   6.00,
		GlobalDailyCapUSD: 8.00,
	}
	mustReserveAllowed(ctx, t, store, req2)
	if err := store.Settle(ctx, core.BudgetSettleRequest{RunID: req2.RunID, ClaimEpoch: 0, ActualUSD: 4.50}); err != nil {
		t.Fatalf("Settle(req2) by RunID: %v", err)
	}

	reqRevDeny, err := store.Reserve(ctx, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#pr-10",
		Pool:              core.BudgetPoolReviewExternal,
		AmountUSD:         2.50,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   10.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err != nil || reqRevDeny.Allowed || reqRevDeny.Reason != "global_daily_cap_exceeded" {
		t.Fatalf("expected global_daily_cap_exceeded, got (%+v, %v)", reqRevDeny, err)
	}
	resRevOK := mustReserveAllowed(ctx, t, store, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#pr-10",
		Pool:              core.BudgetPoolReviewExternal,
		AmountUSD:         2.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   10.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: resRevOK.ReservationID, ClaimEpoch: 0, ActualUSD: 2.00}); err != nil {
		t.Fatalf("Settle(resRevOK): %v", err)
	}

	// Cross UTC midnight boundary -> Day 2.
	clk.Advance(15 * time.Minute)
	resDay2 := mustReserveAllowed(ctx, t, store, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#3",
		Pool:              core.BudgetPoolFactory,
		AmountUSD:         5.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   6.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err := store.Release(ctx, resDay2.ReservationID, 0); err != nil {
		t.Fatalf("Release(resDay2): %v", err)
	}

	// Per-task cap persists across UTC days.
	taskCapDeny, err := store.Reserve(ctx, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/alpha",
		TaskKey:           "org/alpha#2",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        1,
		AmountUSD:         0.75,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   6.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err != nil || taskCapDeny.Allowed || taskCapDeny.Reason != "per_task_cap_exceeded" {
		t.Fatalf("expected per_task_cap_exceeded across UTC day boundary, got (%+v, %v)", taskCapDeny, err)
	}
}

func verifyOrphanTTLRenewAndCAS(ctx context.Context, t *testing.T, store testBudgetStore, clk *fakeClock) {
	t.Helper()
	resOrphan := mustReserveAllowed(ctx, t, store, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/beta",
		TaskKey:           "org/beta#1",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        3,
		AmountUSD:         4.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   5.00,
		GlobalDailyCapUSD: 8.00,
		TTL:               2 * time.Minute,
	})

	clk.Advance(90 * time.Second)
	if err := store.Renew(ctx, resOrphan.ReservationID, 3, 2*time.Minute); err != nil {
		t.Fatalf("Renew active reservation: %v", err)
	}

	clk.Advance(90 * time.Second)
	canBlocked, err := store.CanReserve(ctx, core.BudgetReserveRequest{
		RepoFullName:      "org/beta",
		Pool:              core.BudgetPoolFactory,
		AmountUSD:         2.00,
		RepoDailyCapUSD:   5.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err != nil || canBlocked {
		t.Fatalf("expected CanReserve=false while renewed hold active, got (%v, %v)", canBlocked, err)
	}

	clk.Advance(31 * time.Second)
	canAfterExpiry, err := store.CanReserve(ctx, core.BudgetReserveRequest{
		RepoFullName:      "org/beta",
		Pool:              core.BudgetPoolFactory,
		AmountUSD:         4.00,
		RepoDailyCapUSD:   5.00,
		GlobalDailyCapUSD: 8.00,
	})
	if err != nil || !canAfterExpiry {
		t.Fatalf("expected CanReserve=true after TTL expiry, got (%v, %v)", canAfterExpiry, err)
	}

	if err := store.Renew(ctx, resOrphan.ReservationID, 3, time.Minute); !errors.Is(err, ops.ErrReservationExpired) || !errors.Is(err, ops.ErrReservationNotActive) {
		t.Fatalf("Renew expired err = %v, want ErrReservationExpired + ErrReservationNotActive", err)
	}

	mustReserveAllowed(ctx, t, store, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/beta",
		TaskKey:           "org/beta#2",
		Pool:              core.BudgetPoolFactory,
		AmountUSD:         2.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   5.00,
		GlobalDailyCapUSD: 8.00,
	})

	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: resOrphan.ReservationID, ClaimEpoch: 2, ActualUSD: 0.50}); !errors.Is(err, ops.ErrClaimEpochMismatch) {
		t.Fatalf("Settle expired wrong epoch = %v, want ErrClaimEpochMismatch", err)
	}
	if err := store.Settle(ctx, core.BudgetSettleRequest{ReservationID: resOrphan.ReservationID, ClaimEpoch: 3, ActualUSD: 0.50}); err != nil {
		t.Fatalf("Settle expired right epoch: %v", err)
	}

	verifyExpiredReleaseCAS(ctx, t, store, clk)
}

func verifyExpiredReleaseCAS(ctx context.Context, t *testing.T, store testBudgetStore, clk *fakeClock) {
	t.Helper()
	resOrphanRelease := mustReserveAllowed(ctx, t, store, core.BudgetReserveRequest{
		RunID:             uniqueID("run"),
		RepoFullName:      "org/gamma",
		TaskKey:           "org/gamma#1",
		Pool:              core.BudgetPoolFactory,
		ClaimEpoch:        4,
		AmountUSD:         1.00,
		TaskCapUSD:        5.00,
		RepoDailyCapUSD:   5.00,
		GlobalDailyCapUSD: 8.00,
		TTL:               time.Minute,
	})
	clk.Advance(2 * time.Minute)
	if expiredN, err := store.ExpireStaleReservations(ctx); err != nil || expiredN < 1 {
		t.Fatalf("ExpireStaleReservations = (%d, %v), want >= 1", expiredN, err)
	}
	if err := store.Release(ctx, resOrphanRelease.ReservationID, 5); !errors.Is(err, ops.ErrClaimEpochMismatch) {
		t.Fatalf("Release expired wrong epoch = %v, want ErrClaimEpochMismatch", err)
	}
	if err := store.Release(ctx, resOrphanRelease.ReservationID, 4); err != nil {
		t.Fatalf("Release expired right epoch: %v", err)
	}
}

func verifyBudgetMetricsSnapshot(ctx context.Context, t *testing.T, store testBudgetStore) {
	t.Helper()
	metrics, err := store.ReadBudgetMetrics(ctx)
	if err != nil {
		t.Fatalf("ReadBudgetMetrics: %v", err)
	}
	if metrics.ActiveReservations != 1 || metrics.ActiveReservedUSD != 2.00 {
		t.Fatalf("unexpected active metrics: %+v", metrics)
	}
	if metrics.DailyTotalSpendUSD != 0.50 || metrics.DailyFactorySpendUSD != 0.50 {
		t.Fatalf("unexpected Day 2 daily spend metrics: %+v", metrics)
	}
	if metrics.StatusCounts["settled"] != 4 || metrics.StatusCounts["released"] != 2 || metrics.StatusCounts["reserved"] != 1 {
		t.Fatalf("unexpected status counts: %+v", metrics.StatusCounts)
	}
}

func TestMemoryBudgetStoreConcurrentRace(t *testing.T) {
	t.Parallel()

	store, err := ops.NewMemoryBudgetStore(ops.BudgetConfig{})
	if err != nil {
		t.Fatalf("NewMemoryBudgetStore: %v", err)
	}
	runConcurrentBudgetContention(t, store)
}

func TestPostgresBudgetStoreAdvisoryLockContention(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	clearBudgetLedger(ctx, t, opsPool)
	t.Cleanup(func() {
		clearBudgetLedger(context.Background(), t, opsPool)
	})

	store, err := ops.NewPostgresBudgetStore(opsPool, ops.BudgetConfig{
		Clock: newFakeClock(time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewPostgresBudgetStore: %v", err)
	}
	runConcurrentBudgetContention(t, store)
}

func runConcurrentBudgetContention(t *testing.T, store testBudgetStore) {
	t.Helper()
	ctx := context.Background()

	const workers = 12
	var allowedCount atomic.Int32
	errCh := make(chan error, workers)
	startGate := make(chan struct{})

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			res, err := store.Reserve(ctx, core.BudgetReserveRequest{
				RunID:             fmt.Sprintf("%s-%d", uniqueID("race"), idx),
				RepoFullName:      "org/concurrent",
				TaskKey:           fmt.Sprintf("org/concurrent#%d", idx),
				Pool:              core.BudgetPoolFactory,
				AmountUSD:         3.00,
				TaskCapUSD:        5.00,
				RepoDailyCapUSD:   10.00,
				GlobalDailyCapUSD: 10.00,
			})
			if err != nil {
				errCh <- err
				return
			}
			if res.Allowed {
				allowedCount.Add(1)
			}
		}(i)
	}
	close(startGate)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent Reserve error: %v", err)
	}
	if got := allowedCount.Load(); got != 3 {
		t.Fatalf("concurrent Reserve allowed %d requests, want exactly 3 under $10 cap", got)
	}
}
