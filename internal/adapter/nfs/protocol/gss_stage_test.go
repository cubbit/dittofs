package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// gssPair is an acceptor's context in tbl and its initiator's twin under the
// same context key, so a test signs a call as a client does.
func gssPair(t *testing.T, tbl *gssTable) (handle [gssHandleLen]byte, client *gss.Context) {
	t.Helper()
	keys := vfs.Keys{Session: bytes.Repeat([]byte{7}, 32), APRep: make([]byte, 120)}
	acc, err := gss.KerberosContext(vfs.Evidence{Principal: principal(1), Name: "user1@TEST.REALM"}, keys, false)
	if err != nil {
		t.Fatal(err)
	}
	client, err = gss.KerberosContext(vfs.Evidence{}, keys, true)
	if err != nil {
		t.Fatal(err)
	}
	return add(t, tbl, acc), client
}

// gssCall is a NULL call to NFSv3 under an RPCSEC_GSS credential of proc,
// seq and svc naming handle, its verifier client's MIC of the header, or an
// empty AUTH_NONE one where client is nil.
func gssCall(t *testing.T, proc, seq, svc uint32, handle []byte, client *gss.Context) []byte {
	t.Helper()
	return gssCallOn(t, 0, proc, seq, svc, handle, client)
}

// gssCallOn is gssCall to NFSv3's procedure nfsProc.
func gssCallOn(t *testing.T, nfsProc, proc, seq, svc uint32, handle []byte, client *gss.Context) []byte {
	t.Helper()
	cred := wire.AppendGSSCred(nil, wire.GSSCred{Proc: proc, Seq: seq, Service: svc, Handle: handle})
	b := nullCall(wire.ProgNFS, wire.VersNFS3, nfsProc, wire.AuthGSS, cred, wire.AuthNone, nil, nil)
	if client == nil {
		return b
	}
	head := b[:len(b)-8] // up to the empty verifier
	mic, err := client.MIC(head)
	if err != nil {
		t.Fatal(err)
	}
	b = binary.BigEndian.AppendUint32(append([]byte{}, head...), wire.AuthGSS)
	return opaque(b, mic)
}

// Each refusal at unwrap, with the error the stages' table answers and no
// context on the header, so its reply goes out unsigned: a credential that
// does not decode and a control procedure on a procedure other than NULL
// AUTH_BADCRED (RFC 21 section 11.1, RFC 2203 section 5.2), an INIT under a
// verifier other than an empty AUTH_NONE AUTH_BADVERF, an unknown handle and
// a checksum that fails CREDPROBLEM, a protected body AUTH_BADCRED, and a
// call of another flavour passed unchanged. Catches the scaffold's refusal of
// every RPCSEC_GSS credential kept, a control procedure served on any
// procedure, and a refusal signed.
func TestTheGSSStageRefusesAtUnwrap(t *testing.T) {
	tbl, _, _ := newTable(1<<20, gssMaxContexts)
	st := &gssStage{table: tbl}
	s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
	handle, client := gssPair(t, tbl)
	other := handle
	other[0] ^= 1

	onProc := func(b []byte, proc uint32) []byte {
		b = append([]byte{}, b...)
		binary.BigEndian.PutUint32(b[20:], proc)
		return b
	}
	init := gssCall(t, wire.GSSProcInit, 0, wire.GSSSvcNone, nil, nil)
	for _, tc := range []struct {
		name string
		call []byte
		want error
	}{
		{"a credential that does not decode", nullCall(wire.ProgNFS, 3, 0, wire.AuthGSS, []byte{0, 0, 0, 0}, wire.AuthNone, nil, nil), errAuthCred},
		{"an INIT on procedure 1", onProc(init, 1), errAuthCred},
		{"an INIT under an AUTH_SYS verifier", nullCall(wire.ProgNFS, 3, 0, wire.AuthGSS, wire.AppendGSSCred(nil, wire.GSSCred{Proc: wire.GSSProcInit, Service: wire.GSSSvcNone}), wire.AuthSys, nil, nil), errAuthVerf},
		{"a DESTROY signed on procedure 1", gssCallOn(t, 1, wire.GSSProcDestroy, 1, wire.GSSSvcNone, handle[:], client), errAuthCred},
		{"a DESTROY moved to procedure 1 under its checksum", onProc(gssCall(t, wire.GSSProcDestroy, 2, wire.GSSSvcNone, handle[:], client), 1), errGSSCredProblem},
		{"an unknown handle", gssCall(t, wire.GSSProcData, 1, wire.GSSSvcNone, other[:], client), errGSSCredProblem},
		{"a data call under an AUTH_NONE verifier", gssCall(t, wire.GSSProcData, 1, wire.GSSSvcNone, handle[:], nil), errGSSCredProblem},
		{"a data call at integrity", gssCall(t, wire.GSSProcData, 1, wire.GSSSvcIntegrity, handle[:], client), errAuthCred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := decode(t, s, tc.call)
			if err != nil {
				t.Fatal(err)
			}
			u, err := st.Unwrap(h, nil, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Unwrap = %v, want %v", err, tc.want)
			}
			if gh, ok := u.(*gssHeader); ok && (gh.g != nil || gh.ctx != nil) {
				t.Errorf("a refused call's header holds context %p, want none, so its reply is not signed", gh.g)
			}
			out := &resources.Buf{}
			if err := s.Encode(u, status(s, err), out); err != nil {
				t.Fatal(err)
			}
			before := append([]byte{}, out.B...)
			if err := st.Wrap(u, out); err != nil || !bytes.Equal(out.B, before) {
				t.Errorf("Wrap of the refusal = %v, %x; want it sent as encoded, %x", err, out.B, before)
			}
		})
	}
	if !has(tbl, handle) {
		t.Error("a refused DESTROY deleted its context")
	}

	sys := nullCall(wire.ProgNFS, 3, 0, wire.AuthSys, authSys("h", 1, 1), wire.AuthNone, nil, nil)
	h, _ := decode(t, s, sys)
	if u, err := st.Unwrap(h, nil, nil); err != nil || u != h {
		t.Errorf("an AUTH_SYS call's Unwrap = %v, %v; want it passed unchanged", u, err)
	}
	if _, _, err := s.Route(h, nil); err != nil {
		t.Errorf("an AUTH_SYS call's Route = %v, want it routed", err)
	}
	// A GSS header Route meets unverified, which Unwrap never hands it, is
	// refused rather than routed under no context.
	h, _ = decode(t, s, gssCall(t, wire.GSSProcData, 1, wire.GSSSvcNone, handle[:], client))
	if _, _, err := s.Route(h, nil); !errors.Is(err, errAuthCred) {
		t.Errorf("an RPCSEC_GSS call no stage verified routes with %v, want AUTH_BADCRED", err)
	}
}

