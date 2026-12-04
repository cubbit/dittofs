package nfs

import (
	"context"
	"encoding/binary"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// knfsdExport is the dirpath of the reference capture's MNT call, which the
// loopback rows send unchanged: the share is exported at it.
const knfsdExport = "/tmp/nfs-record.eBoWaz/export"

// The numbers the loopback rows read, from RFC 1813 and RFC 2623 section 2.2.
const (
	authKrb5i = 390004 // RPCSEC_GSS's Kerberos V5 with integrity
	authKrb5p = 390005 // and with privacy
)

// s3Server is the NFS adapter over memory, its leak check armed, every
// request traced into spans unless it is nil; it answers the service and its
// address.
func s3Server(t *testing.T, spans *tracetest.SpanRecorder) (*memory.Service, netip.AddrPort) {
	t.Helper()
	d := leakChecked(t)
	if spans != nil {
		d.Tracer = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("s3")
		d.SampleRatio = 1
	}
	srv := serve(t, d, nfsSettings(allVersions))
	return d.VFS.(*memory.Service), srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]
}

// exportAs exports the share at knfsdExport with the minimums proof and
// protection and, when given, the flavours flavors, by their names in the
// control plane's text (RFC 17 section 4.9).
func exportAs(t *testing.T, mem *memory.Service, proof, protection string, flavors ...string) {
	t.Helper()
	ctx, cp := t.Context(), mem.Store.Store.ControlPlane()
	sh := mem.Store.Share
	sh.Path = knfsdExport
	if _, err := cp.PutShare(ctx, sh, 1); err != nil {
		t.Fatal(err)
	}
	pol, err := cp.ExportPolicy(ctx, sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := pol.MinProof.UnmarshalText([]byte(proof)); err != nil {
		t.Fatal(err)
	}
	if err := pol.MinProtection.UnmarshalText([]byte(protection)); err != nil {
		t.Fatal(err)
	}
	pol.Flavors = slices.Grow(pol.Flavors[:0], len(flavors))[:len(flavors)]
	for i, f := range flavors {
		if err := pol.Flavors[i].UnmarshalText([]byte(f)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cp.PutExportPolicy(ctx, pol, pol.Version); err != nil {
		t.Fatal(err)
	}
}

// goldenArgs is the arguments of the call a golden file holds, behind its
// record mark if it carries one.
func goldenArgs(t *testing.T, name string) []byte {
	t.Helper()
	b := golden(t, name)
	if binary.BigEndian.Uint32(b) == lastFragment|uint32(len(b)-4) {
		b = b[4:]
	}
	c, err := wire.ParseCall(b)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return c.Args()
}

// goldenReply is the reply a golden file holds, decoded.
func goldenReply(t *testing.T, name string) nfsclient.Reply {
	t.Helper()
	r, err := nfsclient.Decode(golden(t, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return r
}

// withHandle is args, whose first field is an nfs_fh3 as every NFSv3
// procedure's past NULL is, with fh in place of that handle.
func withHandle(args, fh []byte) []byte {
	skip := 4 + int(binary.BigEndian.Uint32(args)+3)&^3
	return append(opaque(fh), args[skip:]...)
}

// decodeAll decodes b into x and fails t unless it reads every byte.
func decodeAll(t *testing.T, x interface {
	DecodeWire([]byte, uint32) (int, error)
}, b []byte) {
	t.Helper()
	n, err := x.DecodeWire(b, 3)
	if err != nil || n != len(b) {
		t.Fatalf("decoding %T read %d of %d bytes: %v", x, n, len(b), err)
	}
}

// fsOnly clears what an fattr3 says of the filesystem that served it, every
// field but the type and a regular file's size, so two servers' answers to
// the same calls compare equal.
func fsOnly(a *fattr3) {
	if a == nil {
		return
	}
	size := a.Size
	if a.Type != 1 { // NF3REG
		size = 0
	}
	*a = fattr3{Type: a.Type, Size: size}
}

// s3Row is one call S3's rows send and the reply's body made comparable:
// decoded, what knfsd's filesystem or this one's alone says cleared.
type s3Row struct {
	name       string
	prog, proc uint32
	golden     string // the capture's call and reply, by the name both files share
	args       func([]byte) []byte
	body       func(*testing.T, []byte) any
}

// S3's calls over AUTH_SYS, sent as the reference capture's calls with this
// server's handles in place of knfsd's, are each answered as knfsd answered
// them past the transaction ID: the RPC header, the status and every field
// but those naming either filesystem's handles, attributes, times and write
// verifier, and READ's attributes, which this server leaves out because Read
// answers no File. Each request is one span under nfs3, named by its row,
// and no span carries the export's path.
func TestS3MountsWritesAndReadsOverLoopback(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	mem, addr := s3Server(t, spans)
	exportAs(t, mem, "none", "none", "sys")
	file, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	var root []byte
	same := func(b []byte) []byte { return b }
	rows := []s3Row{
		{"MOUNT_NULL", progMount, 0, "knfsd-nfs3-nfs3-mount-null", same, func(*testing.T, []byte) any { return nil }},
		{"MOUNT_MNT", progMount, 1, "knfsd-nfs3-nfs3-mount-mnt", same, func(t *testing.T, b []byte) any {
			var r mnt3Reply
			decodeAll(t, &r, b)
			if root == nil {
				root = r.OK.Handle
			}
			r.OK.Handle = nil
			return r
		}},
		{"NULL", progNFS, 0, "knfsd-nfs3-nfs3-v3-null", same, func(*testing.T, []byte) any { return nil }},
		{"GETATTR", progNFS, 1, "knfsd-nfs3-nfs3-getattr", func(a []byte) []byte { return withHandle(a, root) }, func(t *testing.T, b []byte) any {
			var r getattr3Reply
			decodeAll(t, &r, b)
			fsOnly(&r.OK)
			return r
		}},
		{"WRITE", progNFS, 7, "knfsd-nfs3-nfs3-write", func(a []byte) []byte { return withHandle(a, file.Handle) }, func(t *testing.T, b []byte) any {
			var r write3Reply
			decodeAll(t, &r, b)
			r.OK.Wcc.Before = nil
			fsOnly(r.OK.Wcc.After)
			r.OK.Verf = [8]byte{}
			return r
		}},
		{"READ", progNFS, 6, "knfsd-nfs3-nfs3-read", func(a []byte) []byte { return withHandle(a, file.Handle) }, func(t *testing.T, b []byte) any {
			var r read3Reply
			decodeAll(t, &r, b)
			r.OK.Attrs = nil
			return r
		}},
	}
	c := client(t, addr)
	for _, row := range rows {
		want := goldenReply(t, row.golden+"-reply")
		got, err := c.Do(within(t), nfsclient.Call{
			Prog: row.prog, Vers: 3, Proc: row.proc, Cred: nfsclient.AuthSys(100, 100),
			Args: row.args(goldenArgs(t, row.golden+"-call")),
		})
		if err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		gotBody, wantBody := row.body(t, got.Body), row.body(t, want.Body)
		got.XID, got.Body, want.XID, want.Body = 0, nil, 0, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: answered %+v, want the capture's %+v", row.name, got, want)
		}
		if !reflect.DeepEqual(gotBody, wantBody) {
			t.Errorf("%s: answered %+v, want the capture's %+v", row.name, gotBody, wantBody)
		}
	}

	var names []string
	for _, s := range endedSpans(t, spans, len(rows)) {
		names = append(names, s.Name())
		for _, kv := range s.Attributes() {
			if strings.Contains(kv.Value.String(), knfsdExport) {
				t.Errorf("span %s carries the export's path in %s", s.Name(), kv.Key)
			}
		}
	}
	var want []string
	for _, row := range rows {
		want = append(want, "adapter.nfs3."+row.name)
	}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("the calls were traced as %v, want %v", names, want)
	}
}

// The wcc_data chain: two NFSv3 clients write one file in parallel, 10^4 writes
// each, and every reply carries before, which equals the after of the write
// the file took before it: the befores and afters form one chain in the
// file's write order, each after matched once (RFC 21 sections 9.2 and 13).
func TestTwoWritersRepliesChainBeforeToAfter(t *testing.T) {
	const writes = 10_000
	mem, addr := s3Server(t, nil)
	file, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}

	type link struct{ before, after wccAttr }
	links := make([][]link, 2)
	var wg sync.WaitGroup
	for w := range links {
		c := client(t, addr)
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute) // a hang guard
			defer cancel()
			for i := range writes {
				var args resources.Buf
				if err := (&write3Args{File: file.Handle, Offset: uint64(2*i + w), Count: 1, Stable: 2, Data: []byte{byte(w)}}).EncodeWire(3, &args); err != nil {
					t.Errorf("writer %d, write %d: %v", w, i, err)
					return
				}
				rep, err := c.Do(ctx, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: 7, Cred: nfsclient.AuthSys(100, 100), Args: args.B})
				if err != nil {
					t.Errorf("writer %d, write %d: %v", w, i, err)
					return
				}
				var r write3Reply
				if n, err := r.DecodeWire(rep.Body, 3); err != nil || n != len(rep.Body) || r.Status != 0 {
					t.Errorf("writer %d, write %d answered status %d, %v", w, i, r.Status, err)
					return
				}
				if r.OK.Wcc.Before == nil || r.OK.Wcc.After == nil {
					t.Errorf("writer %d, write %d answered wcc_data %+v, want before and after", w, i, r.OK.Wcc)
					return
				}
				a := r.OK.Wcc.After
				links[w] = append(links[w], link{*r.OK.Wcc.Before, wccAttr{Size: a.Size, Mtime: a.Mtime, Ctime: a.Ctime}})
				// The in-memory content folds every pending write on each one,
				// so the writes are committed to the file's record as the
				// engine's flush would, while the other writer runs.
				if w == 0 && i%256 == 255 {
					if err := mem.Content.CommitExistence(ctx, mem.Store.Share.ID, file.File.ID); err != nil {
						t.Errorf("committing after write %d: %v", i, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	mem.Reset() // the recorded writes, which the leak check would count
	if t.Failed() {
		return
	}

	// Each before names the write it follows by that write's after; a stale
	// or reordered before names one already followed, or none.
	next := make(map[wccAttr]int, 2*writes)
	for _, l := range slices.Concat(links...) {
		next[l.before]++
	}
	all := slices.Concat(links...)
	afters := make(map[wccAttr]bool, len(all))
	for _, l := range all {
		if afters[l.after] {
			t.Fatalf("two writes answered the same after %+v", l.after)
		}
		afters[l.after] = true
	}
	var heads int
	for b, n := range next {
		if n > 1 {
			t.Errorf("%d writes answered the before %+v", n, b)
		}
		if !afters[b] {
			heads++
		}
	}
	if heads != 1 {
		t.Errorf("%d befores follow no write's after, want 1, the file's state before the first write", heads)
	}
}

// A REMOVE sent twice under one transaction ID over loopback is answered
// NFS3_OK both times, the second from the duplicate-request cache, which
// keeps REMOVE's row (RFC 21 section 11.2): the file is removed once, and the
// same call under a new transaction ID, which the cache does not answer,
// finds the name gone, NFS3ERR_NOENT.
func TestARetransmittedRemoveIsAnsweredItsFirstReply(t *testing.T) {
	mem, addr := s3Server(t, nil)
	exportAs(t, mem, "none", "none", "sys")
	// A directory anyone may change, so the AUTH_SYS caller may remove from it.
	dir, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o777)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Create(t.Context(), mem.Admin(), dir.Handle, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
		t.Fatal(err)
	}
	c := client(t, addr)
	args := append(opaque(dir.Handle), opaque([]byte("f"))...)
	xid := uint32(0x5eed)
	remove := func(xid *uint32) nfsclient.Reply {
		t.Helper()
		rep, err := c.Do(within(t), nfsclient.Call{XID: xid, Prog: progNFS, Vers: 3, Proc: 12, Cred: nfsclient.AuthSys(100, 100), Args: args})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Denied || rep.Stat != 0 || len(rep.Body) < 4 {
			t.Fatalf("REMOVE answered %+v, want an accepted success", rep)
		}
		return rep
	}

	first := remove(&xid)
	if s := binary.BigEndian.Uint32(first.Body); s != 0 {
		t.Fatalf("the first REMOVE answered status %d, want NFS3_OK", s)
	}
	if again := remove(&xid); !reflect.DeepEqual(again, first) {
		t.Errorf("the retransmitted REMOVE answered %+v, want its first reply %+v", again, first)
	}
	if _, _, err := mem.Lookup(t.Context(), mem.Admin(), dir.Handle, []byte("f")); err == nil {
		t.Errorf("f is still in its directory after its REMOVE")
	}
	if s := binary.BigEndian.Uint32(remove(nil).Body); s != 2 {
		t.Errorf("a REMOVE under a new transaction ID answered status %d, want NFS3ERR_NOENT", s)
	}
}

// endedSpans is the spans rec has ended once it holds n, or what it holds
// when the wait gives up: core ends a call's span as it finishes the call,
// which may be after the client has its reply, so a reader that took
// Ended straight after the last reply could miss the last calls' spans. It
// polls the recorder itself; the deadline is only a backstop.
func endedSpans(t *testing.T, rec *tracetest.SpanRecorder, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	ctx := within(t)
	for {
		got := rec.Ended()
		if len(got) >= n || ctx.Err() != nil {
			return got
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Millisecond):
		}
	}
}
