package node_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The NFSv4 numbers these rows send and read: COMPOUND's version and
// procedure, the operation codes (RFC 8881 section 18, RFC 7862 section 15),
// the statuses, READ_PLUS's content kinds and FILE_SYNC4, which NFSv3's
// stable_how shares (RFC 1813 section 3.3.7).
const (
	nfsV4         = 4
	procCompound  = 1
	minor42       = 2
	op4PutFH      = 22
	op4Read       = 25
	op4SaveFH     = 32
	op4Write      = 38
	op4ExchangeID = 42
	op4CreateSess = 43
	op4Sequence   = 53
	op4Reclaimed  = 58 // RECLAIM_COMPLETE
	op4Allocate   = 59
	op4Copy       = 60
	op4ReadPlus   = 68
	op4Clone      = 71

	nfs4OK         = 0
	nfs4ErrIO      = 5
	nfs4ErrNotSupp = 10004
	nfs4ErrDelay   = 10008
	nfs3ErrJukebox = 10008

	contentData = 0 // NFS4_CONTENT_DATA
	contentHole = 1 // NFS4_CONTENT_HOLE
	fileSync    = 2 // FILE_SYNC4, and NFSv3's FILE_SYNC
)

// The widths of what these rows read and write: an XDR word and hyper, a
// session ID, a stateid's other field and a verifier (RFC 8881 section 3.2),
// and SEQUENCE4resok past its session ID, five words (section 18.46.2).
const (
	xdrWord        = 4
	xdrHyper       = 8
	sessionIDLen   = 16
	stateOtherLen  = 12
	verifierLen    = 8
	sequenceResLen = sessionIDLen + 5*xdrWord
)

// CREATE_SESSION's channel attributes (RFC 8881 section 18.36.1) past the
// slots: requests and replies of 1 MiB and 64 KiB more, which a READ of
// readChunk and a WRITE of as much fit in, replies cached up to 4 KiB, 16
// operations a COMPOUND; the back channel the least a server takes, one
// slot, though no flag asks for one.
const (
	foreMaxMessage = 1<<20 + 64<<10
	foreMaxCached  = 4 << 10
	foreMaxOps     = 16
	backMaxMessage = 4 << 10
	backMaxOps     = 2
	backSlots      = 1
	cbProgram      = 0x40000000 // the first of the transient range (RFC 5531 section 7.3)
	authSysFlavour = 1
)

// readChunk is the most one READ or WRITE of these rows moves: under the
// scripted client's record cap with a reply's headers.
const readChunk = 512 << 10

// heldBackstop bounds every wait on the node: an event that does not come
// within it fails the row naming the event, rather than hang the test.
const heldBackstop = 30 * time.Second

// cloneNode is a node built with nodetest.Faults serving NFS on loopback,
// with one share, /clones, that everyone may read and write, squashing
// nobody, so root lays its files out and every row's client writes them.
type cloneNode struct {
	h    *nodetest.Harness
	sh   entity.Share
	root vfs.Handle
}

// newCloneNode starts the node. adaptertest.CheckLeaks runs first, so its
// check follows the node's stop.
func newCloneNode(t *testing.T) *cloneNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	h := nodetest.New(t, nodetest.Faults())
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	configure(t, h, storeA)
	sh := createShare(t, h, "clones", storeA)
	cp := h.Store().ControlPlane()
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant everyone the share: %v", err)
	}
	pol, err := cp.ExportPolicy(t.Context(), sh.ID)
	if err != nil {
		t.Fatalf("read the share's export policy: %v", err)
	}
	pol.Squash = entity.SquashNone
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("write the share's export policy: %v", err)
	}
	started(t, h)
	caughtUp(t, h)
	return &cloneNode{h: h, sh: sh, root: entity.NewHandle(sh.ID, sh.Root)}
}