// A data call whose header checksum verifies passes with its context, and its
// reply is signed: the verifier is RPCSEC_GSS's, the MIC of the call's
// sequence number that the client's context verifies, and the rest of the
// reply follows it unchanged. Catches a reply sent under AUTH_NONE, a MIC
// over another value, and a reply cut or shifted by the verifier.
func TestTheGSSStageSignsAVerifiedCallsReply(t *testing.T) {
	tbl, _, _ := newTable(1<<20, gssMaxContexts)
	st := &gssStage{table: tbl}
	s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
	handle, client := gssPair(t, tbl)
	h, _ := decode(t, s, gssCall(t, wire.GSSProcData, 42, wire.GSSSvcNone, handle[:], client))
	u, err := st.Unwrap(h, nil, nil)
	if err != nil {
		t.Fatalf("Unwrap = %v, want the call verified", err)
	}
	if _, r, err := s.Route(u, nil); err != nil || r.Call.Identity.Proof != vfs.ProofTicket || r.Call.Identity.Evidence.Principal != principal(1) {
		t.Fatalf("Route = %v, %+v; want the context's Identity", err, r)
	}
	out := &resources.Buf{B: make([]byte, 0, 256)}
	if err := s.Encode(u, 0, out); err != nil {
		t.Fatal(err)
	}
	out.B = append(out.B, "body"...)
	if err := st.Wrap(u, out); err != nil {
		t.Fatalf("Wrap = %v", err)
	}
	b := out.B
	if f := binary.BigEndian.Uint32(b[12:]); f != wire.AuthGSS {
		t.Fatalf("the reply's verifier flavour = %d, want RPCSEC_GSS", f)
	}
	n := binary.BigEndian.Uint32(b[16:])
	var seq [4]byte
	binary.BigEndian.PutUint32(seq[:], 42)
	if err := client.VerifyMIC(seq[:], b[20:20+n]); err != nil {
		t.Errorf("the client's check of the reply verifier: %v", err)
	}
	if rest := b[20+n+(4-n%4)%4:]; !bytes.Equal(rest, append([]byte{0, 0, 0, 0}, "body"...)) {
		t.Errorf("past the verifier the reply holds %x, want SUCCESS and its body", rest)
	}
	if room := s.ReplyLen(u) - s.ReplyLen(h); room != gssVerfRoom {
		t.Errorf("ReplyLen grows by %d for an RPCSEC_GSS call, want the verifier's %d", room, gssVerfRoom)
	}
}

