# ADR-0001: Go 1.27 Implementation with Layered Package Boundaries

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

The Agentic Software Factory must run reliably as a long-lived Linux/WSL daemon (`factoryd`) and as a zero-DB standalone CLI (`reviewctl`) for CI and local workflows. Because AI coding agents will build and evolve the repository, architectural drift (pure domain logic importing database drivers, filesystem I/O creeping into `pkg/agentspecs` via `go/packages`, non-deterministic `time.Now()` calls breaking durable step replay, or cross-service coupling) must be prevented mechanically.

## Decision Drivers

- Single static binaries with low WSL memory overhead and strong concurrency primitives.
- Fast, deterministic, mock-free unit and mutation testing on pure Tier-0 `pkg/` libraries.
- Encapsulate Tier-1 adapter internals under `internal/` without creating unintended public Go API semver obligations, while keeping `pkg/` strictly pure.
- Catch layer violations and non-determinism in CI, not only via code review.

## Decision

1. **Language & Toolchain Policy:** Target **Go 1.27** (`go.mod` toolchain directive; policy: maintain compatibility with the latest two supported Go releases; verify `golangci-lint`/`go-arch-lint`/`gremlins` compatibility in Task `0.1`).
2. **Three-Tier Layering (`Tier 2 → Tier 1 → Tier 0`):**
   - **Tier 0 (`pkg/` — 100% Pure Domain, Zero I/O):** `pkg/core`, `pkg/reviewengine`, `pkg/agentspecs`, `pkg/secretclassifier`. Inject `Clock` and `IDGen` interfaces.
   - **Tier 1 (`internal/` — Adapters, Extractors & Ports):** `internal/agentruntime`, `internal/codeintel` (pure `go/parser` + `go/ast` + `go/build/constraint` RepoMap, co-change, and package-importer/syntactic-call extraction over `os.OpenRoot` & `git cat-file` bytes — strictly banning `go/packages`, `go list`, `go generate`, and toolchain `os/exec` on the host; cleanly separated from pure `pkg/agentspecs`; non-Go repos use directory/manifest summaries in MVP with Go-first scope in Slices 0–3 and Node/Python/Rust packs added in Slice 4+), `internal/forge`, `internal/durable`, `internal/llmproxy`.
   - **Tier 2 (`internal/` & `cmd/` — Services & Entrypoints):** `internal/ingress`, `internal/factory`, `internal/reviewservice`, `internal/ops`, `cmd/factoryd`, `cmd/reviewctl`.
3. **Mechanical Enforcement:** Use `golangci-lint` (`depguard` as primary import policy + `forbidigo` banning `time.Now`, `math/rand`, `os`, `os/exec` in Tier 0), `go-arch-lint`, `deadcode`, `govulncheck`, and `gremlins` scoped to Tier-0 pure packages.
4. **Cross-Service Ports:** `internal/factory` and `internal/reviewservice` never import each other; they communicate exclusively via `pkg/reviewengine.ReviewServicePort` wired in `cmd/factoryd`.

## Alternatives Considered

- **Move `pkg/core`/`pkg/agentspecs` into `internal/domain/`:** Reduces `pkg/` to `pkg/reviewengine` only, but keeping `pkg/` = Tier 0 pure libraries and `internal/` = Tier 1/2 I/O creates an unmistakable visual boundary.
- **TypeScript / Bun or Python:** Faster prototyping for SDK wrappers, but lacks Go's static binaries, `internal/` privacy enforcement, and fast Tier-0 mutation testing.

## Consequences

- **Positive:** Static binaries, ultra-fast deterministic Tier-0 unit & mutation tests, clean separation of I/O (`internal/codeintel`) from pure prompt assembly (`pkg/agentspecs`), and compile-time/CI prevention of architectural drift.
- **Negative:** Python-native AI SDKs require an isolated subprocess or HTTP/RPC bridge behind `AgentExecutionPort`.

## Revisit Triggers

Revisit if Go 1.27 syntax lags in `go-arch-lint` (rely solely on `depguard` + `forbidigo`) or if core execution becomes predominantly Python-native SDK calls.
