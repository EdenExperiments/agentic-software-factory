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
- Maintain **exact byte-for-byte synced copies** in `.agents/skills/<name>/SKILL.md` (currently 10 synced skills).
- **Never use symlinks** (`core.symlinks=false` during host `git bundle` ingestion rejects them).

## 4. In-Place Documentation Hygiene

- `docs/architecture/*.md` and `docs/decisions/*.md` are **living current-state specifications**.
- Always revise in place and delete stale/superseded text rather than appending changelogs or keeping conflicting historical decisions (retain historical numbers only for eval/measurement baselines).
- ADRs (`docs/decisions/0001..0009`) are explicitly challengeable during planning when requirements or constraints shift.

## 5. Verification Commands & Two-Stage Cold Review

Run the `Makefile` targets before handoff:

- **Toolchain & hooks:** `make toolchain-install` (idempotent local CI binary bootstrap), `make toolchain-check`, `make install-hooks` (enables `.githooks/pre-commit` secret scan and `.githooks/pre-push` format/skills/docs/secret/vet/race gate)
- **Full local suite:** `make check` (`lint`, `arch-lint`, `deadcode`, `vuln`, `semgrep`, `check-skills`, `check-docs`, `secretscan`, `test`)
- **Tests & flake:** `make test` (`go test -race -shuffle=on ./...`), `make test-flake` (`go test -race -shuffle=on -count=2 ./...`)
- **Lint & architecture:** `make lint` (`golangci-lint run ./...`), `make arch-lint` (`go-arch-lint check --arch-file .arch-lint.yml`), `make deadcode`, `make vuln` (`govulncheck ./...`)
- **Tier-0 mutation testing:** `make mutation` (`gremlins unleash ./pkg/...`)
- **Offline SAST, secrets & docs:** `make semgrep` (`semgrep --config .semgrep/rules.yml --metrics=off .`), `make secretscan`, `make check-docs` (doc links, in-place hygiene, optional PR diff bounds)
- **Skills sync & symlink check:** `make check-skills` (verifies all 10 synced skills via `diff -ruN skills .agents/skills` and zero symlinks)
- **Local database:** `make db-up` / `make db-down`

**Two-Stage Cold Review** (full playbook in `skills/two-stage-cold-review/SKILL.md`):

- **Stage 1 (`gate-verifier`):** Runs real `make check`, `make test-flake`, `make mutation` (when `pkg/**` changes), `cmd/factoryd` wiring/canary smoke tests, and PR diff-bounds / protected-path checks.
- **Stage 2 (`adversarial-reviewer`):** Reviews cold from **only** `git diff`, Task ACs, and relevant ADRs (never author rationale/transcript), hunting unwired code, fail-closed/security edge cases, tautological tests (requiring Red-to-Green revert-proof on fixes), and doc/ADR drift.
- **Independent fix loop:** Reviewers report concrete findings; authors fix; both stages re-verify before merge or handoff.
