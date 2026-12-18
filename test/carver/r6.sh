#!/bin/sh
# Throwaway, never merged: RFC 2 epic 7's planted warm-up check (R6) against the settled
# constants, on the reference box. The commit under it warms the fingerprint from the chunk's
# start. First the ten nights' unbroken runs through the checker, then the planted run.
set -u
out=$(mktemp -d "${TMPDIR:-/var/tmp}/r6.XXXXXX") || exit 2
echo "== the nights' runs, unbroken code, against the settled constants"
for f in /var/tmp/dittofs-dt/results/*/carver-bench/speed.txt; do
	if go run ./pkg/carver/internal/carvetest/ratios "$f" > "$out/n.txt" 2>&1; then
		echo "pass $f"
	else
		echo "FAIL $f"; cat "$out/n.txt"
	fi
done
echo "== the planted warm-up from the chunk's start"
git log -1 --format='%H %s'
GOMAXPROCS=1 test/carver/bench.sh speed "$out" > "$out/bench.log" 2>&1 || { echo "bench.sh exited $?"; tail -30 "$out/bench.log"; exit 2; }
cat "$out/meta.txt"
go run ./pkg/carver/internal/carvetest/ratios "$out/speed.txt"
echo "ratios exit $?"
python3 - "$out/speed.txt" <<'PY'
import sys, statistics as st, collections
d = collections.defaultdict(list)
for l in open(sys.argv[1]):
    x = l.split()
    if len(x) > 5 and x[5] == "MB/s":
        d[x[0]].append(float(x[4]))
m = {k: st.median(v) for k, v in d.items()}
for t in sorted({int(k.split("/")[1]) for k in m}):
    nb = f"BenchmarkNextBoundary/{t}/"; c = f"BenchmarkCut/{t}/"
    print(t, "search %.0f blake3 %.0f K1 %.3f | cut %.0f blake3 %.0f K2 %.3f | K3 %.3f %.3f" % (
        m[nb+"Search"], m[nb+"BLAKE3"], m[nb+"Search"]/m[nb+"BLAKE3"],
        m[c+"Random"], m[c+"BLAKE3"], m[c+"Random"]/m[c+"BLAKE3"],
        m[c+"Zeros"]/m[c+"Random"], m[c+"Period64"]/m[c+"Random"]))
PY
rm -rf "$out"
