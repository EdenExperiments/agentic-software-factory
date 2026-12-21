package migrations_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
)

const (
	sqlStateInsufficientPrivilege = "42501"
	sqlStateUniqueViolation       = "23505"
	sqlStateCheckViolation        = "23514"
	sqlStateForeignKeyViolation   = "23503"
)

func TestBootstrapRolesSQL(t *testing.T) {
	sql := migrations.BootstrapRolesSQL()
	requiredSnippets := []string{
		"migrator_role",
		"factory_role",
		"review_role",
		"ops_role",
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
		"CREATE SCHEMA IF NOT EXISTS factory AUTHORIZATION migrator_role",
		"CREATE SCHEMA IF NOT EXISTS review AUTHORIZATION migrator_role",
		"CREATE SCHEMA IF NOT EXISTS ops AUTHORIZATION migrator_role",
		"GRANT USAGE ON SCHEMA factory TO factory_role",
		"GRANT USAGE ON SCHEMA review TO review_role",
		"GRANT USAGE ON SCHEMA ops TO ops_role",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(sql, snippet) {
			t.Fatalf("BootstrapRolesSQL() missing expected snippet %q", snippet)
		}
	}
}

func TestMigrateValidation(t *testing.T) {
	ctx := context.Background()
	if err := migrations.MigrateAll(ctx, "   "); err == nil {
		t.Fatal("MigrateAll with empty DSN unexpectedly succeeded")
	}
	if err := migrations.MigratePool(ctx, nil); err == nil {
		t.Fatal("MigratePool with nil pool unexpectedly succeeded")
	}
}

func TestMigrateAllAndRoleIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	hostPort, adminDSN := startPostgresContainer(ctx, t)
	bootstrapAndMigrateTwice(ctx, t, hostPort, adminDSN)

	factoryDSN := buildRoleDSN(hostPort, "factory_role", localDevCred("factory"), "factory")
	reviewDSN := buildRoleDSN(hostPort, "review_role", localDevCred("review"), "review")
	opsDSN := buildRoleDSN(hostPort, "ops_role", localDevCred("ops"), "ops")

	factoryPool := openPool(ctx, t, factoryDSN)
	reviewPool := openPool(ctx, t, reviewDSN)
	opsPool := openPool(ctx, t, opsDSN)

	t.Run("expected_tables_and_seed_state", func(t *testing.T) {
		verifyTablesAndSeed(ctx, t, openPool(ctx, t, adminDSN))
	})
	t.Run("factory_role_dml_and_isolation", func(t *testing.T) {
		verifyFactoryRoleDML(ctx, t, factoryPool)
		verifyDeniedAccess(ctx, t, factoryPool, []string{
			"SELECT count(*) FROM review.pr_reviews",
			"SELECT count(*) FROM review.verdicts",
			"SELECT count(*) FROM review.findings",
			"SELECT count(*) FROM review.feedback_ratings",
			"SELECT count(*) FROM review.river_job",
			"SELECT count(*) FROM ops.daemon_state",
			"SELECT count(*) FROM ops.budget_ledger",
			"INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, head_sha, overall_severity, decision) VALUES ('r-x', 'k-x', 'org/repo', 'sha', 'low', 'approve')",
			"INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision) VALUES ('v-x', 'r-x', 'vk-x', 'org/repo', 'pr_only', 'sha', 'low', 10, 'none', 'approve')",
			"INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, file, message) VALUES ('f-x', 'v-x', 'fp-x', 'correctness', 'low', 'a.go', 'msg')",
			"INSERT INTO review.feedback_ratings (rating_id, review_id, idempotency_key, rating, rater) VALUES ('fr-x', 'r-x', 'fk-x', 'useful', 'alice')",
			"UPDATE ops.daemon_state SET state = 'paused' WHERE id = 1",
			"CREATE TABLE factory.forbidden_ddl (id INT)",
			"CREATE TABLE public.forbidden_ddl (id INT)",
		})
	})
	t.Run("review_role_dml_and_isolation", func(t *testing.T) {
		verifyReviewRoleDML(ctx, t, reviewPool)
		verifyDeniedAccess(ctx, t, reviewPool, []string{
			"SELECT count(*) FROM factory.tasks",
			"SELECT count(*) FROM factory.river_job",
			"SELECT count(*) FROM ops.daemon_state",
			"SELECT count(*) FROM ops.budget_ledger",
			"INSERT INTO factory.tasks (task_id, repo, issue_number, status) VALUES ('t-x', 'org/repo', 999, 'queued')",
			"UPDATE ops.daemon_state SET state = 'paused' WHERE id = 1",
			"CREATE TABLE review.forbidden_ddl (id INT)",
			"CREATE TABLE public.forbidden_ddl (id INT)",
		})
	})
	t.Run("ops_role_dml_and_isolation", func(t *testing.T) {
		verifyOpsRoleDML(ctx, t, opsPool)
		verifyDeniedAccess(ctx, t, opsPool, []string{
			"SELECT count(*) FROM factory.tasks",
			"SELECT count(*) FROM factory.river_job",
			"SELECT count(*) FROM review.pr_reviews",
			"SELECT count(*) FROM review.verdicts",
			"SELECT count(*) FROM review.findings",
			"SELECT count(*) FROM review.feedback_ratings",
			"SELECT count(*) FROM review.river_job",
			"INSERT INTO factory.tasks (task_id, repo, issue_number, status) VALUES ('t-y', 'org/repo', 998, 'queued')",
			"INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, head_sha, overall_severity, decision) VALUES ('r-y', 'k-y', 'org/repo', 'sha', 'low', 'approve')",
			"INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision) VALUES ('v-y', 'r-y', 'vk-y', 'org/repo', 'pr_only', 'sha', 'low', 10, 'none', 'approve')",
			"INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, file, message) VALUES ('f-y', 'v-y', 'fp-y', 'correctness', 'low', 'a.go', 'msg')",
			"INSERT INTO review.feedback_ratings (rating_id, review_id, idempotency_key, rating, rater) VALUES ('fr-y', 'r-y', 'fk-y', 'useful', 'alice')",
			"CREATE TABLE ops.forbidden_ddl (id INT)",
			"CREATE TABLE public.forbidden_ddl (id INT)",
		})
	})
	t.Run("unique_and_check_constraints", func(t *testing.T) {
		verifyFactoryConstraints(ctx, t, factoryPool)
		verifyReviewConstraints(ctx, t, reviewPool)
		verifyOpsConstraints(ctx, t, opsPool)
	})
	t.Run("slice3_review_down_up_roundtrip", func(t *testing.T) {
		migratorDSN := buildRoleDSN(hostPort, "migrator_role", localDevCred("migrator"), "")
		verifySlice3MigrationRoundTrip(ctx, t, openPool(ctx, t, migratorDSN), reviewPool)
	})
}

