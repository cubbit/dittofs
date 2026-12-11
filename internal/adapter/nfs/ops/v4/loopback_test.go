package v4

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The numbers the loopback rows send and read, written from the RFCs rather
// than taken from the package: the status no other test here names (RFC
// 8881 section 15.1), ILLEGAL's code (RFC 8881 section 16.2), the
// attributes asked for by number that no other test here names (RFC 8881
// sections 5.6 and 5.7), fs_charset_cap's flags (RFC 8881 section 14.4), the
// transfer size and record cap (RFC 21 section 2.3), and the sizes of the
// record-cap row's two files (RFC 21 section 13).
const (
	statusOpIllegal = 10044 // NFS4ERR_OP_ILLEGAL
	codeIllegal     = 10044 // OP_ILLEGAL

	bitSupportedAttrs    = 0
	bitFHExpireType      = 2
	bitChange            = 3
	bitLinkSupport       = 5
	bitSymlinkSupport    = 6
	bitNamedAttr         = 7
	bitFSID              = 8
	bitUniqueHandles     = 9
	bitLeaseTime         = 10
	bitFilehandle        = 19
	bitFileid            = 20
	bitNumlinks          = 35
	bitTimeMetadata      = 52
	bitTimeModify        = 53
	bitSuppattrExclcreat = 75
	bitFSCharsetCap      = 76

	capNonUTF8  = 0x1 // FSCHARSET_CAP4_CONTAINS_NON_UTF8
	capOnlyUTF8 = 0x2 // FSCHARSET_CAP4_ALLOWS_ONLY_UTF8

	maxIO      = 1 << 20 // maxread and maxwrite
	headerRoom = 4 << 10 // the transfer class's header room past maxIO
	recordCap  = maxIO + headerRoom
	bigSize    = 2 << 20 // the record-cap row's 2 MiB file
	smallSize  = 4 << 10 // and its 4 KiB one

	adminUID = 100 // the uid memory.New's administrator holds, which an AUTH_SYS caller claims
	parallel = 64  // the creates RFC 21 section 13's change-info row runs at once
)

// required is every REQUIRED attribute at minor version minor: NFSv4.0's,
// supported_attrs to rdattr_error and filehandle (RFC 7530 section 5.6), and
// from NFSv4.1 suppattr_exclcreat beside them (RFC 8881 section 5.6).
func required(minor uint32) []int {
	r := []int{
		bitSupportedAttrs, bitType, bitFHExpireType, bitChange, bitSize, bitLinkSupport, bitSymlinkSupport,
		bitNamedAttr, bitFSID, bitUniqueHandles, bitLeaseTime, bitRdattrError, bitFilehandle,
	}
	if minor >= 1 {
		r = append(r, bitSuppattrExclcreat)
	}
	return r
}

// fixedAttrs is what the record-cap row's GETATTRs ask: type, change, size
// and time_modify, each of a size its type fixes (RFC 21 section 13).
var fixedAttrs = []int{bitType, bitChange, bitSize, bitTimeModify}

// The bytes one of those GETATTRs' results takes, and as many of them as
// pass the header room: its result head, a bitmap4 of two words, attr_vals'
// length, then type, change and size, and time_modify's nfstime4 (RFC 8881
// sections 3.3.1, 3.3.7 and 5.6).
const (
	nfstimeLen    = wire.XDRHyper + wire.XDRUnit
	fixedReplyLen = resultHeader + xdrLen + 2*xdrWord + xdrLen + wire.XDRUnit + 2*wire.XDRHyper + nfstimeLen
	fixedGetattrs = headerRoom/fixedReplyLen + 1
)

// loopNode is one node serving NFSv4 over TCP on 127.0.0.1 over the service
// mem, wired as nfs.New wires it, which package v4 cannot import: the
// handlers h, the sessions' registry, the pipeline and the listener; m is its
// metrics registry.
type loopNode struct {
	h    *Handlers
	mem  *memory.Service
	m    *metrics.Registry
	addr netip.AddrPort
}

// serveLoop starts a node over mem on the budgets b, which the test's leak
// check holds, serving the NFSv4 table tables answers for its handlers, and
// stops it when the test ends, before that check runs.
func serveLoop(t *testing.T, b *resources.Budgets, mem *memory.Service, tables func(*Handlers) *core.OpTable) *loopNode {
	t.Helper()
	return serveLoopOver(t, b, mem, mem, tables)
}

// serveLoopOver is serveLoop with svc, a wrapper of mem, as the node's service.
func serveLoopOver(t *testing.T, b *resources.Budgets, svc vfs.Service, mem *memory.Service, tables func(*Handlers) *core.OpTable) *loopNode {
	t.Helper()
	d := adapter.Deps{VFS: svc, Budgets: b, Metrics: metrics.New("test", "test")}
	sessions := protocol.NewSessions(b, &clock{now: time.Now()}, &counter{})
	h := &Handlers{
		VFS: svc,
		Callbacks: func(vfs.ClientID, vfs.Protocol, uint32) vfs.Callbacks {
			return &vfstest.Callbacks{}
		},
		Sessions: sessions,
		Server:   Server{Installation: installation, Node: [16]byte{1}},
	}
	st := settings.DefaultNFS()
	st.Versions = settings.VersionRange{Min: "4.0", Max: "4.2"}
	st.Port = 0
	st.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	srv, err := core.NewServer(d, st, core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(protocol.Tables{V4: tables(h)}, b, sessions, budgetClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return &loopNode{h: h, mem: mem, m: d.Metrics, addr: srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]}
}

// dial connects a scripted client to the node, closed when the test ends.
func (n *loopNode) dial(t *testing.T) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.Dial(loopWithin(t), n.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Close()
	})
	return c
}

