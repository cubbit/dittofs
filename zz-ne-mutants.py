"""Plants each bug alone, by go's -overlay, and reports whether a test of gss, identity or the SMB adapter fails; those NODE names are planted again for the node's test."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
SP, NT = "internal/adapter/gss/spnego.go", "internal/adapter/gss/ntlm.go"
KL, SS = "internal/identity/keyless.go", "internal/adapter/smb/ops/session_setup.go"
M = [
 ('a refusal left unrecorded', SP, '\t\ts.record(ctx, err)\n', ''),
 ("SignIn's refusal recorded again", SP, '\tcase s.svc.signIn:\n\t\treturn\n', ''),
 ('a SignIn not noted', SP, '\ta.signIn = true\n', ''),
 ("the server's lack shown as the client's fault", SP, '\t\tk.Outcome = vfs.KeylessUnavailable\n', '\t\t_ = 0\n'),
 ("the client's fault shown as the server's lack", SP, '\tcase errors.Is(err, vfs.ErrUnavailable):\n', '\tdefault:\n'),
 ("an accepted user's refusal unrecorded", SP, '\tcase s.mech != nil && s.mech.Context() != nil:', '\tcase false:'),
 ('Kerberos with no key under no mechanism', SP, '\t\ts.proof = vfs.ProofTicket\n', ''),
 ("Kerberos's refusal under NTLM", SP, 'Kerberos(s.svc, s.step), vfs.ProofTicket', 'Kerberos(s.svc, s.step), vfs.ProofSecret'),
 ("NTLM's refusal under no mechanism", SP, 's.mech, s.proof = NTLM(s.svc, s.step, s.rand), vfs.ProofSecret', 's.mech, s.proof = NTLM(s.svc, s.step, s.rand), vfs.ProofNone'),
 ("bare NTLM's refusal under no mechanism", SP, 'vfs.ProofSecret, true', 'vfs.ProofNone, true'),
 ('a refusal with no client', SP, 'Outcome: vfs.KeylessInvalid, Client: s.step.Client, Proof: s.proof}', 'Outcome: vfs.KeylessInvalid, Proof: s.proof}'),
 ('a response with no user name asked of SignIn', NT, '\tcase a.User == "":\n\t\treturn nil', '\tcase false:\n\t\treturn nil'),
 ("the server's lack recorded as invalid", KL, '\tcase identity.KeylessUnavailable:\n\t\toc = outcomeUnavailable\n', ''),
 ('no mechanism recorded as NTLM', KL, 'Mechanism: "none", Protocol', 'Mechanism: "ntlm", Protocol'),
 ("NTLM's refusal recorded under none", KL, '\tcase k.Proof == identity.ProofSecret, oc == outcomeAnonymous,', '\tcase oc == outcomeAnonymous,'),
 ('a null session under no mechanism', KL, 'identity.ProofSecret, oc == outcomeAnonymous, oc == outcomeGuest:', 'identity.ProofSecret, oc == outcomeGuest:'),
 ('a guest session under no mechanism', KL, 'oc == outcomeAnonymous, oc == outcomeGuest:', 'oc == outcomeAnonymous:'),
 ('two mechanisms folded into one', KL, 'mechanism: ev.Mechanism, ', 'mechanism: "ntlm", '),
 ("a summary under another mechanism", KL, 'Mechanism: k.mechanism, ', 'Mechanism: "ntlm", '),
 ("a session's change of kind under no mechanism", SS, "\t\tk.Proof = vfs.ProofSecret // NTLM's, which alone makes a guest or an anonymous one\n", ''),
]
NODE = {'a refusal left unrecorded', "the server's lack shown as the client's fault", "the server's lack recorded as invalid"}
D = tempfile.mkdtemp()
PK = ["./internal/adapter/gss/", "./internal/identity/", "./internal/adapter/smb/"]
T = [(m, PK) for m in M] + [(m, ["-run=TestANodeWithNoKeyLogsTheKerberosItRefuses", "./internal/node/"]) for m in M if m[0] in NODE]
def run(i):
    (name, f, old, new), what = T[i]
    if what is not PK: name += " (node)"
    s = open(f).read()
    if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s.replace(old, new))
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=300s", "-vet=off", "-overlay", o] + what, capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
bad = 0
with ThreadPoolExecutor(6) as ex:
    for name, r, why in ex.map(run, range(len(T))):
        print("== %-52s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(T), bad)); sys.exit(bad > 0)
