"""Brings the Samba servers up once, then plants one bug at a time in the node, the list or the runner. Each has to make its script
fail with a line the unchanged run does not have."""
import json, os, re, shutil, subprocess, sys, tempfile
T, N, L = "test/wire/wire_test.go", "test/wire/node_test.go", "test/wire/testdata/divergences.yaml"
P, O = "internal/adapter/smb/protocol/negotiate.go", "internal/adapter/smb/ops/session_setup.go"
G, X = "internal/adapter/smb/ops/negotiate.go", "internal/adapter/gss/spnego.go"
def entry(script, field):
    es = re.split(r"(?m)^(?=- script: )", open(L).read())
    e = [x for x in es[1:] if x.startswith("- script: %s\n" % script) and 'field: "%s"\n' % field in x]
    assert len(e) == 1, (script, field, len(e)); return e[0]
gone = entry("negotiate", "reply/smb2.nt_status")
extra = '- script: sealed\n  steps: ["the sign-in, second leg"]\n  field: "reply/smb2.nt_status"\n  reference: "x"\n  dittofs: "y"\n  rule: RFC 22 §4.1\n\n'
# name, file, old, new, the scripts to run, a line that must be new
M = [
 ("a capability the node does not say", P, "uint32 = capLeasing | capLargeMTU", "uint32 = capLeasing", "negotiate", r"smb2\.capabilities\.large_mtu: the reference's is True, the other's False"),
 ("an entry taken off the list", L, gone, "", "negotiate", r"two contexts of hashes/reply/smb2\.nt_status: the reference's is STATUS_SUCCESS"),
 ("an entry whose difference is not there", L, gone, gone + extra, "sealed", r"no longer so, though an entry of the list says it: the sign-in, second leg/reply/smb2\.nt_status"),
 ("a null session not said to be one", O, "protocol.SessionNull:  flagIsNull,", "protocol.SessionNull:  0,", "session", r"no longer so, though an entry of the list says it: no name, second leg/reply/smb2\.ses_flags\.null"),
 ("a Samba in place of the node", T, "s.against(t, node, es)", "_ = node; s.against(t, samba(servers.Ref2), es)", "session", r"no longer so, though"),
 ("a node left running", N, "t.Cleanup(func() { h.Stop(t) })", "_ = h.Stop", "sealed", r"(?i)goroutine|leak|not stopped"),
 ("a user with another password", N, 'h.NTLMAccount(t, "alice", servers.Password, 1001)', 'h.NTLMAccount(t, "alice", servers.Password+"x", 1001)', "sealed", r"the sign-in, second leg/reply/smb2\.nt_status: the reference's is STATUS_SUCCESS"),
 ("a node that never names Kerberos", G, "gss.Mechanisms(err == nil && names.Kerberos)", "gss.Mechanisms(err != nil && names.Kerberos)", "negotiate", r"(?i)mechtype|spnego|gss"),
 ("a node that names NTLM first", X, "slices.Concat(krb5LegacyID, krb5OID, ntlmOID)", "slices.Concat(ntlmOID, krb5LegacyID, krb5OID)", "negotiate", r"(?i)mechtype|spnego|gss"),
]
W = os.path.abspath("."); D = tempfile.mkdtemp(); os.chmod(D, 0o755)
def patched(s):
    a = "	defer func() {\n		if err := fixture.Down"; b = "	if servers, err = fixture.UpServers(ctx, c); err != nil {"
    assert s.count(a) == 1 and s.count(b) == 1
    s = s.replace(a, "	defer func() {\n		if os.Getenv(\"ZZ\") != \"down\" {\n			return\n		}\n\n		if err := fixture.Down")
    return s.replace(b, "	if os.Getenv(\"ZZ\") != \"up\" {\n		p := netip.MustParseAddr\n		servers = fixture.Servers{Ref: p(\"10.89.77.11\"), Ref2: p(\"10.89.77.12\"), Host: p(\"10.89.77.1\"), Domain: \"DITTOFS\", Password: \"TestPassword01!\"}\n	} else if servers, err = fixture.UpServers(ctx, c); err != nil {")
