"""Plants one bug at a time in what an SMB open may do and in the marks it leaves; each has to make a test fail that asks as a client does."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
AU, RM, CK = "pkg/metadata/auth.go", "pkg/metadata/remove.go", "pkg/openstate/checks.go"
NS, OP = "internal/vfs/names.go", "internal/vfs/opens.go"
E3, RN, SI = "internal/adapter/nfs/ops/v3/errors.go", "internal/adapter/smb/ops/rename.go", "internal/adapter/smb/ops/setinfo.go"
MARKED, READONLY = "TestADirectoryMarkedForDeletionKeepsItsNameOverNFS", "TestAReadOnlyMarkerSetOverSMBHoldsOverNFS"
HANDLE, BACKUP, UNLINK = "TestAHandleDoesWhatItWasOpenedForAlone", "TestABackupHandleDoesWhatItWasOpenedForAlone", "TestADeleteOnCloseTheDirectoryRefusesIsCounted"
PKG = {t: "./internal/node/" for t in (MARKED, READONLY, HANDLE, BACKUP, UNLINK)}
M = [
 ('a marked directory renamed', CK, MARKED, [('\t\tif what&(ChangeRename|ChangeAddEntry) != 0 && e.pending != nil {\n', '\t\tif what&ChangeAddEntry != 0 && e.pending != nil {\n')]),
 ('a name made in a marked directory', CK, MARKED, [('\t\tif what&(ChangeRename|ChangeAddEntry) != 0 && e.pending != nil {\n', '\t\tif what&ChangeRename != 0 && e.pending != nil {\n')]),
 ('a marked directory told as gone', E3, MARKED, [('{Err: vfs.ErrDeletePending, Status: acces}', '{Err: vfs.ErrDeletePending, Status: status(wire.NFS3ErrStale)}')]),
 ('a read-only file written', AU, READONLY, [('\tif f.IsReadOnly() && !f.IsDir() && want&(entity.WriteData|entity.AppendData) != 0 {\n', '\tif f.IsReadOnly() && f.IsRoot() && want&(entity.WriteData|entity.AppendData) != 0 {\n')]),
 ('a read-only directory that takes no name', AU, READONLY, [('\tif f.IsReadOnly() && !f.IsDir() && want&(entity.WriteData|entity.AppendData) != 0 {\n', '\tif f.IsReadOnly() && want&(entity.WriteData|entity.AppendData) != 0 {\n')]),
 ('a read-only file removed', NS, READONLY, [('\tif f.IsReadOnly() && (g == nil || !g.IgnoreReadOnly) {\n', '\tif f.IsReadOnly() && f.IsRoot() {\n'), ('\t\tif child.IsReadOnly() && (through == nil || !through.IgnoreReadOnly) {\n', '\t\tif child.IsReadOnly() && child.IsRoot() {\n', RM)]),
 ('a read-only directory removed', NS, READONLY, [('\tif f.IsReadOnly() && (g == nil || !g.IgnoreReadOnly) {\n', '\tif f.IsReadOnly() && !f.IsDir() && (g == nil || !g.IgnoreReadOnly) {\n'), ('\t\tif child.IsReadOnly() && (through == nil || !through.IgnoreReadOnly) {\n', '\t\tif child.IsReadOnly() && !child.IsDir() && (through == nil || !through.IgnoreReadOnly) {\n', RM)]),
 ('a read-only file that keeps its name', NS, READONLY, [('\t\tdst, err := fs.entryIf(ctx, a, to, toName)\n', '\t\tif src.IsReadOnly() {\n\t\t\treturn vfs.RenameResult{}, vfs.ErrAccess\n\t\t}\n\t\tdst, err := fs.entryIf(ctx, a, to, toName)\n')]),
 ("a marker SMB can't clear", SI, READONLY, [('\t\tAttributes: b.FileAttributes,\n', '\t\tAttributes: b.FileAttributes &^ 0x80,\n')]),
 ('a write judged by its user', CK, HANDLE, [('\t\tif conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 || want&^op.Mode.Access&entity.WriteData != 0 {\n', '\t\tif conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 && op.Mode.Access&entity.ReadData == 0 {\n'), ('\t\tif e.file == f.ID && t.confirmed(op) && conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 {\n', '\t\tif e.file == f.ID && t.confirmed(op) && op.Mode.Access&entity.ReadData == 0 && conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 {\n')]),
 ('a DACL judged by its user', AU, HANDLE, [('\tif through != nil && (through.File != f.ID || through.Granted&want != want) {\n', '\tif through != nil && (through.File != f.ID || want&entity.WriteACL == 0 && through.Granted&want != want) {\n')]),
 ('a rename judged by its user', RN, HANDLE, [('\tif c.open.Access&vfs.Delete == 0 {\n', '\tif c.open.Access == 0 {\n'), ('\tif through != nil && (through.File != f.ID || through.Granted&want != want) {\n', '\tif through != nil && (through.File != f.ID || want&entity.Delete == 0 && through.Granted&want != want) {\n', AU), ('\tif through.Granted&entity.Delete == 0 {\n', '\tif through.Granted == 0 {\n', AU), ('\tif !Holds(g, entity.Delete) || !bytes.Equal(g.Via, via) {\n', '\tif !bytes.Equal(g.Via, via) {\n', "internal/vfs/authz/authz.go")]),
 ('a backup handle that sets any DACL', AU, BACKUP, [('\tif through != nil && (through.File != f.ID || through.Granted&want != want) {\n', '\tif through != nil && (through.File != f.ID || (!through.Privileged || want&entity.WriteACL == 0) && through.Granted&want != want) {\n')]),
 ('a backup handle that gives any owner', AU, BACKUP, [('\tif through != nil && (through.File != f.ID || through.Granted&want != want) {\n', '\tif through != nil && (through.File != f.ID || (!through.Privileged || want&entity.WriteOwner == 0) && through.Granted&want != want) {\n')]),
 ('a refused unlink told to nobody', OP, UNLINK, [('\tfs.refusals.Inc()\n', '')]),
 ('a file removed from an immutable directory', AU, UNLINK, [('\tfor _, f := range []entity.File{d, child} {\n\t\tif f.IsImmutable() || f.IsAppendOnly() {\n', '\tfor _, f := range []entity.File{child} {\n\t\tif f.IsImmutable() || f.IsAppendOnly() {\n')]),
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
