#!/usr/bin/env bash
# Tests for g115.sh against the real golangci-lint, in a temporary module and
# git repository: whole-tree and diff runs, missing/empty base preflight,
# baseline-change fallback, rename handling, unused-rule checks, and non-Linux.
#
# Usage: test/lint-extra/g115_test.sh

set -uo pipefail
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
unset GIT_DIR GIT_WORK_TREE

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/g115.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

goos=$(go env GOOS)
if [ "$goos" != linux ]; then
	echo "skipping real G115 cases: the baseline is the Linux build's (GOOS=$goos)"
	exit 0
fi

if ! command -v golangci-lint >/dev/null; then
	echo "golangci-lint not found on PATH" >&2
	exit 1
fi

WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT

# A module with one baselined G115 conversion in pkg/baseline.go, a clean file,
# the baseline holding that one rule, and g115.sh at test/lint-extra.
repo() {
	local dir
	dir=$(mktemp -d "$WORK/repo.XXXXXX")
	mkdir -p "$dir/test/lint-extra" "$dir/pkg"
	cp "$SRC" "$dir/test/lint-extra/g115.sh"
	chmod +x "$dir/test/lint-extra/g115.sh"
	cat >"$dir/go.mod" <<'EOF'
module example.com/g115test

go 1.24
EOF
	cat >"$dir/.golangci-nightly.yml" <<'EOF'
version: "2"
run:
  timeout: 5m
  tests: false
linters:
  default: none
  enable: [gosec]
  settings:
    gosec:
      includes: [G115]
  exclusions:
    generated: lax
    warn-unused: true
    rules:
      - path: "(^|/)\\Qpkg/baseline.go\\E$"
        linters: [gosec]
        source: "^\\s*\\Qfunc Baseline(n int) uint8 { return uint8(n) }\\E\\s*$"
EOF
	cat >"$dir/pkg/baseline.go" <<'EOF'
package pkg

func Baseline(n int) uint8 { return uint8(n) }
EOF
	cat >"$dir/pkg/clean.go" <<'EOF'
package pkg

func Clean(s []byte) int { return len(s) }
EOF
	git -C "$dir" init -q
	git -C "$dir" config commit.gpgsign false
	git -C "$dir" config user.email test@example.com
	git -C "$dir" config user.name Test
	git -C "$dir" add -A
	git -C "$dir" commit -qm base
	echo "$dir"
}

# run DIR [ARGS...] sets STATUS and OUT.
run() {
	local dir=$1
	shift
	OUT=$("$dir/test/lint-extra/g115.sh" "$@" 2>&1)
	STATUS=$?
}

expect_ok() {
	local name=$1 dir=$2
	shift 2
	run "$dir" "$@"
	if [ "$STATUS" -eq 0 ]; then
		ok "$name"
	else
		fail "$name: exit $STATUS: $OUT"
	fi
}

expect_fail() {
	local name=$1 want=$2 dir=$3
	shift 3
	run "$dir" "$@"
	if [ "$STATUS" -eq "$want" ]; then
		ok "$name"
	else
		fail "$name: exit $STATUS, want $want: $OUT"
	fi
}

# Whole-tree mode passes on a healthy baseline.
dir=$(repo)
expect_ok "whole tree: passes on a healthy baseline" "$dir"

# Missing and empty base fail before the linter runs.
dir=$(repo)
expect_fail "missing base: exits 2" 2 "$dir" nosuchref
if grep -q 'cannot find a merge base with nosuchref' <<<"$OUT"; then
	ok "missing base: names the base"
else
	fail "missing base: message missing: $OUT"
fi
expect_fail "empty base: exits 2" 2 "$dir" ""
if grep -q 'usage:' <<<"$OUT"; then
	ok "empty base: names usage"
else
	fail "empty base: usage missing: $OUT"
fi

# Non-Linux whole-tree mode refuses before running the linter; base mode runs
# the diff check but skips the unused-rule check.
dir=$(repo)
GOOS=darwin expect_fail "non-Linux whole tree: exits 2" 2 "$dir"
if grep -q "the baseline is the Linux build's" <<<"$OUT"; then
	ok "non-Linux whole tree: refuses the baseline"
