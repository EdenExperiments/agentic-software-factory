# Domain Model, Daemon Config, `/factory.yml` & Workflow Lifecycle

This document specifies the host daemon configuration (`factoryd.yaml`), the per-repository `/factory.yml` configuration schema, the Task issue contract and collaborator slash commands, the exhaustive workflow state machine and transition table, the 10-step fail-closed TOCTOU-safe dispatch gate, the 3-class error taxonomy, and `direct` (default) vs. opt-in `stacked` branching.

## 1. Host Daemon Configuration (`factoryd.yaml`)

`factoryd.yaml` lives on the Linux/WSL host and is the **single source of truth** for enrolled repositories, global hard ceilings, model-alias mappings, 4-bucket pricing, and sandbox allowlists. Daemon-level hard ceilings strictly override `/factory.yml` (a repository config can only lower limits, never raise them).

```yaml
version: 1

data_dir: "/var/lib/factoryd"      # Must be on native Linux ext4 (never WSL /mnt/c)

postgres:
  migrator_url_env: "FACTORYD_MIGRATOR_DSN" # Role: migrator_role (DDL + River schema migrations via `factoryd migrate`)
  factory_url_env: "FACTORYD_FACTORY_DSN"   # Role: factory_role (DML only at runtime)
  review_url_env: "FACTORYD_REVIEW_DSN"     # Role: review_role (DML only at runtime)
  ops_url_env: "FACTORYD_OPS_DSN"           # Role: ops_role (DML only at runtime)

github:
  auth_mode: app                   # app required for live repos; pat restricted to dry_run / dev
  app_id: 123456
  private_key_path: "/etc/factoryd/github-app.pem" # Host secret: 0600 permissions; daemon env vars via systemd EnvironmentFile (0600)
  allow_public_repos: false        # Fail-closed on visibility: public repos until Public-Repo Hardening (Tasks 6.3a-6.3b) is enabled
  commit_signing:
    enabled: false                 # Optional host SSH/GPG bot commit signing (off by default)
    format: "ssh"                  # ssh | gpg
    key_path: ""
  webhook:
    enabled: false
    listen_addr: "127.0.0.1:8081"
    secret_env: "FACTORYD_WEBHOOK_SECRET"

ops:
  listen_addr: "127.0.0.1:8080"    # Loopback-only Ops API & UI
  bearer_token_env: "FACTORYD_OPS_TOKEN" # Optional for loopback; required for non-loopback

llm_proxy:
  # Requires native Linux or WSL2 with native dockerd (systemd); Docker Desktop VM sockets are unsupported (checked by factoryd doctor)
  # Dual isolated Docker --internal TCP bridges, both reconciled on startup with enable_icc=false before binding
  writer_subnet: "10.200.28.0/24"
  writer_listen_addr: "10.200.28.1:18080"
  writer_docker_network: "factory_writer_net"
  untrusted_subnet: "10.200.29.0/24"
  untrusted_listen_addr: "10.200.29.1:18080"
  untrusted_docker_network: "factory_untrusted_net"
  allowed_endpoints:
    - "/v1/messages"
    - "/v1/chat/completions"
    - "/v1/responses"
    - "/v1beta/models/{model}:generateContent"
    - "/v1beta/models/{model}:streamGenerateContent"
  providers:
    # Single-provider-capable default: API key env vars are only required for providers referenced by enabled model aliases
    anthropic:
      base_url: "https://api.anthropic.com"
      api_key_env: "ANTHROPIC_API_KEY"
    openai:
      base_url: "https://api.openai.com/v1"
      api_key_env: "OPENAI_API_KEY"
    google:
      base_url: "https://generativelanguage.googleapis.com"
      api_key_env: "GEMINI_API_KEY"

registry_proxy:
  # Slice 4+ (Task 4.2b): Host GET-only allowlisted package proxy bound ONLY on factory_writer_net (never on factory_untrusted_net)
  writer_listen_addr: "10.200.28.1:18081"
  writer_default_enabled: false    # Default OFF for Writers unless factory:allow-new-deps or allowed_dep_prefixes
  require_per_run_token: true
  max_unknown_404_per_run: 5       # Circuit breaker (counts 404/410/unexpected 4xx) against vanity-import exfiltration
  allowed_upstreams:
    - "https://proxy.golang.org"
    - "https://sum.golang.org"
    - "https://registry.npmjs.org"
    - "https://pypi.org"
    - "https://files.pythonhosted.org"

models:
  aliases:
    frontier: "anthropic/claude-opus-4-6"
    standard: "anthropic/claude-sonnet-4-6"
    fast: "anthropic/claude-haiku-4-5"
    critic_alt: "openai/gpt-5.2"   # Optional: falls back to standard (same_family: true) in single-provider mode; auto cross-family Critic when a 2nd provider is configured
    gemini_fast: "google/gemini-2.5-flash"
  # Primary 4-bucket pricing calculator (USD per 1M tokens; direct APIs return tokens, not USD; reloadable via SIGHUP or pricing_file)
  pricing_file: ""
  pricing_usd_per_1m:
    "anthropic/claude-opus-4-6":   { input: 15.00, output: 75.00, cache_read: 1.50, cache_write: 18.75 }
    "anthropic/claude-sonnet-4-6": { input:  3.00, output: 15.00, cache_read: 0.30, cache_write:  3.75 }
    "anthropic/claude-haiku-4-5":  { input:  0.80, output:  4.00, cache_read: 0.08, cache_write:  1.00 }
    "openai/gpt-5.2":              { input:  2.50, output: 10.00, cache_read: 0.625, cache_write: 0.00 }
    "google/gemini-2.5-flash":     { input:  0.15, output:  0.60, cache_read: 0.0375, cache_write: 0.00 }

budgets:
  global_max_cost_usd_per_day: 50.00
  default_repo_max_cost_usd_per_day: 25.00
  default_max_cost_usd_per_task:   # Risk-tiered defaults (high also covers frontier-routed/escalated tasks; clamped by daemon ceiling)
    low: 2.00
    medium: 5.00
    high: 12.00
  default_external_pr_max_cost_usd_per_day: 10.00
  default_external_pr_max_reviews_per_hour: 10
  reservation_ttl: "30m"           # Orphaned budget holds auto-expire if daemon crashes

concurrency:
  # Conservative workstation defaults (opt-in 2+ per repo when host RAM permits, verified by factoryd doctor)
  max_active_containers: 2
  per_repo_max_active: 1
  # Canonical 8-lane concurrency caps (unified across factoryd.yaml, /factory.yml, River queues; llm_direct lanes do not consume container slots)
  lanes:
    writer: 1
    reviewer: 2
    pr_review: 1
    critic: 2
    intake: 1
    revise: 1
    ci_fix: 1
    rebase: 1

sandbox:
  writer_runtime: "docker"         # docker (runc) | rootless | runsc
  path_a_runtime: "runsc"          # gVisor (runsc) or rootless required for untrusted Path A public PRs (Task 6.3b)
  allowed_image_prefixes:
    - "ghcr.io/your-org/factory-sandbox-"
  require_digest_pinning: true

retention:
  artifacts_ttl: "720h"            # 30 days
  clones_ttl: "24h"
  sessions_ttl: "168h"             # OpenCode session volumes (skips active_episode & needs_human_input)
  river_jobs_ttl: "720h"
  unused_cache_volumes_ttl: "168h"

notifications:
  webhooks: []                     # Optional ntfy / Slack / Discord (failed, needs_attention, 80% budget, paused)

enrolled_repos:
  - owner: "your-org"
    name: "your-repo"
    enabled: true
    max_cost_usd_per_day: 25.00
    active_poll_interval: "10s"    # Adaptive polling when tasks/PRs are active
    idle_poll_interval: "45s"      # Idle repo polling interval
```