func startPostgresContainer(ctx context.Context, t *testing.T) (hostPort string, adminDSN string) {
	t.Helper()

	adminCred := localDevCred("postgres")
	pgContainer, err := postgres.Run(
		ctx,
		"postgres:17-alpine",
		postgres.WithDatabase("factory"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword(adminCred),
		postgres.BasicWaitStrategies(),
	)
	t.Cleanup(func() {
		if termErr := testcontainers.TerminateContainer(pgContainer); termErr != nil {
			t.Logf("terminate postgres container: %v", termErr)
		}
	})
	if err != nil {
		t.Fatalf("start postgres:17-alpine container: %v", err)
	}

	endpoint, err := pgContainer.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatalf("resolve postgres endpoint: %v", err)
	}
	return endpoint, buildRoleDSN(endpoint, "postgres", adminCred, "")
}

func bootstrapAndMigrateTwice(ctx context.Context, t *testing.T, hostPort, adminDSN string) {
	t.Helper()

	adminPool := openPool(ctx, t, adminDSN)
	bootstrapSQL := migrations.BootstrapRolesSQL()
	for attempt := range 2 {
		if _, err := adminPool.Exec(ctx, bootstrapSQL); err != nil {
			t.Fatalf("execute BootstrapRolesSQL (attempt %d): %v", attempt+1, err)
		}
	}

	migratorDSN := buildRoleDSN(hostPort, "migrator_role", localDevCred("migrator"), "")
	for attempt := range 2 {
		if err := migrations.MigrateAll(ctx, migratorDSN); err != nil {
			t.Fatalf("MigrateAll (attempt %d): %v", attempt+1, err)
		}
	}
}

func localDevCred(prefix string) string {
	return prefix + "_local_dev"
}

