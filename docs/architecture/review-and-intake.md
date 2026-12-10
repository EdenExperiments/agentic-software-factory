# Review Service, Risk Engine, Intake & Eval Harness

This document specifies the pure review & risk scoring engine (`pkg/reviewengine`), cache-primer parallel lenses with `$0` grounding verification, the local Review Service (`internal/reviewservice`) and stateless CLI (`cmd/reviewctl`), the 2-Minute Human Review PR Body, the concrete Golden Case schema (`reviewctl eval`), `reviewctl calibrate` anti-bloat guardrails, Dependabot intake (`internal/factory/intake`), and `CodeQualityPort`.

## 1. Pure Review & Risk Scoring Engine (`pkg/reviewengine`)

`pkg/reviewengine` is a **Tier 0 zero-I/O package** owning `ReviewServicePort`, deterministic `change_risk` scoring, lens selection, severity elevation floors, deterministic `decision` computation, and the `ReviewVerdict` JSON schema.

### Deterministic `change_risk` Scorer, Lens Selection Matrix & Decision Rule
- **Risk Score (`low | medium | high | critical`, `0..100`, `triggers`):** Computed deterministically from diff size, exported API changes, schema/migration edits, sensitive paths, `review.concerns`, Tier-0/CodeQL/Semgrep findings, and mutation efficacy delta.
- **Deterministic Lens Selection Matrix:**
  | Lens | Activation Trigger (Deterministic) |
  | --- | --- |
  | `Correctness` | Always active (unless `skip_llm_on_low_risk == true` on `low` risk). |
  | `Security` | `change_risk >= medium`, or touches sensitive paths / `review.concerns`, or SAST findings present. |
  | `Architecture` | `change_risk >= medium`, or cross-package diff, or unlocked out-of-scope `owning_paths` edits. |
  | `Test Integrity` | `change:fix`, or `Factory-Test-Change:` / test-weakening flag, or `change_risk >= medium`. |
  | `Docs & ADR Freshness` | Exported API changes, or touches `docs/**`, `factory.yml`, `AGENTS.md`, or `skills/**`. |
  | `Dependency Risk` | Manifest or lockfile changes (`go.mod`, `go.sum`, `package.json`, etc.). |
- **Deterministic Severity Floors:** `breaks_ac > 0` (referencing `ac_id`) **floors overall severity at `high`**; repo `review.concerns` only raise severity, never lower it.
- **Deterministic Decision:** `decision` (`approve` vs. `send_back`) is computed **100% deterministically** from `overall_severity >= review.send_back.level` — never left to LLM discretion.
- **Single-Provider vs. Cross-Family Critic:** Single-provider setups run `critic` on the configured provider (`same_family: true` in `ReviewVerdict` and PR Receipt); configuring a 2nd provider automatically activates cross-family Critic (`same_family: false`).
- **Canonical Idempotency Key Helper:** `pkg/reviewengine.IdempotencyKey` produces `{repo}#{pr}@{head_sha}` (Path A) and `{repo}#{issue}@{head_sha}:r{round}` (Path B pre-push local review; `{repo}#{pr}@{head_sha}:r{round}` for post-push `revise`/`ci_fix`).

### Prompt-Cache-Primer Parallel Lenses + `$0` Grounding Verifier + Critic
To prevent 6× cold-cache misses and system/tool prefix divergence:
1. **Static-Prefix Canonical Bundle:** Keeps `system` 100% identical across all lenses (shared Reviewer system prompt) and places one `cache_control: {"type": "ephemeral"}` breakpoint at the end of `[Shared System + Skills + AGENTS.md + RepoMap (base_sha) + Filtered Diff + Touched Files + Tier-0 SARIF + Mutation Survivors + Concerns]` in `messages[0]`, appending per-lens rubrics **after** the breakpoint (`messages[1]`). Emits OpenAI `prompt_cache_key` (from `base_sha` + bundle hash) and uses **Gemini implicit context caching** (no `/v1beta/cachedContents` exposure).
2. **Cache-Primer Stagger via `LLMCompletionPort` (`adapter: llm_direct`):**
   - Skips LLM entirely when `tier == low` and `skip_llm_on_low_risk == true`.
   - `CompleteJSON` runs over streaming SSE internally so `200 OK` headers arrive right after prefill. Dispatches **Lens 1** first and awaits its header-ready signal (up to `5s`; skipped when `estimated_prefix_tokens < model_cache_min_tokens`, e.g. `2048`/`4096` on Anthropic). Lens 1 is never cancelled on `5s` timeout; only `429`/`529`/transport errors fall back to sequential/backoff execution.
   - Immediately fans out remaining single-shot lenses (`Docs & ADR Freshness`, `Dependency Risk`, `Test Integrity`, `Correctness`, `Security`, `Architecture`) in parallel against that warm cache for 80–90%+ cache-read hit rates.
   - Invokes a tool-equipped read-only agent container (`reviewer`/`pr_review` via `opencode`) as **one** multi-concern deep-trace pass only when `change_risk >= medium` requires cross-file symbol tracing beyond the bundle.