// file creates the regular file name in the share's root as root, mode
// 0666, and writes data at 0 FILE_SYNC, through the service, in writes of
// readChunk.
func (n *cloneNode) file(t *testing.T, name string, data []byte) vfs.Handle {
	t.Helper()
	fs := n.h.Node().Service()
	f, err := fs.Create(t.Context(), rootCall(), n.root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	n.put(t, f.Handle, 0, data)
	return f.Handle
}

// put writes data into h at off FILE_SYNC through the service, in writes of
// readChunk, so each lands a record of its own.
func (n *cloneNode) put(t *testing.T, h vfs.Handle, off int64, data []byte) {
	t.Helper()
	fs := n.h.Node().Service()
	for at := 0; at < len(data); at += readChunk {
		p := data[at:min(at+readChunk, len(data))]
		if _, err := fs.Write(t.Context(), rootCall(), vfs.Anonymous(h), off+int64(at), p, vfs.FileSync); err != nil {
			t.Fatalf("write %d bytes at %d: %v", len(p), off+int64(at), err)
		}
	}
}

// dial is the scripted client on the node's NFS port, closed when the test
// ends.
func (n *cloneNode) dial(t *testing.T) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.Dial(t.Context(), nfsAt(t, n.h))
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// rootSys is AUTH_SYS as root, whom the share does not squash.
var rootSys = nfsclient.AuthSys(0, 0)

// xids hands every call of these rows its transaction ID, unique in the
// process, as several rows' connections are open at once.
var xids atomic.Uint32

// rpcAnswer is one call's reply, or what stopped it being read.
type rpcAnswer struct {
	rep nfsclient.Reply
	err error
}

// sendRPC sends call on c and reads its reply on a goroutine of its own, which
// ends once the reply is read or c is closed: the channel yields it once.
func sendRPC(t *testing.T, c *nfsclient.Client, call nfsclient.Call) <-chan rpcAnswer {
	t.Helper()
	if err := c.Send(nfsclient.Encode(xids.Add(1), call)); err != nil {
		t.Fatalf("send procedure %d of program %d: %v", call.Proc, call.Prog, err)
	}
	ch := make(chan rpcAnswer, 1)
	go func() {
		rec, err := c.Read(t.Context())
		if err != nil {
			ch <- rpcAnswer{err: err}
			return
		}
		rep, err := nfsclient.Decode(rec)
		ch <- rpcAnswer{rep, err}
	}()
	return ch
}

// replyOf waits for ch's reply, at most heldBackstop, and answers an
// accepted reply's body, failing the test naming what on anything else.
func replyOf(t *testing.T, ch <-chan rpcAnswer, what string) []byte {
	t.Helper()
	select {
	case a := <-ch:
		if a.err != nil || a.rep.Denied || a.rep.Stat != 0 {
			t.Fatalf("%s: reply %+v, %v; want an accepted reply", what, a.rep, a.err)
		}
		return a.rep.Body
	case <-time.After(heldBackstop):
		t.Fatalf("%s: no reply within %v", what, heldBackstop)
		return nil
	}
}

// unanswered fails the test if ch already holds a reply: what has been
// answered while it should be held.
func unanswered(t *testing.T, ch <-chan rpcAnswer, what string) {
	t.Helper()
	select {
	case a := <-ch:
		t.Fatalf("%s answered while it should be held: %+v, %v", what, a.rep, a.err)
	default:
	}
}

// compound4 is the NFSv4 COMPOUND call of minor version 2 carrying ops, as
// root.
func compound4(ops ...[]byte) nfsclient.Call {
	var w nfswire.Writer
	w.String("")
	w.Uint32(minor42)
	w.Uint32(uint32(len(ops)))
	args := w.Bytes()
	for _, op := range ops {
		args = append(args, op...)
	}
	return nfsclient.Call{Prog: progNFS, Vers: nfsV4, Proc: procCompound, Cred: rootSys, Args: args}
}

// result4 reads a COMPOUND's reply: its status and, when NFS4_OK, a reader at
// its last operation's result past that result's status. The operations
// before the last are SEQUENCE, PUTFH and SAVEFH alone, whose results it
// skips.
func result4(t *testing.T, body []byte, what string) (uint32, *nfswire.Reader) {
	t.Helper()
	r := nfswire.NewReader(body)
	status, err := r.Uint32()
	if err != nil {
		t.Fatalf("%s: the COMPOUND's status: %v", what, err)
	}
	if _, err := r.Opaque(); err != nil {
		t.Fatalf("%s: the COMPOUND's tag: %v", what, err)
	}
	n, err := r.Uint32()
	if err != nil {
		t.Fatalf("%s: the result count: %v", what, err)
	}
	if status != nfs4OK {
		return status, nil
	}
	for i := range n {
		code, err := r.Uint32()
		if err != nil {
			t.Fatalf("%s: result %d's operation: %v", what, i, err)
		}
		if _, err := r.Uint32(); err != nil {
			t.Fatalf("%s: result %d's status: %v", what, i, err)
		}
		if i == n-1 {
			return status, r
		}
		switch code {
		case op4Sequence:
			if _, err := r.Fixed(sequenceResLen); err != nil {
				t.Fatalf("%s: SEQUENCE's result: %v", what, err)
			}
		case op4PutFH, op4SaveFH:
		default:
			t.Fatalf("%s: a result of operation %d before the last", what, code)
		}
	}
	t.Fatalf("%s: a COMPOUND of no results", what)
	return 0, nil
}

// u32 and u64 read one word or hyper, failing the test naming what.
func u32(t *testing.T, r *nfswire.Reader, what string) uint32 {
	t.Helper()
	v, err := r.Uint32()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return v
}

func u64(t *testing.T, r *nfswire.Reader, what string) uint64 {
	t.Helper()
	v, err := r.Uint64()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return v
}

// anonymous writes the anonymous stateid, all zeros (RFC 8881 section
// 8.2.3), which these rows read and write with, holding no open.
func anonymous(w *nfswire.Writer) {
	w.Uint32(0)
	w.Fixed(make([]byte, stateOtherLen))
}

// putFH, saveFH: PUTFH of h and SAVEFH.
func putFH(h vfs.Handle) []byte {
	var w nfswire.Writer
	w.Uint32(op4PutFH)
	w.Opaque(h)
	return w.Bytes()
}

func saveFH() []byte {
	var w nfswire.Writer
	w.Uint32(op4SaveFH)
	return w.Bytes()
}

// write4 is WRITE4args (RFC 8881 section 18.32.1) of data at off, FILE_SYNC4.
func write4(off uint64, data []byte) []byte {
	var w nfswire.Writer
	w.Uint32(op4Write)
	anonymous(&w)
	w.Uint64(off)
	w.Uint32(fileSync)
	w.Opaque(data)
	return w.Bytes()
}

// read4 is READ4args (section 18.22.1), or READ_PLUS4args, the same
// (RFC 7862 section 15.10.1), as code says.
func read4(code uint32, off uint64, count uint32) []byte {
	var w nfswire.Writer
	w.Uint32(code)
	anonymous(&w)
	w.Uint64(off)
	w.Uint32(count)
	return w.Bytes()
}

// span4 is CLONE4args or COPY4args' fixed part (RFC 7862 sections 15.13.1
// and 15.2.1): both stateids, both offsets, the count; COPY's then asks a
// consecutive, synchronous copy of no other server.
func span4(code uint32, srcOff, dstOff, count uint64) []byte {
	var w nfswire.Writer
	w.Uint32(code)
	anonymous(&w)
	anonymous(&w)
	w.Uint64(srcOff)
	w.Uint64(dstOff)
	w.Uint64(count)
	if code == op4Copy {
		w.Uint32(1) // ca_consecutive
		w.Uint32(1) // ca_synchronous
		w.Uint32(0) // ca_source_server: none
	}
	return w.Bytes()
}

// allocate4 is ALLOCATE4args (RFC 7862 section 15.1.1).
func allocate4(off, n uint64) []byte {
	var w nfswire.Writer
	w.Uint32(op4Allocate)
	anonymous(&w)
	w.Uint64(off)
	w.Uint64(n)
	return w.Bytes()
}

// session41 is one client's NFSv4.2 session on the node: its ID, and each
// fore-channel slot's next sequence ID.
type session41 struct {
	n   *cloneNode
	id  [sessionIDLen]byte
	mu  sync.Mutex
	seq []uint32
}

// session sets a client up under owner with a session of slots fore-channel
// slots: EXCHANGE_ID, CREATE_SESSION, then RECLAIM_COMPLETE, the client's
// first act after a fresh start (RFC 8881 section 18.51.3). A session the
// server grants fewer slots than asked fails the test.
func (n *cloneNode) session(t *testing.T, owner string, slots uint32) *session41 {
	t.Helper()
	c := n.dial(t)

	// EXCHANGE_ID4args (section 18.35.1): a verifier, the owner, no flags,
	// SP4_NONE and no implementation ID.
	var w nfswire.Writer
	w.Uint32(op4ExchangeID)
	w.Fixed([]byte("t16clone"))
	w.String(owner)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	st, r := result4(t, replyOf(t, sendRPC(t, c, compound4(w.Bytes())), "EXCHANGE_ID"), "EXCHANGE_ID")
	if st != nfs4OK {
		t.Fatalf("EXCHANGE_ID of %s: status %d, want NFS4_OK", owner, st)
	}
	clientID := u64(t, r, "EXCHANGE_ID's client ID")
	csSeq := u32(t, r, "EXCHANGE_ID's sequence ID")

	// CREATE_SESSION4args (section 18.36.1): no flags, the two channels, the
	// callback program and one AUTH_SYS security parameter as root.
	w = nfswire.Writer{}
	w.Uint32(op4CreateSess)
	w.Uint64(clientID)
	w.Uint32(csSeq)
	w.Uint32(0)
	for _, ch := range [][5]uint32{
		{foreMaxMessage, foreMaxMessage, foreMaxCached, foreMaxOps, slots},
		{backMaxMessage, backMaxMessage, 0, backMaxOps, backSlots},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, v := range ch {
			w.Uint32(v)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1)
	w.Uint32(authSysFlavour)
	w.Uint32(0) // stamp
	w.String("")
	w.Uint32(0) // uid
	w.Uint32(0) // gid
	w.Uint32(0) // no other gids
	st, r = result4(t, replyOf(t, sendRPC(t, c, compound4(w.Bytes())), "CREATE_SESSION"), "CREATE_SESSION")
	if st != nfs4OK {
		t.Fatalf("CREATE_SESSION of %d slots: status %d, want NFS4_OK", slots, st)
	}
	s := &session41{n: n, seq: make([]uint32, slots)}
	id, err := r.Fixed(sessionIDLen)
	if err != nil {
		t.Fatalf("CREATE_SESSION's session ID: %v", err)
	}
	copy(s.id[:], id)
	// csr_sequence, csr_flags, then the fore channel: header padding, the
	// two sizes, the cached size, the operations and the slots.
	if _, err := r.Fixed(7 * xdrWord); err != nil {
		t.Fatalf("CREATE_SESSION's fore channel: %v", err)
	}
	if got := u32(t, r, "CREATE_SESSION's fore-channel slots"); got != slots {
		t.Fatalf("CREATE_SESSION granted %d fore-channel slots, want the %d asked", got, slots)
	}

	var rc nfswire.Writer
	rc.Uint32(op4Reclaimed)
	rc.Uint32(0) // rca_one_fs false
	if st, _ := s.do(t, 0, "RECLAIM_COMPLETE", rc.Bytes()); st != nfs4OK {
		t.Fatalf("RECLAIM_COMPLETE: status %d, want NFS4_OK", st)
	}
	return s
}

// sequence is SEQUENCE4args on slot at its next sequence ID, no other slot
// in use above slots-1, cachethis false (RFC 8881 section 18.46.1).
func (s *session41) sequence(slot uint32) []byte {
	s.mu.Lock()
	s.seq[slot]++
	seq := s.seq[slot]
	s.mu.Unlock()
	var w nfswire.Writer
	w.Uint32(op4Sequence)
	w.Fixed(s.id[:])
	w.Uint32(seq)
	w.Uint32(slot)
	w.Uint32(uint32(len(s.seq) - 1))
	w.Uint32(0)
	return w.Bytes()
}

// start sends SEQUENCE on slot then ops on a connection of its own, which
// the session binds at its first SEQUENCE (RFC 8881 section 2.10.3.1, under
// SP4_NONE), and answers the reply's channel.
func (s *session41) start(t *testing.T, slot uint32, ops ...[]byte) <-chan rpcAnswer {
	t.Helper()
	return sendRPC(t, s.n.dial(t), compound4(append([][]byte{s.sequence(slot)}, ops...)...))
}

// do runs SEQUENCE on slot then ops, and answers result4's reading of the
// reply.
func (s *session41) do(t *testing.T, slot uint32, what string, ops ...[]byte) (uint32, *nfswire.Reader) {
	t.Helper()
	return result4(t, replyOf(t, s.start(t, slot, ops...), what), what)
}

// read is n bytes of h from off, read with READs of at most readChunk on
// slot, short at the file's end; a status but NFS4_OK fails the test.
func (s *session41) read(t *testing.T, slot uint32, h vfs.Handle, off, n int64, what string) []byte {
	t.Helper()
	var out []byte
	for int64(len(out)) < n {
		k := min(n-int64(len(out)), readChunk)
		st, r := s.do(t, slot, what, putFH(h), read4(op4Read, uint64(off)+uint64(len(out)), uint32(k)))
		if st != nfs4OK {
			t.Fatalf("%s: READ at %d: status %d, want NFS4_OK", what, off+int64(len(out)), st)
		}
		eof := u32(t, r, what+": READ's eof")
		data, err := r.Opaque()
		if err != nil {
			t.Fatalf("%s: READ's data: %v", what, err)
		}
		out = append(out, data...)
		if eof != 0 || len(data) == 0 {
			break
		}
	}
	return out
}

// clone sends CLONE of n bytes of src from 0 into dst at 0 on slot 0.
func (s *session41) clone(t *testing.T, src, dst vfs.Handle, n uint64) <-chan rpcAnswer {
	t.Helper()
	return s.start(t, 0, putFH(src), saveFH(), putFH(dst), span4(op4Clone, 0, 0, n))
}

// status4 is a COMPOUND reply's status.
func status4(t *testing.T, body []byte, what string) uint32 {
	t.Helper()
	st, _ := result4(t, body, what)
	return st
}

// write3 is WRITE3args (RFC 1813 section 3.3.7) of data to fh at off,
// FILE_SYNC.
func write3(fh vfs.Handle, off uint64, data []byte) nfsclient.Call {
	args := binary.BigEndian.AppendUint64(xdrOpaque(fh), off)
	args = binary.BigEndian.AppendUint32(args, uint32(len(data)))
	args = binary.BigEndian.AppendUint32(args, fileSync)
	return nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procWrite, Cred: rootSys, Args: append(args, xdrOpaque(data)...)}
}

// inFlight is how many requests the node's adapters count admitted and not
// yet answered, over every protocol: what a held call is counted as.
func inFlight(t *testing.T, h *nodetest.Harness) float64 {
	t.Helper()
	mfs, err := h.Metrics().Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_adapter_requests_in_flight" {
			continue
		}
		for _, m := range mf.GetMetric() {
			sum += m.GetGauge().GetValue()
		}
	}
	return sum
}

