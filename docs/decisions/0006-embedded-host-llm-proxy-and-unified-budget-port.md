# ADR-0006: Embedded Host LLM Credential Proxy and Unified BudgetPort

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

Passing raw LLM provider API keys into agent containers allows prompt-injected agents to exfiltrate keys (e.g., via `/proc/1/environ`). Standard LLM SDKs (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`) expect `http://host:port` TCP URLs rather than Unix domain sockets (which also have Gofer quirks under gVisor `runsc`). Moreover, Anthropic prompt caching introduces a 4th pricing bucket (`cache_write` at 1.25×–2× input cost), OpenAI streaming omits usage without `stream_options.include_usage`, and splitting daily budgets across `factory.*` and `review.*` breaks schema isolation.

## Decision Drivers

- Keep real LLM provider keys strictly on the host with native TCP SDK compatibility under Docker and `runsc`.
- Prevent endpoint abuse (`/v1/files`, `/v1/batches`) and cross-lane model escalation (e.g., `intake` calling `frontier`).
- Accurate 4-bucket metering (`input`, `output`, `cache_read`, `cache_write`) across Anthropic, OpenAI, and Google.
- Single `BudgetPort` on `ops.budget_ledger` with reservation sizing and orphan TTL expiry.

## Decision

1. **Mandatory Embedded Host Proxy (`internal/llmproxy`) on Dual `--internal` Bridges (`enable_icc=false`):** Requires native Linux or WSL2 with native `dockerd` (systemd). Reconcile two isolated Docker `--internal` bridges on startup with `-o com.docker.network.bridge.enable_icc=false` *before* binding: `factory_writer_net` (`10.200.28.1:18080`) and `factory_untrusted_net` (`10.200.29.1:18080`). Containers receive only an ephemeral per-run bearer token; `internal/llmproxy` injects real upstream keys on the host and is **single-provider-capable by default** (only requiring API key env vars for providers referenced by configured model aliases; marking `same_family: true` in PR Receipts and automatically enabling cross-family Critic when a second provider is configured). (`cmd/reviewctl` embeds an in-process ephemeral `llmproxy` with an in-memory `BudgetPort`.)
2. **Proxy Hardening, 4-Bucket Metering & Prompt-Cache Directives:**
   - Enforce strict path-normalized endpoint allowlist (`/v1/messages`, `/v1/chat/completions`, `/v1/responses`, and anchored `^/v1beta/models/([a-zA-Z0-9._-]+):(generateContent|streamGenerateContent)$`, rejecting `..`/`//`/`%2e`/`%2f`) and strict **per-run model allowlist**.
   - Perform synchronous pre-flight budget check + per-run concurrency limit (`403` `budget_exhausted` on exhaustion, never `429`), and cancel runs mid-flight if `max_cost_usd_per_task` or `max_tokens_per_run` is breached (emitting a provider SSE `error` event, invoking `AgentExecutionPort.Cancel`, and estimating conservative spend on aborted/timed-out streams; `FlushInterval: -1` + `Unwrap()`/`Flush()` for real-time SSE).
   - Track 4-bucket pricing (`input`, `output`, `cache_read`, `cache_write`) via reloadable `pricing_usd_per_1m` across Anthropic, OpenAI (`gpt-5.2`), and Google Gemini: normalize `uncached_input` per provider (`OpenAI/Gemini: input - cache_read`), inject `stream_options: {"include_usage": true}` **only** on `/v1/chat/completions` when `stream == true`, parse `response.completed` and `response.incomplete` on `/v1/responses`, and add Gemini `thoughtsTokenCount` into output billing (without double-counting OpenAI/Anthropic `output_tokens`). Emit Anthropic `cache_control`, OpenAI `prompt_cache_key`, and use Gemini implicit context caching.
3. **Unified `BudgetPort` (`ops.budget_ledger`):** Consolidate reservations (`min(risk_tiered_task_cap, lane_estimate)` using `$2.00` low / `$5.00` medium / `$12.00` high-or-frontier risk-tiered defaults), `claim_epoch` CAS settlement, reconciliation, and `reservation_ttl` expiry in `ops.budget_ledger` (partitioned by `pool = factory | review_external`) behind `BudgetPort` in `internal/ops`, clamped by `factoryd.yaml` hard ceilings.
4. **Tier-0 Network Isolation:** Tier-0 Gate containers run `--network=none` with zero access to `internal/llmproxy`.

## Alternatives Considered

- **Unix domain socket mount for LLM proxy:** Standard LLM SDKs cannot dial `unix://` natively without an in-container TCP→UDS shim, and UDS has `runsc` Gofer quirks.
- **External LiteLLM sidecar:** Adds a Python/Redis service instead of keeping `factoryd` a single Go binary.

## Consequences

- **Positive:** Zero provider-key exposure, native SDK compatibility, accurate 4-bucket cache metering, and clean `BudgetPort` schema isolation.
- **Negative:** Requires maintaining thin transparent proxy handlers and SSE usage parsers for supported providers in `internal/llmproxy`.

## Revisit Triggers

Revisit if an external enterprise LLM gateway (LiteLLM/Portkey) is already mandatory and provides per-run ephemeral tokens, model allowlists, and hard spend caps.
