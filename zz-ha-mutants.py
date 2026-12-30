"""Plants each bug alone, by go's -overlay, and reports whether a test fails."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
H = "internal/vfs/hold.go"
M = [
 ("the answer of the attempt that began the wait", H, "\t\tif ctx.Err() != nil {\n\t\t\treturn err\n\t\t}\n\t}\n}", "\t\tif hold.Err() != nil {\n\t\t\treturn err\n\t\t}\n\t}\n}"),
 ("tried again after a cancel", H, "\t\tif ctx.Err() != nil {\n\t\t\treturn err\n\t\t}\n\t}\n}", "\t}\n}"),
 ("waits again past its hold", H, "\t\tpast := hold != nil && hold.Err() != nil\n\t\terr := attempt(ctx)\n\t\tvar d *vfs.Delay\n\t\tif past || !errors.As", "\t\terr := attempt(ctx)\n\t\tvar d *vfs.Delay\n\t\tif !errors.As"),
]
M = [m for m in M if os.environ.get("ONLY", "") in m[0]]
D = tempfile.mkdtemp()
PK = ["./internal/vfs/", "./internal/vfs/integration/"]
def run(i):
    name, f, old, new = M[i]
    s = open(f).read()
    if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s.replace(old, new))
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-vet=off", "-overlay", o] + ["-timeout=90s", "-run", "Hold|V29|V30|Clone|Held"] + PK, capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-45s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
