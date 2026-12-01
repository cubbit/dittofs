package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// gssServices are RPCSEC_GSS's three services, by the name of the Kerberos
// level each is.
var gssServices = []struct {
	name string
	svc  uint32
	prot vfs.Protection
}{
	{"krb5", wire.GSSSvcNone, vfs.ProtectionNone},
	{"krb5i", wire.GSSSvcIntegrity, vfs.ProtectionIntegrity},
	{"krb5p", wire.GSSSvcPrivacy, vfs.ProtectionPrivacy},
}

// gssCallArgs is a DATA call to prog, vers and proc under an RPCSEC_GSS
// credential of seq and svc naming handle, its verifier client's MIC of the
// header, and body after it as it is: a protected body the test built.
func gssCallArgs(t *testing.T, prog, vers, proc, seq, svc uint32, handle []byte, client *gss.Context, body []byte) []byte {
	t.Helper()
	cred := wire.AppendGSSCred(nil, wire.GSSCred{Proc: wire.GSSProcData, Seq: seq, Service: svc, Handle: handle})
	b := nullCall(prog, vers, proc, wire.AuthGSS, cred, wire.AuthNone, nil, nil)
	head := b[:len(b)-8] // up to the empty verifier
	mic, err := client.MIC(head)
	if err != nil {
		t.Fatal(err)
	}
	b = opaque(binary.BigEndian.AppendUint32(append([]byte{}, head...), wire.AuthGSS), mic)
	return append(b, body...)
}

// wrapReply encodes u's reply of status st, the results after it, in a
// buffer of exactly the room the pipeline reserves, ReplyLen(u) and the
// results, wraps it, and answers the clear reply before Wrap and the reply
// the client decodes.
func wrapReply(t *testing.T, s *stage, st *gssStage, u core.Header, status core.Status, results []byte) (clear []byte, rep nfsclient.Reply) {
	t.Helper()
	out := &resources.Buf{B: make([]byte, 0, s.ReplyLen(u)+len(results))}
	if err := s.Encode(u, status, out); err != nil {
		t.Fatal(err)
	}
	out.B = append(out.B, results...)
	clear = append([]byte{}, out.B...)
	if err := st.Wrap(u, out); err != nil {
		t.Fatalf("Wrap in the room ReplyLen reserved = %v", err)
	}
	rep, err := nfsclient.Decode(out.B)
	if err != nil {
		t.Fatalf("the client's decode of the wrapped reply: %v", err)
	}
	return clear, rep
}