// loopWithin is a context that ends a few seconds from now, so a node that
// stops answering fails the call with its own message.
func loopWithin(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// loopCompound is COMPOUND4args at minor version minor: each member its
// operation code and its arguments, encoded by the generated struct of the
// operation, or laid out from RFC 8881 where this server generates none.
type loopCompound struct {
	t        *testing.T
	minor    uint32
	codes    []uint32
	ops      resources.Buf
	uid, gid uint32
	sess     *loopSession // set: SEQUENCE opens the COMPOUND, its result dropped
}

// loopSession is a session over a loopback node and the sequence ID its next
// COMPOUND names on slot 0.
type loopSession struct {
	id  [16]byte
	seq uint32
}

// next answers the sequence ID the session's next COMPOUND on slot 0 names.
func (s *loopSession) next() uint32 {
	s.seq++

	return s.seq
}

// sessioned opens c with a SEQUENCE of s, as a session's client sends it; its
// result is decoded and dropped, so the test's own results read as they would
// without it.
func (c *loopCompound) sessioned(s *loopSession) *loopCompound {
	c.sess = s

	return c
}

func newLoopCompound(t *testing.T, minor uint32) *loopCompound {
	return &loopCompound{t: t, minor: minor, uid: adminUID, gid: adminUID}
}

// as sends the COMPOUND under AUTH_SYS claiming uid and gid rather than the
// administrator's.
func (c *loopCompound) as(uid, gid uint32) *loopCompound {
	c.uid, c.gid = uid, gid
	return c
}

// op appends a member of code, its arguments args, none for an operation
// that takes none.
func (c *loopCompound) op(code uint32, args ...codec) *loopCompound {
	c.t.Helper()
	for _, v := range append([]codec{&argop{Op: code}}, args...) {
		if err := v.EncodeWire(c.minor, &c.ops); err != nil {
			c.t.Fatalf("encoding %T: %v", v, err)
		}
	}
	c.codes = append(c.codes, code)
	return c
}

// raw appends a member of code whose arguments are args as given.
func (c *loopCompound) raw(code uint32, args []byte) *loopCompound {
	c.t.Helper()
	c.op(code)
	c.ops.B = append(c.ops.B, args...)
	return c
}

// call is the COMPOUND as an AUTH_SYS call of its uid and gid, the
// administrator's unless as named others.
func (c *loopCompound) call() nfsclient.Call {
	c.t.Helper()
	count := uint32(len(c.codes))
	if c.sess != nil {
		count++
	}
	var b resources.Buf
	if err := (&compoundArgs{Minor: c.minor, Count: count}).EncodeWire(c.minor, &b); err != nil {
		c.t.Fatal(err)
	}
	ops := c.ops.B
	if c.sess != nil {
		var sb resources.Buf
		if err := (&argop{Op: opSequence}).EncodeWire(c.minor, &sb); err != nil {
			c.t.Fatal(err)
		}
		if err := (&sequenceArgs{SessionID: c.sess.id, SequenceID: c.sess.next()}).EncodeWire(c.minor, &sb); err != nil {
			c.t.Fatal(err)
		}
		ops = append(sb.B, ops...)
	}
	return nfsclient.Call{
		Prog: wire.ProgNFS, Vers: wire.VersNFS4, Proc: wire.ProcCompound,
		Cred: nfsclient.AuthSys(c.uid, c.gid),
		Args: append(b.B, ops...),
	}
}

// loopSend sends one COMPOUND of minor version 1 holding ops over cl and
// answers its parsed reply.
func loopSend(t *testing.T, cl *nfsclient.Client, ops ...[]byte) reply {
	t.Helper()

	body := words(0, 1, uint32(len(ops)))
	for _, op := range ops {
		body = append(body, op...)
	}

	rep, err := cl.Do(loopWithin(t), nfsclient.Call{
		Prog: wire.ProgNFS, Vers: wire.VersNFS4, Proc: wire.ProcCompound,
		Cred: nfsclient.AuthSys(adminUID, adminUID), Args: body,
	})
	if err != nil {
		t.Fatal(err)
	}

	return parseReply(t, rep.Body)
}

// newLoopSession proposes and confirms a client over cl's connection and
// answers its session, of the fore channel fore.
func newLoopSession(t *testing.T, cl *nfsclient.Client, fore []byte) *loopSession {
	t.Helper()

	got := loopSend(t, cl, append(words(opExchangeID), args("loop", verifier2, 0, spNone())...))
	if got.status != statusOK {
		t.Fatalf("EXCHANGE_ID is %d, want %d", got.status, statusOK)
	}

	member := got.raw[got.off:]
	a := ask{
		client: uint64(clientID(member)),
		seq:    field(member, offSeq),
		fore:   fore,
		back:   chanArgs(4096, 4096, 0, 2, 1),
		sec:    [][]byte{secNone()},
	}

	got = loopSend(t, cl, append(words(opCreateSession), a.bytes()...))
	if got.status != statusOK {
		t.Fatalf("CREATE_SESSION is %d, want %d", got.status, statusOK)
	}

	s := new(loopSession)
	copy(s.id[:], got.raw[got.off+offSession:])

	return s
}

// loopResult is one member's result as the client decodes it: its operation
// and status and, on a success, what the generated struct of its operation
// decodes, of those these rows read.
type loopResult struct {
	op, status uint32
	fh         []byte
	attrs      fattr
	read       readResOk
	write      writeResOk
	cinfo      changeInfo
	renamed    renameResOk
	set        [3]uint32 // SETATTR's attrsset, which both its arms carry
	readPlus   readPlusResOk
	copied     copyResOk
	xattr      getxattrResOk
	listed     listxattrsResOk
}

// String is the result's operation and status, which a failure prints.
func (r loopResult) String() string { return fmt.Sprintf("op %d status %d", r.op, r.status) }

// loopReply is a COMPOUND's reply: its status, its results and the bytes of
// the whole record, the accepted RPC header with its empty verifier included.
type loopReply struct {
	status  uint32
	results []loopResult
	size    int
}

// do sends c on cl and answers its reply, decoded.
func (c *loopCompound) do(cl *nfsclient.Client) loopReply {
	c.t.Helper()
	rep, err := cl.Do(loopWithin(c.t), c.call())
	if err != nil {
		c.t.Fatal(err)
	}
	return c.decode(rep)
}

// decode reads rep as the reply to c, every byte of its body.
func (c *loopCompound) decode(rep nfsclient.Reply) loopReply {
	c.t.Helper()
	if rep.Denied || rep.Stat != wire.AcceptSuccess {
		c.t.Fatalf("the COMPOUND was answered denied %v, accept state %d; want a success", rep.Denied, rep.Stat)
	}
	b := rep.Body
	var head compoundHead
	off := c.read(&head, b, 0)
	r := loopReply{status: head.Status, size: wire.AcceptedLen + len(b)}
	count := head.Count
	if c.sess != nil && count > 0 {
		var rh resultHead
		off = c.read(&rh, b, off)
		if rh.Op != opSequence {
			c.t.Fatalf("the COMPOUND's first result is operation %d, want SEQUENCE, %d", rh.Op, opSequence)
		}
		if rh.Status == statusOK {
			var ok sequenceResOk
			off = c.read(&ok, b, off)
		}
		count--
	}
	for range count {
		var rh resultHead
		off = c.read(&rh, b, off)
		res := loopResult{op: rh.Op, status: rh.Status}
		if rh.Op == codeSetAttr {
			var sr setattrRes
			off = c.read(&sr, b, off)
			res.set = sr.Attrsset
		}
		if rh.Status == statusOK {
			switch rh.Op {
			case codeGetFH:
				var ok getfhResOk
				off = c.read(&ok, b, off)
				res.fh = ok.Object
			case codeGetAttr:
				var ok getattrResOk
				off = c.read(&ok, b, off)
				res.attrs = ok.Attrs
			case codeRead:
				off = c.read(&res.read, b, off)
			case codeWrite:
				off = c.read(&res.write, b, off)
			case codeCreate:
				var ok createResOk
				off = c.read(&ok, b, off)
				res.cinfo = ok.Cinfo
			case codeRemove:
				var ok removeResOk
				off = c.read(&ok, b, off)
				res.cinfo = ok.Cinfo
			case codeRename:
				off = c.read(&res.renamed, b, off)
			case codeReadDir:
				off = c.read(&readdirResOk{}, b, off)
			case codeListXattrs:
				off = c.read(&res.listed, b, off)
			case codeGetXattr:
				off = c.read(&res.xattr, b, off)
			case opSequence:
				off = c.read(&sequenceResOk{}, b, off)
			case codeSecInfoNoName:
				off = c.read(&secinfoResOk{}, b, off)
			case codeReadPlus:
				off = c.read(&res.readPlus, b, off)
			case codeCopy:
				off = c.read(&res.copied, b, off)
			}
		}
		r.results = append(r.results, res)
	}
	if off != len(b) {
		c.t.Fatalf("%d bytes past the reply's last result", len(b)-off)
	}
	return r
}

// read decodes v from b at off and answers where it ended.
func (c *loopCompound) read(v codec, b []byte, off int) int {
	c.t.Helper()
	n, err := v.DecodeWire(b[off:], c.minor)
	if err != nil {
		c.t.Fatalf("decoding %T at byte %d of the reply: %v", v, off, err)
	}
	return off + n
}

// want fails the test unless r answers every member of c NFS4_OK, and
// answers r's results.
func (c *loopCompound) want(what string, r loopReply) []loopResult {
	c.t.Helper()
	if r.status != statusOK || len(r.results) != len(c.codes) {
		c.t.Fatalf("%s: answered %d with %d results, want NFS4_OK with %d", what, r.status, len(r.results), len(c.codes))
	}
	for i, res := range r.results {
		if res.op != c.codes[i] || res.status != statusOK {
			c.t.Fatalf("%s: result %d is operation %d status %d, want %d NFS4_OK", what, i, res.op, res.status, c.codes[i])
		}
	}
	return r.results
}

// run sends c on cl and fails the test unless every member is answered
// NFS4_OK, answering the results.
func (c *loopCompound) run(cl *nfsclient.Client, what string) []loopResult {
	c.t.Helper()
	return c.want(what, c.do(cl))
}

// askFor is GETATTR4args naming attrs.
func askFor(attrs ...int) *getattrArgs {
	a := &getattrArgs{}
	copy(a.Request[:], mask(attrs...))
	return a
}

// inMask reports whether the bitmap4 words m name attribute n.
func inMask(m []uint32, n int) bool { return n/32 < len(m) && m[n/32]&(1<<(n%32)) != 0 }

// later reports whether a is after b.
func later(a, b nfsTime) bool {
	return a.Seconds > b.Seconds || a.Seconds == b.Seconds && a.NSeconds > b.NSeconds
}

// shortenedReads is adapter_reads_shortened_total under every label: the
// READs whose count the record cap lowered (RFC 21 section 2.3).
func shortenedReads(t *testing.T, m *metrics.Registry) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != metrics.Namespace+"_adapter_reads_shortened_total" {
			continue
		}
		for _, mt := range mf.GetMetric() {
			sum += mt.GetCounter().GetValue()
		}
	}
	return sum
}

