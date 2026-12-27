# ADR-0006: Embedded Host LLM Credential Proxy and Unified BudgetPort

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-26

## Context

Passing raw LLM provider API keys into agent containers allows prompt-injected agents to exfiltrate keys (e.g., via `/proc/1/environ`). Standard LLM SDKs (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`) expect `http://host:port` TCP URLs rather than Unix domain sockets (which also have Gofer quirks under gVisor `runsc`). Moreover, hardcoding a 3-provider enum (`anthropic`/`openai`/`google`) and requiring non-empty API keys blocks OpenAI-compatible gateways (OpenRouter with Zero Data Retention, LiteLLM, Azure/Bedrock/Vertex gateways), keyless local inference endpoints (Ollama, vLLM), and host-proxied OAuth/subscription credentials. On the metering and security sides, Anthropic prompt caching introduces a 4th pricing bucket (`cache_write` at 1.25×–2× input cost), OpenAI streaming omits usage without `stream_options.include_usage`, default Go `http.Client` redirects can leak Authorization headers or bypass allowlists on 3xx responses, and splitting daily budgets across `factory.*` and `review.*` breaks schema isolation.

## Decision Drivers

- Keep real LLM credentials strictly on the host with native TCP SDK compatibility across native Linux/WSL2 `dockerd`, macOS container VMs, and Compose deployments.
- Support arbitrary named LLM providers via open wire protocols (`anthropic`, `openai_chat`, `openai_responses`, `google`), including explicit keyless local endpoints (`auth_mode: none`) and optional rotating host-side OAuth/subscription tokens.
- Prevent endpoint abuse (`/v1/files`, `/v1/batches`), 3xx redirect credential leakage, and cross-lane model escalation (e.g., `intake` calling `frontier`).
- Accurate 4-bucket metering (`input`, `output`, `cache_read`, `cache_write`) across all wire protocols and single `BudgetPort` enforcement on `ops.budget_ledger`.

## Decision

1. **Embedded Host Wire-Protocol Provider Registry (`internal/llmproxy`) & Portable Proxy Addressing:**
   - **Wire-Protocol Provider Registry:** Configure arbitrary named providers under `llm_proxy.providers.<name>` in `factoryd.yaml`, each declaring a `protocol` (`anthropic | openai_chat | openai_responses | google`), `base_url`, and explicit `auth_mode`:
     - `api_key` (default): injects host-side API key from `api_key_env` (required only for providers referenced by enabled model aliases).
     - `none`: explicitly allows keyless local or private-network endpoints (e.g., Ollama, vLLM, local test stubs) without silently skipping them during proxy initialization.
     - `oauth_rotating`: optional host-proxied OAuth/subscription bearer token source refreshed atomically via `atomic.Pointer` on the host so short-lived subscription tokens never enter sandboxes.
   - **Single-Provider Default & Auto Cross-Family Critic:** Only providers referenced by active aliases need credentials; single-provider setups mark `same_family: true` in PR Receipts and automatically enable cross-family Critic when a second provider family is configured.
   - **Dual `--internal` Bridges & Containerized-Daemon Proxy Addressing:** On native Linux or WSL2 with native `dockerd` (systemd), reconcile two isolated Docker `--internal` bridges on startup with `-o com.docker.network.bridge.enable_icc=false` *before* binding: `factory_writer_net` (`10.200.28.1:18080`) and `factory_untrusted_net` (`10.200.29.1:18080`). In containerized-daemon / host-gateway mode (macOS Colima/OrbStack/Docker Desktop or Compose/VM deployments), bind `internal/llmproxy` on the daemon's container network or host-gateway interface and inject the corresponding proxy URL + ephemeral per-run bearer token into sandboxes while preserving identical endpoint, model, and budget enforcement. (`cmd/reviewctl` embeds an in-process ephemeral `llmproxy` with an in-memory `BudgetPort`.)
2. **Proxy Hardening, 3xx Redirect Blocking, 4-Bucket Metering & Prompt-Cache Directives:**
   - Enforce strict path-normalized endpoint allowlist (`/v1/messages`, `/v1/chat/completions`, `/v1/responses`, and anchored `^/v1beta/models/([a-zA-Z0-9._-]+):(generateContent|streamGenerateContent)$`, rejecting `..`/`//`/`%2e`/`%2f`) and strict **per-run model allowlist**.
   - **Block 3xx Redirects (`CheckRedirect`):** Configure both the upstream reverse-proxy HTTP client and `DirectCompletionClient` (`LLMCompletionPort`) with an explicit `CheckRedirect` returning an error on any `3xx` response, preventing upstream redirect SSRF and credential forwarding to untrusted hosts.
   - Perform synchronous pre-flight budget check + per-run concurrency limit (`403` `budget_exhausted` on exhaustion, never `429`), and cancel runs mid-flight if `max_cost_usd_per_task` or `max_tokens_per_run` is breached (emitting a provider SSE `error` event, invoking `AgentExecutionPort.Cancel`, and estimating conservative spend on aborted/timed-out streams; `FlushInterval: -1` + `Unwrap()`/`Flush()` for real-time SSE).
   - Track 4-bucket pricing (`input`, `output`, `cache_read`, `cache_write`) via reloadable `pricing_usd_per_1m` across all configured wire protocols: normalize `uncached_input` per protocol (`openai_chat`/`openai_responses`/`google`: `input - cache_read`; `anthropic`: `input`), inject `stream_options: {"include_usage": true}` **only** on `openai_chat` (`/v1/chat/completions`) when `stream == true`, parse `response.completed` and `response.incomplete` on `openai_responses` (`/v1/responses`), and add Google `thoughtsTokenCount` into output billing (without double-counting OpenAI/Anthropic `output_tokens`). Emit Anthropic `cache_control`, OpenAI `prompt_cache_key`, and rely on Gemini implicit context caching.
3. **Unified `BudgetPort` (`ops.budget_ledger`):** Consolidate reservations (`min(risk_tiered_task_cap, lane_estimate)` using `$2.00` low / `$5.00` medium / `$12.00` high-or-frontier risk-tiered defaults), `claim_epoch` CAS settlement, reconciliation, and `reservation_ttl` expiry in `ops.budget_ledger` (partitioned by `pool = factory | review_external`) behind `BudgetPort` in `internal/ops`, clamped by `factoryd.yaml` hard ceilings.
4. **Tier-0 Network Isolation:** Tier-0 Gate containers run `--network=none` with zero access to `internal/llmproxy`.

## Alternatives Considered

- **Hardcoded 3-provider enum requiring API keys:** Locks out OpenRouter, Ollama/vLLM, corporate gateways, and host-proxied OAuth credentials.
- **Unix domain socket mount for LLM proxy:** Standard LLM SDKs cannot dial `unix://` natively without an in-container TCP→UDS shim, and UDS has `runsc` Gofer quirks.
- **External LiteLLM sidecar as mandatory dependency:** Adds a Python/Redis service instead of keeping `factoryd` a single Go binary (though teams may still point a named `openai_chat` provider at an existing LiteLLM gateway).

## Consequences

- **Positive:** Zero provider-key exposure, arbitrary OpenAI/Anthropic/Google-compatible provider & local-model support, 3xx redirect protection, macOS/Compose proxy portability, accurate 4-bucket cache metering, and clean `BudgetPort` schema isolation.
- **Negative:** Requires maintaining thin wire-protocol proxy handlers, `CheckRedirect` guards, and SSE usage parsers across the four wire protocols in `internal/llmproxy`.

## Revisit Triggers

Revisit if an external enterprise LLM gateway becomes mandatory across all target environments and natively supplies per-run ephemeral tokens, model allowlists, 4-bucket cache metering, and hard spend caps, or if a fifth major LLM wire protocol emerges.