// awaitInFlight polls the node until it counts want requests in flight, at
// most heldBackstop: the signal that the calls a row sent are held, none of
// them answered.
func awaitInFlight(t *testing.T, h *nodetest.Harness, want float64, what string) {
	t.Helper()
	deadline := time.Now().Add(heldBackstop)
	for {
		got := inFlight(t, h)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v requests in flight after %v, want %v", what, got, heldBackstop, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// reached waits for hold to be reached, at most heldBackstop.
func reached(t *testing.T, hold *kit.Hold, what string) {
	t.Helper()
	select {
	case <-hold.Reached():
	case <-time.After(heldBackstop):
		t.Fatalf("%s: the hold was not reached within %v", what, heldBackstop)
	}
}

// fillOf is n bytes that no other offset of the same pattern repeats
// within 251 bytes, seeded so two files' patterns differ.
func fillOf(n int, seed byte) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i%251) ^ seed
	}
	return p
}

// cloneSize is the source the small rows clone: 1 MiB, journal-held, so
// the clone copies it through the journal.
const cloneSize = 1 << 20

// spared waits until the journal's spare pool lets a clone reserve: a CLONE
// of a small file is sent on s until it is not NFS4ERR_DELAY, the answer of
// a reservation that finds the spares still being made. Each retry is a poll
// of that condition.
func (n *cloneNode) spared(t *testing.T, s *session41) {
	t.Helper()
	src, dst := n.file(t, "spared-src", fillOf(4<<10, 'p')), n.file(t, "spared-dst", nil)
	deadline := time.Now().Add(heldBackstop)
	for {
		st := status4(t, replyOf(t, s.clone(t, src, dst, 4<<10), "the CLONE that waits for the spares"), "the CLONE that waits for the spares")
		if st == nfs4OK {
			return
		}
		if st != nfs4ErrDelay || time.Now().After(deadline) {
			t.Fatalf("a CLONE of 4 KiB while the spares are made: status %d, want NFS4_OK once they are, within %v", st, heldBackstop)
		}
		time.Sleep(time.Millisecond)
	}
}

