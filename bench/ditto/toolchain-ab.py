"""Summarise a toolchain-ab.sh run: each point's median per toolchain over the rounds, every
round's value, and each toolchain's median against the first toolchain named in the run."""
import glob
import os
import re
import statistics
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from score import measure  # noqa: E402

out = sys.argv[1]
runs = {}  # toolchain -> point -> [values by round]
units = {}
order = []
for d in sorted(glob.glob(f"{out}/r*-go*")):
    m = re.match(r"r(\d+)-(go[\d.]+)$", os.path.basename(d))
    if not m:
        continue
    tc = m.group(2)
    if tc not in order:
        order.append(tc)
    points, failures, _ = measure(d, "nfs")
    for f in failures:
        print(f"failure: {os.path.basename(d)}: {f}")
    for name, (_, value, unit, _) in points.items():
        runs.setdefault(tc, {}).setdefault(name, []).append(value)
        units[name] = unit

base = sys.argv[2]
tcs = [base] + [t for t in order if t != base]
# Each cell: the median, its change against the base, and every round's value, to 3 figures.
cells = {}
for name in units:
    b = statistics.median(runs[base][name]) if name in runs.get(base, {}) else None
    for t in tcs:
        vals = runs.get(t, {}).get(name)
        if not vals:
            cells[name, t] = "-"
            continue
        med = statistics.median(vals)
        rel = f" ({(med / b - 1) * 100:+.1f}%)" if b and t != base else ""
        cells[name, t] = f"{med:.3g}{rel} [{','.join(f'{v:.3g}' for v in vals)}]"
w = max([len(c) for c in cells.values()] + [len(t) for t in tcs]) + 3
print("rounds: " + ", ".join(f"{t} {max(len(v) for v in runs[t].values())}" for t in tcs if runs.get(t)))
print("point".ljust(22) + "unit".ljust(10) + "".join(t.ljust(w) for t in tcs))
for name in sorted(units):
    print(name.ljust(22) + units[name].ljust(10) + "".join(cells[name, t].ljust(w) for t in tcs))