func buildRoleDSN(hostPort, user, cred, searchPath string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, cred),
		Host:     hostPort,
		Path:     "/factory",
		RawQuery: q.Encode(),
	}
	return u.String()
}

func openPool(ctx context.Context, t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open pgxpool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping pgxpool: %v", err)
	}
	return pool
}

func verifyTablesAndSeed(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	expected := map[string][]string{
		"factory": {
			"goose_db_version",
			"tasks",
			"task_claims",
			"run_steps",
			"runs",
			"river_job",
			"river_leader",
			"river_migration",
			"river_queue",
			"river_notification",
		},
		"review": {
			"pr_reviews",
			"verdicts",
			"findings",
			"feedback_ratings",
			"river_job",
			"river_leader",
			"river_migration",
			"river_queue",
			"river_notification",
		},
		"ops": {
			"daemon_state",
			"audit_log",
			"slot_leases",
			"budget_ledger",
			"etag_cache",
			"webhook_deliveries",
			"processed_events",
		},
	}

	for schema, tables := range expected {
		for _, table := range tables {
			var exists bool
			err := pool.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2)`,
				schema, table,
			).Scan(&exists)
			if err != nil {
				t.Fatalf("check table %s.%s: %v", schema, table, err)
			}
			if !exists {
				t.Fatalf("expected table %s.%s to exist", schema, table)
			}
		}
	}

	var publicCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&publicCount); err != nil {
		t.Fatalf("count public tables: %v", err)
	}
	if publicCount != 0 {
		t.Fatalf("expected 0 tables in public schema, got %d", publicCount)
	}

	var id int
	var state string
	if err := pool.QueryRow(ctx, `SELECT id, state FROM ops.daemon_state`).Scan(&id, &state); err != nil {
		t.Fatalf("query seeded ops.daemon_state: %v", err)
	}
	if id != 1 || state != "running" {
		t.Fatalf("unexpected seeded daemon_state: id=%d state=%q", id, state)
	}
}

func verifyFactoryRoleDML(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	// factory.tasks CRUD + GIN blocked_by_issues
	mustExec(ctx, t, pool, `
		INSERT INTO factory.tasks (task_id, repo, issue_number, status, blocked_by_issues)
		VALUES ('task-dml-1', 'org/repo', 10, 'blocked', ARRAY['org/repo#1', 'org/other#2'])
	`)
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM factory.tasks WHERE status = 'blocked' AND blocked_by_issues @> ARRAY['org/repo#1']`,
	).Scan(&status); err != nil {
		t.Fatalf("select factory.tasks: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE factory.tasks SET status = 'queued' WHERE task_id = 'task-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM factory.tasks WHERE task_id = 'task-dml-1'`)

	// factory.task_claims CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO factory.task_claims (claim_id, repo, issue_number, claim_epoch, status, owning_paths, river_job_id)
		VALUES ('claim-dml-1', 'org/repo', 10, 1, 'active', ARRAY['internal/durable/**'], 42)
	`)
	mustExec(ctx, t, pool, `UPDATE factory.task_claims SET status = 'completed' WHERE claim_id = 'claim-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM factory.task_claims WHERE claim_id = 'claim-dml-1'`)

	// factory.run_steps CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO factory.run_steps (run_id, step_name, status, output_json)
		VALUES ('run-dml-1', 'prepareWorkspace', 'running', '{"worktree":"/tmp/w"}'::jsonb)
	`)
	mustExec(ctx, t, pool, `UPDATE factory.run_steps SET status = 'completed' WHERE run_id = 'run-dml-1' AND step_name = 'prepareWorkspace'`)
	mustExec(ctx, t, pool, `DELETE FROM factory.run_steps WHERE run_id = 'run-dml-1'`)

	// factory.runs CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO factory.runs (run_id, task_id, lane, adapter, model, status, cost_usd)
		VALUES ('run-dml-1', 'task-dml-1', 'writer', 'opencode', 'anthropic/claude-sonnet-4-6', 'running', 0.1250)
	`)
	mustExec(ctx, t, pool, `UPDATE factory.runs SET status = 'completed', ended_at = now() WHERE run_id = 'run-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM factory.runs WHERE run_id = 'run-dml-1'`)

	// factory.river_job CRUD (verifies table, sequence, and notify trigger grants)
	var jobID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO factory.river_job (kind, args, queue)
		VALUES ('writer_episode', '{"task_id":"task-dml-1"}'::jsonb, 'lane_writer')
		RETURNING id
	`).Scan(&jobID); err != nil {
		t.Fatalf("insert factory.river_job: %v", err)
	}
	var kind string
	if err := pool.QueryRow(ctx, `SELECT kind FROM factory.river_job WHERE id = $1`, jobID).Scan(&kind); err != nil {
		t.Fatalf("select factory.river_job: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE factory.river_job SET priority = 2 WHERE id = $1`, jobID)
	mustExec(ctx, t, pool, `DELETE FROM factory.river_job WHERE id = $1`, jobID)
}

