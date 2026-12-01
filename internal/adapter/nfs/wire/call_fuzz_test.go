package wire_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// rfcReply decodes rpc_msg as a reply by hand from RFC 5531 section 9, its
// XDR read top-down, one field after another, by offset:
//
//	struct rpc_msg { unsigned int xid; union switch (msg_type mtype) { case REPLY: reply_body rbody; ... } };
//	union reply_body switch (reply_stat stat) { case MSG_ACCEPTED: accepted_reply; case MSG_DENIED: rejected_reply; };
//	struct accepted_reply { opaque_auth verf; union switch (accept_stat stat) {
//	    case SUCCESS: opaque results[0]; case PROG_MISMATCH: struct { unsigned int low; unsigned int high; };
//	    default: void; } };
//	union rejected_reply switch (reject_stat stat) { case RPC_MISMATCH: struct { low; high; }; case AUTH_ERROR: auth_stat; };
//	struct opaque_auth { auth_flavor flavor; opaque body<400>; };
//
// accept_stat is an enum of SUCCESS to SYSTEM_ERR, 0 to 5, so its default arm
// covers 1, 3, 4 and 5; a value outside the enum, as one outside reply_stat's
// or reject_stat's, is no reply. auth_stat is read as it is: RPCSEC_GSS and
// its successors extend that enum. A success's results are every byte left,
// whose layout is the procedure's; any other reply ends where its last field
// does. It reports not a reply, rather than an error, for a message of
// another type.
func rfcReply(b []byte) (rep wire.Reply, notReply, ok bool) {
	at := 0
	word := func() (uint32, bool) {
		if len(b)-at < 4 {
			return 0, false
		}
		w := binary.BigEndian.Uint32(b[at : at+4])
		at += 4
		return w, true
	}
	pair := func() (lo, hi uint32, ok bool) {
		lo, ok1 := word()
		hi, ok2 := word()
		return lo, hi, ok1 && ok2
	}

	xid, ok1 := word()
	mtype, ok2 := word()
	if !ok1 || !ok2 {
		return wire.Reply{}, false, false
	}
	if mtype != 1 { // REPLY
		return wire.Reply{}, true, false
	}
	rep.XID = xid
	stat, ok := word()
	if !ok {
		return wire.Reply{}, false, false
	}
	switch stat {
	case 0: // MSG_ACCEPTED
		flavor, ok1 := word()
		n, ok2 := word()
		if !ok1 || !ok2 || n > 400 || uint64(len(b)-at) < uint64(n+3)/4*4 {
			return wire.Reply{}, false, false
		}
		rep.Verf = wire.Auth{Flavour: flavor}
		if n > 0 {
			rep.Verf.Body = bytes.Clone(b[at : at+int(n)])
		}
		at += int(n+3) / 4 * 4
		if rep.Stat, ok = word(); !ok {
			return wire.Reply{}, false, false
		}
		switch rep.Stat {
		case 0: // SUCCESS
			if at < len(b) {
				rep.Body = bytes.Clone(b[at:])
			}
			at = len(b)
		case 2: // PROG_MISMATCH
			if rep.Low, rep.High, ok = pair(); !ok {
				return wire.Reply{}, false, false
			}
		case 1, 3, 4, 5: // PROG_UNAVAIL, PROC_UNAVAIL, GARBAGE_ARGS, SYSTEM_ERR: void
		default:
			return wire.Reply{}, false, false
		}
	case 1: // MSG_DENIED
		rep.Denied = true
		rej, ok := word()
		if !ok {
			return wire.Reply{}, false, false
		}
		switch rej {
		case 0: // RPC_MISMATCH
			if rep.Low, rep.High, ok = pair(); !ok {
				return wire.Reply{}, false, false
			}
		case 1: // AUTH_ERROR
			if rep.Stat, ok = word(); !ok {
				return wire.Reply{}, false, false
			}
		default:
			return wire.Reply{}, false, false
		}
	default:
		return wire.Reply{}, false, false
	}
	return rep, false, at == len(b)
}

// FuzzParseReply holds ParseReply to rfcReply, a second decoder written from
// RFC 5531 section 9: no panic; both accept the same records and read the same
// fields from them; a message of another type is ErrNotReply; and what a reply
// holds lies inside its record, its verifier at most 400 bytes. Seeded with
// every golden reply and call, and a verifier at 400 bytes and one past it.
func FuzzParseReply(f *testing.F) {
	files, err := filepath.Glob("testdata/golden/*.hex")
	if err != nil || len(files) == 0 {
		f.Fatalf("no golden file found: %v", err)
	}
	for _, path := range files {
		name := filepath.Base(path)
		if strings.Contains(name, "reply") || strings.Contains(name, "call") ||
			strings.HasPrefix(name, "accept-") || strings.HasPrefix(name, "deny-") {
			f.Add(readGoldenFile(f, path))
		}
	}
	verf := func(n int) []byte {
		b := binary.BigEndian.AppendUint32(nil, 7) // xid
		b = binary.BigEndian.AppendUint32(b, 1)    // REPLY
		b = binary.BigEndian.AppendUint32(b, 0)    // MSG_ACCEPTED
		b = binary.BigEndian.AppendUint32(b, 6)    // RPCSEC_GSS
		b = binary.BigEndian.AppendUint32(b, uint32(n))
		b = append(b, make([]byte, roundTo4(n))...) // the body, padded
		return binary.BigEndian.AppendUint32(b, 0)  // SUCCESS, no results
	}
	f.Add(verf(400))
	f.Add(verf(401))

	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := wire.ParseReply(b)
		want, notReply, ok := rfcReply(b)
		if notReply != errors.Is(err, wire.ErrNotReply) {
			t.Fatalf("%x: ParseReply's error is %v; RFC 5531 reads a message other than a reply: %v", b, err, notReply)
		}
		if (err == nil) != ok {
			t.Fatalf("%x: ParseReply read %+v (%v), RFC 5531 reads %+v (accepted %v)", b, got, err, want, ok)
		}
		if err != nil {
			return
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%x: ParseReply read %+v, RFC 5531 reads %+v", b, got, want)
		}
		if len(got.Verf.Body) > 400 || len(got.Verf.Body)+len(got.Body) > len(b) {
			t.Fatalf("%x: a verifier of %d bytes and results of %d, from a record of %d", b, len(got.Verf.Body), len(got.Body), len(b))
		}
	})
}
