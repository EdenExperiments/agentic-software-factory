#!/usr/bin/env bash
set -euo pipefail

# Idempotently install pinned local verification & mutation-testing tools
# matching .github/workflows/ci.yml and Makefile targets.

GO="${GO:-go}"
PYTHON="${PYTHON:-python3}"

GOLANGCI_LINT_VERSION="${GOLANGCI_LINT_VERSION:-v2.16.0}"
GO_ARCH_LINT_VERSION="${GO_ARCH_LINT_VERSION:-v1.19.3}"
DEADCODE_VERSION="${DEADCODE_VERSION:-v0.54.0}"
GOVULNCHECK_VERSION="${GOVULNCHECK_VERSION:-v1.11.0}"
GREMLINS_VERSION="${GREMLINS_VERSION:-v0.10.2}"
SEMGREP_VERSION="${SEMGREP_VERSION:-1.190.0}"

LOCAL_BIN="${LOCAL_BIN:-${HOME}/.local/bin}"
SEMGREP_VENV="${SEMGREP_VENV:-${XDG_DATA_HOME:-${HOME}/.local/share}/factory-toolchain/semgrep-venv}"

if ! command -v "$GO" >/dev/null 2>&1; then
  echo "ERROR: '$GO' not found on PATH. Install Go matching go.mod first." >&2
  exit 1
fi

GO_VERSION="$("$GO" env GOVERSION)"
GO_BIN_DIR="$("$GO" env GOBIN)"
if [[ -z "$GO_BIN_DIR" ]]; then
  GO_BIN_DIR="$("$GO" env GOPATH)/bin"
fi
mkdir -p "$GO_BIN_DIR" "$LOCAL_BIN"

sha256_check() {
  local expected="$1"
  local file="$2"
  local actual=""
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file" | awk '{print $1}')"
  else
    echo "ERROR: Neither sha256sum nor shasum found; cannot verify download checksum." >&2
    exit 1
  fi
  if [[ "$actual" != "$expected" ]]; then
    echo "ERROR: SHA256 mismatch for $file (expected $expected, got $actual)." >&2
    exit 1
  fi
}

install_golangci_lint() {
  local ver_no_v="${GOLANGCI_LINT_VERSION#v}"
  local target="${GO_BIN_DIR}/golangci-lint"

  if [[ -x "$target" ]] && "$target" --version 2>/dev/null | grep -q "version ${ver_no_v} "; then
    echo "[SKIP] golangci-lint ${GOLANGCI_LINT_VERSION} already installed at ${target}"
    return 0
  fi

  local goos goarch archive base_url tmpdir expected_sha
  goos="$("$GO" env GOOS)"
  goarch="$("$GO" env GOARCH)"
  archive="golangci-lint-${ver_no_v}-${goos}-${goarch}.tar.gz"
  base_url="https://github.com/golangci/golangci-lint/releases/download/${GOLANGCI_LINT_VERSION}"

  tmpdir="$(mktemp -d)"
  trap 'rm -rf "${tmpdir:-}"' RETURN

  echo "[INSTALL] golangci-lint ${GOLANGCI_LINT_VERSION} (${goos}/${goarch}) -> ${target}"
  curl -fsSL "${base_url}/golangci-lint-${ver_no_v}-checksums.txt" -o "${tmpdir}/checksums.txt"
  curl -fsSL "${base_url}/${archive}" -o "${tmpdir}/${archive}"

  expected_sha="$(awk -v f="$archive" '$2 == f {print $1}' "${tmpdir}/checksums.txt")"
  if [[ -z "$expected_sha" ]]; then
    echo "ERROR: Checksum entry for ${archive} not found in golangci-lint checksums.txt." >&2
    exit 1
  fi
  sha256_check "$expected_sha" "${tmpdir}/${archive}"

  tar -xzf "${tmpdir}/${archive}" -C "${tmpdir}"
  install -m 0755 "${tmpdir}/golangci-lint-${ver_no_v}-${goos}-${goarch}/golangci-lint" "$target"
}