func verifyReviewRoleDML(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	// review.pr_reviews CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, pr_number, head_sha, overall_severity, decision)
		VALUES ('rev-dml-1', 'org/repo#12@deadbeef', 'org/repo', 12, 'deadbeef', 'low', 'approve')
	`)
	var decision string
	if err := pool.QueryRow(ctx, `SELECT decision FROM review.pr_reviews WHERE review_id = 'rev-dml-1'`).Scan(&decision); err != nil {
		t.Fatalf("select review.pr_reviews: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE review.pr_reviews SET decision = 'send_back' WHERE review_id = 'rev-dml-1'`)

	// review.verdicts CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO review.verdicts (
			verdict_id, review_id, idempotency_key, repo, pr_number, mode,
			base_sha, head_sha, risk_tier, risk_score, overall_severity, decision,
			same_family, lenses_run, cost_usd, input_tokens, cached_tokens, cache_write_tokens, output_tokens,
			prompt_hash, payload_json
		) VALUES (
			'ver-dml-1', 'rev-dml-1', 'org/repo#12@deadbeef:r1', 'org/repo', 12, 'pr_only',
			'base123', 'deadbeef', 'high', 74, 'high', 'send_back',
			false, ARRAY['correctness', 'security'], 0.1400, 18200, 14100, 16000, 2100,
			'sha256:abc', '{"schema_version":"1"}'::jsonb
		)
	`)
	var riskTier string
	if err := pool.QueryRow(ctx, `SELECT risk_tier FROM review.verdicts WHERE verdict_id = 'ver-dml-1'`).Scan(&riskTier); err != nil {
		t.Fatalf("select review.verdicts: %v", err)
	}
	if riskTier != "high" {
		t.Fatalf("expected risk_tier='high', got %q", riskTier)
	}
	mustExec(ctx, t, pool, `UPDATE review.verdicts SET decision = 'approve' WHERE verdict_id = 'ver-dml-1'`)

	// review.findings CRUD + generated is_omission flag
	mustExec(ctx, t, pool, `
		INSERT INTO review.findings (
			finding_id, verdict_id, external_id, fingerprint, lens, severity,
			finding_type, breaks_ac, ac_id, file, line, title, message,
			evidence, suggested_fix, grounded, grounding_status
		) VALUES (
			'fnd-dml-1', 'ver-dml-1', 'F-01', 'sec-hmac:a.go', 'security', 'high',
			'omission', true, 'AC-1', 'a.go', 0, 'Missing HMAC check', 'Webhook signature not verified',
			'bytes.Equal', 'hmac.Equal', true, 'grounded'
		)
	`)
	var isOmission bool
	if err := pool.QueryRow(ctx, `SELECT is_omission FROM review.findings WHERE finding_id = 'fnd-dml-1'`).Scan(&isOmission); err != nil {
		t.Fatalf("select review.findings is_omission: %v", err)
	}
	if !isOmission {
		t.Fatal("expected generated is_omission=true for finding_type='omission'")
	}
	mustExec(ctx, t, pool, `UPDATE review.findings SET grounding_status = 'ungrounded', grounded = false WHERE finding_id = 'fnd-dml-1'`)

	// review.feedback_ratings CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO review.feedback_ratings (
			rating_id, review_id, verdict_id, finding_id, idempotency_key,
			fingerprint, rating, rater, comment_ref, comment_body
		) VALUES (
			'rat-dml-1', 'rev-dml-1', 'ver-dml-1', 'fnd-dml-1', 'org/repo#12:comment:1',
			'sec-hmac:a.go', 'useful', 'alice', 'https://github.com/org/repo/pull/12#issuecomment-1', 'review-rating: useful'
		)
	`)
	var rater string
	if err := pool.QueryRow(ctx, `SELECT rater FROM review.feedback_ratings WHERE rating_id = 'rat-dml-1'`).Scan(&rater); err != nil {
		t.Fatalf("select review.feedback_ratings: %v", err)
	}
	if rater != "alice" {
		t.Fatalf("expected rater='alice', got %q", rater)
	}
	mustExec(ctx, t, pool, `UPDATE review.feedback_ratings SET rating = 'false_positive' WHERE rating_id = 'rat-dml-1'`)

	mustExec(ctx, t, pool, `DELETE FROM review.feedback_ratings WHERE rating_id = 'rat-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM review.findings WHERE finding_id = 'fnd-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM review.verdicts WHERE verdict_id = 'ver-dml-1'`)
	mustExec(ctx, t, pool, `DELETE FROM review.pr_reviews WHERE review_id = 'rev-dml-1'`)

	// review.river_job CRUD
	var jobID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO review.river_job (kind, args, queue)
		VALUES ('pr_review_episode', '{"pr_number":12}'::jsonb, 'lane_pr_review')
		RETURNING id
	`).Scan(&jobID); err != nil {
		t.Fatalf("insert review.river_job: %v", err)
	}
	var kind string
	if err := pool.QueryRow(ctx, `SELECT kind FROM review.river_job WHERE id = $1`, jobID).Scan(&kind); err != nil {
		t.Fatalf("select review.river_job: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE review.river_job SET priority = 2 WHERE id = $1`, jobID)
	mustExec(ctx, t, pool, `DELETE FROM review.river_job WHERE id = $1`, jobID)
}

