"""Plants one bug at a time in CHANGE_NOTIFY's adapter half; each has to make a test fail."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
R, O, WI, P = "./internal/adapter/smb/", "./internal/adapter/smb/ops/", "./internal/adapter/smb/wire/", "./internal/adapter/smb/protocol/"
W, H, LW, ST, N = "internal/adapter/smb/protocol/watch.go", "internal/adapter/smb/ops/change_notify.go", "internal/adapter/smb/ops/lock_wait.go", "internal/adapter/smb/protocol/state.go", "internal/adapter/smb/wire/notify.go"
TD = "internal/adapter/smb/ops/tree_disconnect.go"
CR = "internal/adapter/smb/ops/create_handler.go"
M = [
 ("a request that waits though changes are kept", W, R, [("\tcase o.waiting():\n\t\tdefer o.mu.Unlock()\n\t\treturn o.take(q.Entries, q.Room)\n", "")]),
 ("a request of a closed open that waits", W, P, [("\tcase o.closed:\n", "\tcase false:\n")]),
 ("a watch for each request", W, R, [("\tfirst := o.watch == nil\n", "\tfirst := true\n")]),
 ("a watch its open knows only once it is set", W, R, [("\tif first {\n\t\to.watch, o.room = q.Watch, q.Room // the service may tell of a change before Start returns\n\t}\n\to.mu.Unlock()\n", "\to.mu.Unlock()\n"), ("\t\t\to.leave()\n\t\t\treturn err\n\t\t}\n\t}\n\tw := ", "\t\t\treturn err\n\t\t}\n\t\to.mu.Lock()\n\t\to.watch = q.Watch\n\t\to.mu.Unlock()\n\t}\n\tw := ")]),
 ("a refused watch kept", W, R, [("\t\t\to.leave()\n\t\t\treturn err\n\t\t}\n\t}\n\tw := ", "\t\t\treturn err\n\t\t}\n\t}\n\tw := ")]),
 ("a request that can't wait leaves its watch", W, R, [("\t\t\tq.Watch.Stop(out)\n", "\t\t\t_ = out\n")]),
 ("a request that can't wait takes back a shared watch", W, R, [("\t\tif first && o.leave() {", "\t\tif o.leave() {")]),
 ("a change between the watch and the wait lost", W, R, [("\tcase o.waiting():\n\t\tvar entries []wire.FileNotifyInformation\n\t\terr := o.take(&entries, w.room)\n\t\tw.done(entries, err)\n", "")]),
 ("the newest request answered first", W, R, [("\t\to.waits = append(o.waits, w)\n", "\t\to.waits = slices.Insert(o.waits, 0, w)\n")]),
 ("what was kept told to every request after", W, R, [("\tkept, size, why := o.kept, o.size, o.instead\n\to.empty(nil)\n", "\tkept, size, why := o.kept, o.size, o.instead\n")]),
 ("kept changes told though they don't fit", W, R, [("\tcase size > room:\n\t\treturn ErrNotifyEnumDir\n", "\tcase size > 8<<20:\n\t\treturn ErrNotifyEnumDir\n")]),
 ("the charge of what is dropped kept", W, R, [("\t\to.charges[i].Release()\n", "\t\t_ = i\n")]),
 ("a CANCEL that ends the watch", W, R, [("\to.waits = slices.Delete(o.waits, i, i+1)\n\tw.done(nil, core.ErrCancelled)\n", "\to.waits = slices.Delete(o.waits, i, i+1)\n\to.watch = nil\n\tw.done(nil, core.ErrCancelled)\n")]),
 ("a CANCEL that ends the oldest request", W, R, [("\ti := slices.Index(o.waits, w)\n\tif i < 0 {", "\ti := min(slices.Index(o.waits, w), 0)\n\tif i < 0 {"), ("\tw.done(nil, core.ErrCancelled)\n}", "\to.waits = slices.Clip(o.waits)\n\tw.done(nil, core.ErrCancelled)\n}")]),
 ("a change no filter names answers a request", W, R, [("\tif o.watch != w || len(changes) == 0 && why == nil {", "\tif o.watch != w {")]),
 ("a change told to every request", W, R, [("\ttold := min(len(o.waits), 1)\n", "\ttold := len(o.waits)\n")]),
 ("a directory's end told to one request", W, R, [("\t\to.empty(nil)\n\t\ttold = len(o.waits)\n", "\t\to.empty(nil)\n")]),
 ("a directory's watch kept past its end", W, R, [("\t\to.watch = nil\n\t\tw.Forget()\n\t\to.empty(nil)\n\t\ttold", "\t\tw.Forget()\n\t\to.empty(nil)\n\t\ttold")]),
 ("a directory's end not told after changes were lost", W, R, [("\t\tw.Forget()\n\t\to.empty(nil)\n\t\ttold", "\t\tw.Forget()\n\t\ttold")]),
 ("changes past the reply that waits told", W, R, [("\t\tif why == nil && size > o.waits[0].room {", "\t\tif why == nil && size > 8<<20 {")]),
 ("an answered request that still waits", W, R, [("\t\to.waits = slices.Delete(o.waits, 0, told)\n", "")]),
 ("changes lost with nobody told", W, R, [("\tcase why != nil:\n\t\to.empty(why)\n\tdefault:", "\tdefault:")]),
 ("changes kept past the node's cap", W, R, [("\tif err != nil || o.size+size > o.room {", "\tif _ = err; o.size+size > o.room {")]),
 ("changes kept past what the first request takes", W, R, [("\tif err != nil || o.size+size > o.room {", "\tif err != nil {")]),
 ("a close that leaves the watch", W, R, [("\tif o.leave() {\n\t\tw.Stop(ctx)\n\t}\n}", "\to.leave()\n\t_ = w\n}")]),
 ("an ended open's watch taken back", W, R, [("\to.shut()\n\to.leave()\n", "\tif w := o.shut(); o.leave() {\n\t\tw.Stop(context.Background())\n\t}\n")]),
 ("a close that answers no request", W, R, [("\tfor _, w := range o.waits {\n\t\tw.done(nil, ErrNotifyCleanup)\n\t}\n", "")]),
 ("a closing open that takes requests", W, P, [("\to.closed = true\n", "")]),
 ("a header's room not counted in a reply", W, R, [(" - replyLen - sealRoom", " - sealRoom")]),
 ("the room to encrypt a reply not counted", W, R, [(" - replyLen - sealRoom", " - replyLen")]),
 ("a request that waits with its client's room", W, R, [("room: min(q.Room, o.room, ParkedNotifyRoom)", "room: min(q.Room, o.room)")]),
 ("a later request that waits with its own room", W, R, [("room: min(q.Room, o.room, ParkedNotifyRoom)", "room: min(q.Room, ParkedNotifyRoom)")]),
 ("a request that waits past its own room", W, R, [("room: min(q.Room, o.room, ParkedNotifyRoom)", "room: min(o.room, ParkedNotifyRoom)")]),
 ("each request's room the bound of the next", W, R, [("\tif first {\n\t\to.watch, o.room = q.Watch, q.Room //", "\to.room = q.Room\n\tif first {\n\t\to.watch = q.Watch //")]),
 ("a watch's bound kept for the next watch", W, R, [("o.watch, o.room = q.Watch, q.Room //", "if o.watch = q.Watch; o.room == 0 {\n\t\t\to.room = q.Room\n\t\t} //")]),
 ("directories' names not selected", H, O, [("\t{notifyFileName | notifyDirName, nameChanges},", "\t{notifyFileName, nameChanges},")]),
 ("a creation time not selected", H, O, [("\t{notifyLastWrite | notifyLastAccess | notifyCreation, vfs.ChangeTimes},", "\t{notifyLastWrite | notifyLastAccess, vfs.ChangeTimes},")]),
 ("security taken for attributes", H, O, [("\t{notifySecurity, vfs.ChangeSecurity},", "\t{notifySecurity, vfs.ChangeAttrs},")]),
 ("a request past MaxTransactSize", H, O, [("\tcase a.OutputBufferLength > maxTransfer || !s.Pays(uint64(a.OutputBufferLength)):", "\tcase !s.Pays(uint64(a.OutputBufferLength)):")]),
 ("a request that doesn't pay", H, O, [("\tcase a.OutputBufferLength > maxTransfer || !s.Pays(uint64(a.OutputBufferLength)):", "\tcase a.OutputBufferLength > maxTransfer:")]),
 ("a directory a CREATE opened taken for a file", CR, O, [("\topen.Directory = res.File.IsDir()\n", "")]),
 ("a file watched", H, O, [("\tcase !o.Directory:", "\tcase false:")]),
 ("a directory watched without the right", H, O, [("\tcase o.Access&vfs.ListDirectory == 0:", "\tcase false:")]),
 ("a tree never watched", H, R, [("Recursive: a.Flags&flagWatchTree != 0", "Recursive: false")]),
 ("a tree always watched", H, R, [("Recursive: a.Flags&flagWatchTree != 0", "Recursive: true")]),
 ("a word before its watch is known dropped", H, R, [("\tif !ok {\n\t\tws.setting.Lock()\n\t\tw, ok = ws.of.Load(id)\n\t\tws.setting.Unlock()\n\t}\n", "")]),
 ("a client's end misses a watch being set", H, R, [("\tws.setting.Lock()\n\tdefer ws.setting.Unlock()\n\tvar of []*watch\n", "\tvar of []*watch\n")]),
 ("a client's end ends every client's watches", H, R, [("w := w.(*watch); w.call.Client == client {", "w := w.(*watch); w.call.Client == client || w.call.Client != client {")]),
 ("a directory's end not known", H, R, [("\t\tcase c.What&vfs.ChangeDeletePending != 0:", "\t\tcase false:")]),
 ("the service's lost changes not known", H, R, [("\t\tcase c.What&vfs.ChangeEnumerate != 0:", "\t\tcase false:")]),
 ("a path too long told", H, R, [("entries[i].Size() > entries[i].MaxWire(0)", "entries[i].Size() < 0")]),
 ("some of the changes told beside those lost", H, R, [("\tif why != nil {\n\t\tentries = nil\n\t}\n", "")]),
 ("a file's name taken for a directory's", H, R, [("\t\tif c.Dir {", "\t\tif !c.Dir {")]),
 ("a filter of one kind told of both", H, R, [("\t\tif w.filter&bit == 0 {", "\t\tif w.filter&(notifyFileName|bit) == 0 {")]),
 ("a rename's two names swapped", H, R, [("\tactionRenamedOld = 4\n\tactionRenamedNew = 5\n", "\tactionRenamedOld = 5\n\tactionRenamedNew = 4\n")]),
 ("a name hidden by a rename told", H, R, [("\t\tcase shown && toShown:", "\t\tcase shown:")]),
 ("a hidden name told", H, R, [("\tif !shown {\n\t\treturn nil\n\t}\n\treturn []wire", "\treturn []wire")]),
 ("a path in the store's slashes", H, R, [("strings.Join(names, `\\`)", "strings.Join(names, `/`)")]),
 ("a name not spelled by its share's rule", H, R, [(", names: s.Tree.Names,\n", ",\n")]),
 ("a response written for changes that don't fit", H, R, [("\tif x == nil || len(x.res.Entries) == 0 {", "\tif x == nil {")]),
 ("a request that waited answered with no body", H, R, [("func (x *changeNotifyReply) IsZero() bool { return x.res == nil }", "func (x *changeNotifyReply) IsZero() bool { return x.res == nil || len(x.res.Entries) == 0 }")]),
 ("no reply reserved for what is kept", H, O, [("\treturn wire.NotifyFixed + int(a.OutputBufferLength), true\n", "\treturn wire.NotifyFixed, true\n")]),
 ("an entry's padding not counted", N, WI, [("\t\tn += (entries[i].Size() + notifyAlign - 1) &^ (notifyAlign - 1)\n", "\t\tn += entries[i].Size()\n")]),
 ("a character past the first plane counted as one unit", N, WI, [("\t\tn += utf16Unit * utf16.RuneLen(r)\n", "\t\tn += utf16Unit * min(1, utf16.RuneLen(r))\n")]),
 ("a client's end leaves its watches", LW, R, [("\t\tw.open.Ended()\n", "\t\t_ = w\n")]),
 ("an open's close leaves its watch", ST, R, [("\t\to.Watch.Close(ctx)\n", "\t\t_ = ctx\n")]),
 ("a share's end leaves its watches", ST, R, [("\t\to.Watch.Ended()\n", "\t\t_ = o\n")]),
 ("a tree's end leaves its watches", TD, R, [("\tfor _, o := range opens {\n\t\to.Close(ctx)\n\t}\n", "")]),
 ("a CLOSE that leaves the watch", 'internal/adapter/smb/ops/close.go', './internal/adapter/smb/', [('\topen.Close(outlasting)\n', '\topen.Locks.Close(outlasting)\n')]),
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