// RFC 21 section 13's NFSv4.0 walk into a share and back: PUTROOTFH, LOOKUP
// of each name of the share's path, GETATTR, and LOOKUPP from the share's
// root, which answers the pseudo directory the share is mounted in, its
// handle, fsid and fileid the ones the walk read there before crossing, and
// never the share's root; for a share mounted at /data that directory is the
// pseudo-root, and for one at /a/b it is /a (RFC 17 section 5.10, RFC 21
// section 7.4).
func TestLoopbackLookuppFromAShareRootAnswersItsPseudoDirectory(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	n.mem.AddShare(t, "b", "/a/b")
	cl := n.dial(t)
	for _, share := range []struct {
		path  string
		above []string // the names from the pseudo-root to the pseudo directory the share is in
		mount string
	}{{"/data", nil, "data"}, {"/a/b", []string{"a"}, "b"}} {
		c := newLoopCompound(t, 0).op(codePutRootFH)
		for _, name := range share.above {
			c.op(codeLookup, &lookupArgs{Name: []byte(name)})
		}
		// From here: the pseudo directory's GETFH and GETATTR, the LOOKUP across
		// the mount, the share's root's GETFH and GETATTR, the LOOKUPP, and the
		// GETFH and GETATTR of where it led.
		at := len(c.codes)
		c.op(codeGetFH).op(codeGetAttr, askFor(bitFSID, bitFileid)).
			op(codeLookup, &lookupArgs{Name: []byte(share.mount)}).op(codeGetFH).op(codeGetAttr, askFor(bitType, bitFSID)).
			op(codeLookupp).op(codeGetFH).op(codeGetAttr, askFor(bitFSID, bitFileid))
		res := c.run(cl, "the walk into "+share.path)[at:]
		pseudo, root, up := res[0].fh, res[3].fh, res[6].fh
		if string(root) == string(pseudo) {
			t.Errorf("%s: LOOKUP %q answered %x, the pseudo directory's own handle", share.path, share.mount, root)
		}
		if root := res[4].attrs; root.Type != typeDir || root.FSID == res[1].attrs.FSID {
			t.Errorf("%s: the share's root is type %d, fsid %+v; want a directory whose fsid is not the pseudo directory's %+v", share.path, root.Type, root.FSID, res[1].attrs.FSID)
		}
		if string(up) != string(pseudo) {
			t.Errorf("%s: LOOKUPP from the share's root answered %x, want the pseudo directory's %x (the share's root is %x)", share.path, up, pseudo, root)
		}
		if got, want := res[7].attrs, res[1].attrs; got.FSID != want.FSID || got.Fileid != want.Fileid {
			t.Errorf("%s: after LOOKUPP fsid %+v fileid %d, want the pseudo directory's fsid %+v fileid %d", share.path, got.FSID, got.Fileid, want.FSID, want.Fileid)
		}
	}
}