func verifyOpsRoleDML(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	// ops.daemon_state SELECT + UPDATE
	mustExec(ctx, t, pool, `UPDATE ops.daemon_state SET state = 'paused', boot_id = 'boot-1' WHERE id = 1`)
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM ops.daemon_state WHERE id = 1`).Scan(&state); err != nil {
		t.Fatalf("select ops.daemon_state: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE ops.daemon_state SET state = 'running', boot_id = '' WHERE id = 1`)

	// ops.audit_log CRUD (exercises identity sequence grant)
	var auditID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO ops.audit_log (actor, action, target, trace_id)
		VALUES ('operator', 'pause', 'daemon', 'trace-1')
		RETURNING id
	`).Scan(&auditID); err != nil {
		t.Fatalf("insert ops.audit_log: %v", err)
	}
	mustExec(ctx, t, pool, `UPDATE ops.audit_log SET target = 'daemon:1' WHERE id = $1`, auditID)
	mustExec(ctx, t, pool, `DELETE FROM ops.audit_log WHERE id = $1`, auditID)

	// ops.slot_leases CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO ops.slot_leases (slot_key, run_id, daemon_boot_id, expires_at)
		VALUES ('container:0', 'run-ops-1', 'boot-1', now() + interval '1 minute')
	`)
	mustExec(ctx, t, pool, `UPDATE ops.slot_leases SET expires_at = now() + interval '2 minutes' WHERE slot_key = 'container:0'`)
	mustExec(ctx, t, pool, `DELETE FROM ops.slot_leases WHERE slot_key = 'container:0'`)

	// ops.budget_ledger CRUD
	mustExec(ctx, t, pool, `
		INSERT INTO ops.budget_ledger (reservation_id, pool, repo, task_key, run_id, claim_epoch, status, reserved_usd, expires_at)
		VALUES ('res-ops-1', 'factory', 'org/repo', 'org/repo#1', 'run-ops-1', 1, 'reserved', 2.0000, now() + interval '30 minutes')
	`)
	mustExec(ctx, t, pool, `UPDATE ops.budget_ledger SET status = 'settled', actual_usd = 0.4500 WHERE reservation_id = 'res-ops-1'`)
	mustExec(ctx, t, pool, `DELETE FROM ops.budget_ledger WHERE reservation_id = 'res-ops-1'`)

	// ops.etag_cache CRUD
	mustExec(ctx, t, pool, `INSERT INTO ops.etag_cache (stream_key, etag, high_water_at) VALUES ('org/repo:issues', '"e1"', now())`)
	mustExec(ctx, t, pool, `UPDATE ops.etag_cache SET etag = '"e2"', poll_interval_s = 10 WHERE stream_key = 'org/repo:issues'`)
	mustExec(ctx, t, pool, `DELETE FROM ops.etag_cache WHERE stream_key = 'org/repo:issues'`)

	// ops.webhook_deliveries CRUD
	mustExec(ctx, t, pool, `INSERT INTO ops.webhook_deliveries (delivery_id, event_type, expires_at) VALUES ('deliv-1', 'issues', now() + interval '1 hour')`)
	mustExec(ctx, t, pool, `UPDATE ops.webhook_deliveries SET event_type = 'pull_request' WHERE delivery_id = 'deliv-1'`)
	mustExec(ctx, t, pool, `DELETE FROM ops.webhook_deliveries WHERE delivery_id = 'deliv-1'`)

	// ops.processed_events CRUD
	mustExec(ctx, t, pool, `INSERT INTO ops.processed_events (event_key, source_type, github_event_id, expires_at) VALUES ('evt-1', 'poller', 'gh-1', now() + interval '1 hour')`)
	mustExec(ctx, t, pool, `UPDATE ops.processed_events SET source_type = 'webhook' WHERE event_key = 'evt-1'`)
	mustExec(ctx, t, pool, `DELETE FROM ops.processed_events WHERE event_key = 'evt-1'`)
}

