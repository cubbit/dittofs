"""Plants one bug at a time in dt's shares file and its reset; each has to make a test fail, and a skipped test counts as none."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
F, U = "./test/harness/fixture/", "./test/harness/run/"
H, V, C, N = "test/harness/fixture/shares.go", "test/harness/fixture/server.go", "test/harness/fixture/spec.go", "test/harness/fixture/mount.go"
R445 = "-"
LOAD, BAD, LIVE, SRV = "TestLoadShares$", "TestLoadSharesRefuses$", "TestServerSharesFile$", "TestServer$"
M = [
 ("an unknown flag passed over", H, F, BAD, [('				return nil, nil, fmt.Errorf("%s: share %s: %s is no flag dt sets", path, name, flag)\n', '				continue\n')]),
 ("a value of another kind passed over", H, F, BAD, [('			if !ok {\n', '			if !ok && v == flag {\n')]),
 ("a share with no name taken", H, F, BAD, [('		if name == "" {\n', '		if name == "-" {\n')]),
 ("a file with no share taken", H, F, BAD, [('	if len(list) == 0 {\n', '	if len(list) < 0 {\n')]),
 ("a file that isn't there taken for none", H, F, BAD, [('	if path == "" {\n', '	if _, err := os.Stat(path); err != nil {\n')]),
 ("two flags swapped", H, F, LOAD, [("&s.Encrypt }", "&s.X }"), ("&s.AccessBasedEnumeration }", "&s.Encrypt }"), ("&s.X }", "&s.AccessBasedEnumeration }")]),
 ("another flag set", H, F, LOAD, [("&s.ContinuouslyAvailable }", "&s.Hidden }")]),
 ("false read as true", H, F, LOAD, [("*field(&smb) = on\n", "*field(&smb) = on || true\n")]),
 ("the shares in another order", H, F, LOAD, [("names[i], flags[name] = name, smb", "names[len(list)-1-i], flags[name] = name, smb")]),
 ("a flag dfsctl doesn't have", H, F, "TestShareFlagsAreDfsctls$", [('"smb-encrypt": ', '"encrypt-data": ')]),
 ("the shares created without their flags", V, F, LIVE, [(", SMB: s.smbFlags[name]}", "}")]),
 ("the first share's flags on each", V, F, LIVE, [("s.smbFlags[name]", "s.smbFlags[s.shares[0]]")]),
 ("the flags lost by a reset", V, F, LIVE, [('		s.shareIDs[name] = ""\n', '		s.shareIDs[name], s.smbFlags = "", nil\n')]),
 ("everyone granted without NFS", V, F, LIVE, [('	if f.Shares == "" || f.NFS.Serves() {\n', '	if f.Shares == "" || f.NFS.Serves() || f.SMB.Enabled {\n')]),
 ("everyone granted, by the table", V, F, "TestGrants$", [('	if f.Shares == "" || f.NFS.Serves() {\n', '	if f.Shares == "" || f.NFS.Serves() || f.SMB.Enabled {\n')]),
 ("NFS's callers not admitted", V, F, "TestGrants$", [('	if f.Shares == "" || f.NFS.Serves() {\n', '	if f.Shares == "" {\n')]),
 ("{user} only writes", V, F, LIVE, [('		g[User] = "admin"\n', '		g[User] = "read-write"\n')]),
 ("{user} doesn't own the root", V, F, LIVE, [("		root.Owner = user\n", '		root.Owner = ""\n')]),
 ("{user} owns the default share's root", V, F, "TestShareRoot$", [('	if f.Shares != "" {\n		root.Owner', '	if user != "" {\n		root.Owner')]),
 ("a world-writable root for every shares file", V, F, "TestShareRoot$", [("		root.Owner = user\n", "		root.Owner, root.Mode = user, writableRoot\n")]),
 ("no wait for the old share", V, F, LIVE, [("			_, err = s.client.Shares().Delete(ctx, id, sh.ETag)\n", "			_, err = s.client.Shares().Delete(ctx, id, sh.ETag)\n			return err\n")]),
 ("a share already removing not waited for", V, F, SRV, [('		if err == nil && sh.Status.State != "removing" {\n', '		if err == nil && sh.Status.State == "removing" {\n			return nil\n		}\n		if err == nil {\n')]),
 ("a share deleted twice", V, F, LIVE, [('		if err == nil && sh.Status.State != "removing" {\n', '		if err == nil {\n')]),
 ("a share already gone refused", V, F, LIVE, [("p.Status == http.StatusNotFound {\n			return nil", "p.Status == http.StatusNotFound {\n			return err")]),
 ("a share the file lacks reset", V, F, LIVE, [("	id, ok := s.shareIDs[name]\n	if !ok {\n", "	id, ok := s.shareIDs[name]\n	if !ok && name == \"\" {\n")]),
 ("{share} the last", V, F, LIVE, [('"share": s.shares[0]', '"share": s.shares[len(s.shares)-1]')]),
 ("the default share mounted", N, F, "TestMountShare", [('server+":/"+s.shares[0]', 'server+":"+Share')]),
 ("a shares file refused still", C, F, "TestUnserved$", [('	case f.Client != "" && !f.NFS.Serves():\n', '	case f.Shares != "":\n		return "no"\n	case f.Client != "" && !f.NFS.Serves():\n')]),
]
M = [m for m in M if any(o in m[0] for o in os.environ.get("ONLY", "").split("|"))]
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
for pkg in (F,):
    clean = subprocess.run(["go", "test", "-count=1", "-v", "-timeout=12m", "-vet=off", "-run", "|".join(sorted({m[3] for m in M if m[2] == pkg}) or ["^$"]), pkg], capture_output=True, text=True)
    if clean.returncode or "--- SKIP" in clean.stdout: # a test that fails or skips with nothing planted proves nothing
        print("NOTHING PLANTED, AND RED OR SKIPPED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "SKIP" in l or "_test.go:" in l)); sys.exit(1)
alone = [i for i in range(len(M)) if M[i][3] == R445]
with ThreadPoolExecutor(1) as one, ThreadPoolExecutor(7) as ex:
    a, b = one.map(run, alone), ex.map(run, [i for i in range(len(M)) if i not in alone])
    got = [*a, *b]
for name, r, why in got: print("== %-48s %s  %s" % (name, r, why))
bad = sum(r != "caught" for _, r, _ in got)
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
