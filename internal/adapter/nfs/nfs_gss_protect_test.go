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

// procRead is the test rows' READ, NFSv3's procedure 6.
const procRead = 6

// readCount is a READ's arguments here: how many bytes to answer.
type readCount struct{ n uint32 }

func (a *readCount) DecodeWire(b []byte, _ core.Version) (int, error) {
	if len(b) < 4 {
		return 0, fmt.Errorf("a READ's count in %d bytes", len(b))
	}
	a.n = binary.BigEndian.Uint32(b)
	return 4, nil
}

// readBound clamps a READ's count to the room its reply has, as a READ row
// does: what the record cap leaves past ReplyLen, less the count's own word.
// A READ of any larger count then fills its reservation to the byte.
func readBound(_ *core.Request, a *readCount, room int) (int, bool) {
	if room < 5 {
		return 0, false
	}
	a.n = min(a.n, uint32(room-4))
	return 4 + int(a.n), true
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
func (x *readData) MaxWire(core.Version) int { return 4 + int(x.n) }
func (x *readData) IsZero() bool             { return false }

// procLentRead is the test rows' READ that lends its data, at NFSv3's
// procedure 7, which no other test row takes.
const procLentRead = 7

// lentBound is readBound for a READ whose data is padded to four: the count
// clamped to a multiple of four that the room holds, so a READ of any larger
// count fills its reservation to the byte, and the reply's size the count's
// word and the padded data.
func lentBound(_ *core.Request, a *readCount, room int) (int, bool) {
	if room < 8 {
		return 0, false
	}
	a.n = min(a.n, uint32(room-4)&^3)
	return 4 + int(a.n+3)&^3, true
}

// lentData is readData lent to the reply as NFSv3's READ lends its data: the
// count, then n bytes of readByte in a buffer of their own Attach joins to
// the reply, never copied in, then their padding to four.
type lentData struct{ n uint32 }

func (x *lentData) EncodeWire(_ core.Version, out *resources.Buf) error {
	out.B = binary.BigEndian.AppendUint32(out.B, x.n)
	out.Attach(&resources.Buf{B: bytes.Repeat([]byte{readByte}, int(x.n))})
	for i := x.n; i%4 != 0; i++ {
		out.B = append(out.B, 0)
	}
	return nil
}
func (x *lentData) MaxWire(core.Version) int { return 4 + int(x.n+3)&^3 }
func (x *lentData) IsZero() bool             { return false }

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

// A READ as large as the record holds at krb5i and krb5p, its count clamped
// to the room ReplyLen leaves so the clear reply fills its reservation, is
// answered whole: the wrapped reply fits that reservation, and opens at the
// client to every byte. Catches a reservation short of the wrapped reply,
// which fails Wrap and closes the connection.
func TestALargestReadAtEachProtectedLevel(t *testing.T) {
	for _, lv := range gssLevels[1:] {
		t.Run(lv.name, func(t *testing.T) {
			f := newGSSFixture(t, 1<<20)
			s := f.serve(t)
			c := client(t, s.addr)
			g := f.setUp(t, c, "admin")
			rep, err := c.DoGSS(within(t), g, lv.svc, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procRead, Args: binary.BigEndian.AppendUint32(nil, 2<<20)})
			served(t, "a READ as large as the record holds", rep, err)
			if len(rep.Body) < 8 {
				t.Fatalf("the READ opens to %x, want NFS3_OK and a count", rep.Body)
			}
			n := binary.BigEndian.Uint32(rep.Body[4:])
			if n < 1<<20 || len(rep.Body) != 8+int(n) || !allByte(rep.Body[8:], readByte) {
				t.Errorf("the READ opens to %d bytes counting %d, want NFS3_OK, a count of at least 1 MiB and as many bytes %#x", len(rep.Body), n, readByte)
			}
			s.rows.take()
			f.destroy(t, c, g)
		})
	}
}

// A READ whose data is lent to its reply as a segment of its own is
// answered at krb5, krb5i and krb5p: a short one whose data the tail pads to
// four, and one as large as the record holds, its count clamped so the clear
// reply fills its reservation to the byte. Each reply verifies and opens at
// the client to the count and every byte of the data. Catches a segmented
// reply refused, its header signed in a part that is not its first, its
// checksum or seal over the first part alone, and a reservation short of
// the sealed reply once the data is joined to it.
func TestALentReadAtEachKerberosLevel(t *testing.T) {
	for _, lv := range gssLevels {
		t.Run(lv.name, func(t *testing.T) {
			f := newGSSFixture(t, 1<<20)
			s := f.serve(t)
			c := client(t, s.addr)
			g := f.setUp(t, c, "admin")
			for _, count := range []uint32{5, 2 << 20} {
				rep, err := c.DoGSS(within(t), g, lv.svc, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procLentRead, Args: binary.BigEndian.AppendUint32(nil, count)})
				served(t, fmt.Sprintf("a lent READ of %d bytes", count), rep, err)
				if len(rep.Body) < 8 {
					t.Fatalf("the lent READ of %d bytes opens to %x, want NFS3_OK and a count", count, rep.Body)
				}
				n := binary.BigEndian.Uint32(rep.Body[4:])
				want := min(count, 1<<20)
				if n < want || len(rep.Body) != 8+int(n+3)&^3 || !allByte(rep.Body[8:8+n], readByte) || !allByte(rep.Body[8+n:], 0) {
					t.Errorf("the lent READ of %d bytes opens to %d bytes counting %d, want NFS3_OK, a count of at least %d, as many bytes %#x and their padding", count, len(rep.Body), n, want, readByte)
				}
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