## 2. Per-Repository Configuration (`/factory.yml`)

### Policy Authority & Loading Rules
- **Source of truth:** Always fetched from the repository's **default branch** (`HEAD`) for Factory workflows, or from the **PR base branch** for non-factory PR review. Never loaded from an untrusted PR head branch.
- **Absent file:** Valid — falls back to conservative defaults (`branching.mode: direct`, `intake.dependabot.enabled: false`).
- **Malformed or unknown-field YAML:** **Fail closed** (`KnownFields(true)`). Dispatch halts and the factory posts one actionable validation comment on the triggering issue (deduplicated per commit SHA).

### Complete `/factory.yml` Schema Reference

```yaml
version: 1

branching:
  mode: direct                     # direct (default) | stacked (opt-in Task 5.3b)
  auto_rebase_clean: true          # Host $0 auto-rebase + Tier-0 re-run when default branch advances (aborts safely if remote HEAD != last_pushed_sha)

issue_contract:
  mode: form                       # form (default through Slices 0-3 & dogfooding) | strict | lightweight (opt-in Task 3.2c+)
  required_sections:
    - summary
    - scope_owning_paths
    - acceptance_criteria
    - verification
    - out_of_scope
  allowed_change_labels:
    - "change:feat"
    - "change:fix"
    - "change:chore"
    - "change:refactor"
    - "change:test"
    - "change:docs"

sandbox:
  # Must be @sha256 digest-pinned and match daemon sandbox.allowed_image_prefixes
  image: "ghcr.io/your-org/factory-sandbox-go@sha256:0000000000000000000000000000000000000000000000000000000000000000"
  network_mode: "proxy_only"       # proxy_only | none
  cpu_limit: "2.0"
  memory_limit: "4g"
  setup_commands: []               # Executed ONLY in Phase 1 against trusted default-branch lockfiles
  allow_new_deps: false            # Default OFF for Writers unless factory:allow-new-deps or allowed_dep_prefixes
  allowed_dep_prefixes: []         # Optional module/package prefixes permitted in regproxy for Writers

execution:
  default_adapter: opencode        # opencode | acp | antigravity
  default_model: standard          # Alias mapped in factoryd.yaml
  dry_run: false                   # Simulates via FakeForge without mutating GitHub
  pre_write_triage:
    enabled: true                  # $0.05 1-shot LLMCompletionPort check for medium+ risk tasks
    risk_floor: medium
    model: fast
  model_routing:                   # Bidirectional deterministic complexity routing
    enabled: true
    trivial_docs_deps: fast        # change:docs, Dependabot bumps, single-file trivial fixes
    standard: standard             # Default implementation tasks (escalates to frontier on retry)
    high_risk_security: frontier   # Security paths, multi-package refactors, high change_risk
  # Unified 8-lane configuration (llm_direct = LLMCompletionPort without container startup; reviewer/pr_review use llm_direct for single-shot lenses and opencode only for medium+ deep-trace)
  lanes:
    writer:    { adapter: opencode,   model: standard,   timeout: "15m" }
    reviewer:  { adapter: opencode,   model: standard,   timeout: "8m" }
    pr_review: { adapter: opencode,   model: standard,   timeout: "8m" }
    critic:    { adapter: llm_direct, model: critic_alt, timeout: "5m" }
    intake:    { adapter: opencode,   model: fast,       timeout: "5m" }
    revise:    { adapter: opencode,   model: standard,   timeout: "10m" }
    ci_fix:    { adapter: opencode,   model: standard,   timeout: "10m" }
    rebase:    { adapter: opencode,   model: fast,       timeout: "5m" }
  max_ci_fix_retries: 2
  max_rebase_retries: 1
  max_revise_rounds: 3
  revise_trigger_on_changes_requested: true
  revise_comment_debounce: "2m"
  trajectory_watchdog:
    enabled: true
    max_identical_check_failures: 3
    max_zero_edit_token_ratio: 0.50
    escalate_model_once: true
  budgets:
    max_cost_usd_per_task: 5.00    # Accepts scalar or tiered { low, medium, high }; clamped by factoryd.yaml hard ceilings
    max_cost_usd_per_day: 25.00
    max_tokens_per_run: 500000

quality:
  auto_detect: true                # Auto-detects language pack (Go-first in Slices 0-3; node | python | rust | generic added in Slice 4+)
  language_pack: "go"              # Optional override; skips Go-only tools on non-Go repos
  owning_paths_enforcement: advisory # advisory | strict (modifying another active claim's locked paths always hard-fails; unlocked out-of-scope edits escalate to Architecture lens + PR Body under advisory)
  auto_fixers:
    enabled: true
    commands: ["gofmt -w ."]       # Runs ONLY in isolated --network=none scratch formatter container after bundle/protected_paths checks (configs :ro from base_sha); non-zero syntax errors skip formatting and fall through to Tier-0 verify
  max_tier0_retries: 2
  max_files_changed: 25            # Blast-radius circuit breaker
  max_diff_lines: 1500
  disallow_binary_files: true
  protected_paths:                 # Merged with built-in defaults (.github/**, .golangci.*, .arch-lint.yml, .go-arch-lint.yml, .gremlins.yaml, .semgrep*, factory.yml, AGENTS.md, skills/**, .agents/skills/**, Makefile, Dockerfile*, .gitmodules, .gitattributes, .pre-commit*, go.work, go.work.sum, .npmrc, .yarnrc*, pip.conf, .cargo/config.toml, .env*, **/build.rs, setup.py, conftest.py, eslint.config.*, jest.config.*, vitest.config.*, tsconfig.json, ruff.toml, .ruff.toml)
    - "deploy/**"
  guarded_manifests:               # Deterministic section-level guards (package.json scripts/engines/overrides/resolutions/pnpm/packageManager/bin, pyproject.toml [build-system]/[tool.*], go.mod replace/exclude/tool/toolchain, Cargo.toml [patch.*]/build) unless factory:allow-gate-change
    enabled: true
  commands:
    verify: "go test ./..."
    race_flake: "go test -race -shuffle=on -count=2 {{changed_pkgs}}"
    lint: "golangci-lint run --new-from-rev={{base_sha}}"
    dead_code: "deadcode ./..."
    sast: "semgrep --config /opt/semgrep-rules --metrics=off --sarif {{changed_files}}"
    mutation: "gremlins unleash --diff {{base_sha}}"
  red_to_green_on_fix: true        # $0 regression-test reproduction check on change:fix tasks
  mutation_min_efficacy: 75        # 0 disables; runs on Tier-0 pure packages for medium+ risk
  mutation_min_mutants: 5
  mutation_timeout: "120s"
  diff_coverage_min: 0             # Advisory by default (0 disables hard fail)
  disallow_test_weakening: true    # Allows Factory-Test-Change: <reason> trailer (escalates to Test Integrity lens)
  code_quality:
    provider: github               # github | semgrep | sonarqube | none

review:
  enabled: true
  send_back:
    level: high                    # low | medium | high | critical (deterministic decision threshold)
  max_rounds: 3                    # 0..5
  skip_llm_on_low_risk: false
  external_prs:                    # Path A (non-factory PRs)
    enabled: true
    trust_policy: collaborators_only # collaborators_only | label_opt_in | all_public
    opt_in_label: "factory:review" # Verified via GraphQL PullRequestCommit.pushedDate fail-closed (+ webhook head.sha capture)
    run_tier0_tests: false         # Default OFF on untrusted Path A PRs; opt-in requires path_a_runtime (runsc/rootless) + --network=none + :ro worktree
    max_reviews_per_hour: 10
    max_cost_usd_per_day: 10.00
  concerns:                        # Repo-specific domain concerns (only raise severity, never lower)
    - name: "auth-and-permissions"
      paths: ["internal/auth/**", "pkg/policy/**"]
      min_severity: high

intake:
  dependabot:
    enabled: false
    min_severity: high             # low | medium | high | critical
    grouping: manifest             # ecosystem | manifest | package | window
    debounce_window: "15m"
    auto_dispatch: false
    dependency_only_guard: true

co_author:
  enabled: true
  format: noreply                  # noreply | public_or_noreply

skills:
  include: []                      # Loaded from default branch only; optional SKILL.md frontmatter (applies_to_tiers, applies_to_lanes) filtered in pkg/agentspecs
  exclude: []
  calibrate:
    extractor_model: frontier      # Decoupled from target lane executor for SkillOpt diff proposals
```

