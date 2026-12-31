package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Where a header holds its flags, its session and its signature, and the flag that
// says it is signed (MS-SMB2 2.2.1.2).
const (
	flagsAt      = 16
	sessionAt    = 40
	signatureAt  = 48
	signatureEnd = signatureAt + wire.SignatureLen
	flagSigned   = 0x08
)

// asked is a request on session, signed by its client with s, or unsigned where
// s is nil.
func asked(cmd uint16, flags, next uint32, id, session uint64, s *Signer) []byte {
	msg := request(cmd, flags, next, id, 8, 0xa5)
	binary.LittleEndian.PutUint64(msg[sessionAt:], session)
	if s != nil {
		msg[flagsAt] |= flagSigned
		sig := s.signature(msg, senderClient)
		copy(msg[signatureAt:], sig[:])
	}
	return msg
}

// spoiled is msg with a bit of its last byte flipped.
func spoiled(msg []byte) []byte {
	msg[len(msg)-1] ^= 1
	return msg
}

// signs reports whether reply is signed as s signs it.
func signs(s *Signer, reply []byte) bool {
	sig := s.signature(reply, senderServer)
	return reply[flagsAt]&flagSigned != 0 && bytes.Equal(reply[signatureAt:signatureEnd], sig[:])
}

// replied is what h's request is answered with status once the security stage
// has wrapped it.
func replied(t *testing.T, conn *Conn, h core.Header, status core.Status) []byte {
	t.Helper()
	var out resources.Buf
	if err := (headerStage{conn}).Encode(h, status, &out); err != nil {
		t.Fatal(err)
	}
	if err := (security{conn}).Wrap(h, &out); err != nil {
		t.Fatal(err)
	}
	return out.B
}

