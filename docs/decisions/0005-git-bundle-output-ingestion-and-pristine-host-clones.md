# ADR-0005: Git Bundle Output Ingestion and Pristine Host Clones

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

In a host-controlled push architecture, the Writer edits files inside an ephemeral Docker container and the host inspects commits and pushes to GitHub. Running `git` on the host inside an agent-writable `.git` directory allows a prompt-injected agent to poison `.git/config` (`core.fsmonitor`, `core.hooksPath`, `diff.external`, `filter.*`, `core.sshCommand`) and execute arbitrary code on the host. Additionally, agents often leave dirty working trees at timeout, can tamper with `refs/factory/base` inside RW workspaces, or craft malicious symlinks, `.gitmodules`, or packfile bombs.

## Decision Drivers

- Completely eliminate host `git` execution inside agent-writable `.git` directories.
- Prevent dirty-tree work loss, `refs/factory/base` tampering, packfile bombs, `.gitmodules` injection, and symlink host-file leaks.
- Prevent author spoofing and deterministically normalize `Co-authored-by` trailers on the host.

## Decision

1. **Ban Host `git` in Agent-Writable Dirs & Keep Tier-0 `:ro`:** The host must **never** invoke `git` inside any workspace mounted read-write into an agent container, and Tier-0 containers mount the pristine host clone strictly **`:ro`** (checked-in synced copies in `.agents/skills/` avoid symlink friction under `core.symlinks=false`).
2. **Dirty-Tree Fallback, `git bundle` Export & Isolated `auto_fixers`:** The Writer container exit wrapper auto-stages/commits any uncommitted working-tree edits into a synthetic WIP commit (or exports a patch fallback), and runs `git bundle create /output/run.bundle refs/factory/base..HEAD`. Deterministic `auto_fixers` (`gofmt -w .`) run **only** in an isolated `--network=none` scratch formatter container on an ephemeral copy (`core.symlinks=false`, configs `:ro` from `{{base_sha}}`) *after* host bundle ingestion and symlink/`protected_paths` pre-checks, exporting a `git diff` patch / `git bundle` back to the pristine clone before final Tier-0 Steps 1–3; if `auto_fixers` exits non-zero (e.g., syntax error), the host skips formatting and falls through to Tier-0 `verify` so the Writer receives the exact compiler diagnostic.
3. **Hardened Host Verification & Fetch:** Host enforces a compressed bundle size cap (`50 MB`), pre-inspects pack object sizes under resource bounds (`RLIMIT_AS`, `RLIMIT_FSIZE`, timeout) for uncompressed single-blob (`2 MB`) and total unpacked (`100 MB`) caps, and fetches into a **pristine host-owned clone** using:
   `GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c fetch.fsckObjects=true -c transfer.fsckObjects=true -c core.symlinks=false -c gc.auto=0 -c protocol.allow=never -c protocol.file.allow=always fetch /output/run.bundle HEAD`
   Host verifies `git merge-base --is-ancestor <host_known_base_sha> FETCH_HEAD`, rejects `.gitmodules` additions (unless allowed), and validates all `120000` symlink entries via `git ls-tree`/`git cat-file` (rejecting escaping/absolute targets; host clone keeps `core.symlinks=false` while Tier-0 materializes its isolated `:ro` workspace with `core.symlinks=true` after validation).
4. **Deterministic Squash, Append, `GIT_ASKPASS` & `--force-with-lease`:** For initial pre-push PR creation (`pr_number == NULL`), the host squashes `base_sha..FETCH_HEAD` into a single clean commit, sets author/committer to the Factory Bot identity (with optional host SSH/GPG commit signing, off by default), preserves validated `Factory-Test-Change:` trailers, and appends `Co-authored-by:` via `git interpret-trailers`. Host `git fetch`/`git push` passes GitHub App installation tokens exclusively via ephemeral **`GIT_ASKPASS`** (never process `argv` or `.git/config`). Post-open `revise`/`ci_fix` lanes and resumed open PRs (`pr_number != NULL`) append commits on top of remote HEAD, and any force-push uses `git push --force-with-lease=refs/heads/<branch>:<last_pushed_sha>` (halting if remote HEAD diverged from `last_pushed_sha`).
5. **Mandatory Host Read Safety (`os.OpenRoot` / `git cat-file`):** All host-side reads of checked-out repo files (`internal/codeintel`, Grounding Verifier) must use `git cat-file` or Go's `os.OpenRoot` (`RESOLVE_BENEATH`).

## Alternatives Considered

- **Passing `-c core.hooksPath=/dev/null` on the agent-writable `.git` dir:** Does not block `core.fsmonitor`, `diff.external`, `filter.*`, or `core.sshCommand`.
- **Replaying individual agent commits:** Preserves multi-commit WIP history, whereas deterministic squashing produces cleaner single-concern PRs while keeping `Factory-Test-Change:` trailers intact.

## Consequences

- **Positive:** Eliminates `.git/config` host RCE and symlink host-file leaks, recovers dirty-tree agent work, prevents author spoofing, and eliminates wasted Writer retries for missed trailers.
- **Negative:** Adds a fast local bundle create + fsck fetch step per Writer run.

## Revisit Triggers

Revisit if individual multi-commit preservation per Task PR becomes required (switch step 4 from squash to commit-by-commit replay with per-commit trailer normalization).
