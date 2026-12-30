package node_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The NFSv4.2 numbers these rows send and read beyond those the durability
// rows' calls share: the minor version, the operation codes (RFC 7862 section
// 15), the one status they need and READ_PLUS's content kinds.
const (
	minor42        = 2
	op4SaveFH      = 32
	op4Allocate    = 59
	op4Copy        = 60
	op4ReadPlus    = 68
	op4Clone       = 71
	nfs4ErrNotSupp = 10004

	contentData = 0 // NFS4_CONTENT_DATA
	contentHole = 1 // NFS4_CONTENT_HOLE
)

// CREATE_SESSION's channel attributes (RFC 8881 section 18.36.1) past the
// slots: requests and replies of 1 MiB and 64 KiB more, which a READ of
// readChunk and a WRITE of as much fit in, and the back channel the least a
// server takes, one slot, though no flag asks for one.
const (
	foreMaxMessage = 1<<20 + 64<<10
	backMaxMessage = 4 << 10
	backSlots      = 1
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
	return buildCloneNode(t)
}

// newLargeCloneNode starts the node for a row that writes GiBs: the leak
// check still runs, with the heap slack a 4 GiB journal's index and buffers
// need over the default.
func newLargeCloneNode(t *testing.T) *cloneNode {
	t.Helper()
	prof.Watch(t, prof.Options{HeapSlack: 256 << 20})
	return buildCloneNode(t)
}

// buildCloneNode builds and starts the node newCloneNode and newLargeCloneNode
// wrap with their leak check.
func buildCloneNode(t *testing.T) *cloneNode {
	t.Helper()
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
		return bodyOf(t, a, what)
	case <-time.After(heldBackstop):
		t.Fatalf("%s: no reply within %v", what, heldBackstop)
		return nil
	}
}

