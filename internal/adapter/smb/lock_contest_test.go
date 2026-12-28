package smb_test

import (
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdLock = 0x000A

	// The flags of a LOCK's element (MS-SMB2 2.2.26.1).
	lockShared    = 0x01
	lockExclusive = 0x02
	lockUnlock    = 0x04
	lockFailNow   = 0x10

	statusLockNotGranted = 0xC0000055
	statusRangeNotLocked = 0xC000007E
)

// gate holds back whoever passes it while it is shut.
type gate struct {
	came chan struct{} // told of each arrival
	shut atomic.Pointer[chan struct{}]
}

func newGate() *gate { return &gate{came: make(chan struct{}, 1<<12)} }

func (g *gate) pass() {
	g.came <- struct{}{}
	if c := g.shut.Load(); c != nil {
		<-*c
	}
}

// holds shuts the gate until open is called, or the test has ended.
func (g *gate) holds(t *testing.T) (open func()) {
	c := make(chan struct{})
	g.shut.Store(&c)
	open = sync.OnceFunc(func() {
		g.shut.Store(nil)
		close(c)
	})
	t.Cleanup(open)
	return open
}

// gatedCallbacks passes the service's callbacks on, its word of a wait's end and of a
// client's through a gate each. Every word of a wait's end must be taken.
type gatedCallbacks struct {
	vfs.Callbacks
	t              *testing.T
	over, released *gate
	taken          chan struct{} // told of each word of a wait's end, once it is
}

func (w *gatedCallbacks) LockWaitOver(ctx context.Context, l vfs.LockWaiter, granted bool) (bool, error) {
	w.over.pass()
	refused, err := w.Callbacks.LockWaitOver(ctx, l, granted)
	if refused || err != nil {
		w.t.Errorf("the end of a wait, granted %t, was answered %t, %v; want it taken, or the service sends it again", granted, refused, err)
	}
	w.taken <- struct{}{}
	return refused, err
}

func (w *gatedCallbacks) Revoked(ctx context.Context, what vfs.Revocation) {
	w.released.pass()
	w.Callbacks.Revoked(ctx, what)
}

// lockCalls passes every call on. blocked, where a test sets it, runs once the
// service has a lock wait and before the server hears of it, and withdraws before
// each CancelLock. The next CancelLocks, as many as delays, never reach the service,
// which is busy.
type lockCalls struct {
	vfs.Service
	blocked   func()
	withdraws func()
	delays    atomic.Int32
	withdrawn chan struct{} // told of each CancelLock that has returned
}

func (s *lockCalls) Lock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, r vfs.LockReq) (vfs.StateRef, error) {
	st, err := s.Service.Lock(ctx, c, ref, r)
	if s.blocked != nil && errors.Is(err, vfs.ErrBlocked) {
		s.blocked()
	}
	return st, err
}

func (s *lockCalls) CancelLock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, r vfs.ByteRange) (bool, error) {
	if s.delays.Add(-1) >= 0 {
		return false, &vfs.Delay{Cause: vfs.DelayConflict}
	}
	if s.withdraws != nil {
		s.withdraws()
	}
	defer func() { s.withdrawn <- struct{}{} }()
	return s.Service.CancelLock(ctx, c, ref, o, r)
}

// contest is a file that the server's client and another machine have open. The
// other one holds an exclusive lock of its first ten bytes.
type contest struct {
	*lending
	*holder
	file   vfs.Handle
	ref    vfs.OpenRef // the client's open
	id     wire.FileID // as it was told of it
	other  vfs.Call
	theirs vfs.OpenRef
	words  *gatedCallbacks
	calls  *lockCalls
}

// contended is the range the two contend for.
var contended = vfs.ByteRange{Length: 10}

func contend(t *testing.T) *contest {
	t.Helper()
	d, svc := withPassword(t)
	c := &contest{
		words: &gatedCallbacks{t: t, over: newGate(), released: newGate(), taken: make(chan struct{}, 1<<12)},
		calls: &lockCalls{Service: svc, withdrawn: make(chan struct{}, 1<<12)},
	}
	d.VFS = c.calls
	c.lending = lendOver(t, d, svc)
	c.words.Callbacks = c.handlers.Clients.Callbacks
	c.handlers.Clients.Callbacks = c.words
	c.holder = c.holds(t, signedIn(t, c.at))
	c.file, c.other = file(t, svc), elsewhere(t, svc)
	c.reopens(t)
	res, err := svc.Open(t.Context(), c.other, vfs.OpenRequest{H: c.file, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData})
	if err != nil {
		t.Fatal(err)
	}
	c.theirs = res.Ref
	if err := c.takes(t); err != nil {
		t.Fatal(err)
	}
	return c
}

// reopens has the client open the file on its tree.
func (c *contest) reopens(t *testing.T) {
	t.Helper()
	res, err := c.lending.svc.Open(t.Context(), c.call, vfs.OpenRequest{H: c.file, Disposition: vfs.OpenExisting, Access: vfs.ReadData})
	if err != nil {
		t.Fatal(err)
	}
	c.ref = res.Ref
	if c.id, err = c.state.Files.Add(protocol.Open{Tree: c.tree, Ref: res.Ref}); err != nil {
		t.Fatal(err)
	}
}

// takes is the other machine's lock of the range, refused while a lock of the
// client's stands in its way.
func (c *contest) takes(t *testing.T) error {
	t.Helper()
	_, err := c.lending.svc.Lock(t.Context(), c.other, c.theirs, vfs.LockReq{
		Ranges: []vfs.LockRange{{ByteRange: contended, Exclusive: true}}, Owner: protocol.Open{Ref: c.theirs}.LockOwner(c.other.Client),
	})
	return err
}

