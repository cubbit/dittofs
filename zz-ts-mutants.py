"""Plants one bug at a time in dt's reader of smbtorture's results; each has to make a test fail, and a skipped test counts as none."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
U = "./test/harness/run/"
S = "test/harness/run/subunit.go"
READ, MSG = "TestReadSubunit$", "TestSubunitMessages$"
M = [
 ("an RPC name cut at its first space", S, U, READ, [('			return s + more, details\n', '			_ = more\n			return s, details\n')]),
 ("smb2. put before an RPC name", S, U, READ, [('strings.HasPrefix(s, "rpc.")', 'strings.HasPrefix(s, "smb2.rpc.")')]),
 ("the rest of an RPC name read as its details", S, U, MSG, [('			more, details, _ := strings.Cut(rest, " [")\n			return s + more, details\n', '			more, _, _ := strings.Cut(rest, " [")\n			return s + more, rest\n')]),
 ("the bracket's space kept in an RPC name", S, U, READ, [('strings.Cut(rest, " [")', 'strings.Cut(rest, "[")')]),
 ("the details lost of an RPC result", S, U, MSG, [('			more, details, _ := strings.Cut(rest, " [")\n			return s + more, details\n', '			more, _, _ := strings.Cut(rest, " [")\n			return s + more, ""\n')]),
 ("an smb2 name kept whole", S, U, READ, [('		return s, rest\n	}\n', '		more, details, _ := strings.Cut(rest, " [")\n		return s + more, details\n	}\n')]),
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
with ThreadPoolExecutor(1) as one, ThreadPoolExecutor(7) as ex:
    a, b = one.map(run, alone), ex.map(run, [i for i in range(len(M)) if i not in alone])
    got = [*a, *b]
for name, r, why in got: print("== %-48s %s  %s" % (name, r, why))
bad = sum(r != "caught" for _, r, _ in got)
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