// bodyOf is an accepted reply's body, failing the test naming what on anything
// else.
func bodyOf(t *testing.T, a rpcAnswer, what string) []byte {
	t.Helper()
	if a.err != nil || a.rep.Denied || a.rep.Stat != 0 {
		t.Fatalf("%s: reply %+v, %v; want an accepted reply", what, a.rep, a.err)
	}
	return a.rep.Body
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

// result4 reads a COMPOUND's reply: its status and a reader at its last
// operation's result past that result's status, the refused operation's where
// one was refused. The operations before the last are SEQUENCE, PUTFH and
// SAVEFH alone, whose results it skips.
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
	if status != nfsOK && n == 0 {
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
			if _, err := r.Fixed(sessionIDW + sequenceResRest); err != nil {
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
	w.Uint32(uint32(fileSync))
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
	id  [sessionIDW]byte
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
	if st != nfsOK {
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
	if st != nfsOK {
		t.Fatalf("CREATE_SESSION of %d slots: status %d, want NFS4_OK", slots, st)
	}
	s := &session41{n: n, seq: make([]uint32, slots)}
	id, err := r.Fixed(sessionIDW)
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
	rc.Uint32(op4ReclaimCmp)
	rc.Uint32(0) // rca_one_fs false
	if st, _ := s.do(t, 0, "RECLAIM_COMPLETE", rc.Bytes()); st != nfsOK {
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
		if st != nfsOK {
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
	args = binary.BigEndian.AppendUint32(args, uint32(fileSync))
	return nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procWrite, Cred: rootSys, Args: append(args, xdrOpaque(data)...)}
}

// inFlight is how many requests the node's adapters count admitted and not
// yet answered, over every protocol: what a held call is counted as.
func inFlight(t testing.TB, h *nodetest.Harness) float64 {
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
		if st == nfsOK {
			return
		}
		if st != nfsJukebox || time.Now().After(deadline) {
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

// runningHeld sends a clone or copy through send and answers once its first
// journal write is held, with the reply's channel. One refused retry-later
// while the journal makes room is sent again; one answered done before a
// write is held fails the row.
func (n *cloneNode) runningHeld(t *testing.T, what string, send func() <-chan rpcAnswer) (*kit.Hold, <-chan rpcAnswer) {
	t.Helper()
	deadline := time.Now().Add(heldBackstop)
	for {
		hold := n.cloneHold(t)
		reply := send()
		select {
		case <-hold.Reached():
			return hold, reply
		case a := <-reply:
			hold.Release()
			if a.err != nil {
				t.Fatalf("%s: %v", what, a.err)
			}
			if st := status4(t, a.rep.Body, what); st != nfsJukebox {
				t.Fatalf("%s: status %d, want it running with its first journal write held", what, st)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: retried-later for %v, want one to run", what, heldBackstop)
			}
			time.Sleep(time.Millisecond)
		case <-time.After(heldBackstop):
			t.Fatalf("%s: its first journal write was not reached within %v", what, heldBackstop)
		}
	}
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

	hold, cloned := n.runningHeld(t, "the CLONE", func() <-chan rpcAnswer { return s.clone(t, src, dst, size) })
	wrote := sendRPC(t, n.dial(t), write3(src, 0, []byte("held")))
	awaitInFlight(t, n.h, 2, "the CLONE and the NFSv3 WRITE into its source")
	unanswered(t, wrote, "the NFSv3 WRITE into the running clone's source")
	hold.Release()

	if st := status4(t, replyOf(t, cloned, "the CLONE"), "the CLONE"); st != nfsOK {
		t.Errorf("the CLONE: status %d, want NFS4_OK", st)
	}
	body := replyOf(t, wrote, "the NFSv3 WRITE")
	if st := binary.BigEndian.Uint32(body); st != nfs3OK {
		t.Errorf("the NFSv3 WRITE held behind the clone: status %d, want NFS3_OK (%d), not NFS3ERR_JUKEBOX (%d)", st, nfs3OK, nfsJukebox)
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
		if st != nfsOK {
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
	// The row asks only that the client reads zeros where the hole is, not
	// how the server chose to answer it: a hole may come back as a hole
	// segment or as a run of zero data, so the holes are logged, not asserted.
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

			hold, cloned := n.runningHeld(t, "the CLONE", func() <-chan rpcAnswer { return cs.clone(t, src, dst, size) })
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
						if st := status4(t, a.rep.Body, "a WRITE past the places"); st != nfsJukebox {
							t.Errorf("%d slots: WRITE from slot %d answered %d while the clone runs, want NFS4ERR_DELAY (%d) or held", c.slots, i, st, nfsJukebox)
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

			if st := status4(t, replyOf(t, cloned, "the CLONE"), "the CLONE"); st != nfsOK {
				t.Errorf("the CLONE: status %d, want NFS4_OK", st)
			}
			for i, w := range writes {
				if refused[i] {
					continue
				}
				if st := status4(t, replyOf(t, w, "a held WRITE"), "a held WRITE"); st != nfsOK {
					t.Errorf("%d slots: held WRITE from slot %d once the clone ended: status %d, want NFS4_OK", c.slots, i, st)
				}
			}
		})
	}
}

// pattern is n bytes of the rows' fill from off: fillOf's pattern, sliced by
// offset, so a large file is checked a window at a time without holding it.
func fillPattern(off, n int64, seed byte) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte((off+int64(i))%251) ^ seed
	}
	return p
}

// fillChunk is how much one of a large source's setup writes moves.
const fillChunk = 4 << 20

// fill lays n bytes of pattern seed at off of h through the service, in
// writes of fillChunk, so a large file is written without holding it. Each
// write rolls onto content spares the journal's pool makes back in real
// time, so the engine answers retry-later until they are made and the write
// is sent again. Each write's wait is its own, bounded by heldBackstop: the
// fill as a whole takes as long as the device does, and a write the pool
// leaves refused for the backstop fails the row.
func (n *cloneNode) fill(t *testing.T, h vfs.Handle, off, size int64, seed byte) {
	t.Helper()
	fs := n.h.Node().Service()
	for at := int64(0); at < size; at += fillChunk {
		k := min(int64(fillChunk), size-at)
		p := fillPattern(off+at, k, seed)
		deadline := time.Now().Add(heldBackstop)
		for {
			_, err := fs.Write(t.Context(), rootCall(), vfs.Anonymous(h), off+at, p, vfs.FileSync)
			var delay *vfserr.Delay
			if !errors.As(err, &delay) || delay.Cause != vfserr.DelayCapacity {
				if err != nil {
					t.Fatalf("write %d bytes at %d: %v", k, off+at, err)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("write %d bytes at %d was refused retry-later for capacity for %v, want the journal's spares made within it: %v", k, off+at, heldBackstop, err)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// sizeOf is the size of h's file as the service reads it.
func (n *cloneNode) sizeOf(t *testing.T, h vfs.Handle) int64 {
	t.Helper()
	f, err := n.h.Node().Service().GetAttr(t.Context(), rootCall(), h)
	if err != nil {
		t.Fatalf("read the attributes: %v", err)
	}
	return f.Size
}

// awaitSize polls the node until h's file is at least size bytes, at most
// heldBackstop: what a chunk's completion shows.
func (n *cloneNode) awaitSize(t *testing.T, h vfs.Handle, size int64, what string) {
	t.Helper()
	deadline := time.Now().Add(heldBackstop)
	for n.sizeOf(t, h) < size {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the file is %d bytes after %v, want at least %d", what, n.sizeOf(t, h), heldBackstop, size)
		}
		time.Sleep(time.Millisecond)
	}
}

// wantPattern reads h from off for n bytes on slot and fails unless they are
// the pattern seed: what a clone or copy of those bytes left.
func (s *session41) wantPattern(t *testing.T, slot uint32, h vfs.Handle, off, n int64, seed byte, what string) {
	t.Helper()
	for at := int64(0); at < n; at += readChunk {
		k := min(int64(readChunk), n-at)
		got := s.read(t, slot, h, off+at, k, what)
		if want := fillPattern(off+at, k, seed); !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes at %d, want the %d of its pattern", what, len(got), off+at, k)
			return
		}
	}
}

// wantServicePattern reads h from off for size bytes through the service and
// fails unless they are the pattern seed: what a clone of a GiB left, read in
// windows without opening the wire connection a call at a time.
func (n *cloneNode) wantServicePattern(t *testing.T, h vfs.Handle, off, size int64, seed byte, what string) {
	t.Helper()
	fs := n.h.Node().Service()
	buf := make([]byte, fillChunk)
	for at := int64(0); at < size; at += fillChunk {
		k := min(int64(fillChunk), size-at)
		got := buf[:k]
		rd, err := fs.Read(t.Context(), rootCall(), vfs.Anonymous(h), off+at, got)
		nread := rd.N
		if err != nil {
			t.Fatalf("%s: read at %d: %v", what, off+at, err)
		}
		if want := fillPattern(off+at, k, seed); nread != int(k) || !bytes.Equal(got[:nread], want[:nread]) {
			t.Errorf("%s: %d bytes at %d, want the %d of its pattern", what, nread, off+at, k)
			return
		}
	}
}

// largeMinFree is the free space a large clone step needs under t.TempDir():
// the 4 GiB copy's source and destination, the 512 MiB clone's two and the
// journal's room.
const largeMinFree = 12 << 30

// requireLarge fails a large clone row, naming the free bytes, when
// t.TempDir()'s filesystem has less than 12 GiB: too little would read as a
// clone failure. The number is provisional, set from the spec, and revised
// when the cell's first nights measure it.
func requireLarge(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	free, err := freeBytes(dir)
	if err != nil {
		t.Fatalf("read the free bytes under %s: %v", dir, err)
	}
	if free < largeMinFree {
		t.Fatalf("the large clone rows need 12 GiB free under %s: %d bytes (%.1f GiB)", dir, free, float64(free)/(1<<30))
	}
}

// The large rows' sizes and the engine's copy chunk, whose boundary the rows
// wait on: a copy runs its source in clones of at most 64 MiB, so a writer of
// the source waits behind one chunk.
const (
	cloneLargeSize = 512 << 20
	copyLargeSize  = 4 << 30
	copyChunkSize  = 64 << 20
)

// copyCutDeadline is the adapter's per-attempt deadline, core's attemptDeadline
// of 30 s, plus a second: advancing the test clock past it cuts a COPY's
// attempt.
const copyCutDeadline = 30*time.Second + time.Second

// RFC 21 section 13's "copy and clone", the 512 MiB step, and N22's held I/O
// on one node: a WRITE into the source of a running 512 MiB CLONE is held,
// counted in flight with no reply, until the CLONE may go on, then answered
// NFS4_OK, never NFS4ERR_DELAY within its deadline. The destination reads the
// source as it was before the WRITEs.
func TestNFSCloneLargeWriteIntoARunningCloneIsHeld(t *testing.T) {
	if testing.Short() || raceEnabled || testing.CoverMode() != "" {
		t.Skip("large clone rows skip under -short, -race and coverage")
	}
	requireLarge(t)
	n := newLargeCloneNode(t)
	src := n.file(t, "large-src", nil)
	dst := n.file(t, "large-dst", nil)
	s := n.session(t, "large-clone", 16)
	n.spared(t, s)
	n.fill(t, src, 0, cloneLargeSize, 'L')

	hold, cloned := n.runningHeld(t, "the large CLONE", func() <-chan rpcAnswer { return s.clone(t, src, dst, cloneLargeSize) })
	var writes []<-chan rpcAnswer
	for slot := uint32(1); slot <= 4; slot++ {
		writes = append(writes, s.start(t, slot, putFH(src), write4(uint64(slot-1)*8, []byte("held"))))
	}
	awaitInFlight(t, n.h, float64(1+len(writes)), "the large CLONE and the WRITEs into its source")
	for i, w := range writes {
		unanswered(t, w, fmt.Sprintf("WRITE %d into the running clone's source", i))
	}
	hold.Release()

	if st := status4(t, replyOf(t, cloned, "the large CLONE"), "the large CLONE"); st != nfsOK {
		t.Errorf("the large CLONE: status %d, want NFS4_OK", st)
	}
	for i, w := range writes {
		if st := status4(t, replyOf(t, w, "a held WRITE"), "a held WRITE"); st != nfsOK {
			t.Errorf("held WRITE %d once the clone ended: status %d, want NFS4_OK", i, st)
		}
	}
	n.wantServicePattern(t, dst, 0, cloneLargeSize, 'L', "the destination after the large clone")
	for slot := uint32(1); slot <= 4; slot++ {
		got := s.read(t, slot, src, int64(slot-1)*8, int64(len("held")), "the source's held bytes")
		if string(got) != "held" {
			t.Errorf("the source's bytes at %d: %q, want %q", (slot-1)*8, got, "held")
		}
	}
}

// RFC 21 section 13's "copy and clone", the 4 GiB step: a COPY of 4 GiB under
// a continuous writer holds no source write longer than one 64 MiB chunk, and
// a COPY cut by its deadline answers a short wr_count the client continues
// from.
func TestNFSCloneLargeCopyUnderAWriterIsCutByItsDeadline(t *testing.T) {
	if testing.Short() || raceEnabled || testing.CoverMode() != "" {
		t.Skip("large clone rows skip under -short, -race and coverage")
	}
	requireLarge(t)
	n := newLargeCloneNode(t)
	src := n.file(t, "copy-src", nil)
	dst := n.file(t, "copy-dst", nil)
	s := n.session(t, "copy", 16)
	n.spared(t, s)
	n.fill(t, src, 0, copyLargeSize, 'C')

	// The writer's block lies two 64 MiB chunks into the copy, outside the
	// chunk held below: the copy must not freeze the whole source.
	const writeOff = int64(2 * copyChunkSize)
	block := fillPattern(writeOff, int64(len("underwriter")), 'W')

	hold, copied := n.runningHeld(t, "the COPY", func() <-chan rpcAnswer {
		return s.start(t, 0, putFH(src), saveFH(), putFH(dst), span4(op4Copy, 0, 0, copyLargeSize))
	})
	wrote := s.start(t, 1, putFH(src), write4(uint64(writeOff), block))
	replyOf(t, wrote, "the WRITE into the COPY's source while its first chunk is held")
	hold.Release()

	// The first chunk lands before the deadline is passed; the clock then
	// cuts the COPY, which answers the chunks done. Still running when the
	// deadline passes, it cannot have been cut short by a capacity refusal
	// before it, so the short count is the deadline's.
	n.awaitSize(t, dst, copyChunkSize, "the COPY's first chunk")
	unanswered(t, copied, "the COPY before its deadline")
	n.h.Clock().Advance(copyCutDeadline)
	body := replyOf(t, copied, "the COPY")
	st, r := result4(t, body, "the COPY")
	if st != nfsOK {
		t.Fatalf("the COPY cut by its deadline: status %d, want NFS4_OK", st)
	}
	// COPY4resok: wr_callback_id's count, then wr_count.
	if got := u32(t, r, "the COPY's callback IDs"); got != 0 {
		t.Errorf("the COPY answered %d callback IDs, want none", got)
	}
	done := int64(u64(t, r, "the COPY's wr_count"))
	if done <= 0 || done >= copyLargeSize {
		t.Fatalf("the COPY cut by its deadline answered wr_count %d, want more than 0 and less than the %d asked", done, copyLargeSize)
	}

	// The client continues from the count the COPY answered, until the file
	// is copied: each continued COPY may answer short too, at its own
	// deadline, and the client goes on from that count. A continued COPY whose
	// first chunk finds no spare segment ready answers NFS4ERR_DELAY with
	// nothing copied (RFC 8 section 10.2, a roll with no spare ready), and the
	// client sends it again once the pool has made them, as a client does.
	for got := done; got < copyLargeSize; {
		left := copyLargeSize - got
		deadline := time.Now().Add(heldBackstop)
		st, r := s.do(t, 2, "the continued COPY", putFH(src), saveFH(), putFH(dst), span4(op4Copy, uint64(got), uint64(got), uint64(left)))
		for st == nfsJukebox && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
			st, r = s.do(t, 2, "the continued COPY", putFH(src), saveFH(), putFH(dst), span4(op4Copy, uint64(got), uint64(got), uint64(left)))
		}
		if st != nfsOK {
			t.Fatalf("the continued COPY at %d: status %d, want NFS4_OK, once any retry-later has cleared within %v", got, st, heldBackstop)
		}
		u32(t, r, "the continued COPY's callback IDs")
		w := int64(u64(t, r, "the continued COPY's wr_count"))
		if w <= 0 {
			t.Fatalf("the continued COPY at %d answered wr_count %d, want more", got, w)
		}
		got += w
	}
	if got := n.sizeOf(t, dst); got != copyLargeSize {
		t.Errorf("the destination after the COPY: %d bytes, want %d", got, copyLargeSize)
	}
	s.wantPattern(t, 2, dst, 0, copyChunkSize, 'C', "the destination's first chunk")
	s.wantPattern(t, 2, dst, writeOff, int64(len(block)), 'W', "the destination at the writer's block")
	s.wantPattern(t, 2, dst, copyLargeSize-1<<20, 1<<20, 'C', "the destination's last bytes")
}

// decision: no row here clones a source with a Lost run. The composed node's
// seams cannot make one: a failed window drops a pending write whole, and a
// torn record loses nothing. The engine's
// TestAnUncarvedSourceRunReadsLostInTheDestination clones a Lost run and
// reads it as ErrLost in the destination, never zeros, and the adapters'
// read tests answer ErrLost as a short read or NFS4ERR_IO. Add the row here
// once a fault seam can report a synced loss of a pending write.

// cloneCommitKey is the destination file's record key, the record the clone's
// metadata commit writes, as the store's fault wrapper names it.
func cloneCommitKey(t *testing.T, dst vfs.Handle) string {
	t.Helper()
	share, file, err := dst.Parse()
	if err != nil {
		t.Fatalf("parse the destination's handle: %v", err)
	}
	return keys.Describe(keys.ID(keys.ID([]byte{keys.KindF}, share[:]), file[:]))
}

// commitFault refuses every write of the one record it names and closes fired
// on the first, so a row knows the commit it faults was attempted and refused
// before it crashes.
type commitFault struct {
	key   string
	fired chan struct{}
	once  sync.Once
}

func (f *commitFault) At(op string, key []byte) (time.Duration, int, error) {
	if op != kvtest.OpSet || string(key) != f.key {
		return 0, 0, nil
	}
	f.once.Do(func() { close(f.fired) })
	return 0, 0, errInjected
}

// clockRuns moves the node's clock with the host's until the test ends. A
// clone rebuilt at a restart is retried a backoff of the node's clock later
// when open state does not serve its source yet, so on a clock that stands
// still the clone never ends, and a call behind it runs into its deadline.
func (n *cloneNode) clockRuns(t *testing.T) {
	t.Helper()
	const step = 100 * time.Millisecond
	stop, done := make(chan struct{}), make(chan struct{})
	clock := n.h.Clock()
	go func() {
		defer close(done)
		tick := time.NewTicker(step)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				clock.Advance(step)
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// RFC 21 section 13's "copy and clone": a crash at the clone's metadata
// commit, with the commit refused, leaves the destination all new once its
// journal marker is rebuilt, never a mix and never the old content.
func TestNFSCrashMidCloneLeavesTheDestinationWhole(t *testing.T) {
	n := newCloneNode(t)
	const size = 4 << 20
	src := n.file(t, "crash-src", nil)
	dst := n.file(t, "crash-dst", nil)
	s := n.session(t, "crash", 1)
	n.spared(t, s)
	n.fill(t, src, 0, size, 'N')
	n.fill(t, dst, 0, size, 'O')

	hold, _ := n.runningHeld(t, "the CLONE", func() <-chan rpcAnswer { return s.clone(t, src, dst, size) })
	f := &commitFault{key: cloneCommitKey(t, dst), fired: make(chan struct{})}
	n.h.KV().SetFault(f)
	hold.Release()
	select {
	case <-f.fired:
	case <-time.After(heldBackstop):
		t.Fatalf("the CLONE's metadata commit was not attempted within %v", heldBackstop)
	}
	n.clockRuns(t)
	n.h.Crash(t)
	if err := n.h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the crash: %v", err)
	}
	caughtUp(t, n.h)

	after := n.session(t, "crash-after", 1)
	got := after.read(t, 0, dst, 0, size, "the destination after the crash")
	if fresh := fillPattern(0, size, 'N'); !bytes.Equal(got, fresh) {
		t.Errorf("the destination after a crash at its clone's refused metadata commit: %d bytes, equal to the new content: %t; want the new content, the journal's clone marker rebuilt at the next start", len(got), bytes.Equal(got, fresh))
	}
}

// RFC 21 section 13's "copy and clone": a crash after the clone's metadata
// commit succeeded leaves the destination all new, never the old content and
// never a mix.
func TestNFSCrashAfterAClonesCommitLeavesAllNew(t *testing.T) {
	n := newCloneNode(t)
	const size = 4 << 20
	src := n.file(t, "after-src", nil)
	dst := n.file(t, "after-dst", nil)
	s := n.session(t, "after", 1)
	n.spared(t, s)
	n.fill(t, src, 0, size, 'N')
	n.fill(t, dst, 0, size, 'O')

	hold, cloned := n.runningHeld(t, "the CLONE", func() <-chan rpcAnswer { return s.clone(t, src, dst, size) })
	hold.Release()
	// The clone's answer means its metadata commit landed and its phase 2
	// ran; the crash then finds the destination already the clone's.
	if st := status4(t, replyOf(t, cloned, "the CLONE"), "the CLONE"); st != nfsOK {
		t.Fatalf("the CLONE: status %d, want NFS4_OK", st)
	}
	n.h.Crash(t)
	if err := n.h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the crash: %v", err)
	}
	caughtUp(t, n.h)

	after := n.session(t, "after-crash", 1)
	got := after.read(t, 0, dst, 0, size, "the destination after the crash")
	if fresh := fillPattern(0, size, 'N'); !bytes.Equal(got, fresh) {
		t.Errorf("the destination after a crash past its clone's commit: %d bytes, equal to the new content: %t; want the new content", len(got), bytes.Equal(got, fresh))
	}
}
