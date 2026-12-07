package nfs

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// pseudoTree serves the NFS adapter over the filesystem over memory with a
// share at /p/q, so "p" is a pseudo directory an AUTH_NONE caller walks into
// with no share's admission, and answers a connection to it and the
// pseudo-root's handle, which a GETFH reply carries.
func pseudoTree(t *testing.T) (net.Conn, vfs.Handle) {
	t.Helper()
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	mem.AddShare(t, "q", "/p/q")
	root, _, err := mem.Root(t.Context(), mem.Admin(), vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	return dial(t, serve(t, d, nfsSettings(only4))), root
}

// sessionedAsk sends body, a hand-written COMPOUND of a minor version with
// sessions, as a client that has a session does: it confirms one over c with
// EXCHANGE_ID and CREATE_SESSION, then sends body's operations behind a
// SEQUENCE, and answers the reply with the SEQUENCE result taken off it, so a
// vector's reply reads as if its operations were sent alone (RFC 8881 section
// 18.46.3). A call whose first operation may begin a COMPOUND without a
// SEQUENCE, one of minor version 0, and any call that is not a COMPOUND is
// sent as it is.
func sessionedAsk(t *testing.T, c net.Conn, body []byte) []byte {
	t.Helper()

	head, minor, opsN, ops, ok := compoundWithoutSequence(body)
	if !ok {
		return ask(t, c, body)
	}

	rep := ask(t, c, call(
		0xE1D, progNFS, 4, 1, none,
		append(words(0, 1, 1, opExchangeID), golden(t, "rfc-nfs4-exchange-id-args")...)...,
	))
	if len(rep) < rpcHead+replyClientID+8 {
		t.Fatalf("EXCHANGE_ID answered %x, too short for a client ID", rep)
	}

	cl := binary.BigEndian.Uint64(rep[rpcHead+replyClientID:])
	seq := binary.BigEndian.Uint32(rep[rpcHead+replySeqID:])

	cs := createSessionCall(plainUID, cl, seq)
	rep = ask(t, c, call(0xE1E, progNFS, 4, 1, none, cs.Args...))
	if len(rep) < rpcHead+replySession+sessionIDLen {
		t.Fatalf("CREATE_SESSION answered %x, too short for a session ID", rep)
	}

	args := append(append([]byte(nil), head...), words(minor, 1+opsN, opSequence)...)
	args = append(args, rep[rpcHead+replySession:rpcHead+replySession+sessionIDLen]...)
	args = append(args, words(1, 0, 0, 0)...)
	args = append(args, ops...)

	return withoutSequence(t, ask(t, c, call(binary.BigEndian.Uint32(body), progNFS, 4, 1, none, args...)))
}

// compoundWithoutSequence reads body, a hand-written COMPOUND: ok is true when
// it is one of a minor version with sessions whose first operation the route
// refuses without a SEQUENCE, and head, minor and ops are then its tag and
// minor version as recorded, its minor version, and its operations.
func compoundWithoutSequence(body []byte) (head []byte, minor, opsN uint32, ops []byte, ok bool) {
	vector, err := wire.ParseCall(body)
	if err != nil || vector.Program() != progNFS || vector.Version() != 4 || vector.Procedure() != procCompound {
		return nil, 0, 0, nil, false
	}

	args := vector.Args()
	if len(args) < 2*wire.XDRUnit {
		return nil, 0, 0, nil, false
	}

	tagLen := int(binary.BigEndian.Uint32(args))
	minorAt := wire.XDRUnit + tagLen + wire.Pad(tagLen)
	if len(args) < minorAt+2*wire.XDRUnit {
		return nil, 0, 0, nil, false
	}

	n, nOK := vector.Ops()
	first, firstOK := vector.FirstOp()
	minor = binary.BigEndian.Uint32(args[minorAt:])

	const lastMinor = 2 // NFSv4.2 is the highest version this server serves
	if minor == 0 || minor > lastMinor || !nOK || n == 0 || !firstOK || firstBeginsWithoutASession(first) {
		return nil, 0, 0, nil, false
	}

	return args[:minorAt], minor, n, args[minorAt+2*wire.XDRUnit:], true
}

// firstBeginsWithoutASession reports whether op, a COMPOUND's first operation,
// is one RFC 8881 section 18.46.3 lets begin a COMPOUND without a SEQUENCE.
func firstBeginsWithoutASession(op uint32) bool {
	// A code no row serves is left to its member, which answers OP_ILLEGAL
	// or refuses it (RFC 8881 section 18.52.3).
	if op > opLastDefined {
		return true
	}

	switch op {
	case opSequence, opBindConn, opExchangeID, opCreateSession, opDestroySession, opDestroyClientID, wire.OpIllegal:
		return true
	}

	return false
}

// rpcHead is an accepted reply's RPC header: the transaction ID, REPLY,
// MSG_ACCEPTED, an empty AUTH_NONE verifier and SUCCESS (RFC 5531 section 9).
const rpcHead = wire.XIDLen + 5*wire.XDRUnit

// withoutSequence answers rep, a COMPOUND's reply, with its SEQUENCE result
// taken off it and its count lowered by one, so a vector's reply reads as if
// its operations were sent alone.
func withoutSequence(t *testing.T, rep []byte) []byte {
	t.Helper()

	off := rpcHead + wire.XDRUnit // the COMPOUND's own status
	tagLen := int(binary.BigEndian.Uint32(rep[off:]))
	off += wire.XDRUnit + tagLen + wire.Pad(tagLen)
	countAt := off
	count := binary.BigEndian.Uint32(rep[off:])
	off += wire.XDRUnit

	if count == 0 || binary.BigEndian.Uint32(rep[off:]) != opSequence {
		t.Fatalf("the reply is %x, want a COMPOUND opened by SEQUENCE", rep)
	}

	// The SEQUENCE result: its head, the session ID, sequence ID, slot,
	// highest slot, target highest slot and status flags (RFC 8881 section
	// 18.46.2).
	const sequenceResult = 2*wire.XDRUnit + sessionIDLen + 5*wire.XDRUnit

	out := append([]byte(nil), rep[:countAt]...)
	out = binary.BigEndian.AppendUint32(out, count-1)

	return append(out, rep[off+sequenceResult:]...)
}

// Over loopback, through core, PUTPUBFH, SAVEFH, LOOKUP, RESTOREFH and GETFH
// answer the public filehandle saved before the LOOKUP, and PUTROOTFH,
// LOOKUP, LOOKUPP and GETFH the pseudo-root LOOKUPP went up to, each as the
// hand-written vector lays the reply out with the pseudo-root's handle last
// (RFC 7530 section 16, RFC 8881 section 18).
func TestTheFilehandleVectorsOverLoopback(t *testing.T) {
	c, root := pseudoTree(t)
	for _, v := range []string{"rfc-nfs4-putpubfh", "rfc-nfs4-lookupp"} {
		want := append(golden(t, v+"-reply"), opaque(root)...)
		if got := sessionedAsk(t, c, golden(t, v+"-call")); !bytes.Equal(got, want) {
			t.Errorf("%s: answered %x, want %x", v, got, want)
		}
	}
}

// Over loopback, through core's own check of each member's needs, a GETFH
// after a successful SECINFO answers the current filehandle over NFSv4.0,
// which SECINFO keeps, and NFS4ERR_NOFILEHANDLE over NFSv4.1, where SECINFO
// consumed it, the COMPOUND's status with it, as the hand-written vectors
// lay the replies out (RFC 7530 section 16.31.4, RFC 8881 section
// 2.6.3.1.1.8, RFC 21 section 11.5).
func TestSecInfoConsumesTheFilehandleFromNFSv41(t *testing.T) {
	c, root := pseudoTree(t)
	want := append(golden(t, "rfc-nfs4-secinfo-v0-reply"), opaque(root)...)
	if got := ask(t, c, golden(t, "rfc-nfs4-secinfo-v0-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.0: answered %x, want %x", got, want)
	}
	want = golden(t, "rfc-nfs4-secinfo-v1-reply")
	if got := sessionedAsk(t, c, golden(t, "rfc-nfs4-secinfo-v1-call")); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.1: answered %x, want %x", got, want)
	}
}

// Over loopback, through core's own check of each member's needs, a GETFH
// after SECINFO_NO_NAME of either style, of the pseudo-root and of the parent
// of "p", answers NFS4ERR_NOFILEHANDLE, the COMPOUND's status with it, as the
// hand-written vectors lay the replies out: each style consumed the current
// filehandle (RFC 8881 sections 18.45.3 and 2.6.3.1.1.8).
func TestSecInfoNoNameConsumesTheFilehandle(t *testing.T) {
	c, _ := pseudoTree(t)
	for _, v := range []string{"rfc-nfs4-secinfo-no-name", "rfc-nfs4-secinfo-no-name-parent"} {
		if got, want := sessionedAsk(t, c, golden(t, v+"-call")), golden(t, v+"-reply"); !bytes.Equal(got, want) {
			t.Errorf("%s: answered %x, want %x", v, got, want)
		}
	}
}
