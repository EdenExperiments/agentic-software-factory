#!/usr/bin/env bash
set -euo pipefail

# Verify documentation link integrity, living-doc hygiene, and (optionally) PR diff bounds.
# Usage:
#   ./scripts/check-docs-and-bounds.sh
#   ./scripts/check-docs-and-bounds.sh --base origin/main [--max-files 25] [--max-lines 1500]

BASE_REF=""
MAX_FILES="${MAX_FILES:-25}"
MAX_LINES="${MAX_LINES:-1500}"

usage() {
  cat <<'EOF'
Usage: scripts/check-docs-and-bounds.sh [options]

Options:
  --base <git-ref>     Check PR diff bounds against <git-ref>...HEAD (files & changed lines).
  --max-files <N>      Maximum allowed changed files in --base mode (default: 25).
  --max-lines <N>      Maximum allowed added+deleted diff lines in --base mode (default: 1500).
  -h, --help           Show this help message.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --base)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --base requires a git ref argument." >&2
        exit 2
      fi
      BASE_REF="$2"
      shift 2
      ;;
    --max-files)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --max-files requires an integer argument." >&2
        exit 2
      fi
      MAX_FILES="$2"
      shift 2
      ;;
    --max-lines)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --max-lines requires an integer argument." >&2
        exit 2
      fi
      MAX_LINES="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ ! "$MAX_FILES" =~ ^[0-9]+$ ]]; then
  echo "ERROR: MAX_FILES must be a non-negative integer, got '${MAX_FILES}'." >&2
  exit 2
fi
if [[ ! "$MAX_LINES" =~ ^[0-9]+$ ]]; then
  echo "ERROR: MAX_LINES must be a non-negative integer, got '${MAX_LINES}'." >&2
  exit 2
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "ERROR: python3 is required to run scripts/check-docs-and-bounds.sh." >&2
  exit 1
fi

python3 - <<'PY'
import pathlib
import re
import sys
import urllib.parse

ROOT = pathlib.Path(".").resolve()

FENCE_RE = re.compile(r"^\s*(`{3,}|~{3,})")
HEADING_RE = re.compile(r"^(#{1,6})\s+(.*?)\s*#*\s*$")
FORBIDDEN_HEADING_RE = re.compile(
    r"^#{1,6}\s+(?:changelog|update\s+log|addendum)\b", re.IGNORECASE
)
INLINE_CODE_RE = re.compile(r"(`+)([^`]*?)\1")
LINK_RE = re.compile(r"\[[^\]]*\]\(([^)\r\n]+)\)")
EXTERNAL_SCHEMES = ("http://", "https://", "mailto:", "tel:", "data:", "javascript:")


def iter_non_fenced_lines(text: str):
    fence_char = None
    fence_len = 0
    for lineno, line in enumerate(text.splitlines(), start=1):
        m = FENCE_RE.match(line)
        if m:
            token = m.group(1)
            if fence_char is None:
                fence_char = token[0]
                fence_len = len(token)
                continue
            if token[0] == fence_char and len(token) >= fence_len:
                fence_char = None
                fence_len = 0
                continue
        if fence_char is None:
            yield lineno, line


def gfm_slugify(heading: str) -> str:
    # Strip markdown links [text](url) -> text, inline code/emphasis markers.
    s = re.sub(r"\[([^\]]+)\]\([^)]+\)", r"\1", heading)
    s = s.replace("`", "").replace("*", "").replace("~", "")
    s = s.strip().lower()
    # Keep word chars (unicode letters/digits/_), spaces, and hyphens; drop punctuation.
    s = re.sub(r"[^\w\s-]", "", s)
    s = re.sub(r"\s", "-", s)
    return s


def extract_anchors(path: pathlib.Path) -> set[str]:
    anchors: set[str] = set()
    counts: dict[str, int] = {}
    text = path.read_text(encoding="utf-8")
    for _, line in iter_non_fenced_lines(text):
        m = HEADING_RE.match(line)
        if not m:
            continue
        base = gfm_slugify(m.group(2))
        if not base:
            continue
        if base not in counts:
            counts[base] = 0
            anchors.add(base)
        else:
            counts[base] += 1
            anchors.add(f"{base}-{counts[base]}")
    return anchors


def strip_inline_code(line: str) -> str:
    return INLINE_CODE_RE.sub("", line)


def parse_link_target(raw: str) -> str:
    target = raw.strip()
    if target.startswith("<") and ">" in target:
        return target[1 : target.index(">")].strip()
    # Strip optional title: path/to/file.md "Title" or 'Title'
    parts = target.split(None, 1)
    return parts[0] if parts else ""


