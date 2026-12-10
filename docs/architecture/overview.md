# Architecture Overview & Layering

This document defines the repository structure, compile-time and CI dependency boundaries, runtime topology, Postgres schema/role isolation, and system-wide invariants for `agentic-software-factory`.

## 1. Repository & Package Layering (`Tier 2 → Tier 1 → Tier 0`)

Go enforces acyclic package imports at compile time and encapsulation via `internal/`. Tier-1 adapters and Tier-2 services live under `internal/` so the module exposes no unintended public Go API; only pure, zero-I/O Tier-0 domain libraries live under `pkg/`. Architectural rules are enforced by `golangci-lint` (`depguard` + `forbidigo`) and `go-arch-lint` (with `depguard` as the primary import policy).

```text
agentic-software-factory/
├── cmd/
│   ├── factoryd/              # Tier 2: Combined local daemon (Factory + Review + Ingress + Proxies + Ops)
│   └── reviewctl/             # Tier 2: Standalone stateless CLI for Review, Risk Scoring, Evals & Calibration
├── internal/
│   ├── factory/               # Tier 2: Orchestrator, lanes, Tier-0/0.5 gate, intake, stacked PRs (DB: factory.*)
│   ├── reviewservice/         # Tier 2: PR Review & Risk service for Path A (external) & Path B (factory) (DB: review.*)
│   ├── ingress/               # Tier 2: Single ingress owner (3-stream ETag poller + HMAC webhook dedup) (DB: ops.*)
│   ├── ops/                   # Tier 2: /api/ops/*, /metrics, BudgetPort, OpsStatePort, audit log (DB: ops.*)
│   ├── agentruntime/          # Tier 1: AgentExecutionPort, Docker/runsc sandbox, OpenCode & ACP adapters, regproxy
│   ├── codeintel/             # Tier 1: Pure go/parser+go/ast RepoMap, co-change & ADR/symbol extractor via os.OpenRoot & git cat-file (no go/packages)
│   ├── forge/                 # Tier 1: GitForgePort, WorkTrackerPort, AlertSourcePort, CodeQualityPort + GitHub & FakeForge
│   ├── durable/               # Tier 1: River (pgx/v5) + run_steps wrapper, goose migrations, TTL semaphore, redacted ArtifactStore
│   └── llmproxy/              # Tier 1: Embedded TCP --internal LLM credential proxy, 4-bucket meter & LLMCompletionPort
├── pkg/
│   ├── core/                  # Tier 0 (Pure): State machine, dispatch gates, port interfaces (BudgetPort, OpsStatePort, LLMCompletionPort, MetricsReaders), schemas, intake, metrics
│   ├── reviewengine/          # Tier 0 (Pure): ReviewServicePort, change_risk scorer, Multi-Lens+Critic specs, Verdict schema
│   ├── agentspecs/            # Tier 0 (Pure): Prompt ranking, token budgeting, untrusted fencing, static-prefix rendering
│   └── secretclassifier/      # Tier 0 (Pure): Secret regex/entropy patterns, hash allowlists & sliding-window redactor
├── skills/                    # Portable SKILL.md library (checked-in synced copies in .agents/skills/, verified by CI diff — no symlinks)
├── docs/
│   ├── architecture/          # Living current-state docs (revised in place, never append-only)
│   └── decisions/             # MADR ADRs (0001..0008; explicitly challengeable during planning)
├── .github/
│   ├── ISSUE_TEMPLATE/        # Structured GitHub Issue Forms (feature.yml, task.yml)
│   └── workflows/             # CI: golangci-lint (depguard/forbidigo/gosec), go-arch-lint, deadcode, govulncheck, gremlins, Semgrep, CodeQL
├── .golangci.yml              # Architectural depguard/forbidigo rules, complexity caps, security/error linters
├── .arch-lint.yml             # go-arch-lint component & tier rules
└── docker-compose.yml         # Local Postgres (3 DML runtime roles/schemas + migrator_role) + optional MinIO
```

### Layer Dependency Rules (Enforced by `depguard`, `go-arch-lint` & `forbidigo`)

