# ADR-0004: Thin AgentExecutionPort, OpenCode First, and Host-Controlled Sandbox Isolation

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

AI coding harnesses evolve rapidly, and booting a full Docker + OpenCode container for single-shot structured JSON calls (lightweight Review lenses, Critic deduplication, `$0.05` Pre-Write Triage) adds unnecessary startup latency and breaks prompt-cache prefix sharing with direct LLM calls. Simultaneously, running autonomous agents against public GitHub repos requires strict container and credential isolation.

## Decision Drivers

- Harness-agnostic orchestration (`AgentExecutionPort`) + lightweight single-shot JSON port (`LLMCompletionPort`).
- Explicit transport & session-persistence semantics for `opencode serve` and `stdio` adapters.
- Mechanical (not prompt-based) read-only enforcement and tiered container runtime isolation.

## Decision

1. **Dual Execution Ports:**
   - **`AgentExecutionPort` (`internal/agentruntime`):** Run-level coding-agent interface (`Submit`, `Stream`, `Status`, `Cancel`, `GetUsage`, `Capabilities` with `SupportsReattach bool`, `ListModels`) backed by a reusable Adapter Contract Test Suite and a host-side `$0` `TrajectoryWatchdog` on `Stream`.
   - **`LLMCompletionPort` (`internal/llmproxy`, `adapter: llm_direct`):** Thin single-shot `CompleteJSON` interface for lightweight Review lenses, Critic (`adapter: llm_direct`), and Pre-Write Triage without container startup.
2. **Adapter Sequence & Transports:**
   - **`OpenCodeAdapter`:** Drives `opencode serve` (`SupportsReattach: true`) bound to `0.0.0.0:<port>` inside rootful (`runc`/`runsc`) containers protected by a generated `OPENCODE_SERVER_PASSWORD`, dialed directly by the host via `<container_bridge_ip>:<port>` over an `enable_icc=false` `--internal` bridge (while `rootless` Docker/Podman uses `AcpAdapter` over `stdio`), with zero-`ask` `opencode.json` permissions, and per-run host session-volume persistence across Tier-0 retries (fresh session on Review send-backs). `internal/llmproxy` (host-side) is the sole authoritative source for `GetUsage` and budget enforcement.
   - **`AcpAdapter`:** JSON-RPC 2.0 over `stdio` (`SupportsReattach: false`) with protocol-level `session/request_permission` denial for RO lanes.
   - **Structured Harnesses & Prompt Density by Tier:** `OpenCodeAdapter` / `AcpAdapter` remain the default for `fast`/`standard` Writer lanes (which benefit from structured guardrails), while `pkg/agentspecs` differentiates prompt density by model tier (lean declarative constraints for `frontier` vs. procedural scaffolding for `fast`/`standard`).
   - **Future `AntigravityAdapter` & Post-MVP Minimal Bash Adapter:** Isolated subprocess bridge for cross-family Critic reviews, plus an optional Slice 7+ minimal bash-only `AgentExecutionPort` adapter inside the existing container sandbox benchmarked on `frontier` lanes via `reviewctl eval --writer`.
3. **Container Hardening & Runtime Tiering:** Requires **native Linux or WSL2 with native `dockerd` (systemd)** so `factoryd` shares the host network namespace with Docker bridge gateways (Docker Desktop for Windows VM sockets are unsupported and rejected by `factoryd doctor`). Ephemeral non-root (`--user $(id -u):$(id -g)` for rootful `runc`/`runsc`), `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--read-only` rootfs + `tmpfs` (`/tmp:rw,nosuid,nodev,size=...` without `noexec`, `HOME`, `GOCACHE`), `--pids-limit`, `--storage-opt` only when `xfs`+`pquota` is supported (off on WSL2 `ext4`), digest-pinned images. Use `runc` (`docker`) for trusted Writers (private/trusted repos in Slices 0–3); **gVisor (`runsc`)** or rootless Docker/Podman for untrusted Path A public PRs (gated in the Public-Repo Hardening milestone, Task `6.3b`, and benchmarked on WSL2).
4. **Three-Layer RO Isolation:** `:ro` workspace + `tmpfs` caches, `deny`-default adapter permissions, and host bare-mirror ref verification (alongside ADRs `0005`–`0008`).

## Alternatives Considered

- **Booting Docker + OpenCode for every lens/Critic call:** Slow and prevents prompt-cache prefix sharing across lightweight structured lenses.
- **Host-native bare-metal execution:** Exposes host filesystem, Postgres, and credentials to prompt-injected agents.

## Consequences

- **Positive:** Fast single-shot lenses/triage with high prompt-cache reuse, clean session resume on Tier-0 retries, and strong runtime isolation for Path A PRs.
- **Negative:** Requires maintaining both `AgentExecutionPort` and `LLMCompletionPort` plus benchmarking `runsc` I/O on WSL2.

## Revisit Triggers

Revisit if `runsc` on WSL2 exhibits prohibitive `go test` I/O overhead (switch Path A to rootless Podman with `userns-remap`) or if OpenCode deprecates `opencode serve` in favor of ACP exclusively.
