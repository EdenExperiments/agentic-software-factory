---
name: sandbox-and-public-repo-security
description: Enforce STRIDE security controls across bundle ingestion, os.OpenRoot, trust-partitioned caches, >= write TOCTOU defense, protected paths, and dual --internal bridges.
applies_to_tiers:
  - fast
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - critic
  - intake
  - revise
  - ci_fix
---

# Sandbox and Public-Repo Security

All agent workspaces and external PRs are untrusted inputs. Security invariants are enforced mechanically on the host and in `--network=none` containers.

## Rules

1. **Bundle-only ingestion & pristine host clones:** Never run `git` on the host inside an agent-writable `.git` directory. Export `git bundle` (`50 MB` cap, `2 MB`/blob, `100 MB` unpacked), fetch into a pristine host clone with `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `core.hooksPath=/dev/null`, `core.fsmonitor=false`, `fetch.fsckObjects=true`, `core.symlinks=false`, `protocol.allow=never`, `protocol.file.allow=always`, verify `merge-base --is-ancestor`, reject `.gitmodules`, and validate `120000` symlinks.
2. **Safe host file reads (`os.OpenRoot` / `git cat-file`):** Read checked-out repo files exclusively via `git cat-file` or Go's `os.OpenRoot` (`RESOLVE_BENEATH`).
3. **Host-held credentials (`GIT_ASKPASS` & `llmproxy`):** Pass GitHub installation tokens solely via ephemeral `GIT_ASKPASS` (never `argv` or `.git/config`). Keep LLM provider keys on the host in `internal/llmproxy` behind dual `--internal` (`enable_icc=false`) bridges (`factory_writer_net` `10.200.28.1:18080`, `factory_untrusted_net` `10.200.29.1:18080`) with path-normalized endpoint and per-run model allowlists.
4. **Trust-partitioned caches & `regproxy`:** Mount Phase-1 script-disabled `GOMODCACHE` `:ro` and seed ephemeral `GOCACHE` from a `:ro` baseline. Keep `regproxy` (`10.200.28.1:18081`, Slice 4+) `GET`/`HEAD`-only, strictly on `factory_writer_net`, default-off for Writers, with `max_unknown_404_per_run` (`404`/`410`) circuit breaker. Run Tier-0 strictly `--network=none` on `:ro` pristine clone.
5. **`>= write` & TOCTOU defense:** Fail closed on `visibility: public` until `allow_public_repos: true` (`6.3a`–`6.3b`). Require `permission >= write` (reject Triage) for `factory:ready`, `factory:review`, `factory:allow-gate-change`, `factory:allow-new-deps`, and `/factory` commands. Lock `(title + body)` hash (and paginated GraphQL `userContentEdits`/`renamed`/`pushedDate` in `6.3a`).
6. **Protected paths & section-guarded manifests:** Hard-fail edits to `quality.protected_paths` (`.github/**`, `.golangci.*`, `.arch-lint.yml`, `factory.yml`, `AGENTS.md`, `skills/**`, `Makefile`, `Dockerfile*`, etc.) and guarded manifest sections (`go.mod` `replace`/`exclude`/`tool`/`toolchain`, `package.json` `scripts`/`engines`/`overrides`, `pyproject.toml`, `Cargo.toml`) without `factory:allow-gate-change`. Mount linter configs `:ro` from `{{base_sha}}`.
7. **Secret redaction:** Pipe all logs, streams, and comments through `pkg/secretclassifier` (`NewRedactingWriter` sliding-window buffer) before disk, Postgres, or GitHub.

## Anti-Patterns ("Never Do X Because Y")

- **Never invoke `git` on the host in an agent-writable `.git` dir** because poisoned `.git/config` (`core.fsmonitor`, `core.hooksPath`, `diff.external`, `filter.*`) grants host RCE.
- **Never use `os.ReadFile` on untrusted repo paths** because agent-crafted symlinks can leak host files into LLM prompts; use `os.OpenRoot` or `git cat-file`.
- **Never pass API keys or GitHub tokens in container env, `argv`, or `.git/config`** because prompt-injected agents can read `/proc/1/environ` and process args.
- **Never treat GitHub `Triage` role as authorized or trust `labeled` events without `pushedDate`/edit checks on public repos** because Triage users can apply labels and authors can edit titles/force-push post-label.

## Enforcement

- **Reviewer Security lens, `factoryd doctor`, `gosec`, offline Semgrep (`--metrics=off`), and Tier-0 Steps 1–4.**
