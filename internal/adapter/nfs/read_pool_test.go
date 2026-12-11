package nfs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// READ's data buffers come from the handlers' read pool and go back to it,
// each only once nothing still sends or keeps its bytes. Over loopback an
// NFSv4.1 COMPOUND of SEQUENCE, asking its reply cached, PUTFH and READ of
// file A answers A's bytes; NFSv3 READs of file B, whose bytes differ, then
// draw the pool's buffers and the reply pool's again; the COMPOUND's
// retransmission is answered the reply it was first answered, A's bytes; and
// an NFSv3 READ of a directory, refused after its buffer was drawn, leaves
// nothing reserved; and once the server stops, the read pool holds no
// reservation. Catches a data buffer returned to its pool before its reply
// went out, deterministically only under the race detector, which sends it
// poisoned, and otherwise only when a READ of B reuses it first; a slot that
// keeps its reply by reference to a buffer that went back to its pool,
// answered another reply's bytes or the poison; and a buffer whose handler's
// reference is never released, on success or on a refusal, left reserved.
func TestAReadsPooledBufferIsReusedOnlyOnceNothingHoldsIt(t *testing.T) {
	const (
		size      = 1 << 10 // within the session's cached reply of 4 KiB
		readsOfB  = 8       // enough to draw a released buffer back out of its pool
		procRead3 = 6       // NFSv3's READ, RFC 1813 section 3.3.6
		eofTrue   = 1
		tail      = 16 // the bytes of a reply's end a failure prints
		xdrStatus = 4  // nfsstat3, the reply's first word
	)
	d := leakChecked(t)
	reads := resources.NewWaitBudget("read", 8<<20)
	// Registered before the server's Stop, so it runs after the Stop's join.
	t.Cleanup(func() {
		if n := reads.Reserved(); n != 0 {
			t.Errorf("the read pool holds %d bytes once the server stopped, want 0", n)
		}
	})
	h := handlers(d)
	h.Reads = resources.NewBufPool(reads)
	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)

	mem := d.VFS.(*memory.Service)
	exportAs(t, mem, "none", "none", "sys")
	file := func(name string, seed byte) (vfs.Handle, []byte) {
		t.Helper()
		made, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
		if err != nil {
			t.Fatal(err)
		}
		data := make([]byte, size)
		for i := range data {
			data[i] = seed + byte(i)
		}
		if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(made.Handle), 0, data, vfs.FileSync); err != nil {
			t.Fatal(err)
		}
		return made.Handle, data
	}
	fileA, dataA := file("a", 'a')
	fileB, dataB := file("b", 'B')

	c := client(t, serving(t, srv))
	sess := open(t, c, h.Sessions, plainUID)
	readA := nfsclient.Call{Prog: progNFS, Vers: 4, Proc: procCompound, Cred: nfsclient.AuthSys(plainUID, plainUID)}
	readA.Args = append(words(0, 1, 3, opSequence), sess.ID[:]...)
	readA.Args = append(readA.Args, words(1, 0, 0, 1)...) // sequence ID 1, slot 0, highest slot 0, cached
	readA.Args = append(append(readA.Args, putFH(fileA)...), readOf(0, size)...)
	do := func(what string, call nfsclient.Call) []byte {
		t.Helper()
		rep, err := c.Do(within(t), call)
		if err != nil || rep.Denied || rep.Stat != 0 {
			t.Fatalf("%s = %+v, %v; want an accepted reply", what, rep, err)
		}
		return rep.Body
	}

	first := do("the cached COMPOUND reading A", readA)
	if want := append(words(codeRead, 0, eofTrue), opaque(dataA)...); !bytes.HasSuffix(first, want) {
		t.Fatalf("the cached COMPOUND reading A answered %d bytes ending %x, want them to end with READ's result of A's bytes, ending %x", len(first), first[max(len(first)-tail, 0):], want[len(want)-tail:])
	}
	for i := range readsOfB {
		args := append(opaque(fileB), words(0, 0, size)...)
		body := do("an NFSv3 READ of B", nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procRead3, Cred: nfsclient.AuthSys(plainUID, plainUID), Args: args})
		var r read3Reply
		decodeAll(t, &r, body)
		if r.Status != 0 || !bytes.Equal(r.OK.Data, dataB) {
			t.Fatalf("NFSv3 READ %d of B answered status %d and %d bytes ending %x, want NFS3_OK and B's %d bytes, ending %x", i, r.Status, len(r.OK.Data), r.OK.Data[max(len(r.OK.Data)-tail, 0):], size, dataB[size-tail:])
		}
	}
	refused := do("an NFSv3 READ of a directory", nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procRead3, Cred: nfsclient.AuthSys(plainUID, plainUID), Args: append(opaque(mem.Store.Root), words(0, 0, size)...)})
	if len(refused) < xdrStatus || binary.BigEndian.Uint32(refused) == 0 {
		t.Errorf("an NFSv3 READ of a directory answered %x, want a status other than NFS3_OK", refused)
	}
	if again := do("the COMPOUND's retransmission", readA); !bytes.Equal(again, first) {
		t.Errorf("the COMPOUND's retransmission answered %d bytes ending %x, want the %d bytes it was first answered, ending %x", len(again), again[max(len(again)-tail, 0):], len(first), first[len(first)-tail:])
	}
}