// loopFiles makes the record-cap row's two files through the service, since
// NFSv4 creates a regular file only through OPEN, and writes each over the
// node with WRITE under the all-zeros stateid: big of 2 MiB in two WRITEs of
// maxIO, small of 4 KiB. Both hold pattern's bytes.
func loopFiles(t *testing.T, n *loopNode, cl *nfsclient.Client) (big, small vfs.Handle) {
	t.Helper()
	ctx, admin := t.Context(), n.mem.Admin()
	data := pattern(bigSize)
	for _, f := range []struct {
		name string
		h    *vfs.Handle
		size int
	}{{"big", &big, bigSize}, {"small", &small, smallSize}} {
		made, err := n.mem.Create(ctx, admin, n.mem.Store.Root, []byte(f.name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
		if err != nil {
			t.Fatalf("Create %s: %v", f.name, err)
		}
		*f.h = made.Handle
		for off := 0; off < f.size; off += maxIO {
			chunk := data[off:min(off+maxIO, f.size)]
			res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: made.Handle}).
				op(codeWrite, &writeArgs{Offset: uint64(off), Stable: stableHow{How: fileSync}, Data: chunk}).
				run(cl, "WRITE to "+f.name)
			if got := res[1].write.Count; got != uint32(len(chunk)) {
				t.Fatalf("WRITE to %s at %d wrote %d bytes, want %d", f.name, off, got, len(chunk))
			}
		}
	}
	return big, small
}

// RFC 21 section 13's "a compound's reply under the record cap", its NFSv4.0
// steps on a file of 2 MiB. PUTFH, READ of maxIO and GETATTRs of fixed-size
// attributes past the header room: the READ is answered short, at least a
// byte and eof false, each GETATTR whole, the record within the cap. PUTFH
// and two READs of maxIO: the first short and the second whole. Each short
// READ counted once by adapter_reads_shortened_total (RFC 21 section 2.3).
func TestLoopbackAReadIsShortenedToTheRecordCap(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	big, _ := loopFiles(t, n, cl)
	data := pattern(bigSize)
	before := shortenedReads(t, n.m)

	c := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: big}).op(codeRead, &readArgs{Count: maxIO})
	for range fixedGetattrs {
		c.op(codeGetAttr, askFor(fixedAttrs...))
	}
	r := c.do(cl)
	res := c.want("PUTFH, READ and the GETATTRs", r)
	if got := res[1].read; got.EOF || len(got.Data.B) == 0 || len(got.Data.B) >= maxIO || string(got.Data.B) != string(data[:len(got.Data.B)]) {
		t.Errorf("the READ beside %d GETATTRs answered eof %v and %d bytes, want eof false and the file's first bytes, at least one and fewer than %d", fixedGetattrs, got.EOF, len(got.Data.B), maxIO)
	}
	for i, g := range res[2:] {
		if got := g.attrs; got.Mask != askFor(fixedAttrs...).Request || got.Type != typeReg || got.Size != bigSize {
			t.Fatalf("GETATTR %d answered mask %x type %d size %d, want the four asked, a regular file of %d bytes", i, got.Mask, got.Type, got.Size, bigSize)
		}
	}
	if r.size > recordCap {
		t.Errorf("the reply's record is %d bytes, past the cap of %d", r.size, recordCap)
	}
	if got := shortenedReads(t, n.m); got != before+1 {
		t.Errorf("adapter_reads_shortened_total is %v after the READ beside the GETATTRs, want %v", got, before+1)
	}

	res = newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: big}).
		op(codeRead, &readArgs{Count: maxIO}).op(codeRead, &readArgs{Offset: maxIO, Count: maxIO}).
		run(cl, "PUTFH and two READs")
	if got := res[1].read; got.EOF || len(got.Data.B) == 0 || len(got.Data.B) >= maxIO || string(got.Data.B) != string(data[:len(got.Data.B)]) {
		t.Errorf("the first of two READs answered eof %v and %d bytes, want eof false and the file's first bytes, at least one and fewer than %d", got.EOF, len(got.Data.B), maxIO)
	}
	if got := res[2].read; string(got.Data.B) != string(data[maxIO:]) {
		t.Errorf("the second of two READs answered %d bytes, want the file's last %d whole", len(got.Data.B), maxIO)
	}
	if got := shortenedReads(t, n.m); got != before+2 {
		t.Errorf("adapter_reads_shortened_total is %v after the two READs, want %v", got, before+2)
	}
}