3. **`$0` Deterministic Grounding Verifier:** Before calling the Critic LLM, Tier-0 Go code (`pkg/reviewengine` via a pure `FileSnapshotReader` interface backed by `internal/reviewservice` / `internal/codeintel` using `os.OpenRoot`/`git cat-file`) verifies every raw finding's `file`, `line` (± `N` lines), and `evidence_quote` against **any** file in `HEAD` (or `base_sha` via `git cat-file` for deleted-line findings). Supports `finding_type: omission` anchored to a verified touched `symbol`/file in `HEAD` (or `base_sha` doc/ADR path with `line: 0`). Ungrounded findings are dropped at `$0`.
4. **Critic Pass (`critic` lane via `LLMCompletionPort` / `adapter: llm_direct`):** Deduplicates grounded findings, filters pedantic nitpicks, and emits `ReviewVerdict` JSON (`pkg/reviewengine` computes `same_family` deterministically from writer/critic provider families, and Round `>= 2` canonicalizes non-convergence matching on `(lens, file, normalized_rule_or_symbol)` + prior `fingerprint` reuse).

### Unified `ReviewVerdict` JSON Schema (Summary)

```json
{
  "schema_version": "1",
  "idempotency_key": "owner/repo#42@a1b2c3d:r1",
  "mode": "task_contract",
  "risk": { "tier": "high", "score": 74, "triggers": ["sensitive_path:internal/auth"] },
  "overall_severity": "high",
  "decision": "send_back",
  "same_family": false,
  "lenses_run": ["correctness", "security", "architecture", "test_integrity"],
  "findings": [
    {
      "id": "F-01",
      "finding_type": "defect",
      "fingerprint": "sec-hmac-bytes-equal:internal/auth/token.go",
      "lens": "security",
      "severity": "high",
      "breaks_ac": false,
      "ac_id": "",
      "file": "internal/auth/token.go",
      "line": 88,
      "title": "Missing constant-time comparison on HMAC signature",
      "evidence": "Uses bytes.Equal instead of hmac.Equal on webhook signature",
      "suggested_fix": "Replace bytes.Equal with hmac.Equal"
    }
  ],
  "usage": { "input_tokens": 18200, "cached_tokens": 14100, "cache_write_tokens": 16000, "output_tokens": 2100, "cost_usd": 0.14 }
}
```

## 2. Local Review Service (`internal/reviewservice`) & 2-Minute Human Review PR Body

| Attribute | Path A — Non-Factory PRs | Path B — Factory Task PRs |
| --- | --- | --- |
| **Trigger** | Ingress PR poll, webhook, `/factory review <sha>`, or `reviewctl` | In-process `ReviewServicePort.Review(ctx, req)` from `internal/factory` |
| **PR Authors** | Humans & external agents (Antigravity, Codex, Cursor, Claude Code) | Factory daemon only |
| **Loop Prevention** | Silently skips Factory-authored PRs | Caller-invoked explicitly |
| **Mode & Publish** | `mode: "pr_only"`, `publish: "service_managed"` | `mode: "task_contract"`, `publish: "caller_managed"` |
| **Public Repo Guard** | `trust_policy` (`permission >= write`), hourly & daily caps; `factoryd` fails closed on `visibility: public` until `allow_public_repos: true` + Task `6.3a`–`6.3b` (`PullRequestCommit.commit.pushedDate` fail-closed TOCTOU + `runsc`) | Already gated by Factory 10-step Dispatch Gate |
| **Execution Timing** | On PR open/sync (static/SARIF + LLM lenses only; Tier-0 test execution OFF by default unless `run_tier0_tests: true` under `runsc`/rootless + `--network=none` + `:ro` worktree) | **Pre-push on local pristine clone**; host pushes & opens Ready PR only once converged (or Draft PR on `needs_attention`) |
| **Incremental & Non-Convergence** | Full PR diff (or `last_reviewed_sha..head` on re-review) | Round `>= 2` reviews `prev_head..head` + prior open findings; halts into `needs_attention` if `fingerprint` repeats |
| **Output Action** | Publishes `neutral` Check Run (or Commit Status in PAT mode) + `<!-- factory-review:v1 -->` PR comment (`422` out-of-diff fallback) | Returns `ReviewVerdict` JSON to Factory; Factory passes structured JSON only to fresh Writer session |

### 2-Minute Human Review PR Body (Generated Deterministically on Push)
Every converged Factory PR body includes four scannable sections to minimize human review time:
1. **AC Verification Matrix:** Table mapping `AC-1..AC-N` → implementing `file:line` → verifying test name.
2. **Risk Badge & Triggers:** `change_risk` tier/score and triggered sensitive paths.
3. **Tamper-Proof Tier-0/Tier-0.5 Receipt:** Exit status of `verify`, `-race -shuffle=on`, `lint`, `deadcode`, offline Semgrep, `gremlins` efficacy, "Verified Red→Green Reproduction" badge (on `change:fix`), any unlocked out-of-scope `owning_paths` callouts, and any `Factory-Test-Change:` callouts.
4. **Review & Cost Receipt:** Rounds run, Critic `same_family` status, prompt-cache hit %, `cache_write_ratio`, and total USD.

