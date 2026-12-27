---
name: two-stage-cold-review
description: Enforce two-stage cold verification combining a mechanical gate-verifier (full local CI, flake, mutation, wiring smoke, diff bounds) with a cold adversarial-reviewer (diff, ACs, and ADRs only).
applies_to_tiers:
  - fast
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - critic
  - revise
  - ci_fix
---

# Two-Stage Cold Review

Every PR and `/swarm` delivery undergoes two independent verification stages before handoff or merge: mechanical gatekeeping first, followed by cold adversarial code and security review.

## Rules

1. **Stage 1 (`gate-verifier` — Mechanical Gatekeeper):** Run the real verification toolchain rather than manual spot-checks:
   - Bootstrap any missing CI binaries via `make toolchain-install` and confirm `[OK]` across `make toolchain-check`.
   - Execute the full local suite: `make check` (`lint`, `arch-lint`, `deadcode`, `vuln`, `semgrep`, `check-skills`, `check-docs`, `secretscan`, `test`).
   - Run flake detection: `make test-flake` (`go test -race -shuffle=on -count=2 ./...`).
   - Run `make mutation` (`gremlins unleash ./pkg/...`) whenever any file under `pkg/**` changed.
   - Run `cmd/factoryd` composition-root wiring smoke tests and canary-secret leakage tests (`go test -race -shuffle=on -count=2 ./cmd/factoryd/... ./pkg/secretclassifier/... ./internal/ops/...`).
   - Audit PR diff bounds (`<= 25` files changed, `<= 1,500` diff lines via `./scripts/check-docs-and-bounds.sh --base <ref>`) and verify zero unauthorized edits to `quality.protected_paths` or guarded manifest sections.
2. **Stage 2 (`adversarial-reviewer` — Cold Code & Security Reviewer):** Start cold with **only** `git diff`, the Task's Acceptance Criteria (`AC-1..N`), and relevant ADRs — never read the author's rationale, plan summary, or conversation transcript. Hunt explicitly for:
   - **(a) Unwired or dead code:** Types, workers, handlers, or enqueuers implemented in `pkg/` or `internal/` but never wired into `cmd/factoryd` or `cmd/reviewctl` composition roots (or registered after a host/registry snapshot boundary).
   - **(b) Fail-closed & security edge cases:** Missing loopback `Host`/`Origin`/Bearer auth on `internal/ops`, missing 3xx `CheckRedirect` blocking on outbound HTTP clients, missing `--pull=never` on container launches, Go typed-nil interface traps, symlink/path traversal bypassing `os.OpenRoot`/`git cat-file`, and partial-error fail-open branches.
   - **(c) Tautological tests ("tests that cannot fail"):** Mock-mirroring assertions or weak checks that still pass if the protection or fix is removed. Require **Red-to-Green revert-proof** on bug and security fixes (confirm the new test fails when the production fix is reverted and passes with it applied).
   - **(d) Doc & ADR freshness drift:** Broken relative links, append-only changelog headings, stale counts, or behavior/config changes out of sync with `AGENTS.md`, `README.md`, `docs/architecture/*.md`, or `docs/decisions/*.md`.
3. **Independent fix-and-reverify loop:** Reviewers report concrete file/line findings and counterexamples; authors fix; Stage 1 and Stage 2 re-verify the revised diff before declaring done.

## Anti-Patterns ("Never Do X Because Y")

- **Never pass the author's rationale, notes, or transcript to `adversarial-reviewer`** because anchoring bias masks unwired seams, fail-open edge cases, and AC violations.
- **Never substitute manual grep/inspection for `make check` when `make toolchain-install` can run the real binaries** because manual review misses `gocyclo`, `depguard`, `errcheck`, Semgrep AST matches, and `deadcode` findings.
- **Never accept a bug-fix or security-fix test without Red-to-Green revert-proof** because tautological tests pass on broken code and permit silent regressions.
- **Never sign off on package unit tests alone without checking `cmd/factoryd` or `cmd/reviewctl` wiring** because isolated green tests do not prove a feature executes in the live binary.

## Enforcement

- **`make check` (incl. `check-skills`, `check-docs`, `semgrep`, `secretscan`), `make test-flake`, `make mutation`, `.githooks/pre-push`, CI `check-docs-and-bounds.sh`, and mandatory Stage 1 + Stage 2 `/swarm` sign-off.**
