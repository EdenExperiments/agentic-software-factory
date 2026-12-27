# Architecture Overview & Layering

This document defines the repository structure, compile-time and CI dependency boundaries, runtime topology, Postgres schema/role isolation, and system-wide invariants for `agentic-software-factory`.

## 1. Repository & Package Layering (`Tier 2 → Tier 1 → Tier 0`)

Go enforces acyclic package imports at compile time and encapsulation via `internal/`. Tier-1 adapters and Tier-2 services live under `internal/` so the module exposes no unintended public Go API; only pure, zero-I/O Tier-0 domain libraries live under `pkg/`. Architectural rules are enforced by `golangci-lint` (`depguard` + `forbidigo`) and `go-arch-lint` (with `depguard` as the primary import policy).

```text
agentic-software-factory/
├── cmd/
│   ├── factoryd/              # Tier 2: Combined daemon + CLI onboarding/ops (init, config validate, doctor, migrate, status, pause, drain, resume, tasks)
│   └── reviewctl/             # Tier 2: Standalone stateless CLI for Review, Risk Scoring, Evals, Calibration & offline Receipt Verification (verify)
├── internal/
│   ├── factory/               # Tier 2: Orchestrator, per-lane adapter router, Tier-0/0.5 gate, intake, stacked PRs (DB: factory.*)
│   ├── reviewservice/         # Tier 2: PR Review & Risk service for Path A (external) & Path B (factory) (DB: review.*)
│   ├── ingress/               # Tier 2: Single ingress owner (per-repo 3+1 ETag poller + HMAC webhook dedup) (DB: ops.*)
│   ├── ops/                   # Tier 2: Host/Origin + Bearer hardened /api/ops/*, /metrics, BudgetPort, OpsStatePort, audit log (DB: ops.*)
│   ├── agentruntime/          # Tier 1: AgentExecutionPort, SandboxProvider, Docker/runsc sandbox, OpenCode/ACP/Claude/Codex adapters, test-service sidecars, regproxy
│   ├── codeintel/             # Tier 1: Pure go/parser+go/ast RepoMap, AST file-size ratchet, cel-go policy eval, co-change & ADR/symbol extractor via os.OpenRoot & git cat-file (no go/packages)
│   ├── forge/                 # Tier 1: GitForgePort, WorkTrackerPort, AlertSourcePort, CodeQualityPort + GitHub (per-repo App installation lookup) & FakeForge
│   ├── durable/               # Tier 1: River (pgx/v5) + CAS-referenced run_steps wrapper, goose migrations, TTL semaphore, redacted ArtifactStore
│   └── llmproxy/              # Tier 1: Wire-protocol host LLM credential proxy (anthropic/openai_chat/openai_responses/google), 4-bucket meter & LLMCompletionPort
├── pkg/
│   ├── core/                  # Tier 0 (Pure): State machine, taint/dispatch gates, port interfaces, schemas, intake, metrics, evidence (Ed25519/DSSE/in-toto v1), routing (Pareto cross-vendor selector)
│   ├── reviewengine/          # Tier 0 (Pure): ReviewServicePort, change_risk scorer, Multi-Lens+Critic specs, 4-tier Verdict schema
│   ├── agentspecs/            # Tier 0 (Pure): Prompt ranking, 0/1 Knapsack lossless Context Receipts, token budgeting, untrusted fencing, static-prefix rendering
│   └── secretclassifier/      # Tier 0 (Pure): Secret regex/entropy patterns, hash allowlists & sliding-window redactor
├── skills/                    # Portable SKILL.md library (checked-in synced copies in .agents/skills/, verified by CI diff — no symlinks)
├── docs/
│   ├── architecture/          # Living current-state docs (revised in place, never append-only)
│   └── decisions/             # MADR ADRs (0001..0009; explicitly challengeable during planning)
├── deploy/                    # Full Docker Compose stack (migrate, upfront sandbox-images pre-pull, keyless modelstub/gitstub smoke profile)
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
| **Tier 0 (Pure Domain)** | `pkg/core` (`config`, `workflow`, `evidence`, `routing`, `intake`, `metrics`), `pkg/reviewengine`, `pkg/agentspecs`, `pkg/secretclassifier` | Go stdlib pure subset (`fmt`, `strings`, `regexp`, `crypto/ed25519`, `crypto/sha256`, `encoding/json`, `slices`, etc.), `yaml.v3`, other Tier 0 packages (acyclic). Deterministic `Clock` and `IDGen` injected via interfaces. | `database/sql`, `pgx`, `net/http`, `os`, `os/exec`, `math/rand`, `time.Now` (banned via `forbidigo`), `github.com/riverqueue/river*`, `internal/*` |
| **Tier 1 (Adapters & Ports)** | `internal/agentruntime`, `internal/codeintel`, `internal/forge`, `internal/durable`, `internal/llmproxy` | Tier 0 packages, external SDKs relevant to that adapter's single concern | `cmd/*`, Tier-2 `internal/{factory,reviewservice,ingress,ops}`, sibling Tier-1 packages except via explicit Go interfaces |
| **Tier 2 (Services & Entrypoints)** | `internal/factory`, `internal/reviewservice`, `internal/ingress`, `internal/ops`, `cmd/*` | Tier 1 and Tier 0 packages | `internal/factory` ↔ `internal/reviewservice` direct imports; cross-service calls must flow through Go port interfaces wired in `cmd/factoryd` |

### Cross-Service Go Port Seams (Wired in `cmd/factoryd`)
- **`pkg/reviewengine.ReviewServicePort`:** Implemented by `internal/reviewservice`, consumed by `internal/factory`. Enables zero-rewrite extraction of `reviewservice` into a remote HTTP/gRPC service.
- **`pkg/core.LLMCompletionPort`:** Thin structured-output JSON completion interface implemented by `internal/llmproxy` (with 3xx `CheckRedirect` blocking) and wired into `internal/reviewservice` (single-shot lenses & Critic) and `internal/factory` (`$0.05` Pre-Write Triage), avoiding Docker/harness startup for single-shot JSON calls and emitting provider-aware prompt-cache directives (Anthropic `cache_control`, OpenAI `prompt_cache_key`, Gemini implicit caching).
- **`BudgetPort` (`pkg/core`):** Implemented by `internal/ops` against `ops.budget_ledger` (partitioned by `pool: factory | review_external` plus global ceiling).
- **`OpsStatePort` (`pkg/core`):** Implemented by `internal/ops`, exposing daemon state (`running | paused | draining`) via in-memory atomic snapshot + Postgres `LISTEN/NOTIFY`.
- **`FactoryMetricsReader` / `ReviewMetricsReader` (`pkg/core`):** Read-only Go query ports implemented by `internal/factory` and `internal/reviewservice` and wired into `internal/ops` for `/api/ops/status`, `/api/ops/calibration-export`, and North-Star Economics dashboards.
- **Opt-In Slice 7+ Port Seams:** `pkg/core/evidence.EvidenceExporter` (implemented by Tier-1 `internal/durable/exporters/` for Sigstore/Cosign or Chainloop forwarding without adding Vault/CAS/K8s to `factoryd`) and `pkg/core.ApprovalPort` (backed by `ops.approval_requests` for race-free Slack/Linear/Jira/Teams approvals).

## 2. Runtime Topology (Portable Local / Containerized Daemon, Strict Isolation)

```mermaid
flowchart TB
    subgraph GitHub["GitHub (Private-First; Public Gated in 6.3a-6.3b)"]
        GH_API["REST / GraphQL API<br/>(Per-Repo 3+1 Static-URL ETag, Per-Repo App Install ID, Batched GraphQL)"]
        GH_WH["Optional Webhooks<br/>(HMAC-SHA256)"]
    end

    subgraph Host["Host / Containerized Daemon: cmd/factoryd"]
        INGRESS["Single Ingress Owner<br/>(internal/ingress: Per-Repo 3+1 Poller + Webhook Dedup)"]
        OPS["Ops Control Plane<br/>Host/Origin + Bearer /api/ops/* & /metrics & BudgetPort<br/>(internal/ops)"]
        LLMPROXY["Wire-Protocol Host LLM Proxy<br/>(internal/llmproxy: dual --internal bridges or host-gateway<br/>anthropic | openai_chat | openai_responses | google)"]
        REGPROXY["Host GET-Only Registry Proxy (Slice 4+)<br/>(internal/agentruntime/regproxy: factory_writer_net only<br/>10.200.28.1:18081, 404/410 breaker)"]
        CODEINTEL["RepoMap, AST Ratchet & cel-go Policies<br/>(internal/codeintel: os.OpenRoot / git cat-file)"]

        subgraph Services["Schema- & Port-Isolated Services"]
            FAC["Factory Orchestrator<br/>(internal/factory + per-lane adapter registry)"]
            REV["Review & Risk Service<br/>(internal/reviewservice)"]
        end

        DURABLE["River (pgx/v5) Episodes, CAS run_steps & TTL Semaphore<br/>(internal/durable)"]
        RUNTIME["SandboxProvider, AgentExecutionPort & Bundle Ingest<br/>(internal/agentruntime)"]
        FORGE["Split Forge Ports<br/>(internal/forge)"]
        ARCHIVE["Redacted CAS ArtifactStore<br/>(internal/durable/archive)"]
    end

    subgraph Containers["Ephemeral Hardened Sandboxes (--pull=never, PR_SET_CHILD_SUBREAPER)"]
        DEPS["Phase 1: Script-Disabled Dep Fetch<br/>(go mod download / GOCACHE snapshot; npm/pip Slice 4+)"]
        W_BOX["Phase 2: Writer Sandbox<br/>(factory_writer_net, :ro pkg+GOCACHE seed -> git bundle)"]
        SVC_BOX["Opt-In Zero-Egress Test Service Sidecar<br/>(per-run --internal net, e.g. postgres:17)"]
        T0_BOX["Phase 2: Tier-0 / Tier-0.5 Container<br/>(--network=none or per-run svc net, :ro clone, base-SHA configs)"]
        R_BOX["Phase 2: Reviewer / Intake Sandbox<br/>(factory_untrusted_net, :ro mount + tmpfs, deny-default, zero regproxy)"]
    end

    subgraph Storage["Local Persistence"]
        PG[("PostgreSQL (migrator_role + 3 DML Roles)<br/>factory.* (incl. river & run_steps) | review.* (incl. river) | ops.*")]
        PKGCACHE[("Per-Repo :ro Package & GOCACHE Snapshot Volumes")]
        FS[("Pristine Host Clones & Redacted CAS Archive FS")]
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
    W_BOX <-.->|"zero-egress per-run net"| SVC_BOX
    T0_BOX <-.->|"zero-egress per-run net"| SVC_BOX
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

### Onboarding, CLI Ops & Containerized / macOS Portability
- **Zero-Ceremony Setup & CLI Ops (`cmd/factoryd`):** Operators bootstrap and manage `factoryd` via `factoryd init` (scaffolding `factoryd.yaml`, `0600` Ed25519 evidence key, and Ops Bearer token), `factoryd config validate` (validating `factoryd.yaml` and `/factory.yml`), `factoryd doctor`, `factoryd migrate`, and CLI ops subcommands (`factoryd status`, `pause`, `drain`, `resume`, `tasks`) backed by the authenticated Ops HTTP API. The `deploy/` Compose stack bundles one-shot `migrate`, upfront `sandbox-images` pre-pull, and a keyless `modelstub`/`gitstub` E2E smoke profile.
- **Portable Sandbox Transport (`SandboxProvider`):** On native Linux / WSL2 with native `dockerd` (systemd), `factoryd` binds proxies directly to the reconciled dual `--internal` (`enable_icc=false`) bridge gateways. On **macOS** (Colima, OrbStack, Docker Desktop) and **containerized Docker Compose / VM** deployments where the host process does not share the Docker bridge network namespace, `factoryd` runs in **containerized-daemon / host-gateway mode** behind `internal/agentruntime`'s `SandboxProvider` seam while preserving identical ephemeral per-run tokens, endpoint/model allowlists, and container isolation (ADR-0004, ADR-0006).

### Standalone CLI Topology (`cmd/reviewctl`)
`cmd/reviewctl` wires `pkg/core/evidence`, `pkg/reviewengine`, `pkg/agentspecs`, `internal/reviewservice`, `internal/codeintel`, `internal/agentruntime`, `internal/forge`, and an **in-process ephemeral `internal/llmproxy`** (backed by an in-memory `BudgetPort`) into the stateless `ReviewOrchestrator` **without requiring PostgreSQL or River**. It loads repo `/factory.yml` (`--config`, `--model`), hosts `reviewctl eval` (golden replay with config-to-eval provenance hashing) and `reviewctl calibrate`, and provides offline cryptographic receipt verification via `reviewctl verify` (ADR-0009).

## 3. Core System Invariants

1. **Strict layer isolation:** `Tier 2 → Tier 1 → Tier 0` only; Tier 0 (`pkg/*`, including `pkg/core/evidence` and `pkg/core/routing`) has zero I/O imports and injects `Clock`/`IDGen`.
2. **Mechanical 3-schema & port isolation:** Separate PostgreSQL DML-only runtime roles (`factory_role`, `review_role`, `ops_role`) with schema-scoped `GRANT`s plus a dedicated `migrator_role` for `factoryd migrate`; `factory` commits `factory.tasks`, `factory.task_claims`, and `river.InsertTx` in one atomic `factory_role` transaction (enforcing transactional `max_open_ready_for_review_prs` back-pressure, and storing large step outputs in `ArtifactStore` by SHA-256 reference in `factory.run_steps.output_json`), `reviewservice` commits `review.pr_reviews` + `review.river_*` in `review_role`, and cross-service calls flow solely through Go port interfaces.
3. **Deterministic Tier-0/Tier-0.5 gate & local review before host push:** Free analyzers, hybrid `owning_paths` enforcement, optional `cel-go` structural policies, AST file-size ratchet, and local multi-lens internal review run on the pristine host clone **before** any host `git push` or public PR creation (only `needs_attention` / `NOT PROVEN` pushes a Draft PR for human takeover). `auto_fixers` run in an isolated `--network=none` scratch formatter container *after* host bundle/protected-path validation (with formatter configs mounted `:ro` from `{{base_sha}}`; non-zero syntax errors skip formatting and fall through to Tier-0 `verify`), so Tier-0 mounts the pristine host clone strictly `:ro`.
4. **Host-held forge credentials & hardened `git bundle` ingestion:** GitHub keys/tokens never enter containers. Digest-pinned sandbox images launch strictly with `--pull=never` and `PR_SET_CHILD_SUBREAPER`. The host never runs `git` in an agent-writable `.git` directory; containers export a `git bundle` (auto-committing dirty trees) fetched into a pristine host clone with `fsckObjects=true`, `core.symlinks=false`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ASKPASS` for installation tokens (never argv/`.git/config`), optional SSH/GPG commit signing, and ancestry verification. All host reads use `git cat-file` or `os.OpenRoot` (`RESOLVE_BENEATH`). Host pushes protect collaborator commits via `last_pushed_sha` + `git push --force-with-lease`.
5. **Trust-partitioned caches & zero-egress test services (Go-first Slices 0–3B):** Immutable Go package caches (`GOMODCACHE` in Slices 0–3B; `npm/_cacache`/wheelhouse in Slice 4+) and a trusted `:ro` `GOCACHE` baseline snapshot (`-race` stdlib) are populated by script-disabled Phase 1 fetchers; Phase 2 build caches (`GOCACHE`, `node_modules`) are ephemeral per-run (`tmpfs`/seeded copy/overlay). Opt-in digest-pinned ephemeral test-service sidecars (e.g., `postgres:17`) run strictly on per-run zero-egress `--internal` networks.
6. **Wire-protocol host LLM proxy & Slice 4+ GET-only registry proxy:** Real provider keys and optional rotating OAuth tokens stay strictly on the host in `internal/llmproxy` (arbitrary named providers across `anthropic | openai_chat | openai_responses | google`, explicit keyless `auth_mode: none`, 3xx `CheckRedirect` blocking, auto cross-family Critic when a 2nd provider family is configured), reachable via dual `--internal` (`enable_icc=false`) bridges (`factory_writer_net` / `factory_untrusted_net`) on native Linux/WSL2 `dockerd` or containerized-daemon/host-gateway addressing on macOS/Compose; containers receive ephemeral bearer tokens. `internal/agentruntime/regproxy` (`10.200.28.1:18081`, Slice 4+) is attached strictly to `factory_writer_net`, defaults to off for general Writers, and enforces a 404/410 exfiltration circuit breaker; Tier-0 containers run strictly `--network=none` (or per-run zero-egress test-service network only).
7. **Mechanical read-only isolation per adapter:** Read-only lanes combine `:ro` workspace + `tmpfs` caches, headless `deny`-default adapter permissions (zero `ask` rules) across all registered `AgentExecutionPort` adapters, and host bare-mirror ref checks.
8. **Private-first enrollment guard, taint-tracked privilege gate, base-SHA gate & `>= write` TOCTOU defense:** `factoryd` fails closed on `visibility: public` repos until `github.allow_public_repos: true` is enabled after the Public-Repo Hardening milestone (`6.3a`–`6.3b`). `/factory.yml` comes from the default/base branch and is snapshotted immutably on task claim; linter configs mount from `{{base_sha}}`; `permission >= write` is required (rejecting Triage role) for privileged labels/commands; `outside_text` taint tracking holds privileged actions for explicit `>= write` approval; `TrajectoryWatchdog` enforces `PE-*`/`CA-*` behavioral threat rules and stdout marker neutralization; `internal/ops` enforces `Host`/`Origin` + default loopback Bearer auth; and `go.mod` (`package.json`/`pyproject.toml`/`Cargo.toml` in Slice 4+) is section-guarded against gate tampering.
9. **Secret-free sliding-window persistence & canary tests:** All logs, streams, and comments pass through `pkg/secretclassifier` (hash allowlists + sliding-window buffer) before hitting disk, Postgres, or GitHub, backed by automated canary-secret leakage tests across all sinks.
10. **Signed DSSE/`in-toto` evidence receipts & 4-tier verification verdicts (ADR-0009):** Every verification run produces an `Ed25519`-signed `in-toto` Statement v1 DSSE receipt (RFC 7638 `kid`, outbound local-path leak gate, offline `reviewctl verify`) and classifies outcomes honestly as `VERIFIED | TESTED | NOT PROVEN | FAILED` with exogenous base-suite attribution, required-gate closing sweep, missing-CI fail-closed enforcement, and stale-SHA Path A discard.
11. **Human merge authority:** The factory never auto-merges PRs into protected branches.

## 4. Toolchain & Quality Guardrails (Self-Repository)

- **Go 1.27** (`latest two supported releases` policy; toolchain compatibility verified in Task `0.1`) with local PostgreSQL via `docker-compose.yml`.
- **`.golangci.yml` & `.arch-lint.yml`:** `depguard` (primary import policy), `go-arch-lint`, `forbidigo` (banning `time.Now`/`rand`/`os` in Tier 0), `gosec`, `errcheck`, `errorlint`, `exhaustive`, `bodyclose`, `unparam`, `gocyclo ≤ 12`.
- **CI & local `Makefile`:** Reproducible local bootstrap (`make toolchain-install`, `make toolchain-check`) for `golangci-lint`, `go-arch-lint`, official Go `deadcode`, `govulncheck`, `gremlins` scoped to **Tier-0 pure packages** (with `mutation_timeout`, `mutation_min_mutants`, and zero-Go-diff skip), and offline pinned Semgrep OSS (`--metrics=off`), plus `make check-docs` (relative doc links, in-place hygiene, optional PR diff bounds), `make test-flake` (`-race -shuffle=on -count=2`), and SHA-pinned GitHub Actions / CodeQL.
- **Git hooks (`.githooks/`):** `make install-hooks` enables `pre-commit` secret scanning (powered by `pkg/secretclassifier`) and `pre-push` verification (`gofmt -l`, `check-skills`, `check-docs`, `secretscan`, `go vet`, and `go test -race -shuffle=on ./...`).

## 5. Portable Agent Skills (`skills/` + `.agents/skills/`)

Authored in the open `SKILL.md` (`agentskills.io`) format (10 synced skills) with progressive disclosure and optional `applies_to_tiers` / `applies_to_lanes` frontmatter (filtered deterministically by `pkg/agentspecs` so rules never degrade mismatched model tiers). Security, review, and consistency skills wire directly into the Reviewer's lenses and `/swarm` verification:

| Skill | Responsibility | Enforced By |
| --- | --- | --- |
| `docs-in-place-hygiene` | Revise architecture docs and ADRs in place; remove stale decisions rather than keeping superseded ADRs/history (retain historical data only for measuring improvements/eval baselines); forbid append-only clutter. | Reviewer Docs & ADR Freshness lens, `make check-docs` |
| `challenge-adrs-and-rules` | Interrogate existing ADRs and rules whenever requirements shift; confirm alignment or revise/replace the ADR in place with trade-offs. | Planning & Architecture review |
| `refactor-single-owner` | Designate one owning package per concern, move shared logic there, delete duplicates, and rewire all callers. | `deadcode`, `depguard`, Architecture lens |
| `slice-single-concern-tasks` | Decompose capabilities into single-concern Tasks (`1 Task = 1 focused PR`) with `blocked by` links and verify commands. | Task contract validator |
| `sandbox-and-public-repo-security` | STRIDE checklist: bundle-only ingestion, `os.OpenRoot`, `:ro` pkg+GOCACHE seed, `:ro` Tier-0, `>= write` permission, TOCTOU `(title+body)`/`pushedDate` fail-closed locks, section-guarded manifests, dual `--internal` `enable_icc=false` bridges, `regproxy` 404 breaker, `--network=none` Tier-0. | Reviewer Security lens |
| `go-tier-purity-and-testing` | Tier-0 zero-I/O purity, `Clock`/`IDGen` injection, `internal/codeintel` split, fakes-over-mocks (`FakeForge`/`FakeAgentAdapter`), table-driven & contract tests. | `forbidigo`, `depguard`, CI |
| `durable-workflow-safety` | Short execution-bounded River (`pgx/v5`) episodes, atomic `InsertTx`, `run_steps` checkpoints, `claim_epoch` CAS, leaf-step TTL semaphores, re-entrant `awaitCompletion`, `SupportsReattach`, kill-9 safety. | Durable runtime review & chaos tests |
| `github-api-resilience` | 3-stream static-URL ETag/`304`, high-water `updated_at` pagination, write throttler, App vs. PAT fallback, `422` line fallback. | Forge & Ingress tests |
| `prompt-cache-and-eval-design` | Static-prefix layout, Anthropic `cache_control`/OpenAI `prompt_cache_key`, cache-primer 5s fallback, untrusted fencing, `$0` grounding (`os.OpenRoot`), Red-to-Green, `TrajectoryWatchdog`, `reviewctl eval` non-regression, Writer Test-First + `factory-check` inner loop. | Golden tests & `reviewctl eval` |
| `two-stage-cold-review` | Split every PR and `/swarm` verification into Stage 1 (`gate-verifier`: real `make check`, `make test-flake`, Tier-0 `make mutation`, wiring/canary smoke tests, PR diff bounds) and Stage 2 (`adversarial-reviewer`: cold diff/AC/ADR review hunting unwired code, security/fail-closed edge cases, tautological tests, and doc/ADR drift). | `make check`, `make test-flake`, `make check-docs`, `/swarm` review |
