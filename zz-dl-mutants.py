"""Plants one bug at a time in the dialect range a connection keeps; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
M = [
 ('a NEGOTIATE on the range the server has now', 'internal/adapter/smb/protocol/negotiate.go', './internal/adapter/smb/', [('return &Conn{dialects: dialectIDs[first : last+1]}\n}', 'latest = dialectIDs[first : last+1]\n\treturn &Conn{dialects: latest}\n}\n\nvar latest []uint16'), ('for _, d := range c.dialects {', 'for _, d := range latest {')]),
 ('a range changed while serving kept as it was', 'internal/adapter/core/reconfigure.go', './internal/adapter/smb/', [('s.settings.Store(&next)\n\ts.addrs = slices.Clone(next.Common().Addrs)\n\tfor _, b := range opened {', 's.addrs = slices.Clone(next.Common().Addrs)\n\tfor _, b := range opened {')]),
]
M = [m for m in M if any(o in m[0] for o in os.environ.get("ONLY", "").split("|"))]
D = tempfile.mkdtemp()
def run(i):
    name, f, pkg, pairs = M[i]
    s = open(f).read()
    for old, new in pairs:
        if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
        s = s.replace(old, new)
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s)
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", "-overlay", o, pkg], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
clean = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", *sorted({m[2] for m in M})], capture_output=True, text=True)
if clean.returncode: # a test that fails with nothing planted "catches" every bug
    print("NOTHING PLANTED, AND RED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "_test.go:" in l)); sys.exit(1)
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-48s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
