package smb_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// shares is opensAlone, which lets every other open read, write and delete name.
func shares(name string) []byte {
	b := opensAlone(name)
	b[32] = 7 // FILE_SHARE_READ, FILE_SHARE_WRITE and FILE_SHARE_DELETE (MS-SMB2 2.2.13)
	return b
}

// inChain is a request of cmd behind the CREATE of its chain, on the tree and the open
// of that. body is its fixed part, whose FileId is at fileID.
func (c *client) inChain(cmd uint16, body []byte, fileID int) smbclient.Request {
	for i := range 16 {
		body[fileID+i] = 0xFF // the chain's (MS-SMB2 3.3.5.2.7.2)
	}
	r := c.related(cmd)
	r.Body, r.Tree = body, ^uint32(0)
	return r
}

// readsIn is a READ of n bytes at offset behind its chain's CREATE (MS-SMB2 2.2.19).
func (c *client) readsIn(offset uint64, n uint32) smbclient.Request {
	const fixed, perCredit = 48, 64 << 10
	b := make([]byte, fixed+1)
	binary.LittleEndian.PutUint16(b, fixed+1)
	binary.LittleEndian.PutUint32(b[4:], n)
	binary.LittleEndian.PutUint64(b[8:], offset)
	r := c.inChain(wire.CommandRead, b, 16)
	r.Charge = uint16((n + perCredit - 1) / perCredit)
	c.NextID += uint64(r.Charge) - 1 // the message IDs it spends beside its own
	return r
}

// writesIn is a WRITE of data at 0 behind its chain's CREATE (MS-SMB2 2.2.21).
func (c *client) writesIn(data []byte) smbclient.Request {
	const fixed = 48
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, fixed+1)
	binary.LittleEndian.PutUint16(b[2:], wire.HeaderLen+fixed)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(data)))
	return c.inChain(wire.CommandWrite, append(b, data...), 16)
}

// dataOf is what a READ's reply carries (MS-SMB2 2.2.20).
func dataOf(r reply) []byte {
	const at = 16
	if r.Status != 0 || len(r.Body) < at {
		return nil
	}
	return r.Body[at : at+int(binary.LittleEndian.Uint32(r.Body[4:]))]
}

