---
name: docs-in-place-hygiene
description: Keep architecture docs and ADRs as living current-state specs revised in place; remove stale decisions instead of appending history.
applies_to_tiers:
  - fast
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - revise
---

# Docs In-Place Hygiene

Architecture documents in `docs/architecture/` and decisions in `docs/decisions/` are living current-state specifications, not changelogs.

## Rules

1. **Revise in place:** Update the authoritative section directly when behavior, config schemas, or invariants change.
2. **Delete stale text:** Remove superseded options, obsolete task references, and dead designs instead of marking them "deprecated" or keeping "formerly X" notes.
3. **Preserve eval/measurement baselines only:** Retain historical numbers only when required as non-regression baselines (e.g., `reviewctl eval` `pass@1` or Reviewer recall floors).
4. **Keep `skills/` and `.agents/skills/` synced:** Never create symlinks (rejected by `core.symlinks=false` and bundle validation); maintain byte-for-byte identical copies.
5. **Match docs to code:** When changing `factoryd.yaml`, `/factory.yml`, Postgres DDL, or Tier-0 gates, update the corresponding spec in `docs/architecture/` in the same PR.

## Anti-Patterns ("Never Do X Because Y")

- **Never append "Update / Addendum / Changelog" sections to architecture docs** because append-only clutter bloats agent context and causes contradictory instructions.
- **Never keep superseded ADRs around as "Historical" alongside a conflicting replacement** because `internal/codeintel` injects touched-package ADRs into prompts and stale ADRs mislead Writers.
- **Never symlink `.agents/skills/` to `skills/`** because host `git bundle` ingestion enforces `core.symlinks=false` and rejects escaping or non-portable symlinks.

## Enforcement

- **Reviewer Docs & ADR Freshness lens:** Flags stale ADRs, append-only doc sections, and doc-to-code drift on PRs.
- **CI `diff -ruN skills .agents/skills` & `find skills .agents/skills -type l`:** Fails if copies diverge or symlinks exist.