## 3. Task Issue Contract, Owning Paths & Collaborator Slash Commands

Issues are authored using structured GitHub Issue Forms (`.github/ISSUE_TEMPLATE/feature.yml` and `task.yml`):
- **Task Issue:** Single-concern deliverable (`1 Task = 1 focused PR`) with optional native GitHub **`blocked by`** dependencies.
- **Required Change Label:** Exactly one label from `issue_contract.allowed_change_labels` (`change:feat`, `change:fix`, etc.), determining the branch prefix `<change-type>/<task-num>-<slug>`.
- **Contract Modes:**
  - **`strict` / `form` (default through Slices 0–3 & dogfooding):** Requires all 5 sections below (Summary / Goal, `owning_paths[]`, numbered `AC-1..N`, Verification Command, Out of Scope).
  - **`lightweight` (opt-in Task `3.2c+`):** Allows a collaborator to file a concise natural-language issue + `change:*` label + `factory:ready`. `$0.05` Pre-Write Triage backed by `internal/codeintel` RepoMap synthesizes `owning_paths[]`, `AC-1..N`, and `verify`: proceeding straight to `writing` on `low` risk, or pausing in `needs_human_input` for explicit `/factory approve` human approval on `medium+` risk. (Invalid `/factory.yml`: `issue_contract.mode: lightweight` with `pre_write_triage.enabled: false` fails closed.)
