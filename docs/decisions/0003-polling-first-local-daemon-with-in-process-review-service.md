# ADR-0003: Polling-First Local Daemon with Schema-Isolated In-Process Review Service

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-26

## Context

Running on a personal Linux/WSL/macOS workstation makes inbound GitHub webhooks inconvenient without tunnels. Simultaneously, `GET /repos/{owner}/{repo}/issues/events` does not support `since=`, `sort=`, or `direction=` in GitHub's REST API and misses comments, PR reviews, force-pushes, and check runs. Real multi-repo deployments also enroll repositories across multiple GitHub organizations/accounts (requiring per-repo App installation resolution and independent polling cadences), expose a local Ops HTTP surface that browser tabs could target via DNS rebinding or CSRF if unauthenticated on loopback, and need bounded open-PR back-pressure so autonomous task dispatch does not outrun human review capacity. Additionally, Factory task reviews (Path B) and external PR reviews (Path A) should share local infrastructure while keeping strict schema and port boundaries.

## Decision Drivers

- Zero-ingress local operation with valid, quota-efficient GitHub REST ETag/`304` polling and true per-repo polling intervals.
- Multi-organization GitHub App enrollment without single-installation lock-in, plus clean dev/dry-run PAT fallback.
- Complete event coverage (issues, labels, comments, slash commands, PR reviews, check runs, merges) and bounded human-review queue back-pressure.
- Browser-safe loopback Ops HTTP security (DNS-rebinding, CSRF, and default mutation authentication).
- Pre-push internal review for Factory tasks to avoid wasted CI runs and public branch noise, plus zero-DB standalone `cmd/reviewctl` execution.

## Decision

1. **Single Ingress Owner (`internal/ingress`) — 3+1 Static-URL Poller, Per-Repo Installations & Per-Repo Cadence:** Run a plain Go goroutine ticker persisting `ops.etag_cache` and `ops.webhook_deliveries`, polling static URLs (preserving `If-None-Match` → `304`) with `< high_water_at - 2s` high-water pagination overlap and deduplication:
   - *Issues & Open PRs:* `GET /repos/{owner}/{repo}/issues?state=all&sort=updated&direction=desc&per_page=50` and `GET /repos/{owner}/{repo}/pulls?state=open&sort=updated&direction=desc&per_page=50` (captures PR `head.sha`, `base.ref`, `draft`, and branch pushes; persists `ops.etag_cache` only after all pages complete; checks `GET /pulls/{n}` on newly closed PRs to distinguish `pr.merged` from `pr_closed_unmerged`).
   - *Comments:* `GET /repos/{owner}/{repo}/issues/comments?sort=updated&direction=desc&per_page=50` & `pulls/comments` (plus on-demand `GET /pulls/{n}/reviews` on untracked open-PR `updated_at` bumps).
   - *Targeted Active-PR:* `commits/{sha}/check-runs`, `commits/{sha}/status`, `pulls/{n}/reviews`, and `mergeable_state` for tracked active PRs (including `needs_attention` PRs).
   - *Per-Repo Installation Resolution & Poll Schedules:* Resolve and cache GitHub App `installation_id` **per enrolled repository** via `GET /repos/{owner}/{repo}/installation` (with optional explicit `enrolled_repos[].installation_id` override in `factoryd.yaml`) rather than a single daemon-wide installation ID. Schedule polling **independently per repository** honoring each repo's `active_poll_interval` (`10s` default) and `idle_poll_interval` (`45s` default) with jitter rather than collapsing all repos to a global minimum.
   - *PAT Single-Token Self-Review Fallback:* In dev/dry-run PAT mode (where GitHub rejects `POST /pulls/{n}/reviews` with `REQUEST_CHANGES`/`APPROVE` against a PR opened by the same token identity), fall back cleanly to an idempotent `<!-- factory-review:v1 -->` PR comment + label/Commit Status update.
   Use reverse `blocked`-task wake-up on `issue.closed`/`pr.merged`, on-demand `/issues/{n}/timeline`, batched GraphQL `blocked_by`/sub-issues, and a central per-installation write throttler. Support optional HMAC-SHA256 webhooks (and `gh webhook forward` in dev).
2. **In-Process, Schema- & Port-Isolated Review Service, Hardened Ops HTTP & Review-Queue Back-Pressure:**
   - Host `internal/reviewservice` inside `cmd/factoryd` (`review_role`, `review.*` only, including `review.river_*` for Path A external PR review queues). Cross-service interactions flow solely through `ReviewServicePort`, `BudgetPort`, `OpsStatePort`, `FactoryMetricsReader`, and `ReviewMetricsReader`.
   - **Ops HTTP Browser Defense (`internal/ops`):** Validate `Host` (allowlisted loopback/configured `ops.allowed_hosts`, blocking DNS rebinding) and `Origin` (same-origin / `ops.allowed_origins`, blocking cross-site POST CSRF) on all requests, and require Bearer authentication on mutating `POST /api/ops/*` endpoints **even on `127.0.0.1`** (auto-generating a `0600` host token file on first start when `bearer_token_env` is unset).
   - **Transactional Review-Queue Back-Pressure:** Enforce `budgets.max_open_ready_for_review_prs` atomically inside the task-claim transaction by counting `in_progress + ready_for_review` tasks per repo (keeping queued work paused until humans review/merge open PRs).
3. **Pre-Push Path B Review & Stateless `reviewctl`:** Run Path B internal review locally on the pristine clone before host `git push`; push and open the Ready PR only once converged (or Draft PR + `factory:needs-attention` on exhaustion). `cmd/reviewctl` embeds an in-process ephemeral `internal/llmproxy` + in-memory `BudgetPort` for zero-DB execution and loads repo `/factory.yml` (`--config`, `--model`).
4. **Private-First Enrollment Guard:** `factoryd` targets private/trusted-collaborator repositories through Slices 0–3B and **fails closed** on `visibility: public` repositories until the gated Public-Repo Hardening milestone (Tasks `6.3a`–`6.3b`) is completed and `github.allow_public_repos: true` is enabled.

## Alternatives Considered

- **Single `/issues/events` endpoint polling:** Unsupported query parameters (`since=`, `sort=`, `direction=`) and misses comments, reviews, and check runs.
- **Single daemon-wide `FACTORYD_GITHUB_INSTALLATION_ID` and global poll interval:** Prevents enrolling repositories across multiple organizations and forces idle repos onto the fastest active repo's cadence.
- **Unauthenticated loopback `POST /api/ops/*`:** Exposes daemon pause/drain/resume controls to malicious browser tabs via DNS rebinding or cross-site POST requests.
- **Pushing Draft PRs before internal review:** Wastes GitHub Actions CI minutes and creates public commit noise on send-back rounds.

## Consequences

- **Positive:** Accurate zero-quota idle polling per repo, multi-org App support, full slash-command/CI/review coverage, browser-safe Ops mutations, bounded human review queues, zero wasted CI on send-backs, and clean future extraction of `reviewservice`.
- **Negative:** Polling has seconds-to-minute latency unless webhooks or `gh webhook forward` are enabled; per-repo installation lookup adds one cached API call per new repo on startup.

## Revisit Triggers

Revisit if sub-second webhook latency becomes mandatory across many repos, if `reviewservice` must scale independently across multiple hosts, or if multi-tenant operator RBAC replaces single-operator Bearer authentication on `internal/ops`.
