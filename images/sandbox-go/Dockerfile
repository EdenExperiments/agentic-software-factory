ARG BASE_IMAGE=golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34
ARG GOLANGCI_LINT_VERSION=v2.16.0
ARG GO_ARCH_LINT_VERSION=v1.19.3
ARG DEADCODE_VERSION=v0.54.0
ARG GREMLINS_VERSION=v0.8.0
ARG OPENCODE_VERSION=v2.5.1
ARG SEMGREP_VERSION=1.189.0
ARG UID=1000
ARG GID=1000

FROM ${BASE_IMAGE} AS tools-builder

ARG TARGETARCH
ARG GOLANGCI_LINT_VERSION
ARG GO_ARCH_LINT_VERSION
ARG DEADCODE_VERSION
ARG GREMLINS_VERSION
ARG OPENCODE_VERSION

ENV CGO_ENABLED=0 \
    GOBIN=/out/bin \
    GOWORK=off

RUN mkdir -p /out/bin && \
    go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}" && \
    go install "github.com/fe3dback/go-arch-lint@${GO_ARCH_LINT_VERSION}" && \
    go install "golang.org/x/tools/cmd/deadcode@${DEADCODE_VERSION}" && \
    go install "github.com/go-gremlins/gremlins/cmd/gremlins@${GREMLINS_VERSION}"

RUN set -eux; \
    arch="${TARGETARCH:-$(dpkg --print-architecture)}"; \
    case "${arch}" in \
      amd64) oc_arch="x64" ;; \
      arm64) oc_arch="arm64" ;; \
      *) echo "Unsupported TARGETARCH: ${arch}" >&2; exit 1 ;; \
    esac; \
    oc_ver="${OPENCODE_VERSION#v}"; \
    tmpdir="$(mktemp -d)"; \
    meta_url="https://registry.npmjs.org/@opencode/cli-linux-${oc_arch}/${oc_ver}"; \
    curl -fsSL "${meta_url}" -o "${tmpdir}/meta.json"; \
    python3 -c 'import base64, hashlib, json, sys, urllib.request; d = json.load(open(sys.argv[1]))["dist"]; data = urllib.request.urlopen(d["tarball"], timeout=120).read(); ig = d.get("integrity", ""); exp = ig[7:] if ig.startswith("sha512-") else ""; act = base64.b64encode(hashlib.sha512(data).digest()).decode("ascii"); assert (exp and act == exp) or (not exp and d.get("shasum") == hashlib.sha1(data).hexdigest()), "integrity check failed"; open(sys.argv[2], "wb").write(data)' "${tmpdir}/meta.json" "${tmpdir}/opencode.tgz"; \
    tar -xzf "${tmpdir}/opencode.tgz" -C "${tmpdir}" package/bin/opencode; \
    install -m 0755 "${tmpdir}/package/bin/opencode" /out/bin/opencode; \
    rm -rf "${tmpdir}"

FROM ${BASE_IMAGE}

ARG SEMGREP_VERSION
ARG UID
ARG GID

LABEL org.opencontainers.image.title="factory-sandbox-go" \
      org.opencontainers.image.description="Reproducible non-root Go 1.27.4 sandbox image with OpenCode, Tier-0/0.5 linters, and offline Semgrep rules" \
      org.opencontainers.image.source="https://github.com/EdenExperiments/agentic-software-factory"

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      jq \
      python3 \
      python3-venv && \
    rm -rf /var/lib/apt/lists/*

RUN python3 -m venv /opt/semgrep && \
    /opt/semgrep/bin/pip install --no-cache-dir --upgrade "pip>=24.0" && \
    /opt/semgrep/bin/pip install --no-cache-dir "semgrep==${SEMGREP_VERSION}" && \
    chmod -R a+rX /opt/semgrep && \
    ln -sf /opt/semgrep/bin/semgrep /usr/local/bin/semgrep

COPY --from=tools-builder /out/bin/ /usr/local/bin/

RUN mkdir -p /opt/semgrep-rules && chmod 0755 /opt/semgrep-rules
COPY .semgrep/rules.yml /opt/semgrep-rules/rules.yml
COPY images/sandbox-go/factory-check.sh /usr/local/bin/factory-check
COPY images/sandbox-go/exit-wrapper.sh /usr/local/bin/factory-exit-wrapper
RUN chmod 0644 /opt/semgrep-rules/rules.yml && \
    chmod 0755 /usr/local/bin/factory-check /usr/local/bin/factory-exit-wrapper

RUN set -eux; \
    if ! getent group "${GID}" >/dev/null 2>&1; then \
      groupadd --gid "${GID}" factory; \
    else \
      existing_group="$(getent group "${GID}" | cut -d: -f1)"; \
      if [ "${existing_group}" != "factory" ]; then \
        groupmod -n factory "${existing_group}"; \
      fi; \
    fi; \
    if ! getent passwd "${UID}" >/dev/null 2>&1; then \
      useradd --uid "${UID}" --gid "${GID}" --home-dir /tmp/home --shell /bin/bash --no-create-home factory; \
    else \
      existing_user="$(getent passwd "${UID}" | cut -d: -f1)"; \
      if [ "${existing_user}" != "factory" ]; then \
        usermod -l factory -d /tmp/home -s /bin/bash "${existing_user}"; \
      fi; \
    fi; \
    git config --system --add safe.directory '*' && \
    mkdir -p /workspace /output /session /tmp/home /tmp/gocache /go/pkg/mod && \
    chown -R "${UID}:${GID}" /workspace /output /session /tmp/home /tmp/gocache && \
    chmod 0755 /workspace /output /session /tmp/home /tmp/gocache /go/pkg/mod

ENV GOWORK=off \
    GOTOOLCHAIN=local \
    HOME=/tmp/home \
    GOCACHE=/tmp/gocache \
    GOMODCACHE=/go/pkg/mod \
    XDG_DATA_HOME=/session \
    XDG_CONFIG_HOME=/tmp/home/.config \
    XDG_CACHE_HOME=/tmp/home/.cache \
    GOLANGCI_LINT_CACHE=/tmp/home/.cache/golangci-lint \
    SEMGREP_SEND_METRICS=off \
    SEMGREP_ENABLE_VERSION_CHECK=0 \
    PATH="/usr/local/go/bin:/go/bin:/opt/semgrep/bin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

WORKDIR /workspace
USER factory:factory

CMD ["/bin/bash"]