// The signature rules of MS-SMB2 3.3.5.2.4 and RFC 22 §4.1, one request each on
// a connection of its own. The reply is signed exactly where the client signed
// and the session has a key, a refusal's included. Catches an unsigned or
// altered request let through, a refusal its client cannot check, a CANCEL
// answered under its target's message ID, and a malformed request's refusal signed
// for a session nothing proved.
func TestARequestsSignatureIsChecked(t *testing.T) {
	const keyed, keyless, none = 1, 2, 99
	for name, s := range signers() {
		for _, c := range []struct {
			name   string
			msg    []byte
			err    error
			closes bool
			signed bool // its reply
		}{
			{name: "signed", msg: asked(cmdRead, 0, 0, 0, keyed, s), signed: true},
			{name: "altered", msg: spoiled(asked(cmdRead, 0, 0, 0, keyed, s)), err: vfs.ErrAccess, signed: true},
			{name: "unsigned", msg: asked(cmdRead, 0, 0, 0, keyed, nil), err: vfs.ErrAccess},
			{name: "unsigned, on a session with no key", msg: asked(cmdRead, 0, 0, 0, keyless, nil)},
			{name: "signed, on a session with no key", msg: asked(cmdRead, 0, 0, 0, keyless, s), err: core.ErrNotSupported},
			{name: "unsigned, on no session of the connection's", msg: asked(cmdRead, 0, 0, 0, none, nil)},
			{name: "signed, on no session of the connection's", msg: asked(cmdRead, 0, 0, 0, none, s), err: core.ErrNoSession},
			{name: "a SESSION_SETUP that binds", msg: asked(wire.CommandSessionSetup, 0, 0, 0, none, s)},
			{name: "a SESSION_SETUP that signs in again, altered", msg: spoiled(asked(wire.CommandSessionSetup, 0, 0, 0, keyed, s)), err: vfs.ErrAccess, signed: true},
			{name: "a CANCEL", msg: asked(cmdCancel, 0, 0, 7, keyed, s), signed: true},
			{name: "an async CANCEL under message ID 0", msg: asked(cmdCancel, wire.FlagAsyncCommand, 0, 0, keyed, s), signed: true},
			{name: "a CANCEL, altered", msg: spoiled(asked(cmdCancel, 0, 0, 7, keyed, s)), err: vfs.ErrAccess, closes: true},
			{name: "a CANCEL, unsigned", msg: asked(cmdCancel, 0, 0, 7, keyed, nil), err: vfs.ErrAccess},
			{name: "a CANCEL, unsigned, on no session", msg: asked(cmdCancel, 0, 0, 7, 0, nil)},
			{name: "malformed", msg: asked(cmdRead, 0, 68, 0, keyed, s), err: core.ErrDecode}, // a NextCommand that is no step
			{name: "a CANCEL, malformed", msg: asked(cmdCancel, 0, 68, 7, keyed, s), err: wire.ErrNextCommand, closes: true},
		} {
			conn := talking(0x0311)
			conn.preauth.Store(&Preauth{}) // as NEGOTIATE leaves one
			ss := serving{noSessions()}
			conn.Sessions = ss.connect()
			if ss.setUp(conn.Sessions, Held{Signer: s}) != keyed || ss.setUp(conn.Sessions, Held{}) != keyless {
				t.Fatal("the sessions have other IDs")
			}
			rec := &resources.Buf{B: bytes.Clone(c.msg)}
			h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
			if !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
				t.Errorf("%s: %s: error %v, want %v", name, c.name, err, c.err)
			}
			if (h == nil) != c.closes {
				t.Errorf("%s: %s: header %v; want the connection closed: %v", name, c.name, h, c.closes)
			}
			if !bytes.Equal(rec.B, c.msg) {
				t.Errorf("%s: %s: checking it changed it", name, c.name)
			}
			if left := conn.credits.take(0, 1); left != (binary.LittleEndian.Uint16(c.msg[12:]) == cmdCancel) {
				t.Errorf("%s: %s: message ID 0 is left in the window: %v; want only a CANCEL to leave it", name, c.name, left)
			}
			if h == nil || h.Op() == wire.CommandCancel && err == nil { // which is answered nothing
				continue
			}
			reply := replied(t, conn, h, 0xC0000022)
			if got := reply[flagsAt]&flagSigned != 0; got != c.signed {
				t.Errorf("%s: %s: its reply is signed: %v, want %v", name, c.name, got, c.signed)
			}
			if c.signed && !signs(s, reply) {
				t.Errorf("%s: %s: its reply's signature does not verify", name, c.name)
			}
			if !c.signed && !bytes.Equal(reply[signatureAt:signatureEnd], make([]byte, wire.SignatureLen)) {
				t.Errorf("%s: %s: its unsigned reply carries the signature %x", name, c.name, reply[signatureAt:signatureEnd])
			}
		}
	}
}

// Before NEGOTIATE every other command closes the connection, a CANCEL
// included, and a signed NEGOTIATE is refused as malformed (MS-SMB2 3.3.5.2.2,
// 3.3.5.2.4).
func TestBeforeADialectOnlyNegotiateIsServed(t *testing.T) {
	s := newSigner(SigningHMACSHA256, make([]byte, aes128))
	for _, cmd := range []uint16{wire.CommandSessionSetup, cmdRead, cmdCancel} {
		conn := &Conn{}
		rec := &resources.Buf{B: asked(cmd, 0, 0, 0, 0, nil)}
		if h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil); h != nil || !errors.Is(err, errEarly) {
			t.Errorf("command %#x before NEGOTIATE: header %v, error %v; want none and errEarly", cmd, h, err)
		}
	}
	conn := &Conn{}
	rec := &resources.Buf{B: asked(wire.CommandNegotiate, 0, 0, 0, 0, s)}
	h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
	if h == nil || !errors.Is(err, core.ErrDecode) {
		t.Fatalf("a signed NEGOTIATE: header %v, error %v; want a header and core.ErrDecode", h, err)
	}
	if reply := replied(t, conn, h, 0xC000000D); reply[flagsAt]&flagSigned != 0 {
		t.Error("the refusal of a signed NEGOTIATE is signed")
	}
}

