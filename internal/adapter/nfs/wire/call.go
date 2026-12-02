package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrNotReply is a message of another type, a call among them, where a reply
// was expected.
var ErrNotReply = errors.New("not a reply")

// Auth is an opaque_auth: a flavour and its body (RFC 5531 section 8.2).
type Auth struct {
	Flavour uint32
	Body    []byte
}

// Reply is one RPC reply, decoded (RFC 5531 section 9).
type Reply struct {
	XID       uint32
	Denied    bool   // MSG_DENIED
	Stat      uint32 // the accept state, or the reject state's auth_stat or RPC_MISMATCH
	Verf      Auth   // an accepted reply's verifier
	Low, High uint32 // PROG_MISMATCH's or RPC_MISMATCH's range
	Body      []byte // an accepted success's results
}

// AppendCall appends a call's header for xid (RFC 5531 section 9): the message
// type, RPC version 2, prog, vers and proc, then cred and verf as opaque_auths.
// The procedure's arguments follow.
func AppendCall(dst []byte, xid, prog, vers, proc uint32, cred, verf Auth) []byte {
	for _, w := range [...]uint32{xid, callType, RPCVersion, prog, vers, proc} {
		dst = binary.BigEndian.AppendUint32(dst, w)
	}
	dst = appendOpaque(binary.BigEndian.AppendUint32(dst, cred.Flavour), cred.Body)
	return appendOpaque(binary.BigEndian.AppendUint32(dst, verf.Flavour), verf.Body)
}

// ParseReply reads one record's reply (RFC 5531 section 9): an accepted one's
// verifier, of at most 400 bytes, its accept state, PROG_MISMATCH's versions
// and a success's results, every byte past the state; a denied one's
// RPC_MISMATCH versions or AUTH_ERROR's auth_stat. A message of another type
// is ErrNotReply. A reply_stat, accept_stat or reject_stat no RPC defines, a
// field past the record, or bytes left past a reply that names its every
// field, is an error, never a reply. The verifier's and the results' bytes are
// copies, so rec may be reused.
func ParseReply(rec []byte) (Reply, error) {
	r := reader{b: rec}
	short := false
	word := func() uint32 {
		v, ok := r.u32()
		short = short || !ok
		return v
	}

	rep := Reply{XID: word()}
	if typ := word(); !short && typ != replyType {
		return Reply{}, fmt.Errorf("nfs/wire: %w: message type %d", ErrNotReply, typ)
	}

	switch stat := word(); {
	case short:
	case stat == replyAccepted:
		fl, at, n, err := r.opaqueAuth()
		if err != nil {
			return Reply{}, err
		}
		rep.Verf = Auth{Flavour: fl, Body: append([]byte(nil), rec[at:at+n]...)}

		rep.Stat = word()
		switch {
		case short:
		case rep.Stat == AcceptProgMismatch:
			rep.Low, rep.High = word(), word()
		case rep.Stat == AcceptSuccess:
			rep.Body = append([]byte(nil), rec[r.off:]...)
			r.off = len(rec)
		case rep.Stat > AcceptSystemErr:
			return Reply{}, fmt.Errorf("nfs/wire: accept_stat %d, not one an accepted reply gives", rep.Stat)
		}
	case stat == replyDenied:
		rep.Denied = true
		switch rej := word(); {
		case short:
		case rej == rejectRPCMismatch:
			rep.Low, rep.High = word(), word()
		case rej == rejectAuthError:
			rep.Stat = word()
		default:
			return Reply{}, fmt.Errorf("nfs/wire: reject_stat %d, not one a denial gives", rej)
		}
	default:
		return Reply{}, fmt.Errorf("nfs/wire: reply_stat %d, not one a reply gives", stat)
	}

	if short {
		return Reply{}, fmt.Errorf("nfs/wire: %w: a reply cut short", errPastRecord)
	}
	if r.off != len(rec) {
		return Reply{}, fmt.Errorf("nfs/wire: %d bytes after a reply that names its every field", len(rec)-r.off)
	}
	return rep, nil
}
