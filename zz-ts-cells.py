"""Runs the filter tests.yml puts on dt's plan, and says which of smbtorture's cells it keeps."""
import re, subprocess, sys
d = sys.argv[1]
y = open(".github/workflows/tests.yml").read()
m = re.search(r"""jq -c --arg suite "\$SUITE" '(.*?)' "\$RUNNER_TEMP/plan\.json" >""", y, re.S)
if not m: sys.exit("no filter found in tests.yml")
bad = 0
for tier, want in (("pr", ["smbtorture/badger/shard-1", "smbtorture/badger/shard-2"]), ("nightly", ["smbtorture/badger/shard-1", "smbtorture/badger/shard-2"])):
    plan = subprocess.run(["test/harness/bin/dt", "plan", "--tier", tier, "--json"], capture_output=True, text=True)
    if plan.returncode: sys.exit("dt plan: " + plan.stderr[-400:])
    j = subprocess.run(["go", "run", "github.com/itchyny/gojq/cmd/gojq@v0.12.17", "-r", "--arg", "suite", "", "(" + m.group(1) + ") | .[].name"], input=plan.stdout, capture_output=True, text=True)
    if j.returncode: sys.exit("jq: " + j.stderr[-400:])
    names = j.stdout.split("\n"); got = [n for n in names if n.startswith("smbtorture")]
    print(tier, len(names) - 1, "cells kept, smbtorture's:", got); bad += got != want
sys.exit(bad)
