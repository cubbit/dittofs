package nfsclient

import (
	"encoding/binary"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// The numbers the RPCSEC_GSS half and AuthSys write and read, from RFC 5531
// section 9 and Appendix A.
const (
	success = 0 // accept_stat SUCCESS
	authSys = 1 // the AUTH_SYS flavour
)

// errShort is a reply that ends before a field it must hold.
var errShort = errors.New("nfsclient: the reply is cut short")

// pad is the bytes that bring n to a multiple of four (RFC 4506 section 4.10).
func pad(n int) int {
	return (4 - n%4) % 4
}

// appendWord appends w as XDR's four big-endian bytes.
func appendWord(b []byte, w uint32) []byte {
	return binary.BigEndian.AppendUint32(b, w)
}

// appendAuth appends an opaque_auth: its flavour, then its body as an XDR
// opaque.
func appendAuth(b []byte, a Auth) []byte {
	return appendOpaque(appendWord(b, a.Flavour), a.Body)
}

// Encode is c as an RPC call message with the transaction ID xid, whatever
// c.XID says: the fields in order, the arguments as given.
func Encode(xid uint32, c Call) []byte {
	b := wire.AppendCall(nil, xid, c.Prog, c.Vers, c.Proc, c.Cred, c.Verf)

	return append(b, c.Args...)
}

// reader reads XDR words and opaques off a reply's results.
type reader struct {
	b   []byte
	err error
}

func (r *reader) word() uint32 {
	if len(r.b) < 4 {
		r.err = errShort
		r.b = nil

		return 0
	}

	w := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]

	return w
}

// Decode reads a reply message (RFC 5531 section 9) with wire.ParseReply: an
// accepted one's verifier, accept state, the versions of PROG_MISMATCH and a
// success's results; a denied one's RPC_MISMATCH versions or AUTH_ERROR's
// auth_stat. A reply_stat, accept_stat or reject_stat no RPC defines, or bytes
// left past a reply that names its every field, is an error, never a reply.
func Decode(b []byte) (Reply, error) {
	return wire.ParseReply(b)
}

// authSysBody is an authsys_parms of stamp 0 and no machine name (RFC 5531
// Appendix A).
func authSysBody(uid, gid uint32, gids []uint32) []byte {
	b := appendWord(appendWord(nil, 0), 0) // the stamp, a machine name of no bytes
	b = appendWord(appendWord(b, uid), gid)

	b = appendWord(b, uint32(len(gids)))
	for _, g := range gids {
		b = appendWord(b, g)
	}

	return b
}