// RFC 21 section 13's "a compound's reply under the record cap", the NFSv4.0
// compounds refused NFS4ERR_RESOURCE before any operation runs, with no
// result: PUTFH and three READs of maxIO; PUTFH, a READ, then a READDIR of
// maxcount maxIO and the GETATTRs, which leave the READ no byte; and PUTFH
// of a directory, the READDIR and the GETATTRs, which a READDIR clamped as a
// READ is would fit. None counts a shortened READ (RFC 21 section 2.3's
// READDIR decision).
func TestLoopbackCompoundsPastTheRecordCapAreRefused(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	big, _ := loopFiles(t, n, cl)
	before := shortenedReads(t, n.m)
	getattrs := func(c *loopCompound) *loopCompound {
		for range fixedGetattrs {
			c.op(codeGetAttr, askFor(fixedAttrs...))
		}
		return c
	}
	readdir := &readdirArgs{Dircount: maxIO, Maxcount: maxIO}
	for name, c := range map[string]*loopCompound{
		"PUTFH and three READs": newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: big}).
			op(codeRead, &readArgs{Count: maxIO}).op(codeRead, &readArgs{Offset: maxIO, Count: maxIO}).op(codeRead, &readArgs{Count: maxIO}),
		"PUTFH, READ, READDIR and the GETATTRs": getattrs(newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: big}).
			op(codeRead, &readArgs{Count: maxIO}).op(codeReadDir, readdir)),
		"PUTFH, READDIR and the GETATTRs": getattrs(newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: n.mem.Store.Root}).
			op(codeReadDir, readdir)),
	} {
		if r := c.do(cl); r.status != statusResource || len(r.results) != 0 {
			t.Errorf("%s: answered %d with %d results, want NFS4ERR_RESOURCE %d and none run", name, r.status, len(r.results), statusResource)
		}
	}
	if got := shortenedReads(t, n.m); got != before {
		t.Errorf("adapter_reads_shortened_total is %v after the refused compounds, want %v", got, before)
	}
}

// A GETATTR's reply is bounded by the attributes it asks, never by every
// attribute at its largest: PUTFH of the 4 KiB file, a READ of maxIO and a
// GETATTR of type and size answers the READ short, the file's 4 KiB, and the
// GETATTR whole; PUTFH and a GETATTR of every attribute NFSv4.0 serves is
// not refused (RFC 21 sections 2.3 and 13, RFC 20 section 4.7).
func TestLoopbackAGetattrIsBoundedByWhatItAsks(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	_, small := loopFiles(t, n, cl)
	res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: small}).op(codeRead, &readArgs{Count: maxIO}).
		op(codeGetAttr, askFor(bitType, bitSize)).run(cl, "PUTFH, READ and GETATTR of type and size")
	if got := res[1].read; string(got.Data.B) != string(pattern(smallSize)) || !got.EOF {
		t.Errorf("the READ answered eof %v and %d bytes, want the file's %d, eof true", got.EOF, len(got.Data.B), smallSize)
	}
	if got := res[2].attrs; got.Mask != askFor(bitType, bitSize).Request || got.Type != typeReg || got.Size != smallSize {
		t.Errorf("the GETATTR answered mask %x type %d size %d, want type and size, a regular file of %d bytes", got.Mask, got.Type, got.Size, smallSize)
	}

	var every []int
	for _, a := range served {
		if a.since == 0 && !a.setOnly {
			every = append(every, a.n)
		}
	}
	res = newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: small}).op(codeGetAttr, askFor(every...)).
		run(cl, "PUTFH and GETATTR of every attribute served")
	if got := res[1].attrs; !inMask(got.Mask[:], bitFilehandle) || got.Size != smallSize {
		t.Errorf("the GETATTR of every attribute answered mask %x size %d, want filehandle among them and size %d", got.Mask, got.Size, smallSize)
	}
}