// cloneHold holds the running clone at the first journal write it makes,
// as an event rather than by its size: armed just before the CLONE is sent,
// with nothing else writing the journal, the first write to a segment is
// the clone's. Hold would park every write it matches, a held WRITE's
// own included.
func (n *cloneNode) cloneHold(t *testing.T) *kit.Hold {
	t.Helper()
	return n.h.Seam().HoldFirst(t, kit.OpWrite, "*.seg")
}

// RFC 21 section 13's "hold budget (1 node)", its NFSv3 step, and N22's
// held I/O on one node: an NFSv3 WRITE into the source of a CLONE that is
// running is held, counted in flight with no reply until the clone may go
// on, then answered NFS3_OK, never NFS3ERR_JUKEBOX, which would be the
// answer of a WRITE refused at once for want of a session to hold it. The
// destination then reads the source as it was before the WRITE.
func TestNFSv3WriteIntoARunningClonesSourceIsHeld(t *testing.T) {
	n := newCloneNode(t)
	const size = cloneSize
	want := fillOf(size, 's')
	src, dst := n.file(t, "src", want), n.file(t, "dst", nil)
	s := n.session(t, "clone-v3", 1)
	n.spared(t, s)

	hold := n.cloneHold(t)
	cloned := s.clone(t, src, dst, size)
	reached(t, hold, "the CLONE's first journal write")
	wrote := sendRPC(t, n.dial(t), write3(src, 0, []byte("held")))
	awaitInFlight(t, n.h, 2, "the CLONE and the NFSv3 WRITE into its source")
	unanswered(t, wrote, "the NFSv3 WRITE into the running clone's source")
	hold.Release()

	if st := status4(t, replyOf(t, cloned, "the CLONE"), "the CLONE"); st != nfs4OK {
		t.Errorf("the CLONE: status %d, want NFS4_OK", st)
	}
	body := replyOf(t, wrote, "the NFSv3 WRITE")
	if st := binary.BigEndian.Uint32(body); st != nfs3OK {
		t.Errorf("the NFSv3 WRITE held behind the clone: status %d, want NFS3_OK (%d), not NFS3ERR_JUKEBOX (%d)", st, nfs3OK, nfs3ErrJukebox)
	}
	if got := s.read(t, 0, dst, 0, size, "the destination"); !bytes.Equal(got, want) {
		t.Errorf("the destination after the clone: %d bytes, equal to the source before the WRITE: %t; want the %d bytes of the source before it", len(got), bytes.Equal(got, want), size)
	}
	if got := s.read(t, 0, src, 0, 4, "the source"); string(got) != "held" {
		t.Errorf("the source's first bytes after the held WRITE: %q, want %q", got, "held")
	}
}

