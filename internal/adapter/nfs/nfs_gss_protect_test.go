package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// procRead is the test rows' READ, NFSv3's procedure 6, and maxRead the
// transfer size, the data a READ answers at most.
const (
	procRead = 6
	maxRead  = 1 << 20
)

// readCount is a READ's arguments here: how many bytes to answer.
type readCount struct{ n uint32 }

func (a *readCount) DecodeWire(b []byte, _ core.Version) (int, error) {
	if len(b) < 4 {
		return 0, fmt.Errorf("a READ's count in %d bytes", len(b))
	}
	a.n = min(binary.BigEndian.Uint32(b), maxRead)
	return 4, nil
}

// readData is a READ's result here: its NFS3_OK's count, then n bytes of
// readByte, written into the reply as READ's encoder writes data it holds.
type readData struct{ n uint32 }

const readByte = 0xd7

func (x *readData) EncodeWire(_ core.Version, out *resources.Buf) error {
	out.B = binary.BigEndian.AppendUint32(out.B, x.n)
	for range x.n {
		out.B = append(out.B, readByte)
	}
	return nil
}
func (*readData) MaxWire(core.Version) int { return 4 + maxRead }
func (x *readData) IsZero() bool           { return false }

// mount is MOUNT's table with the test rows' MNT, procedure 1, which records
// the call its handler receives and answers MNT3_OK with no body.
func (g *gssRows) mount(old *core.OpTable) *core.OpTable {
	mnt := core.Row[void, void](1, "mnt", core.NeedsNothing,
		func(_ context.Context, r *core.Request, _ void) (void, error) {
			g.record(r.Call)
			return void{}, nil
		})
	mnt.Versions = core.Range{First: 3, Last: 3}
	tab := core.NewOpTable(old.Errors, false, mnt)
	tab.Protocol = "mount"
	return tab
}

// The Kerberos levels: each one's RPCSEC_GSS service and the protection the
// call's Identity carries.
var gssLevels = []struct {
	name string
	svc  uint32
	prot vfs.Protection
}{
	{"krb5", nfsclient.GSSSvcNone, vfs.ProtectionNone},
	{"krb5i", nfsclient.GSSSvcIntegrity, vfs.ProtectionIntegrity},
	{"krb5p", nfsclient.GSSSvcPrivacy, vfs.ProtectionPrivacy},
}

// At each of krb5, krb5i and krb5p, a MOUNT MNT, an NFSv3 GETATTR and
// CREATE, and an NFSv4.0 COMPOUND reach the server under one context: each
// NFSv3 and MOUNT call reaches its handler with the level's protection and
// the context's principal, every reply verifies and opens at the client, the
// CREATE makes its file, and the COMPOUND's reply echoes its tag. Catches a
// program or a COMPOUND the stage leaves unwrapped or unprotected, and a
// protection dropped between the stage and the handler.
func TestEachProgramAtEachKerberosLevel(t *testing.T) {
	for _, lv := range gssLevels {
		t.Run(lv.name, func(t *testing.T) {
			f := newGSSFixture(t, 1<<20)
			s := f.serve(t)
			c := client(t, s.addr)
			g := f.setUp(t, c, "admin")
			f.svc.Reset()

			mnt := nfsclient.Call{Prog: progMount, Vers: 3, Proc: 1, Args: []byte{0, 0, 0, 1, '/', 0, 0, 0}}
			rep, err := c.DoGSS(within(t), g, lv.svc, mnt)
			served(t, "MNT", rep, err)
			rep, err = c.DoGSS(within(t), g, lv.svc, getattr)
			served(t, "GETATTR", rep, err)
			rep, err = c.DoGSS(within(t), g, lv.svc, create("at-"+lv.name))
			if n := ran(t, "CREATE", rep, err); n != 1 {
				t.Errorf("CREATE answered run %d, want 1", n)
			}
			for i, call := range s.rows.take() {
				id := call.Identity
				if id.Proof != vfs.ProofTicket || id.Protection != lv.prot || id.Evidence.Principal != f.svc.Store.Admin.Principal {
					t.Errorf("call %d reached its handler as proof %v, protection %v, principal %v; want a ticket at %v as %v",
						i, id.Proof, id.Protection, id.Evidence.Principal, lv.prot, f.svc.Store.Admin.Principal)
				}
			}
			if ops := f.svc.Ops(); len(ops) != 1 {
				t.Errorf("the calls reached the service with %v, want the one Create", ops)
			}

			tag := []byte("tag-" + lv.name)
			args := append(binary.BigEndian.AppendUint32(nil, uint32(len(tag))), tag...)
			args = append(args, make([]byte, (4-len(tag)%4)%4)...)
			args = append(args, 0, 0, 0, 0, 0, 0, 0, 0) // minor 0, no operations
			rep, err = c.DoGSS(within(t), g, lv.svc, nfsclient.Call{Prog: progNFS, Vers: 4, Proc: 1, Args: args})
			served(t, "an NFSv4.0 COMPOUND", rep, err)
			want := append(append([]byte{0, 0, 0, 0}, args[:len(args)-8]...), 0, 0, 0, 0)
			if !bytes.Equal(rep.Body, want) {
				t.Errorf("the COMPOUND's reply opens to %x, want NFS4_OK, its tag and no results, %x", rep.Body, want)
			}
			f.destroy(t, c, g)
		})
	}
}

