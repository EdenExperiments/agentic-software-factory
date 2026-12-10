---
name: refactor-single-owner
description: Designate one owning package per concern, consolidate shared logic there, delete duplicates, and rewire all callers.
applies_to_tiers:
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - revise
---

# Refactor Single Owner

Every domain concept, port interface, and helper in `agentic-software-factory` has exactly one owning package.

## Rules

1. **One owner per concern:**
   - Pure domain state machine, workflow, config schemas, ports (`BudgetPort`, `OpsStatePort`, `LLMCompletionPort`, `MetricsReaders`): `pkg/core/`.
   - Review scoring, lenses, Critic, Verdict schema (`ReviewServicePort`): `pkg/reviewengine/`.
   - Prompt assembly, token budgeting, untrusted fencing, `SKILL.md` filtering: `pkg/agentspecs/`.
   - Secret redaction & sliding-window writer: `pkg/secretclassifier/`.
   - AST/co-change extraction: `internal/codeintel/`.
   - River (`pgx/v5`), `run_steps`, TTL semaphores, archive: `internal/durable/`.
   - LLM proxy & 4-bucket metering: `internal/llmproxy/`.
   - GitHub/Forge clients & throttler: `internal/forge/`.
2. **Move, rewire, delete:** When consolidating duplicated logic, move it to the single owning package, update every caller, and delete the old copies in the same PR.
3. **Wire cross-service seams in `cmd/`:** `internal/factory` and `internal/reviewservice` must never import each other directly; wire `ReviewServicePort`, `BudgetPort`, `OpsStatePort`, and `MetricsReaders` in `cmd/factoryd` (or `cmd/reviewctl`).
4. **Use `internal/` for adapters:** Keep Tier-1/Tier-2 implementations under `internal/` so no unintended public Go API is exposed under `pkg/`.

## Anti-Patterns ("Never Do X Because Y")

- **Never copy-paste a helper across `internal/factory` and `internal/reviewservice`** because duplicate logic drifts silently and violates single-owner boundaries.
- **Never leave deprecated wrapper functions or unused helpers behind after a refactor** because `deadcode` in CI fails the build on unreachable functions.
- **Never import sibling Tier-1 packages directly when a `pkg/core` port interface belongs between them** because `depguard` and `go-arch-lint` enforce strict tier isolation.

## Enforcement

- **CI `deadcode`, `depguard`, and `go-arch-lint`:** Rejects unreachable functions and forbidden cross-package imports.
- **Reviewer Architecture lens:** Flags duplicated ownership and boundary leaks.