- **Collaborator `>= write` Permission Rule:** GitHub's **Triage** role can apply labels without repository write access. Therefore, all trusted-actor checks (`factory:ready`, `factory:review`, `factory:allow-gate-change`, `factory:allow-new-deps`, `change:*` label changes, `CHANGES_REQUESTED` / debounced PR comments triggering `revise`, and `/factory` slash commands) **strictly require `permission >= write`** (`write`, `maintain`, or `admin`).
- **Collaborator Slash Commands:** Core lifecycle commands (`/factory approve`, `/factory retry`, `/factory stop`) ship in **Slice 3 (Task `3.2b`)** before `3.2c` / Dogfooding Gate (`3.5c`); PR review/rebase commands (`/factory review [<sha>]`, `/factory rebase`) ship in **Slice 5 (Task `5.1`)**.
  - `/factory review [<sha>]`: triggers Path A review; if `<sha>` is omitted on untrusted PRs, enforces the same fail-closed GraphQL `pushedDate <= comment.created_at` check (prompting `/factory review <head_sha>` if `null` or post-comment).
  - `/factory retry`: valid from `failed`, `cancelled`, or `needs_attention`; clears hold labels, resets retry counters, re-applies `factory:ready` if removed, and enters `queued` via the 10-step Dispatch Gate.
  - `/factory stop`: valid from `queued`, `blocked`, `needs_human_input`, or any active state; transitions to `cancelled`, removes `factory:ready` / `factory:needs-clarification` / `factory:in-progress`, and reconciles budget/leases.
  - `/factory rebase`: valid from `ready_for_review` or `needs_attention`; clears `factory:needs-attention` and re-applies `factory:ready` if in `needs_attention`, and binds `--force-with-lease` to the PR's current `head.sha` observed when the `>= write` collaborator issued `/factory rebase` (not stale `last_pushed_sha`).
  - `/factory approve`: valid from `needs_human_input` in `lightweight` mode; locks `synthesized_spec_json` + `triage_approved_snapshot_hash` so `queued` proceeds straight to `writing` without re-triaging (unless the issue was edited).