// Each member of a chain is checked over its own bytes, its padding included,
// under the session of the member before it where it is related, and each reply
// is signed over its own bytes and padding where its request was signed. Catches
// a member checked as the whole record or under the session its header names, a
// last reply signed before it is padded, one member's key taken for another's
// reply, and one kept for a CANCEL, which has no reply.
func TestAChainIsSignedMemberByMember(t *testing.T) {
	for name, s := range signers() {
		other := newSigner(SigningAESCMAC, []byte("another key, 16b"))
		conn := talking(0x0311)
		ss := serving{noSessions()}
		conn.Sessions = ss.connect()
		first, second := ss.setUp(conn.Sessions, Held{Signer: s}), ss.setUp(conn.Sessions, Held{Signer: other})
		keyless := ss.setUp(conn.Sessions, Held{})
		interim(t, received(t, conn, 0, 8), true) // which grants the IDs the chain takes

		rec := &resources.Buf{B: bytes.Join([][]byte{
			asked(cmdCreate, 0, 72, 1, first, s),
			asked(cmdRead, related, 72, 2, ^uint64(0), s), // under the first's session
			asked(cmdRead, 0, 72, 3, second, other),
			asked(cmdCancel, 0, 72, 900, second, other),
			asked(cmdRead, 0, 0, 4, keyless, nil),
		}, nil)}
		var out resources.Buf
		var hs []core.Header
		var prev core.Header
		for off := 0; ; {
			h, err := (headerStage{conn}).Decode(rec, off)
			if err != nil {
				t.Fatal(err)
			}
			if h, err = (security{conn}).Unwrap(h, rec, prev); err != nil {
				t.Fatalf("%s: the member at %d: %v", name, off, err)
			}
			if h.Op() != wire.CommandCancel {
				hs = append(hs, h)
			}
			if off = h.Next(); off == 0 {
				break
			}
			if prev = nil; len(hs) == 1 { // the second is the one related member
				prev = h
			}
		}
		at := make([]int, len(hs))
		for i, h := range hs {
			if i > 0 {
				if err := (headerStage{conn}).Chain(&out, at[i-1]); err != nil {
					t.Fatal(err)
				}
			}
			at[i] = len(out.B)
			if err := (headerStage{conn}).Encode(h, 0xC0000022, &out); err != nil {
				t.Fatal(err)
			}
		}
		if err := (security{conn}).Wrap(hs[0], &out); err != nil {
			t.Fatal(err)
		}
		if len(out.B)%8 != 0 {
			t.Errorf("%s: the chain's replies are %d bytes, want the last padded to 8", name, len(out.B))
		}
		for i, by := range []*Signer{s, s, other, nil} {
			end := len(out.B)
			if i+1 < len(at) {
				end = at[i+1]
			}
			reply := out.B[at[i]:end]
			if by == nil && reply[flagsAt]&flagSigned != 0 {
				t.Errorf("%s: reply %d is signed, whose request was not", name, i)
			}
			if by != nil && !signs(by, reply) {
				t.Errorf("%s: reply %d does not verify under its session's key", name, i)
			}
		}
		if n := len(conn.chained.keys); n != 0 {
			t.Errorf("%s: %d signers are kept once the chain is answered, want none", name, n)
		}
	}
}

