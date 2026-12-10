---
name: durable-workflow-safety
description: Build kill-9-safe River (pgx/v5) short episodes, atomic InsertTx commits, run_steps checkpoints, claim_epoch CAS, TTL semaphores, and re-entrant awaitCompletion.
applies_to_tiers:
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - revise
  - ci_fix
---

# Durable Workflow Safety

PostgreSQL (`pgx/v5`) + River (`internal/durable`) powers short execution-bounded episodes while `factory.tasks` owns multi-day lifecycle state.

## Rules

1. **Short execution-bounded episodes:** River jobs run only during active execution (minutes). Terminate episodes cleanly before entering `blocked`, `needs_human_input`, `ready_for_review`, `needs_attention`, `failed`, `cancelled`, or `completed` so `POST /api/ops/drain` never hangs.
2. **Mechanical 3-schema & role isolation:** Use `factory_role` (`factory.*`), `review_role` (`review.*`), and `ops_role` (`ops.*`) for DML only; reserve `migrator_role` for `factoryd migrate` (`embed.FS` + `goose` + River migrations). Commit `factory.tasks`, `factory.task_claims`, and `river.InsertTx` in one atomic `factory_role` transaction.
3. **`claim_epoch` optimistic CAS:** Every `factory.tasks` state update and `ops.budget_ledger` settlement must enforce `WHERE task_id = $1 AND claim_epoch = $2`. Resuming routes through `queued` with `pending_lane` and increments `claim_epoch` (`e{epoch+1}`).
4. **Atomic locks & TTL semaphores:** Acquire `pg_advisory_xact_lock(hashtext(repo))` for `owning_paths` overlap checks. Enforce `max_active_containers` and `per_repo_max_active` in one `ops_role` transaction via `ops.slot_leases` (`pg_advisory_xact_lock`, `COUNT(*) < cap`, 15s heartbeat, `daemon_boot_id` startup sweep).
5. **Re-entrant `run_steps` & kill-9 idempotency:** Checkpoint `prepareWorkspace → launchAgent → awaitCompletion → collectBundleAndArchive` in `factory.run_steps`. For `SupportsReattach: true` (`OpenCodeAdapter`), reattach to the running container on recovery; for `SupportsReattach: false` (`AcpAdapter`), keep `launchAgent + awaitCompletion` atomic. Assert `status NOT IN ('cancelling','cancelled') AND claim_epoch = expected` right before `git push` and `CreatePR`, and use `pending_push_sha` + `git ls-remote` for idempotent push recovery.

## Anti-Patterns ("Never Do X Because Y")

- **Never park a River job across multi-day human waits (`needs_human_input`, `ready_for_review`)** because long-lived jobs block `POST /api/ops/drain` and daemon upgrades.
- **Never commit `factory.tasks` and `river.InsertTx` in separate transactions** because a crash between them creates orphan claims or lost episodes.
- **Never mutate `factory.tasks` or settle `ops.budget_ledger` without `claim_epoch` CAS** because stale workers from pre-`/factory stop` epochs will corrupt state.

## Enforcement

- **`testcontainers-go` 3-role grant tests, Kill-9 Crash Matrix chaos suite (every step boundary), and Durable Runtime review.**
