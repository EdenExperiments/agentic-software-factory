---
name: github-api-resilience
description: Implement quota-safe GitHub REST/GraphQL polling (3+1 static-URL ETag/304, high_water_at - 2s), write throttling, App/PAT fallback, and 422 inline review fallback.
applies_to_tiers:
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - intake
  - revise
  - ci_fix
---

# GitHub API Resilience

`internal/ingress` is the single ingress owner and `internal/forge/github` encapsulates all GitHub REST/GraphQL calls behind split ports.

## Rules

1. **3+1 static-URL ETag/`304` polling:** Poll static URLs (`/issues?state=all&sort=updated&direction=desc&per_page=50`, `/pulls?state=open&sort=updated&direction=desc&per_page=50`, `/issues/comments` + `/pulls/comments`, and targeted active-PR checks/reviews/status/mergeable) with `If-None-Match` → `304 Not Modified`.
2. **High-water pagination (`< high_water_at - 2s`):** Paginate via `Link` until `updated_at < ops.etag_cache.high_water_at - 2s`, deduplicate across page boundaries, and persist `(etag, high_water_at)` to `ops.etag_cache` only after all pages succeed. For Dependabot alerts, use cursor-based `Link` (`after=`) pagination across all states.
3. **Adaptive intervals & throttler:** Poll at `10s` active / `45s` idle, honor `X-Poll-Interval` and `Retry-After`, jitter per-repo schedules, cache App installation tokens until `expires_at - 5m`, backdate JWT `iat` by `60s` for WSL2 sleep drift, and route all mutations through the per-installation write throttler.
4. **Idempotent PR & review mutations:** Lookup `head=owner:branch` before `CreatePR` (and re-query on `422`); upsert comments via `<!-- factory-*:v1 -->` markers; pre-validate inline review `line` + `side: "RIGHT"` against diff hunks and fold `422` rejections into the `<!-- factory-review:v1 -->` summary body.
5. **App vs. PAT fallback:** Use Check Runs + GraphQL `markPullRequestReadyForReview` in App mode; fall back to Commit Status API (`POST /statuses/{sha}`) + PR comment in `dry_run`/dev PAT mode.

## Anti-Patterns ("Never Do X Because Y")

- **Never poll `GET /repos/{owner}/{repo}/issues/events` as the primary ingress stream** because GitHub REST rejects `since=`, `sort=`, and `direction=` on it and omits comments, reviews, and check runs.
- **Never pass `page=` to `dependabot/alerts`** because GitHub's Dependabot alerts endpoint rejects `page=` with `400` and requires cursor `after=` pagination.
- **Never persist a new `ETag` before all paginated pages complete** because a mid-pagination failure would skip unseen updates on the next `304`.

## Enforcement

- **`httptest` + `go-vcr` Forge & Ingress contract tests and Kill-9 PR idempotency tests.**