// RFC 21 section 13's "NFSv4.2" steps other than xfstests: READ_PLUS over a
// file with a hole between two runs of data reads the data, and zeros where
// the hole is, from segment to segment to the end of the file; ALLOCATE is
// NFS4ERR_NOTSUPP.
func TestNFSReadPlusReadsZerosInTheHolesAndAllocateIsNotSupp(t *testing.T) {
	n := newCloneNode(t)
	const (
		run  = 64 << 10
		hole = 1 << 20
	)
	head, tail := fillOf(run, 'h'), fillOf(run, 't')
	f := n.file(t, "sparse", head)
	n.put(t, f, run+hole, tail)
	want := append(append(append([]byte{}, head...), make([]byte, hole)...), tail...)
	s := n.session(t, "readplus", 1)

	var got []byte
	var holes int
	for eof := false; !eof; {
		st, r := s.do(t, 0, "READ_PLUS", putFH(f), read4(op4ReadPlus, uint64(len(got)), readChunk))
		if st != nfs4OK {
			t.Fatalf("READ_PLUS at %d: status %d, want NFS4_OK", len(got), st)
		}
		eof = u32(t, r, "READ_PLUS's eof") != 0
		for range u32(t, r, "READ_PLUS's segment count") {
			kind := u32(t, r, "a segment's kind")
			off := u64(t, r, "a segment's offset")
			if off != uint64(len(got)) {
				t.Fatalf("READ_PLUS at %d answered a segment at %d", len(got), off)
			}
			switch kind {
			case contentData:
				data, err := r.Opaque()
				if err != nil {
					t.Fatalf("a data segment's bytes: %v", err)
				}
				got = append(got, data...)
			case contentHole:
				holes++
				got = append(got, make([]byte, u64(t, r, "a hole's length"))...)
			default:
				t.Fatalf("READ_PLUS at %d: a segment of kind %d", off, kind)
			}
		}
		if len(got) > len(want) {
			break
		}
	}
	if !bytes.Equal(got, want) {
		t.Errorf("READ_PLUS over the sparse file: %d bytes, equal to its data and zeros in the hole: %t; want %d", len(got), bytes.Equal(got, want), len(want))
	}
	t.Logf("READ_PLUS answered %d hole segments", holes)

	if st, _ := s.do(t, 0, "ALLOCATE", putFH(f), allocate4(0, run)); st != nfs4ErrNotSupp {
		t.Errorf("ALLOCATE: status %d, want NFS4ERR_NOTSUPP (%d)", st, nfs4ErrNotSupp)
	}
}