def build(i, f=None, old="", new=""):
    r = {}; src = {T: patched(open(T).read())}
    cwd = os.path.join(D, "tree%s" % i, "test", "wire"); shutil.copytree("test/wire/testdata", os.path.join(cwd, "testdata"))
    os.symlink(os.path.join(W, "docs"), os.path.join(D, "tree%s" % i, "docs")); os.symlink(os.path.join(W, "test", "fsfuzz"), os.path.join(D, "tree%s" % i, "test", "fsfuzz"))
    if f:
        s = src.get(f) or open(f).read()
        if s.count(old) != 1: return "NOT APPLIED (%d matches)" % s.count(old)
        if f == L: open(os.path.join(cwd, "testdata", "divergences.yaml"), "w").write(s.replace(old, new))
        else: src[f] = s.replace(old, new)
    for n, (p, s) in enumerate(src.items()):
        g = os.path.join(D, "%s_%d%s" % (i, n, "_test.go" if p.endswith("_test.go") else ".go")); open(g, "w").write(s); r[os.path.abspath(p)] = g
    o = os.path.join(D, "%s.json" % i); json.dump({"Replace": r}, open(o, "w"))
    p = subprocess.run(["go", "test", "-c", "-vet=off", "-tags=wirediff", "-overlay", o, "-o", os.path.join(D, "%s.test" % i), "./test/wire/"], capture_output=True, text=True)
    return "" if p.returncode == 0 else "DOES NOT BUILD\n" + (p.stdout + p.stderr)[:600]
def go(i, zz, *a):
    p = subprocess.run(["sudo", "-n", "env", "ZZ=" + zz, "PATH=" + os.environ["PATH"], os.path.join(D, "%s.test" % i), "-test.timeout=900s", *a], cwd=os.path.join(D, "tree%s" % i, "test", "wire") if zz == "use" else os.path.join(W, "test", "wire"), capture_output=True, text=True)
    return p.returncode, p.stdout + p.stderr
def told(o): return {re.sub(r"^\S+_test\.go:\d+: ", "", l.strip()) for l in o.splitlines() if "level=" not in l}
def run(i, scripts): return go(i, "use", "-test.v", "-test.run=TestWire/^(%s)$/dittofs" % scripts)
why = build("base"); print("base:", why or "built", flush=True)
if why: sys.exit(1)
c, o = go("base", "up", "-test.run=^$"); print("up: exit", c, o[-1500:] if c else "", flush=True)
bad = 1
try:
    if c == 0:
        bad = 0; before = {}
        for s in sorted({m[4] for m in M}):
            c, o = run("base", s); before[s] = told(o)
            print("== unchanged %s: exit %d, %d red steps" % (s, c, len(re.findall(r"(?m)^\s+--- FAIL: TestWire/\w+/dittofs/", o))), flush=True)
        for i, (name, f, old, new, s, line) in enumerate(M):
            if os.environ.get("ONLY", "") not in name: continue
            w = build(str(i), f, old, new)
            if w: print("== %-45s %s" % (name, w), flush=True); bad += 1; continue
            c, o = run(str(i), s); new_ = [l for l in told(o) if l not in before[s] and re.search(line, l)]
            print("== %-45s %s  %d lines, such as %s" % (name, "caught" if c and new_ else "SURVIVED", len(new_), sorted(new_)[:1]), flush=True)
            if not (c and new_): bad += 1; print("     exit", c, "\n     ".join([""] + sorted(told(o) - before[s])[:8])[:1800], flush=True)
        n = int(os.environ.get("TIMES", "5")); rs = []
        for _ in range(n): c, o = run("base", "negotiate|session|sealed"); rs.append((c, len(told(o) - before["negotiate"] - before["session"] - before["sealed"]) , len(re.findall(r"(?m)^\s+--- FAIL: TestWire/\w+/dittofs/", o))))
        print("== the unchanged scripts %d times (exit, lines not seen before, red steps): %s" % (n, rs), flush=True)
finally:
    c, o = go("base", "down", "-test.run=^$"); print("down: exit", c, o[-400:])
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
