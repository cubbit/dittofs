"""Plants each bug alone, by go's -overlay, and reports whether a test of the SMB packages fails."""
import json, os, re, subprocess, sys, tempfile
from concurrent.futures import ThreadPoolExecutor
A = "internal/adapter/"
ME, CL, SE = A+"adaptertest/smbclient/message.go", A+"adaptertest/smbclient/client.go", A+"adaptertest/smbclient/session.go"
SG, EN, SS = A+"smb/protocol/signing.go", A+"smb/protocol/encryption.go", A+"smb/ops/session_setup.go"
M = [
 ('a tree in the async form', ME, '\t\t\tbinary.LittleEndian.PutUint64(h[offAsync:], r.Async)\n\t\t} else {\n', '\t\t\tbinary.LittleEndian.PutUint64(h[offAsync:], r.Async)\n\t\t}\n\t\t{\n'),
 ('no async form', ME, '\t\tif r.Flags&wire.FlagAsyncCommand != 0 {\n\t\t\tbinary', '\t\tif false {\n\t\t\tbinary'),
 ("a charge in the credits' place", ME, 'PutUint16(h[offCharge:], r.Charge)', 'PutUint16(h[offCharge:], r.Credits)'),
 ('a chain with no padding', ME, 'make([]byte, -len(msg)&(chainAlign-1))...)\n\t\t\tbinary', 'make([]byte, 0)...)\n\t\t\tbinary'),
 ('a chain that names no next', ME, "\t\t\tbinary.LittleEndian.PutUint32(msg[at+offNext:], uint32(len(msg)-at)) //nolint:gosec // a test's message\n", ''),
 ('a next inside the header', ME, 'next < headerLen || next%', 'next%'),
 ('a next off its alignment', ME, 'next%chainAlign != 0 || ', ''),
 ('a next past the record', ME, ' || next > len(rec) {', ' || next > len(rec)+8 {'),
 ("another protocol's message", ME, ' || string(rec[:len(protocolID)]) != protocolID {', ' {'),
 ("a message with its neighbour's bytes", ME, 'raw = rec[:next:next]', 'raw = rec'),
 ('an AsyncId read as a tree', ME, '\t\tif m.Flags&wire.FlagAsyncCommand != 0 {\n\t\t\tm.Async', '\t\tif false {\n\t\t\tm.Async'),
 ('no signing context', ME, '\tif len(o.Signing) > 0 {\n', '\tif false {\n'),
 ('contexts with no 3.1.1', ME, '\tif !on311 {\n', '\tif false {\n'),
 ('no encryption context', ME, '\tif len(o.Ciphers) > 0 {\n', '\tif false {\n'),
 ('a client that is told no signing algorithm', ME, "\t\t\tsigning = append(signing, protocol.SigningAlg(first)) //nolint:gosec // one the server took of the client's\n", ''),
 ('a client that is told no cipher', ME, "\t\t\tciphers = append(ciphers, protocol.Cipher(first)) //nolint:gosec // one the server took of the client's\n", ''),
 ('a client that forgets what it asked before 3.1.1', ME, 'return protocol.NewNegotiated(dialect, client, nil, nil), nil', 'return protocol.NewNegotiated(dialect, protocol.Client{}, nil, nil), nil'),
 ("a hash without the NEGOTIATE's reply", CL, '.Add(msg).Add(ms[0].Raw)', '.Add(msg)'),
 ('a NEGOTIATE that spends no message ID', CL, '\tif c.NextID++; ms', '\tif ms'),
 ('a record cut short read as the end', CL, 'len(rec), noEOF(err))', 'len(rec), err)'),
 ('a read that outlives its context', CL, '_ = c.conn.SetReadDeadline(time.Unix(1, 0))', '_ = time.Unix(1, 0)'),
 ('a read that hides why it ended', CL, '\t\t\terr = ctx.Err()\n', '\t\t\t_ = 0\n'),
 ("another transport's record", CL, '\tif h[0] != 0 {\n', '\tif h[0] == 1 {\n'),
 ('an encrypted message told as a plain one', CL, '\t\tms[i].Sealed = true\n', '\t\t_ = i\n'),
 ('a chain signed as one message', SE, '\t\tn := first(msg)\n\t\tby.Sign', '\t\tn := len(msg)\n\t\tby.Sign'),
 ('what follows the last leg sent unsigned', SE, 'if n := first(msg); !s.setUp && done', 'if n := first(msg); false && done'),
 ("what follows the last leg signed without the leg's hash", SE, 's.preauth.Add(msg[:n])).Client()', 's.preauth).Client()'),
 ('a hash without a leg', SE, '\t\ts.preauth = s.preauth.Add(msg[:first(msg)])\n', ''),
 ('a sign-in anew hashed', SE, '\tif !s.setUp { // a session', '\tif s.n != nil { // a session'),
 ("a hash without a leg's reply", SE, '\t\t\ts.preauth = s.preauth.Add(m.Raw)\n', '\t\t\t_ = m\n'),
 ('a hash with what follows a leg', SE, 's.preauth.Add(msg[:first(msg)])', 's.preauth.Add(msg)'),
 ("a success's last token unread", SE, '\tif !done {\n\t\tif _, done, err = init.Step(ctx, tok); err != nil || !done {', '\tif !done {\n\t\tif false {'),
 ('a guest given keys', SE, '\tif !s.setUp && s.Flags == 0 {\n', '\tif !s.setUp {\n'),
 ('keys made anew', SE, '\tif !s.setUp && s.Flags == 0 {\n', '\tif s.Flags == 0 {\n'),
 ('a session that forgets its flags', SE, '\ts.Flags = binary.LittleEndian.Uint16(m.Body[setUpFlags:])\n', ''),
 ("a finished sign-in's token kept", SE, '\ts.Token = nil\n', ''),
 ('no previous session', SE, '\tbinary.LittleEndian.PutUint64(b[setupPrevious:], s.Previous)\n', ''),
 ('an unsigned message taken for a signed one', SE, 's.Signer != nil && m.Flags&wire.FlagSigned != 0 && s.Signer.Check(m.Raw)', 'true'),
 ('a client that signs as the server', SE, 'key.Signer(s.n, s.preauth).Client()', 'key.Signer(s.n, s.preauth)'),
 ('a client that encrypts as the server', SE, 's.Sealer = sealer.Client()', 's.Sealer = sealer'),
 ('an interim reply taken for the last', SE, '\t\tif ms[0].Status != wire.StatusPending {\n\t\t\treturn ms[0], nil\n\t\t}\n', '\t\treturn ms[0], nil\n'),
 ("another request's reply taken", SE, 'len(ms) != 1 || ms[0].ID != r.ID {', 'len(ms) != 1 {'),
 ('a client that checks its own signature', SG, 'own: s.peer, peer: s.own}', 'own: s.peer, peer: s.peer}'),
 ('a server that signs as the client', SG, 'own: senderServer, peer: senderClient}', 'own: senderClient, peer: senderClient}'),
 ('a client that decrypts with its own key', EN, 'return sealing(s.peer, s.own) }', 'return sealing(s.peer, s.peer) }'),
 ('a chain that runs past a refused route', A+"core/pipeline.go", 'failed := s != 0 && !notFailure && (tr.r == nil || op != nil && op.FailsRelated)', 'failed := s != 0 && !notFailure && op != nil && op.FailsRelated'),
 ('a chain that runs past every refused route of a tree', A+"smb/protocol/stages.go", 'if s.Tree.Encrypt && !v.sealed && v.needsTree() {', 'if false {'),
 ('a guest that ends no deadline', SS, '\tr.Conn.Established()\n', '\tif s.Kind == protocol.SessionAuthenticated {\n\t\tr.Conn.Established()\n\t}\n'),
]
M = [m for m in M if os.environ.get("ONLY", "") in m[0]]
D = tempfile.mkdtemp()
PK = ["./internal/adapter/smb/", "./internal/adapter/smb/ops/", "./internal/adapter/smb/protocol/", "./internal/adapter/adaptertest/smbclient/"]
def run(i):
    name, f, old, new = M[i]
    s = open(f).read()
    if s.count(old) != 1: return name, "NOT APPLIED (%d matches)" % s.count(old), ""
    g = os.path.join(D, "%d.go" % i); open(g, "w").write(s.replace(old, new))
    o = os.path.join(D, "%d.json" % i); json.dump({"Replace": {os.path.abspath(f): g}}, open(o, "w"))
    p = subprocess.run(["go", "test", "-count=1", "-timeout=150s", "-vet=off", "-overlay", o] + PK, capture_output=True, text=True)
    t = p.stdout + p.stderr
    if p.returncode == 0: return name, "SURVIVED", ""
    if "build failed" in t: return name, "DOES NOT BUILD", "\n".join(t.splitlines()[:6])
    return name, "caught", (re.findall(r"--- FAIL: \S+", t) or re.findall(r"panic: .*", t) or ["?"])[0]
bad = 0
with ThreadPoolExecutor(8) as ex:
    for name, r, why in ex.map(run, range(len(M))):
        print("== %-45s %s  %s" % (name, r, why)); bad += r != "caught"
print("== %d planted, %d not caught" % (len(M), bad)); sys.exit(bad > 0)
