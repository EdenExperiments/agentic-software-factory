# Execution Runtime, Sandboxing & Security

This document defines `AgentExecutionPort` and `LLMCompletionPort`, fast `ext4` clones and trust-partitioned dependency caches, the host GET-only registry proxy, hardened `git bundle` pristine-clone ingestion, the TCP `--internal` LLM credential proxy, `internal/codeintel` RepoMap extraction, the ordered Tier-0/Tier-0.5 Gate, sliding-window secret redaction, and the public-repository threat model.

## 1. Execution Ports (`internal/agentruntime` & `internal/llmproxy`)

### `AgentExecutionPort` (`internal/agentruntime`)
```go
type AdapterCapabilities struct {
    SupportsStreaming bool
    SupportsReattach  bool // true for detached opencode serve; false for stdio AcpAdapter
    SupportsROPolicy  bool
}

type AgentExecutionPort interface {
    Submit(ctx context.Context, req RunRequest) (RunHandle, error)
    Stream(ctx context.Context, runID string) (<-chan StreamEvent, error)
    Status(ctx context.Context, runID string) (RunStatus, error)
    Cancel(ctx context.Context, runID string) error
    GetUsage(ctx context.Context, runID string) (UsageReport, error)
    Capabilities() AdapterCapabilities
    ListModels(ctx context.Context) ([]ModelInfo, error)
}
```
- **Canonical `run_id`:** `{repo}#{issue}:e{epoch}:r{round}:{lane}:a{attempt}` (seeds River job metadata, `factory.run_steps`, and container label `factory.run_id`).
- **Host-Side `$0` `TrajectoryWatchdog`:** Monitors `AgentExecutionPort.Stream` on the host; aborts doomed runs early when detecting `max_identical_check_failures` (3 identical `factory-check` failure hashes) or `max_zero_edit_token_ratio` (`>50%` **uncached** token burn `(input + cache_write + output) / max_tokens_per_run` or USD spend ratio with 0 file edits, after a minimum turn grace threshold), optionally escalating the model once (`standard → frontier` in a fresh session) or routing to `needs_human_input`.
- **Session Reuse Policy:**
  - **Tier-0 compile/lint retries:** Resume the OpenCode session by mounting a per-run host session-state volume (`<data_dir>/sessions/<run_scope>/`, where `run_scope = {repo}#{issue}:e{epoch}:r{round}:{lane}`, `XDG_DATA_HOME=/session`, constant `/workspace`) into the next Writer container, falling back cleanly to a fresh session if resume fails.
  - **Review send-backs (`round >= 2`) & `revise`:** Start a **fresh session** receiving only the current diff + structured `ReviewVerdict` JSON (or collaborator comments) to avoid context rot.

### `LLMCompletionPort` (`pkg/core`, implemented by `internal/llmproxy`)
For single-shot structured JSON calls (lightweight Review lenses, Critic deduplication, `$0.05` Pre-Write Ambiguity Triage) that do **not** require a Docker container or coding harness:
```go
type LLMCompletionPort interface {
    CompleteJSON(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}
```
- **Provider-Aware Prompt Caching:** `CompleteJSON` uses streaming SSE (`stream: true`) internally so `200 OK` headers arrive immediately after prefill. Emits a single Anthropic `cache_control: {"type": "ephemeral"}` breakpoint at the end of the shared `system` + canonical bundle in `messages[0]`, OpenAI `prompt_cache_key` (derived from `base_sha` + bundle hash), and relies on **Gemini implicit context caching** (automatic on `:generateContent`/`:streamGenerateContent` with `0` `cache_write` fee and no `/v1beta/cachedContents` exposure).

## 2. Workspaces, Trust-Partitioned Caches & Host Registry Proxy

