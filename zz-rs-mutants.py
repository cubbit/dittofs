"""Plants one bug at a time in what an SMB open is once its client takes it back; each has to make a test fail that asks as the client does."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
D1, L, O, N = "pkg/openstate/durable.go", "pkg/openstate/locks.go", "pkg/openstate/opens.go", "internal/node/node.go"
EN = "internal/adapter/smb/ops/client.go"
CH, DU, SI, WR, VO, CL = "internal/adapter/smb/ops/create_handler.go", "internal/adapter/smb/ops/durable.go", "internal/adapter/smb/ops/setinfo.go", "internal/adapter/smb/ops/write.go", "internal/vfs/opens.go", "pkg/openstate/clients.go"
LEFT, ONCE, GONE, MOVE = "TestAPersistentOpenIsAsLeftOnceTheNodeIsBack", "TestALockSentAgainOnceTheNodeIsBackIsHeldOnce", "TestADeleteOnCloseOpenOfARevokedClientDeletesItsFile", "TestADurableOpenMovesWithItsLockItsModeAndItsAccess"
LOSS, GOES, STAYS, BOX = "TestALostSyncWindowFailsOneFlushOfAnOpenTakenBack", "TestADurableOpenGoesWithTheNodeAndNotWithItsConnection", "TestAPersistentOpenStaysWriteThrough", "TestAProfileContainerKeepsEveryAnsweredWrite"
DA, RM = "internal/vfs/data.go", "pkg/engine/remove.go"
PKG = {t: "./internal/node/" for t in (LEFT, ONCE, GONE, MOVE, LOSS, GOES, STAYS, BOX)}
M = [
 ('a session named by no epoch', N, LEFT, [('\tad.NodeEpoch = n.open.Epoch\n', '\tad.NodeEpoch = func() uint64 { return 0 }\n')]),
 ("an open taken back in its old session's name", D1, LEFT, [('\to.Client, o.Session = c, s\n', '\to.Client = c\n')]),
 ('a persistent handle granted as a durable one', DU, LEFT, [('\t\t\treq.Durability = vfs.DurabilityPersistent\n', '\t\t\treq.Durability = vfs.DurabilityDurable\n')]),
 ('a deny mode lost with the node', D1, LEFT, [('OpenMode{Access: rec.Access, Deny: rec.Deny, ', 'OpenMode{Access: rec.Access, ')]),
 ('a lease lost with the node', D1, LEFT, [('\t\tif l := rec.Lease; l != nil {\n', '\t\tif l := rec.Lease; l != nil && l.State == 0 {\n')]),
 ('the locks lost with the node', D1, LEFT, [('\t\tfor _, l := range locks {\n\t\t\tls, _, err', '\t\tfor _, l := range locks[:0] {\n\t\t\tls, _, err')]),
 ('one lock of two lost with the node', D1, LEFT, [('\t\tfor _, l := range locks {\n\t\t\tls, _, err', '\t\tfor _, l := range locks[:min(1, len(locks))] {\n\t\t\tls, _, err')]),
 ("a lock's sequence lost with the node", D1, ONCE, [(', LockSeq: rec.LockSeq},', '},')]),
 ("a lock's sequence never stored", O, ONCE, [('r.AppVersion, r.LockSeq = k.Timeout, k.Create, k.Instance.ID, k.Instance.Version, k.LockSeq\n', 'r.AppVersion = k.Timeout, k.Create, k.Instance.ID, k.Instance.Version\n')]),
 ('no lock replay through an open taken back', CH, ONCE, [('(a.Asked.DurableV2 != nil || a.Asked.ReconnectV2 != nil)', 'a.Asked.DurableV2 != nil')]),
 ('a delete on close lost with the node', D1, GONE, [('DeleteMark{OnClose: rec.DeleteOnClose, By: rec.DeleteBy},', 'DeleteMark{By: rec.DeleteBy},')]),
 ("a revoked client's opens left", CL, GONE, [('\t\tif err := t.d.Clients.Delete(ctx, c); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tt.forget(ctx, c, out)\n\t\treturn nil\n\t}\n\tif err := t.d.Clients.DropShards', '\t\treturn t.d.Clients.Delete(ctx, c)\n\t}\n\tif err := t.d.Clients.DropShards')]),
 ('a file left once open state closed its last open', VO, GONE, [('\t\tfs.closed(ctx, share, f, r)\n\t})\n', '\t\t_ = r\n\t})\n')]),
 ('a lock left with the old client', D1, MOVE, [('\t\tif ls.open != o {\n\t\t\tcontinue\n\t\t}\n\t\tt.countOwnerLocked(ls.owner, -1)\n', '\t\tif ls.open != o || was != o.Client {\n\t\t\tcontinue\n\t\t}\n\t\tt.countOwnerLocked(ls.owner, -1)\n')]),
 ('a mode the reconnect asks again', CH, MOVE, [('open.WriteThrough, open.Persistent = res.WriteThrough,', 'open.WriteThrough, open.Persistent = a.CreateOptions&wire.FileWriteThrough != 0,')]),
 ("a mode set that the open's primary is not told", SI, MOVE, [('\tif through != c.open.WriteThrough {\n', '\tif through != c.open.WriteThrough && c.open.Persistent {\n')]),
 ('a WRITE unstable through a write-through open', WR, MOVE, [('\tif o.WriteThrough || a.Flags', '\tif a.Flags'), ('a.writeThrough || (opened', '(opened', 'internal/vfs/data.go')]),
 ("a persistent handle's WRITEs unstable", WR, STAYS, [('\tif o.WriteThrough || a.Flags', '\tif a.Flags'), ('st != vfs.Unstable || a.writeThrough || (opened && a.policy.SMB&entity.SMBContinuouslyAvailable != 0)', 'st != vfs.Unstable || (opened && a.policy.SMB != a.policy.SMB)', 'internal/vfs/data.go')]),
 ("a container's WRITEs unstable", WR, BOX, [('\tif o.WriteThrough || a.Flags', '\tif a.Flags'), ('st != vfs.Unstable || a.writeThrough || (opened && a.policy.SMB&entity.SMBContinuouslyAvailable != 0)', 'st != vfs.Unstable || (opened && a.policy.SMB != a.policy.SMB)', 'internal/vfs/data.go')]),
 ('a persistent handle a SET_INFO makes unstable', SI, STAYS, [('\tthrough := c.open.Persistent || m.Mode', '\tthrough := m.Mode')]),
 ('a loss forgotten by the reconnect', D1, LOSS, [('\to.Client, o.Session = c, s\n', '\to.Client, o.Session, o.LossSeen = c, s, ^uint64(0)\n')]),
 ('a loss told at each FLUSH', D1, LOSS, [('\t\to.LossSeen = loss\n', '')]),
 ('a durable open closed with its connection', D1, GOES, [('\to.parked = t.d.Clock.Elapsed() + o.Durable.Timeout\n', '\to.parked = t.d.Clock.Elapsed()\n')]),
 ("a container's lease lost with the node", D1, BOX, [('\t\tif l := rec.Lease; l != nil {\n', '\t\tif l := rec.Lease; l != nil && l.State == 0 {\n')]),
 ('a container cut at a page', SI, BOX, [('\tsize := int64(e.EndOfFile) //nolint:gosec // one past an int64 is below 0, which the service refuses\n', '\tsize := int64(e.EndOfFile) &^ 4095\n')]),
 ('a truncate that records no removal', RM, BOX, [('\treturn e.phase1(ctx, r, entity.RemoveOp{Kind: entity.RemoveTruncate, Extent: r.x})\n', '\te.release(r, false)\n\treturn nil\n')]),
 ('an end sent again for the Gen it named', EN, MOVE, [('\t\tif gen <= e.how.Gen || c.Stopped()', '\t\tif gen == 0 || c.Stopped()')]),
 ('an access the reconnect asks again', CH, MOVE, [('t.ID, res.Ref, res.Granted, c.req.Lease\n', 't.ID, res.Ref, vfs.Access(a.DesiredAccess), c.req.Lease\n')]),
]
M = [m for m in M if any(o in m[0] for o in os.environ.get("ONLY", "").split("|"))]
D = tempfile.mkdtemp()
def run(i):
    name, f, test, pairs = M[i]
    text = {}
    for old, new, *at in pairs:
        g = at[0] if at else f
        s = text.get(g) or open(g).read()
        if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
        text[g] = s.replace(old, new)
    over = {}
    for k, (g, s) in enumerate(text.items()):
        over[os.path.abspath(g)] = os.path.join(D, "%d-%d.go" % (i, k)); open(over[os.path.abspath(g)], "w").write(s)
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": over}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=2m", "-vet=off", "-overlay", o, "-run", "^%s$" % test, PKG[test]], capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"    --- FAIL: \S+", t) or re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0].strip()
clean = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", "-run", "^(%s)$" % "|".join(PKG), *sorted(set(PKG.values()))], capture_output=True, text=True)
if clean.returncode: # a test that fails with nothing planted "catches" every bug
    print("NOTHING PLANTED, AND RED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "_test.go:" in l)); sys.exit(1)
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-48s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
