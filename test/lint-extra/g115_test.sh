#!/usr/bin/env bash
# Tests for g115.sh: whole-tree and base-diff modes, missing-base preflight,
# baseline-change fallback, rename setting, exit codes, unused-rule check, and
# the non-Linux behavior.
#
# Usage: test/lint-extra/g115_test.sh

set -uo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/g115.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT

# A git repo with g115.sh at test/lint-extra, a base commit and a second commit.
repo() {
	local dir
	dir=$(mktemp -d "$WORK/repo.XXXXXX")
	mkdir -p "$dir/test/lint-extra"
	cp "$SRC" "$dir/test/lint-extra/g115.sh"
	chmod +x "$dir/test/lint-extra/g115.sh"
	printf 'baseline\n' >"$dir/.golangci-nightly.yml"
	git -C "$dir" init -q
	git -C "$dir" config commit.gpgsign false
	git -C "$dir" config user.email test@example.com
	git -C "$dir" config user.name Test
	git -C "$dir" add -A
	git -C "$dir" commit -qm base
	git -C "$dir" tag base
	printf 'change\n' >"$dir/change.txt"
	git -C "$dir" add change.txt
	git -C "$dir" commit -qm change
	echo "$dir"
}

# A fake golangci-lint records its argv, environment and can print/exit as asked.
BIN=$(mktemp -d "$WORK/bin.XXXXXX")
cat >"$BIN/golangci-lint" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >"$FAKE_ARGS"
env | grep '^GIT_CONFIG' >"$FAKE_ENV" || true
[ -n "${FAKE_OUT:-}" ] && printf '%s\n' "$FAKE_OUT"
exit "${FAKE_RC:-0}"
SH
chmod +x "$BIN/golangci-lint"

run() {
	local dir=$1
	shift
	PATH="$BIN:$PATH" FAKE_ARGS="$WORK/args" FAKE_ENV="$WORK/env" \
		GOOS="${TEST_GOOS:-linux}" "$dir/test/lint-extra/g115.sh" "$@" >"$WORK/out" 2>&1
}

# Whole-tree mode passes no diff flag and accepts a healthy result.
dir=$(repo)
: >"$WORK/args"
if run "$dir"; then
	if grep -q -- '--new-from-merge-base' "$WORK/args"; then
		fail "whole tree: unexpected diff flag in: $(cat "$WORK/args")"
	elif ! grep -q -- '-c .golangci-nightly.yml' "$WORK/args"; then
		fail "whole tree: missing config flag in: $(cat "$WORK/args")"
	else
		ok "whole tree: passes without a diff flag"
	fi
else
	fail "whole tree: exit failure: $(cat "$WORK/out")"
fi

# Base mode passes the base and disables rename detection.
: >"$WORK/args"
: >"$WORK/env"
if run "$dir" base; then
	if ! grep -q -- '--new-from-merge-base=base' "$WORK/args"; then
		fail "base: missing diff flag in: $(cat "$WORK/args")"
	elif ! grep -q '^GIT_CONFIG_KEY_0=diff.renames$' "$WORK/env" ||
		! grep -q '^GIT_CONFIG_VALUE_0=false$' "$WORK/env"; then
		fail "base: rename detection not disabled: $(cat "$WORK/env")"
	else
		ok "base: passes the base and disables rename detection"
	fi
else
	fail "base: exit failure: $(cat "$WORK/out")"
fi

# A baseline change falls back to the whole tree.
dir2=$(repo)
printf 'edited\n' >"$dir2/.golangci-nightly.yml"
git -C "$dir2" add .golangci-nightly.yml
git -C "$dir2" commit -qm baseline
: >"$WORK/args"
if run "$dir2" base; then
	if grep -q -- '--new-from-merge-base' "$WORK/args"; then
		fail "baseline change: diff flag still present: $(cat "$WORK/args")"
	else
		ok "baseline change: runs the whole tree"
	fi
else
	fail "baseline change: exit failure: $(cat "$WORK/out")"
fi

# An unknown base fails before calling golangci-lint.
rm -f "$WORK/args"
run "$dir" nosuchref
status=$?
if [ "$status" -eq 0 ]; then
	fail "unknown base: exited 0"
