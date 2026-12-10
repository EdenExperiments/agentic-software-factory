---
name: slice-single-concern-tasks
description: Decompose capabilities into single-concern Tasks (1 Task = 1 focused PR) with explicit owning_paths, blocked_by links, and verify commands.
applies_to_tiers:
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - revise
---

# Slice Single-Concern Tasks

Each Task in `agentic-software-factory` owns one bounded concern and package (`1 Task = 1 Focused PR`), keeping diffs small, reviewable in 2 minutes, and conflict-free across parallel Writers.

## Rules

1. **Scope to one bounded concern:** Target one package or tight seam (`<= 25` files changed, `<= 1,500` diff lines). Split schema/DDL, pure domain, adapter, and wiring into separate Tasks when combined diffs would exceed caps.
2. **Declare `owning_paths` accurately:** List the exact path prefixes/globs the Task owns so `factory.task_claims` (`pg_advisory_xact_lock`) can serialize overlapping claims and flag out-of-scope edits.
3. **Use `blocked by` for ordering:** Express prerequisites via `blocked by #N` links in `direct` mode (default) or opt-in `stacked` mode rather than bundling unrelated work into one mega-PR.
4. **Write verifiable Acceptance Criteria (`AC-1..N`):** Every AC must map to a concrete `file:line` and a deterministic `verify` test/command in the 2-Minute Human Review PR Body.
5. **Respect `owning_paths` during implementation:** Do not edit files claimed by another active Task; flag unavoidable unlocked out-of-scope edits clearly rather than expanding scope silently.

## Anti-Patterns ("Never Do X Because Y")

- **Never bundle unrelated refactors, formatting sweeps, or multi-slice features into one Task PR** because Tier-0 blast-radius caps (`25` files / `1,500` lines) will hard-fail and `owning_paths` locks will block parallel Tasks.
- **Never modify paths owned by another active `factory.task_claims` row** because hybrid `owning_paths` enforcement hard-fails (`deterministic_gate`) on active-claim overlap.
- **Never write vague ACs like "works as expected"** because `$0.05` Pre-Write Triage routes vague ACs to `needs_human_input`.

## Enforcement

- **Task contract validator & Pre-Write Triage:** Validates `owning_paths[]`, `AC-1..N`, and `verify` before Writer launch.
- **Tier-0 Step 1:** Enforces `<= 25` files, `<= 1,500` lines, and hybrid `owning_paths` overlap checks.
