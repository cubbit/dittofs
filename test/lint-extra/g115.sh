#!/usr/bin/env bash
#
# Check the gosec G115 integer-overflow baseline in .golangci-nightly.yml.
#
# With a base ref, check only lines changed since the merge base with it; without
# one, check the whole tree. Both modes fail on an unused baseline rule.
#
# When the change touches the baseline itself, the whole tree is checked: an
# edited or removed rule can otherwise hide or accept a finding on an unchanged
# line. Rename detection is turned off for a diff run so a moved baselined line
# is seen at its new path rather than escaping the line diff.
#
# Usage: test/lint-extra/g115.sh [base-ref]

set -uo pipefail

cd "$(dirname "$0")/../.." || exit 2

goos=$(go env GOOS)
args=()

if [ $# -gt 1 ]; then
  echo "usage: $0 [base-ref]" >&2
  exit 2
fi

if [ $# -eq 1 ]; then
  if [ -z "$1" ]; then
    echo "usage: $0 [base-ref]" >&2
    exit 2
  fi
  if ! mb=$(git merge-base "$1" HEAD 2>/dev/null); then
    echo "cannot find a merge base with $1: fetch it first (fetch-depth: 0)" >&2
    exit 2
  fi
  if git diff --quiet "$mb" -- .golangci-nightly.yml; then
    args=(--new-from-merge-base="$1")
    export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=diff.renames GIT_CONFIG_VALUE_0=false
  fi
elif [ "$goos" != linux ]; then
  echo "the baseline is the Linux build's; run this under dtc or a Linux container (GOOS=$goos)" >&2
  exit 2
fi

out=$(golangci-lint run -v -c .golangci-nightly.yml ${args[@]+"${args[@]}"} --timeout=5m ./... 2>&1)
rc=$?
printf '%s\n' "$out"
if [ "$rc" -ne 0 ]; then
  exit "$rc"
fi

if printf '%s\n' "$out" | grep -q "Can't process results by diff processor"; then
  echo "g115: golangci-lint could not diff against the base" >&2
  exit 1
fi

if [ "$goos" = linux ] && printf '%s\n' "$out" | grep -q 'Skipped 0 issues by rules'; then
  echo "g115: a baseline rule matches nothing: if its line moved or changed, update the rule in .golangci-nightly.yml; if the conversion is gone, remove it" >&2
  exit 1
fi