| Tier | Packages | May Import | Forbidden Imports & Calls |
| --- | --- | --- | --- |
| **Tier 0 (Pure Domain)** | `pkg/core`, `pkg/reviewengine`, `pkg/agentspecs`, `pkg/secretclassifier` | Go stdlib pure subset (`fmt`, `strings`, `regexp`, `encoding/json`, `slices`, etc.), `yaml.v3`, other Tier 0 packages (acyclic). Deterministic `Clock` and `IDGen` injected via interfaces. | `database/sql`, `pgx`, `net/http`, `os`, `os/exec`, `math/rand`, `time.Now` (banned via `forbidigo`), `github.com/riverqueue/river*`, `internal/*` |
| **Tier 1 (Adapters & Ports)** | `internal/agentruntime`, `internal/codeintel`, `internal/forge`, `internal/durable`, `internal/llmproxy` | Tier 0 packages, external SDKs relevant to that adapter's single concern | `cmd/*`, Tier-2 `internal/{factory,reviewservice,ingress,ops}`, sibling Tier-1 packages except via explicit Go interfaces |
| **Tier 2 (Services & Entrypoints)** | `internal/factory`, `internal/reviewservice`, `internal/ingress`, `internal/ops`, `cmd/*` | Tier 1 and Tier 0 packages | `internal/factory` ↔ `internal/reviewservice` direct imports; cross-service calls must flow through Go port interfaces wired in `cmd/factoryd` |

### Cross-Service Go Port Seams (Wired in `cmd/factoryd`)
- **`pkg/reviewengine.ReviewServicePort`:** Implemented by `internal/reviewservice`, consumed by `internal/factory`. Enables zero-rewrite extraction of `reviewservice` into a remote HTTP/gRPC service.
- **`pkg/core.LLMCompletionPort`:** Thin structured-output JSON completion interface implemented by `internal/llmproxy` and wired into `internal/reviewservice` (single-shot lenses & Critic) and `internal/factory` (`$0.05` Pre-Write Triage), avoiding Docker/OpenCode startup for single-shot JSON calls and emitting provider-aware prompt-cache directives (Anthropic `cache_control`, OpenAI `prompt_cache_key`, Gemini implicit caching).
- **`BudgetPort` (`pkg/core`):** Implemented by `internal/ops` against `ops.budget_ledger` (partitioned by `pool: factory | review_external` plus global ceiling).
- **`OpsStatePort` (`pkg/core`):** Implemented by `internal/ops`, exposing daemon state (`running | paused | draining`) via in-memory atomic snapshot + Postgres `LISTEN/NOTIFY`.
- **`FactoryMetricsReader` / `ReviewMetricsReader` (`pkg/core`):** Read-only Go query ports implemented by `internal/factory` and `internal/reviewservice` and wired into `internal/ops` for `/api/ops/status`, `/api/ops/calibration-export`, and North-Star Economics dashboards.

## 2. Runtime Topology (Single WSL/Linux Daemon, Strict Isolation)

