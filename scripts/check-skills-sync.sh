#!/usr/bin/env bash
set -euo pipefail

REQUIRED_SKILLS=(
  "docs-in-place-hygiene"
  "challenge-adrs-and-rules"
  "refactor-single-owner"
  "slice-single-concern-tasks"
  "sandbox-and-public-repo-security"
  "go-tier-purity-and-testing"
  "durable-workflow-safety"
  "github-api-resilience"
  "prompt-cache-and-eval-design"
  "two-stage-cold-review"
)

if [[ ! -d "skills" || ! -d ".agents/skills" ]]; then
  echo "ERROR: Both skills/ and .agents/skills/ directories must exist." >&2
  exit 1
fi

symlinks=$(find skills .agents/skills -type l)
if [[ -n "$symlinks" ]]; then
  echo "ERROR: Symlinks are forbidden under skills/ and .agents/skills/:" >&2
  echo "$symlinks" >&2
  exit 1
fi

missing=0
for skill in "${REQUIRED_SKILLS[@]}"; do
  if [[ ! -d "skills/$skill" ]]; then
    echo "ERROR: Missing required skill directory: skills/$skill" >&2
    missing=1
  fi
  if [[ ! -d ".agents/skills/$skill" ]]; then
    echo "ERROR: Missing required skill directory: .agents/skills/$skill" >&2
    missing=1
  fi
done

if [[ "$missing" -ne 0 ]]; then
  exit 1
fi

diff -ruN skills .agents/skills
echo "OK: skills/ and .agents/skills/ are in sync with zero symlinks and all ${#REQUIRED_SKILLS[@]} required skills present."
