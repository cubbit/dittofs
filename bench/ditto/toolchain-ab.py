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
print("point".ljust(22) + "unit".ljust(8) + "".join(f"{t:>26}" for t in tcs))
for name in sorted(units):
    row = name.ljust(22) + units[name].ljust(8)
    b = statistics.median(runs[base][name]) if name in runs.get(base, {}) else None
    for t in tcs:
        vals = runs.get(t, {}).get(name)
        if not vals:
            row += f"{'-':>26}"
            continue
        med = statistics.median(vals)
        rel = f" ({(med / b - 1) * 100:+.0f}%)" if b and t != base else ""
        row += f"{med:>12.1f}{rel:<8}" + f"[{','.join(f'{v:.0f}' for v in vals)}]".rjust(6)
    print(row)
