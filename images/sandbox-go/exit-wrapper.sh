#!/usr/bin/env bash
set -euo pipefail

# Hardened sandbox exit wrapper:
# 1. Auto-commits uncommitted dirty tree edits inside /workspace into a WIP commit.
# 2. Exports git bundle refs/factory/base..HEAD to /output/run.bundle.
# 3. Falls back to exporting git diff refs/factory/base > /output/run.patch when
#    no commit range exists.
# Never reads or modifies host git configuration and never prints secrets.

WORKSPACE_DIR="${FACTORY_WORKSPACE:-/workspace}"
OUTPUT_DIR="${FACTORY_OUTPUT:-/output}"
BASE_REF="${FACTORY_BASE_REF:-refs/factory/base}"

wgit() {
  GIT_CONFIG_GLOBAL=/dev/null git -c "safe.directory=${WORKSPACE_DIR}" "$@"
}

export_workspace() {
  if [[ ! -d "${WORKSPACE_DIR}" ]]; then
    echo "factory-exit-wrapper: workspace directory does not exist: ${WORKSPACE_DIR}" >&2
    return 1
  fi

  cd "${WORKSPACE_DIR}"

  if ! wgit rev-parse --git-dir >/dev/null 2>&1; then
    echo "factory-exit-wrapper: not a git repository: ${WORKSPACE_DIR}" >&2
    return 1
  fi

  if ! wgit rev-parse --verify "${BASE_REF}^{commit}" >/dev/null 2>&1; then
    echo "factory-exit-wrapper: missing base ref: ${BASE_REF}" >&2
    return 1
  fi

  mkdir -p "${OUTPUT_DIR}"

  local dirty_status
  dirty_status="$(wgit status --porcelain)"
  if [[ -n "${dirty_status}" ]]; then
    if [[ -z "$(wgit config --local --get user.name 2>/dev/null || true)" ]]; then
      wgit config --local user.name "Factory Sandbox"
    fi
    if [[ -z "$(wgit config --local --get user.email 2>/dev/null || true)" ]]; then
      wgit config --local user.email "factory-sandbox@localhost"
    fi

    wgit add -A
    if ! wgit diff --cached --quiet; then
      wgit commit --no-verify -m "wip: auto-commit dirty tree before bundle export" >/dev/null
    fi
  fi

  local commit_count
  commit_count="$(wgit rev-list --count "${BASE_REF}..HEAD" 2>/dev/null || echo 0)"
  if [[ "${commit_count}" =~ ^[0-9]+$ ]] && (( commit_count > 0 )); then
    local bundle_tmp="${OUTPUT_DIR}/run.bundle.tmp"
    local bundle_out="${OUTPUT_DIR}/run.bundle"
    rm -f "${bundle_tmp}"
    if wgit bundle create "${bundle_tmp}" "${BASE_REF}..HEAD" >/dev/null 2>&1; then
      mv -f "${bundle_tmp}" "${bundle_out}"
      rm -f "${OUTPUT_DIR}/run.patch"
      echo "factory-exit-wrapper: exported ${bundle_out} (${commit_count} commit(s))"
      return 0
    fi
    rm -f "${bundle_tmp}"
  fi

  local patch_tmp="${OUTPUT_DIR}/run.patch.tmp"
  local patch_out="${OUTPUT_DIR}/run.patch"
  rm -f "${patch_tmp}"
  wgit diff "${BASE_REF}" > "${patch_tmp}"
  mv -f "${patch_tmp}" "${patch_out}"
  echo "factory-exit-wrapper: no commit range; exported ${patch_out}"
  return 0
}

if [[ $# -gt 0 ]]; then
  cmd_rc=0
  set +e
  "$@"
  cmd_rc=$?
  set -e
  export_workspace || true
  exit "${cmd_rc}"
fi

export_workspace
