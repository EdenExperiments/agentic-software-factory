# ADR-0002: River (pgx/v5) and Postgres-Native Durable Execution

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

Factory task runs span minutes during active execution, yet tasks can sit in `blocked`, `needs_human_input`, or `ready_for_review` for days waiting on humans. Because `factory.tasks`, `factory.task_claims`, `ops.slot_leases`, and `ops.budget_ledger` already own all multi-day lifecycle state, active issue claims, container concurrency, and spend reservations in PostgreSQL, the execution engine needs only short-lived transactional episode queues, graceful daemon draining, periodic sweeps, and per-step `SIGKILL` memoization without introducing a separate workflow schema or cross-schema split-brain windows.

## Decision Drivers

- Single infrastructure dependency (PostgreSQL) on native Linux / WSL2 with mechanical 3-schema isolation.
- Atomic SQL transactions committing `factory.tasks`, `factory.task_claims`, and episode job enqueueing together.
- Durable step checkpoints surviving `SIGKILL` crashes without duplicate LLM spend, duplicate PRs, or semaphore leaks.
- Zero multi-day paused workflows blocking daemon upgrades, with built-in graceful drain and periodic sweep/GC jobs.

## Decision

1. **Postgres-Native Durable Runtime Behind `internal/durable` (`River` + `factory.run_steps`):**
   - Use **River (`pgx/v5`)** for transactional 8-lane job queues, graceful shutdown/drain (`POST /api/ops/drain`), and River periodic jobs for recovery sweeps and WSL2 `ext4.vhdx` GC.
   - Pair River with a `factory.run_steps` checkpoint table (`(run_id, step_name) PK`, `status`, `output_json`, `updated_at`) for kill-9 step memoization within active episodes.
2. **Mechanical 3-Schema Isolation & `migrator_role`:**
   - Partition PostgreSQL into **3 runtime schemas** enforced by three DML-only runtime roles (`factory_role`, `review_role`, `ops_role`), each granted `SELECT`/`INSERT`/`UPDATE`/`DELETE` access **only** to its own schema, plus a dedicated **`migrator_role`** (`FACTORYD_MIGRATOR_DSN`) used exclusively by `factoryd migrate` to run `embed.FS` + `goose` DDL migrations and River schema migrations:
     - `factory.*` (`factory_role`): `tasks`, `task_claims`, `runs`, `run_steps`, `river_*` (Factory episode queues + periodic jobs), `intake_records`, `stacked_links`.
     - `review.*` (`review_role`): `pr_reviews`, `verdicts`, `findings`, `feedback_ratings`, `river_*` (Path A external PR review queues).
     - `ops.*` (`ops_role`): `daemon_state`, `audit_log`, `budget_ledger`, `slot_leases`, `etag_cache`, `webhook_deliveries`, `processed_events`.
   - `factory` commits `factory.tasks`, `factory.task_claims`, and `river.InsertTx` in a **single atomic `factory_role` transaction**. `reviewservice` commits `review.pr_reviews` and `review.river_*` in a single `review_role` transaction for Path A reviews, while Path B remains an in-process `ReviewServicePort` step inside a Factory episode.
3. **Short Execution-Bounded Episodes & `claim_epoch` Optimistic CAS:**
   - `factory.tasks` owns durable multi-day lifecycle state (`blocked_by_issues`, `last_pushed_sha`, `pending_push_sha`, `pending_lane`, `origin_lane`). River episodes run **only during active execution episodes** (minutes) and terminate cleanly before entering `blocked`, `needs_human_input`, `ready_for_review`, `needs_attention`, `failed`, `cancelled`, or `completed`.
   - Every `factory.tasks` state update and `ops.budget_ledger` settlement enforces **`claim_epoch` optimistic CAS** (`WHERE task_id = $1 AND claim_epoch = $2`), preventing stale workers from mutating state after a `/factory stop` or epoch increment. Resuming routes through `queued` with `pending_lane`, increments `claim_epoch` (`e{epoch+1}`), and enqueues a fresh River episode.
4. **Queue Topology, `owning_paths` Locking & TTL Semaphore Leases:**
   - Use unified 8-lane River queues (`lane_writer`, `lane_reviewer`, `lane_pr_review`, `lane_critic`, `lane_intake`, `lane_revise`, `lane_ci_fix`, `lane_rebase`).
   - Acquire `pg_advisory_xact_lock(hashtext(repo))` for Step-7 `owning_paths` prefix/glob overlap checks against active `factory.task_claims.owning_paths`.
   - Enforce global/per-repo container caps (`max_active_containers`, `per_repo_max_active`) via atomic dual-slot `ops.slot_leases` (`pg_advisory_xact_lock`, `COUNT(*) < cap`, 15s heartbeat + startup `daemon_boot_id` sweep) with host-side priority waiting (`ci_fix`/`revise` > `rebase` > `writer` > `intake`).
5. **Re-Entrant `awaitCompletion` & Step Memoization:**
   - Decompose agent runs into `prepareWorkspace → launchAgent → awaitCompletion → collectBundleAndArchive` checkpointed in `factory.run_steps`.
   - For `SupportsReattach: true` (`OpenCodeAdapter`), `launchAgent` checkpoints the container/session handle so on `SIGKILL` recovery `awaitCompletion` reattaches to the running container rather than launching a duplicate; for `SupportsReattach: false` (`AcpAdapter`), `launchAgent + awaitCompletion` run as one atomic step.

## Alternatives Considered

- **DBOS Transact Go:** Adds a 4th schema/role, lacks shared SQL transactions with `factory.tasks`, and relies on a younger Go SDK.
- **Pure `pgx/v5` `FOR UPDATE SKIP LOCKED` without River:** Avoids one library dependency, but re-implements queue priorities, backoff retries, graceful drain, and periodic cron scheduling that River already provides cleanly on `pgx/v5`.
- **Temporal:** Battle-tested, but adds separate server/cluster containers for a single-machine daemon.

## Consequences

- **Positive:** One database dependency, 3 clean schemas/roles, atomic `factory.tasks` + `task_claims` + job enqueueing, `claim_epoch` CAS safety, and built-in graceful drain and periodic sweeps.
- **Negative:** Requires maintaining the thin `factory.run_steps` checkpoint helper in `internal/durable` and automated kill-9 recovery tests at every step boundary.

## Revisit Triggers

Revisit if multi-node horizontal orchestration across separate failure domains requires external workflow cluster coordination (migrate `internal/durable` to Temporal).
