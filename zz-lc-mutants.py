"""Plants one bug at a time in dt's reader of smbtorture's results; each has to make a test fail, and a skipped test counts as none."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
U = "./test/harness/fixture/"
SRV, SMB, SPEC = "test/harness/fixture/server.go", "test/harness/fixture/smb.go", "test/harness/fixture/spec.go"
M = [
 ("a root {user} can't write at", SRV, U, "TestShareRoot$", [('if f.Shares != "" || f.SMB.Mount {', 'if f.Shares != "" {')]),
 ("a credentials file others can read", SMB, U, "TestMountSMB$", [('password="+password+"\\n"), 0o600)', 'password="+password+"\\n"), 0o644)')]),
 ("a mount over SMB still refused", SPEC, U, "TestUnserved$", [('	case f.Profile == "badger-s3":\n		return "dt creates', '	case f.SMB.Mount && f.Profile == "badger":\n		return "no"\n	case f.Profile == "badger-s3":\n		return "dt creates')]),
]
D = tempfile.mkdtemp()
def run(i):
    name, f, pkg, test, pairs = M[i]
    s = open(f).read()
    for old, new in pairs:
        if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
        s = s.replace(old, new)
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s)
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-v", "-timeout=4m", "-vet=off", "-overlay", o, "-run", test, pkg], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SKIPPED" if "--- SKIP" in t else "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
for pkg in (U,):
    clean = subprocess.run(["go", "test", "-count=1", "-v", "-timeout=12m", "-vet=off", "-run", "|".join(sorted({m[3] for m in M if m[2] == pkg}) or ["^$"]), pkg], capture_output=True, text=True)
    if clean.returncode or "--- SKIP" in clean.stdout: # a test that fails or skips with nothing planted proves nothing
        print("NOTHING PLANTED, AND RED OR SKIPPED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "SKIP" in l or "_test.go:" in l)); sys.exit(1)
alone = []
with ThreadPoolExecutor(1) as one, ThreadPoolExecutor(4) as ex:
    a, b = one.map(run, alone), ex.map(run, [i for i in range(len(M)) if i not in alone])
    got = [*a, *b]
for name, r, why in got: print("== %-48s %s  %s" % (name, r, why))
bad = sum(r != "caught" for _, r, _ in got)
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
