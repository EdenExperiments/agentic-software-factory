# Durable Runtime, Ingress, Ops Control Plane & Forge Ports

This document covers River (`pgx/v5`) + `factory.run_steps` short-episode durability (`internal/durable`), mechanical 3-schema PostgreSQL isolation and DDL, the 3-stream static-URL conditional ingress (`internal/ingress`), split forge ports (`internal/forge`), the Ops control plane (`internal/ops`), North-Star Economics telemetry, WSL2 disk hygiene, and the testing/chaos strategy.

## 1. River (`pgx/v5`) Short Episodes, 3-Schema DDL & Postgres Roles (`internal/durable`)

### Mechanical 3-Schema Isolation (`embed.FS` + `goose`) & `migrator_role`
PostgreSQL enforces schema isolation mechanically using three DML-only runtime roles (`factory_role`, `review_role`, `ops_role`), each granted `SELECT`/`INSERT`/`UPDATE`/`DELETE` access **only** to its own schema, plus a dedicated **`migrator_role`** (`FACTORYD_MIGRATOR_DSN`) used exclusively by `factoryd migrate` to run `embed.FS` + `goose` DDL migrations **and** River schema migrations (`factory.river_*` and `review.river_*`):

| Schema | Role | Contents |
| --- | --- | --- |
| `factory.*` | `factory_role` (DML) | `tasks`, `task_claims`, `runs`, `run_steps`, `river_*` (Factory episode queues + periodic jobs), `intake_records`, `stacked_links` |
| `review.*` | `review_role` (DML) | `pr_reviews`, `verdicts`, `findings`, `feedback_ratings`, `river_*` (Path A external PR review queues) |
| `ops.*` | `ops_role` (DML) | `daemon_state`, `audit_log`, `budget_ledger`, `slot_leases`, `etag_cache`, `webhook_deliveries`, `processed_events` |

### Key Core DDL Specifications