// A client that signs and one that encrypts each read a file in one message, a CREATE
// with a READ and a CLOSE chained behind it, and find the same bytes the next time.
// Catches a reply signed or sealed over other bytes than the file's, a cipher run over
// the bytes the server keeps, and a chain that leaves its open behind, which keeps the
// file from its next.
func TestAFileIsReadInOneMessage(t *testing.T) {
	d, svc := withPassword(t)
	_, at := serve(t, d)
	want := bytes.Repeat([]byte("what the file holds. "), 1000)
	made, err := svc.Create(t.Context(), svc.Admin(), svc.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Write(t.Context(), svc.Admin(), vfs.Anonymous(made.Handle), 0, want, vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	for name, seal := range map[string]bool{"signed": false, "encrypted": true} {
		t.Run(name, func(t *testing.T) {
			c := adminOn(t, at)
			c.Seal = seal
			tree := c.connects(t, svc.Store.Share.Name)
			for i := range 2 {
				open := c.Request(cmdCreate, opensAlone("f")...)
				open.Tree = tree
				ends := make([]byte, 24)
				ends[0] = byte(len(ends))
				rs := c.chain(t, open, c.readsIn(0, 32<<10), c.inChain(wire.CommandClose, ends, 8))
				for j, r := range rs {
					if r.Status != 0 || r.Sealed != seal || !seal && !c.Signed(r) {
						t.Fatalf("message %d: member %d was answered %#x, sealed %t; want a protected success", i+1, j+1, r.Status, r.Sealed)
					}
				}
				if got := dataOf(rs[1]); !bytes.Equal(got, want) {
					t.Errorf("message %d read %d bytes, %.40q; want the file's %d, %.40q", i+1, len(got), got, len(want), want)
				}
			}
		})
	}
}

// Two READs of 8 MiB in one chain are each answered whole, in a record of its own,
// since one record may not carry both (RFC 22 §3.3). Catches the second cut to what
// the first leaves of a record, and a record past the cap, which a client drops with
// its connection.
func TestAChainOfTheLargestReads(t *testing.T) {
	const size, credits = 8 << 20, 300 // two READs of 128 credits each, the CREATE and the CLOSE
	d, svc := withPassword(t)
	d.Budgets.Reply = resources.NewWaitBudget("reply", 4*size) // a READ is cut to the largest reply its pool holds
	_, at := serve(t, d)
	made, err := svc.Create(t.Context(), svc.Admin(), svc.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAttr(t.Context(), svc.Admin(), vfs.Target{H: made.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(2 * size)}); err != nil {
		t.Fatal(err)
	}
	c := adminOn(t, at)
	tree := c.connects(t, svc.Store.Share.Name)
	c.asksFor(t, credits)
	open := c.Request(cmdCreate, shares("f")...)
	open.Tree = tree
	ends := make([]byte, 24)
	binary.LittleEndian.PutUint16(ends, uint16(len(ends)))
	rs := c.chain(t, open, c.readsIn(0, size), c.readsIn(size, size), c.inChain(wire.CommandClose, ends, 8))
	for i, r := range rs[1:3] {
		if got := dataOf(r); r.Status != 0 || !c.Signed(r) || len(got) != size {
			t.Errorf("READ %d was answered %#x with %d bytes, signed %t; want its %d", i+1, r.Status, len(got), c.Signed(r), size)
		}
	}
	if r := rs[3]; r.Status != 0 {
		t.Errorf("the CLOSE was answered %#x, want a success", r.Status)
	}
	// The store keeps every byte of a file in memory until it is removed, which the leak
	// check would count.
	if _, err := svc.Unlink(t.Context(), svc.Admin(), vfs.Target{H: svc.Store.Root}, []byte("f")); err != nil {
		t.Fatal(err)
	}
}

// asksFor has the server grant c n credits.
func (c *client) asksFor(t *testing.T, n uint16) {
	t.Helper()
	q := c.Request(cmdEcho, empty...)
	q.Credits = n
	send(t, c.Client, c.Encode(q))
	if rs := recv(t, c.Client); len(rs) != 1 || rs[0].Credits != n {
		t.Fatalf("an ECHO that asks for %d credits was answered %+v", n, rs)
	}
}

// A WRITE the service is slow to take writes the bytes its client sent, whatever the
// server receives meanwhile. Catches a request's buffer given back before its final
// answer, for the next request to fill, or the race detector's poison.
func TestASlowWriteKeepsItsBytes(t *testing.T) {
	const wantsToWrite, echoes = 2, 64 // FILE_WRITE_DATA; enough to draw every buffer kept
	d, svc := withPassword(t)
	faults := vfstest.Faults(svc)
	d.VFS = faults
	_, at := serve(t, d)
	made, err := svc.Create(t.Context(), svc.Admin(), svc.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatal(err)
	}
	c, other := adminOn(t, at), adminOn(t, at)
	tree := c.connects(t, svc.Store.Share.Name)
	open := c.Request(cmdCreate, shares("f")...)
	open.Tree = tree
	binary.LittleEndian.PutUint32(open.Body[24:], wantsToWrite)
	want := bytes.Repeat([]byte("slow "), 100)

	held := faults.Hold(vfs.OpWrite)
	t.Cleanup(held.Release)
	send(t, c.Client, c.Encode(open, c.writesIn(want)))
	<-held.Reached()
	for range echoes {
		other.echoes(t, other.Signer)
	}
	held.Release()

	var rs []reply
	for len(rs) < 2 {
		rs = append(rs, recv(t, c.Client)...)
	}
	for i, r := range rs {
		if r.Status != 0 {
			t.Errorf("member %d was answered %#x, want a success", i+1, r.Status)
		}
	}
	got := make([]byte, len(want)+1)
	rd, err := svc.Read(t.Context(), svc.Admin(), vfs.Anonymous(made.Handle), 0, got)
	if err != nil || !bytes.Equal(got[:rd.N], want) {
		t.Errorf("the file holds %d bytes, %.40q, %v; want the %d sent, %.40q", rd.N, got[:rd.N], err, len(want), want)
	}
}
