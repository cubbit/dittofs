package nfs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The NFSv4 operation codes and statuses the tests below send and read (RFC
// 7530 sections 13 and 16, RFC 8881 section 15.1).
const (
	codeGetFH        = 10
	codePutFH        = 22
	codeRead         = 25
	nfs4ErrResource  = 10018
	nfs4ErrRepTooBig = 10066
)

// compoundOf is a COMPOUND call of minor version minor, its tag empty,
// holding the members, each its operation code and arguments.
func compoundOf(xid, minor uint32, members ...[]byte) []byte {
	args := words(0, minor, uint32(len(members)))
	for _, m := range members {
		args = append(args, m...)
	}
	return call(xid, progNFS, 4, 1, none, args...)
}

// readOf is a READ of count bytes from off under the anonymous stateid.
func readOf(off uint64, count uint32) []byte {
	b := append(words(codeRead), make([]byte, 16)...)
	return append(b, words(uint32(off>>32), uint32(off), count)...)
}

// putFH is a PUTFH of h.
func putFH(h vfs.Handle) []byte {
	return append(words(codePutFH), opaque(h)...)
}

// Over loopback, through core, a COMPOUND of PUTFH, READ and GETFH is
// answered NFS4_OK with its three results: the READ's data, lent to the reply
// as a segment of its own, goes out in the one record after the COMPOUND's
// head, which the runner rewrites in the reply's first part with the final
// status and count, and the GETFH's handle follows it (RFC 20 section 5.3).
func TestAReadsDataGoesOutBetweenItsCompoundsResults(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	mem.OpenToEveryone(t)
	made, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(made.Handle), 0, []byte("hello"), vfs.FileSync); err != nil {
		t.Fatal(err)
	}
	c := dial(t, serve(t, d, nfsSettings(only4)))
	got := ask(t, c, compoundOf(1, 0, putFH(made.Handle), readOf(0, 64), words(codeGetFH)))
	want := append(accepted(1, 0, 0, 0, 3, codePutFH, 0, codeRead, 0, 1), opaque([]byte("hello"))...)
	want = append(append(want, words(codeGetFH, 0)...), opaque(made.Handle)...)
	if !bytes.Equal(got, want) {
		t.Errorf("PUTFH, READ, GETFH answered\n%x\nwant\n%x", got, want)
	}
}

// The reply bound counts each member's result head: over NFSv4.0, a COMPOUND
// of PUTFH, two READs of 1 MiB and 30 GETFHs, whose members' bounds sum within
// the record cap once the first READ is lowered to 76 bytes, has its 33 result
// heads, 264 bytes, leave that READ no byte, so it is refused whole before any
// member runs: NFS4ERR_RESOURCE, with no results, one refusal counted; and the
// connection serves the next COMPOUND (RFC 20 sections 4.3 and 4.7, RFC 21
// section 2.3). The same COMPOUND over NFSv4.1 is refused first, whole
// NFS4ERR_OP_NOT_IN_SESSION, for beginning without a SEQUENCE (RFC 8881
// section 18.46.3).
func TestTheReplyBoundCountsEachMembersResultHead(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	root := mem.Store.Root
	c := dial(t, serve(t, d, nfsSettings(only4)))
	members := [][]byte{putFH(root), readOf(0, 1<<20), readOf(1<<20, 1<<20)}
	for range 30 {
		members = append(members, words(codeGetFH))
	}
	for _, tc := range []struct {
		minor, status uint32
	}{{0, nfs4ErrResource}, {1, wire.NFS4ErrOpNotInSession}} {
		before := recorded(t, d.Metrics, "adapter_refusals_total", "nfs4")
		xid := 10 + tc.minor
		if got, want := ask(t, c, compoundOf(xid, tc.minor, members...)), accepted(xid, 0, tc.status, 0, 0); !bytes.Equal(got, want) {
			t.Errorf("minor %d: answered %x, want %x", tc.minor, got, want)
		}
		if got := recorded(t, d.Metrics, "adapter_refusals_total", "nfs4") - before; got != 1 {
			t.Errorf("minor %d: %v refusals counted, want the one", tc.minor, got)
		}
	}
	got := ask(t, c, compoundOf(20, 0, putFH(root), words(codeGetFH)))
	if want := append(accepted(20, 0, 0, 0, 2, codePutFH, 0, codeGetFH, 0), opaque(root)...); !bytes.Equal(got, want) {
		t.Errorf("the next COMPOUND answered %x, want %x", got, want)
	}
}

// A 1 MiB NFSv3 READ under a reply pool too small for a 1 MiB reply is
// answered a short read: NFS3_OK, eof false and fewer bytes than the file
// holds past the offset, each the file's own; a second READ from where the
// first ended reads the rest, eof true. Catches a READ whose count is cut to
// the record cap alone, whose reply the pool then refuses as too large,
// answered NFS3ERR_IO.
func TestAReadPastTheReplyPoolIsShort(t *testing.T) {
	const (
		replyPool = 512 << 10 // under what a reply of 1 MiB is charged
		fileSize  = 96 << 10  // past what one reply of the pool holds, within two
		readCount = 1 << 20   // the client's rsize
		procRead3 = 6         // NFSv3's READ, RFC 1813 section 3.3.6
	)
	d := leakChecked(t)
	d.Budgets.Reply = resources.NewWaitBudget("reply", replyPool)
	mem := d.VFS.(*memory.Service)
	addr := serve(t, d, nfsSettings(allVersions)).Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]
	exportAs(t, mem, "none", "none", "sys")
	file, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, fileSize)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(file.Handle), 0, data, vfs.Unstable); err != nil {
		t.Fatal(err)
	}
	c := client(t, addr)
	read := func(what string, off uint32) read3OK {
		t.Helper()
		args := append(opaque(file.Handle), words(0, off, readCount)...)
		rep, err := c.Do(within(t), nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procRead3, Cred: nfsclient.AuthSys(100, 100), Args: args})
		if err != nil || rep.Denied || rep.Stat != 0 || len(rep.Body) < 4 {
			t.Fatalf("%s = %+v, %v; want an accepted READ reply", what, rep, err)
		}
		if st := binary.BigEndian.Uint32(rep.Body); st != 0 {
			t.Fatalf("%s: status %d, want NFS3_OK", what, st)
		}
		var r read3Reply
		decodeAll(t, &r, rep.Body)
		return r.OK
	}

	first := read("a 1 MiB READ from 0", 0)
	if first.Count == 0 || first.Count >= fileSize || first.EOF || !bytes.Equal(first.Data, data[:first.Count]) {
		t.Fatalf("a 1 MiB READ from 0 answered %d bytes, eof %v; want a short read of fewer than %d of the file's bytes, eof false", first.Count, first.EOF, fileSize)
	}
	rest := read("a 1 MiB READ from where the first ended", first.Count)
	if int(first.Count+rest.Count) != fileSize || !rest.EOF || !bytes.Equal(rest.Data, data[first.Count:]) {
		t.Errorf("a READ from %d answered %d bytes, eof %v; want the %d bytes left, eof true", first.Count, rest.Count, rest.EOF, fileSize-int(first.Count))
	}
}