elif [ "$status" -ne 2 ]; then
	fail "unknown base: want exit 2, got $status: $(cat "$WORK/out")"
elif ! grep -q 'cannot find a merge base with nosuchref' "$WORK/out"; then
	fail "unknown base: message missing: $(cat "$WORK/out")"
elif [ -f "$WORK/args" ]; then
	fail "unknown base: golangci-lint was called"
else
	ok "unknown base: exits 2 without calling golangci-lint"
fi

# An empty base fails closed.
run "$dir" ""
status=$?
if [ "$status" -eq 0 ]; then
	fail "empty base: exited 0"
elif [ "$status" -ne 2 ]; then
	fail "empty base: want exit 2, got $status: $(cat "$WORK/out")"
elif ! grep -q 'usage:' "$WORK/out"; then
	fail "empty base: usage missing: $(cat "$WORK/out")"
else
	ok "empty base: exits 2"
fi

# The linter's nonzero exit passes through with its output.
FAKE_RC=1 FAKE_OUT='a finding' run "$dir"
status=$?
if [ "$status" -eq 0 ]; then
	fail "linter failure: exited 0"
elif [ "$status" -ne 1 ]; then
	fail "linter failure: want exit 1, got $status"
elif ! grep -q 'a finding' "$WORK/out"; then
	fail "linter failure: output did not pass through"
else
	ok "linter failure: exit and output pass through"
fi

# An unused baseline rule fails on Linux, even after enough output to fill a pipe.
many=''
for _ in $(seq 1 5000); do
	many="${many}level=info msg=line"$'\n'
done
FAKE_OUT="${many}Skipped 0 issues by rules: [x]" run "$dir"
status=$?
if [ "$status" -eq 0 ]; then
	fail "unused rule: exited 0"
elif [ "$status" -ne 1 ]; then
	fail "unused rule: want exit 1, got $status"
elif ! grep -q 'a baseline rule matches nothing' "$WORK/out"; then
	fail "unused rule: message missing: $(cat "$WORK/out")"
else
	ok "unused rule: fails on Linux with large output"
fi

# An unused baseline rule also fails in base mode on Linux.
FAKE_OUT='Skipped 0 issues by rules: [x]' run "$dir" base
status=$?
if [ "$status" -eq 0 ]; then
	fail "base unused rule: exited 0"
elif [ "$status" -ne 1 ]; then
	fail "base unused rule: want exit 1, got $status"
else
	ok "base unused rule: fails on Linux"
fi

# A diff-processor warning fails.
FAKE_OUT="Can't process results by diff processor" run "$dir" base
status=$?
if [ "$status" -eq 0 ]; then
	fail "diff warning: exited 0"
elif [ "$status" -ne 1 ]; then
	fail "diff warning: want exit 1, got $status"
elif ! grep -q 'could not diff against the base' "$WORK/out"; then
	fail "diff warning: message missing: $(cat "$WORK/out")"
else
	ok "diff warning: fails"
fi

# Non-Linux whole-tree mode refuses the baseline.
TEST_GOOS=darwin FAKE_RC=0 run "$dir"
status=$?
if [ "$status" -ne 2 ]; then
	fail "darwin whole tree: want exit 2, got $status: $(cat "$WORK/out")"
elif ! grep -q "the baseline is the Linux build's" "$WORK/out"; then
	fail "darwin whole tree: message missing: $(cat "$WORK/out")"
else
	ok "darwin whole tree: exits 2"
fi

# Non-Linux base mode skips the unused-rule check.
: >"$WORK/args"
if TEST_GOOS=darwin FAKE_OUT='Skipped 0 issues by rules: [x]' run "$dir" base; then
	if grep -q -- '--new-from-merge-base=base' "$WORK/args"; then
		ok "darwin base: skips the unused-rule check"
	else
		fail "darwin base: missing diff flag: $(cat "$WORK/args")"
	fi
else
	fail "darwin base: failed on an unused rule: $(cat "$WORK/out")"
fi

echo "$ASSERTIONS assertions, $FAILURES failures"
[ "$FAILURES" -eq 0 ]
