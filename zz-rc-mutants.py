"""Plants one bug at a time in a reconnect's match and in an open's write-through; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
O, R, C = "pkg/openstate/opens.go", "pkg/openstate/durable.go", "pkg/openstate/checks.go"
V, A, W = "internal/vfs/opens.go", "internal/vfs/attrs.go", "internal/vfs/data.go"
OS, VF = "./pkg/openstate/", "./internal/vfs/"
FIRST = "		if o == nil || !o.reconnects(who, m, t.d.Clock.Elapsed()) {\n"
NAME = "		case !m.names(o):\n			return ErrInvalid\n"
WHO = "		case o.Principal != who.Principal:\n			return ErrAccess\n"
MARK = "		WriteThrough: r.WriteThrough || r.Durability == entity.DurabilityPersistent,\n"
M = [
 ("the name judged before the rest", R, OS, [(FIRST, "		if o != nil && !m.names(o) {\n			return ErrInvalid\n		}\n" + FIRST)]),
 ("the principal judged before the rest", R, OS, [(FIRST, "		if o != nil && o.Principal != who.Principal {\n			return ErrAccess\n		}\n" + FIRST)]),
 ("the principal judged before the name", R, OS, [(NAME + WHO, WHO + NAME)]),
 ("the principal not compared", R, OS, [(WHO, "")]),
 ("another principal's open taken for gone", R, OS, [(WHO, WHO.replace("ErrAccess", "ErrNoReclaim"))]),
 ("the name not compared", R, OS, [(NAME, "")]),
 ("another name's open taken for gone", R, OS, [(NAME, NAME.replace("ErrInvalid", "ErrNoReclaim"))]),
 ("the name compared byte for byte", R, OS, [("bytes.Equal(m.Fold.Fold(o.Name), m.Fold.Fold(m.Name))", "bytes.Equal(o.Name, m.Name)")]),
 ("the name always folded", R, OS, [("bytes.Equal(m.Fold.Fold(o.Name), m.Fold.Fold(m.Name))", "bytes.Equal(entity.FoldUpcase.Fold(o.Name), entity.FoldUpcase.Fold(m.Name))")]),
 ("an empty name taken for none", R, OS, [("return m.Name == nil || ", "return len(m.Name) == 0 || ")]),
 ("an oplock's name compared", R, OS, [("m.Name == nil || o.lease == (LeaseKey{}) || ", "m.Name == nil || ")]),
 ("a delete on close open's name compared", R, OS, [("o.Delete.OnClose || len(o.Name) == 0 ||", "len(o.Name) == 0 ||")]),
 ("a name that is gone compared", R, OS, [("o.Delete.OnClose || len(o.Name) == 0 ||", "o.Delete.OnClose ||")]),
 ("the service hands no name over", V, VF, [("		Name: append([]byte{}, req.Name...), // never nil: a reconnect naming nothing names another file than a lease's\n", "")]),
 ("a reconnect naming nothing not compared", V, VF, [("append([]byte{}, req.Name...)", "req.Name")]),
 ("the share's fold rule not handed over", V, VF, [("		Fold: a.share.Fold, Adopt: req.Adopt,\n", "		Adopt: req.Adopt,\n")]),
 ("the create's write-through dropped", O, OS, [(MARK, "		WriteThrough: r.Durability == entity.DurabilityPersistent,\n")]),
 ("a persistent open not write-through", O, OS, [(MARK, "		WriteThrough: r.WriteThrough,\n")]),
 ("an installed open not write-through", R, OS, [("		WriteThrough: rec.Durability == entity.DurabilityPersistent,\n", "")]),
 ("an update's write-through dropped", O, OS, [("			o.WriteThrough = *u.WriteThrough || o.persistent()\n", "")]),
 ("a persistent open cleared", O, OS, [("*u.WriteThrough || o.persistent()", "*u.WriteThrough")]),
 ("a replay's write-through applied", O, OS, [("	*res = OpenResult{Open: e.held(o), Grant", "	o.WriteThrough = r.WriteThrough\n	*res = OpenResult{Open: e.held(o), Grant")]),
 ("I/O never answered write-through", C, OS, [("		writeThrough = op.WriteThrough\n", "")]),
 ("the service asks no write-through", V, VF, [("		WriteThrough: req.WriteThrough,\n", "")]),
 ("a new open answered without it", V, VF, [("Timeout: o.Open.Durable.Timeout, WriteThrough: o.Open.WriteThrough, Confirm: o.Confirm,", "Timeout: o.Open.Durable.Timeout, Confirm: o.Confirm,")]),
 ("a held open answered without it", V, VF, [("		WriteThrough: o.Open.WriteThrough,\n", "")]),
 ("SetAttr's write-through not passed on", A, VF, [("Resume: ch.Resume, WriteThrough: ch.WriteThrough}", "Resume: ch.Resume}")]),
 ("write-through set through no open", A, VF, [("ch.Suspend|ch.Resume != 0 || ch.WriteThrough != nil", "ch.Suspend|ch.Resume != 0")]),
 ("setting it needs a right", A, VF, [("	want, touch := asked, false\n", "	want, touch := asked, false\n	if ch.WriteThrough != nil {\n		want |= entity.WriteAttributes\n	}\n")]),
 ("setting it recalls grants", A, VF, [("	what := changeOf(a)\n", "	what := changeOf(a)\n	if ch.WriteThrough != nil {\n		what |= openstate.ChangeRemove\n	}\n")]),
 ("setting it moves the ctime", A, VF, [("	rest.Mask &^= entity.AttrSize\n", "	rest.Mask &^= entity.AttrSize\n	if ch.WriteThrough != nil {\n		rest = rest.WithMode(f.Mode)\n		id = system\n	}\n")]),
 ("a write-through write not committed", W, VF, [("st != vfs.Unstable || a.writeThrough || (opened", "st != vfs.Unstable || (opened")]),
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
