# ADR-0004: Thin AgentExecutionPort, OpenCode First, and Host-Controlled Sandbox Isolation

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-26

## Context

AI coding harnesses evolve rapidly, and booting a full Docker + OpenCode container for single-shot structured JSON calls (lightweight Review lenses, Critic deduplication, `$0.05` Pre-Write Triage) adds unnecessary startup latency and breaks prompt-cache prefix sharing with direct LLM calls. Simultaneously, restricting execution to a single wired adapter (`OpenCodeAdapter`) and native-Linux-`dockerd`-only bridge IP binding blocks teams using ACP, Claude Code, or Codex harnesses, blocks macOS (Colima/OrbStack/Docker Desktop) and containerized Docker Compose deployments, and prevents running DB-backed integration tests (e.g., `postgres_e2e_test.go`) inside zero-egress sandboxes. Long-running agent sessions also suffer silent specification drift when harness auto-compaction triggers unexpectedly.

## Decision Drivers

- Harness-agnostic per-lane orchestration (`AgentExecutionPort` registry) + lightweight single-shot JSON port (`LLMCompletionPort`).
- Portable sandbox execution across native Linux/WSL2 `dockerd`, macOS container VMs, and containerized Compose stacks behind an internal `SandboxProvider` seam.
- Explicit transport, image-immutability (`--pull=never`), process-containment (`PR_SET_CHILD_SUBREAPER`), and proactive pre-compaction session-retirement semantics.
- Mechanical (not prompt-based) read-only enforcement, tiered container runtime isolation, and zero-egress ephemeral test-service sidecars for integration tests.

## Decision

1. **Dual Execution Ports & Per-Lane Adapter Registry:**
   - **`AgentExecutionPort` (`internal/agentruntime`):** Run-level coding-agent interface (`Submit`, `Stream`, `Status`, `Cancel`, `GetUsage`, `Capabilities` with `SupportsReattach bool`, `ListModels`) backed by a reusable Adapter Contract Test Suite and a host-side `$0` `TrajectoryWatchdog` on `Stream`.
   - **Per-Lane Adapter Registry:** `internal/factory` holds a registry (`map[config.AdapterType]AgentExecutionPort`) wired in `cmd/factoryd` so each lane in `/factory.yml` selects its configured harness independently (enabling cross-vendor Writer/Reviewer harness pairs).
   - **`LLMCompletionPort` (`internal/llmproxy`, `adapter: llm_direct`):** Thin single-shot `CompleteJSON` interface for lightweight Review lenses, Critic (`adapter: llm_direct`), and Pre-Write Triage without container startup.
2. **Multi-Harness Adapters, Transports & Proactive Session Retirement:**
   - **`OpenCodeAdapter`:** Drives `opencode serve` (`SupportsReattach: true`) bound to `0.0.0.0:<port>` inside rootful (`runc`/`runsc`) containers protected by a generated `OPENCODE_SERVER_PASSWORD`, dialed via `<container_bridge_ip>:<port>` over an `enable_icc=false` `--internal` bridge (or container-network service address in containerized-daemon mode), with zero-`ask` `opencode.json` permissions and per-run host session-volume persistence across Tier-0 retries (fresh session on Review send-backs). `internal/llmproxy` (host-side) is the sole authoritative source for `GetUsage` and budget enforcement.
   - **`AcpAdapter`:** JSON-RPC 2.0 NDJSON over `stdio` (`SupportsReattach: false`) with protocol-level `session/request_permission` denial for RO lanes (also used on rootless Docker/Podman).
   - **Headless CLI Adapters (`claude_code`, `codex`):** First-class containerized headless CLI adapters routed strictly through `internal/llmproxy` and validated by the same Adapter Contract Test Suite, enabling teams to run existing harnesses without wrapping TUI internals.
   - **Proactive Pre-Compaction Session Retirement:** Rather than letting harness auto-compaction silently drop acceptance criteria or guardrails during long runs, `TrajectoryWatchdog` tracks context-window utilization against a configurable pre-compaction watermark; upon breach, it triggers a bounded `## Durable Handoff` summary, retires the session cleanly, and rotates to a fresh session with the verbatim issue specification and non-goals re-pinned.
   - **Prompt Density by Tier & Future Adapters:** `pkg/agentspecs` differentiates prompt density by model tier (lean declarative constraints for `frontier` vs. procedural scaffolding for `fast`/`standard`). `AntigravityAdapter` and a benchmarked minimal bash-only adapter remain Post-MVP (Slice 7+).
