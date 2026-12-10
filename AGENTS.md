# AGENTS.md — Agentic Software Factory

Concise repository guide for AI coding agents and human contributors working in `agentic-software-factory`.

## 1. Architecture & Layering (`Tier 2 → Tier 1 → Tier 0`)

Dependencies flow strictly downward. Compile-time `internal/` encapsulation plus CI `depguard`, `forbidigo`, and `go-arch-lint` enforce every boundary:

- **Tier 0 (`pkg/` — 100% Pure Domain, Zero I/O):** `pkg/core`, `pkg/reviewengine`, `pkg/agentspecs`, `pkg/secretclassifier`.
  - Allowed imports: pure Go stdlib subset (`fmt`, `strings`, `regexp`, `encoding/json`, `slices`, etc.), `yaml.v3`, acyclic Tier-0 siblings. Inject `Clock` and `IDGen` interfaces.
  - Forbidden: `database/sql`, `pgx`, `net/http`, `os`, `os/exec`, `math/rand`, `time.Now` (`forbidigo`), `github.com/riverqueue/river*`, `internal/*`.
- **Tier 1 (`internal/` — Adapters & Extractors):** `internal/agentruntime`, `internal/codeintel` (pure `go/parser` + `go/ast` + `go/build/constraint` over `os.OpenRoot` / `git cat-file`; zero `go/packages` or `go list`), `internal/forge`, `internal/durable`, `internal/llmproxy`.
  - Allowed imports: Tier-0 packages and external SDKs for that adapter's single concern. No `cmd/*`, Tier-2 services, or direct sibling Tier-1 imports (use `pkg/core` port interfaces).
- **Tier 2 (`internal/` & `cmd/` — Services & Entrypoints):** `internal/factory`, `internal/reviewservice`, `internal/ingress`, `internal/ops`, `cmd/factoryd`, `cmd/reviewctl`.
  - `internal/factory` and `internal/reviewservice` **never** import each other; cross-service calls flow through Go port interfaces (`ReviewServicePort`, `BudgetPort`, `OpsStatePort`, `MetricsReaders`) wired in `cmd/factoryd`.

## 2. Single-Concern PR Discipline

- **1 Task = 1 Focused PR:** Keep diffs bounded (`<= 25` files changed, `<= 1,500` diff lines) and scoped to the Task's declared `owning_paths`.
- **Protected paths:** Never modify `.github/**`, `.golangci.*`, `.arch-lint.yml`, `.gremlins.yaml`, `factory.yml`, `AGENTS.md`, `skills/**`, `.agents/skills/**`, `Makefile`, `Dockerfile*`, or guarded manifest sections (`go.mod` `replace`/`exclude`/`tool`/`toolchain`) without `factory:allow-gate-change` (`permission >= write`).
- **Test integrity:** Never delete or `t.Skip` assertions without a justified `Factory-Test-Change: <reason>` trailer.

## 3. Portable Skills Sync Rule (`skills/` ↔ `.agents/skills/`)

- Author skills in `skills/<name>/SKILL.md` using `agentskills.io` YAML frontmatter (`name`, `description`, `applies_to_tiers`, `applies_to_lanes`), keeping each file concise (`< 1,500` tokens; strict `2,000`-token ceiling).
- Maintain **exact byte-for-byte synced copies** in `.agents/skills/<name>/SKILL.md`.
- **Never use symlinks** (`core.symlinks=false` during host `git bundle` ingestion rejects them).

## 4. In-Place Documentation Hygiene

- `docs/architecture/*.md` and `docs/decisions/*.md` are **living current-state specifications**.
- Always revise in place and delete stale/superseded text rather than appending changelogs or keeping conflicting historical decisions (retain historical numbers only for eval/measurement baselines).
- ADRs (`docs/decisions/0001..0008`) are explicitly challengeable during planning when requirements or constraints shift.

## 5. Verification Commands

Run the `Makefile` targets before handoff:

- **Full local suite:** `make check` (`lint`, `arch-lint`, `deadcode`, `vuln`, `semgrep`, `check-skills`, `secretscan`, `test`)
- **Tests & race/flake:** `make test` (`go test -race -shuffle=on ./...`)
- **Lint & architecture:** `make lint` (`golangci-lint run ./...`), `make arch-lint` (`go-arch-lint check --arch-file .arch-lint.yml`), `make deadcode`, `make vuln` (`govulncheck ./...`)
- **Tier-0 mutation testing:** `make mutation` (`gremlins unleash ./pkg/...`)
- **Offline SAST & secrets:** `make semgrep` (`semgrep --config .semgrep/rules.yml --metrics=off .`), `make secretscan`, `make install-hooks`
- **Skills sync & symlink check:** `make check-skills` (runs `diff -ruN skills .agents/skills` and verifies `find skills .agents/skills -type l` is empty)
- **Local database & toolchain:** `make db-up` / `make db-down`, `make toolchain-check`