```mermaid
flowchart TB
    subgraph GitHub["GitHub (Public Repos)"]
        GH_API["REST / GraphQL API<br/>(3-Stream Static-URL ETag, Batched GraphQL)"]
        GH_WH["Optional Webhooks<br/>(HMAC-SHA256)"]
    end

    subgraph Host["Linux / WSL2 (native dockerd systemd): cmd/factoryd"]
        INGRESS["Single Ingress Owner<br/>(internal/ingress: 3-Stream Poller + Webhook Dedup)"]
        OPS["Ops Control Plane<br/>/api/ops/* & /metrics & BudgetPort<br/>(internal/ops)"]
        LLMPROXY["Embedded Host LLM Proxy<br/>(internal/llmproxy: dual --internal enable_icc=false<br/>10.200.28.1:18080 & 10.200.29.1:18080)"]
        REGPROXY["Host GET-Only Registry Proxy (Slice 4+)<br/>(internal/agentruntime/regproxy: factory_writer_net only<br/>10.200.28.1:18081, 404/410 breaker)"]
        CODEINTEL["RepoMap & Pure-AST Extractor<br/>(internal/codeintel: os.OpenRoot / git cat-file)"]

        subgraph Services["Schema- & Port-Isolated Services"]
            FAC["Factory Orchestrator<br/>(internal/factory)"]
            REV["Review & Risk Service<br/>(internal/reviewservice)"]
        end

        DURABLE["River (pgx/v5) Episodes, Periodic Jobs & TTL Semaphore<br/>(internal/durable)"]
        RUNTIME["AgentExecutionPort & Bundle Ingest<br/>(internal/agentruntime)"]
        FORGE["Split Forge Ports<br/>(internal/forge)"]
        ARCHIVE["Redacted ArtifactStore<br/>(internal/durable/archive)"]
    end

    subgraph Containers["Ephemeral Hardened Sandboxes"]
        DEPS["Phase 1: Script-Disabled Dep Fetch<br/>(go mod download / GOCACHE snapshot; npm/pip Slice 4+)"]
        W_BOX["Phase 2: Writer Sandbox<br/>(factory_writer_net, :ro pkg+GOCACHE seed, auto_fixers -> git bundle)"]
        T0_BOX["Phase 2: Tier-0 / Tier-0.5 Container<br/>(--network=none, :ro pristine clone, base-SHA configs, :ro pkg+GOCACHE)"]
        R_BOX["Phase 2: Reviewer / Intake Sandbox<br/>(factory_untrusted_net, :ro mount + tmpfs, deny-default, zero regproxy)"]
    end

    subgraph Storage["Local Persistence"]
        PG[("PostgreSQL (migrator_role + 3 DML Roles)<br/>factory.* (incl. river & run_steps) | review.* (incl. river) | ops.*")]
        PKGCACHE[("Per-Repo :ro Package & GOCACHE Snapshot Volumes")]
        FS[("Pristine Host Clones & Redacted Archive FS")]
    end

    GH_API <-->|"If-None-Match / 304"| INGRESS
    GH_WH --> INGRESS
    INGRESS -->|"DomainEvent"| FAC
    INGRESS -->|"DomainEvent"| REV
    FAC -->|"ReviewServicePort (Local Pre-Push)"| REV
    FAC -->|"BudgetPort / OpsStatePort"| OPS
    REV -->|"BudgetPort / OpsStatePort"| OPS
    FAC --> DURABLE
    REV --> DURABLE
    DURABLE --> PG
    INGRESS -.->|"ops_role"| PG
    FAC -.->|"factory_role"| PG
    REV -.->|"review_role"| PG
    OPS -.->|"ops_role"| PG
    RUNTIME --> DEPS
    DEPS --> PKGCACHE
    PKGCACHE -->|":ro"| W_BOX
    PKGCACHE -->|":ro"| T0_BOX
    W_BOX <-->|"ephemeral token"| LLMPROXY
    W_BOX <-->|"GET-only deps"| REGPROXY
    R_BOX <-->|"ephemeral token"| LLMPROXY
    W_BOX -->|"git bundle"| RUNTIME
    RUNTIME -->|"hardened fetch + squash + os.OpenRoot"| FS
    CODEINTEL -->|"os.OpenRoot / git cat-file"| FS
    FAC --> FORGE
    REV --> FORGE
    FORGE -->|"host push after Review converges"| GH_API
    RUNTIME --> ARCHIVE
    ARCHIVE --> FS
```

### Standalone CLI Topology (`cmd/reviewctl`)
`cmd/reviewctl` wires `pkg/reviewengine`, `pkg/agentspecs`, `internal/reviewservice`, `internal/codeintel`, `internal/agentruntime`, `internal/forge`, and an **in-process ephemeral `internal/llmproxy`** (backed by an in-memory `BudgetPort`) into the stateless `ReviewOrchestrator` **without requiring PostgreSQL or River**. It also hosts `reviewctl eval` (golden replay) and `reviewctl calibrate`.

## 3. Core System Invariants

