#!/usr/bin/env bash
set -euo pipefail

# Self-contained verification script for images/sandbox-go/{factory-check.sh,exit-wrapper.sh}.
# Executes all tests in temporary directories and cleans up automatically.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FACTORY_CHECK="${SCRIPT_DIR}/factory-check.sh"
EXIT_WRAPPER="${SCRIPT_DIR}/exit-wrapper.sh"

TMP_BASE="$(mktemp -d)"
trap 'rm -rf "${TMP_BASE}"' EXIT

export GOTOOLCHAIN=local

assert_eq() {
  local got="$1" want="$2" msg="$3"
  if [[ "${got}" != "${want}" ]]; then
    echo "FAIL: ${msg}: got='${got}' want='${want}'" >&2
    exit 1
  fi
}

assert_contains() {
  local haystack="$1" needle="$2" msg="$3"
  if ! grep -Fq "${needle}" <<< "${haystack}"; then
    echo "FAIL: ${msg}: expected to find '${needle}'" >&2
    echo "--- output ---" >&2
    printf '%s\n' "${haystack}" >&2
    exit 1
  fi
}

echo "[1/5] Checking shell syntax..."
bash -n "${FACTORY_CHECK}" "${EXIT_WRAPPER}"

echo "[2/5] Testing factory-check.sh grouping, failure reporting, and <= 150 line cap..."
FC_REPO="${TMP_BASE}/fc-repo"
mkdir -p "${FC_REPO}/pkg/ok" "${FC_REPO}/pkg/bad" "${FC_REPO}/pkg/noisy"

cat > "${FC_REPO}/go.mod" <<'EOF'
module example.com/fcverify

go 1.27.4
EOF

cat > "${FC_REPO}/pkg/ok/ok.go" <<'EOF'
package ok

func Add(a, b int) int {
	return a + b
}
EOF

cat > "${FC_REPO}/pkg/ok/ok_test.go" <<'EOF'
package ok

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("unexpected sum")
	}
}
EOF

cat > "${FC_REPO}/pkg/bad/bad.go" <<'EOF'
package bad

func   BadFormat(x int) int {
return x + 1
}
EOF

cat > "${FC_REPO}/pkg/bad/bad_test.go" <<'EOF'
package bad

import "testing"

func TestBad(t *testing.T) {
	if BadFormat(1) != 99 {
		t.Fatal("intentional failure for verification")
	}
}
EOF

# Generate > 180 lines across pkg/noisy to verify strict <= 150 line cap + summary truncation.
cat > "${FC_REPO}/pkg/noisy/noisy.go" <<'EOF'
package noisy

func Noisy() int { return 1 }
EOF

cat > "${FC_REPO}/pkg/noisy/noisy_test.go" <<'EOF'
package noisy

import "testing"

func TestNoisy(t *testing.T) {
	for i := 0; i < 200; i++ {
		t.Logf("diagnostic line %03d", i)
	}
	t.Fatal("noisy failure")
}
EOF

(
  cd "${FC_REPO}"
  git init -q
  git config user.name "Test User"
  git config user.email "test@example.com"
  git add go.mod
  git commit -q -m "base"
  git update-ref refs/factory/base HEAD
)

# Run on passing package explicitly (using --no-race so host without cgo/with cgo both work fast; also test with default race on ok).
ok_out="$(cd "${FC_REPO}" && "${FACTORY_CHECK}" ./pkg/ok)"
assert_contains "${ok_out}" "=== factory-check: PASS" "passing single-package header"
assert_contains "${ok_out}" "[pkg] ./pkg/ok (PASS)" "passing single-package line"

# Run with no arguments to auto-discover all 3 untracked touched packages, expecting FAIL and <= 150 lines.
set +e
all_out="$(cd "${FC_REPO}" && "${FACTORY_CHECK}" 2>&1)"
all_rc=$?
set -e
assert_eq "${all_rc}" "1" "factory-check exits 1 on failure"
line_count="$(printf '%s\n' "${all_out}" | wc -l | tr -d ' ')"
if (( line_count > 150 )); then
  echo "FAIL: factory-check output exceeded 150 lines (${line_count})" >&2
  exit 1
fi
assert_contains "${all_out}" "=== factory-check: FAIL" "failing summary header"
assert_contains "${all_out}" "[pkg] ./pkg/bad (FAIL:" "grouped bad package"
assert_contains "${all_out}" "gofmt:" "gofmt finding grouped"
assert_contains "${all_out}" "[pkg] ./pkg/noisy (FAIL:" "grouped noisy package"
assert_contains "${all_out}" "[pkg] ./pkg/ok (PASS)" "grouped passing package"
assert_contains "${all_out}" "... (+1" "per-package summary truncation"

# Force > 150 total lines across 18 failing packages at the default 150 cap.
for n in $(seq -w 1 18); do
  mkdir -p "${FC_REPO}/pkg/many${n}"
  cat > "${FC_REPO}/pkg/many${n}/many_test.go" <<EOF
package many${n}
import "testing"
func TestFailA(t *testing.T) { t.Fatal("fail A") }
func TestFailB(t *testing.T) { t.Fatal("fail B") }
EOF
done