// A READ of the transfer size at krb5i and krb5p is answered whole, its
// wrapped reply inside the reservation ReplyLen made, and opens at the
// client to every byte. Catches a reservation short of the wrapped reply,
// which fails Wrap and closes the connection.
func TestALargestReadAtEachProtectedLevel(t *testing.T) {
	for _, lv := range gssLevels[1:] {
		t.Run(lv.name, func(t *testing.T) {
			f := newGSSFixture(t, 1<<20)
			s := f.serve(t)
			c := client(t, s.addr)
			g := f.setUp(t, c, "admin")
			rep, err := c.DoGSS(within(t), g, lv.svc, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procRead, Args: binary.BigEndian.AppendUint32(nil, maxRead)})
			served(t, "a READ of the transfer size", rep, err)
			if len(rep.Body) != 8+maxRead || binary.BigEndian.Uint32(rep.Body[4:]) != maxRead || !allByte(rep.Body[8:], readByte) {
				t.Errorf("the READ opens to %d bytes, want NFS3_OK, the count %d and as many bytes %#x", len(rep.Body), maxRead, readByte)
			}
			s.rows.take()
			f.destroy(t, c, g)
		})
	}
}

// allByte reports whether every byte of b is v.
func allByte(b []byte, v byte) bool {
	for _, x := range b {
		if x != v {
			return false
		}
	}
	return true
}

// A krb5p CREATE whose connection closes before the client opens its reply
// is retransmitted on a new connection under a new sequence number: the
// service runs it once, and the retransmission's reply, served from the
// duplicate-request cache, verifies and unseals under the new sequence
// number to the first reply's results. Catches a sealed reply cached and sealed again, or one
// answered under the first send's sequence number.
func TestAKrb5pRetransmissionIsSealedAfresh(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	g := f.setUp(t, c, "admin")
	f.svc.Reset()
	xid := uint32(0x7300)
	call := create("sealed")
	call.XID = &xid

	lost := client(t, s.addr)
	if err := lost.Send(g.Encode(call, nfsclient.GSSData, nfsclient.GSSSvcPrivacy, g.NextSeq())); err != nil {
		t.Fatal(err)
	}
	// The reply's record read, never opened, is the sign it was cached: the
	// cache keeps its copy before the stage wraps the reply.
	if _, err := lost.Read(within(t)); err != nil {
		t.Fatal(err)
	}
	_ = lost.Close()

	next := client(t, s.addr)
	rep, err := next.DoGSS(within(t), g, nfsclient.GSSSvcPrivacy, call)
	if n := ran(t, "the retransmission on a new connection", rep, err); n != 1 {
		t.Errorf("the retransmission answered run %d, want the first reply's 1", n)
	}
	if ops := f.svc.Ops(); len(ops) != 1 {
		t.Errorf("the retransmission reached the service with %v, want the one Create", ops)
	}
	s.rows.take()
	f.destroy(t, next, g)
}
