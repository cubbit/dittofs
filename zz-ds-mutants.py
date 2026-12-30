"""Plants one bug at a time in a durable create, its replay and its app instance; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
O, D_, V, E = "pkg/openstate/opens.go", "pkg/openstate/durable.go", "internal/vfs/opens.go", "internal/vfs/errors.go"
G = "pkg/openstate/grants.go"
OS, VF = "./pkg/openstate/", "./internal/vfs/"
M = [
 ("a widened open told what it was granted", O, OS, [("		res.Open = e.held(granted)\n", "		res.Open = granted.Open\n")]),
 ("a lease taken back, its opens saved once", G, OS, [("		if h.persistent() {\n			t.save(ctx, e, h)\n		}\n	}\n}\n", "		if h.persistent() {\n			_ = t.persist(ctx, e, h)\n		}\n	}\n}\n")]),
 ("a lease left where its opens can't be saved", G, OS, [("		if mine == nil {\n			h.Grant = GrantID{}\n		}\n		if h.persistent() {\n			t.save(ctx, e, h)\n		}\n", "		if h.persistent() && t.persist(ctx, e, h) != nil {\n			continue\n		}\n		if mine == nil {\n			h.Grant = GrantID{}\n			t.save(ctx, e, h)\n		}\n")]),
 ("a refused open's client asked to return grants", "pkg/openstate/sink.go", OS, [("		if full {\n", "		if full || true {\n")]),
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
    p = subprocess.run(["go", "test", "-count=1", "-timeout=4m", "-vet=off", "-overlay", o, pkg], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
clean = subprocess.run(["go", "test", "-count=1", "-timeout=4m", "-vet=off", *sorted({m[2] for m in M})], capture_output=True, text=True)
if clean.returncode: # a test that fails with nothing planted "catches" every bug
    print("NOTHING PLANTED, AND RED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "_test.go:" in l)); sys.exit(1)
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-48s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