// RFC 21 section 13's "section 8 attributes", over each minor version on a
// share of the posix name rule and one of the windows rule, each reached by
// the walk from the pseudo-root: supported_attrs holds every REQUIRED
// attribute, named_attr among them and false, never sec_label, and from
// NFSv4.1 fs_charset_cap is CONTAINS_NON_UTF8 under posix and
// ALLOWS_ONLY_UTF8 under windows (RFC 21 sections 7.3, 8.1 and 8.2). An
// NFSv4.1 or NFSv4.2 COMPOUND is opened by a SEQUENCE, as one outside a
// session is refused.
func TestLoopbackEveryRequiredAttributeIsSupported(t *testing.T) {
	b := adaptertest.Budgets()
	// The nodes' sessions charge the connection budget while they live, so the
	// check holds every other one.
	held := *b
	held.Connection = nil
	adaptertest.CheckLeaks(t, &held)
	for _, rule := range []struct {
		name    string
		mem     func(*testing.T) *memory.Service
		charset uint32
	}{{"posix", memory.New, capNonUTF8}, {"windows", memory.NewCaseInsensitive, capOnlyUTF8}} {
		n := serveLoop(t, b, rule.mem(t), Table)
		cl := n.dial(t)
		sess := newLoopSession(t, cl, fore(1<<20, 8192, 8))
		for minor := range uint32(lastMinor + 1) {
			c := newLoopCompound(t, minor).op(codePutRootFH).op(codeLookup, &lookupArgs{Name: []byte("data")})
			if minor >= from41.First {
				c.sessioned(sess)
			}
			res := c.op(codeGetAttr, askFor(bitSupportedAttrs, bitNamedAttr, bitFSCharsetCap)).
				run(cl, fmt.Sprintf("%s, minor %d", rule.name, minor))
			got := res[len(res)-1].attrs
			for _, a := range required(minor) {
				if !inMask(got.SupportedAttrs[:], a) {
					t.Errorf("%s, minor %d: supported_attrs %x lacks REQUIRED attribute %d", rule.name, minor, got.SupportedAttrs, a)
				}
			}
			if !inMask(got.Mask[:], bitNamedAttr) || got.NamedAttr {
				t.Errorf("%s, minor %d: named_attr answered %v, present %v; want present and false", rule.name, minor, got.NamedAttr, inMask(got.Mask[:], bitNamedAttr))
			}
			if inMask(got.SupportedAttrs[:], bitSecLabel) {
				t.Errorf("%s, minor %d: supported_attrs %x holds sec_label", rule.name, minor, got.SupportedAttrs)
			}
			if minor >= 1 && (!inMask(got.Mask[:], bitFSCharsetCap) || got.FSCharsetCap != rule.charset) {
				t.Errorf("%s, minor %d: fs_charset_cap answered %#x, present %v; want %#x", rule.name, minor, got.FSCharsetCap, inMask(got.Mask[:], bitFSCharsetCap), rule.charset)
			}
		}
	}
}

// RFC 21 section 13's "Appendix B directory link count", its NFSv4 steps on
// one node: a new directory reports numlinks 2; two subdirectories made in it
// 4, and a symbolic link made beside them leaves it 4; one subdirectory
// renamed into the other leaves the parent 3 and the other 3; the moved one
// removed leaves its new parent 2 and the top 3; the share's root reports 2
// and its one subdirectory (RFC 21 section 11.3 and Appendix B).
func TestLoopbackADirectorysLinkCount(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	root := n.mem.Store.Root
	links := func(what string, h vfs.Handle, want uint32) {
		t.Helper()
		res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: h}).op(codeGetAttr, askFor(bitNumlinks)).
			run(cl, "GETATTR of numlinks of "+what)
		if got := res[1].attrs; !inMask(got.Mask[:], bitNumlinks) || got.Numlinks != want {
			t.Errorf("%s: numlinks %d, present %v; want %d", what, got.Numlinks, inMask(got.Mask[:], bitNumlinks), want)
		}
	}
	mk := func(dir vfs.Handle, name string, typ createType) vfs.Handle {
		t.Helper()
		res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: dir}).
			op(codeCreate, &createArgs{ObjType: typ, ObjName: []byte(name), CreateAttrs: fattr{Mask: askFor(bitMode).Request, Mode: 0o755}}).op(codeGetFH).
			run(cl, "CREATE of "+name)
		return res[2].fh
	}
	made, err := n.mem.Create(t.Context(), n.mem.Admin(), root, []byte("top"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	top := made.Handle
	links("the new directory", top, 2)
	mk(top, "a", createType{Type: typeDir})
	sub := mk(top, "b", createType{Type: typeDir})
	links("the directory holding two subdirectories", top, 4)
	mk(top, "l", createType{Type: typeLnk, LinkData: []byte("a")})
	links("the directory after a symbolic link's create", top, 4)
	newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: top}).op(codeSaveFH).op(codePutFH, &putfhArgs{Object: sub}).
		op(codeRename, &renameArgs{OldName: []byte("a"), NewName: []byte("a")}).
		run(cl, "RENAME of a into b")
	links("the parent after the RENAME", top, 3)
	links("the subdirectory renamed into", sub, 3)
	newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: sub}).op(codeRemove, &removeArgs{Target: []byte("a")}).
		run(cl, "REMOVE of the moved directory")
	links("the moved directory's new parent after its REMOVE", sub, 2)
	links("the top directory after the REMOVE", top, 3)
	links("the share's root", root, 3)
}

// Each of several UNSTABLE WRITEs in one COMPOUND moves the change attribute
// a GETATTR after it reads, before anything commits (RFC 8881 section
// 5.8.1.4).
func TestLoopbackEveryWriteMovesTheChangeAttribute(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	made, err := n.mem.Create(t.Context(), n.mem.Admin(), n.mem.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const writes, size = 3, 10
	c := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: made.Handle}).op(codeGetAttr, askFor(bitChange))
	for i := range writes {
		c.op(codeWrite, &writeArgs{Offset: uint64(i * size), Stable: stableHow{How: unstable}, Data: make([]byte, size)}).
			op(codeGetAttr, askFor(bitChange))
	}
	res := c.run(cl, "GETATTRs between UNSTABLE WRITEs")
	for i := range writes {
		before, after := res[1+2*i].attrs.Change, res[3+2*i].attrs.Change
		if after == before {
			t.Errorf("change after WRITE %d is %d, as before it; want it moved", i, after)
		}
	}
}