```sql
-- Durable multi-day Task lifecycle state (owned by factory.*)
CREATE TABLE factory.tasks (
    task_id            TEXT PRIMARY KEY,
    repo               TEXT NOT NULL,
    issue_number       BIGINT NOT NULL,
    status             TEXT NOT NULL,
    pending_lane       TEXT NOT NULL DEFAULT 'writer',
    origin_lane        TEXT NOT NULL DEFAULT 'writer',
    claim_epoch        INT NOT NULL DEFAULT 0,
    blocked_by_issues  TEXT[] NOT NULL DEFAULT '{}', -- Canonical 'owner/repo#number' strings (supports cross-repo blockers)
    pr_number          BIGINT,
    pr_node_id         TEXT,                         -- GraphQL global node ID for markPullRequestReadyForReview
    branch_name        TEXT,
    base_branch        TEXT,
    last_pushed_sha    TEXT,
    pending_push_sha   TEXT,                         -- Pre-push deterministic commit SHA for SIGKILL idempotency
    initial_ready_sha  TEXT,                         -- First ready_for_review SHA for Human Rework Ratio baseline
    initial_diff_lines INT,
    active_run_id      TEXT,
    issue_snapshot_hash TEXT,
    config_snapshot_json JSONB,                      -- Immutable effective /factory.yml snapshot captured on claim
    synthesized_spec_json JSONB,                     -- Lightweight-mode triage output locked on /factory approve
    triage_approved_snapshot_hash TEXT,
    pending_revise     BOOLEAN NOT NULL DEFAULT false,
    needs_retarget_rebase BOOLEAN NOT NULL DEFAULT false,
    last_event_at      TIMESTAMPTZ,                  -- High-water event timestamp to drop out-of-order poller events
    tier0_retries      INT NOT NULL DEFAULT 0,
    review_rounds      INT NOT NULL DEFAULT 0,
    ci_fix_retries     INT NOT NULL DEFAULT 0,
    rebase_retries     INT NOT NULL DEFAULT 0,
    revise_rounds      INT NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (repo, issue_number)
);
CREATE INDEX idx_factory_tasks_blocked ON factory.tasks USING GIN (blocked_by_issues) WHERE status = 'blocked';

-- Active sticky claims with conflict-aware owning_paths & partial unique index
CREATE TABLE factory.task_claims (
    claim_id      TEXT PRIMARY KEY,
    repo          TEXT NOT NULL,
    issue_number  BIGINT NOT NULL,
    claim_epoch   INT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('active', 'completed', 'cancelled', 'failed')),
    owning_paths  TEXT[] NOT NULL DEFAULT '{}',
    river_job_id  BIGINT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX idx_active_claim_per_issue
    ON factory.task_claims (repo, issue_number) WHERE status = 'active';

-- Deterministic step memoization checkpoints within active episodes (owned by factory.*)
-- Large transcripts, diffs, and tool outputs live in CAS ArtifactStore; output_json stores compact SHA-256 digest pointers + metadata.
CREATE TABLE factory.run_steps (
    run_id        TEXT NOT NULL,
    step_name     TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
    output_json   JSONB,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, step_name)
);

-- Review records with deterministic idempotency key (owned by review.*)
CREATE TABLE review.pr_reviews (
    review_id        TEXT PRIMARY KEY,
    idempotency_key  TEXT NOT NULL UNIQUE,    -- {repo}#{pr}@{head_sha}, {repo}#{issue}@{head_sha}:r{round}, or {repo}#{pr}@{head_sha}:r{round}
    repo             TEXT NOT NULL,
    issue_number     BIGINT,
    pr_number        BIGINT,
    head_sha         TEXT NOT NULL,
    overall_severity TEXT NOT NULL,
    decision         TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- TTL-leased Postgres semaphore for global/per-repo container caps
CREATE TABLE ops.slot_leases (
    slot_key        TEXT PRIMARY KEY,          -- e.g. 'container:0', 'repo:org/app:0'
    run_id          TEXT NOT NULL,
    daemon_boot_id  TEXT NOT NULL,
    acquired_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL       -- Renewed every 15s; swept on boot_id mismatch
);

-- Unified BudgetPort ledger with risk-tiered reservation sizing, claim_epoch CAS & orphan TTL
CREATE TABLE ops.budget_ledger (
    reservation_id  TEXT PRIMARY KEY,
    pool            TEXT NOT NULL CHECK (pool IN ('factory', 'review_external')),
    repo            TEXT NOT NULL,
    task_key        TEXT NOT NULL,             -- Canonical '{repo}#{issue}' or '{repo}#pr-{pr}' for per-task cap
    run_id          TEXT NOT NULL UNIQUE,
    claim_epoch     INT NOT NULL DEFAULT 0,    -- Enforces optimistic CAS on Settle/Release
    status          TEXT NOT NULL CHECK (status IN ('reserved', 'settled', 'released', 'expired')),
    reserved_usd    NUMERIC(10,4) NOT NULL,    -- min(risk_tiered_task_cap, lane_estimate)
    actual_usd      NUMERIC(10,4),
    expires_at      TIMESTAMPTZ NOT NULL,      -- Renewed on 15s heartbeat / llmproxy calls
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_budget_ledger_daily ON ops.budget_ledger (created_at, status);
CREATE INDEX idx_budget_ledger_task ON ops.budget_ledger (task_key, status);

-- Single-owner static-URL conditional ETag & high-water cursor store
CREATE TABLE ops.etag_cache (
    stream_key      TEXT PRIMARY KEY,          -- e.g. 'org/repo:issues', 'org/repo:pulls_open', 'org/repo:issue_comments'
    etag            TEXT,
    high_water_at   TIMESTAMPTZ,
    poll_interval_s INT NOT NULL DEFAULT 30,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Webhook delivery deduplication with TTL pruning
CREATE TABLE ops.webhook_deliveries (
    delivery_id TEXT PRIMARY KEY,
    event_type  TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL           -- Pruned by GC sweep
);
CREATE INDEX idx_webhook_deliveries_expires ON ops.webhook_deliveries (expires_at);

-- Additional slice-staged tables (migrations tagged by Slice):
--   Slice 2 (Task 2.1a): factory.runs (run_id PK, task_id, lane, adapter, model, status, cost_usd, started_at, ended_at),
--                        ops.daemon_state (singleton id=1, state, updated_at, boot_id; startup resets 'draining'->'running' on new boot_id, preserves 'paused'),
--                        ops.audit_log (id PK, actor, action, target, trace_id, created_at),
--                        ops.processed_events (event_key PK, source_type, github_event_id, event_at, expires_at).
--   Slice 3 (Task 3.3a): review.verdicts (verdict_id PK, review_id FK, payload_json, created_at),
--                        review.findings (finding_id PK, verdict_id FK, fingerprint, severity, file, line, grounded),
--                        review.feedback_ratings (rating_id PK, review_id FK, fingerprint, rating, rater, created_at).
--   Slice 4 (Task 4.2b): factory.intake_records (intake_id PK, repo, fingerprint, alert_numbers, issue_number, status, updated_at).
--   Slice 5 (Task 5.3b): factory.stacked_links (child_task_id PK, parent_task_id, parent_branch, retargeted_at).
--   Slice 7+ (Opt-In):   ops.approval_requests (approval_id PK, task_id, claim_epoch, action, surface, state CHECK ('queued','resolved','reconciled','expired_unanswered','superseded'), actor, resolved_at, expires_at),
--                        factory.sandbox_leases (lease_id PK, run_id, provider, remote_handle, state, checkpoint_deadline, shutdown_deadline, excluded_from_reuse, updated_at).
```

