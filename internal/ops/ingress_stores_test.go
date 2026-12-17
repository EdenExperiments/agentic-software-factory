package ops_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EdenExperiments/agentic-software-factory/internal/ingress"
	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

const sqlStateInsufficientPrivilege = "42501"

func TestPostgresIngressStores(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = opsPool.Exec(bg, `DELETE FROM ops.etag_cache`)
		_, _ = opsPool.Exec(bg, `DELETE FROM ops.webhook_deliveries`)
		_, _ = opsPool.Exec(bg, `DELETE FROM ops.processed_events`)
	})

	clk := newFakeClock(time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC))

	t.Run("etag_cache", func(t *testing.T) {
		verifyPostgresETagCacheStore(ctx, t, opsPool, clk)
	})
	t.Run("webhook_deliveries_ttl_and_prune", func(t *testing.T) {
		verifyPostgresWebhookDedupStore(ctx, t, opsPool, clk)
	})
	t.Run("processed_events_ttl_and_prune", func(t *testing.T) {
		verifyPostgresProcessedEventStore(ctx, t, opsPool, clk)
	})
}

func verifyPostgresETagCacheStore(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool, clk *fakeClock) {
	t.Helper()
	if _, err := ops.NewPostgresETagCacheStore(nil, clk); err == nil {
		t.Fatal("expected error for nil pool")
	}
	store, err := ops.NewPostgresETagCacheStore(opsPool, clk)
	if err != nil {
		t.Fatalf("NewPostgresETagCacheStore: %v", err)
	}

	streamKey := uniqueID("org/repo:issues")
	if _, found, err := store.Get(ctx, streamKey); err != nil || found {
		t.Fatalf("Get missing = (%v, %v), want (false, nil)", found, err)
	}

	hw := clk.Now().Add(-5 * time.Minute)
	putAndVerifyETagEntry(ctx, t, store, ingress.ETagCacheEntry{
		StreamKey:           streamKey,
		ETag:                `"v1"`,
		HighWaterAt:         &hw,
		PollIntervalSeconds: 15,
	})

	hw2 := hw.Add(2 * time.Minute)
	putAndVerifyETagEntry(ctx, t, store, ingress.ETagCacheEntry{
		StreamKey:           streamKey,
		ETag:                `"v2"`,
		HighWaterAt:         &hw2,
		PollIntervalSeconds: 45,
		UpdatedAt:           clk.Now(),
	})
}

func putAndVerifyETagEntry(ctx context.Context, t *testing.T, store *ops.PostgresETagCacheStore, entry ingress.ETagCacheEntry) {
	t.Helper()
	if err := store.Put(ctx, entry); err != nil {
		t.Fatalf("Put %s: %v", entry.ETag, err)
	}
	got, found, err := store.Get(ctx, entry.StreamKey)
	if err != nil || !found || got.ETag != entry.ETag || got.PollIntervalSeconds != entry.PollIntervalSeconds {
		t.Fatalf("Get %s = (%+v, %v, %v)", entry.ETag, got, found, err)
	}
	if entry.HighWaterAt != nil && (got.HighWaterAt == nil || !got.HighWaterAt.Equal(*entry.HighWaterAt)) {
		t.Fatalf("HighWaterAt = %v, want %v", got.HighWaterAt, *entry.HighWaterAt)
	}
}

func verifyPostgresWebhookDedupStore(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool, clk *fakeClock) {
	t.Helper()
	if _, err := ops.NewPostgresWebhookDedupStore(nil, clk); err == nil {
		t.Fatal("expected error for nil pool")
	}
	store, err := ops.NewPostgresWebhookDedupStore(opsPool, clk)
	if err != nil {
		t.Fatalf("NewPostgresWebhookDedupStore: %v", err)
	}

	deliveryID := uniqueID("deliv")
	exp := clk.Now().Add(time.Minute)
	if dup, err := store.RecordDelivery(ctx, deliveryID, "issues", exp); err != nil || dup {
		t.Fatalf("first RecordDelivery = (%v, %v), want (false, nil)", dup, err)
	}
	if dup, err := store.RecordDelivery(ctx, deliveryID, "issues", exp); err != nil || !dup {
		t.Fatalf("second RecordDelivery = (%v, %v), want (true, nil)", dup, err)
	}

	clk.Advance(2 * time.Minute)
	if dup, err := store.RecordDelivery(ctx, deliveryID, "pull_request", clk.Now().Add(time.Minute)); err != nil || dup {
		t.Fatalf("expired RecordDelivery = (%v, %v), want (false, nil)", dup, err)
	}

	clk.Advance(2 * time.Minute)
	if pruned, err := store.PruneExpired(ctx); err != nil || pruned < 1 {
		t.Fatalf("PruneExpired = (%d, %v), want >= 1", pruned, err)
	}
}

func verifyPostgresProcessedEventStore(ctx context.Context, t *testing.T, opsPool *pgxpool.Pool, clk *fakeClock) {
	t.Helper()
	if _, err := ops.NewPostgresProcessedEventStore(nil, clk); err == nil {
		t.Fatal("expected error for nil pool")
	}
	store, err := ops.NewPostgresProcessedEventStore(opsPool, clk)
	if err != nil {
		t.Fatalf("NewPostgresProcessedEventStore: %v", err)
	}

	evKey := uniqueID("issue:org/repo#1")
	exp := clk.Now().Add(time.Minute)
	if seen, err := store.MarkProcessed(ctx, evKey, ingress.SourcePoller, exp); err != nil || seen {
		t.Fatalf("first MarkProcessed = (%v, %v), want (false, nil)", seen, err)
	}
	if seen, err := store.MarkProcessed(ctx, evKey, ingress.SourceWebhook, exp); err != nil || !seen {
		t.Fatalf("duplicate MarkProcessed = (%v, %v), want (true, nil)", seen, err)
	}

	clk.Advance(2 * time.Minute)
	if seen, err := store.MarkProcessedWithGitHubEventID(ctx, evKey, ingress.SourceWebhook, "gh-evt-99", clk.Now().Add(time.Minute)); err != nil || seen {
		t.Fatalf("expired MarkProcessedWithGitHubEventID = (%v, %v), want (false, nil)", seen, err)
	}

	clk.Advance(2 * time.Minute)
	if pruned, err := store.PruneExpired(ctx); err != nil || pruned < 1 {
		t.Fatalf("PruneExpired = (%d, %v), want >= 1", pruned, err)
	}
}