else
	fail "non-Linux whole tree: message missing: $OUT"
fi
cat >"$dir/pkg/baseline.go" <<'EOF'
package pkg

func Baseline(n int) uint8 { return uint8(n) } //nolint:gosec // benign probe
EOF
git -C "$dir" add pkg/baseline.go && git -C "$dir" commit -qm nolint
GOOS=darwin expect_ok "non-Linux base: skips the unused-rule check" "$dir" HEAD~1

# Diff mode with no change passes and counts the rule as used tree-wide.
dir=$(repo)
expect_ok "diff mode: no change passes" "$dir" HEAD

# A new conversion fails; the same line with nolint passes.
dir=$(repo)
cat >"$dir/pkg/new.go" <<'EOF'
package pkg

func New(n int) uint8 { return uint8(n) }
EOF
git -C "$dir" add pkg/new.go && git -C "$dir" commit -qm new
expect_fail "diff mode: new conversion fails" 1 "$dir" HEAD~1
if grep -q 'G115: integer overflow conversion int -> uint8' <<<"$OUT"; then
	ok "diff mode: reports G115"
else
	fail "diff mode: G115 missing: $OUT"
fi

dir=$(repo)
cat >"$dir/pkg/new.go" <<'EOF'
package pkg

func New(n int) uint8 { return uint8(n) } //nolint:gosec // benign probe
EOF
git -C "$dir" add pkg/new.go && git -C "$dir" commit -qm new
expect_ok "diff mode: nolint conversion passes" "$dir" HEAD~1

# A renamed baselined file reappears at its new path.
dir=$(repo)
git -C "$dir" mv pkg/baseline.go pkg/baseline_moved.go
git -C "$dir" commit -qm rename
expect_fail "diff mode: renamed baselined file fails" 1 "$dir" HEAD~1
if grep -q 'baseline_moved.go.*G115:' <<<"$OUT"; then
	ok "diff mode: reports G115 at the renamed path"
else
	fail "diff mode: G115 at baseline_moved.go missing: $OUT"
fi

# Editing a baselined line fails on the new finding.
dir=$(repo)
cat >"$dir/pkg/baseline.go" <<'EOF'
package pkg

func Baseline(n int) uint8 { return uint8(n + 0) }
EOF
git -C "$dir" add pkg/baseline.go && git -C "$dir" commit -qm edit
expect_fail "diff mode: edited baselined line fails" 1 "$dir" HEAD~1
if grep -q 'baseline.go.*G115:' <<<"$OUT"; then
	ok "diff mode: reports G115 on the edited line"
else
	fail "diff mode: G115 on edited line missing: $OUT"
fi

# Giving a baselined line nolint leaves its rule unused and fails.
dir=$(repo)
cat >"$dir/pkg/baseline.go" <<'EOF'
package pkg

func Baseline(n int) uint8 { return uint8(n) } //nolint:gosec // benign probe
EOF
git -C "$dir" add pkg/baseline.go && git -C "$dir" commit -qm nolint
expect_fail "diff mode: unused baseline rule fails" 1 "$dir" HEAD~1
if grep -q 'a baseline rule matches nothing' <<<"$OUT"; then
	ok "diff mode: names the unused rule"
else
	fail "diff mode: unused-rule message missing: $OUT"
fi

# Editing the baseline falls back to the whole tree, catching an off-diff
# finding the base commit introduced.
dir=$(repo)
cat >"$dir/pkg/new.go" <<'EOF'
package pkg

func New(n int) uint8 { return uint8(n) }
EOF
git -C "$dir" add pkg/new.go && git -C "$dir" commit -qm new
printf '# touched\n' >>"$dir/.golangci-nightly.yml"
git -C "$dir" add .golangci-nightly.yml && git -C "$dir" commit -qm config
expect_fail "baseline change: whole-tree fallback catches off-diff finding" 1 "$dir" HEAD~1

echo "$ASSERTIONS assertions, $FAILURES failures"
[ "$FAILURES" -eq 0 ]
