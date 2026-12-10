#!/usr/bin/env bash
set -euo pipefail

# Compact inner-loop check wrapper for Writers inside the sandbox.
# Runs gofmt -l, go test (-race when CGO enabled), and golangci-lint (when config exists)
# on touched Go packages (or explicit targets), grouped by package and capped at <= 150 lines.

MAX_LINES_CEILING=150
max_lines="${FACTORY_CHECK_MAX_LINES:-150}"
if [[ ! "${max_lines}" =~ ^[0-9]+$ ]] || (( max_lines < 10 )); then
  max_lines=150
fi
if (( max_lines > MAX_LINES_CEILING )); then
  max_lines="${MAX_LINES_CEILING}"
fi

no_race=0
raw_targets=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --no-race)
      no_race=1
      shift
      ;;
    --max-lines)
      if [[ $# -lt 2 ]]; then
        echo "factory-check: --max-lines requires an integer argument" >&2
        exit 2
      fi
      max_lines="$2"
      if [[ ! "${max_lines}" =~ ^[0-9]+$ ]] || (( max_lines < 10 )); then
        echo "factory-check: invalid --max-lines value: ${max_lines}" >&2
        exit 2
      fi
      if (( max_lines > MAX_LINES_CEILING )); then
        max_lines="${MAX_LINES_CEILING}"
      fi
      shift 2
      ;;
    -h|--help)
      cat <<'EOF'
Usage: factory-check [--no-race] [--max-lines N] [pkg-or-path ...]

Runs gofmt -l, go test -race, and golangci-lint (if configured) on touched Go
packages or explicit targets. Output is grouped by package and capped at <= 150 lines.
EOF
      exit 0
      ;;
    --)
      shift
      while [[ $# -gt 0 ]]; do
        raw_targets+=("$1")
        shift
      done
      ;;
    *)
      raw_targets+=("$1")
      shift
      ;;
  esac
done

wgit() {
  git -c "safe.directory=*" "$@"
}

REPO_ROOT="$(wgit rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "${REPO_ROOT}"

normalize_target() {
  local item="$1"
  if [[ "${item}" == "./..." || "${item}" == "..." ]]; then
    echo "./..."
    return
  fi
  if [[ "${item}" == *.go ]]; then
    local d
    d="$(dirname "${item}")"
    if [[ "${d}" == "." ]]; then
      echo "."
    elif [[ "${d}" == ./* ]]; then
      echo "${d}"
    else
      echo "./${d}"
    fi
    return
  fi
  if [[ -d "${item}" ]]; then
    item="${item%/}"
    if [[ -z "${item}" || "${item}" == "." ]]; then
      echo "."
    elif [[ "${item}" == ./* ]]; then
      echo "${item}"
    else
      echo "./${item}"
    fi
    return
  fi
  echo "${item}"
}

targets=()
if [[ ${#raw_targets[@]} -gt 0 ]]; then
  for t in "${raw_targets[@]}"; do
    targets+=("$(normalize_target "${t}")")
  done
else
  touched_files=""
  if wgit rev-parse --verify HEAD >/dev/null 2>&1; then
    if wgit rev-parse --verify refs/factory/base >/dev/null 2>&1; then
      touched_files+="$(wgit diff --name-only refs/factory/base HEAD 2>/dev/null || true)"$'\n'
    fi
    touched_files+="$(wgit diff --name-only 2>/dev/null || true)"$'\n'
    touched_files+="$(wgit diff --cached --name-only 2>/dev/null || true)"$'\n'
  fi
  if wgit rev-parse --git-dir >/dev/null 2>&1; then
    touched_files+="$(wgit ls-files --others --exclude-standard 2>/dev/null || true)"$'\n'
  fi

  declare -A seen_dirs=()
  while IFS= read -r rel_file; do
    [[ -z "${rel_file}" ]] && continue
    [[ "${rel_file}" == *.go ]] || continue
    dir="$(dirname "${rel_file}")"
    [[ -d "${dir}" ]] || continue
    if ! find "${dir}" -maxdepth 1 -name '*.go' -print -quit | grep -q .; then
      continue
    fi
    if [[ "${dir}" == "." ]]; then
      pkg_ref="."
    else
      pkg_ref="./${dir}"
    fi
    if [[ -z "${seen_dirs[${pkg_ref}]+x}" ]]; then
      seen_dirs["${pkg_ref}"]=1
      targets+=("${pkg_ref}")
    fi
  done <<< "${touched_files}"

  if [[ ${#targets[@]} -eq 0 ]]; then
    if [[ -f "go.mod" ]] || find . -maxdepth 3 -name '*.go' -not -path './.git/*' -print -quit | grep -q .; then
      targets=("./...")
    else
      echo "=== factory-check: PASS (0 Go packages) ==="
      exit 0
    fi
  fi
fi

# Deduplicate targets deterministically.
mapfile -t targets < <(printf '%s\n' "${targets[@]}" | awk '!seen[$0]++' | LC_ALL=C sort)

tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

# Resolve package metadata with go list -e -json so syntax errors don't abort discovery.
set +e
go list -e -json "${targets[@]}" > "${tmp_dir}/golist.json" 2> "${tmp_dir}/golist.err"
golist_rc=$?
set -e

mapfile -t go_files < <(
  python3 - "${tmp_dir}/golist.json" "${REPO_ROOT}" "${targets[@]}" <<'PY'
import json
import os
import sys

golist_path, repo_root, *targets = sys.argv[1:]
dirs = []
seen_dirs = set()

if os.path.exists(golist_path):
    with open(golist_path, "r", encoding="utf-8", errors="replace") as fh:
        raw = fh.read()
    dec = json.JSONDecoder()
    idx = 0
    n = len(raw)
    while idx < n:
        while idx < n and raw[idx].isspace():
            idx += 1
        if idx >= n:
            break
        try:
            obj, next_idx = dec.raw_decode(raw, idx)
            idx = next_idx
        except json.JSONDecodeError:
            break
        d = obj.get("Dir")
        if d and d not in seen_dirs and os.path.isdir(d):
            seen_dirs.add(d)
            dirs.append(d)

if not dirs:
    for t in targets:
        if t == "./...":
            for cur, subdirs, files in os.walk(repo_root):
                subdirs[:] = [s for s in subdirs if s not in (".git", "vendor", "testdata", "node_modules")]
                if any(f.endswith(".go") for f in files) and cur not in seen_dirs:
                    seen_dirs.add(cur)
                    dirs.append(cur)
        else:
            cand = os.path.normpath(os.path.join(repo_root, t))
            if os.path.isdir(cand) and cand not in seen_dirs:
                seen_dirs.add(cand)
                dirs.append(cand)

files_out = []
for d in sorted(dirs):
    for name in sorted(os.listdir(d)):
        if name.endswith(".go"):
            full = os.path.join(d, name)
            if os.path.isfile(full):
                files_out.append(os.path.relpath(full, repo_root))

for f in files_out:
    print(f)
PY
)

gofmt_rc=0
: > "${tmp_dir}/gofmt.out"
: > "${tmp_dir}/gofmt.err"
if [[ ${#go_files[@]} -gt 0 ]]; then
  set +e
  gofmt -l "${go_files[@]}" > "${tmp_dir}/gofmt.out" 2> "${tmp_dir}/gofmt.err"
  gofmt_rc=$?
  set -e
fi

race_flag=""
if [[ "${no_race}" -eq 0 ]]; then
  cgo_val="$(go env CGO_ENABLED 2>/dev/null || echo "")"
  if [[ "${cgo_val}" != "0" ]] && command -v gcc >/dev/null 2>&1; then
    race_flag="-race"
  fi
fi

test_cmd=(go test)
if [[ -n "${race_flag}" ]]; then
  test_cmd+=("${race_flag}")
fi
test_cmd+=(-count=1 -json "${targets[@]}")

set +e
"${test_cmd[@]}" > "${tmp_dir}/test.json" 2> "${tmp_dir}/test.err"
test_rc=$?
set -e

lint_rc=0
: > "${tmp_dir}/lint.out"
: > "${tmp_dir}/lint.err"
has_lint_cfg=0
if [[ -f "${REPO_ROOT}/.golangci.yml" || -f "${REPO_ROOT}/.golangci.yaml" ]]; then
  has_lint_cfg=1
fi

if [[ "${has_lint_cfg}" -eq 1 ]] && command -v golangci-lint >/dev/null 2>&1; then
  mapfile -t lint_targets < <(
    python3 - "${tmp_dir}/golist.json" "${REPO_ROOT}" "${targets[@]}" <<'PY'
import json
import os
import sys

golist_path, repo_root, *targets = sys.argv[1:]
rels = []
seen = set()

if os.path.exists(golist_path):
    with open(golist_path, "r", encoding="utf-8", errors="replace") as fh:
        raw = fh.read()
    dec = json.JSONDecoder()
    idx = 0
    n = len(raw)
    while idx < n:
        while idx < n and raw[idx].isspace():
            idx += 1
        if idx >= n:
            break
        try:
            obj, next_idx = dec.raw_decode(raw, idx)
            idx = next_idx
        except json.JSONDecodeError:
            break
        d = obj.get("Dir")
        if d and os.path.isdir(d):
            rel = os.path.relpath(d, repo_root)
            item = "." if rel == "." else f"./{rel}"
            if item not in seen:
                seen.add(item)
                rels.append(item)

if not rels:
    rels = targets

for r in sorted(rels):
    print(r)
PY
  )
  if [[ ${#lint_targets[@]} -gt 0 ]]; then
    export GOLANGCI_LINT_CACHE="${GOLANGCI_LINT_CACHE:-${TMPDIR:-/tmp}/golangci-lint-cache}"
    set +e
    golangci-lint run \
      --show-stats=false \
      --output.text.print-issued-lines=false \
      --output.text.print-linter-name=true \
      --output.text.colors=false \
      "${lint_targets[@]}" > "${tmp_dir}/lint.out" 2> "${tmp_dir}/lint.err"
    lint_rc=$?
    set -e
  fi
fi

python3 - "${tmp_dir}" "${REPO_ROOT}" "${max_lines}" "${golist_rc}" "${gofmt_rc}" "${test_rc}" "${lint_rc}" <<'PY'
import json
import os
import re
import sys
from collections import defaultdict

tmp_dir, repo_root, max_lines_s, golist_rc_s, gofmt_rc_s, test_rc_s, lint_rc_s = sys.argv[1:]
max_lines = min(150, int(max_lines_s))
golist_rc = int(golist_rc_s)
gofmt_rc = int(gofmt_rc_s)
test_rc = int(test_rc_s)
lint_rc = int(lint_rc_s)

def read_file(name):
    p = os.path.join(tmp_dir, name)
    if not os.path.exists(p):
        return ""
    with open(p, "r", encoding="utf-8", errors="replace") as fh:
        return fh.read()

def to_rel_pkg(dir_path):
    rel = os.path.relpath(dir_path, repo_root)
    return "." if rel == "." else f"./{rel}"

def file_to_rel_pkg(file_path):
    cleaned = file_path.strip()
    if cleaned.startswith("./"):
        cleaned = cleaned[2:]
    if os.path.isabs(cleaned):
        cleaned = os.path.relpath(cleaned, repo_root)
    d = os.path.dirname(cleaned)
    return "." if d in ("", ".") else f"./{d}"

import_to_rel = {}
known_pkgs = set()

golist_raw = read_file("golist.json")
if golist_raw.strip():
    dec = json.JSONDecoder()
    idx = 0
    n = len(golist_raw)
    while idx < n:
        while idx < n and golist_raw[idx].isspace():
            idx += 1
        if idx >= n:
            break
        try:
            obj, next_idx = dec.raw_decode(golist_raw, idx)
            idx = next_idx
        except json.JSONDecodeError:
            break
        imp = obj.get("ImportPath", "")
        d = obj.get("Dir", "")
        rel = to_rel_pkg(d) if d else (imp or ".")
        if imp:
            import_to_rel[imp] = rel
        known_pkgs.add(rel)

def resolve_pkg(pkg_name):
    if not pkg_name:
        return "(module)"
    if pkg_name in import_to_rel:
        return import_to_rel[pkg_name]
    if pkg_name.startswith("./") or pkg_name == ".":
        return pkg_name
    return pkg_name

pkg_fmt = defaultdict(list)
pkg_test = defaultdict(list)
pkg_lint = defaultdict(list)
pkg_test_failed = defaultdict(bool)
pkg_test_passed = defaultdict(bool)

# 1. gofmt
for line in read_file("gofmt.out").splitlines():
    line = line.strip()
    if not line:
        continue
    rel = file_to_rel_pkg(line)
    known_pkgs.add(rel)
    pkg_fmt[rel].append(line)

for line in read_file("gofmt.err").splitlines():
    line = line.strip()
    if not line:
        continue
    m = re.match(r"^([^:\n]+?\.go):(\d+):", line)
    if m:
        rel = file_to_rel_pkg(m.group(1))
        known_pkgs.add(rel)
        pkg_fmt[rel].append(line)
    else:
        known_pkgs.add("(module)")
        pkg_fmt["(module)"].append(line)

# 2. go test -json
test_buffers = defaultdict(list)  # (pkg_rel, test_name) -> lines
pkg_lvl_lines = defaultdict(list) # pkg_rel -> lines
build_lines = defaultdict(list)   # import_path -> lines
seen_build_fail = set()

for raw_line in read_file("test.json").splitlines():
    s = raw_line.strip()
    if not s:
        continue
    if not s.startswith("{"):
        known_pkgs.add("(module)")
        pkg_test_failed["(module)"] = True
        pkg_test["(module)"].append(s)
        continue
    try:
        ev = json.loads(s)
    except json.JSONDecodeError:
        known_pkgs.add("(module)")
        pkg_test_failed["(module)"] = True
        pkg_test["(module)"].append(s)
        continue

    action = ev.get("Action", "")
    imp = ev.get("Package") or ev.get("ImportPath") or ""
    rel = resolve_pkg(imp)
    if rel != "(module)" or imp:
        known_pkgs.add(rel)

    test_name = ev.get("Test", "")
    out = ev.get("Output", "")

    if action == "build-output":
        txt = out.rstrip("\r\n")
        if txt:
            build_lines[imp or rel].append(txt)
    elif action == "build-fail":
        pkg_test_failed[rel] = True
        seen_build_fail.add(rel)
        for bl in build_lines.get(imp or rel, []):
            pkg_test[rel].append(bl)
    elif action == "output":
        txt = out.rstrip("\r\n")
        if not txt:
            continue
        if test_name:
            if txt.startswith("=== PAUSE") or txt.startswith("=== CONT"):
                continue
            test_buffers[(rel, test_name)].append(txt)
        else:
            if not (txt.startswith("PASS") or txt.startswith("ok ") or txt.startswith("? ")):
                pkg_lvl_lines[rel].append(txt)
    elif action == "fail":
        if test_name:
            pkg_test_failed[rel] = True
            buf = test_buffers.pop((rel, test_name), [])
            if buf:
                pkg_test[rel].extend(buf)
            else:
                pkg_test[rel].append(f"--- FAIL: {test_name}")
        else:
            pkg_test_failed[rel] = True
            for pl in pkg_lvl_lines.get(rel, []):
                if pl not in pkg_test[rel]:
                    pkg_test[rel].append(pl)
    elif action == "pass":
        if test_name:
            test_buffers.pop((rel, test_name), None)
        else:
            if not pkg_test_failed[rel]:
                pkg_test_passed[rel] = True

# Flush build_lines for any incomplete build failures or stderr
if test_rc != 0:
    cur_err_pkg = "(module)"
    for err_src in (read_file("golist.err"), read_file("test.err")):
        for line in err_src.splitlines():
            txt = line.rstrip("\r\n")
            if not txt:
                continue
            if txt.startswith("# "):
                cand_imp = txt[2:].strip().split()[0]
                cur_err_pkg = resolve_pkg(cand_imp)
                known_pkgs.add(cur_err_pkg)
                pkg_test_failed[cur_err_pkg] = True
                continue
            m = re.match(r"^(?:\./)?([^:\n]+?\.go):(\d+):", txt)
            if m:
                cur_err_pkg = file_to_rel_pkg(m.group(1))
                known_pkgs.add(cur_err_pkg)
                pkg_test_failed[cur_err_pkg] = True
            else:
                known_pkgs.add(cur_err_pkg)
                pkg_test_failed[cur_err_pkg] = True
            if txt not in pkg_test[cur_err_pkg]:
                pkg_test[cur_err_pkg].append(txt)
    # Also flush any remaining build_lines if build-fail wasn't emitted
    for key, lines in build_lines.items():
        rel = resolve_pkg(key)
        if rel not in seen_build_fail and lines:
            known_pkgs.add(rel)
            pkg_test_failed[rel] = True
            pkg_test[rel].extend(lines)

# 3. golangci-lint
for src_name in ("lint.out", "lint.err"):
    for line in read_file(src_name).splitlines():
        txt = line.rstrip("\r\n")
        if not txt:
            continue
        m = re.match(r"^(?:\./)?([^:\n]+?\.go):(\d+):", txt)
        if m:
            rel = file_to_rel_pkg(m.group(1))
            known_pkgs.add(rel)
            pkg_lint[rel].append(txt)
        elif lint_rc != 0:
            known_pkgs.add("(module)")
            pkg_lint["(module)"].append(txt)

if "(module)" in known_pkgs and not (pkg_fmt["(module)"] or pkg_test["(module)"] or pkg_lint["(module)"] or pkg_test_failed["(module)"]):
    known_pkgs.discard("(module)")

all_pkgs = sorted(known_pkgs)
failing_pkgs = []
passing_pkgs = []
total_fmt = 0
total_lint = 0
total_test_fail = 0

for pkg in all_pkgs:
    f_cnt = len(pkg_fmt[pkg])
    l_cnt = len(pkg_lint[pkg])
    t_fail = bool(pkg_test_failed[pkg])
    total_fmt += f_cnt
    total_lint += l_cnt
    if t_fail:
        total_test_fail += 1
    if f_cnt > 0 or l_cnt > 0 or t_fail:
        failing_pkgs.append(pkg)
    else:
        passing_pkgs.append(pkg)

overall_fail = (
    golist_rc != 0
    or gofmt_rc != 0
    or test_rc != 0
    or lint_rc != 0
    or len(failing_pkgs) > 0
)
status = "FAIL" if overall_fail else "PASS"

header = (
    f"=== factory-check: {status} "
    f"({len(all_pkgs)} pkg(s): {len(passing_pkgs)} pass, {len(failing_pkgs)} fail, "
    f"{total_fmt} gofmt, {total_lint} lint) ==="
)

body_lines = []
num_fail = max(1, len(failing_pkgs))
per_pkg_section_cap = 35 if num_fail == 1 else max(6, (max_lines - 10) // (num_fail * 2))

for pkg in failing_pkgs:
    parts = []
    if pkg_fmt[pkg]:
        parts.append(f"gofmt={len(pkg_fmt[pkg])}")
    if pkg_test_failed[pkg]:
        parts.append("test=FAIL")
    if pkg_lint[pkg]:
        parts.append(f"lint={len(pkg_lint[pkg])}")
    if not parts:
        parts.append("check=FAIL")
    body_lines.append(f"[pkg] {pkg} (FAIL: {' '.join(parts)})")

    for label, entries in (("gofmt", pkg_fmt[pkg]), ("test", pkg_test[pkg]), ("lint", pkg_lint[pkg])):
        if not entries:
            continue
        shown = entries[:per_pkg_section_cap]
        for idx_e, entry in enumerate(shown):
            prefix = f"  {label}: " if idx_e == 0 else "         "
            body_lines.append(f"{prefix}{entry}")
        if len(entries) > len(shown):
            body_lines.append(f"         ... (+{len(entries) - len(shown)} more {label} line(s) in {pkg})")

for pkg in passing_pkgs:
    body_lines.append(f"[pkg] {pkg} (PASS)")

all_lines = [header] + body_lines
if len(all_lines) > max_lines:
    kept = all_lines[: max_lines - 1]
    omitted = len(all_lines) - len(kept)
    kept.append(
        f"... truncated {omitted} line(s) [cap={max_lines}] "
        f"(summary: {len(all_pkgs)} pkg(s), {len(passing_pkgs)} pass, {len(failing_pkgs)} fail, "
        f"{total_fmt} gofmt, {total_lint} lint)"
    )
    all_lines = kept

for line in all_lines:
    print(line)

sys.exit(1 if overall_fail else 0)
PY