// A RENAME that changes nothing, of a directory or a file onto its own name
// or of a file onto one of its hard links, answers source and target
// change_info4 whose before equals its after (RFC 7530 section 16.24.4, RFC
// 8881 section 18.26.4).
func TestLoopbackARenameThatChangesNothingLeavesTheChangeInfo(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	ctx, admin := t.Context(), n.mem.Admin()
	top, err := n.mem.Create(ctx, admin, n.mem.Store.Root, []byte("top"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Fatalf("Create top: %v", err)
	}
	parent := top.Handle
	if _, err := n.mem.Create(ctx, admin, parent, []byte("dir"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)}); err != nil {
		t.Fatalf("Create dir: %v", err)
	}
	f, err := n.mem.Create(ctx, admin, parent, []byte("file"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create file: %v", err)
	}
	if _, err := n.mem.Link(ctx, admin, parent, []byte("link"), f.Handle); err != nil {
		t.Fatalf("Link: %v", err)
	}
	for _, c := range []struct{ name, from, to string }{
		{"a directory onto itself", "dir", "dir"},
		{"a file onto itself", "file", "file"},
		{"a file onto its hard link", "file", "link"},
	} {
		res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: parent}).op(codeSaveFH).op(codePutFH, &putfhArgs{Object: parent}).
			op(codeRename, &renameArgs{OldName: []byte(c.from), NewName: []byte(c.to)}).
			run(cl, "RENAME of "+c.name)
		got := res[3].renamed
		if got.SourceCinfo.Before != got.SourceCinfo.After || got.TargetCinfo.Before != got.TargetCinfo.After {
			t.Errorf("RENAME of %s: source change_info %+v, target %+v; want each before equal to its after", c.name, got.SourceCinfo, got.TargetCinfo)
		}
	}
}

// smbCaller is a call of an SMB client connected on mem, made on the service
// directly, as the SMB adapter makes its opens.
func smbCaller(t *testing.T, mem *memory.Service) vfs.Call {
	t.Helper()
	var proto vfs.Protocol
	var recovery vfs.RecoveryKind
	if err := proto.UnmarshalText([]byte("smb")); err != nil {
		t.Fatal(err)
	}
	if err := recovery.UnmarshalText([]byte("reconnect")); err != nil {
		t.Fatal(err)
	}
	c := mem.Admin()
	c.Caps = vfs.SMBCaps
	c.Session = vfs.SessionRef{ID: 1}
	id, _, err := mem.Connect(t.Context(), c, vfs.ClientInfo{Protocol: proto, Name: []byte("pc"), Boot: [8]byte{1}, Recovery: recovery}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("the SMB client's Connect: %v", err)
	}
	c.Client = id
	return c
}

// A write through an open an SMB client made through the service, with
// every time it can suspend suspended, leaves time_modify where it was and
// moves time_metadata in an NFSv4 GETATTR: the ctime NFS reports moves on
// every change (RFC 21 sections 8.1, 11.3 and 12).
func TestLoopbackTimeMetadataMovesUnderSuspendedTimes(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	ctx, root := t.Context(), n.mem.Store.Root
	made, err := n.mem.Create(ctx, n.mem.Admin(), root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	smb := smbCaller(t, n.mem)
	open, err := n.mem.Open(ctx, smb, vfs.OpenRequest{Dir: root, Name: []byte("f"), Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData})
	if err != nil {
		t.Fatalf("the SMB open: %v", err)
	}
	if _, err := n.mem.SetAttr(ctx, smb, vfs.Target{H: made.Handle, Open: &open.Ref}, vfs.AttrChange{Suspend: ^vfs.TimeMask(0)}); err != nil {
		t.Fatalf("suspending the open's times: %v", err)
	}
	times := func(when string) fattr {
		t.Helper()
		res := newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: made.Handle}).op(codeGetAttr, askFor(bitTimeMetadata, bitTimeModify)).
			run(cl, "GETATTR of the times "+when)
		if got := res[1].attrs; got.Mask != askFor(bitTimeMetadata, bitTimeModify).Request {
			t.Fatalf("GETATTR of the times %s answered mask %x, want time_metadata and time_modify", when, got.Mask)
		}
		return res[1].attrs
	}
	before := times("before the write")
	if _, err := n.mem.Write(ctx, smb, open.Ref, 0, []byte("x"), vfs.Unstable); err != nil {
		t.Fatalf("the SMB write: %v", err)
	}
	after := times("after the write")
	if after.TimeModify != before.TimeModify {
		t.Errorf("time_modify moved from %+v to %+v through the open that suspends it", before.TimeModify, after.TimeModify)
	}
	if !later(after.TimeMetadata, before.TimeMetadata) {
		t.Errorf("time_metadata is %+v after the write, want later than %+v", after.TimeMetadata, before.TimeMetadata)
	}
}

// RFC 21 section 13's "section 9.2 change info", its NFSv4 step on one node:
// 64 CREATEs in one directory, each on its own connection and sent at once,
// each succeed and answer change_info4 with atomic false (RFC 21 sections
// 9.2 and 11.3).
func TestLoopbackParallelCreatesAreNeverAtomic(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	dir, err := n.mem.Create(t.Context(), n.mem.Admin(), n.mem.Store.Root, []byte("d"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(0o755)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	calls := make([]*loopCompound, parallel)
	clients := make([]*nfsclient.Client, parallel)
	for i := range parallel {
		calls[i] = newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: dir.Handle}).
			op(codeCreate, &createArgs{ObjType: createType{Type: typeDir}, ObjName: fmt.Appendf(nil, "c%d", i)})
		clients[i] = n.dial(t)
	}
	replies, errs := make([]nfsclient.Reply, parallel), make([]error, parallel)
	ctx, start := loopWithin(t), make(chan struct{})
	var wg sync.WaitGroup
	for i := range parallel {
		call := calls[i].call()
		wg.Go(func() {
			<-start
			replies[i], errs[i] = clients[i].Do(ctx, call)
		})
	}
	close(start)
	wg.Wait()
	for i := range parallel {
		if errs[i] != nil {
			t.Fatalf("CREATE %d: %v", i, errs[i])
		}
		res := calls[i].want(fmt.Sprintf("CREATE %d", i), calls[i].decode(replies[i]))
		if res[1].cinfo.Atomic {
			t.Errorf("CREATE %d answered change_info4 %+v, want atomic false", i, res[1].cinfo)
		}
	}
}