// Every message kind goes through each service and back: a call the client
// protects unwraps to the arguments it protected, reaches Route with the
// service's protection, and the reply, encoded in the room ReplyLen
// reserved and wrapped, opens at the client to the results it carried. The
// kinds are an NFSv3 call, MOUNT's MNT, an NLM call whose status echoes the
// cookie from its unwrapped arguments, and NFSv4.0 and NFSv4.1 COMPOUNDs
// refused with a status alone, whose tag is read from their unwrapped
// arguments, the NFSv4.1 one's SEQUENCE among them. Catches a transform
// missing for one kind or service, a reply's reservation short of its
// wrapped size, and a head read from the record's protected bytes.
func TestEachMessageKindThroughEachService(t *testing.T) {
	const delay = 10008 // NFS4ERR_DELAY, a COMPOUND refused with its status alone
	session := bytes.Repeat([]byte{0x5e}, 16)
	seq41 := binary.BigEndian.AppendUint32(nil, wire.OpSequence)
	seq41 = append(seq41, session...)
	seq41 = append(seq41, 0, 0, 0, 9, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 1) // seqid 9, slot 2, highest 3, cachethis
	kinds := []struct {
		name             string
		prog, vers, proc uint32
		args             []byte
		status           core.Status
		results          []byte
		want             []byte // the reply's body past its accept state
	}{
		{"an NFSv3 GETATTR", wire.ProgNFS, wire.VersNFS3, 1, opaque(nil, []byte("fh-1")), 0,
			[]byte("attributes"), append([]byte{0, 0, 0, 0}, "attributes"...)},
		{"MOUNT's MNT", wire.ProgMount, wire.VersMount3, 1, opaque(nil, []byte("/export")), 0,
			[]byte("fhandle3"), append([]byte{0, 0, 0, 0}, "fhandle3"...)},
		{"an NLM TEST", wire.ProgNLM, wire.VersNLM4, 1, append(opaque(nil, []byte("ck")), 0, 0, 0, 0), 0,
			nil, append(opaque(nil, []byte("ck")), 0, 0, 0, 0)},
		{"an NFSv4.0 COMPOUND", wire.ProgNFS, wire.VersNFS4, wire.ProcCompound,
			append(opaque(nil, []byte("tag40")), 0, 0, 0, 0, 0, 0, 0, 0), delay,
			nil, append(append(binary.BigEndian.AppendUint32(nil, delay), opaque(nil, []byte("tag40"))...), 0, 0, 0, 0)},
		{"an NFSv4.1 COMPOUND", wire.ProgNFS, wire.VersNFS4, wire.ProcCompound,
			append(append(opaque(nil, []byte("tag41")), 0, 0, 0, 1, 0, 0, 0, 1), seq41...), delay,
			nil, append(append(binary.BigEndian.AppendUint32(nil, delay), opaque(nil, []byte("tag41"))...), 0, 0, 0, 0)},
	}
	for _, sv := range gssServices {
		for _, k := range kinds {
			t.Run(sv.name+"/"+k.name, func(t *testing.T) {
				tbl, _, _ := newTable(1<<20, gssMaxContexts)
				st := &gssStage{table: tbl}
				s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
				handle, client := gssPair(t, tbl)
				g := &nfsclient.GSS{Handle: handle[:], Context: client}
				const seq = 7
				xid := uint32(0x51)
				h, err := decode(t, s, g.Encode(nfsclient.Call{XID: &xid, Prog: k.prog, Vers: k.vers, Proc: k.proc, Args: k.args}, nfsclient.GSSData, sv.svc, seq))
				if err != nil {
					t.Fatal(err)
				}
				u, err := st.Unwrap(h, nil, nil)
				if err != nil {
					t.Fatalf("Unwrap = %v, want the call verified", err)
				}
				if got := s.Args(nil, u); !bytes.Equal(got, k.args) {
					t.Fatalf("the arguments Unwrap left = %x, want the client's %x", got, k.args)
				}
				_, r, err := s.Route(u, nil)
				if err != nil || r == nil {
					t.Fatalf("Route = %v, want it routed", err)
				}
				if r.Call.Identity.Proof != vfs.ProofTicket || r.Call.Identity.Protection != sv.prot {
					t.Errorf("the routed Identity is proof %v at protection %v, want a ticket at %v", r.Call.Identity.Proof, r.Call.Identity.Protection, sv.prot)
				}
				if k.vers == wire.VersNFS4 && k.args[11] == 1 { // minor 1, past the tag's 8 bytes
					if q, ok := u.(*gssHeader).sequence(); !ok || !bytes.Equal(q.Session[:], session) || q.SeqID != 9 || q.Slot != 2 {
						t.Errorf("the header's SEQUENCE = %+v, %v; want the unwrapped arguments' session %x, seqid 9, slot 2", q, ok, session)
					}
				}
				_, rep := wrapReply(t, s, st, u, k.status, k.results)
				rep, err = g.Open(rep, sv.svc, seq)
				if err != nil {
					t.Fatalf("the client's open of the reply: %v", err)
				}
				if rep.Denied || rep.Stat != 0 || !bytes.Equal(rep.Body, k.want) {
					t.Errorf("the reply opens to %+v, want an accepted success carrying %x", rep, k.want)
				}
			})
		}
	}
}

