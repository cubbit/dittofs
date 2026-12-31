"""Plants one bug at a time in the fixture that serves SMB; each has to make a test fail, and a skipped test counts as none."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
F, U = "./test/harness/fixture/", "./test/harness/run/"
P, V, C, O, N = "test/harness/fixture/proc.go", "test/harness/fixture/server.go", "test/harness/fixture/spec.go", "test/harness/fixture/ports.go", "test/harness/run/fixture.go"
R445, SMB, CMD = "TestServerServesSMBOn445$", "TestServerServesSMB$", "TestStartCommand$"
M = [
 ("dfs as root on 445", P, F, R445, [('"--reuid=" + strconv.Itoa(os.Getuid())', '"--reuid=0"'), ('"--regid=" + strconv.Itoa(os.Getgid())', '"--regid=0"')]),
 ("no capability on 445", P, F, R445, [('"--inh-caps=+net_bind_service", "--ambient-caps=+net_bind_service"', '"--inh-caps=-all"')]),
 ("a second capability on 445", P, F, R445, [('"--inh-caps=+net_bind_service", "--ambient-caps=+net_bind_service"', '"--inh-caps=+net_bind_service,+net_raw", "--ambient-caps=+net_bind_service,+net_raw"')]),
 ("the fixture's variables dropped", P, F, R445, [('		keep = append(keep, name)\n', '		if name != "HOME" {\n			keep = append(keep, name)\n		}\n')]),
 ("the passphrase dropped", P, F, R445, [('		keep = append(keep, name)\n', '		if name != "DITTOFS_ENCRYPTION_PASSPHRASE" {\n			keep = append(keep, name)\n		}\n')]),
 ("sudo's pid taken for dfs's", P, F, R445, [('s.cmd.Args[0] != "sudo"', 's.cmd.Args[0] != ""')]),
 ("the named port passed over", V, F, R445, [('s.enable(ctx, "smb", s.f.SMB.Port)', 's.enable(ctx, "smb", 0)')]),
 ("the passphrase on the command line", P, F, CMD, [('		name, _, _ := strings.Cut(kv, "=")\n		keep = append(keep, name)\n', '		keep = append(keep, kv)\n')]),
 ("sudo for 1024", P, F, CMD, [("port < 1024", "port <= 1024")]),
 ("no sudo for 1023", P, F, CMD, [("port < 1024", "port < 1023")]),
 ("sudo for a free port", P, F, CMD, [("port > 0 && ", "")]),
 ("sudo as root", P, F, CMD, [(" || geteuid() == 0", "")]),
 ("a signal to sudo's group", P, F, "TestEndSignalsTheDfsUnderSudo$", [("	if s.pid == s.cmd.Process.Pid {\n", "	if s.pid != 0 {\n")]),
 ("SIGTERM for a kill", P, F, "TestEndSignalsTheDfsUnderSudo$", [("		sig = os.Kill\n", "		sig = syscall.SIGTERM\n")]),
 ("a kill for SIGTERM", P, F, "TestEndSignalsTheDfsUnderSudo$", [("var sig os.Signal = syscall.SIGTERM", "var sig os.Signal = os.Kill")]),
 ("SMB's port not read after a restart", V, F, SMB, [('	if s.smbPort, err = s.boundPort(ctx, "smb"); err != nil {\n		return err\n	}\n', '')]),
 ("NFS's port not read after a restart", V, F, SMB, [('	s.nfsPort, err = s.boundPort(ctx, "nfs")\n	return err\n', '	return err\n')]),
 ("SMB not enabled", V, F, SMB, [("	if s.f.SMB.Enabled {\n", "	if s.f.SMB.Mount {\n")]),
 ("NFS enabled for SMB alone", V, F, SMB, [("	if s.f.NFS.Serves() {\n", "	if s.f.NFS.Serves() || s.f.SMB.Enabled {\n")]),
 ("NFS's port given for SMB's", V, F, SMB, [('s.boundPort(ctx, "smb")', 's.boundPort(ctx, "nfs")')]),
 ("a port the system picks at each start", V, F, SMB, [("		if port, err = freePort(); err != nil {\n			return 0, err\n		}\n", "")]),
 ("the last status left out", V, F, "TestEnableReportsAnAdapterThatNeverServes$", [('(last status %+v, last read %v): %w", name, last, err', '(last read %v): %w", name, err')]),
 ("an adapter taken as serving before it does", V, F, "TestEnableReportsAnAdapterThatNeverServes$", [("n.State == apiv1.AdapterServing && n.Port > 0", "n.State != apiv1.AdapterStopped")]),
 ("SMB's default port drawn", O, F, "TestFreePortInSkips", [("int(settings.DefaultNFS().Port), int(settings.DefaultSMB().Port)", "int(settings.DefaultNFS().Port)")]),
 ("NFS's default port drawn", O, F, "TestFreePortInSkips", [("int(settings.DefaultNFS().Port), int(settings.DefaultSMB().Port)", "int(settings.DefaultSMB().Port)")]),
 ("an SMB mount started", C, F, "TestUnserved$", [("	case f.SMB.Mount:\n		return \"dt mounts no share over SMB yet\"\n", "")]),
 ("SMB without a mount refused", C, F, "TestUnserved$", [("	case f.SMB.Mount:\n		return \"dt mounts", "	case f.SMB.Enabled:\n		return \"dt mounts")]),
 ("445 started where no setpriv is", C, F, "TestUnsupported$", [('	case lowPort(f.SMB.Port) && goos != "linux":\n		return "dt serves SMB on a port below 1024 only on Linux yet"\n', '')]),
 ("an SMB mount's cell run", C, U, "TestUnservedFixtureNotRun$", [("	case f.SMB.Mount:\n		return \"dt mounts no share over SMB yet\"\n", "")]),
 ("an earlier start's pid read", V, F, R445, [('	_ = os.Remove(s.pidFile()) // an earlier start\'s\n', '')]),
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
for pkg in (F, U):
    clean = subprocess.run(["go", "test", "-count=1", "-v", "-timeout=12m", "-vet=off", "-run", "|".join(sorted({m[3] for m in M if m[2] == pkg}) or ["^$"]), pkg], capture_output=True, text=True)
    if clean.returncode or "--- SKIP" in clean.stdout: # a test that fails or skips with nothing planted proves nothing
        print("NOTHING PLANTED, AND RED OR SKIPPED:\n" + "\n".join(l for l in clean.stdout.splitlines() if "FAIL" in l or "SKIP" in l or "_test.go:" in l)); sys.exit(1)
alone = [i for i in range(len(M)) if M[i][3] == R445] # they bind the one port 445, so one after another; the last leaves a dfs on it
with ThreadPoolExecutor(1) as one, ThreadPoolExecutor(7) as ex:
    a, b = one.map(run, alone), ex.map(run, [i for i in range(len(M)) if i not in alone])
    got = [*a, *b]
for name, r, why in got: print("== %-48s %s  %s" % (name, r, why))
bad = sum(r != "caught" for _, r, _ in got)
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