set +e
trunc_out="$(cd "${FC_REPO}" && "${FACTORY_CHECK}" --no-race 2>&1)"
trunc_rc=$?
set -e
assert_eq "${trunc_rc}" "1" "factory-check exits 1 on multi-pkg failure"
trunc_lines="$(printf '%s\n' "${trunc_out}" | wc -l | tr -d ' ')"
if (( trunc_lines > 150 )); then
  echo "FAIL: truncated factory-check output exceeded 150 lines (${trunc_lines})" >&2
  exit 1
fi
assert_contains "${trunc_out}" "... truncated " "global 150-line truncation notice"

echo "[3/5] Testing exit-wrapper.sh dirty-tree auto-commit + git bundle export + pristine fetch..."
EX_ORIGIN="${TMP_BASE}/ex-origin"
EX_WORK="${TMP_BASE}/ex-work"
EX_OUT="${TMP_BASE}/ex-out"
EX_PRISTINE="${TMP_BASE}/ex-pristine"

mkdir -p "${EX_ORIGIN}" "${EX_OUT}"
(
  cd "${EX_ORIGIN}"
  git init -q
  git config user.name "Origin User"
  git config user.email "origin@example.com"
  echo "base" > README.md
  git add README.md
  git commit -q -m "initial commit"
)
BASE_SHA="$(git -C "${EX_ORIGIN}" rev-parse HEAD)"

# Provision workspace and pristine clone via file:// shallow fetch + refs/factory/base (mirrors host flow).
mkdir -p "${EX_WORK}" "${EX_PRISTINE}"
(
  cd "${EX_WORK}"
  git init -q
  git fetch -q --depth=1 "file://${EX_ORIGIN}" "${BASE_SHA}"
  git checkout -q --detach FETCH_HEAD
  git update-ref refs/factory/base HEAD
)
(
  cd "${EX_PRISTINE}"
  git init -q
  git fetch -q --depth=1 "file://${EX_ORIGIN}" "${BASE_SHA}"
  git checkout -q --detach FETCH_HEAD
)

# Modify tracked file and create untracked file without committing or configuring git user/email.
echo "updated" >> "${EX_WORK}/README.md"
echo "new artifact" > "${EX_WORK}/feature.txt"

FACTORY_WORKSPACE="${EX_WORK}" FACTORY_OUTPUT="${EX_OUT}" "${EXIT_WRAPPER}" >/dev/null
if [[ ! -f "${EX_OUT}/run.bundle" ]]; then
  echo "FAIL: expected ${EX_OUT}/run.bundle to exist" >&2
  exit 1
fi
if [[ -e "${EX_OUT}/run.patch" ]]; then
  echo "FAIL: unexpected ${EX_OUT}/run.patch when bundle succeeded" >&2
  exit 1
fi
assert_eq "$(git -C "${EX_WORK}" status --porcelain)" "" "workspace clean after auto-commit"
assert_eq "$(git -C "${EX_WORK}" log -1 --pretty=%s)" "wip: auto-commit dirty tree before bundle export" "WIP commit message"

# Verify hardened host bundle ingestion into pristine clone.
(
  cd "${EX_PRISTINE}"
  GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
    git -c core.hooksPath=/dev/null -c core.fsmonitor=false \
        -c fetch.fsckObjects=true -c transfer.fsckObjects=true \
        -c core.symlinks=false -c gc.auto=0 \
        -c protocol.allow=never -c protocol.file.allow=always \
        fetch -q "${EX_OUT}/run.bundle" HEAD
  git merge-base --is-ancestor "${BASE_SHA}" FETCH_HEAD
  git checkout -q FETCH_HEAD
)
assert_eq "$(cat "${EX_PRISTINE}/feature.txt")" "new artifact" "pristine clone ingested untracked file from bundle"
assert_contains "$(cat "${EX_PRISTINE}/README.md")" "updated" "pristine clone ingested tracked edit from bundle"

echo "[4/5] Testing exit-wrapper.sh patch fallback when no commit range exists..."
EX_NO_RANGE_OUT="${TMP_BASE}/ex-no-range-out"
git -C "${EX_WORK}" reset --hard -q refs/factory/base
FACTORY_WORKSPACE="${EX_WORK}" FACTORY_OUTPUT="${EX_NO_RANGE_OUT}" "${EXIT_WRAPPER}" >/dev/null
if [[ ! -f "${EX_NO_RANGE_OUT}/run.patch" ]]; then
  echo "FAIL: expected ${EX_NO_RANGE_OUT}/run.patch when no commit range exists" >&2
  exit 1
fi
if [[ -e "${EX_NO_RANGE_OUT}/run.bundle" ]]; then
  echo "FAIL: unexpected run.bundle when no commit range exists" >&2
  exit 1
fi

echo "[5/5] Testing exit-wrapper.sh command wrapper propagation..."
EX_WRAP_OUT="${TMP_BASE}/ex-wrap-out"
set +e
FACTORY_WORKSPACE="${EX_WORK}" FACTORY_OUTPUT="${EX_WRAP_OUT}" "${EXIT_WRAPPER}" \
  bash -c 'echo "from-wrapped-cmd" > "${FACTORY_WORKSPACE}/wrapped.txt"; exit 7' >/dev/null
wrap_rc=$?
set -e
assert_eq "${wrap_rc}" "7" "wrapped command exit code preserved"
if [[ ! -f "${EX_WRAP_OUT}/run.bundle" ]]; then
  echo "FAIL: expected run.bundle after wrapped command exited non-zero" >&2
  exit 1
fi

echo "ALL SANDBOX SCRIPT CHECKS PASSED"