// The tag and minor version of a COMPOUND under RPCSEC_GSS are read from the
// arguments Unwrap leaves, and Route and ReplyLen read them from the header,
// not from the record, whose arguments may be protected.
func TestAGSSCompoundRoutesByItsArgumentsPrefix(t *testing.T) {
	tbl, _, _ := newTable(1<<20, gssMaxContexts)
	st := &gssStage{table: tbl}
	s := stageOf(settings.VersionRange{Min: "4.0", Max: "4.1"})
	handle, client := gssPair(t, tbl)
	b := gssCall(t, wire.GSSProcData, 1, wire.GSSSvcNone, handle[:], nil)
	binary.BigEndian.PutUint32(b[16:], wire.VersNFS4)
	binary.BigEndian.PutUint32(b[20:], wire.ProcCompound)
	head := b[:len(b)-8]
	mic, _ := client.MIC(head)
	b = opaque(binary.BigEndian.AppendUint32(append([]byte{}, head...), wire.AuthGSS), mic)
	b = append(opaque(b, []byte("tag")), 0, 0, 0, 1, 0, 0, 0, 0) // minor 1, no operations
	h, _ := decode(t, s, b)
	u, err := st.Unwrap(h, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gh := u.(*gssHeader)
	if u.Version() != 1 || string(gh.tag) != "tag" {
		t.Errorf("the header reads minor %d and tag %q, want 1 and %q", u.Version(), gh.tag, "tag")
	}
	if tab, r, err := s.Route(u, nil); err != nil || r.Version != 1 || tab != s.served.table(wire.ProgNFS, wire.VersNFS4) {
		t.Errorf("Route = %p, %+v, %v; want NFSv4's table at minor 1", tab, r, err)
	}
	if want := gssVerfRoom + wire.AcceptedLen + wire.CompoundStatusLen(3) + wire.ResultHeadLen; s.ReplyLen(u) != want {
		t.Errorf("ReplyLen = %d, want %d", s.ReplyLen(u), want)
	}
}

// The duplicate-request cache keys a verified RPCSEC_GSS call by its context
// and service beside its xid and arguments, never by its sequence number: one
// context's retransmission under a new sequence number hits, and another
// context's call with the same xid and arguments misses. Catches a key
// without the context, which answers one principal another's reply, and a
// key holding the sequence number, which misses every retransmission.
func TestTheReplayKeyOfAGSSCall(t *testing.T) {
	tbl, _, _ := newTable(1<<20, gssMaxContexts)
	st := &gssStage{table: tbl}
	w, _ := replayed(1 << 20)
	h1, c1 := gssPair(t, tbl)
	h2, c2 := gssPair(t, tbl)
	unwrap := func(handle [gssHandleLen]byte, client *gss.Context, seq uint32) *gssHeader {
		t.Helper()
		u, err := st.Unwrap(headOf(gssCall(t, wire.GSSProcData, seq, wire.GSSSvcNone, handle[:], client)), nil, nil)
		if err != nil {
			t.Fatalf("Unwrap(seq %d) = %v", seq, err)
		}
		return u.(*gssHeader)
	}
	first := unwrap(h1, c1, 1)
	if buf, err := w.Lookup(t.Context(), first); buf != nil || err != nil {
		t.Fatalf("the first call's lookup = %v, %v; want a miss", buf, err)
	}
	w.Store(first, &resources.Buf{B: []byte("first reply")})

	buf, err := w.Lookup(t.Context(), unwrap(h1, c1, 2))
	if err != nil || buf == nil || string(buf.B) != "first reply" {
		t.Errorf("the retransmission under sequence number 2 = %v, %v; want the first reply", buf, err)
	}
	if buf != nil {
		if cap(buf.B)-len(buf.B) < gssVerfRoom {
			t.Errorf("the copy has room for %d bytes, want the verifier's %d", cap(buf.B)-len(buf.B), gssVerfRoom)
		}
		buf.Release()
	}
	other := unwrap(h2, c2, 1)
	if buf, err := w.Lookup(t.Context(), other); buf != nil || err != nil {
		t.Errorf("another context's call of the same xid and arguments = %q, %v; want a miss", buf.B, err)
	}
	w.Drop(other)
}
