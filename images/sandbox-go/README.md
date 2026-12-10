# `factory-sandbox-go` Container Image

Reproducible, non-root Go `1.27.4` sandbox image used by `factoryd` and `reviewctl` for:

- **Writer / Revise / CI-Fix / Rebase containers** (`opencode serve`, `factory-check`, `factory-exit-wrapper`).
- **Tier-0 / Tier-0.5 `--network=none` verification containers** (`gofmt`, `go test -race`, `golangci-lint`, `go-arch-lint`, `deadcode`, `gremlins`, offline `semgrep`).

## Building Locally

Run from the repository root:

```bash
make build-sandbox
```

Override the target tag or customize build arguments:

```bash
make build-sandbox SANDBOX_IMAGE=ghcr.io/your-org/factory-sandbox-go:local
docker build -f images/sandbox-go/Dockerfile \
  --build-arg UID=$(id -u) \
  --build-arg GID=$(id -g) \
  -t ghcr.io/your-org/factory-sandbox-go:local .
```

### Build Arguments

| Arg | Default | Purpose |
| --- | --- | --- |
| `BASE_IMAGE` | `golang:1.27.4-bookworm@sha256:ce59b414...` | Digest-pinned Go 1.27.4 Debian Bookworm base image |
| `OPENCODE_VERSION` | `v2.5.1` | OpenCode CLI version from `@opencode/cli-linux-{x64,arm64}` (SHA-512 SRI verified) |
| `GOLANGCI_LINT_VERSION` | `v2.16.0` | `golangci-lint` v2 module version |
| `GO_ARCH_LINT_VERSION` | `v1.19.3` | `go-arch-lint` module version |
| `DEADCODE_VERSION` | `v0.54.0` | `golang.org/x/tools/cmd/deadcode` version |
| `GREMLINS_VERSION` | `v0.8.0` | `gremlins` mutation testing CLI version |
| `SEMGREP_VERSION` | `1.189.0` | Offline Semgrep CLI version installed in `/opt/semgrep` venv |
| `UID` / `GID` | `1000` / `1000` | Default `factory:factory` non-root UID and GID |

## Digest Pinning

`factoryd.yaml` (`sandbox.require_digest_pinning: true`) and `/factory.yml` (`sandbox.image`) require `@sha256:<digest>` image references. After pushing the image to your registry, inspect its immutable repo digest:

```bash
docker inspect --format='{{index .RepoDigests 0}}' ghcr.io/your-org/factory-sandbox-go:<tag>
```

For multi-arch registry manifests, you can also inspect the OCI index digest:

```bash
docker buildx imagetools inspect ghcr.io/your-org/factory-sandbox-go:<tag>
```

Paste the resulting `ghcr.io/your-org/factory-sandbox-go@sha256:...` reference into `/factory.yml`.

## Non-Root Container Layout & Mountpoints

The image runs as `USER factory:factory` (`UID=1000`, `GID=1000`, or overridden at runtime via `--user $(id -u):$(id -g)`) and is designed for `--read-only` root filesystems with `tmpfs` and bind mounts:

- `/workspace` (`WORKDIR`) — repository worktree (`:rw` for Writers, `:ro` for Tier-0 & Path A).
- `/output` — bundle export target (`/output/run.bundle` or `/output/run.patch` from `factory-exit-wrapper`).
- `/session` (`XDG_DATA_HOME=/session`) — per-run OpenCode session persistence volume.
- `/tmp` — ephemeral `tmpfs` mounted with `exec` (`--tmpfs /tmp:rw,nosuid,nodev,exec`) so compiled `go test` binaries execute under `--read-only`.
- `/tmp/home` (`HOME=/tmp/home`) — ephemeral `tmpfs` home directory (`XDG_CONFIG_HOME`, `XDG_CACHE_HOME`, `GOLANGCI_LINT_CACHE`).
- `/tmp/gocache` (`GOCACHE=/tmp/gocache`) — ephemeral seeded Go build cache (`GOWORK=off`, `GOTOOLCHAIN=local`).
- `/go/pkg/mod` (`GOMODCACHE=/go/pkg/mod`) — Phase-1 script-disabled Go module cache mounted `:ro`.
- `/opt/semgrep-rules/rules.yml` — offline pinned Semgrep SAST rules baked into the image (`SEMGREP_SEND_METRICS=off`).
- `/usr/local/bin/factory-check` — compact (`<= 150` lines) package-grouped `gofmt` + `go test -race` + `golangci-lint` inner-loop check.
- `/usr/local/bin/factory-exit-wrapper` — auto-commits dirty trees inside `/workspace` and exports `/output/run.bundle` (or `/output/run.patch` fallback).