// A protected body that does not verify is GARBAGE_ARGS, signed and not
// sealed: a byte flipped in the arguments at krb5i, or in the ciphertext at
// krb5p, and a body whose sequence number is not the credential's. The
// header keeps its context, so the reply's verifier is the MIC of the
// request's sequence number, which the client checks; the reply carries no
// results, at krb5p nothing sealed. Catches an unchecked body, a body
// sequence number never compared, and a refusal sealed or sent unsigned.
func TestAProtectedBodyThatDoesNotVerifyIsGarbageArgs(t *testing.T) {
	args := []byte("sixteen byte arg")
	for _, sv := range gssServices[1:] {
		for _, tc := range []struct {
			name string
			body func(g *nfsclient.GSS, seq uint32) []byte
		}{
			{"a flipped byte", func(g *nfsclient.GSS, seq uint32) []byte {
				b := g.Protect(args, sv.svc, seq)
				at := 8 // the first argument byte of databody_integ
				if sv.svc == wire.GSSSvcPrivacy {
					at = 4 + gss.WrapHeadroom + 4 // the ciphertext of the first argument byte
				}
				b[at] ^= 1
				return b
			}},
			{"another sequence number in the body", func(g *nfsclient.GSS, seq uint32) []byte {
				return g.Protect(args, sv.svc, seq+1)
			}},
		} {
			t.Run(sv.name+"/"+tc.name, func(t *testing.T) {
				tbl, _, _ := newTable(1<<20, gssMaxContexts)
				st := &gssStage{table: tbl}
				s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
				handle, client := gssPair(t, tbl)
				g := &nfsclient.GSS{Handle: handle[:], Context: client}
				const seq = 3
				h, err := decode(t, s, gssCallArgs(t, wire.ProgNFS, wire.VersNFS3, 1, seq, sv.svc, handle[:], client, tc.body(g, seq)))
				if err != nil {
					t.Fatal(err)
				}
				u, err := st.Unwrap(h, nil, nil)
				if !errors.Is(err, errGSSGarbage) {
					t.Fatalf("Unwrap = %v, want %v", err, errGSSGarbage)
				}
				if gh, _ := u.(*gssHeader); gh == nil || gh.g == nil {
					t.Fatal("the refused header holds no context, so its reply would go out unsigned")
				}
				_, rep := wrapReply(t, s, st, u, status(s, err), nil)
				if rep.Denied || rep.Stat != 4 || len(rep.Body) != 0 {
					t.Errorf("the refusal = %+v, want an accepted GARBAGE_ARGS with no results", rep)
				}
				if _, err := g.Open(rep, sv.svc, seq); err != nil {
					t.Errorf("the client's check of the refusal's verifier: %v", err)
				}
			})
		}
	}
}