func TestAuditLogStores(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	if _, err := opsPool.Exec(ctx, `DELETE FROM ops.audit_log`); err != nil {
		t.Fatalf("clear ops.audit_log: %v", err)
	}
	t.Cleanup(func() {
		_, _ = opsPool.Exec(context.Background(), `DELETE FROM ops.audit_log`)
	})

	classifier := secretclassifier.New()
	memAudit := ops.NewMemoryAuditLogStore(newFakeClock(time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)), classifier)
	pgAudit, err := ops.NewPostgresAuditLogStore(opsPool, classifier)
	if err != nil {
		t.Fatalf("NewPostgresAuditLogStore: %v", err)
	}
	if _, err := ops.NewPostgresAuditLogStore(nil, nil); err == nil {
		t.Fatal("expected error for nil pool")
	}

	t.Run("memory", func(t *testing.T) { verifyAuditStoreBehavior(ctx, t, memAudit) })
	t.Run("postgres", func(t *testing.T) { verifyAuditStoreBehavior(ctx, t, pgAudit) })
}

func verifyAuditStoreBehavior(ctx context.Context, t *testing.T, store ops.AuditLogStore) {
	t.Helper()
	if _, err := store.Record(ctx, ops.AuditEntry{Actor: "op"}); !errors.Is(err, ops.ErrInvalidAuditEntry) {
		t.Fatalf("expected ErrInvalidAuditEntry, got %v", err)
	}

	rawCred := "ghp_" + strings.Repeat("Z9x8", 10)
	recCtx := ops.WithTraceID(ctx, "trace-audit-1")
	first, err := store.Record(recCtx, ops.AuditEntry{
		Actor:  "operator",
		Action: "pause",
		Target: "daemon token=" + rawCred,
	})
	if err != nil {
		t.Fatalf("Record first: %v", err)
	}
	if first.ID <= 0 || first.TraceID != "trace-audit-1" {
		t.Fatalf("unexpected first AuditEntry: %+v", first)
	}
	if strings.Contains(first.Target, rawCred) || !strings.Contains(first.Target, "[REDACTED:") {
		t.Fatalf("expected secret redacted in audit target, got %q", first.Target)
	}

	if _, err := store.Record(ctx, ops.AuditEntry{
		Actor:   "operator",
		Action:  "resume",
		Target:  "daemon",
		TraceID: "trace-audit-2",
	}); err != nil {
		t.Fatalf("Record second: %v", err)
	}

	recent, err := store.ListRecent(ctx, 1)
	if err != nil {
		t.Fatalf("ListRecent(1): %v", err)
	}
	if len(recent) != 1 || recent[0].Action != "resume" || recent[0].TraceID != "trace-audit-2" {
		t.Fatalf("unexpected ListRecent(1): %+v", recent)
	}
}

func TestOpsRoleSchemaIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opsPool := openTestOpsPool(t)
	factoryPool := openTestFactoryPool(t)
	reviewPool := openTestReviewPool(t)

	opsDenied := []string{
		"SELECT count(*) FROM factory.tasks",
		"SELECT count(*) FROM factory.river_job",
		"SELECT count(*) FROM review.pr_reviews",
		"SELECT count(*) FROM review.river_job",
		"INSERT INTO factory.tasks (task_id, repo, issue_number, status) VALUES ('t-denied', 'org/repo', 991, 'queued')",
		"INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, head_sha, overall_severity, decision) VALUES ('r-denied', 'k-denied', 'org/repo', 'sha', 'low', 'approve')",
		"CREATE TABLE ops.forbidden_ddl (id INT)",
		"CREATE TABLE public.forbidden_ddl (id INT)",
	}
	assertDeniedSQL(ctx, t, opsPool, opsDenied)

	otherRolesDenied := []string{
		"SELECT count(*) FROM ops.daemon_state",
		"SELECT count(*) FROM ops.budget_ledger",
		"SELECT count(*) FROM ops.audit_log",
		"SELECT count(*) FROM ops.etag_cache",
		"SELECT count(*) FROM ops.webhook_deliveries",
		"SELECT count(*) FROM ops.processed_events",
		"UPDATE ops.daemon_state SET state = 'paused' WHERE id = 1",
		"INSERT INTO ops.audit_log (actor, action, target) VALUES ('x', 'y', 'z')",
	}
	assertDeniedSQL(ctx, t, factoryPool, otherRolesDenied)
	assertDeniedSQL(ctx, t, reviewPool, otherRolesDenied)
}

func assertDeniedSQL(ctx context.Context, t *testing.T, pool *pgxpool.Pool, stmts []string) {
	t.Helper()
	for _, stmt := range stmts {
		_, err := pool.Exec(ctx, stmt)
		if err == nil {
			t.Fatalf("expected SQLSTATE %s for %q, got nil", sqlStateInsufficientPrivilege, stmt)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != sqlStateInsufficientPrivilege {
			t.Fatalf("expected SQLSTATE %s for %q, got %v", sqlStateInsufficientPrivilege, stmt, err)
		}
	}
}