// frees gives the other machine's lock back.
func (c *contest) frees(t *testing.T) {
	t.Helper()
	o := protocol.Open{Ref: c.theirs}.LockOwner(c.other.Client)
	if _, err := c.lending.svc.Unlock(t.Context(), c.other, c.theirs, &o, []vfs.ByteRange{contended}, vfs.Seqs{}, nil); err != nil {
		t.Errorf("the other machine's unlock: %v", err)
	}
}

// leavesNothing fails t where a lock or a wait of the client's is left on the range,
// of which the other machine holds no lock. A wait left would be granted by the
// first of its two unlocks, and stand in the way of its second lock.
func (c *contest) leavesNothing(t *testing.T) {
	t.Helper()
	for range 2 {
		if err := c.takes(t); err != nil {
			t.Fatalf("a lock or a wait of the client's is left on the range: %v", err)
		}
		c.frees(t)
	}
}

// locks fails t unless the client holds n locks of the range, which it gives back.
// Nothing else may be on its way to it.
func (c *contest) locks(t *testing.T, n int) {
	t.Helper()
	for i := range n + 1 {
		want := uint32(0)
		if i == n {
			want = statusRangeNotLocked
		}
		if r := c.asks(t, cmdLock, c.tree, c.element(contended, lockUnlock)); r.Status != want {
			t.Fatalf("unlock %d of the range was answered %#x, want %#x: the client is to hold %d locks of it", i+1, r.Status, want, n)
		}
	}
}

// element is the body of a LOCK of one element (MS-SMB2 2.2.26).
func (c *contest) element(r vfs.ByteRange, flags uint32) []byte {
	b := []byte{48, 0, 1, 0, 0, 0, 0, 0} // one element, and no lock sequence
	for _, v := range []uint64{c.id.Persistent, c.id.Volatile, r.Offset, r.Length} {
		b = binary.LittleEndian.AppendUint64(b, v)
	}
	return append(binary.LittleEndian.AppendUint32(b, flags), 0, 0, 0, 0)
}

// closing is the body of a CLOSE of the open (MS-SMB2 2.2.15).
func (c *contest) closing() []byte {
	b := binary.LittleEndian.AppendUint64([]byte{24, 0, 0, 0, 0, 0, 0, 0}, c.id.Persistent)
	return binary.LittleEndian.AppendUint64(b, c.id.Volatile)
}

// on is a request on the client's tree.
func (c *contest) on(cmd uint16, body ...byte) smbclient.Request {
	r := c.Request(cmd, body...)
	r.Tree = c.tree
	return r
}

// cancel is the CANCEL of r, which takes no message ID of its own.
func (c *contest) cancel(r smbclient.Request) []byte {
	return c.Encode(smbclient.Request{Command: cmdCancel, ID: r.ID, Session: r.Session, Tree: r.Tree, Body: empty})
}

// sends sends rs, each in a record of its own.
func (c *contest) sends(t *testing.T, rs ...smbclient.Request) {
	t.Helper()
	var msgs [][]byte
	for _, r := range rs {
		msgs = append(msgs, c.Encode(r))
	}
	send(t, c.Client, msgs...)
}

// waits sends a LOCK of r, and returns once the client is told that it waits.
func (c *contest) waits(t *testing.T, r vfs.ByteRange, flags uint32) smbclient.Request {
	t.Helper()
	q := c.on(cmdLock, c.element(r, flags)...)
	c.sends(t, q)
	if rs := recv(t, c.Client); len(rs) != 1 || rs[0].ID != q.ID || rs[0].Status != statusPending {
		t.Fatalf("a LOCK of a range another machine holds was answered %+v, want STATUS_PENDING", rs)
	}
	return q
}

// answers is the status each of n requests is answered for good, by its message ID,
// a success with the body of its response and any other with that of an error, each
// padded in a chain's replies.
func (c *contest) answers(t *testing.T, n int) map[uint64]uint32 {
	t.Helper()
	got := map[uint64]uint32{}
	for len(got) < n {
		for _, r := range recv(t, c.Client) {
			if r.Status == statusPending {
				continue
			}
			body := empty
			switch {
			case r.Status != 0:
				body = errorBody
			case r.Command == cmdClose: // which asked for no attributes (MS-SMB2 2.2.16)
				body = append([]byte{60}, make([]byte, 59)...)
			}
			padded := append(slices.Clone(body), make([]byte, -len(body)&7)...)
			if _, twice := got[r.ID]; twice || !c.Signed(r) || !slices.Equal(r.Body, body) && !slices.Equal(r.Body, padded) {
				t.Fatalf("a request was answered %+v, after %#x; want one signed reply to each, its body %v", r, got, body)
			}
			got[r.ID] = r.Status
		}
	}
	return got
}

// answered fails t unless the requests of want are answered as it says, and no other.
func (c *contest) answered(t *testing.T, want map[uint64]uint32) {
	t.Helper()
	if got := c.answers(t, len(want)); !maps.Equal(got, want) {
		t.Fatalf("the requests were answered %#x, want %#x", got, want)
	}
}

// withdrawals is how many times the server took a wait back from the service.
func (c *contest) withdrawals() (n int) {
	for _, op := range c.lending.svc.Ops() {
		if op == vfs.OpCancelLock {
			n++
		}
	}
	return n
}
