# Multi-stage non-root build for factoryd and reviewctl.
# Builder image digest matches images/sandbox-go/Dockerfile; pin RUNTIME_IMAGE by @sha256 in releases.
ARG GO_BUILDER_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
ARG RUNTIME_IMAGE=debian:bookworm-slim
ARG UID=1000
ARG GID=1000

FROM ${GO_BUILDER_IMAGE} AS builder
WORKDIR /src
ENV CGO_ENABLED=0 GOWORK=off GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
RUN mkdir -p /out/bin && \
    go build -trimpath -ldflags="-s -w" -o /out/bin/factoryd ./cmd/factoryd && \
    go build -trimpath -ldflags="-s -w" -o /out/bin/reviewctl ./cmd/reviewctl

FROM ${RUNTIME_IMAGE}
ARG UID
ARG GID
LABEL org.opencontainers.image.title="agentic-software-factory" \
      org.opencontainers.image.source="https://github.com/EdenExperiments/agentic-software-factory"
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git && rm -rf /var/lib/apt/lists/* && \
    groupadd --gid "${GID}" factory && \
    useradd --uid "${UID}" --gid "${GID}" --home-dir /var/lib/factoryd --shell /usr/sbin/nologin factory && \
    mkdir -p /var/lib/factoryd /etc/factoryd && chown -R "${UID}:${GID}" /var/lib/factoryd /etc/factoryd
COPY --from=builder /out/bin/factoryd /usr/local/bin/factoryd
COPY --from=builder /out/bin/reviewctl /usr/local/bin/reviewctl
WORKDIR /var/lib/factoryd
USER factory:factory
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/factoryd"]
CMD ["--help"]
