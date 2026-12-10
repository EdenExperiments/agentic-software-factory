.PHONY: all test lint arch-lint deadcode vuln semgrep mutation check-skills secretscan install-hooks db-up db-down check toolchain-check build-sandbox

SHELL := /usr/bin/env bash
GO ?= go
DOCKER ?= docker
SANDBOX_IMAGE ?= ghcr.io/your-org/factory-sandbox-go:local
ARCH_LINT_CONFIG := .arch-lint.yml
SEMGREP_RULES := .semgrep/rules.yml
SKILLS_SYNC_SCRIPT := scripts/check-skills-sync.sh
SECRETSCAN_PKG := ./tools/secretscan
GITHOOKS_DIR := .githooks

all: check

# Run unit and race-detector tests across the module.
test:
	$(GO) test -race -shuffle=on ./...

# Run golangci-lint (includes depguard, forbidigo, gosec, errcheck, exhaustive, etc.).
lint:
	golangci-lint run ./...

# Run go-arch-lint against .arch-lint.yml (Tier 2 -> Tier 1 -> Tier 0 boundary check).
arch-lint:
	go-arch-lint check --arch-file $(ARCH_LINT_CONFIG)

# Run official Go deadcode analyzer.
deadcode:
	deadcode ./...

# Run Go vulnerability scanner.
vuln:
	govulncheck ./...

# Run offline Semgrep SAST rules with telemetry disabled.
semgrep:
	semgrep --config $(SEMGREP_RULES) --metrics=off .

# Run Tier-0 mutation testing (gremlins) when pkg/ contains Go sources.
mutation:
	@if find pkg -name '*.go' 2>/dev/null | grep -q .; then \
		gremlins unleash ./pkg/...; \
	else \
		echo "Skipping mutation: no Go files in pkg/ yet."; \
	fi

# Verify skills/ and .agents/skills/ are synced copies (no symlinks).
check-skills:
	./$(SKILLS_SYNC_SCRIPT)

# Run repository secret scanner (powered by pkg/secretclassifier).
secretscan:
	$(GO) run $(SECRETSCAN_PKG)

# Configure local git to use tracked .githooks/ directory.
install-hooks:
	git config core.hooksPath $(GITHOOKS_DIR)
	@echo "Configured git core.hooksPath -> $(GITHOOKS_DIR)"

# Start local PostgreSQL 17 with 3-schema/4-role init scripts.
db-up:
	$(DOCKER) compose up -d postgres

# Stop local Docker Compose services.
db-down:
	$(DOCKER) compose down

# Build the reproducible Go 1.27 sandbox container image.
build-sandbox:
	$(DOCKER) build -f images/sandbox-go/Dockerfile -t $(SANDBOX_IMAGE) .

# Full local verification suite.
check: lint arch-lint deadcode vuln semgrep check-skills secretscan test

# Task 0.1 Toolchain Spike Status:
#   - Target language: Go 1.27 (go.mod).
#   - Sandbox status: Native Linux `go`, `docker`, and `make` are NOT installed in this WSL2 sandbox.
#   - Host verification: Run `make toolchain-check` on the target Linux/WSL2 host to verify
#     `go` 1.27, `docker compose`, `golangci-lint`, `go-arch-lint` (fallback: `depguard` + `forbidigo`
#     per ADR-0001 if Go 1.27 syntax lags), `deadcode`, `govulncheck`, `gremlins`, and `semgrep`.
toolchain-check:
	@echo "=== Task 0.1 Toolchain Spike Check ==="
	@for bin in $(GO) $(DOCKER) golangci-lint go-arch-lint deadcode govulncheck gremlins semgrep python3; do \
		if command -v "$$bin" >/dev/null 2>&1; then \
			echo "[OK] $$bin: $$(command -v "$$bin")"; \
		else \
			echo "[MISSING] $$bin"; \
		fi; \
	done
	@if command -v $(GO) >/dev/null 2>&1; then $(GO) version; fi
	@if command -v $(DOCKER) >/dev/null 2>&1; then $(DOCKER) compose version || true; fi