## 4. Exhaustive Workflow State Machine (`pkg/core/workflow`)

Implemented as an exhaustive table-driven transition matrix `(State, Event) → (NextState, Action | Reject)`, linted with `exhaustive`. `factory.tasks` persists the durable multi-day lifecycle state (including `origin_lane` so `tier0_gate` and `send_back` route retries and pushes back to the originating lane: `writer | revise | ci_fix | rebase | auto_rebase`). **River (`pgx/v5`) episodes run strictly as short execution-bounded episodes** (minutes) and terminate cleanly when entering human waits (`blocked`, `needs_human_input`, `ready_for_review`, `needs_attention`, `failed`, `cancelled`, `completed`). Resuming from any wait increments `claim_epoch` (`e{epoch+1}`) and launches a fresh River episode. Every `factory.tasks` state update and `ops.budget_ledger` settlement enforces `claim_epoch` optimistic CAS.

### Label Ownership & Resume Semantics
- `factory:in-progress`: applied on `queued --> active_episode`, removed on **any** exit from `active_episode`.
- `factory:ready-for-review`: applied on entering `ready_for_review`, removed on `ready_for_review --> queued`, `awaiting_ready`, or `completed`.
- `factory:needs-clarification`: applied on entering `needs_human_input`, removed on `needs_human_input --> queued` or `cancelled`.
- `factory:needs-attention`: applied on entering `needs_attention`, removed on `needs_attention --> awaiting_ready` or `queued` (`/factory retry` or `/factory rebase`).
- `factory:ready`: removed on entering `failed`, `cancelled`, or `needs_attention` (so human triage or `/factory retry` cleanly re-applies it).
- `factory:paused`: optional human-managed hold label; blocks Step 4 dispatch until removed by a collaborator.
- **Resuming with Existing Open PR (`pr_number != NULL`):** When resuming from `needs_attention`, `failed`, or `cancelled` while the PR is still open on GitHub, the workspace fetches the PR's current `head.sha` as its starting commit (keeping `main`'s `base_sha` as the diff/Tier-0 base), appends commits to preserve any human triage commits, resets retry counters, and calls `markPullRequestReadyForReview` on convergence if `pr.draft == true`.
- **Dependabot Intake Flow:** Grouped alerts wait in `awaiting_ready` for `intake.dependabot.debounce_window` (`15m`), tagged with `factory:dependabot` + `change:chore` (default). If `auto_dispatch: true`, the Factory App applies `factory:ready` + `factory:auto-dispatched` to enter `queued` via the 10-step gate.

