"""Plants one bug at a time in the move of an open to the client that reconnects it; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
R, L, G, C, V = "pkg/openstate/durable.go", "pkg/openstate/locks.go", "pkg/openstate/grants.go", "pkg/openstate/clients.go", "internal/vfs/opens.go"
OS, VF = "./pkg/openstate/", "./internal/vfs/"
MINE = "(o.Client == who.Client || (m.Adopt && o.lease == (LeaseKey{})))"
M = [
 ("moved whether or not the match allows it", R, OS, [(MINE, "(o.Client == who.Client || o.lease == (LeaseKey{}))")]),
 ("a lease's open moved", R, OS, [(MINE, "(o.Client == who.Client || m.Adopt)")]),
 ("a lease's open of any client reconnected", R, OS, [(MINE, "(o.Client == who.Client || m.Adopt || o.lease != (LeaseKey{}))")]),
 ("the client matched whatever the match says", R, OS, [(MINE, "o.Client == who.Client")]),
 ("a create ID taken not looked at first", R, OS, [("t.endedLocked(who.Client, s) || t.takenLocked(who.Client, o)", "t.endedLocked(who.Client, s)")]),
 ("a client's own open taken for another under its ID", R, OS, [("	return taken && c != o.Client\n", "	return taken\n")]),
 ("a create ID taken meanwhile", R, OS, [("; taken || t.endedLocked(o.Client, o.Session) {", "; taken && false || t.endedLocked(o.Client, o.Session) {")]),
 ("a session ended meanwhile", R, OS, [("; taken || t.endedLocked(o.Client, o.Session) {", "; taken {")]),
 ("a client ended meanwhile", R, OS, [("	if !t.current(o.Client) {\n		return ErrStaleClient\n	}\n	from, to", "	from, to")]),
 ("the shard not listed in the new client's record", R, OS, [("	if moves {\n		if err := t.markShard(ctx, c, o.Ref.Shard); err != nil {\n			return err\n		}\n	}\n", "")]),
 ("a persistent open moved in the table alone", R, OS, [("	o.Client, o.Session = c, s\n	if o.persistent() {", "	o.Client, o.Session = c, s\n	if o.persistent() && !moves {")]),
 ("moved though its record was refused", R, OS, [("	if err == nil && moves {\n", "	if moves {\n")]),
 ("a refused move keeps the client", R, OS, [("		o.Client, o.Session = was.Client, was.Session\n", "		o.Session = was.Session\n")]),
 ("a refused move keeps the session", R, OS, [("		o.Client, o.Session = was.Client, was.Session\n", "		o.Client = was.Client\n")]),
 ("a refused move leaves its record moved", R, OS, [("		if o.persistent() && moves {\n			t.save(ctx, e, o) // its record may name c\n		}\n", "")]),
 ("the open's reference left behind", R, OS, [("	rehold(o.Ref)\n", "")]),
 ("the open's charge left behind", R, OS, [("	recharge(cappedOpens, 1)\n", "")]),
 ("the old client still charged", R, OS, [("		_ = t.chargeLocked(was, k, -n, false)\n", "")]),
 ("the new client not charged", R, OS, [("		_ = t.chargeLocked(o.Client, k, n, false)\n", "")]),
 ("a move past a cap charged nothing", R, OS, [("		_ = t.chargeLocked(o.Client, k, n, false)\n", "		_ = t.chargeLocked(o.Client, k, n, true)\n")]),
 ("the create ID left with the old client", R, OS, [("		delete(t.creates, from)\n		t.creates[to] = ref\n", "")]),
 ("the create ID kept for both clients", R, OS, [("		delete(t.creates, from)\n", "")]),
 ("the oplock left behind", R, OS, [("		g.client = o.Client\n		rehold(grantRef(g.id))\n", "")]),
 ("the oplock's reference left behind", R, OS, [("		rehold(grantRef(g.id))\n", "")]),
 ("the oplock counted for the old client", R, OS, [("			t.countGrantLocked(was, -1)\n", "")]),
 ("the budget reached unsaid", R, OS, [("				out.full = append(out.full, o.Client)\n			}\n		}\n	}\n	for _, ls", "			}\n		}\n	}\n	for _, ls")]),
 ("what a move raised never handed over", R, OS, [("	out.raise(t, sink)\n	return res, err\n}\n\n// attach", "	_ = sink\n	return res, err\n}\n\n// attach")]),
 ("the locks left behind", R, OS, [("		if ls.open != o {\n			continue\n		}\n		t.countOwnerLocked(ls.owner, -1)\n", "		if ls.open == o {\n			continue\n		}\n		t.countOwnerLocked(ls.owner, -1)\n")]),
 ("a lock state's owner left behind", R, OS, [("		ls.owner.Client = o.Client\n", "")]),
 ("a lock state's reference left behind", R, OS, [("		rehold(ls.ref)\n", "")]),
 ("the lock ranges' charge left behind", R, OS, [("		recharge(cappedRanges, len(ls.locks))\n", "")]),
 ("an owner counted for the old client", R, OS, [("		t.countOwnerLocked(ls.owner, -1)\n		ls.owner.Client", "		ls.owner.Client")]),
 ("the old client's record never looked at", R, OS, [("	t.unparked[was] = struct{}{} // no session may be left whose end releases its record\n", "")]),
 ("grace waits on for the old client", R, OS, [("		t.unowe(o, was)\n", "		t.unowe(o, who.Client)\n")]),
 ("the old client known for ever", R, OS, [("		if was != who.Client {\n			t.unadopt(was)\n		}\n", "")]),
 ("an owner's last lock state keeps its place", L, OS, [("	if t.owners[k] += n; t.owners[k] <= 0 {\n		delete(t.owners, k)\n		_ = t.chargeLocked(o.Client, cappedOwners, -1, false)\n	}\n", "	if t.owners[k] += n; t.owners[k] <= 0 {\n		delete(t.owners, k)\n	}\n")]),
 ("an owner charged for each lock state", L, OS, [("	if t.owners[k] == 0 {\n		_ = t.chargeLocked(o.Client, cappedOwners, 1, false)\n	}\n	if t.owners[k] += n", "	if n > 0 {\n		_ = t.chargeLocked(o.Client, cappedOwners, 1, false)\n	}\n	if t.owners[k] += n")]),
 ("a client's count of no grant kept", G, OS, [("	if t.granted[c] += n; t.granted[c] <= 0 {\n		delete(t.granted, c)\n	}\n", "	t.granted[c] += n\n")]),
 ("a client's end takes what moved", C, OS, [("now.client != c {\n				return nil // released", "now.client != c && false {\n				return nil // released")]),
 ("the service drops the request's word", V, VF, [("Fold: a.share.Fold, Adopt: req.Adopt,", "Fold: a.share.Fold,")]),
 ("the service lets every open move", V, VF, [("Fold: a.share.Fold, Adopt: req.Adopt,", "Fold: a.share.Fold, Adopt: true,")]),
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
    print("NOTHING PLANTED, AND RED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l)); sys.exit(1)
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-48s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
