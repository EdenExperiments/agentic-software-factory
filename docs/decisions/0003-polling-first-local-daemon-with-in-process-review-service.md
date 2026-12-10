# ADR-0003: Polling-First Local Daemon with Schema-Isolated In-Process Review Service

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

Running on a personal Linux/WSL workstation makes inbound GitHub webhooks inconvenient without tunnels. Simultaneously, `GET /repos/{owner}/{repo}/issues/events` does not support `since=`, `sort=`, or `direction=` in GitHub's REST API and misses comments, PR reviews, force-pushes, and check runs. Additionally, Factory task reviews (Path B) and external PR reviews (Path A) should share local infrastructure while keeping strict schema and port boundaries.

## Decision Drivers

- Zero-ingress WSL operation with valid, quota-efficient GitHub REST ETag/`304` polling.
- Complete event coverage (issues, labels, comments, slash commands, PR reviews, check runs, merges).
- Pre-push internal review for Factory tasks to avoid wasted CI runs and public branch noise.
- Zero-DB standalone `cmd/reviewctl` CLI execution.

## Decision

1. **Single Ingress Owner (`internal/ingress`) — 3+1 Static-URL Poller:** Run a plain Go goroutine ticker persisting `ops.etag_cache` and `ops.webhook_deliveries`, polling static URLs (preserving `If-None-Match` → `304`) with `< high_water_at - 2s` high-water pagination overlap and deduplication:
   - *Issues & Open PRs:* `GET /repos/{owner}/{repo}/issues?state=all&sort=updated&direction=desc&per_page=50` and `GET /repos/{owner}/{repo}/pulls?state=open&sort=updated&direction=desc&per_page=50` (captures PR `head.sha`, `base.ref`, `draft`, and branch pushes; persists `ops.etag_cache` only after all pages complete; checks `GET /pulls/{n}` on newly closed PRs to distinguish `pr.merged` from `pr_closed_unmerged`).
   - *Comments:* `GET /repos/{owner}/{repo}/issues/comments?sort=updated&direction=desc&per_page=50` & `pulls/comments` (plus on-demand `GET /pulls/{n}/reviews` on untracked open-PR `updated_at` bumps).
   - *Targeted Active-PR:* `commits/{sha}/check-runs`, `commits/{sha}/status`, `pulls/{n}/reviews`, and `mergeable_state` for tracked active PRs (including `needs_attention` PRs).
   Use adaptive intervals (`10s` active / `45s` idle), reverse `blocked`-task wake-up on `issue.closed`/`pr.merged`, on-demand `/issues/{n}/timeline`, batched GraphQL `blocked_by`/sub-issues, and a central per-installation write throttler. Support optional HMAC-SHA256 webhooks (and `gh webhook forward` in dev).
2. **In-Process, Schema- & Port-Isolated Review Service:** Host `internal/reviewservice` inside `cmd/factoryd` (`review_role`, `review.*` only, including `review.river_*` for Path A external PR review queues). Cross-service interactions flow solely through `ReviewServicePort`, `BudgetPort`, `OpsStatePort`, `FactoryMetricsReader`, and `ReviewMetricsReader`.
3. **Pre-Push Path B Review & Stateless `reviewctl`:** Run Path B internal review locally on the pristine clone before host `git push`; push and open the Ready PR only once converged (or Draft PR + `factory:needs-attention` on exhaustion). `cmd/reviewctl` embeds an in-process ephemeral `internal/llmproxy` + in-memory `BudgetPort` for zero-DB execution.
4. **Private-First Enrollment Guard:** `factoryd` targets private/trusted-collaborator repositories through Slices 0–3 and **fails closed** on `visibility: public` repositories until the gated Public-Repo Hardening milestone (Tasks `6.3a`–`6.3b`) is completed and `github.allow_public_repos: true` is enabled.

## Alternatives Considered

- **Single `/issues/events` endpoint polling:** Unsupported query parameters (`since=`, `sort=`, `direction=`) and misses comments, reviews, and check runs.
- **Pushing Draft PRs before internal review:** Wastes GitHub Actions CI minutes and creates public commit noise on send-back rounds.

## Consequences

- **Positive:** Accurate zero-quota idle polling, full slash-command/CI/review coverage, zero wasted CI on send-backs, and clean future extraction of `reviewservice`.
- **Negative:** Polling has seconds-to-minute latency unless webhooks or `gh webhook forward` are enabled.

## Revisit Triggers

Revisit if sub-second webhook latency becomes mandatory across many repos or if `reviewservice` must scale independently across multiple hosts.
