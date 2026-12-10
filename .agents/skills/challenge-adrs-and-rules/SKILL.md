---
name: challenge-adrs-and-rules
description: Interrogate existing ADRs and repository rules when requirements or constraints shift; confirm alignment or revise/replace the ADR in place with explicit trade-offs.
applies_to_tiers:
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - revise
---

# Challenge ADRs and Rules

ADRs in `docs/decisions/0001..0008` are explicitly marked `Challengeable during planning`. Treat them as living engineering contracts, not immutable dogma.

## Rules

1. **Check revisit triggers:** Before implementing a feature that strains an ADR (e.g., `go-arch-lint` Go 1.27 lag, `runsc` WSL2 I/O overhead, multi-node orchestration), check its `Revisit Triggers` section.
2. **Challenge with evidence:** When a requirement shifts or a constraint breaks, state the concrete failure mode, benchmark, or security gap before proposing a change.
3. **Revise or replace in place:** Update the affected ADR's `Context`, `Decision`, `Alternatives Considered`, and `Consequences` in place (per `docs-in-place-hygiene`).
4. **Respect protected paths:** Changes to `AGENTS.md`, `skills/**`, `.agents/skills/**`, `.golangci.*`, or `.arch-lint.yml` require collaborator-applied `factory:allow-gate-change` (`permission >= write`).
5. **Escalate ambiguity early:** If an ADR conflicts with a Task's Acceptance Criteria, halt and surface `needs_human_input` rather than silently working around the ADR.

## Anti-Patterns ("Never Do X Because Y")

- **Never silently bypass an ADR invariant (e.g., calling `os.Open` instead of `os.OpenRoot`, or importing `river` in `pkg/`)** because CI `depguard`/`forbidigo` and the Security/Architecture lenses will reject the PR.
- **Never leave an ADR un-updated after changing its architectural boundary** because future Writers and Reviewers rely on `docs/decisions/` as ground truth.
- **Never propose rule additions to `AGENTS.md` or `skills/` without recurrence/eval justification** because unvalidated rule bloat degrades `fast`/`standard` model adherence.

## Enforcement

- **Planning & Architecture review:** Verifies alignment between Task ACs, `docs/architecture/`, and `docs/decisions/`.
- **Tier-0 `protected_paths` gate:** Blocks unapproved edits to `AGENTS.md`, `skills/**`, and linter configs unless `factory:allow-gate-change` is present.