```mermaid
stateDiagram-v2
    [*] --> awaiting_ready
    awaiting_ready --> blocked: ready applied & unresolved blockers
    awaiting_ready --> queued: ready applied & 10-step gate passes
    blocked --> queued: blockers resolved & gate passes
    blocked --> awaiting_ready: ready removed
    blocked --> cancelled: /factory stop | issue closed
    queued --> awaiting_ready: ready removed before claim
    queued --> cancelled: /factory stop | issue closed
    queued --> pre_write_triage: capacity & budget reserved (pending_lane=writer)
    queued --> revising: capacity & budget reserved (pending_lane=revise)
    queued --> ci_fix: capacity & budget reserved (pending_lane=ci_fix)
    queued --> rebasing: capacity & budget reserved (pending_lane=rebase)
    queued --> tier0_gate: capacity & $0 reserved (pending_lane=auto_rebase, clean host rebase)
    queued --> rebasing: host auto_rebase hit merge conflicts

    state active_episode {
        pre_write_triage --> needs_human_input: AC ambiguous or lightweight medium+ approval → factory:needs-clarification (River episode ends)
        pre_write_triage --> queued: lightweight post-triage owning_paths overlap → persist synthesized_spec_json, release claim/budget/in-progress (River episode ends)
        pre_write_triage --> writing: triage passed (acquires post-triage owning_paths lock) or skipped (/factory approve)
        pre_write_triage --> failed: terminal_policy / budget breach
        pre_write_triage --> cancelling: /factory stop | label removed | issue closed
        writing --> tier0_gate: git bundle ingested into pristine clone (origin=writer)
        writing --> failed: terminal_policy / budget breach
        tier0_gate --> writing: deterministic_gate failure (origin=writer, retries left)
        tier0_gate --> revising: deterministic_gate failure (origin=revise, retries left)
        tier0_gate --> ci_fix: deterministic_gate failure (origin=ci_fix/auto_rebase, retries left)
        tier0_gate --> rebasing: deterministic_gate failure (origin=rebase, retries left)
        tier0_gate --> failed: retries exhausted (pr_number=NULL) or terminal_policy
        tier0_gate --> needs_attention: retries exhausted (open PR exists) → factory:needs-attention (River episode ends)
        tier0_gate --> reviewing: Tier-0/0.5 passed (origin=writer|revise, local pristine clone)
        tier0_gate --> ready_for_review: Tier-0 passed (origin=ci_fix append | rebase/auto_rebase --force-with-lease; if pending_revise or needs_retarget_rebase, routes to queued; River episode ends)
        tier0_gate --> needs_attention: auto_rebase --force-with-lease rejected (stale remote HEAD) → factory:needs-attention (River episode ends)
        reviewing --> send_back: deterministic verdict >= send_back.level & round < max_rounds
        reviewing --> failed: terminal_policy / budget breach
        send_back --> writing: origin=writer fresh session with ReviewVerdict JSON
        send_back --> revising: origin=revise fresh session with ReviewVerdict JSON
        send_back --> cancelling: /factory stop | label removed | issue closed
        reviewing --> ready_for_review: verdict approved → push (squash+Open PR if pr_number=NULL; append+undraft if pr_number!=NULL; if pending_revise or needs_retarget_rebase, routes to queued) (River episode ends)
        reviewing --> needs_attention: max_rounds or non-convergence → push Draft PR & factory:needs-attention (River episode ends)
        writing --> needs_human_input: agent ambiguity escalation → factory:needs-clarification (River episode ends)
        revising --> tier0_gate: bundle ingested (origin=revise)
        revising --> needs_attention: max_revise_rounds exhausted → factory:needs-attention (River episode ends)
        revising --> failed: terminal_policy / budget breach
        ci_fix --> tier0_gate: bundle ingested (origin=ci_fix)
        ci_fix --> needs_attention: max_ci_fix_retries exhausted → factory:needs-attention (River episode ends)
        ci_fix --> failed: terminal_policy / budget breach
        rebasing --> tier0_gate: bundle ingested (origin=rebase)
        rebasing --> needs_attention: max_rebase_retries exhausted → factory:needs-attention (River episode ends)
        rebasing --> failed: terminal_policy / budget breach
        writing --> cancelling: /factory stop | label removed | issue/PR closed
        tier0_gate --> cancelling: /factory stop | label removed | issue/PR closed
        reviewing --> cancelling: /factory stop | label removed | issue/PR closed
        revising --> cancelling: /factory stop | PR closed
        ci_fix --> cancelling: /factory stop | PR closed
        rebasing --> cancelling: /factory stop | PR closed
        cancelling --> cancelled: container stopped & reservation reconciled (River episode ends)
    }

    needs_human_input --> queued: collaborator >= write replies (or /factory approve in lightweight mode; clears needs-clarification, re-verifies snapshot hash, epoch+1, pending_lane=writer)
    needs_human_input --> cancelled: /factory stop | ready removed | issue closed
    ready_for_review --> queued: >= write CHANGES_REQUESTED / debounced comments / CI fail / rebase / auto_rebase (prioritizes revise/ci_fix over auto_rebase; clears ready-for-review, epoch+1, sets pending_lane)
    ready_for_review --> completed: human merges PR & issue closes
    ready_for_review --> awaiting_ready: pr_closed_unmerged (clears ready-for-review)
    failed --> awaiting_ready: human triages & re-applies ready
    failed --> queued: /factory retry (gate passes)
    cancelled --> awaiting_ready: human re-applies ready
    cancelled --> queued: /factory retry (gate passes)
    needs_attention --> awaiting_ready: human triages & re-applies ready
    needs_attention --> queued: /factory retry | /factory rebase (gate passes)
    completed --> [*]
```

