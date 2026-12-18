#!/usr/bin/env bash
# Regenerate the G115 baseline between the markers in .golangci-nightly.yml.
# Review the diff: every added rule is a finding you are accepting, and a
# removed one a finding that was fixed.
#
# Use this for a whole-tree drift no change could have caught: a type or
# signature change, a toolchain or linter bump, or a direct push. Do not
# regenerate it as the standard fix for a red pull request: a new benign
# conversion gets //nolint:gosec // reason, and an edited or removed baselined
# line updates or removes its rule in the same change.
#
# Requires Go, python3 and network access for the golangci-lint module.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
root=$PWD

# The baseline is the Linux build's: other platforms add and drop findings in
# their own files, so a baseline generated elsewhere would turn the night red.
goos=$(go env GOOS)
if [ "$goos" != linux ]; then
  echo "the baseline is the Linux build's; run this under dtc or a Linux container (GOOS=$goos)" >&2
  exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat >"$tmp/run.yml" <<'EOF'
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
issues:
  max-issues-per-linter: 0
  max-same-issues: 0
EOF

rc=0
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 \
  run -c "$tmp/run.yml" --path-mode=abs --timeout=5m \
  --output.json.path="$tmp/findings.json" ./... \
  >/dev/null 2>"$tmp/stderr" || rc=$?
if [ ! -s "$tmp/findings.json" ] || [ "$rc" -gt 1 ]; then
  echo "golangci-lint wrote no usable findings (exit $rc); no baseline written" >&2
  cat "$tmp/stderr" >&2
  exit 1
fi

python3 - "$tmp/findings.json" .golangci-nightly.yml "$root" <<'PY'
import json, os, sys

def q(s):
    return json.dumps(s, ensure_ascii=False)

findings, config, root = sys.argv[1:4]
issues = json.load(open(findings)).get("Issues") or []
allow_empty = os.environ.get("ALLOW_EMPTY") == "1"

# A typecheck failure, or any linter other than gosec, means the run did not
# see the whole tree; writing what is left would erase the baseline.
other = [i for i in issues if i.get("FromLinter") != "gosec"]
if other:
    first = other[0]
    sys.exit(
        f"refusing to write a baseline: {len(other)} non-gosec issue(s); "
        f"first {first.get('FromLinter')}: {first.get('Text')}"
    )

rules = set()
nontest = skipped = 0
for issue in issues:
    if "G115" not in issue.get("Text", ""):
        continue
    path = os.path.relpath(issue["Pos"]["Filename"], root)
    if path == ".." or path.startswith(".." + os.sep) or os.path.isabs(path):
        sys.exit(f"finding outside the repo: {issue['Pos']['Filename']}")
    if path.endswith("_test.go"):
        continue
    nontest += 1
    source = (issue.get("SourceLines") or [""])[0].strip()
    if not source:
        skipped += 1
        continue
    rules.add((path, source))

text = open(config).read()
existing = text.count("      - path:")
if not rules and not allow_empty:
    sys.exit("refusing to write an empty baseline; set ALLOW_EMPTY=1 if the tree really has no G115 finding")
if existing and len(rules) < existing * 0.8 and not allow_empty:
    sys.exit(
        f"refusing to shrink the baseline from {existing} to {len(rules)} rules; "
        "set ALLOW_EMPTY=1 to override"
    )

lines = []
for path, source in sorted(rules):
    if "\\E" in path or "\\E" in source:
        sys.exit(f"finding contains \\E, which cannot be quoted: {path}: {source!r}")
    lines.append('      - path: ' + q("(^|/)\\Q" + path + "\\E$"))
    lines.append('        linters: [gosec]')
    lines.append('        source: ' + q("^\\s*\\Q" + source + "\\E\\s*$"))

block = "\n".join(lines)
begin = "# BEGIN GENERATED BASELINE"
end = "# END GENERATED BASELINE"
if begin not in text or end not in text:
    sys.exit(f"{config}: the generated baseline markers are missing")
head, rest = text.split(begin, 1)
_, tail = rest.split(end, 1)
tmpout = config + ".tmp"
open(tmpout, "w").write(head + begin + "\n" + block + "\n      " + end + tail)
os.replace(tmpout, config)
print(
    f"wrote {len(rules)} rules from {nontest} non-`_test.go` G115 findings "
    f"({nontest - skipped - len(rules)} duplicate lines, {skipped} skipped)"
)
PY