// The capture's knfsd-era krb5i and krb5p WRITEs, sent by the Linux client,
// unwrap through the stage under their context's key, tshark's reading of
// each INIT's authenticator subkey. Each credential is re-issued under a
// handle the table holds and its header signed again under the same key,
// the protected body left as Linux framed it. At krb5i the arguments are the
// capture's databody_integ less its sequence number, as tshark reads it in
// the clear; at both, they carry the data the recording wrote, "hello\n",
// and a COMPOUND's minor version, and SEQUENCE at minor 1, read from them.
// tshark 4.6.4 does not decrypt the capture's krb5p bodies, so the data
// the recipe wrote stands in for its reading. Catches a body framed
// otherwise than Linux frames it.
func TestCapturedProtectedCallsUnwrap(t *testing.T) {
	subkeys := map[string]string{ // tshark's reading of each INIT's authenticator subkey
		"knfsd-nfs3-gss3-krb5i":  "77678365d7e54044af08e297bee67d7c8b36db0533406ed33ea1a43745bfe9fe",
		"knfsd-nfs3-gss3-krb5p":  "1b83f0db8e1553b01734166dc9a4d0e6f3418a4f1eb6eb0c635ea20858ab24d5",
		"knfsd-nfs4-gss40-krb5i": "f16fe1ac5ccec11d5c8b375aba6bff05cd2eedf2461f70d5d2afb1c22fe58e3a",
		"knfsd-nfs4-gss40-krb5p": "c0908a695427ff7c696d7220b3cf1f36fb50993609afe8c980a0f9c82040d340",
		"knfsd-nfs4-gss41-krb5i": "887f5f9d2780dae11b314193321bc08411fc76287fd3d6f505d1c5114d30d8f1",
		"knfsd-nfs4-gss41-krb5p": "7d2e05c8a09a1b4bcf2caca5776d4e272dd4af1001a8437c975eb7764b2bf960",
	}
	hello := opaque(nil, []byte("hello\n"))
	for name, sub := range subkeys {
		t.Run(name, func(t *testing.T) {
			key, _ := hex.DecodeString(sub)
			acc, err := gss.KerberosContext(vfs.Evidence{Principal: principal(1)}, vfs.Keys{Session: key}, false)
			if err != nil {
				t.Fatal(err)
			}
			client, err := gss.KerberosContext(vfs.Evidence{}, vfs.Keys{Session: key}, true)
			if err != nil {
				t.Fatal(err)
			}
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			handle := add(t, tbl, acc)
			st := &gssStage{table: tbl}
			s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})

			c := wire.Call(golden(t, name+"-write-call"))
			_, credBody := c.Credential()
			cred, err := wire.DecodeGSSCred(credBody)
			if err != nil {
				t.Fatal(err)
			}
			body := c.Args()
			rec := gssCallArgs(t, c.Program(), c.Version(), c.Procedure(), cred.Seq, cred.Service, handle[:], client, body)
			h, err := decode(t, s, rec)
			if err != nil {
				t.Fatal(err)
			}
			u, err := st.Unwrap(h, nil, nil)
			if err != nil {
				t.Fatalf("Unwrap of the captured call = %v, want it unwrapped", err)
			}
			args := s.Args(nil, u)
			if cred.Service == wire.GSSSvcIntegrity {
				clearBody, _, err := wire.GSSIntegBody(body)
				if err != nil || !bytes.Equal(args, clearBody[4:]) {
					t.Errorf("the arguments = %x, want databody_integ's past its sequence number, %x", args, clearBody[min(4, len(clearBody)):])
				}
			}
			if !bytes.Contains(args, hello) {
				t.Errorf("the arguments %x hold no %x, the data the recording wrote", args, hello)
			}
			if c.Version() == wire.VersNFS4 {
				gh := u.(*gssHeader)
				minor := uint32(0)
				if bytes.Contains([]byte(name), []byte("gss41")) {
					minor = 1
				}
				if !gh.compound || gh.minor != minor {
					t.Errorf("the header reads a COMPOUND %v of minor %d, want minor %d", gh.compound, gh.minor, minor)
				}
				if _, ok := gh.sequence(); ok != (minor == 1) {
					t.Errorf("the header reads SEQUENCE %v, want it at minor 1 only", ok)
				}
			}
		})
	}
}

// The stage allocates the same bytes per call at krb5i and krb5p for a 4 KiB
// and a 1 MiB body, unwrapping the call and wrapping a reply of that size:
// neither copies the body. It counts on one P with the collector held off,
// as gss's own count does, so it never calls t.Parallel, keeps the cheapest
// of several windows of calls, and is skipped under the race detector, where
// sync.Pool drops the HMACs gss keeps. Catches a copy of the arguments or the
// results.
func TestTheStageAllocatesNoCopy(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(math.MaxInt64))
	const calls, windows = 64, 16
	for _, sv := range gssServices[1:] {
		var per [2]int64
		for i, n := range []int{4 << 10, 1 << 20} {
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			st := &gssStage{table: tbl}
			s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
			handle, client := gssPair(t, tbl)
			g := &nfsclient.GSS{Handle: handle[:], Context: client}
			payload := bytes.Repeat([]byte{0xa5}, n)
			recs := make([][]byte, calls+1)
			bufs := make([]resources.Buf, calls+1)
			for j := range recs {
				recs[j] = g.Encode(nfsclient.Call{Prog: wire.ProgNFS, Vers: wire.VersNFS3, Proc: 1, Args: payload}, nfsclient.GSSData, sv.svc, uint32(j+1))
				bufs[j].B = recs[j]
			}
			out := &resources.Buf{B: make([]byte, 0, 1<<21)}
			call := func(j int) {
				u, err := st.Unwrap(header{rec: &bufs[j]}, nil, nil)
				if err != nil {
					t.Fatalf("Unwrap = %v", err)
				}
				out.B = out.B[:0]
				if err := s.Encode(u, 0, out); err != nil {
					t.Fatal(err)
				}
				out.B = append(out.B, s.Args(nil, u)...) // the handler's results, written into the reply
				if err := st.Wrap(u, out); err != nil {
					t.Fatalf("Wrap = %v", err)
				}
			}
			call(0) // the HMACs pooled
			// The runtime allocates now and then inside a window for
			// reasons of its own, once each: a type assertion's cache,
			// built on a random one in 1024 misses at each of gss's and
			// crypto/hmac's asserting sites, and the background
			// scavenger's timer heap. Each lands in one window at most,
			// and fewer than windows of them reach a process, so the
			// cheapest window is the stage's own cost; a copy of the
			// body lands in every window.
			per[i] = math.MaxInt64
			for w := range windows {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for j := 1; j <= calls/windows; j++ {
					call(w*calls/windows + j)
				}
				runtime.ReadMemStats(&after)
				per[i] = min(per[i], int64(after.TotalAlloc-before.TotalAlloc)/(calls/windows))
			}
		}
		t.Logf("%s: bytes per call at 4 KiB and 1 MiB: %v", sv.name, per)
		if per[0] != per[1] {
			t.Errorf("%s: the stage allocates %d bytes per call at 4 KiB and %d at 1 MiB, want equal", sv.name, per[0], per[1])
		}
	}
}