## 5. Ordered 10-Step Fail-Closed Dispatch Gate

`pkg/core/workflow.EvaluateDispatchGate` executes in strict short-circuit order:
1. **Repo enrolled & visibility allowed:** Present and enabled in `factoryd.yaml`, and fails closed if the repository has `visibility: public` while `github.allow_public_repos: false` (until Public-Repo Hardening Tasks `6.3a`–`6.3b` are enabled).
2. **Daemon running:** `OpsStatePort.State() == Running` (not `paused` or `draining`).
3. **Budget available:** `BudgetPort` confirms both `factoryd.yaml` hard ceilings and repo caps allow an optimistic reservation (`min(risk_tiered_task_cap, lane_estimate)`).
4. **Ready label present:** Has `factory:ready` and no hold/terminal labels (`factory:in-progress`, `factory:ready-for-review`, `factory:needs-clarification`, `factory:needs-attention`, `factory:paused`).
5. **Task contract valid:** Parses cleanly under `issue_contract.mode` with exactly one valid `change:*` label and parsed `owning_paths` (empty `owning_paths` permitted only in `lightweight` mode, where `pre_write_triage` synthesizes them and acquires the `owning_paths` lock before `writing`).
6. **Blockers met:** All native GitHub `blocked by` dependencies closed/merged (in `branching.mode: stacked`, allows at most **one** open `blocked by` parent Task A if Task A is in `ready_for_review` with an open PR; multiple open blockers remain `blocked`).
7. **Conflict-aware `owning_paths` disjoint:** When `per_repo_max_active > 1`, acquires `pg_advisory_xact_lock(hashtext(repo))` and confirms `owning_paths` do not overlap any currently active `factory.task_claims.owning_paths` for the same repo via normalized prefix containment and glob-root intersection (otherwise remains `queued` until active claim finishes).
8. **`/factory.yml` valid:** Default-branch `/factory.yml` parsed with `KnownFields(true)` and zero errors; `sandbox.image` digest-pinned and in daemon allowlist; if `review.external_prs.run_tier0_tests: true`, `sandbox.path_a_runtime` must be `runsc` or `rootless` (fail closed if `docker`).
9. **Trusted `>= write` actor & TOCTOU `(title + body)` lock verified:** Issue Timeline confirms `factory:ready`, `change:*`, `factory:allow-gate-change`, and `factory:allow-new-deps` were applied by a user with **`permission >= write`** (explicitly rejecting Triage role) or Factory App; non-collaborator comments are stripped and `(title + body)` hash is locked into `issue-snapshot.json` (re-verified on every resume from `blocked` or `needs_human_input`). When `github.allow_public_repos: true` (Task `6.3a`), also requires either issue author `permission >= write` or paginated GraphQL `userContentEdits` + `renamed` timeline events confirming no non-write user edited title or body at or after `factory:ready` (`>= labeled.created_at` fails closed).
10. **Intake provenance verified:** If `factory:auto-dispatched` is present, confirms active `factory.intake_records` entry and `intake.dependabot.auto_dispatch == true`. (`factory:dependabot` / `factory.intake_records` independently enforce `dependency_only_guard` and scoped `regproxy` regardless of `auto_dispatch`.)

