package v4

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// gateBackstop bounds every wait on an event of the gate tests, so a test
// that would hang fails.
const gateBackstop = 20 * time.Second

// callDeadline is the most core lets a call wait in the service, its
// attempt's deadline (RFC 20 section 6.4), written here rather than read from
// core: the hold a call carries is at most this.
const callDeadline = 30 * time.Second

// gateNode is a node serving NFSv4 over the in-memory service behind faults,
// whose Hold stages a wait behind a clone, and the files its calls reach.
type gateNode struct {
	*budgetServer
	mem    *memory.Service
	faults *vfstest.FaultService
}

// newGateNode serves the real table over memory.New behind vfstest.Faults.
func newGateNode(t *testing.T) *gateNode {
	t.Helper()

	b := watchedBudgets(t)
	mem := memory.New(t)
	faults := vfstest.Faults(mem)

	return &gateNode{budgetServer: budgetNodeOver(t, b, faults, mem), mem: mem, faults: faults}
}

// file is a file any caller may read and write, holding 4096 bytes.
func (n *gateNode) file(t *testing.T, name string) vfs.Handle {
	t.Helper()

	admin := n.mem.Admin()

	made, err := n.mem.Create(t.Context(), admin, n.mem.Store.Root, []byte(name),
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}

	if _, err := n.mem.Write(t.Context(), admin, vfs.Anonymous(made.Handle), 0, pattern(block), vfs.FileSync); err != nil {
		t.Fatalf("Write %s: %v", name, err)
	}

	return made.Handle
}

// session makes a session of slots fore-channel slots and answers it as the
// registry holds it.
func (n *gateNode) session(t *testing.T, slots uint32) ([16]byte, *protocol.Session) {
	t.Helper()

	id := n.budgetServer.session(t, chanArgs(1<<20, 1<<20, 0, 8, slots))

	sess, ok := n.h.Sessions.Get(protocol.SessionID(id))
	if !ok {
		t.Fatal("the session made is not in the registry")
	}

	return id, sess
}

// seqAt is SEQUENCE4args for slot, at seq, its highest slot ID slot, not
// cached.
func seqAt(id [16]byte, slot, seq uint32) []byte {
	return append(append(words(opSequence), id[:]...), words(seq, slot, slot, 0)...)
}

// putFHOp is PUTFH of h.
func putFHOp(h vfs.Handle) []byte { return append(words(codePutFH), opaque(h)...) }

// op is an operation code followed by its arguments.
func op(code uint32, args []byte) []byte { return append(words(code), args...) }

// gateXID is the XID of the last call send made: each call takes its own,
// so the NFSv4.0 duplicate-request cache never takes a call on one connection
// for a retry of another's.
var gateXID atomic.Uint32

// send sends one COMPOUND of minor version minor holding ops on c, and
// answers the COMPOUND's status, its last result's, on the channel returned.
func send(c *nfsclient.Client, minor uint32, ops ...[]byte) <-chan uint32 {
	body := append(opaque(nil), words(minor, uint32(len(ops)))...)
	for _, o := range ops {
		body = append(body, o...)
	}

	ch := make(chan uint32, 1)
	xid := gateXID.Add(1)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), gateBackstop)
		defer cancel()

		rep, err := c.Do(ctx, nfsclient.Call{
			XID: &xid, Prog: 100003, Vers: 4, Proc: 1, Cred: nfsclient.AuthSys(100, 100), Args: body,
		})
		if err != nil || len(rep.Body) < wire.XDRUnit {
			ch <- math.MaxUint32 // no status: the call failed or was answered nothing

			return
		}

		ch <- binary.BigEndian.Uint32(rep.Body)
	}()

	return ch
}

// statusWithin is the status that arrives on ch within the backstop.
func statusWithin(t *testing.T, ch <-chan uint32, what string) uint32 {
	t.Helper()

	select {
	case s := <-ch:
		return s
	case <-time.After(gateBackstop):
		t.Fatalf("%s was not answered within %v", what, gateBackstop)

		return 0
	}
}

// arrived waits for h's call to arrive at the service.
func arrived(t *testing.T, h *vfstest.Hold, what string) {
	t.Helper()

	select {
	case <-h.Reached():
	case <-time.After(gateBackstop):
		t.Fatalf("%s never reached the service within %v", what, gateBackstop)
	}
}

// full reports whether every place of sess is taken: a wait AdmitWait would
// refuse. A place it was given is given back at once.
func full(sess *protocol.Session) bool {
	release, ok := sess.AdmitWait()
	if ok {
		release()
	}

	return !ok
}

