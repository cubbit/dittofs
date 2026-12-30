import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
# Each planted bug: (what, file, the code, the code with the bug). The gates and the shared code's own test must fail with it.
A = "internal/adapter/adaptertest/allocs.go"
R = "internal/adapter/smb/ops/read.go"
G = "internal/adapter/smb/protocol/signing.go"
Q = "internal/adapter/smb/ops/queryinfo.go"
L = "internal/adapter/smb/ops/close.go"
W = "internal/adapter/smb/ops/write.go"
M = [
 ("a READ's data in a fresh buffer", R, "protocol.ReadBuffer(h.Reads, int(a.Length))", "protocol.ReadBuffer(nil, int(a.Length))"),
 ("a signature computed in fresh work", G, "w := s.free.Get().(*work)", "w := s.free.New().(*work)"),
 ("a goroutine for each READ beside its own", R, "	buf := protocol.ReadBuffer(", "	go func() {}()\n	buf := protocol.ReadBuffer("),
 ("a WRITE's data copied", W, "h.VFS.Write(ctx, r.Call, o.Ref, off, a.Data, stability)", "h.VFS.Write(ctx, r.Call, o.Ref, off, append([]byte(nil), a.Data...), stability)"),
 ("a CLOSE that allocates once more", L, "	var out closeResponse\n", "	var out closeResponse\n	extra := make([]byte, 64+int(a.Flags))\n	h.close0 = extra\n"),
 ("a count past its number passes", A, "		case n > w:\n", "		case n > w+1000:\n"),
 ("a count below its number passes", A, "		case n < w:\n", "		case n < w-1000:\n"),
 ("a case with no number passes", A, "		case !ok:\n			errs = append(errs, fmt.Errorf(\"%s allocates %v times per record, and has no number\", name, n))\n", "		case !ok:\n"),
 ("a number with no case passes", A, "		errs = append(errs, fmt.Errorf(\"%s has a number and is no case: remove it\", name))\n", "		_ = name\n"),
 ("a line with no number passes", A, "			errs = append(errs, fmt.Errorf(\"%q is no case and its number\", line))\n", ""),
 ("a rejected request's ID that the ratio takes", A, "rand.Uint64()|1<<63", "rand.Uint64()>>8"),
]
M = [m for m in M if os.environ.get("ONLY", "") in m[0]]
D = tempfile.mkdtemp()
def run(i):
    name, f, old, new = M[i]
    s = open(f).read()
    if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
    rep = {}
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s.replace(old, new)); rep[os.path.abspath(f)] = g
    if "h.close0" in new: # the field the planted code keeps its slice in, so that it is allocated
        hf = "internal/adapter/smb/ops/handlers.go"; hs = open(hf).read(); at = "type Handlers struct {\n"
        if hs.count(at) != 1: return name, "NOT APPLIED (no Handlers)", ""
        g2 = os.path.join(D, "%d-h.go" % i); open(g2, "w").write(hs.replace(at, at + "	close0 []byte\n")); rep[os.path.abspath(hf)] = g2
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": rep}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-vet=off", "-overlay", o, "-run", "TestPipelineAllocs|TestACountMust", "./internal/adapter/adaptertest/", "./internal/adapter/smb/"], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t or "setup failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", " | ".join(re.findall(r"(?:allocates|starts|want it to say|no failure|one line for).*", t)[:2])[:150]
bad = 0
with ThreadPoolExecutor(4) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-45s %s  %s" % (name, r, why)); bad += r != "caught"
n = len(M)
if not os.environ.get("ONLY"): # the cell's list, which is read as a file and so is changed in place
    y = "test/suites.yaml"; s = open(y).read(); cell = " ./internal/adapter/smb/ ./internal/adapter/smb/ops/ "
    n += 1
    if s.count(cell) != 1: print("== the package left out of the cell: NOT APPLIED"); bad += 1
    else:
        open(y, "w").write(s.replace(cell, " ./internal/adapter/smb/ops/ "))
        p = subprocess.run(["go", "test", "-count=1", "-run", "TestEveryAllocationGate", "./internal/adapter/adaptertest/"], capture_output=True, text=True)
        open(y, "w").write(s)
        ok = p.returncode != 0 and "internal/adapter/smb/ counts allocations" in p.stdout
        print("== %-45s %s" % ("the package left out of the cell", "caught" if ok else "SURVIVED")); bad += not ok
print("== %d planted, %d not caught" % (n, bad)); sys.exit(bad > 0)