## 6. Deterministic 3-Class Error Taxonomy

| Error Class | Examples | Retry & Budget Behavior |
| --- | --- | --- |
| **`transient_infra`** | Docker daemon hiccup/OOM, GitHub `5xx`/`429`, LLM proxy `429`/`529`, network reset | Exponential backoff retry **without** consuming `max_tier0_retries` or failing the task. |
| **`deterministic_gate`** | Compile error, lint failure, test failure, `-race` flake, mutation efficacy below floor | Feeds structured redacted failure back to Writer (resuming OpenCode session) up to `quality.max_tier0_retries`. |
| **`terminal_policy`** | `protected_paths` violation, TOCTOU edit detected, budget cap exhausted, `.gitmodules`/symlink attack, binary file violation | **Zero retries** — halts episode immediately, releases reservation, labels/comments reason, notifies ops webhook. |

## 7. Branching Modes: `direct` (Default) & `stacked` (Opt-In Task 5.3b)

- **`direct` (Default):** Every Task cuts `<change-type>/<task-num>-<slug>` from `main`, runs Tier-0/0.5 and internal review locally, and opens a focused Ready PR targeting `main` once converged (recording `last_pushed_sha` in `factory.tasks`). Post-open `revise` and `ci_fix` lanes **append** clean commits on top of remote HEAD rather than force-pushing (preserving human collaborator commits and GitHub's "changes since last review" diff). When `main` advances, `$0` host auto-rebase updates clean branches using `git push --force-with-lease=refs/heads/<branch>:<last_pushed_sha>` and re-runs Tier-0 only (skipping full LLM review); if remote HEAD != `last_pushed_sha`, automatic force-push halts with a PR comment until a collaborator runs `/factory rebase`. Actual merge conflicts trigger the `rebase` lane.
- **`stacked` (Opt-In Task 5.3b):** When Task B has a single `blocked by` parent Task A that is in `ready_for_review` with an open PR in `direct` mode and `branching.mode: stacked`, Task B cuts from Task A's head branch and opens its PR targeting Task A's branch. Stacked children subscribe to parent PR events: if Task A's PR advances (`revise`/`ci_fix`/`auto_rebase_clean`), Task B triggers `$0` host auto-rebase onto Task A's new `last_pushed_sha`; if Task A's PR closes unmerged or enters `needs_attention`, Task B pauses in `blocked`. When Task A merges into `main`, the factory automatically retargets Task B's PR base to `main` and runs `$0` host auto-rebase (if Task B is mid-episode, it retargets the PR base immediately, sets `needs_retarget_rebase = true` without mutating in-flight `base_sha`, and queues `auto_rebase` on episode exit). *(Long-lived `feature/*` branches are deferred to Post-MVP Slice 7+.)*