// RFC 21 section 13's "hold budget (1 node)", its NFSv4.1 steps: on a
// session of 16 fore-channel slots, WRITEs from 8 slots into a running
// CLONE's source hold 4, counted in flight with no reply, the other 4
// answered NFS4ERR_DELAY at once, while a READ of another file is served; on
// a session of 2 slots, 1 is held. Each held WRITE is answered NFS4_OK once
// the clone ends. A budget rounding to 0 refuses them all at once; one not
// bounded by the slots holds them all.
func TestNFSHoldBudgetIsAQuarterOfTheSessionsSlots(t *testing.T) {
	for _, c := range []struct{ slots, writes, places uint32 }{
		{slots: 16, writes: 8, places: 4},
		{slots: 2, writes: 2, places: 1},
	} {
		t.Run(fmt.Sprintf("%d slots", c.slots), func(t *testing.T) {
			n := newCloneNode(t)
			const size = cloneSize
			src, dst := n.file(t, "src", fillOf(size, 's')), n.file(t, "dst", nil)
			other := n.file(t, "other", []byte("another file"))
			cs := n.session(t, "cloner", 1)
			n.spared(t, cs)
			s := n.session(t, "writer", c.slots)

			hold := n.cloneHold(t)
			cloned := cs.clone(t, src, dst, size)
			reached(t, hold, "the CLONE's first journal write")
			var writes []<-chan rpcAnswer
			for slot := range c.writes {
				writes = append(writes, s.start(t, slot, putFH(src), write4(uint64(slot), []byte{'w'})))
			}
			// The refused WRITEs answer at once; the held ones stay counted.
			refused := map[int]bool{}
			deadline := time.Now().Add(heldBackstop)
			for len(refused) < int(c.writes-c.places) || inFlight(t, n.h) != float64(c.places+1) {
				for i, w := range writes {
					if refused[i] {
						continue
					}
					select {
					case a := <-w:
						if a.err != nil {
							t.Fatalf("WRITE from slot %d: %v", i, a.err)
						}
						if st := status4(t, a.rep.Body, "a WRITE past the places"); st != nfs4ErrDelay {
							t.Errorf("%d slots: WRITE from slot %d answered %d while the clone runs, want NFS4ERR_DELAY (%d) or held", c.slots, i, st, nfs4ErrDelay)
						}
						refused[i] = true
					default:
					}
				}
				if len(refused) > int(c.writes-c.places) {
					t.Fatalf("%d slots: %d of %d WRITEs answered at once, want %d held", c.slots, len(refused), c.writes, c.places)
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d slots: after %v, %d WRITEs refused and %v requests in flight; want %d refused and %d in flight, the CLONE and %d held", c.slots, heldBackstop, len(refused), inFlight(t, n.h), c.writes-c.places, c.places+1, c.places)
				}
				time.Sleep(time.Millisecond)
			}
			// A refused WRITE's slot is free for the READ.
			for i := range writes {
				if !refused[i] {
					continue
				}
				if got := s.read(t, uint32(i), other, 0, int64(len("another file")), "another file"); string(got) != "another file" {
					t.Errorf("%d slots: a READ of another file while the WRITEs are held: %q, want %q", c.slots, got, "another file")
				}
				break
			}
			hold.Release()

			if st := status4(t, replyOf(t, cloned, "the CLONE"), "the CLONE"); st != nfs4OK {
				t.Errorf("the CLONE: status %d, want NFS4_OK", st)
			}
			for i, w := range writes {
				if refused[i] {
					continue
				}
				if st := status4(t, replyOf(t, w, "a held WRITE"), "a held WRITE"); st != nfs4OK {
					t.Errorf("%d slots: held WRITE from slot %d once the clone ended: status %d, want NFS4_OK", c.slots, i, st)
				}
			}
		})
	}
}