// A READ that reaches its file's end answers the file's bytes and nothing
// past them, though its data's buffer, from the read pool, last held a longer
// file's: over loopback, NFSv3 READs of B leave B's bytes in the pool's
// buffers; then an NFSv3 READ and an NFSv4.0 COMPOUND's READ of A, shorter,
// each asking B's length, answer A's bytes alone, at its end (RFC 1813
// section 3.3.6, RFC 7530 section 16.23). Catches a handler that sends its
// data's buffer at the count it asked rather than cut to the bytes the
// service read: its data would run past A's end into what the buffer held,
// B's bytes or, under the race detector, the poison.
func TestAReadAtTheEndAnswersOnlyTheFilesBytes(t *testing.T) {
	const (
		long      = 1 << 10 // B's length, and every READ's count
		short     = 100     // A's length
		readsOfB  = 8       // enough to draw the pool's free buffers and leave B's bytes in them
		procRead3 = 6       // NFSv3's READ, RFC 1813 section 3.3.6
		eofTrue   = 1
	)
	d := leakChecked(t)
	c := client(t, serving(t, serve(t, d, nfsSettings(allVersions))))
	mem := d.VFS.(*memory.Service)
	exportAs(t, mem, "none", "none", "sys")
	file := func(name string, seed byte, n int) (vfs.Handle, []byte) {
		t.Helper()
		made, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
		if err != nil {
			t.Fatal(err)
		}
		data := make([]byte, n)
		for i := range data {
			data[i] = seed + byte(i)
		}
		if _, err := mem.Write(t.Context(), mem.Admin(), vfs.Anonymous(made.Handle), 0, data, vfs.FileSync); err != nil {
			t.Fatal(err)
		}
		return made.Handle, data
	}
	fileA, dataA := file("a", 'a', short)
	fileB, dataB := file("b", 'B', long)
	do := func(what string, call nfsclient.Call) []byte {
		t.Helper()
		call.Prog, call.Cred = progNFS, nfsclient.AuthSys(plainUID, plainUID)
		rep, err := c.Do(within(t), call)
		if err != nil || rep.Denied || rep.Stat != 0 {
			t.Fatalf("%s = %+v, %v; want an accepted reply", what, rep, err)
		}
		return rep.Body
	}
	read3 := func(what string, fh vfs.Handle) read3Reply {
		t.Helper()
		var r read3Reply
		decodeAll(t, &r, do(what, nfsclient.Call{Vers: 3, Proc: procRead3, Args: append(opaque(fh), words(0, 0, long)...)}))
		return r
	}

	for i := range readsOfB {
		if r := read3("an NFSv3 READ of B", fileB); r.Status != 0 || !bytes.Equal(r.OK.Data, dataB) {
			t.Fatalf("NFSv3 READ %d of B answered status %d and %d bytes, want NFS3_OK and B's %d", i, r.Status, len(r.OK.Data), long)
		}
	}
	if r := read3("an NFSv3 READ of A", fileA); r.Status != 0 || !r.OK.EOF || !bytes.Equal(r.OK.Data, dataA) {
		t.Errorf("an NFSv3 READ of %d bytes of A answered status %d, eof %v and %d bytes %x, want NFS3_OK, eof and A's %d bytes alone", long, r.Status, r.OK.EOF, len(r.OK.Data), r.OK.Data, short)
	}
	args := append(append(words(0, 0, 2), putFH(fileA)...), readOf(0, long)...)
	got := do("an NFSv4.0 COMPOUND reading A", nfsclient.Call{Vers: 4, Proc: procCompound, Args: args})
	if want := append(words(0, 0, 2, codePutFH, 0, codeRead, 0, eofTrue), opaque(dataA)...); !bytes.Equal(got, want) {
		t.Errorf("an NFSv4.0 READ of %d bytes of A answered\n%x\nwant A's %d bytes alone, at its end\n%x", long, got, short, want)
	}
}
