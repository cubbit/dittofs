#!/usr/bin/env bash
# Regenerate the G115 baseline between the markers in .golangci-nightly.yml.
# Review the diff: every added rule is a finding you are accepting, and a
# removed one a finding that was fixed.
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
  timeout: 20m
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
  run -c "$tmp/run.yml" --path-mode=abs --timeout=20m \
  --output.json.path="$tmp/findings.json" ./... \
  >/dev/null 2>"$tmp/stderr" || rc=$?
if [ ! -s "$tmp/findings.json" ]; then
  echo "golangci-lint wrote no findings (exit $rc); no baseline written" >&2
  cat "$tmp/stderr" >&2
  exit 1
fi

python3 - "$tmp/findings.json" .golangci-nightly.yml "$root" <<'PY'
import json, os, sys

findings, config, root = sys.argv[1:4]
issues = json.load(open(findings)).get("Issues") or []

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
for issue in issues:
    if "G115" not in issue.get("Text", ""):
        continue
    path = os.path.relpath(issue["Pos"]["Filename"], root)
    if path == ".." or path.startswith(".." + os.sep) or os.path.isabs(path):
        sys.exit(f"finding outside the repo: {issue['Pos']['Filename']}")
    if path.endswith("_test.go"):
        continue
    source = (issue.get("SourceLines") or [""])[0].strip()
    if source:
        rules.add((path, source))

lines = []
for path, source in sorted(rules):
    if path == "pkg/auth/sid/sid.go" and "uint8(len(parts) - 2)" in source:
        lines.append("      # The SID sub-authority count truncation; remove with its fix.")
    lines.append('      - path: ' + json.dumps("(^|/)\\Q" + path + "\\E$"))
    lines.append('        linters: [gosec]')
    lines.append('        source: ' + json.dumps("^\\s*\\Q" + source + "\\E\\s*$"))

block = "\n".join(lines)
text = open(config).read()
begin = "# BEGIN GENERATED BASELINE"
end = "# END GENERATED BASELINE"
if begin not in text or end not in text:
    sys.exit(f"{config}: the generated baseline markers are missing")
head, rest = text.split(begin, 1)
_, tail = rest.split(end, 1)
tmpout = config + ".tmp"
open(tmpout, "w").write(head + begin + "\n" + block + "\n      " + end + tail)
os.replace(tmpout, config)
print(f"wrote {len(rules)} rules")
PY