// A session of 16 slots lets 4 calls wait behind a clone at once: with 4
// writes to a file no clone holds kept in flight, 8 writes waiting behind a
// clone are 4 admitted, each carrying core's remaining deadline as its hold,
// and 4 answered NFS4ERR_DELAY at once while the admitted ones still wait;
// once one admitted write is released and answered, a ninth takes its place
// (RFC 21 section 9.3).
func TestASessionLetsAQuarterOfItsSlotsWaitBehindAClone(t *testing.T) {
	const (
		slots   = 16
		places  = slots / 4
		plain   = 4
		waiting = 8
	)

	n := newGateNode(t)
	other, cloned := n.file(t, "other"), n.file(t, "cloned")
	id, sess := n.session(t, slots)

	slot := uint32(0)
	write := func(h vfs.Handle) <-chan uint32 {
		c := n.another(t).c
		s := slot
		slot++

		return send(c, 1, seqAt(id, s, 1), putFHOp(h), op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x"))))
	}

	var inFlight []*vfstest.Hold

	var inFlightAnswers []<-chan uint32

	for range plain {
		h := n.faults.Hold(vfs.OpWrite)
		inFlightAnswers = append(inFlightAnswers, write(other))
		arrived(t, h, "a write to the file no clone holds")

		inFlight = append(inFlight, h)
	}

	if full(sess) {
		t.Fatalf("%d writes in flight to a file no clone holds took every place, want none taken", plain)
	}

	var admitted []*vfstest.Hold

	var admittedAnswers []<-chan uint32

	for i := range waiting {
		h := n.faults.Hold(vfs.OpWrite).Clone()
		ans := write(cloned)
		arrived(t, h, "a write behind the clone")

		if i < places {
			if max, ok := h.Bound(); !ok || max <= 0 || max > callDeadline {
				t.Errorf("admitted write %d carried the hold %v, %v; want the remaining deadline, in (0, %v]", i, max, ok, callDeadline)
			}

			admitted = append(admitted, h)
			admittedAnswers = append(admittedAnswers, ans)

			continue
		}

		if !full(sess) {
			t.Fatalf("with %d writes admitted behind the clone the session has a place left, want all %d taken", places, places)
		}

		if s := statusWithin(t, ans, "a write past the session's places"); s != statusDelay {
			t.Errorf("write %d past the session's %d places answered %d, want NFS4ERR_DELAY (%d) at once", i, places, s, statusDelay)
		}
	}

	admitted[0].Release()

	if s := statusWithin(t, admittedAnswers[0], "the released write"); s != statusOK {
		t.Errorf("the admitted write once released answered %d, want NFS4_OK", s)
	}

	ninth := n.faults.Hold(vfs.OpWrite).Clone()
	ninthAnswer := write(cloned)
	arrived(t, ninth, "the ninth write behind the clone")

	if !full(sess) {
		t.Error("the ninth write did not take the place the released one gave back")
	}

	for i, h := range append(admitted[1:], ninth) {
		h.Release()

		if s := statusWithin(t, append(admittedAnswers[1:], ninthAnswer)[i], "a released write"); s != statusOK {
			t.Errorf("admitted write %d once released answered %d, want NFS4_OK", i+1, s)
		}
	}

	for i, h := range inFlight {
		h.Release()

		if s := statusWithin(t, inFlightAnswers[i], "a write to the file no clone holds"); s != statusOK {
			t.Errorf("write %d to the file no clone holds answered %d, want NFS4_OK", i, s)
		}
	}

	if full(sess) {
		t.Error("every write answered, and the session's places are still taken")
	}
}

// Every operation the service may hold behind a clone carries the session's
// gate: WRITE, DEALLOCATE, a SETATTR of size, COPY, CLONE, READ and SEEK each
// take the one place of a session of 4 slots while it waits, and give it back
// once answered (RFC 21 section 9.3).
func TestEveryHeldOperationTakesAPlace(t *testing.T) {
	n := newGateNode(t)
	src, dst := n.file(t, "src"), n.file(t, "dst")
	id, sess := n.session(t, 4)
	c := n.another(t).c

	seq := uint32(0)
	in := func(ops ...[]byte) [][]byte {
		seq++

		return append([][]byte{seqAt(id, 0, seq), putFHOp(dst)}, ops...)
	}
	copied := func(code uint32, args []byte) [][]byte {
		seq++

		return [][]byte{seqAt(id, 0, seq), putFHOp(src), words(codeSaveFH), putFHOp(dst), op(code, args)}
	}

	for _, x := range []struct {
		name string
		call vfs.Op
		ops  func() [][]byte
	}{
		{"WRITE", vfs.OpWrite, func() [][]byte {
			return in(op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x"))))
		}},
		{"DEALLOCATE", vfs.OpDeallocate, func() [][]byte {
			return in(op(codeDeallocate, deallocateArgsOf(anonymous, 0, block)))
		}},
		{"SETATTR of size", vfs.OpSetAttr, func() [][]byte {
			return in(op(codeSetAttr, append(slices.Clone(anonymous), fattrVals(u64(block), bitSize)...)))
		}},
		{"COPY", vfs.OpCopy, func() [][]byte {
			return copied(codeCopy, copyArgsOf(anonymous, anonymous, 0, 0, block))
		}},
		{"CLONE", vfs.OpClone, func() [][]byte {
			return copied(codeClone, cloneArgsOf(anonymous, anonymous, 0, 0, block))
		}},
		{"READ", vfs.OpRead, func() [][]byte {
			return in(op(codeRead, readArgsOf(anonymous, 0, block)))
		}},
		{"SEEK", vfs.OpSeek, func() [][]byte {
			return in(op(codeSeek, seekArgsOf(anonymous, 0, seekForData)))
		}},
	} {
		h := n.faults.Hold(x.call).Clone()
		ans := send(c, 2, x.ops()...)
		arrived(t, h, x.name)

		if !full(sess) {
			t.Errorf("%s waiting behind a clone took no place of the session", x.name)
		}

		h.Release()

		if s := statusWithin(t, ans, x.name); s != statusOK {
			t.Errorf("%s once released answered %d, want NFS4_OK", x.name, s)
		}

		if full(sess) {
			t.Errorf("%s answered, and its place is still taken", x.name)
		}
	}
}

// A SETATTR of mode alone, kept in flight in the service, never waits behind
// a clone and takes no place: the session counts waits, not calls.
func TestACallThatDoesNotWaitTakesNoPlace(t *testing.T) {
	n := newGateNode(t)
	f := n.file(t, "f")
	id, sess := n.session(t, 4)

	h := n.faults.Hold(vfs.OpSetAttr)
	ans := send(n.another(t).c, 1, seqAt(id, 0, 1), putFHOp(f), op(codeSetAttr, append(slices.Clone(anonymous), fattrVals(words(0o600), bitMode)...)))
	arrived(t, h, "the SETATTR of mode")

	if full(sess) {
		t.Error("a SETATTR of mode in flight took the session's place, want none taken")
	}

	h.Release()

	if s := statusWithin(t, ans, "the SETATTR of mode"); s != statusOK {
		t.Errorf("the SETATTR of mode answered %d, want NFS4_OK", s)
	}
}

// A place is given back when its wait ends otherwise than served: on its
// call's cancellation, as its connection closes, and on DESTROY_SESSION of its
// session, whose ending leaves the waiting call its place until it returns.
func TestAPlaceIsGivenBackWhenItsWaitEnds(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		n := newGateNode(t)
		f := n.file(t, "f")
		id, sess := n.session(t, 4)
		conn := n.another(t).c

		h := n.faults.Hold(vfs.OpWrite).Clone()
		send(conn, 1, seqAt(id, 0, 1), putFHOp(f), op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x"))))
		arrived(t, h, "the write behind the clone")

		if !full(sess) {
			t.Fatal("the waiting write took no place")
		}

		_ = conn.Close()

		// Polling the place itself, the condition, with a short pause.
		for deadline := time.Now().Add(gateBackstop); full(sess); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the place of a write whose connection closed was not given back within %v", gateBackstop)
			}
		}
	})

	t.Run("DESTROY_SESSION", func(t *testing.T) {
		n := newGateNode(t)
		f := n.file(t, "f")
		id, sess := n.session(t, 4)

		h := n.faults.Hold(vfs.OpWrite).Clone()
		ans := send(n.another(t).c, 1, seqAt(id, 0, 1), putFHOp(f), op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x"))))
		arrived(t, h, "the write behind the clone")

		// A connection bound to the session by a SEQUENCE of its own sends
		// DESTROY_SESSION as its COMPOUND's only operation.
		ender := n.another(t).c
		if s := statusWithin(t, send(ender, 1, seqAt(id, 1, 1)), "the binding SEQUENCE"); s != statusOK {
			t.Fatalf("a SEQUENCE on slot 1 answered %d, want NFS4_OK", s)
		}

		if s := statusWithin(t, send(ender, 1, op(opDestroySession, id[:])), "DESTROY_SESSION"); s != statusOK {
			t.Fatalf("DESTROY_SESSION answered %d, want NFS4_OK", s)
		}

		if !full(sess) {
			t.Error("the ended session's waiting write lost its place before it returned")
		}

		h.Release()
		statusWithin(t, ans, "the write behind the clone")

		if full(sess) {
			t.Error("the write behind the clone returned on an ended session, and its place is still taken")
		}
	})
}

// An NFSv4.0 WRITE, with no session, reaches Write with core's remaining
// deadline as its hold and waits within it behind a clone, never refused for
// want of a session, however many other calls wait (RFC 21 section 9.3).
func TestAnNFSv40WriteWaitsWithinItsDeadline(t *testing.T) {
	const writes = 3

	n := newGateNode(t)
	f := n.file(t, "f")

	var (
		holds   []*vfstest.Hold
		answers []<-chan uint32
	)

	for i := range writes {
		h := n.faults.Hold(vfs.OpWrite).Clone()
		answers = append(answers, send(n.another(t).c, 0, putFHOp(f), op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x")))))
		arrived(t, h, "an NFSv4.0 write")

		if max, ok := h.Bound(); !ok || max <= 0 || max > callDeadline {
			t.Errorf("NFSv4.0 write %d carried the hold %v, %v; want the remaining deadline, in (0, %v]", i, max, ok, callDeadline)
		}

		holds = append(holds, h)
	}

	for i, h := range holds {
		h.Release()

		if s := statusWithin(t, answers[i], "an NFSv4.0 write"); s != statusOK {
			t.Errorf("NFSv4.0 write %d behind the clone answered %d, want NFS4_OK once released", i, s)
		}
	}
}