doc_files: list[pathlib.Path] = []
readme = ROOT / "README.md"
if readme.is_file():
    doc_files.append(readme)
docs_dir = ROOT / "docs"
if docs_dir.is_dir():
    doc_files.extend(sorted(docs_dir.rglob("*.md")))

anchor_cache: dict[pathlib.Path, set[str]] = {}
errors: list[str] = []
checked_links = 0

for doc in doc_files:
    rel_doc = doc.relative_to(ROOT).as_posix()
    text = doc.read_text(encoding="utf-8")
    is_living_doc = rel_doc.startswith("docs/architecture/") or rel_doc.startswith(
        "docs/decisions/"
    )

    for lineno, line in iter_non_fenced_lines(text):
        if is_living_doc and FORBIDDEN_HEADING_RE.match(line):
            errors.append(
                f"{rel_doc}:{lineno}: forbidden append-only heading '{line.strip()}' "
                "(revise living docs in place per AGENTS.md)"
            )

        cleaned = strip_inline_code(line)
        for match in LINK_RE.finditer(cleaned):
            target = parse_link_target(match.group(1))
            if not target or target.startswith(EXTERNAL_SCHEMES):
                continue

            checked_links += 1
            path_part, _, fragment = target.partition("#")
            path_part = urllib.parse.unquote(path_part)
            fragment = urllib.parse.unquote(fragment)

            if not path_part:
                resolved = doc
            elif path_part.startswith("/"):
                resolved = (ROOT / path_part.lstrip("/")).resolve()
            else:
                resolved = (doc.parent / path_part).resolve()

            try:
                resolved.relative_to(ROOT)
            except ValueError:
                errors.append(
                    f"{rel_doc}:{lineno}: relative link escapes repository root: '{target}'"
                )
                continue

            if not resolved.exists():
                errors.append(
                    f"{rel_doc}:{lineno}: broken relative link '{target}' "
                    f"(resolved to '{resolved.relative_to(ROOT).as_posix()}')"
                )
                continue

            if fragment and resolved.is_file() and resolved.suffix.lower() == ".md":
                if resolved not in anchor_cache:
                    anchor_cache[resolved] = extract_anchors(resolved)
                if fragment.lower() not in anchor_cache[resolved]:
                    errors.append(
                        f"{rel_doc}:{lineno}: broken anchor '#{fragment}' in "
                        f"'{resolved.relative_to(ROOT).as_posix()}'"
                    )

if errors:
    for err in errors:
        print(f"ERROR: {err}", file=sys.stderr)
    sys.exit(1)

print(
    f"OK: Checked {len(doc_files)} markdown docs and {checked_links} relative links "
    "(0 broken links/anchors, 0 forbidden append-only headings)."
)
PY

if [[ -n "$BASE_REF" ]]; then
  if [[ "$BASE_REF" == -* ]]; then
    echo "ERROR: Invalid base git ref '${BASE_REF}'." >&2
    exit 2
  fi
  if ! git rev-parse --verify "${BASE_REF}^{commit}" >/dev/null 2>&1; then
    echo "ERROR: Base git ref '${BASE_REF}' not found." >&2
    exit 1
  fi
  if ! git merge-base "$BASE_REF" HEAD >/dev/null 2>&1; then
    echo "ERROR: No common merge base between '${BASE_REF}' and HEAD (shallow clone or unrelated history)." >&2
    exit 1
  fi

  diff_numstat="$(git diff --numstat "${BASE_REF}...HEAD" --)"
  files_changed=0
  lines_changed=0
  if [[ -n "$diff_numstat" ]]; then
    while IFS=$'\t' read -r added deleted _path; do
      [[ -z "${added:-}" && -z "${deleted:-}" ]] && continue
      files_changed=$((files_changed + 1))
      if [[ "$added" =~ ^[0-9]+$ && "$deleted" =~ ^[0-9]+$ ]]; then
        lines_changed=$((lines_changed + added + deleted))
      fi
    done <<< "$diff_numstat"
  fi

  bounds_failed=0
  if (( files_changed > MAX_FILES )); then
    echo "ERROR: PR diff touches ${files_changed} files (max allowed: ${MAX_FILES} per AGENTS.md)." >&2
    bounds_failed=1
  fi
  if (( lines_changed > MAX_LINES )); then
    echo "ERROR: PR diff changes ${lines_changed} lines (max allowed: ${MAX_LINES} per AGENTS.md)." >&2
    bounds_failed=1
  fi
  if (( bounds_failed != 0 )); then
    exit 1
  fi

  echo "OK: PR diff bounds vs '${BASE_REF}' within limits (${files_changed}/${MAX_FILES} files, ${lines_changed}/${MAX_LINES} lines)."
fi