## 3. `cmd/reviewctl`: Stateless Review, Golden Eval Schema & Calibration Guardrails

- **Zero-DB Execution:** Embeds an in-process ephemeral `internal/llmproxy` backed by an in-memory `BudgetPort`, defaulting to `--mode=llm_direct` in CI when Docker/`runsc` is unavailable. Ships a safe GitHub Actions `workflow_run` reference workflow (`persist-credentials: false`, API verification of artifact-supplied `pr_number`/`head_sha` for fork PRs, `/factory.yml` + `skills/` loaded from `default_branch`, `os.OpenRoot`/`git cat-file` reads on `head_sha`, never executing untrusted PR head code).
- **Concrete Golden Case Schema (`reviewctl eval`) & Slice 3 Dogfooding Gate (`3.5c`):**
  Used for both Reviewer precision/recall evals and the **Early Writer Solve-Rate Benchmark** (`reviewctl eval --writer` after Milestone 1 / Task `3.5c`, using `FakeAgentAdapter` for deterministic CI smoke + statistical live-LLM `pass@1` over `N` cases). The **Slice 3 Dogfooding Gate (`3.5c`)** requires: **≥ 5 curated Go golden cases** (derived from Slice 0–2 PRs/bugs), **100% deterministic `FakeAgentAdapter` smoke pass**, and a **recorded live-LLM `pass@1` + Reviewer recall baseline** as the non-regression floor for Slices 4–6 (keeping `issue_contract.mode: form` as default for dogfooding, with `lightweight` opt-in per repo):
  ```yaml
  case_id: "go-hmac-timing-01"
  split: "held_out"                                  # calibration | held_out (per-tier matrix: fast | standard | frontier)
  repo: "your-org/sample-repo"
  repo_mirror_path: "testdata/mirrors/sample-repo.git"
  base_sha: "abc1234"
  change_label: "change:fix"
  verify_command: "go test ./..."
  issue_snapshot: { title: "...", body: "..." }     # Used by --writer mode
  patch: "..."                                       # Used by reviewer eval mode
  expected_must_catch_findings:
    - { category: "security", file: "internal/auth/token.go", min_severity: "high", rule_hint: "hmac.Equal" }
  known_false_positive_traps:
    - { file: "internal/auth/token_test.go", pattern: "hardcoded test secret" }
  hidden_acceptance_test_patch: "..."                # Standalone *_eval_test.go applied after Writer finishes to score pass@1
  ```
- **`reviewctl calibrate` SkillOpt Loop & Anti-Bloat Guardrails:**
  - **Minimum recurrence threshold:** `>= 3` validated `review-rating:`, recurring `fingerprint`, or human-rework occurrences (ingested via portable `--feedback-file` exported from `factoryd` `/api/ops/calibration-export` so `reviewctl` stays Zero-DB) before proposing a rule.
  - **Bounded SkillOpt diff operators (`add` / `replace` / `delete`):** Treats `AGENTS.md` and `skills/*.md` as bounded editable state (never wholesale rewrites, explicitly supporting `delete` pruning of stale rules), biasing generated rules toward concrete failure mechanisms and explicit high-risk action blacklists (`"Never do X because Y"`), within a strict 2,000-token ceiling per edited `SKILL.md` / `AGENTS.md` section.
  - **Rejected-edit memory & decoupled extractor:** Tracks rejected candidate diff hashes and eval deltas in `.agents/calibration-rejections.json` to prevent oscillation; uses a configurable `calibrate.extractor_model` decoupled from the target lane executor and bounded by `BudgetPort`.
  - **`held_out` per-tier eval gate:** Every calibration PR **must** attach a per-tier (`fast` / `standard` / `frontier`) `reviewctl eval` proof showing net improvement / non-regression on `held_out` golden cases (not just `calibration` failures). Tier-divergent rules are scoped via `SKILL.md` frontmatter (`applies_to_tiers`) instead of applied globally.

## 4. Dependabot Intake Lane (`internal/factory/intake`) & `CodeQualityPort`

- **Dependabot Contract:** Dependabot Alerts enabled; Dependabot Security Updates & `dependabot.yml` version updates disabled.
- **Grouping & Dependency Resolution (`pkg/core/intake`):** Polls `dependabot/alerts` via ETag + cursor-based `Link` (`after=`) pagination (never `page=`, which returns `400`, and polling all states on `sort=updated` to observe `fixed`/`dismissed`) + optional webhook, groups by `ecosystem | manifest | package | window`, fingerprints into `factory.intake_records`, appends to open un-dispatched Tasks, auto-closes on external resolution, and targets `main` directly. Trusted Dependabot Writers resolve bumped versions cleanly via a per-run scoped `regproxy` token (strictly allowlisted to the alert's ecosystem + target package) + Phase 1b lockfile sync while enforcing the strict manifest/lockfile-only and section-guarded Tier-0 checks.
- **`CodeQualityPort`:** Normalizes GitHub CodeQL / Code Quality REST alerts and offline local SARIF outputs (`golangci-lint`, `deadcode`, `gremlins`, Semgrep `--metrics=off`) into `change_risk` and Reviewer prompts.