3. **Portable Sandbox Isolation (`SandboxProvider`), Hardening & Ephemeral Test-Service Sidecars:**
   - **Deployment Modes & `SandboxProvider` Seam:** `internal/agentruntime` encapsulates container lifecycle behind an internal `SandboxProvider` seam supporting:
     1. *Native Linux / WSL2 `dockerd` mode (default on Linux):* `factoryd` shares the host network namespace and binds proxies directly to the reconciled dual `--internal` (`enable_icc=false`) bridge gateways.
     2. *Containerized-daemon / host-gateway mode:* Unblocks macOS (Colima/OrbStack/Docker Desktop) and Docker Compose / VM deployments by running `factoryd` on the shared `--internal` Docker network(s) (or dialing `host.docker.internal` / explicit host-gateway address with identical ephemeral per-run bearer tokens and container-side isolation).
   - **Container & Process Hardening:** Ephemeral non-root (`--user $(id -u):$(id -g)` for rootful `runc`/`runsc`), `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--read-only` rootfs + `tmpfs` (`/tmp:rw,nosuid,nodev,size=...` without `noexec`, `HOME`, `GOCACHE`), `--pids-limit`, `--storage-opt` only when `xfs`+`pquota` is supported (off on WSL2 `ext4`), digest-pinned `@sha256:...` images launched strictly with **`--pull=never`** (after upfront image verification/pre-pull so runtime launches never make implicit registry requests), and Linux **`PR_SET_CHILD_SUBREAPER`** inside sandbox entrypoints/host subprocess helpers so orphaned tool subprocesses are deterministically reaped on cancellation or timeout.
   - **Opt-In Zero-Egress Ephemeral Test-Service Sidecar:** `/factory.yml` may declare an allowlisted, digest-pinned, zero-egress test service (e.g., an empty `postgres:17@sha256:...` container) attached solely to a dedicated per-run `--internal` network alongside the Writer and Tier-0 containers. The sidecar is destroyed with the run and never exposes host sockets, production data, or internet egress — enabling repositories (including `agentic-software-factory` itself) to execute DB-backed integration tests inside sandboxes.
   - **Runtime Tiering:** Use `runc` (`docker`) for trusted Writers (private/trusted repos through Slice 3B); **gVisor (`runsc`)** or rootless Docker/Podman for untrusted Path A public PRs (gated in the Public-Repo Hardening milestone, Task `6.3b`, and benchmarked on WSL2).
4. **Three-Layer RO Isolation:** `:ro` workspace + `tmpfs` caches, `deny`-default adapter permissions, and host bare-mirror ref verification (alongside ADRs `0005`–`0009`).

## Alternatives Considered

- **Booting Docker + OpenCode for every lens/Critic call:** Slow and prevents prompt-cache prefix sharing across lightweight structured lenses.
- **Native-Linux-`dockerd`-only bridge binding with no containerized/host-gateway mode:** Hard-blocks macOS developers and standard Docker Compose deployments.
- **Mounting `/var/run/docker.sock` inside sandboxes for integration tests (`testcontainers`):** Grants root-equivalent host takeover to prompt-injected agents.
- **Relying on harness auto-compaction during long episodes:** Silently erodes acceptance criteria and non-goal constraints mid-run.
- **Host-native bare-metal execution:** Exposes host filesystem, Postgres, and credentials to prompt-injected agents.

## Consequences

- **Positive:** Multi-harness per-lane flexibility, macOS and Docker Compose portability, zero implicit image pulls (`--pull=never`), clean orphan reaping (`PR_SET_CHILD_SUBREAPER`), spec-preserving long-episode rotation, and zero-egress DB integration testing inside sandboxes.
- **Negative:** Requires maintaining the adapter contract suite across OpenCode, ACP, and headless CLI adapters, plus lifecycle cleanup for per-run ephemeral service networks.

## Revisit Triggers

Revisit if `runsc` on WSL2 exhibits prohibitive `go test` I/O overhead (switch Path A to rootless Podman with `userns-remap`), if OpenCode deprecates `opencode serve` in favor of ACP exclusively, when opting frontend/UI repos into the containerized `sandbox-ui` WebCodecs H.264 + Playwright sidecar (Slice `7.1`, never rewritten in Go), or when adding remote cloud `SandboxProvider` backends (E2B, Daytona, Modal, Kubernetes Jobs in Slice `7.6`, which must persist checkpoint/shutdown deadlines and exclusions in Postgres before calling cloud APIs, separate ordinary checkpoint/shutdown/recovery paths, and never equate provider API timeouts with confirmed retirement).