### Fast WSL2 `ext4` Workspace Provisioning
`cp --reflink=auto` silently degrades to a slow full copy on WSL2 `ext4`, and `git clone --local` silently ignores `--depth`. Instead:
- The host maintains one bare mirror per repo (`<data_dir>/mirrors/<owner>/<repo>.git`) configured with `uploadpack.allowReachableSHA1InWant=true` and updated solely by the host.
- Both ephemeral container workspaces and pristine host clones are provisioned via `git init` + `git fetch --depth=1 file://<mirror_path> <base_sha>` + detached checkout, pinning `refs/factory/base` to `{{base_sha}}` and stripping `origin` remotes/credentials. For open-PR lanes (`pr_number != NULL` in `revise`, `ci_fix`, `rebase`, or resume), the host computes `dist = git rev-list --count base_sha..head_sha` (or `merge-base(old_base_sha, head_sha)..head_sha` for `rebase`) in the bare mirror and fetches `--depth=$((dist + 1))` so ancestry, `merge-base`, `--new-from-rev`, and `git bundle create` remain intact without full repo history. (Task `2.5a` verifies `git bundle create` + host fetch + `gremlins --diff {{base_sha}}` on a 1-commit shallow base.)

### Trust-Partitioned Dependency & Build Caches (Go-First Slices 0–3)
To prevent `GOCACHE` poisoning across untrusted PRs while allowing Writers and Dependabot tasks to resolve new/bumped packages safely:
1. **Immutable Package Cache (`GOMODCACHE`; `npm/_cacache`/wheelhouse in Slice 4+) — Mounted `:ro` in Phase 2:**
   - Populated strictly by **Phase 1 script-disabled fetchers** (`go mod download`, and in Slice 4+ `npm ci --ignore-scripts`, `pip download --only-binary=:all:`) against trusted default-branch lockfiles (and pre-fetched target versions for Dependabot).
   - `sandbox.setup_commands` execute **only** in trusted Phase 1 against default-branch lockfiles — never with network egress on untrusted Path A PRs.
   - Mounted **`:ro`** into all Phase 2 containers (Writer, Tier-0, Path A Reviewers).
2. **Seeded Ephemeral Build Cache (`GOCACHE`, `node_modules`):**
   - Phase 1 warms a trusted **`:ro` `GOCACHE` baseline snapshot** (including `CGO_ENABLED=1` `-race` stdlib) against the default branch.
   - Each Phase 2 run seeds an **ephemeral per-run** build cache (`tmpfs`/ext4 copy or `overlayfs` upperdir) from that `:ro` baseline snapshot. Phase 2 runs can never write poisoned `.a` object files into a shared cache.
3. **New/Bumped Dependencies (`internal/agentruntime/regproxy`, Slice 4+):**
   - Delivered in **Slice 4** (Task `4.2b`, alongside Dependabot intake). An embedded **host GET-only allowlisted registry caching proxy** listens **strictly** on `factory_writer_net` (`10.200.28.1:18081`, unreachable from `factory_untrusted_net`), allowing `GET`/`HEAD` solely to `proxy.golang.org`, `sum.golang.org`, `registry.npmjs.org`, `pypi.org`, and `files.pythonhosted.org` with checksum verification (blocking `POST`, arbitrary redirects, query strings, non-allowlisted headers, and all RFC1918/loopback IPs).
   - Uses **token-in-path routing** (`/t/<run_token>/{goproxy,sumdb,npm,pypi,pypifiles}/...`) via `GOPROXY`, `GOSUMDB="sum.golang.org http://10.200.28.1:18081/t/<run_token>/sumdb"` (exempting `/latest` and `/tile/` from module-prefix checks), `npm_config_registry` (preserving `%2f` via `EscapedPath()` for `@scope%2fpkg`), and `PIP_INDEX_URL` (PEP 503 normalization `[-_.]+` → `-`, tracking exact rewritten `files.pythonhosted.org` paths), rewriting `dist.tarball` (npm JSON) and `href` (PyPI Simple HTML/JSON, preserving `#sha256=...`) in-flight to proxy URLs. Normalizes Go module prefixes with `module.EscapePath` (`!`-encoding).
   - **Default OFF for general Writers** (`sandbox.allow_new_deps: false`) unless `factory:allow-new-deps` (`>= write`) or `/factory.yml` `allowed_dep_prefixes` is present; for **Dependabot tasks** (`factory:dependabot` / `factory.intake_records`), per-run token/path allowlists are scoped strictly to the alert's ecosystem and target package.
   - Enforces a `max_unknown_404_per_run` (default `5`, counting distinct unknown module/package roots returning `404`/`410`/unexpected `4xx`—exempting Go parent-module `@v/list`/`@latest` probes under allowlisted prefixes) circuit breaker (`terminal_policy` on trip, verified in Public-Repo Hardening Task `6.3a`) to defeat `proxy.golang.org` vanity-import exfiltration, never promotes Writer-fetched npm/PyPI artifacts into the shared default-branch cache, and pairs with a **Phase 1b checksum-verified lockfile sync** (normalizing proxy URLs back to upstream and rejecting any non-allowlisted `resolved` URLs or missing `integrity`/`--require-hashes`) before `--network=none` Tier-0.