install_go_tool() {
  local bin_name="$1"
  local pkg_path="$2"
  local mod_path="$3"
  local version="$4"
  local target="${GO_BIN_DIR}/${bin_name}"

  if [[ -x "$target" ]]; then
    local version_info installed_go installed_ver
    version_info="$("$GO" version -m "$target" 2>/dev/null || true)"
    installed_go="$(printf '%s\n' "$version_info" | head -n 1 | awk '{print $2}')"
    installed_ver="$(printf '%s\n' "$version_info" | awk -v m="$mod_path" '$1 == "mod" && $2 == m {print $3; exit}')"
    if [[ "$installed_ver" == "$version" && "$installed_go" == "$GO_VERSION" ]]; then
      echo "[SKIP] ${bin_name} ${version} (${installed_go}) already installed at ${target}"
      return 0
    fi
  fi

  echo "[INSTALL] ${bin_name} (${pkg_path}@${version}, ${GO_VERSION}) -> ${target}"
  GOTOOLCHAIN="$GO_VERSION" GOBIN="$GO_BIN_DIR" "$GO" install "${pkg_path}@${version}"
}

install_semgrep() {
  local current_bin=""
  if command -v semgrep >/dev/null 2>&1; then
    current_bin="$(command -v semgrep)"
  elif [[ -x "${LOCAL_BIN}/semgrep" ]]; then
    current_bin="${LOCAL_BIN}/semgrep"
  fi

  if [[ -n "$current_bin" ]]; then
    local current_ver
    current_ver="$("$current_bin" --version 2>/dev/null | head -n 1 | tr -d '[:space:]' || true)"
    if [[ "$current_ver" == "$SEMGREP_VERSION" ]]; then
      echo "[SKIP] semgrep ${SEMGREP_VERSION} already installed at ${current_bin}"
      return 0
    fi
  fi

  if command -v pipx >/dev/null 2>&1; then
    echo "[INSTALL] semgrep ${SEMGREP_VERSION} via pipx"
    pipx install --force "semgrep==${SEMGREP_VERSION}"
    return 0
  fi

  if ! command -v "$PYTHON" >/dev/null 2>&1; then
    echo "ERROR: Neither pipx nor '${PYTHON}' found; cannot install semgrep." >&2
    exit 1
  fi

  echo "[INSTALL] semgrep ${SEMGREP_VERSION} into isolated venv ${SEMGREP_VENV} -> ${LOCAL_BIN}/semgrep"
  mkdir -p "$(dirname "$SEMGREP_VENV")"
  if [[ ! -x "${SEMGREP_VENV}/bin/python" ]]; then
    "$PYTHON" -m venv "$SEMGREP_VENV"
  fi
  "${SEMGREP_VENV}/bin/pip" install --quiet --no-cache-dir "semgrep==${SEMGREP_VERSION}"
  ln -sf "${SEMGREP_VENV}/bin/semgrep" "${LOCAL_BIN}/semgrep"
}

echo "=== Bootstrapping local verification toolchain ==="
echo "Go binary dir : ${GO_BIN_DIR}"
echo "Local bin dir : ${LOCAL_BIN}"

install_golangci_lint
install_go_tool "go-arch-lint" "github.com/fe3dback/go-arch-lint" "github.com/fe3dback/go-arch-lint" "$GO_ARCH_LINT_VERSION"
install_go_tool "deadcode" "golang.org/x/tools/cmd/deadcode" "golang.org/x/tools" "$DEADCODE_VERSION"
install_go_tool "govulncheck" "golang.org/x/vuln/cmd/govulncheck" "golang.org/x/vuln" "$GOVULNCHECK_VERSION"
install_go_tool "gremlins" "github.com/go-gremlins/gremlins/cmd/gremlins" "github.com/go-gremlins/gremlins" "$GREMLINS_VERSION"
install_semgrep

echo ""
echo "=== Bootstrap complete ==="
case ":${PATH}:" in
  *":${GO_BIN_DIR}:"*) ;;
  *) echo "NOTE: Add '${GO_BIN_DIR}' to your PATH: export PATH=\"${GO_BIN_DIR}:\$PATH\"" ;;
esac
if [[ -x "${LOCAL_BIN}/semgrep" ]]; then
  case ":${PATH}:" in
    *":${LOCAL_BIN}:"*) ;;
    *) echo "NOTE: Add '${LOCAL_BIN}' to your PATH: export PATH=\"${LOCAL_BIN}:\$PATH\"" ;;
  esac
fi
