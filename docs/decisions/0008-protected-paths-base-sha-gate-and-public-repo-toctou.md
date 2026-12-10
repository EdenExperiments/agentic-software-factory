# ADR-0008: Protected Paths, Base-SHA Gate Configs, and Public-Repo TOCTOU Defense

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

Targeting **public GitHub repositories** introduces subtle bypasses:
1. GitHub's **Triage** role can apply `factory:ready` or `factory:review` without repository write access.
2. External issue authors can edit the issue **title** (`renamed` timeline event, bypassing `userContentEdits`) or body after `factory:ready` is applied, and external PR authors can force-push after `factory:review` is applied (GitHub's `labeled` event has `commit_id: null`).
3. Same-repo pushes expose CI secrets if `.github/workflows/**` or build scripts are modified, or if intermediate unreviewed code is pushed.
4. Prompt-injected Writers can tamper with `.golangci.yml`, `Makefile`, `Dockerfile*`, or add `//nolint` / `nosemgrep` / `noqa` suppressions.

## Decision Drivers

- Mechanically block Triage-role label abuse, title/body/PR TOCTOU attacks, gate tampering, and CI secret exfiltration on public repos.
- Avoid pushing unreviewed code to same-repo branches before internal review converges.

## Decision

1. **Slices 0–3 Private/Trusted Baseline & Fail-Closed Public Guard:**
   - `factoryd` targets private/trusted-collaborator repositories first and **fails closed** on `visibility: public` repositories until `github.allow_public_repos: true` is enabled after the Public-Repo Hardening milestone (`6.3a`–`6.3b`).
   - Enforces **`permission >= write`** (rejecting Triage role) for `factory:ready`, `factory:review`, `factory:allow-gate-change`, `factory:allow-new-deps`, `change:*` labels, `CHANGES_REQUESTED`/debounced PR comments triggering `revise`, and `/factory` slash commands.
   - Locks `(title + body)` hash into `issue-snapshot.json` (and re-verifies on resume), preserves `git bundle` + `os.OpenRoot` + `:ro` Tier-0 + `llmproxy`, enforces `protected_paths` + section-guarded manifests (`go.mod` in Slices 0–3, plus `package.json`/`pyproject.toml`/`Cargo.toml` in Slice 4+), base-SHA `:ro` linter configs, suppression checks, and **hybrid `owning_paths` enforcement** (hard-failing overlap with another active claim's locked paths; soft-flagging unlocked out-of-scope edits to Architecture lens + PR Body).
2. **Gated Public-Repo Hardening Milestone (`6.3a`–`6.3b`, Unlocks `allow_public_repos: true`):**
   - **Issues (`factory:ready`):** Verify via paginated GraphQL `userContentEdits` AND `renamed` timeline events that no non-write user edited title or body at or after `factory:ready` (`>= labeled.created_at` fails closed); strip non-collaborator comments.
   - **External PRs (`factory:review`):** Query paginated GraphQL `PullRequestCommit.commit.pushedDate` + `head_ref_force_pushed.created_at` (or capture exact `pull_request.head.sha` from `pull_request.labeled` webhooks) and fail closed — prompting `/factory review <head_sha>` — if `pushedDate == null` or `pushedDate >= labeled.created_at`. Untrusted Path A PRs do not execute arbitrary PR `verify`/test code by default (`run_tier0_tests: false`; opt-in requires `runsc`/rootless + `--network=none` + `:ro` worktree, failing closed if `path_a_runtime == "docker"`).
   - **Registry Proxy Breaker & Untrusted Bridge:** Verify `regproxy` `max_unknown_404_per_run` (`404`/`410`) circuit breaker and dual `--internal` untrusted bridge isolation.
3. **Protected Paths, Base-SHA Configs & Push-After-Review:**
   - Exclude `workflows` from the GitHub App manifest; require environment-scoped secrets (`factoryd doctor`).
   - Hard-fail `quality.protected_paths` (`.github/**`, `.golangci.*`, `.arch-lint.yml`, `.go-arch-lint.yml`, `.gremlins.yaml`, `.semgrep*`, `factory.yml`, `AGENTS.md`, `skills/**`, `.agents/skills/**`, `Makefile`, `Dockerfile*`, `.gitmodules`, `.gitattributes`, `.pre-commit*`, `go.work`, `go.work.sum`, `.npmrc`, `.yarnrc*`, `pip.conf`, `.cargo/config.toml`, `.env*`, `**/build.rs`, `setup.py`, `conftest.py`, `eslint.config.*`, `jest.config.*`, `vitest.config.*`, `tsconfig.json`, `ruff.toml`, `.ruff.toml`) and deterministic **Section-Guarded Manifests** (`package.json` `scripts`/`engines`/`overrides`/`resolutions`/`pnpm`/`packageManager`/`bin`, `pyproject.toml` `[build-system]`/`[tool.*]`, `go.mod` `replace`/`exclude`/`tool`/`toolchain` via `golang.org/x/mod/modfile` + `GOWORK=off`, `Cargo.toml` `[patch.*]`/`build`) unless `factory:allow-gate-change` is applied by `>= write`.
   - Mount linter configs from `{{base_sha}}` `:ro` during `--network=none` Tier-0; flag new `//nolint`, `#nosec`, `eslint-disable`, `nosemgrep`, `//go:build ignore`/`false`/`!...`, `noqa`, `# ruff: noqa`, `@ts-ignore`, `@ts-expect-error`, `@ts-nocheck`, and `#[allow(...)]` directives.
   - Push Factory PRs **only after** Tier-0/0.5 and local internal review converge (except Draft PRs on `needs_attention`).
4. **Digest-Pinned Images & Daemon Ceilings:** Require `@sha256:...` digest pinning on `sandbox.image` validated against `factoryd.yaml`, and clamp repo budgets by daemon ceilings.

## Alternatives Considered

- **Bot-owned fork PRs for all factory tasks:** Strips CI secrets automatically, but complicates same-repo tooling and stacked PRs.
- **Pushing Draft PRs before internal review:** Leaks unreviewed code and wastes CI minutes on send-back rounds.

## Consequences

- **Positive:** Neutralizes Triage-role abuse, title/body/PR TOCTOU, gate tampering, and premature CI secret exposure.
- **Negative:** Requires GraphQL `userContentEdits` + `renamed` timeline checks and periodic sandbox image digest bumps.

## Revisit Triggers

Revisit if operating exclusively on private repositories with trusted contributors, or if cross-repo bot-fork PRs become mandatory for untrusted multi-tenant environments.