// A reply with a segment lent to it, a READ's data Attach joined to it, is
// protected at every service in exactly the room the pipeline reserves,
// ReplyLen and the results, the segment's bytes counted: the reply on the
// wire, its parts in send order, verifies and opens at the client to the
// results before, in and after the segment, and the lent buffer is left as
// it was. Catches a header signed in the wrong part, a checksum or seal
// over the first part alone, a segment encrypted where it lies, and a
// reservation short of the protected reply.
func TestAReplyWithALentSegmentIsProtected(t *testing.T) {
	results := []byte("resultsC")
	data := bytes.Repeat([]byte("lent data "), 40)[:399]
	for _, sv := range gssServices {
		t.Run(sv.name, func(t *testing.T) {
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			st := &gssStage{table: tbl}
			s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
			handle, client := gssPair(t, tbl)
			g := &nfsclient.GSS{Handle: handle[:], Context: client}
			const seq = 3
			h, _ := decode(t, s, g.Encode(nfsclient.Call{Prog: wire.ProgNFS, Vers: wire.VersNFS3, Proc: 6}, nfsclient.GSSData, sv.svc, seq))
			u, err := st.Unwrap(h, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			seg := &resources.Buf{B: append([]byte{}, data...)}
			out := &resources.Buf{B: make([]byte, 0, s.ReplyLen(u)+len(results)+len(data)+1)}
			if err := s.Encode(u, 0, out); err != nil {
				t.Fatal(err)
			}
			out.B = append(out.B, results...)
			out.Attach(seg)
			out.B = append(out.B, 0) // the data's padding to four
			if err := st.Wrap(u, out); err != nil {
				t.Fatalf("Wrap of a reply with a lent segment in the room ReplyLen reserved = %v, want protected", err)
			}
			if !bytes.Equal(seg.B, data) {
				t.Errorf("the lent segment after Wrap = %q, want it unchanged", seg.B)
			}
			rep, err := nfsclient.Decode(bytes.Join(out.AppendBuffers(nil), nil))
			if err != nil {
				t.Fatalf("the client's decode of the wrapped reply: %v", err)
			}
			if rep, err = g.Open(rep, sv.svc, seq); err != nil {
				t.Fatalf("the client's open of the reply: %v", err)
			}
			want := append(append(append([]byte{0, 0, 0, 0}, results...), data...), 0)
			if !bytes.Equal(rep.Body, want) {
				t.Errorf("the reply opens to %q, want %q", rep.Body, want)
			}
		})
	}
}

// An NFSv4.1 COMPOUND at krb5i or krb5p has its SEQUENCE read from the
// arguments Unwrap left, by the stages that consume it: Route marks the
// compound's state as opened by SEQUENCE, and the flow's admission begins
// the slot it names, so a resend meanwhile is busy. Catches SEQUENCE read
// from the record, whose arguments are a protected body there, which leaves
// the slot unmarked and SEQUENCE answering SEQUENCE_POS for ever.
func TestAProtectedSequenceIsReadFromTheUnwrappedBody(t *testing.T) {
	for _, sv := range gssServices[1:] {
		t.Run(sv.name, func(t *testing.T) {
			s := newSlotted(t)
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			st := &gssStage{table: tbl}
			rs := stageOf(settings.VersionRange{Min: "4.1", Max: "4.1"})
			handle, client := gssPair(t, tbl)
			g := &nfsclient.GSS{Handle: handle[:], Context: client}
			args := wire.Call(s.call(0x41, 1, 2, true, 0)).Args()
			u, err := st.Unwrap(headOf(g.Encode(nfsclient.Call{Prog: wire.ProgNFS, Vers: wire.VersNFS4, Proc: wire.ProcCompound, Args: args}, nfsclient.GSSData, sv.svc, 1)), nil, nil)
			if err != nil {
				t.Fatalf("Unwrap = %v", err)
			}
			_, r, err := rs.Route(u, nil)
			if err != nil {
				t.Fatalf("Route = %v", err)
			}
			if state := r.State.(*State); !state.SeqFirst || state.SeqOwner != u.(recorded).record() {
				t.Errorf("Route's state is SeqFirst %v, owner %p; want SEQUENCE read and the record %p its owner", state.SeqFirst, state.SeqOwner, u.(recorded).record())
			}
			rel, err := s.f.Admit(t.Context(), u)
			if err != nil {
				t.Fatal(err)
			}
			defer rel()
			if got := s.sess.Check(2, 1, callerKey(u), nil); got != SlotBusy {
				t.Errorf("slot 2 at sequence 1 after the call's admission is %v, want %v", got, SlotBusy)
			}
		})
	}
}

// A retransmission at krb5i or krb5p answered from the duplicate-request
// cache gets a copy with room for its service's transform, which Wrap
// protects under the retransmission's sequence number and the client opens
// to the cached results. The reply fills the smallest buffer class but for
// the verifier, so a copy sized for the verifier alone has no room left for
// the transform. Catches a cached copy reserved short of its wrapped size.
func TestACachedCopyHasRoomForItsTransform(t *testing.T) {
	for _, sv := range gssServices[1:] {
		t.Run(sv.name, func(t *testing.T) {
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			st := &gssStage{table: tbl}
			w, _ := replayed(1 << 20)
			handle, client := gssPair(t, tbl)
			g := &nfsclient.GSS{Handle: handle[:], Context: client}
			xid := uint32(0x77)
			unwrap := func(seq uint32) core.Header {
				t.Helper()
				u, err := st.Unwrap(headOf(g.Encode(nfsclient.Call{XID: &xid, Prog: wire.ProgNFS, Vers: wire.VersNFS3, Proc: 7, Args: []byte("data")}, nfsclient.GSSData, sv.svc, seq)), nil, nil)
				if err != nil {
					t.Fatalf("Unwrap(seq %d) = %v", seq, err)
				}
				return u
			}
			first := unwrap(1)
			if buf, err := w.Lookup(t.Context(), first); buf != nil || err != nil {
				t.Fatalf("the first call's lookup = %v, %v; want a miss", buf, err)
			}
			results := bytes.Repeat([]byte{0x3c}, 4<<10-gssVerfRoom-wire.AcceptedLen)
			reply := append(wire.AppendAccepted(nil, xid, wire.AcceptSuccess), results...)
			w.Store(first, &resources.Buf{B: reply})

			again := unwrap(2)
			buf, err := w.Lookup(t.Context(), again)
			if err != nil || buf == nil {
				t.Fatalf("the retransmission's lookup = %v, %v; want the cached reply", buf, err)
			}
			defer buf.Release()
			if err := st.Wrap(again, buf); err != nil {
				t.Fatalf("Wrap of the cached copy = %v, want it protected in its own room", err)
			}
			rep, err := nfsclient.Decode(buf.B)
			if err == nil {
				rep, err = g.Open(rep, sv.svc, 2)
			}
			if err != nil || !bytes.Equal(rep.Body, results) {
				t.Errorf("the retransmission's reply opens to %d bytes, %v; want the %d cached under sequence number 2", len(rep.Body), err, len(results))
			}
		})
	}
}

// gssReplyRoom is exactly the most Wrap grows a reply by at each service: an
// accepted success whose results take each length modulo four, wrapped in a
// buffer of that room, grows by at most it, and by it exactly for one length,
// where the padding is longest. Catches a term of gssVerfRoom, gssIntegRoom or
// gssPrivRoom that no longer matches what protect writes, short or long.
func TestTheReplyRoomIsWhatWrapGrowsAReplyBy(t *testing.T) {
	for _, sv := range gssServices {
		t.Run(sv.name, func(t *testing.T) {
			tbl, _, _ := newTable(1<<20, gssMaxContexts)
			st := &gssStage{table: tbl}
			handle, client := gssPair(t, tbl)
			g := &nfsclient.GSS{Handle: handle[:], Context: client}
			room := gssReplyRoom(wire.GSSCred{Proc: wire.GSSProcData, Service: sv.svc})
			most := 0
			for n := range wire.XDRUnit {
				seq := uint32(n + 1)
				u, err := st.Unwrap(headOf(g.Encode(nfsclient.Call{Prog: wire.ProgNFS, Vers: wire.VersNFS3, Proc: 1, Args: []byte("fh")}, nfsclient.GSSData, sv.svc, seq)), nil, nil)
				if err != nil {
					t.Fatalf("Unwrap(seq %d) = %v", seq, err)
				}
				reply := append(wire.AppendAccepted(nil, 1, wire.AcceptSuccess), make([]byte, n)...)
				buf := &resources.Buf{B: append(make([]byte, 0, len(reply)+room), reply...)}
				if err := st.Wrap(u, buf); err != nil {
					t.Fatalf("Wrap of %d bytes of results in %d of room = %v", n, room, err)
				}
				grew := len(buf.B) - len(reply)
				if grew > room {
					t.Errorf("Wrap grows %d bytes of results by %d, past gssReplyRoom %d", n, grew, room)
				}
				most = max(most, grew)
			}
			if most != room {
				t.Errorf("Wrap grows a reply by at most %d, gssReplyRoom is %d", most, room)
			}
		})
	}
}

// Sole under RPCSEC_GSS comes from the operation count of the arguments Unwrap
// leaves, under every service: a COMPOUND of two operations is no sole
// operation, one of one is, and a record cut before its count is none (RFC
// 8881 section 18.34.3). Catches a count read from the wrapped record, or one
// the stage does not set.
func TestSoleUnderEachGSSService(t *testing.T) {
	for _, sv := range gssServices {
		for _, c := range []struct {
			name string
			args []byte
			want bool
		}{
			{"one operation", append(opaque(nil, []byte("t")), 0, 0, 0, 1, 0, 0, 0, 1), true},
			{"two operations", append(opaque(nil, []byte("t")), 0, 0, 0, 1, 0, 0, 0, 2), false},
			{"none", append(opaque(nil, []byte("t")), 0, 0, 0, 1, 0, 0, 0, 0), false},
			{"cut before its count", append(opaque(nil, []byte("t")), 0, 0, 0, 1), false},
		} {
			t.Run(sv.name+"/"+c.name, func(t *testing.T) {
				tbl, _, _ := newTable(1<<20, gssMaxContexts)
				st := &gssStage{table: tbl}
				s := stageOf(settings.VersionRange{Min: "3", Max: "4.2"})
				handle, client := gssPair(t, tbl)
				g := &nfsclient.GSS{Handle: handle[:], Context: client}
				xid := uint32(0x52)

				h, err := decode(t, s, g.Encode(nfsclient.Call{
					XID: &xid, Prog: wire.ProgNFS, Vers: wire.VersNFS4, Proc: wire.ProcCompound,
					Args: c.args,
				}, nfsclient.GSSData, sv.svc, 7))
				if err != nil {
					t.Fatal(err)
				}

				u, err := st.Unwrap(h, nil, nil)
				if err != nil {
					t.Fatal(err)
				}

				_, r, err := s.Route(u, nil)
				if err != nil {
					t.Fatal(err)
				}

				if got := r.State.(*State).Sole; got != c.want {
					t.Errorf("Sole is %t, want %t", got, c.want)
				}
			})
		}
	}
}
