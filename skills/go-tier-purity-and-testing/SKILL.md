---
name: go-tier-purity-and-testing
description: Enforce Tier-0 zero-I/O purity (Clock/IDGen injection), internal/codeintel pure-AST split, fakes-over-mocks, and deterministic table-driven/contract tests.
applies_to_tiers:
  - fast
  - standard
  - frontier
applies_to_lanes:
  - writer
  - reviewer
  - pr_review
  - revise
  - ci_fix
---

# Go Tier Purity and Testing

`agentic-software-factory` enforces a strict `Tier 2 → Tier 1 → Tier 0` dependency hierarchy so pure domain logic stays fast, deterministic, and mutation-tested.

## Rules

1. **Tier 0 (`pkg/*`) zero-I/O purity:** `pkg/core`, `pkg/reviewengine`, `pkg/agentspecs`, and `pkg/secretclassifier` may import only the pure Go stdlib subset (`fmt`, `strings`, `regexp`, `encoding/json`, `slices`, etc.), `yaml.v3`, and acyclic Tier-0 siblings. Inject `Clock` and `IDGen` interfaces instead of calling `time.Now` or `rand`.
2. **`internal/codeintel` vs. `pkg/agentspecs` split:** Keep file/git I/O (`os.OpenRoot`, `git cat-file`) and pure `go/parser` + `go/ast` + `go/build/constraint` extraction in Tier-1 `internal/codeintel`. Keep `pkg/agentspecs` 100% pure.
3. **Cross-service & Tier-1 isolation:** `internal/factory` and `internal/reviewservice` communicate solely via `ReviewServicePort` (wired in `cmd/factoryd`). Tier-1 packages do not import `cmd/*`, Tier-2 services, or sibling Tier-1 packages except via explicit Go interfaces.
4. **Fakes over mocks & contract tests:** Prefer in-memory fakes (`FakeForge`, `FakeAgentAdapter`), `httptest`, `go-vcr`, and `testcontainers-go` over brittle mock frameworks. Run the Adapter Contract Test Suite against every `AgentExecutionPort` implementation.
5. **Deterministic, flake-free tests:** Write table-driven tests and Go native fuzz tests (`go test -fuzz`) for parsers; verify with `go test -race -shuffle=on -count=2` and Tier-0 `gremlins` mutation testing.

## Anti-Patterns ("Never Do X Because Y")

- **Never import `database/sql`, `pgx`, `net/http`, `os`, `os/exec`, `github.com/riverqueue/river*`, or `internal/*` in `pkg/*`** because `depguard` and `go-arch-lint` fail the build.
- **Never call `time.Now()` or `math/rand` directly in `pkg/*`** because `forbidigo` bans them and non-determinism breaks durable replay and golden tests.
- **Never use `go/packages`, `go list`, or `go generate` in `internal/codeintel`** because invoking the Go toolchain on untrusted repos on the host risks code execution and violates ADR-0001.
- **Never weaken or `t.Skip` existing assertions without a valid `Factory-Test-Change: <reason>` trailer** because Tier-0 Step 8 and the Test Integrity lens flag test weakening.

## Enforcement

- **`depguard`, `forbidigo`, `go-arch-lint`, `deadcode`, `govulncheck`, Tier-0 `gremlins`, and Tier-0.5 `-race -shuffle=on -count=2`.**
