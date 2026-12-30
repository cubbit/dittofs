package smb_test

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The access a CREATE asks (MS-SMB2 2.2.13.1.1).
const readData, writeData = 0x1, 0x2

// creates is the body of a CREATE that opens name for access and asks a lease with the
// context data.
func creates(name string, access uint32, data []byte) []byte {
	return createsAt(name, access, oplockLease, "RqLs", data)
}

// createsAt is the body of a CREATE that opens name for access, denying nobody
// anything, and asks the oplock level and the one context tag with data (MS-SMB2 2.2.13).
func createsAt(name string, access uint32, level byte, tag string, data []byte) []byte {
	const (
		header, fixed      = 64, 56
		nameAt             = header + fixed
		contextHead, tagAt = 16, 16 // of a context, whose data starts at a multiple of 8
	)
	b := make([]byte, fixed)
	le := binary.LittleEndian
	le.PutUint16(b, fixed+1)
	b[3] = level
	le.PutUint32(b[4:], 2) // impersonation
	le.PutUint32(b[24:], access)
	le.PutUint32(b[32:], 7) // shared for reading, writing and deleting
	le.PutUint32(b[36:], 1) // FILE_OPEN
	path := utf16.Encode([]rune(name))
	le.PutUint16(b[44:], nameAt)
	le.PutUint16(b[46:], uint16(2*len(path)))
	for _, u := range path {
		b = le.AppendUint16(b, u)
	}
	for len(b)%8 != 0 {
		b = append(b, 0)
	}
	le.PutUint32(b[48:], uint32(header+len(b)))
	le.PutUint32(b[52:], uint32(contextHead+8+len(data)))
	b = le.AppendUint32(b, 0) // Next
	for _, v := range []uint16{tagAt, 4, 0, contextHead + 8} {
		b = le.AppendUint16(b, v)
	}
	b = le.AppendUint32(b, uint32(len(data)))
	b = append(append(b, tag...), 0, 0, 0, 0)
	return append(b, data...)
}

// leases opens the file f on tree for access with the lease key, asking state, in the
// second version with the epoch 5 or in the first, and returns the state granted.
func (c *client) leases(t *testing.T, tree, access uint32, state byte, v2 bool) byte {
	t.Helper()
	data := append(key[:], state, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	if v2 {
		data = append(append(data, make([]byte, 16)...), 5, 0, 0, 0)
	}
	return grantedLease(t, c.asks(t, cmdCreate, tree, creates("f", access, data)), key)
}

// grantedLease is the state of the lease key that r, a CREATE's reply, grants.
func grantedLease(t *testing.T, r reply, key vfs.LeaseKey) byte {
	t.Helper()
	if r.Status != 0 || r.Body[2] != oplockLease {
		t.Fatalf("a CREATE that asks a lease was answered %+v, want a success with one", r)
	}
	const header, contextsAt, dataAt = 64, 80, 24 // CreateContextsOffset's place, and the data's in the one context
	got := r.Body[binary.LittleEndian.Uint32(r.Body[contextsAt:])-header+dataAt:]
	if string(got[:len(key)]) != string(key[:]) {
		t.Fatalf("the lease answered is of the key % x, want % x", got[:len(key)], key)
	}
	return got[len(key)]
}

// A second user on the connection of a lease's holder joins the lease, and a user of
// another connection who sends the same ClientGuid and key opens the file and caches
// nothing (RFC 22 §4.4). Catches the users of one machine breaking each other's
// caching, and a stranger let into a lease whose key it saw on the wire.
func TestALeaseIsOfItsConnectionsUsers(t *testing.T) {
	const rh = leaseRead | leaseHandle
	l := lend(t)
	l.svc.OpenToEveryone(t)
	file(t, l.svc)
	alice := adaptertest.OtherUser(t, l.svc).Identity.Evidence.Principal
	asAlice := func(e *vfs.Evidence) { e.Principal = alice }
	share := l.svc.Store.Share.Name

	c := adminOn(t, l.at)
	if got := c.leases(t, c.connects(t, share), readData, rh, true); got != rh {
		t.Fatalf("the first user is granted %#x, want %#x", got, rh)
	}
	stranger := adminOn(t, l.at)
	stranger.proves(t, l.sessions, asAlice)
	if got := stranger.leases(t, stranger.connects(t, share), readData, rh, true); got != 0 {
		t.Errorf("a user of another connection is granted %#x, want nothing", got)
	}
	c.again()
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Fatalf("the second sign-in was answered %+v", r)
	}
	c.proves(t, l.sessions, asAlice)
	if got := c.leases(t, c.connects(t, share), readData, rh, true); got != rh {
		t.Errorf("the second user of the connection is granted %#x, want %#x, by the lease of the first", got, rh)
	}
}