// The arguments the NFSv4.1 operations below are sent with, laid out as RFC
// 8881 section 18 has them: a device ID's size (section 3.3.14), the files
// layout type (section 3.3.13), the read iomode (section 3.3.20), a return of
// every layout (section 18.44.1), a verifier's size (section 3.1), the
// current filehandle's SECINFO_NO_NAME style (section 18.45.1), and XDR's
// FALSE (RFC 4506 section 4.4).
const (
	deviceIDSize = 16 // NFS4_DEVICEID4_SIZE
	layoutFiles  = 1  // LAYOUT4_NFSV4_1_FILES
	iomodeRead   = 1  // LAYOUTIOMODE4_READ
	returnAll    = 3  // LAYOUTRETURN4_ALL
	verifierSize = 8  // NFS4_VERIFIER_SIZE
	styleCurrent = 0  // SECINFO_STYLE4_CURRENT_FH
	xdrFalse     = 0
)

// join is the bytes of each of parts in turn.
func join(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// Each NFSv4.1 operation this server holds a row for, sent under NFSv4.0
// after PUTROOTFH with arguments NFSv4.1 lays out, is answered
// NFS4ERR_OP_ILLEGAL with OP_ILLEGAL as its result's operation, the COMPOUND
// ending there; SECINFO_NO_NAME, the one with arguments of its own, sent with
// none, the same, with a GETATTR after it, as the last member, and with a
// GETATTR of a three-word bitmap after it: its version is judged before its
// arguments are read, so it takes every byte after its code (RFC 21 section
// 11.5, RFC 8881 section 16.2.3).
func TestLoopbackNFSv41OperationsAreIllegalUnderNFSv40(t *testing.T) {
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	n := serveLoop(t, b, memory.New(t), Table)
	cl := n.dial(t)
	for _, c := range []struct {
		name string
		call *loopCompound
	}{
		{"GETDEVICEINFO", newLoopCompound(t, 0).op(codePutRootFH).raw(codeGetDeviceInfo,
			join(make([]byte, deviceIDSize), words(layoutFiles, 0, 0)))}, // gdia_maxcount, an empty gdia_notify_types
		{"GETDEVICELIST", newLoopCompound(t, 0).op(codePutRootFH).raw(codeGetDeviceList,
			join(words(layoutFiles, 0), hyper(0), make([]byte, verifierSize)))}, // gdla_maxdevices, gdla_cookie, gdla_cookieverf
		{"LAYOUTCOMMIT", newLoopCompound(t, 0).op(codePutRootFH).raw(codeLayoutCommit,
			join(hyper(0), hyper(0), words(xdrFalse), anonymous, words(xdrFalse, xdrFalse, layoutFiles), opaque(nil)))},
		{"LAYOUTGET", newLoopCompound(t, 0).op(codePutRootFH).raw(codeLayoutGet,
			join(words(xdrFalse, layoutFiles, iomodeRead), hyper(0), hyper(0), hyper(0), anonymous, words(0)))},
		{"LAYOUTRETURN", newLoopCompound(t, 0).op(codePutRootFH).raw(codeLayoutReturn,
			words(xdrFalse, layoutFiles, iomodeRead, returnAll))},
		{"SECINFO_NO_NAME", newLoopCompound(t, 0).op(codePutRootFH).op(codeSecInfoNoName, &secinfoNoNameArgs{Style: styleCurrent})},
		{"SET_SSV", newLoopCompound(t, 0).op(codePutRootFH).raw(codeSetSSV, join(opaque(nil), opaque(nil)))},
		// SECINFO_NO_NAME's style takes GETATTR's code, so this case answers the
		// same whether a member is decoded before its minor version is checked
		// or after: it shows the version's refusal, not the order of the two,
		// which the two cases after it show.
		{"SECINFO_NO_NAME with no arguments, a GETATTR after it", newLoopCompound(t, 0).op(codePutRootFH).op(codeSecInfoNoName).
			op(codeGetAttr, askFor(bitType))},
		// Decoded before its version is checked, the last member runs out of
		// bytes for its style and is answered NFS4ERR_BADXDR.
		{"SECINFO_NO_NAME with no arguments, the last member", newLoopCompound(t, 0).op(codePutRootFH).op(codeSecInfoNoName)},
		// suppattr_exclcreat is numbered in a bitmap4's third word. With every
		// member decoded before any member's version is checked, the style takes
		// GETATTR's code, the bitmap's length is read as ACCESS's code, ACCESS's
		// mask takes the bitmap's first word, and the two words left trail the
		// last member, so the COMPOUND is refused whole with GARBAGE_ARGS.
		{"SECINFO_NO_NAME with no arguments, a GETATTR of a three-word bitmap after it", newLoopCompound(t, 0).op(codePutRootFH).op(codeSecInfoNoName).
			raw(codeGetAttr, bitmap(bitType, bitSuppattrExclcreat))},
	} {
		r := c.call.do(cl)
		if r.status != statusOpIllegal || len(r.results) != 2 || r.results[0].op != codePutRootFH || r.results[0].status != statusOK {
			t.Errorf("%s: answered %d with results %v, want NFS4ERR_OP_ILLEGAL after PUTROOTFH's NFS4_OK, nothing after", c.name, r.status, r.results)
			continue
		}
		if got := r.results[1]; got.op != codeIllegal || got.status != statusOpIllegal {
			t.Errorf("%s: the result is operation %d status %d, want OP_ILLEGAL %d, NFS4ERR_OP_ILLEGAL %d", c.name, got.op, got.status, codeIllegal, statusOpIllegal)
		}
	}
}
