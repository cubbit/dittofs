"""Plants one bug at a time in what one protocol makes of a file and the other reads; each has to make a test fail that asks as both clients do."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
WS, NS, AT, OP, RS = "internal/vfs/watches.go", "internal/vfs/names.go", "internal/vfs/attrs.go", "internal/vfs/opens.go", "internal/vfs/spelling.go"
SO, SR, EW, EO, MA, MT = "pkg/openstate/opens.go", "pkg/openstate/rename.go", "pkg/engine/write.go", "pkg/engine/overlay.go", "pkg/metadata/auth.go", "pkg/metadata/attrs.go"
CN, SI, QF, CH, OI = "internal/adapter/smb/ops/change_notify.go", "internal/adapter/smb/ops/setinfo.go", "internal/adapter/smb/ops/queryinfo_file.go", "internal/adapter/smb/ops/create_handler.go", "internal/adapter/smb/ops/ioctl/objectid.go"
FN, TG = "internal/adapter/translate/filenames.go", "internal/adapter/translate/target.go"
ER, HO, RV, CB, TR, BK, FI = "internal/adapter/smb/ops/errors.go", "internal/adapter/smb/ops/holds.go", "pkg/openstate/recovery.go", "internal/adapter/smb/callbacks.go", "internal/adapter/smb/protocol/trees.go", "internal/adapter/smb/protocol/breaks.go", "internal/adapter/smb/ops/fileid.go"
GRACE, GONE = "TestACreateWaitsOutTheNodesGrace", "TestAShareRemovedEndsWhatWaitsOnIt"
WATCH, NAMES, LINK, RENAME, ATTR, MEMBER = "TestAnNFSChangeReachesAnSMBWatch", "TestANameIsReadAsEachProtocolSpellsIt", "TestALinkMadeOverNFSIsReadOverSMB", "TestAnOpenOverNFSKeepsItsDirectorysNameOverSMB", "TestAnAttributeIsTheSameFileOverBoth", "TestAMemberActsOnAnothersFile"
PKG = {t: "./internal/node/" for t in (WATCH, NAMES, LINK, RENAME, ATTR, MEMBER, GRACE, GONE)}
M = [
 ('a removed name told to no watch', NS, WATCH, [('\tfs.changedIn(ctx, dir.H, openstate.Change{What: openstate.ChangeRemove, Name: name, Dir: f.IsDir()})\n', '')]),
 ('a rename told to no watch', NS, WATCH, [('\t\tfs.changedIn(ctx, from.H, openstate.Change{What: openstate.ChangeRename, Name: fromName, To: toName, Dir: src.IsDir()})\n', '')]),
 ('a change told under the name NFS gave', CN, WATCH, [('\t\tname, shown := translate.NameToSMB(part, w.names)\n', '\t\tname, shown := translate.NameToSMB(part, w.names)\n\t\tname, shown = string(part), true\n')]),
 ("a directory's change told nowhere", WS, WATCH, [('\tif !f.IsDir() || f.IsRoot() {\n\t\treturn\n', '\tif !f.IsRoot() || f.IsRoot() {\n\t\treturn\n')]),
 ('a write through a named open told nowhere', WS, WATCH, [('\t\tif err == nil && name != nil {\n', '\t\tif err == nil && name != nil && a == nil {\n')]),
 ('the watch of a directory that is gone left', SR, WATCH, [('\t\t\tt.endWatches(e, &out)\n', '')]),
 ('a name SMB spells stored as it came', FN, NAMES, [('\tif rule != vfs.NamesWindows {\n\t\tstored = vfs.UnspellReserved(stored)\n\t}\n', '')]),
 ("a windows share's name spelled back", FN, NAMES, [('\tif rule != vfs.NamesWindows {\n\t\tstored = vfs.UnspellReserved(stored)\n\t}\n', '\tstored = vfs.UnspellReserved(stored)\n')]),
 ("a windows share's spelled name hidden", FN, NAMES, [('\tif rule == vfs.NamesWindows {\n\t\tif holdsReserved', '\tif rule == vfs.NamesWindows && len(stored) == 0 {\n\t\tif holdsReserved')]),
 ('a name NFS gives a windows share as it came', RS, NAMES, [('\treturn entity.SpellReserved(name)\n', '\treturn name\n')]),
 ("a device's name not opened", FN, NAMES, [('\tstored := []byte(name)\n\tif !utf8.Valid(stored) || holdsReserved(stored) {\n', '\tstored := []byte(name)\n\tif !utf8.Valid(stored) || holdsReserved(stored) || vfs.ReservedDevice(stored) {\n')]),
 ('a name that is not UTF-8 listed', FN, NAMES, [('\tif !utf8.Valid(stored) || unstorable(stored) {\n\t\treturn "", false\n', '\tif unstorable(stored) {\n\t\treturn "", false\n'), ('\tif !bytes.Equal(vfs.UnspellReserved(stored), stored) {\n', '\tif utf8.Valid(stored) && !bytes.Equal(vfs.UnspellReserved(stored), stored) {\n')]),
 ("a target with NFS's slashes", TG, LINK, [('\tshown = strings.Join(parts, `\\`)\n', '\tshown = strings.Join(parts, `/`)\n')]),
 ('every target relative', TG, LINK, [('\treturn shown, !strings.HasPrefix(string(stored), "/"), nil\n', '\treturn shown, true, nil\n')]),
 ("an open over NFS that keeps no directory's name", SO, RENAME, [('\t\tif !o.Via.IsZero() {\n\t\t\tt.via[o.Via]++\n', '\t\tif !o.Via.IsZero() && o.ID != 0 {\n\t\t\tt.via[o.Via]++\n')]),
 ('a write that moves a suspended time', EW, ATTR, [('\t\tif o.Suspend&entity.TimeModify == 0 {\n', '\t\tif o.Suspend&entity.TimeModify == 0 || b != nil {\n')]),
 ('a suspended write dated by the time it leaves', EW, ATTR, [('\t\tat:        now,\n\t\tsetsMtime: mtime != 0,\n', '\t\tat:        time.Unix(0, mtime),\n\t\tsetsMtime: mtime != 0,\n')]),
 ("a suspension that holds every open's writes", SO, ATTR, [('\t\t\ttimes = op.Suspended\n', '\t\t\tfor _, x := range e.opens {\n\t\t\t\ttimes |= x.Suspended\n\t\t\t}\n')]),
 ('an allocation that grows the file', SI, ATTR, [('vfs.Attrs{}.WithSize(size), ShrinkOnly: true})', 'vfs.Attrs{}.WithSize(size)})')]),
 ("the store's id as FileIdInformation's", QF, ATTR, [('\t\tFileID:             translate.FileID128(q.s.Tree.FileIDHigh, f.Number),\n', '\t\tFileID:             [16]byte(f.ID),\n')]),
 ("the store's id in FileInternalInformation", QF, ATTR, [('\treturn &wire.FileInternalInformation{IndexNumber: f.Number}, nil\n', '\treturn &wire.FileInternalInformation{IndexNumber: uint64(f.ID[0])<<0 | uint64(f.ID[1])<<8 | uint64(f.ID[2])<<16 | uint64(f.ID[3])<<24 | uint64(f.ID[4])<<32 | uint64(f.ID[5])<<40 | uint64(f.ID[6])<<48 | uint64(f.ID[7])<<56}, nil\n')]),
 ("the store's id in QFid", CH, ATTR, [('diskIDReply{DiskFileID: res.File.Number, ', 'diskIDReply{DiskFileID: uint64(res.File.ID[0])<<0 | uint64(res.File.ID[1])<<8 | uint64(res.File.ID[2])<<16 | uint64(res.File.ID[3])<<24 | uint64(res.File.ID[4])<<32 | uint64(res.File.ID[5])<<40 | uint64(res.File.ID[6])<<48 | uint64(res.File.ID[7])<<56, ')]),
 ("the store's id as the object's", OI, ATTR, [('\tid := translate.FileID128(tree.FileIDHigh, f.Number)\n', '\tid := translate.FileID128(tree.FileIDHigh, f.Number)\n\tid = [16]byte(f.ID)\n')]),
 ('a hidden file shown by who cuts it', OP, ATTR, [('\tif req.OverwriteMarkers {\n\t\tset = markers(req)\n\t}\n', '\tset = markers(req)\n')]),
 ("a hidden file closed to who can't say so", OP, ATTR, [('\tif overwrite && req.OverwriteMarkers && f.Flags', '\tif overwrite && f.Flags')]),
 ("a member's time refused over SMB", AT, MEMBER, [('\tasked := rightsOf(', '\tgrant = nil\n\tasked := rightsOf('), ('\tonOpen := grant == nil && ', '\tonOpen := grant != nil && ')]),
 ("a member's time taken over NFS", MT, MEMBER, [('\t\tif !ok {\n\t\t\treturn merrs.NewPermissionDeniedError("only the owner, or write attributes in an ACL, changes the times")\n', '\t\tif !ok && owner {\n\t\t\treturn merrs.NewPermissionDeniedError("only the owner, or write attributes in an ACL, changes the times")\n')]),
 ('a removal judged on the file alone', MA, MEMBER, [('\tonDir, err := allows(r, id, d, entity.DeleteChild, false)\n', '\tonDir, err := allows(r, id, d, entity.DeleteChild, false)\n\tonDir = false\n')]),
 ('a removal judged on neither', MA, MEMBER, [('\tif !onDir && !onFile {\n', '\tif !onDir && !onFile && d.IsRoot() {\n')]),
 ('a CREATE refused for the grace at once', ER, GRACE, [('Status: wire.StatusFileNotAvailable, Hold: h.grace},', 'Status: wire.StatusFileNotAvailable},')]),
 ('a grace waited for as a break is', ER, GRACE, [('Status: wire.StatusFileNotAvailable, Hold: h.grace},', 'Status: wire.StatusFileNotAvailable, Hold: h.recall},')]),
 ('a grace that leaves no time for a break after it', HO, GRACE, [('\t\treturn g.Until.Add(breakDeadline)\n', '\t\treturn g.Until.Add(breakDeadline / 2)\n')]),
 ('a grace that holds nobody back', RV, GRACE, [('\tcase grace && !reclaim:\n\t\treturn true, t.graceError(sh, now)\n', '\tcase grace && !reclaim:\n\t\treturn true, nil\n')]),
 ('a removal SMB is not told of', CB, GONE, [('\t\tc.sessions.EndShare(what.Client, what.Share, what.Moved)\n', '')]),
 ("every tree ended with the share's", TR, GONE, [('\t\tcase c.tree.Share != share:\n', '\t\tcase c.tree.Share != share && share == (vfs.ShareID{}):\n')]),
 ('what waits on the share left waiting', BK, GONE, [('\t\t\to.Ended(core.ErrNoTree)\n', '\t\t\t_, _ = o, core.ErrNoTree\n')]),
 ('a waiting LOCK told its server stopped', BK, GONE, [('\t\t\to.Ended(core.ErrNoTree)\n', '\t\t\t_ = core.ErrNoTree\n\t\t\to.Ended(vfs.ErrIO)\n')]),
 ("a watch's end told as a cancel", ER, GONE, [('{Err: protocol.ErrNotifyCleanup, Status: wire.StatusNotifyCleanup}', '{Err: protocol.ErrNotifyCleanup, Status: wire.StatusCancelled}')]),
 ('a gone tree told as a closed file', ER, GONE, [('{Err: core.ErrNoTree, Status: wire.StatusNetworkNameDeleted}', '{Err: core.ErrNoTree, Status: wire.StatusFileClosed}')]),
]
M = [m for m in M if any(o in m[0] for o in os.environ.get("ONLY", "").split("|"))]
D = tempfile.mkdtemp()
def run(i):
    name, f, test, pairs = M[i]
    s = open(f).read()
    for old, new in pairs:
        if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
        s = s.replace(old, new)
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s)
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=12m", "-vet=off", "-overlay", o, "-run", "^%s$" % test, PKG[test]], capture_output=True, text=True)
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