func verifyDeniedAccess(ctx context.Context, t *testing.T, pool *pgxpool.Pool, statements []string) {
	t.Helper()
	for _, stmt := range statements {
		_, err := pool.Exec(ctx, stmt)
		assertPgErrCode(t, err, sqlStateInsufficientPrivilege, stmt)
	}
}

func verifyFactoryConstraints(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	// factory.tasks UNIQUE (repo, issue_number)
	mustExec(ctx, t, pool, `INSERT INTO factory.tasks (task_id, repo, issue_number, status) VALUES ('t-uniq-1', 'org/repo', 42, 'queued')`)
	_, err := pool.Exec(ctx, `INSERT INTO factory.tasks (task_id, repo, issue_number, status) VALUES ('t-uniq-2', 'org/repo', 42, 'queued')`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate factory.tasks (repo, issue_number)")

	// factory.task_claims partial active unique index + status CHECK
	mustExec(ctx, t, pool, `
		INSERT INTO factory.task_claims (claim_id, repo, issue_number, claim_epoch, status, river_job_id)
		VALUES ('c-active-1', 'org/repo', 42, 1, 'active', 100)
	`)
	_, err = pool.Exec(ctx, `
		INSERT INTO factory.task_claims (claim_id, repo, issue_number, claim_epoch, status, river_job_id)
		VALUES ('c-active-2', 'org/repo', 42, 2, 'active', 101)
	`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate active claim per issue")

	mustExec(ctx, t, pool, `UPDATE factory.task_claims SET status = 'completed' WHERE claim_id = 'c-active-1'`)
	mustExec(ctx, t, pool, `
		INSERT INTO factory.task_claims (claim_id, repo, issue_number, claim_epoch, status, river_job_id)
		VALUES ('c-active-2', 'org/repo', 42, 2, 'active', 101)
	`)

	_, err = pool.Exec(ctx, `
		INSERT INTO factory.task_claims (claim_id, repo, issue_number, claim_epoch, status, river_job_id)
		VALUES ('c-bad-status', 'org/repo', 43, 1, 'invalid', 102)
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "invalid factory.task_claims status")

	// factory.run_steps status CHECK
	_, err = pool.Exec(ctx, `
		INSERT INTO factory.run_steps (run_id, step_name, status) VALUES ('run-c', 'step', 'unknown')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "invalid factory.run_steps status")
}

func verifyReviewConstraints(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	mustExec(ctx, t, pool, `
		INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, pr_number, head_sha, overall_severity, decision)
		VALUES ('rev-c-1', 'org/repo#99@abc', 'org/repo', 99, 'abc', 'low', 'approve')
	`)
	_, err := pool.Exec(ctx, `
		INSERT INTO review.pr_reviews (review_id, idempotency_key, repo, pr_number, head_sha, overall_severity, decision)
		VALUES ('rev-c-2', 'org/repo#99@abc', 'org/repo', 99, 'abc', 'low', 'approve')
	`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate review.pr_reviews idempotency_key")

	// review.verdicts FK, UNIQUE(idempotency_key), and CHECK constraints
	_, err = pool.Exec(ctx, `
		INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision)
		VALUES ('ver-orphan', 'missing-review', 'k-orphan', 'org/repo', 'pr_only', 'abc', 'low', 10, 'none', 'approve')
	`)
	assertPgErrCode(t, err, sqlStateForeignKeyViolation, "review.verdicts missing review_id FK")

	mustExec(ctx, t, pool, `
		INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision)
		VALUES ('ver-c-1', 'rev-c-1', 'org/repo#99@abc:r1', 'org/repo', 'task_contract', 'abc', 'medium', 45, 'medium', 'send_back')
	`)
	_, err = pool.Exec(ctx, `
		INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision)
		VALUES ('ver-c-2', 'rev-c-1', 'org/repo#99@abc:r1', 'org/repo', 'task_contract', 'abc', 'medium', 45, 'medium', 'send_back')
	`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate review.verdicts idempotency_key")

	_, err = pool.Exec(ctx, `
		INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision)
		VALUES ('ver-bad-score', 'rev-c-1', 'k-bad-score', 'org/repo', 'pr_only', 'abc', 'low', 101, 'none', 'approve')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "review.verdicts risk_score > 100")

	_, err = pool.Exec(ctx, `
		INSERT INTO review.verdicts (verdict_id, review_id, idempotency_key, repo, mode, head_sha, risk_tier, risk_score, overall_severity, decision)
		VALUES ('ver-bad-decision', 'rev-c-1', 'k-bad-decision', 'org/repo', 'pr_only', 'abc', 'low', 10, 'none', 'maybe')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "review.verdicts invalid decision")

	// review.findings FK + CHECK constraints
	_, err = pool.Exec(ctx, `
		INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, file, message)
		VALUES ('fnd-orphan', 'missing-verdict', 'fp', 'security', 'high', 'a.go', 'msg')
	`)
	assertPgErrCode(t, err, sqlStateForeignKeyViolation, "review.findings missing verdict_id FK")

	_, err = pool.Exec(ctx, `
		INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, file, line, message)
		VALUES ('fnd-bad-line', 'ver-c-1', 'fp', 'security', 'high', 'a.go', -1, 'msg')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "review.findings negative line")

	_, err = pool.Exec(ctx, `
		INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, finding_type, file, message)
		VALUES ('fnd-bad-type', 'ver-c-1', 'fp', 'security', 'high', 'suggestion', 'a.go', 'msg')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "review.findings invalid finding_type")

	mustExec(ctx, t, pool, `
		INSERT INTO review.findings (finding_id, verdict_id, fingerprint, lens, severity, finding_type, file, message)
		VALUES ('fnd-c-1', 'ver-c-1', 'fp-1', 'correctness', 'low', 'defect', 'a.go', 'msg')
	`)
	var isOmission bool
	if err := pool.QueryRow(ctx, `SELECT is_omission FROM review.findings WHERE finding_id = 'fnd-c-1'`).Scan(&isOmission); err != nil {
		t.Fatalf("select defect is_omission: %v", err)
	}
	if isOmission {
		t.Fatal("expected generated is_omission=false for finding_type='defect'")
	}

	// review.feedback_ratings FK + UNIQUE(idempotency_key) + blank checks
	mustExec(ctx, t, pool, `
		INSERT INTO review.feedback_ratings (rating_id, review_id, verdict_id, finding_id, idempotency_key, rating, rater)
		VALUES ('rat-c-1', 'rev-c-1', 'ver-c-1', 'fnd-c-1', 'org/repo#99:c1', 'helpful', 'bob')
	`)
	_, err = pool.Exec(ctx, `
		INSERT INTO review.feedback_ratings (rating_id, review_id, idempotency_key, rating, rater)
		VALUES ('rat-c-2', 'rev-c-1', 'org/repo#99:c1', 'helpful', 'bob')
	`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate review.feedback_ratings idempotency_key")

	_, err = pool.Exec(ctx, `
		INSERT INTO review.feedback_ratings (rating_id, review_id, idempotency_key, rating, rater)
		VALUES ('rat-blank', 'rev-c-1', 'org/repo#99:c2', '   ', 'bob')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "blank review.feedback_ratings rating")
}

func verifySlice3MigrationRoundTrip(ctx context.Context, t *testing.T, migratorPool, reviewPool *pgxpool.Pool) {
	t.Helper()

	raw, err := os.ReadFile("sql/0002_slice3_review.sql")
	if err != nil {
		t.Fatalf("read 0002_slice3_review.sql: %v", err)
	}
	parts := strings.Split(string(raw), "-- +goose Down")
	if len(parts) != 2 {
		t.Fatal("expected single '-- +goose Down' marker in 0002_slice3_review.sql")
	}
	upSQL := strings.TrimPrefix(strings.TrimSpace(parts[0]), "-- +goose Up")
	downSQL := parts[1]

	mustExec(ctx, t, migratorPool, downSQL)
	for _, table := range []string{"verdicts", "findings", "feedback_ratings"} {
		var exists bool
		if err := migratorPool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'review' AND table_name = $1)`,
			table,
		).Scan(&exists); err != nil {
			t.Fatalf("check dropped review.%s: %v", table, err)
		}
		if exists {
			t.Fatalf("expected review.%s to be dropped by -- +goose Down", table)
		}
	}

	mustExec(ctx, t, migratorPool, upSQL)
	var count int
	if err := reviewPool.QueryRow(ctx, `SELECT count(*) FROM review.verdicts`).Scan(&count); err != nil {
		t.Fatalf("review_role select review.verdicts after re-apply: %v", err)
	}
	if err := reviewPool.QueryRow(ctx, `SELECT count(*) FROM review.findings`).Scan(&count); err != nil {
		t.Fatalf("review_role select review.findings after re-apply: %v", err)
	}
	if err := reviewPool.QueryRow(ctx, `SELECT count(*) FROM review.feedback_ratings`).Scan(&count); err != nil {
		t.Fatalf("review_role select review.feedback_ratings after re-apply: %v", err)
	}
}

func verifyOpsConstraints(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	// ops.budget_ledger UNIQUE(run_id) + pool CHECK + status CHECK
	mustExec(ctx, t, pool, `
		INSERT INTO ops.budget_ledger (reservation_id, pool, repo, task_key, run_id, status, reserved_usd, expires_at)
		VALUES ('res-c-1', 'factory', 'org/repo', 'org/repo#7', 'run-uniq-1', 'reserved', 2.0000, now() + interval '10 minutes')
	`)
	_, err := pool.Exec(ctx, `
		INSERT INTO ops.budget_ledger (reservation_id, pool, repo, task_key, run_id, status, reserved_usd, expires_at)
		VALUES ('res-c-2', 'factory', 'org/repo', 'org/repo#7', 'run-uniq-1', 'reserved', 2.0000, now() + interval '10 minutes')
	`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "duplicate ops.budget_ledger run_id")

	_, err = pool.Exec(ctx, `
		INSERT INTO ops.budget_ledger (reservation_id, pool, repo, task_key, run_id, status, reserved_usd, expires_at)
		VALUES ('res-c-3', 'bad_pool', 'org/repo', 'org/repo#7', 'run-uniq-2', 'reserved', 2.0000, now() + interval '10 minutes')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "invalid ops.budget_ledger pool")

	_, err = pool.Exec(ctx, `
		INSERT INTO ops.budget_ledger (reservation_id, pool, repo, task_key, run_id, status, reserved_usd, expires_at)
		VALUES ('res-c-4', 'review_external', 'org/repo', 'org/repo#7', 'run-uniq-3', 'bad_status', 2.0000, now() + interval '10 minutes')
	`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "invalid ops.budget_ledger status")

	// ops.daemon_state singleton id=1 + state CHECK
	_, err = pool.Exec(ctx, `INSERT INTO ops.daemon_state (id, state) VALUES (2, 'running')`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "ops.daemon_state singleton id=2")

	_, err = pool.Exec(ctx, `INSERT INTO ops.daemon_state (id, state) VALUES (1, 'running')`)
	assertPgErrCode(t, err, sqlStateUniqueViolation, "ops.daemon_state duplicate id=1")

	_, err = pool.Exec(ctx, `UPDATE ops.daemon_state SET state = 'broken' WHERE id = 1`)
	assertPgErrCode(t, err, sqlStateCheckViolation, "ops.daemon_state invalid state")
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", strings.TrimSpace(sql), err)
	}
}

func assertPgErrCode(t *testing.T, err error, expectedCode, contextDesc string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL error %s for %s, got nil", expectedCode, contextDesc)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (%s) for %s, got %T: %v", expectedCode, contextDesc, err, err)
	}
	if pgErr.Code != expectedCode {
		t.Fatalf("expected SQLSTATE %s for %s, got %s (%s)", expectedCode, contextDesc, pgErr.Code, pgErr.Message)
	}
}