### Short Execution-Bounded River (`pgx/v5`) Episodes, `claim_epoch` CAS, CAS Blob Offloading & Re-Entrant `awaitCompletion`
1. **Short Episodes & Atomic `InsertTx` (No Multi-Day Paused Workflows):** `factory.tasks` owns the durable multi-day lifecycle state (including immutable `config_snapshot_json` captured on claim). River episodes run **only during active execution episodes** (minutes) and terminate cleanly when transitioning to `blocked`, `needs_human_input`, `ready_for_review`, `needs_attention`, `failed`, `cancelled`, or `completed`. `factory` commits `factory.tasks`, `factory.task_claims`, and `river.InsertTx` in a **single atomic `factory_role` transaction** (enforcing transactional `budgets.max_open_ready_for_review_prs` back-pressure across `in_progress + ready_for_review` tasks per repo and eliminating cross-schema split-brain windows), and `reviewservice` commits `review.pr_reviews` + `review.river_*` in `review_role` for Path A reviews. `POST /api/ops/drain` invokes River's graceful shutdown/drain until all active in-flight episodes complete.
2. **Episode Resume & `claim_epoch` Optimistic CAS:** When a collaborator replies, comments, or triggers `revise`/`ci_fix`/`rebase`, `internal/factory` sets `pending_lane` in `factory.tasks`, routes through `queued` for admission/budget checks, increments `claim_epoch` (`e{epoch+1}`) in `factory.task_claims`, and atomically enqueues a fresh River job. Every `factory.tasks` state update and `ops.budget_ledger` settlement enforces `WHERE task_id = $1 AND claim_epoch = $2` optimistic CAS so stale workers cannot mutate state after `/factory stop` or epoch transitions. River periodic jobs drive recovery sweeps and WSL2 GC.
3. **Queue Topology, `owning_paths` Locking, `ops.slot_leases` & `ops.budget_ledger`:** Workflows enqueue onto unified 8-lane River queues (`lane_writer`, `lane_reviewer`, `lane_pr_review`, `lane_critic`, `lane_intake`, `lane_revise`, `lane_ci_fix`, `lane_rebase`). Step-7 conflict checking acquires `pg_advisory_xact_lock(hashtext(repo))` and checks normalized path-prefix containment and glob-root intersection against active `factory.task_claims.owning_paths` alongside `max_open_ready_for_review_prs`. Global/per-repo container caps (`max_active_containers`, `per_repo_max_active`) are enforced by acquiring both `container:N` and `repo:owner/app:M` in a **single** `ops_role` transaction serialized by `pg_advisory_xact_lock(hashtext('ops:slot_leases'))` checking `COUNT(*) < cap` across all unexpired rows (handling config reductions cleanly); saturation waits on a host-side priority queue (`ci_fix`/`revise` > `rebase` > `writer` > `intake`). `BudgetPort.Reserve()` serializes via `pg_advisory_xact_lock(hashtext('ops:budget:global'))` over UTC day boundaries (`date_trunc('day', now() AT TIME ZONE 'UTC')`), renews `expires_at` on the 15s heartbeat / `llmproxy` calls, and `Settle()` enforces `claim_epoch` CAS while accepting `status IN ('reserved', 'expired')`.
4. **Re-Entrant `awaitCompletion` & CAS Blob Offloading in `factory.run_steps`:** Agent execution decomposes into `prepareWorkspace → launchAgent → awaitCompletion → collectBundleAndArchive` checkpointed in `factory.run_steps`. Large payloads (agent transcripts, raw diffs, tool outputs, evidence bundles) are written content-addressed by **SHA-256** into `ArtifactStore` (`<data_dir>/blobs/sha256/...`), and `factory.run_steps.output_json` stores compact `{blob_sha256, bytes, summary}` digest references rather than bloating PostgreSQL WAL/JSONB. For `SupportsReattach: true` (`OpenCodeAdapter`), `launchAgent` checkpoints the container/session handle so `SIGKILL` recovery reattaches `awaitCompletion` to the running container without launching a duplicate; for `SupportsReattach: false` (`AcpAdapter` / headless CLI adapters), `launchAgent + awaitCompletion` execute as one atomic step.
5. **Step-Level GitHub Kill-9 Idempotency Contracts:** `CreatePR` queries existing open PRs by `head=owner:branch` before creating (and on `422`, re-queries `head=owner:branch` to distinguish already-exists from real errors); `MarkPRReadyForReview` uses GraphQL `markPullRequestReadyForReview` with `pr_node_id`; PR comments upsert in place by `<!-- factory-*:v1 -->` markers; Check Runs upsert by deterministic `(head_sha, name)`; and `preparePushCommit` (deterministic timestamp + `pending_push_sha`) is separated from `git push`, so on non-fast-forward/`stale info` after a `SIGKILL`, `git ls-remote origin refs/heads/<branch>` treats `remote_sha == pending_push_sha` as idempotent push success (`last_pushed_sha = pending_push_sha`). Right before `git push` and `CreatePR`, the host asserts `factory.tasks.status NOT IN ('cancelling','cancelled') AND claim_epoch = expected`; in `cancelling --> cancelled`, any unmerged branch or PR created in the current epoch is deleted/closed cleanly.