1. **Strict layer isolation:** `Tier 2 → Tier 1 → Tier 0` only; Tier 0 (`pkg/*`) has zero I/O imports and injects `Clock`/`IDGen`.
2. **Mechanical 3-schema & port isolation:** Separate PostgreSQL DML-only runtime roles (`factory_role`, `review_role`, `ops_role`) with schema-scoped `GRANT`s plus a dedicated `migrator_role` for `factoryd migrate`; `factory` commits `factory.tasks`, `factory.task_claims`, and `river.InsertTx` in one atomic `factory_role` transaction (and `reviewservice` commits `review.pr_reviews` + `review.river_*` in `review_role`); cross-service calls flow solely through Go port interfaces.
3. **Deterministic Tier-0/Tier-0.5 gate & local review before host push:** Free analyzers, hybrid `owning_paths` enforcement, and local multi-lens internal review run on the pristine host clone **before** any host `git push` or public PR creation (only `needs_attention` pushes a Draft PR for human takeover). `auto_fixers` run in an isolated `--network=none` scratch formatter container *after* host bundle/protected-path validation (with formatter configs mounted `:ro` from `{{base_sha}}`; non-zero syntax errors skip formatting and fall through to Tier-0 `verify`), so Tier-0 mounts the pristine host clone strictly `:ro`.
4. **Host-held forge credentials & hardened `git bundle` ingestion:** GitHub keys/tokens never enter containers. The host never runs `git` in an agent-writable `.git` directory; containers export a `git bundle` (auto-committing dirty trees) fetched into a pristine host clone with `fsckObjects=true`, `core.symlinks=false`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ASKPASS` for installation tokens (never argv/`.git/config`), optional SSH/GPG commit signing, and ancestry verification. All host reads use `git cat-file` or `os.OpenRoot` (`RESOLVE_BENEATH`). Host pushes protect collaborator commits via `last_pushed_sha` + `git push --force-with-lease`.
5. **Trust-partitioned caches (Go-first Slices 0–3):** Immutable Go package caches (`GOMODCACHE` in Slices 0–3; `npm/_cacache`/wheelhouse in Slice 4+) and a trusted `:ro` `GOCACHE` baseline snapshot (`-race` stdlib) are populated by script-disabled Phase 1 fetchers; Phase 2 build caches (`GOCACHE`, `node_modules`) are ephemeral per-run (`tmpfs`/seeded copy/overlay).
6. **Mandatory dual `--internal` (`enable_icc=false`) host LLM & Slice 4+ GET-only registry proxies:** Requires native Linux or WSL2 with native `dockerd` (systemd). Real provider keys stay in `internal/llmproxy` (single-provider-capable default; auto cross-family Critic when a 2nd provider is configured) on `factory_writer_net` (`10.200.28.1:18080`) and `factory_untrusted_net` (`10.200.29.1:18080`), reconciled on startup before binding; containers receive ephemeral bearer tokens. `internal/agentruntime/regproxy` (`10.200.28.1:18081`, Slice 4+) is attached strictly to `factory_writer_net`, uses token-in-path routing + npm/PyPI URL rewriting, defaults to off for general Writers (requiring `factory:allow-new-deps` or prefix allowlists, scoped to target package for Dependabot, with a 404/410 exfiltration circuit breaker); Tier-0 containers run strictly `--network=none`.
7. **Mechanical read-only isolation per adapter:** Read-only lanes combine `:ro` workspace + `tmpfs` caches, headless `deny`-default adapter permissions (zero `ask` rules), and host mirror ref checks.
8. **Private-first enrollment guard, base-SHA gate & `>= write` TOCTOU defense:** `factoryd` fails closed on `visibility: public` repos until `github.allow_public_repos: true` is enabled after the Public-Repo Hardening milestone (`6.3a`–`6.3b`). `/factory.yml` comes from the default/base branch; linter configs mount from `{{base_sha}}`; `permission >= write` is required (rejecting Triage role) for `factory:ready`, `factory:review`, `factory:allow-gate-change`, `factory:allow-new-deps`, and `/factory` commands; `(title + body)` snapshots are locked (with paginated GraphQL `userContentEdits`/`renamed`/`pushedDate` fail-closed locks in `6.3a`); `go.mod` (`package.json`/`pyproject.toml`/`Cargo.toml` in Slice 4+) is section-guarded against gate tampering.
9. **Secret-free sliding-window persistence:** All logs, streams, and comments pass through `pkg/secretclassifier` (hash allowlists + sliding-window buffer) before hitting disk, Postgres, or GitHub.
10. **Human merge authority:** The factory never auto-merges PRs into protected branches.

## 4. Toolchain & Quality Guardrails (Self-Repository)

- **Go 1.27** (`latest two supported releases` policy; toolchain compatibility verified in Task `0.1`) with local PostgreSQL via `docker-compose.yml`.
- **`.golangci.yml` & `.arch-lint.yml`:** `depguard` (primary import policy), `go-arch-lint`, `forbidigo` (banning `time.Now`/`rand`/`os` in Tier 0), `gosec`, `errcheck`, `errorlint`, `exhaustive`, `bodyclose`, `unparam`, `gocyclo ≤ 12`.
- **CI & local `Makefile`:** `golangci-lint`, `go-arch-lint`, official Go `deadcode`, `govulncheck`, `gremlins` scoped to **Tier-0 pure packages** (with `mutation_timeout`, `mutation_min_mutants`, and zero-Go-diff skip), offline pinned Semgrep OSS (`--metrics=off`), and GitHub CodeQL.
- **Pre-commit secret scanning:** Powered by `pkg/secretclassifier`.

## 5. Portable Agent Skills (`skills/` + `.agents/skills/`)

Authored in the open `SKILL.md` (`agentskills.io`) format with progressive disclosure and optional `applies_to_tiers` / `applies_to_lanes` frontmatter (filtered deterministically by `pkg/agentspecs` so rules never degrade mismatched model tiers). Security and consistency skills wire directly into the Reviewer's Security and Docs/ADR lenses:

| Skill | Responsibility | Enforced By |
| --- | --- | --- |
| `docs-in-place-hygiene` | Revise architecture docs and ADRs in place; remove stale decisions rather than keeping superseded ADRs/history (retain historical data only for measuring improvements/eval baselines); forbid append-only clutter. | Reviewer Docs & ADR Freshness lens |
| `challenge-adrs-and-rules` | Interrogate existing ADRs and rules whenever requirements shift; confirm alignment or revise/replace the ADR in place with trade-offs. | Planning & Architecture review |
| `refactor-single-owner` | Designate one owning package per concern, move shared logic there, delete duplicates, and rewire all callers. | `deadcode`, `depguard`, Architecture lens |
| `slice-single-concern-tasks` | Decompose capabilities into single-concern Tasks (`1 Task = 1 focused PR`) with `blocked by` links and verify commands. | Task contract validator |
| `sandbox-and-public-repo-security` | STRIDE checklist: bundle-only ingestion, `os.OpenRoot`, `:ro` pkg+GOCACHE seed, `:ro` Tier-0, `>= write` permission, TOCTOU `(title+body)`/`pushedDate` fail-closed locks, section-guarded manifests, dual `--internal` `enable_icc=false` bridges, `regproxy` 404 breaker, `--network=none` Tier-0. | Reviewer Security lens |
| `go-tier-purity-and-testing` | Tier-0 zero-I/O purity, `Clock`/`IDGen` injection, `internal/codeintel` split, fakes-over-mocks (`FakeForge`/`FakeAgentAdapter`), table-driven & contract tests. | `forbidigo`, `depguard`, CI |
| `durable-workflow-safety` | Short execution-bounded River (`pgx/v5`) episodes, atomic `InsertTx`, `run_steps` checkpoints, `claim_epoch` CAS, leaf-step TTL semaphores, re-entrant `awaitCompletion`, `SupportsReattach`, kill-9 safety. | Durable runtime review & chaos tests |
| `github-api-resilience` | 3-stream static-URL ETag/`304`, high-water `updated_at` pagination, write throttler, App vs. PAT fallback, `422` line fallback. | Forge & Ingress tests |
| `prompt-cache-and-eval-design` | Static-prefix layout, Anthropic `cache_control`/OpenAI `prompt_cache_key`, cache-primer 5s fallback, untrusted fencing, `$0` grounding (`os.OpenRoot`), Red-to-Green, `TrajectoryWatchdog`, `reviewctl eval` non-regression, Writer Test-First + `factory-check` inner loop. | Golden tests & `reviewctl eval` |