## 3. Hardened `git bundle` Ingestion, Pristine Clone & Symlink Defense

1. **Dirty-Tree Auto-Commit Wrapper & Isolated `auto_fixers`:** Inside the Writer container, the exit wrapper checks `git status --porcelain` and auto-stages/commits any uncommitted working-tree edits into a synthetic WIP commit (or exports a diff patch fallback) before running `git bundle create /output/run.bundle refs/factory/base..HEAD`. Deterministic `auto_fixers` (`gofmt -w .`) run **only** in an isolated `--network=none` scratch formatter container on an ephemeral copy (`core.symlinks=false`, configs `:ro` from `{{base_sha}}`) *after* host bundle ingestion and symlink/`protected_paths` pre-checks, exporting a `git diff` patch / `git bundle` back to the pristine clone—and Tier-0 Steps 1–3 (`diff sanity`, `protected_paths`/`guarded_manifests`, `dependency_only_guard`) run on the final post-formatter pristine tree. If `auto_fixers` exits non-zero (e.g., syntax error), the host skips formatting and falls through to Tier-0 `verify` so the Writer receives the exact compiler diagnostic.
2. **Hardened Host Bundle Verification & Fetch:** The host **never** runs `git` in an agent-writable directory. It enforces a compressed bundle size cap (`50 MB`), pre-inspects pack object sizes under resource bounds (`RLIMIT_AS`, `RLIMIT_FSIZE`, timeout) to enforce uncompressed single-blob (`2 MB`) and total unpacked (`100 MB`) caps against decompression bombs, and fetches into a **pristine host-owned clone**:
   ```text
   GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
     git -c core.hooksPath=/dev/null -c core.fsmonitor=false \
         -c fetch.fsckObjects=true -c transfer.fsckObjects=true \
         -c core.symlinks=false -c gc.auto=0 \
         -c protocol.allow=never -c protocol.file.allow=always \
         fetch /output/run.bundle HEAD
   ```
3. **Ancestry, Submodule & Symlink Checks:** Host verifies `git merge-base --is-ancestor <host_known_base_sha> FETCH_HEAD`, rejects `.gitmodules` additions (unless explicitly allowed), and validates all `120000` symlink tree entries via `git ls-tree`/`git cat-file` (rejecting escaping or absolute targets as `terminal_policy`; host clone keeps `core.symlinks=false`, while Tier-0 materializes its isolated `:ro` workspace with `core.symlinks=true` after validation so legitimate in-repo symlinks still work).
4. **Deterministic Squash, Append, `GIT_ASKPASS` & `--force-with-lease`:** For initial pre-push PR creation, the host squashes `base_sha..FETCH_HEAD` into a single clean commit, sets author/committer to the Factory Bot identity (with optional host SSH/GPG commit signing, off by default), preserves validated `Factory-Test-Change:` trailers, and appends `Co-authored-by: <Name> <<id>+<login>@users.noreply.github.com>` via `git interpret-trailers` (skipped for auto-dispatched intake). Host `git fetch`/`git push` passes GitHub App installation tokens exclusively via ephemeral **`GIT_ASKPASS`** (never process `argv` or `.git/config`). Post-open `revise`/`ci_fix` lanes append clean commits on top of remote HEAD, and any force-push (`auto_rebase_clean`/`rebase`) uses `git push --force-with-lease=refs/heads/<branch>:<last_pushed_sha>`.
5. **Mandatory Host File-Read Safety:** All host-side file reads on checked-out trees (`internal/codeintel`, Grounding Verifier) must use `git cat-file` or Go's **`os.OpenRoot`** (`RESOLVE_BENEATH`) so agent-created symlinks can never leak host secrets into prompts.