// A chain's first member is refused, and the reply to the second is signed all the
// same: one related to a malformed member is of the session that names, and the
// target of an unsigned CANCEL is still answered under its own key, though the
// refusal carries its message ID. Catches either sent unsigned, which its client
// drops.
func TestARefusedMemberLeavesTheNextItsKey(t *testing.T) {
	const keyed, target = 1, 2
	for name, s := range signers() {
		malformed := asked(cmdRead, 0, 72, 1, keyed, s)
		malformed[4]++ // its StructureSize
		for _, c := range []struct {
			name        string
			first, next []byte
			err         error
		}{
			{"a malformed member", malformed, asked(cmdRead, related, 0, target, ^uint64(0), s), core.ErrDecode},
			{"an unsigned CANCEL", asked(cmdCancel, 0, 72, target, keyed, nil), asked(cmdRead, 0, 0, target, keyed, s), vfs.ErrAccess},
		} {
			conn := talking(0x0311)
			ss := serving{noSessions()}
			conn.Sessions = ss.connect()
			if ss.setUp(conn.Sessions, Held{Signer: s}) != keyed {
				t.Fatal("the session has another ID")
			}
			interim(t, received(t, conn, 0, 8), true) // which grants the IDs the chain takes
			rec := &resources.Buf{B: append(bytes.Clone(c.first), c.next...)}
			first, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
			if first == nil || !errors.Is(err, c.err) {
				t.Fatalf("%s: %s: header %v, error %v; want a header and %v", name, c.name, first, err, c.err)
			}
			second, err := (headerStage{conn}).Decode(rec, first.Next())
			if err != nil {
				t.Fatal(err)
			}
			var prev core.Header
			if second.Related() {
				prev = first
			}
			if second, err = (security{conn}).Unwrap(second, rec, prev); err != nil {
				t.Fatalf("%s: the member after %s: %v", name, c.name, err)
			}
			var out resources.Buf
			var at int
			for i, h := range []core.Header{first, second} {
				if i > 0 {
					if err := (headerStage{conn}).Chain(&out, 0); err != nil {
						t.Fatal(err)
					}
				}
				at = len(out.B)
				if err := (headerStage{conn}).Encode(h, 0xC0000022, &out); err != nil {
					t.Fatal(err)
				}
			}
			if err := (security{conn}).Wrap(first, &out); err != nil {
				t.Fatal(err)
			}
			if out.B[flagsAt]&flagSigned != 0 {
				t.Errorf("%s: the refusal of %s is signed", name, c.name)
			}
			if !signs(s, out.B[at:]) {
				t.Errorf("%s: the reply after the refusal of %s does not verify", name, c.name)
			}
		}
	}
}

// An interim goes out unsigned and the final reply signed, since both carry one
// message ID, and so would share an AES-GMAC nonce (MS-SMB2 3.3.4.1.1).
func TestAnInterimIsNotSigned(t *testing.T) {
	for name, s := range signers() {
		conn := talking(0x0311)
		ss := serving{noSessions()}
		conn.Sessions = ss.connect()
		rec := &resources.Buf{B: asked(cmdRead, 0, 0, 0, ss.setUp(conn.Sessions, Held{Signer: s}), s)}
		h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := &resources.Buf{B: interim(t, h, true)}
		if err := (security{conn}).Wrap(h, out); err != nil {
			t.Fatal(err)
		}
		if out.B[flagsAt]&flagSigned != 0 || !bytes.Equal(out.B[signatureAt:signatureEnd], make([]byte, wire.SignatureLen)) {
			t.Errorf("%s: the interim is signed", name)
		}
		if final := replied(t, conn, hold{}.Final(h, true), 0); !signs(s, final) {
			t.Errorf("%s: the final reply does not verify", name)
		}
	}
}

// A reply that lends its data in a segment is signed over it all, in the room
// its own buffer has, and one with no room for the segment is not sent. Catches
// a signature over the reply's own bytes alone.
func TestALentReplyIsSignedWhole(t *testing.T) {
	for name, s := range signers() {
		for _, room := range []int{1024, 0} {
			conn := talking(0x0311)
			ss := serving{noSessions()}
			conn.Sessions = ss.connect()
			rec := &resources.Buf{B: asked(cmdRead, 0, 0, 0, ss.setUp(conn.Sessions, Held{Signer: s}), s)}
			h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
			if err != nil {
				t.Fatal(err)
			}
			own := request(cmdRead, wire.FlagServerToRedir, 0, 0, 16, 1)
			out := &resources.Buf{B: append(make([]byte, 0, len(own)+room), own...)}
			out.Attach(&resources.Buf{B: bytes.Repeat([]byte{2}, 500)})
			err = (security{conn}).Wrap(h, out)
			if room == 0 {
				if !errors.Is(err, errRoom) {
					t.Errorf("%s: with no room for its segment: error %v, want errRoom", name, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			sent := bytes.Join(out.AppendBuffers(nil), nil)
			if len(sent) != len(own)+500 || !bytes.Equal(sent[len(own):], bytes.Repeat([]byte{2}, 500)) {
				t.Fatalf("%s: %d bytes are sent, want the reply's %d and then the segment's 500", name, len(sent), len(own))
			}
			if !signs(s, sent) {
				t.Errorf("%s: the reply does not verify over its lent bytes", name)
			}
		}
	}
}