## 2. Single Ingress Owner — Conditional Poller (`internal/ingress`)

`internal/ingress` runs as a plain Go goroutine ticker (never a River job) and uses **static URLs** so GitHub's `If-None-Match` → `304 Not Modified` caching works at 0 quota cost. *(Note: `GET /repos/{owner}/{repo}/issues/events` is never used as a primary poller because GitHub REST rejects `since=`, `sort=`, and `direction=` on that endpoint and omits comments/reviews/pushes/checks.)*

### The 3+1 Conditional Polling Streams
1. **Stream 1 — Issues, PRs & Open-PR Sync:**
   - `GET /repos/{owner}/{repo}/issues?state=all&sort=updated&direction=desc&per_page=50`
   - `GET /repos/{owner}/{repo}/pulls?state=open&sort=updated&direction=desc&per_page=50` (captures PR `head.sha`, `base.ref`, `draft`, and branch pushes that `/issues` omits or doesn't bump `updated_at` for, at `0` idle quota on `304`).
   Paginates via `Link` header until `updated_at < ops.etag_cache.high_water_at - 2s` and deduplicates in memory/DB so same-second tie updates across page boundaries are never dropped. Holds Page 1's new `ETag` and `max(updated_at)` in memory and persists `(etag, high_water_at)` to `ops.etag_cache` **only after** all pages complete successfully. Whenever `/issues` observes a newly `closed` PR (`pull_request != nil`) for a tracked PR, stacked parent, or when `blocked` tasks exist, triggers an on-demand `GET /pulls/{n}` to distinguish `pr.merged` from `pr_closed_unmerged`.
2. **Stream 2 — Issue & PR Comments:**
   `GET /repos/{owner}/{repo}/issues/comments?sort=updated&direction=desc&per_page=50` and `GET /repos/{owner}/{repo}/pulls/comments?sort=updated&direction=desc&per_page=50`
   Catches `/factory` slash commands, `needs_human_input` replies, `revise` inline feedback (debounced `2m` alongside `pull_request_review` `CHANGES_REQUESTED`, filtered by `review.allowed_bots` for bot-loop prevention), and `review-rating:` tags. When `Stream 1` (`pulls?state=open`) sees an `updated_at` bump on an untracked open PR, triggers on-demand `GET /pulls/{n}/reviews` so `/factory review` in a top-level review body is never missed.
3. **Stream 3 — Targeted Active-PR Stream:**
   For PRs in `ready_for_review`, `needs_attention` (`pr_number != NULL`), `ci_fix`, `rebasing`, or open Path A review, polls `GET /repos/{owner}/{repo}/commits/{sha}/check-runs`, `GET /repos/{owner}/{repo}/commits/{sha}/status`, `GET /repos/{owner}/{repo}/pulls/{n}/reviews`, and PR `head.sha`/`mergeable_state` (treating `mergeable_state == "unknown"` as pending) with backoff once checks reach `completed`.
- **True Per-Repo Adaptive Intervals & Rate Limits:** Each enrolled repository schedules its own poll timer honoring its configured `active_poll_interval` (`10s` default) when tasks/PRs are active and `idle_poll_interval` (`45s` default) when idle (never collapsing all repos to one global minimum), honoring `X-Poll-Interval` and `Retry-After` with jitter so hourly credential-scoped ETag refreshes do not burst secondary rate limits.
- **Immediate Blocked-Task Wake-Up:** Whenever ingress observes any `issue.closed` or `pr.merged` event, it immediately triggers a reverse lookup of `blocked` tasks in `factory.tasks` (in addition to Task `3.5a` reconciliation sweeps).
- **On-Demand Timeline & Batched GraphQL:** Fetches `/issues/{n}/timeline` **only** when `factory:ready` or `factory:review` changes; checks `permission >= write` (rejecting Triage role) and batches `blocked_by`/sub-issue queries. In the gated Public-Repo Hardening milestone (Task `6.3a`), adds paginated GraphQL `userContentEdits` + `renamed` events (`>= labeled.created_at` fails closed) and paginated GraphQL `PullRequestCommit.commit.pushedDate` + `head_ref_force_pushed.created_at` (failing closed if `null` or `>= labeled.created_at` on `factory:review`).
- **Optional Webhooks & Dev Tunneling:** HMAC-SHA256 webhook handler (`ops.webhook_deliveries` + shared `ops.processed_events` dedup and `factory.tasks.last_event_at` / `head.sha` stale-event rejection) emits identical `DomainEvent`s and captures exact `pull_request.head.sha` on `pull_request.labeled` webhooks; local devs can use `gh webhook forward` for instant events without opening public ports.
- **Optional Multi-Surface Ingress & Server-Owned Durable Approval IDs (Slice `7.3`, Opt-In):** Slack, Linear, Jira, and Microsoft Teams adapters plug into `internal/ingress/surfaces/` behind `pkg/core.ApprovalPort`, backed by server-owned Postgres approval tokens (`ops.approval_requests`, explicit lifecycle `queued | resolved | reconciled | expired_unanswered | superseded`). Atomic `WHERE approval_id = $1 AND state = 'queued'` transitions guarantee single-winner race-free approvals across GitHub and chat/tracker surfaces, cryptographically verifying surface signatures and actor-to-repo `>= write` mappings before triggering `claim_epoch` CAS resume and writing `ops.audit_log`.
- **Optional Zero-Capability WASM Webhook Filter Hooks (Slice `7.7`, Opt-In):** Custom external webhook routing/normalization runs per-request inside zero-capability WASM instances (`internal/ingress/wasmhooks/`) enforcing a strict `250ms` CPU ceiling, zero filesystem/network/env host imports, and verified **signed-body deduplication** prior to invocation.

### Split Forge Ports (`internal/forge`) & API Resilience
- Ports: `GitForgePort`, `WorkTrackerPort`, `AlertSourcePort`, `CodeQualityPort`.
- **Per-Repo GitHub App Installation Lookup:** Resolves and caches the GitHub App `installation_id` **per enrolled repository** via `GET /repos/{owner}/{repo}/installation` (or explicit `enrolled_repos[].installation_id` override in `factoryd.yaml`), caching installation tokens per installation until `expires_at - 5m` so a single `factoryd` instance serves repositories across multiple GitHub organizations and personal accounts.
- **Host Git Auth Hygiene (`GIT_ASKPASS`):** Host `git fetch`/`git push` passes GitHub App installation tokens exclusively via ephemeral `GIT_ASKPASS` (never process `argv` or `.git/config`).
- **Write Throttler:** Central per-installation token bucket prevents GitHub secondary rate limits.
- **JWT Clock Drift:** Backdates GitHub App JWT `iat` by `60s` for WSL2 sleep drift.
- **PAT Mode & Single-Token Self-Review Fallback:** Falls back from `POST /check-runs` to Commit Status API (`POST /statuses/{sha}`) + PR comment; when GitHub rejects self-review (`POST /pulls/{n}/reviews` on a PR authored by the same PAT identity), falls back cleanly to an idempotent `<!-- factory-review:v1 -->` PR comment + label/Commit Status. Restricted to `dry_run` or dedicated dev/machine-user PAT.
- **PR Review `422` & Hidden Markers:** Inline comments use `line` + `side: "RIGHT"` pre-validated against parsed diff hunks; on `422`, rejected inline comments fold into the `<!-- factory-review:v1 -->` summary body for clean in-place updates.

## 3. Redacted CAS Archive, Hardened Ops Control Plane, CLI Ops, Economics & WSL2 Hygiene

- **Content-Addressed Redacted Artifact Store (`internal/durable/archive`):** Stores `<data_dir>/artifacts/<repo>/<run_id>/` (`manifest.json`, `stream.jsonl`, `issue-snapshot.json`, `tier0-gate.json`, `review-verdict.json`, `evidence-receipt.dsse.json`) plus SHA-256 content-addressed blobs under `<data_dir>/blobs/sha256/` referenced from `factory.run_steps.output_json`, all piped through sliding-window `NewRedactingWriter`.
- **WSL2 `ext4.vhdx` GC:** Scheduled River periodic maintenance sweep enforces `factoryd.yaml` `retention` TTLs (`artifacts_ttl`, `clones_ttl`, `sessions_ttl`, `river_jobs_ttl`, `unused_cache_volumes_ttl`), skipping active `factory.task_claims` / `needs_human_input` sessions and coordinating cache volume deletion with an in-process `sync.RWMutex` + `last_used_at` timestamp.
- **Hardened Ops Control Plane (`internal/ops`):**
  - Endpoints: `GET /api/health`, `GET /api/ops/status`, `GET /api/ops/tasks`, `GET /api/ops/calibration-export`, `POST /api/ops/{pause,drain,resume}`, `GET /metrics` (Prometheus), plus `ops.audit_log`, `OpsStatePort` (re-queries `ops.daemon_state` on `LISTEN/NOTIFY` reconnect), `BudgetPort`, `FactoryMetricsReader`, `ReviewMetricsReader`, `log/slog` JSON with end-to-end `trace_id` propagation, and webhook notifications.
  - **Browser-Attack & Loopback Mutation Security (ADR-0003):** Middleware validates `Host` against `ops.allowed_hosts` (defeating DNS rebinding) and `Origin` against `ops.allowed_origins` (defeating cross-site POST CSRF) on all routes, and enforces Bearer authentication on mutating `POST /api/ops/*` endpoints **even on `127.0.0.1`** (auto-generating a `0600` token file when `ops.bearer_token_env` is unset). The Slice `6.2c` HTMX/SSE dashboard defaults to **read-only** with copy-paste `factoryd` CLI commands for mutations.
- **Zero-Ceremony Onboarding & CLI Ops (`cmd/factoryd`):**
  - `factoryd init`: Scaffolds `factoryd.yaml`, generates a `0600` host `Ed25519` evidence signing key and `0600` Ops Bearer token, and prints ready-to-run Compose/daemon steps.
  - `factoryd config validate`: Strictly validates `factoryd.yaml` and repo `/factory.yml` (`KnownFields(true)` + `^x-` extensions, provider protocols, digest-pinned image prefixes, lane adapters, ceiling clamping) without starting Postgres or Docker.
  - `factoryd doctor`: Verifies sandbox transport mode (native `dockerd`/bridge bindability or containerized/host-gateway reachability), host RAM vs. `max_active_containers * memory_limit`, `0600` `EnvironmentFile` + PEM + Ed25519 key permissions, `allow_public_repos` readiness, open-egress acknowledgements, and App manifest.
  - CLI Ops client: `factoryd status`, `factoryd pause`, `factoryd drain`, `factoryd resume`, and `factoryd tasks` authenticate automatically using the host Bearer token against `ops.listen_addr`, eliminating manual `curl` calls.
- **North-Star Factory Economics (`pkg/core/metrics`):** Tracks **Merge Rate**, **Human Rework Ratio** (lines edited in human-authored commits on `base_sha..pr.head.sha` excluding Factory Bot commits, snapshotted by `internal/ingress` before squash/rebase-merge), **Cost per Merged PR** (amortizing retries/failures), **First-Pass Tier-0 Rate**, **Prompt Cache Hit %**, **`cache_write_ratio`**, and **Time-to-Ready** (queue vs. deps vs. writer vs. gate vs. review).

## 4. Testing & Chaos Verification Strategy

- **In-Memory Fakes, Keyless Compose Smoke & Optional Single-Container Evaluation:** `FakeForge` (all 4 ports) + scripted `FakeAgentAdapter` power millisecond E2E tests and `execution.dry_run: true`; `deploy/docker-compose.yml` provides a keyless `modelstub`/`gitstub` smoke profile exercising real container launches, proxy metering, bundle ingestion, and Postgres persistence without external API keys; Slice `7.7` adds an optional local-first single-container evaluation image (`deploy/eval-all-in-one/`) bundling `factoryd`, init Postgres, and `modelstub`/`gitstub` for zero-setup demos and workshops.
- **Adapter & DB Tests:** `httptest` + `go-vcr` fixtures; `testcontainers-go` (or zero-egress ephemeral `postgres:17` test-service sidecar inside sandboxes) for Postgres 3-role grants, `goose` + River migrations, atomic `InsertTx`, CAS-referenced `run_steps` checkpoints, `claim_epoch` CAS, and `ops.slot_leases` contention.
- **Kill-9 Crash Matrix:** Automated chaos tests killing `factoryd` at every step boundary (`prepare`, `launch`, `await`, `collect`, `gate`, `push`), asserting semaphore `daemon_boot_id` recovery and zero duplicate PRs, comments, or LLM spend.
- **Canary-Secret, Golden & Fuzz Tests:** Automated canary-secret leakage tests across logs, River errors, PR bodies, and `llmproxy` error responses; golden snapshot tests for `pkg/agentspecs`; Go native fuzzing (`go test -fuzz`) for `/factory.yml`, `factoryd.yaml`, Issue Form, and `review-rating:` parsers.
