# ADR-0007: Two-Phase Dependency Provisioning and Per-Repo Cache Volumes

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-10

## Context

Locking dependencies strictly to `base_sha` in Phase 1 breaks whenever a Writer adds a new package or a Dependabot task bumps a dependency inside `proxy_only` / `--network=none` containers. Conversely, sharing a writable `GOCACHE` across untrusted Path A PRs, Writers, and Tier-0 allows `.a` object-file cache poisoning, and running `npm ci` (with lifecycle scripts) or `setup_commands` in a networked Phase 1 container against untrusted PRs allows RCE. Finally, `cp --reflink=auto` silently degrades to a slow full copy on WSL2 `ext4`.

## Decision Drivers

- Support new and bumped dependencies cleanly in Writer and Dependabot lanes without granting general internet egress.
- Prevent intra-repo `GOCACHE` / `node_modules` poisoning and networked lifecycle-script RCE.
- Fast per-run workspace provisioning on WSL2 `ext4`.

## Decision

1. **Trust-Partitioned Caches (Go-First in Slices 0–3):**
   - **Immutable Package Cache (`GOMODCACHE`, plus `npm/_cacache`/wheelhouse in Slice 4+):** Populated solely by **Phase 1 script-disabled fetchers** (`go mod download`, and in Slice 4+ `npm ci --ignore-scripts`, `pip download --only-binary=:all:`) against trusted default-branch lockfiles (plus pre-fetched Dependabot targets). `sandbox.setup_commands` run only in trusted Phase 1, never on untrusted Path A PRs. Mounted **`:ro`** into all Phase 2 containers.
   - **Seeded Ephemeral Build Cache (`GOCACHE`, `node_modules`):** Phase 1 warms a trusted **`:ro` `GOCACHE` baseline snapshot** (`CGO_ENABLED=1` `-race` stdlib); each Phase 2 run seeds an **ephemeral per-run** build cache (`tmpfs`/ext4 copy or `overlayfs` upperdir) from that `:ro` snapshot so Phase 2 runs can never poison future builds.
2. **Host GET-Only Allowlisted Registry Proxy (`internal/agentruntime/regproxy`, Slice 4+) + Phase 1b:** Delivered in **Slice 4** (Task `4.2b`, alongside Dependabot intake, since `sandbox.allow_new_deps` defaults to `false`). Exposes a thin host `GET`/`HEAD`-only proxy **strictly** on `factory_writer_net` (`10.200.28.1:18081`, unreachable from `factory_untrusted_net`) allowlisted to `proxy.golang.org`, `sum.golang.org`, `registry.npmjs.org`, `pypi.org`, and `files.pythonhosted.org` (checksum-verified, blocking `POST`, arbitrary redirects, query strings, non-allowlisted headers, and RFC1918/loopback), using token-in-path routing (`/t/<run_token>/...`, `GOSUMDB="sum.golang.org <url>"`, `module.EscapePath` `!`-encoding, `EscapedPath()` for `@scope%2fpkg`, PEP 503 normalization) and in-flight npm/PyPI response URL rewriting. Default OFF for general Writers (`sandbox.allow_new_deps: false`) unless `factory:allow-new-deps` or `allowed_dep_prefixes` is present; scoped strictly to the alert's ecosystem and target package for Dependabot; enforces a `max_unknown_404_per_run` (default 5 distinct unknown module/package roots returning `404`/`410`/unexpected `4xx`) circuit breaker against vanity-import exfiltration (verified in the Public-Repo Hardening milestone, Task `6.3a`); never merges Writer-fetched npm/PyPI artifacts into the shared default-branch cache; and pairs with Phase 1b lockfile URL normalization/validation and checksum-verified sync before `--network=none` Tier-0.
3. **Fast `ext4` Workspace Clones:** Provision per-run container and pristine host clones via `git init` + `git fetch --depth=1 file://<mirror_path> <base_sha>` (or `--depth=$((dist + 1))` computed from the host bare mirror for open-PR `revise`/`ci_fix`/`rebase`/resume; with `uploadpack.allowReachableSHA1InWant=true` on the host bare mirror) instead of `git clone --local` (which ignores `--depth`) or `cp --reflink=auto`.

## Alternatives Considered

- **Strictly offline Writer with Phase 1b post-Writer sync only:** Safer network boundary during Writer, but prevents the Writer from running `go test` on a newly added package during its inner loop.
- **Writable shared `GOCACHE`:** Faster warm builds, but vulnerable to `.a` object-file poisoning from Path A or compromised Writers.

## Consequences

- **Positive:** Zero build-cache poisoning, full support for new packages and Dependabot bumps, and fast `ext4` checkouts.
- **Negative:** Slightly higher `GOCACHE` cold-build time per run (mitigated by read-only default-branch snapshot overlays on Linux) and periodic cache volume GC.

## Revisit Triggers

Revisit if all managed repos adopt hermetic vendoring (`go mod vendor` / Nix) or if a dedicated internal caching proxy (Athens/Verdaccio) is deployed externally.