### Container Hardening
- **Host Runtime Prerequisite:** Requires **native Linux or WSL2 with native `dockerd` (systemd)** so `factoryd` shares the host network namespace with Docker bridge gateways (Docker Desktop for Windows VM sockets are unsupported and rejected by `factoryd doctor`).
- Non-root `--user $(id -u):$(id -g)` matching host `factoryd` UID/GID (`0755`/`0644` on `:ro` caches), `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--read-only` rootfs + `tmpfs` (`/tmp:rw,nosuid,nodev,size=...` without `noexec` so `go test` executes, `HOME`, `GOCACHE`), `--pids-limit`, `--storage-opt` gated behind `xfs`+`pquota` capability check (off on WSL2 `ext4`), digest-pinned `@sha256:...` images validated against `factoryd.yaml`.
- **Runtime Tiering:** `runc` (`docker`) for trusted Writers; **gVisor (`runsc`)** or rootless Docker/Podman for untrusted Path A public PRs (gated in Public-Repo Hardening Task `6.3b`, benchmarked on WSL2).

## 4. Embedded Host LLM Proxy & `opencode serve` Transport (`internal/llmproxy`)

- **Dual `--internal` Bridge Transport (`enable_icc=false`):** Requires native Linux or WSL2 with native `dockerd` (systemd). Two Docker `--internal` bridges are reconciled on startup with `-o com.docker.network.bridge.enable_icc=false` (blocking container-to-container lateral movement) *before* binding host proxies to the inspected gateway IPs: `factory_writer_net` (`10.200.28.1:18080` `llmproxy` + `10.200.28.1:18081` `regproxy`) and `factory_untrusted_net` (`10.200.29.1:18080` `llmproxy` only, zero `regproxy`). Standard Anthropic/OpenAI/Google SDKs (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`) dial `http://host:port` natively without UDS `runsc` Gofer quirks.
- **`opencode serve` Channel:** Runs inside rootful (`runc`/`runsc`) containers bound to `0.0.0.0:<port>` protected by a per-run generated `OPENCODE_SERVER_PASSWORD`; `launchAgent` probes `GET /global/health` before `Submit`, and the host dials `<container_bridge_ip>:<port>` directly (sibling containers are isolated by `enable_icc=false`; `rootless` Docker/Podman uses `AcpAdapter` over `stdio`). `internal/llmproxy` (host-side) is the sole authoritative source for `GetUsage` and budget enforcement.
- **Proxy Security & Metering:**
  - **Single-provider-capable default:** API key env vars are only required for providers referenced by enabled model aliases (`same_family: true` in PR Receipts when single-provider; cross-family Critic enables automatically when a 2nd provider is configured).
  - Strict path-normalized endpoint allowlist (`/v1/messages`, `/v1/chat/completions`, `/v1/responses`, and anchored `^/v1beta/models/([a-zA-Z0-9._-]+):(generateContent|streamGenerateContent)$`), rejecting `..`, `//`, and encoded `%2e`/`%2f` traversal payloads.
  - Strict **per-run model allowlist** (prevents an `intake` container from calling `frontier`).
  - Synchronous pre-flight budget check + per-run concurrency limit (`403` `budget_exhausted` on exhaustion, never `429` which SDKs auto-retry; mid-stream breach emits a provider SSE `error` event and triggers `AgentExecutionPort.Cancel`). Uses `FlushInterval: -1` with `Unwrap()`/`Flush()` on metering `ResponseWriter`s for real-time SSE.
  - 4-bucket token/USD metering (`input`, `output`, `cache_read`, `cache_write`) using reloadable `models.pricing_usd_per_1m`: normalizes `uncached_input` per provider (`OpenAI/Gemini: input - cache_read`; `Anthropic: input`) to prevent double-charging `cache_read`; injects `stream_options: {"include_usage": true}` **only** on `/v1/chat/completions` when `stream == true`; parses both `response.completed` and `response.incomplete` on `/v1/responses`; adds Gemini `thoughtsTokenCount` into output billing (without double-counting OpenAI/Anthropic `output_tokens`); and on mid-stream aborts captures `message_start` usage when present and estimates output from decoded text-delta `bytes/4` (never raw SSE JSON framing).
  - `cmd/reviewctl` embeds an in-process ephemeral `llmproxy` backed by an in-memory `BudgetPort`.

### Execution Adapters & RO Defense-in-Depth
- **`OpenCodeAdapter` (`internal/agentruntime/opencode`):** `SupportsReattach: true`; generates headless `opencode.json` with **zero `ask` rules** (`allow`/`deny` only).
- **`AcpAdapter` (`internal/agentruntime/acp`):** JSON-RPC 2.0 NDJSON over `stdio` (`docker run -i`, no `-t`, `bufio.Reader` >=16 MB, `SupportsReattach: false`); responds to `session/request_permission` denying `edit`/`delete`/`move`/`execute` in `LaneReadOnly`.
- **RO Defense-in-Depth:** `:ro` workspace + `tmpfs` `HOME`/`TMPDIR`/`GOCACHE`, adapter `deny`-default, and host bare-mirror ref check.

## 5. `internal/codeintel` RepoMap, `$0.05` Pre-Write Triage & Writer Inner Loop

- **Tier-1 `internal/codeintel` → Tier-0 `pkg/agentspecs`:** `internal/codeintel` reads the pristine base-SHA tree via `os.OpenRoot`/`git cat-file` using **pure `go/parser` + `go/ast` with `go/build/constraint` filtering** (strictly banning `go/packages`, `go list`, `go generate`, and toolchain `os/exec` on the host; non-Go repos use directory/manifest summaries in MVP). It extracts `$0` git-history context from the host bare mirror (top-5 co-changed files ≥30% over last 200 commits for `owning_paths` + 1–2 concise recent commit idiom examples, capped at ~500 tokens), `AGENTS.md`, touched-package ADRs, directory layout, exported Go symbols, package-level importers (`ast.ImportSpec`) and syntactic package-qualified `pkg.Symbol` call sites (best-effort; no interface/method type resolution), test fixtures, and exact scoped test command into pure structs. `pkg/agentspecs` remains 100% pure: ranking, token-budgeting, untrusted fencing, deterministic `SKILL.md` filtering by optional `applies_to_tiers` / `applies_to_lanes` frontmatter, tier-aware prompt density (lean declarative constraints + blacklists for `frontier` lanes; tighter procedural Test-First + `factory-check` scaffolding for `fast`/`standard` Writer lanes), static-prefix prompt rendering, and prompt hash in `manifest.json`.
- **`$0.05` Pre-Write Ambiguity Triage & Spec Enrichment (`LLMCompletionPort`):** On `medium+` risk tasks (or `issue_contract.mode: lightweight`), runs a 1-shot check against the Task Context Pack before spinning up a Writer container: routes contradictory/vague Acceptance Criteria straight to `needs_human_input`, predicts touched paths for conflict-aware scheduling, and in `lightweight` mode synthesizes `owning_paths[]`/`AC-1..N`/`verify` (acquiring the post-triage `owning_paths` lock and proceeding on `low` risk, or pausing for explicit `/factory approve` human approval on `medium+` risk).
- **Writer Inner Loop:** Prompts instruct a **Test-First → Implement → `factory-check`** workflow inside the container (exposing a thin `factory-check` wrapper running local tests/lint on touched packages and emitting compact, token-budgeted summaries `<= 150` lines grouped by package) so first-pass Tier-0 success exceeds 90%. On Writer retry resumes, the host injects a compact 1-line remaining budget/retry/time meter (e.g., `Remaining: 2 retries | $3.40 | 11m`) alongside `TrajectoryWatchdog`.

## 6. Ordered Short-Circuiting Tier-0 & Tier-0.5 Gate (`--network=none`)

Runs inside `--network=none` containers mounting the pristine host clone strictly **`:ro`** **before** internal review or host push. *(Path A Policy: untrusted external PRs do NOT execute arbitrary PR `verify`/test code by default — static/SARIF + LLM lenses only; if opted in via `run_tier0_tests: true`, Path A Tier-0 MUST use `sandbox.path_a_runtime` (`runsc`/rootless) + `--network=none` + `:ro` worktree.)*
1. **Diff sanity, blast-radius & hybrid `owning_paths` enforcement:** Non-empty diff, `<= max_files_changed` (25), `<= max_diff_lines` (1500), `disallow_binary_files`, no `.gitmodules`/escaping symlinks. Hard-fails (`deterministic_gate`) if the Writer modified paths overlapping another active claim's `owning_paths` on the same repo; soft-flags unlocked out-of-scope edits (escalating to the Architecture lens + adding a 2-Minute PR Body callout under `owning_paths_enforcement: advisory`, or hard-failing under `strict`).
2. **`quality.protected_paths` & Section-Guarded Manifests:** Hard-fails if `.github/**`, `.golangci.*`, `.arch-lint.yml`, `.go-arch-lint.yml`, `.gremlins.yaml`, `.semgrep*`, `factory.yml`, `AGENTS.md`, `skills/**`, `.agents/skills/**`, `Makefile`, `Dockerfile*`, `.gitmodules`, `.gitattributes`, `.pre-commit*`, `go.work`, `go.work.sum`, `.npmrc`, `.yarnrc*`, `pip.conf`, `.cargo/config.toml`, `.env*`, `**/build.rs`, `setup.py`, `conftest.py`, `eslint.config.*`, `jest.config.*`, `vitest.config.*`, `tsconfig.json`, `ruff.toml`, `.ruff.toml`, or repo-listed paths are modified without collaborator-applied `factory:allow-gate-change`. Separately runs deterministic **section guards** on `package.json` (`scripts`, `engines`, `overrides`, `resolutions`, `pnpm`, `packageManager`, `bin`), `pyproject.toml` (`[build-system]`, `[tool.*]` outside dependency tables), `go.mod` (`replace`, `exclude`, `tool`, `toolchain` via `golang.org/x/mod/modfile`, plus `GOWORK=off` in Tier-0 Go commands), and `Cargo.toml` (`[patch.*]`, `package.build`) so Dependabot/dependency edits succeed while gate tampering is blocked unless `factory:allow-gate-change` is present.
3. **Dependabot dependency-only guard:** For Dependabot intake tasks (`factory:dependabot` / `factory.intake_records`), hard-fails if any file outside recognized manifests/lockfiles changed.
4. **Clean-format assertion, base-SHA linter configs & suppression check:** Asserts formatting is clean (`gofmt -l`, since `auto_fixers` already ran in the isolated scratch formatter), mounts `.golangci.*`/`.arch-lint.yml` from `{{base_sha}}` `:ro`, runs diff-scoped `golangci-lint run --new-from-rev={{base_sha}}`, and flags new `//nolint`, `#nosec`, `eslint-disable`, `nosemgrep`, `//go:build ignore`/`false`/`!...`, `noqa`, `# ruff: noqa`, `@ts-ignore`, `@ts-expect-error`, `@ts-nocheck`, or `#[allow(...)]` directives.
5. **Repo tests, Tier-0.5 flake/race & `$0` Red-to-Green (`change:fix`):** Runs `verify` + `go test -race -shuffle=on -count=2 {{changed_pkgs}}` (+ optional advisory diff-line coverage). On `change:fix` tasks with `red_to_green_on_fix: true`, applies modified/added `*_test.go` hunks onto `base_sha`: compile-checks with `go test -c` first (marking new-helper compile errors advisory), bounces in Tier-0 at `$0` if the test already passes on `base_sha`, and awards a "Verified Red→Green Reproduction" badge if it fails assertions on `base_sha` and passes on `HEAD`.
6. **Dead-code & Offline Pinned SAST:** `deadcode` + diff-scoped `semgrep --config /opt/semgrep-rules --metrics=off --sarif {{changed_files}}`.
7. **Tier-0-scoped Mutation Testing:** `gremlins unleash --diff {{base_sha}}` on **Tier-0 pure packages** for `medium+` risk (`>= mutation_min_mutants`, `mutation_timeout`).
8. **Test-weakening guard:** Flags deleted/skipped assertions (`t.Skip`, `.skip`) and, on `change:fix` tasks, modifications to existing test assertions; commits with `Factory-Test-Change: <reason>` pass Tier-0 but force the Test Integrity lens and add a human-visible PR callout.

### Multi-Language `quality.auto_detect` Packs (Go-First Slices 0–3)
When `quality.auto_detect: true`, the gate selects the matching language pack (`go` in Slices 0–3; `node`, `python`, `rust`, `generic` added in Slice 4+ when enrolling those repos) from repo root markers (`go.mod`, `package.json`, `pyproject.toml`, `Cargo.toml`) and cleanly skips Go-only tools (`deadcode`, `gremlins`) on non-Go repositories.

## 7. Secret Redaction (`pkg/secretclassifier`), Threat Model & GitHub App Manifest

- **`pkg/secretclassifier`:** Regex + bounded entropy with **lockfile/git-metadata-scoped hash allowlists** (`go.sum`, lockfiles, git commit/diff headers), per-run exact-match literal registration (`OPENCODE_SERVER_PASSWORD`, ephemeral `llmproxy`/`regproxy` tokens), a pre-push Tier-0 scan of `base_sha..FETCH_HEAD` diff hunks/commit messages/trailers, and a **sliding-window overlap buffer** in `NewRedactingWriter` so secrets split across chunk boundaries are scrubbed to `[REDACTED:<rule>]`.
- **Threat Mitigations Summary (Private-First Baseline vs. Gated Public-Repo Hardening `6.3a`–`6.3b`):**
  - *Slices 0–3 Private/Trusted Baseline:* `factoryd` fails closed on `visibility: public` repos (`github.allow_public_repos: false`). Enforces bundle-only ingestion + `os.OpenRoot` + `GIT_ASKPASS` + `:ro` Tier-0; `:ro` package cache + Phase-1 seeded `:ro` `GOCACHE` snapshot; no `workflows` App perm + `protected_paths` + section-guarded `go.mod` + hybrid `owning_paths`; `permission >= write` + `(title + body)` snapshot hash; dual `--internal` `enable_icc=false` bridges + `--network=none` Tier-0 + endpoint/model allowlists on `internal/llmproxy`; `last_pushed_sha` + `--force-with-lease`; `neutral` LLM Check Runs.
  - *Gated Public-Repo Hardening (`6.3a`–`6.3b`, unlocks `allow_public_repos: true`):* Paginated GraphQL `userContentEdits` + `renamed` + `PullRequestCommit.commit.pushedDate` fail-closed locks, `regproxy` `max_unknown_404_per_run` exfiltration breaker, and `runsc`/rootless Path A sandbox isolation + dual untrusted bridge enforcement.
- **Least-Privilege GitHub App Manifest:** RW `contents`, `pull_requests`, `issues`, `checks`, `statuses`; R `metadata`, `dependabot_alerts`, `security_events`; **NO `workflows`, NO `administration`, NO `secrets`**.
