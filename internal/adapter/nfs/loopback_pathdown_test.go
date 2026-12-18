package nfs

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cbPathDownClient = 0x1   // SEQ4_STATUS_CB_PATH_DOWN
	backchannelFault = 0x400 // SEQ4_STATUS_BACKCHANNEL_FAULT
)

// downNode is a callbackNode whose sessions tell the service when a client
// has no back channel left on the node, over Mutations of Faults of memory:
// the faults script the service's answers, and the record keeps every
// ChannelDown made, a failed one included. Its sessions run on the memory
// service's clock, which only a test moves, so a client's lease is renewed by
// its first SEQUENCE and then only after its kept status is dropped.
type downNode struct {
	*callbackNode

	faults *vfstest.FaultService
	rec    *vfstest.Mutations
}

// newDownNode serves NFSv4 over a fresh memory service.
func newDownNode(t *testing.T) *downNode {
	t.Helper()

	return newIdleDownNode(t, 0)
}

// newIdleDownNode is newDownNode closing a connection idle for idle, where it
// is set.
func newIdleDownNode(t *testing.T, idle time.Duration) *downNode {
	t.Helper()

	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	faults := vfstest.Faults(mem)
	rec := vfstest.RecordMutations(faults)
	d.VFS = rec

	h := handlers(d)
	h.Sessions = protocol.NewSessions(
		d.Budgets, mem.Clock, rand.Reader, protocol.MarkDown(rec, nil),
	)
	t.Cleanup(h.Owners.Close)

	// The sweep waits for its first period before the node serves, so every
	// tick a test makes finds it waiting.
	armed := mem.Clock.Armed(protocol.SweepPeriod)
	h.Sessions.Run(mem.Clock)
	t.Cleanup(h.Sessions.Close)

	select {
	case <-armed:
	case <-within(t).Done():
		t.Fatal("the sessions' sweep never waited for its period")
	}

	n := &downNode{callbackNode: &callbackNode{recv: d.Budgets.Receive}, faults: faults, rec: rec}
	made := newCallbacks(h.Sessions, h.Owners)
	h.Callbacks = func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
		v := made(cl, p, minor)

		n.mu.Lock()
		n.vals = append(n.vals, v)
		n.mu.Unlock()

		return v
	}

	set := nfsSettings(only4)
	if idle > 0 {
		set.IdleTimeout = idle
	}

	srv, err := core.NewServer(d, set, core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	n.stateNode = &stateNode{t: t, mem: mem, reg: h.Sessions, addr: serving(t, srv)}
	t.Cleanup(func() {
		for _, cl := range n.held {
			dropHeld(n.reg, cl)
			n.reg.EndClient(cl)
		}
	})

	return n
}

// tick moves the memory service's clock d forward, which fires one sweep of
// the sessions, and waits for that sweep to end: the sweep waits for its next
// period only once it is done.
func (n *downNode) tick(t *testing.T, d time.Duration) {
	t.Helper()

	next := n.mem.Clock.Armed(protocol.SweepPeriod)
	n.mem.Clock.Advance(d)

	select {
	case <-next:
	case <-within(t).Done():
		t.Fatal("the sweep the clock fired never ended")
	}
}

// pastRenewal moves the clock past a client's renewal interval, so its next
// SEQUENCE renews its lease instead of reading the one its session's
// RECLAIM_COMPLETE already made.
func (n *downNode) pastRenewal(t *testing.T) {
	t.Helper()

	for range 3 {
		n.tick(t, protocol.SweepPeriod)
	}
}

// closeMarked waits for the service to have been called k ChannelDowns, then
// for every closing connection's cleanup to leave the unbinding of its back
// channels, read from the goroutines' stacks as bindWaits does: the sweep
// skips a client whose back-channel lock that cleanup still holds.
func (n *downNode) closeMarked(t *testing.T, k int) {
	t.Helper()

	closeMarked(t, n.rec, k)
}

// closeMarked is downNode's closeMarked over the calls rec recorded.
func closeMarked(t *testing.T, rec *vfstest.Mutations, k int) {
	t.Helper()

	ctx := within(t)
	for len(downs(rec)) < k {
		if ctx.Err() != nil {
			t.Fatalf("the service was called %d ChannelDowns, want %d", len(downs(rec)), k)
		}

		runtime.Gosched()
	}

	const frame = "protocol.(*Sessions).UnbindBack("

	buf := make([]byte, 1<<20)

	for {
		if n := runtime.Stack(buf, true); !strings.Contains(string(buf[:n]), frame) {
			return
		}

		if ctx.Err() != nil {
			t.Fatal("the close's cleanup never ended")
		}

		runtime.Gosched()
	}
}

// downs is every ChannelDown the service was called with.
func downs(rec *vfstest.Mutations) []vfstest.Mutation {
	var out []vfstest.Mutation

	for _, m := range rec.Calls() {
		if m.Op == vfs.OpChannelDown {
			out = append(out, m)
		}
	}

	return out
}

// foreSession is a second session of of's client, made by CREATE_SESSION on
// c with no back channel bound to it.
func (n *downNode) foreSession(
	t *testing.T,
	c *nfsclient.Client,
	of *protocol.Session,
) *protocol.Session {
	t.Helper()

	rep, err := c.Do(within(t), exchangeIDCall(t, plainUID))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])

	rep, err = c.Do(within(t), createSessionCall(plainUID, cl, n.created+1))
	if err != nil || len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x (%v)", rep.Body, err)
	}

	n.created++

	sess, ok := n.reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok || sess.Client != of.Client {
		t.Fatal("the node holds no second session of the client")
	}

	reclaimComplete(t, c, sess, plainUID, 1)

	return sess
}

// pathDown sends SEQUENCEs of p on c until one answers
// SEQ4_STATUS_CB_PATH_DOWN: the close's cleanup told the service, and the
// client's kept status was dropped.
func pathDown(t *testing.T, c *nfsclient.Client, p *peer) {
	t.Helper()

	ctx := within(t)
	for p.sequence(t, c)&cbPathDownClient == 0 {
		if ctx.Err() != nil {
			t.Fatal("no SEQUENCE answered SEQ4_STATUS_CB_PATH_DOWN after the close")
		}

		// Yield between polls, as heldN does.
		runtime.Gosched()
	}
}

// v4 is p's session as a scripted client of plainUID on c, at p's next
// sequence ID; p is not used again once it is made.
func (n *downNode) v4(c *nfsclient.Client, p *peer) *v4client {
	return &v4client{
		n:     n.stateNode,
		c:     c,
		uid:   plainUID,
		minor: 1,
		id:    uint64(p.sess.Client),
		sess:  p.sess.ID,
		seq:   p.seq,
	}
}

// offered makes a file called name and answers the type of the delegation
// cl's OPEN of it for read was offered, its stateid, and the file's handle.
func (n *downNode) offered(cl *v4client, name string) (uint32, []byte, vfs.Handle) {
	n.t.Helper()

	h := n.file(name, nil)
	typ, sid, _ := cl.openOffered(n.mem.Store.Root, name, name, shareAccessRead)

	return typ, sid, h
}

// bindWaits waits for a goroutine to wait for a lock under BackChannel.Bind,
// read from the goroutines' stacks as sendWaits does: the bind waits for its
// client's back-channel lock.
func bindWaits(t *testing.T) {
	t.Helper()

	ctx := within(t)
	buf := make([]byte, 1<<20)
	frame := runtime.FuncForPC(reflect.ValueOf((*protocol.BackChannel).Bind).Pointer()).Name()

	for {
		n := runtime.Stack(buf, true)
		for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "[sync.Mutex.Lock") && strings.Contains(g, frame+"(") {
				return
			}
		}

		if ctx.Err() != nil {
			t.Fatal("the back bind never waited for the ChannelDown in flight")
		}

		runtime.Gosched()
	}
}

// A client whose only back connection closes is marked down at the service,
// once, and its next SEQUENCE on a connection still bound to the fore channel
// carries SEQ4_STATUS_CB_PATH_DOWN, read from a renewal made after the kept
// status was dropped (RFC 8881 section 18.46.3; RFC 21 section 3.4).
func TestPathDownAfterTheLastBackConnCloses(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Fatalf("SEQUENCE with the back channel bound answered flags %#x, want no path down", got)
	}

	_ = a.Close()

	pathDown(t, f, p)

	if d := downs(n.rec); len(d) != 1 || d[0].Client != sess.Client {
		t.Errorf("the close made the ChannelDowns %+v, want one of client %v", d, sess.Client)
	}
}

// A client whose path is down is offered no delegation, since no recall could
// reach it: an OPEN for read offered a read delegation while the back channel
// was bound is offered OPEN_DELEGATE_NONE once the path is down (RFC 21
// section 3.4).
func TestNoDelegationWhilePathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}

	cl := n.v4(f, p)
	if typ, _, _ := n.offered(cl, "up"); typ != delegateRead {
		t.Fatalf("an OPEN for read with the back channel bound was offered type %d, "+
			"want a read delegation", typ)
	}

	p.seq = cl.seq

	_ = a.Close()

	pathDown(t, f, p)

	if typ, _, _ := n.offered(n.v4(f, p), "down"); typ != delegateNone {
		t.Errorf("an OPEN for read with the path down was offered type %d, want OPEN_DELEGATE_NONE",
			typ)
	}
}

// A BACKCHANNEL_CTL on a session whose back channel has no connection bound
// makes no Connect, so it does not clear the path down: the next SEQUENCE
// still carries SEQ4_STATUS_CB_PATH_DOWN, an OPEN is offered no delegation, and
// only a back bind clears the path (RFC 8881 section 18.46.3; RFC 14 section
// 5.4; RFC 21 section 3.4).
func TestBackchannelCtlWithNoBackConnKeepsThePathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	_ = a.Close()

	pathDown(t, f, p)

	from := len(n.rec.Calls())

	args := words(cbProgram, 1, flavourNone)
	wantCompound(t, "BACKCHANNEL_CTL", f, endingCall(sess, p.seq, opBackchannelCtl, args), 0, 2)
	p.seq++

	for _, m := range n.rec.Calls()[from:] {
		if m.Op == vfs.OpConnect {
			t.Errorf("BACKCHANNEL_CTL with no back connection made the calls %+v, want no Connect",
				n.rec.Calls()[from:])

			break
		}
	}

	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after BACKCHANNEL_CTL answered flags %#x, want the path still down", got)
	}

	cl := n.v4(f, p)
	if typ, _, _ := n.offered(cl, "ctl"); typ != delegateNone {
		t.Errorf("an OPEN for read after BACKCHANNEL_CTL was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}

	p.seq = cl.seq

	bindOK(t, client(t, n.addr), sess, bindBack)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the back bind answered flags %#x, want no path down", got)
	}
}

// A CREATE_SESSION of a client whose path is down that binds no back channel
// still registers the client's callbacks with one Connect, as a known
// client's CREATE_SESSION must, but leaves the path down: a SEQUENCE past
// the renewal interval still carries SEQ4_STATUS_CB_PATH_DOWN, an OPEN is
// offered no delegation, and only a back bind clears the path (RFC 8881
// sections 18.36.3 and 18.46.3; RFC 17 section 3.2; RFC 21 section 3.4).
func TestCreateSessionWithNoBackChannelKeepsThePathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	_ = a.Close()

	pathDown(t, f, p)

	from := len(n.rec.Calls())

	n.foreSession(t, f, sess)

	connects := 0

	for _, m := range n.rec.Calls()[from:] {
		if m.Op == vfs.OpConnect {
			connects++
		}
	}

	if connects != 1 {
		t.Errorf("CREATE_SESSION with no back channel made %d Connects (calls %+v), want 1",
			connects, n.rec.Calls()[from:])
	}

	n.pastRenewal(t)

	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after CREATE_SESSION with no back channel answered flags %#x, "+
			"want the path still down", got)
	}

	cl := n.v4(f, p)
	if typ, _, _ := n.offered(cl, "fore"); typ != delegateNone {
		t.Errorf("an OPEN for read after CREATE_SESSION with no back channel was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}

	p.seq = cl.seq

	bindOK(t, client(t, n.addr), sess, bindBack)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the back bind answered flags %#x, want no path down", got)
	}
}

// A back bind on a new connection after the path went down clears it: the next
// SEQUENCE carries no SEQ4_STATUS_CB_PATH_DOWN, a recall goes on the new
// connection, and an OPEN is offered a delegation again, whose recall on
// another client's conflicting OPEN goes there too and whose DELEGRETURN is
// served (RFC 8881 section 2.10.6.2; RFC 21 section 3.4).
func TestRebindClearsPathDownAndRecallGoesThere(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)
	g, h := n.grant(t, sess, "f")

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	_ = a.Close()

	pathDown(t, f, p)

	c := client(t, n.addr)
	bindOK(t, c, sess, bindBack)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the re-bind answered flags %#x, want no path down", got)
	}

	mustRecall(t, n.last(t), g, h)

	rec := callOn(t, c, "C, bound after the close")
	recalled(t, rec, h)
	answer(t, c, recallReply(t, rec, 0))

	cl := n.v4(f, p)

	typ, sid, again := n.offered(cl, "again")
	if typ != delegateRead {
		t.Fatalf("an OPEN for read after the re-bind was offered type %d, want a read delegation",
			typ)
	}

	b := n.client41(plainUID, "b", 1, fewOps)
	b.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, b.id, "ob", false, "again")).
		want(t, "B's OPEN for write of the file the client holds a delegation of",
			nfs4OK, nfs4ErrDelay)

	rec = callOn(t, c, "C, for the delegation offered after the re-bind")
	if got := sidOf(recalled(t, rec, again)); !bytes.Equal(got, sid) {
		t.Errorf("CB_RECALL names the stateid %x, want the delegation offered %x", got, sid)
	}

	answer(t, c, recallReply(t, rec, 0))
	cl.do(putFH(again), delegReturn4(sid)).want(t, "DELEGRETURN", nfs4OK, nfs4OK)
}

// Of a session's two back connections, the close of one leaves the path up: no
// ChannelDown, and no SEQ4_STATUS_CB_PATH_DOWN (RFC 21 section 3.4). A bind of
// the client, which waits for the close's cleanup to end, comes before the
// count.
func TestSecondBackConnKeepsThePathUp(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	b := client(t, n.addr)
	bindOK(t, b, sess, bindBack)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	_ = a.Close()

	waitConns(t, sess, 1)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE with a back connection left answered flags %#x, want no path down", got)
	}

	bindOK(t, client(t, n.addr), sess, bindBack)

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("closing one of two back connections made the ChannelDowns %+v, want none", d)
	}
}

// waitConns waits for sess's back channel to hold left connections.
func waitConns(t *testing.T, sess *protocol.Session, left int) {
	t.Helper()

	ctx := within(t)
	for sess.Back.Conns() != left {
		if ctx.Err() != nil {
			t.Fatalf("the back channel holds %d connections, want %d", sess.Back.Conns(), left)
		}

		runtime.Gosched()
	}
}

// A ChannelDown still running when the client binds a new back connection
// ends before the bind does: the bind waits for it, then clears the mark, so
// the client's next SEQUENCE, renewing afresh, carries no
// SEQ4_STATUS_CB_PATH_DOWN and its next OPEN is offered a delegation (RFC 21
// section 3.4).
func TestLateChannelDownLosesToTheRebind(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	hold := n.faults.Hold(vfs.OpChannelDown)
	t.Cleanup(hold.Release)

	_ = a.Close()

	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("the close made no ChannelDown")
	}

	const xid = 0x7f000001

	c := client(t, n.addr)

	args := append(append([]byte(nil), sess.ID[:]...), words(bindBack, 0)...)

	if err := c.Send(nfsclient.Encode(xid, loneCall(opBindConn, args))); err != nil {
		t.Fatal(err)
	}

	bindWaits(t)
	hold.Release()

	rec, err := c.Read(within(t))
	if err != nil {
		t.Fatalf("BIND_CONN_TO_SESSION: %v", err)
	}

	rep, err := nfsclient.Decode(rec)
	if err != nil {
		t.Fatal(err)
	}

	if st, _ := compoundStatus(t, rep); st != 0 {
		t.Fatalf("BIND_CONN_TO_SESSION answered %d, want NFS4_OK", st)
	}

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the re-bind answered flags %#x, want no path down", got)
	}

	if typ, _, _ := n.offered(n.v4(f, p), "f"); typ != delegateRead {
		t.Errorf("an OPEN for read after the re-bind was offered type %d, want a read delegation",
			typ)
	}
}

// A DESTROY_SESSION that is not the client's last marks the path down only
// where the destroyed session held a back connection and no other session of
// the client holds one: the check is the client's, not the channel's. The
// client's last session marks nothing, as the client is gone with it (RFC 21
// section 3.4).
func TestDestroySessionDownsThePath(t *testing.T) {
	// made is the session destroyed, on a, and the one kept, on b, nil when
	// the destroyed session is the client's last.
	type made struct{ gone, kept *protocol.Session }

	for _, tc := range []struct {
		name  string
		make  func(t *testing.T, n *downNode, a, b *nfsclient.Client) made
		downs int
		// calls is the calls that may change state the request makes: its
		// ChannelDown, or the Disconnect of the client's last session.
		calls int
		// flag is the path down bit SEQUENCE on the kept session answers.
		flag uint32
	}{
		{
			name: "the destroyed session held the last back connection",
			make: func(t *testing.T, n *downNode, a, b *nfsclient.Client) made {
				gone := n.session(t, a, nil)
				return made{gone, n.foreSession(t, b, gone)}
			},
			downs: 1,
			calls: 1,
			flag:  cbPathDownClient,
		},
		{
			name: "the destroyed session had no back connection",
			make: func(t *testing.T, n *downNode, a, b *nfsclient.Client) made {
				kept := n.session(t, b, nil)
				return made{n.foreSession(t, a, kept), kept}
			},
		},
		{
			name: "the kept session holds its own back connection",
			make: func(t *testing.T, n *downNode, a, b *nfsclient.Client) made {
				gone := n.session(t, a, nil)
				return made{gone, n.session(t, b, gone)}
			},
		},
		{
			name: "the destroyed session is the client's last and held a back connection",
			make: func(t *testing.T, n *downNode, a, _ *nfsclient.Client) made {
				return made{n.session(t, a, nil), nil}
			},
			calls: 1,
		},
		{
			// The first session's destroy marks the path down once, so the
			// client is left with two sessions and no back connection.
			name: "neither session has a back connection",
			make: func(t *testing.T, n *downNode, a, b *nfsclient.Client) made {
				c := client(t, n.addr)
				first := n.session(t, c, nil)
				gone, kept := n.foreSession(t, a, first), n.foreSession(t, b, first)

				wantCompound(t, "DESTROY_SESSION", c, loneCall(opDestroySession, first.ID[:]), 0, 1)

				return made{gone, kept}
			},
			flag: cbPathDownClient,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newDownNode(t)
			a, b := client(t, n.addr), client(t, n.addr)
			m := tc.make(t, n, a, b)
			gone, kept := m.gone, m.kept

			var p *peer
			if kept != nil {
				p = &peer{sess: kept, seq: 2, recv: n.recv}
				p.sequence(t, b)
			}

			before, from := len(downs(n.rec)), len(n.rec.Calls())

			wantCompound(t, "DESTROY_SESSION", a, loneCall(opDestroySession, gone.ID[:]), 0, 1)

			if d := downs(n.rec)[before:]; len(d) != tc.downs {
				t.Errorf("DESTROY_SESSION made the ChannelDowns %+v, want %d", d, tc.downs)
			}

			if c := n.rec.Calls()[from:]; len(c) != tc.calls {
				t.Errorf("DESTROY_SESSION made the calls %+v, want %d (RFC 20 section 4.3)",
					c, tc.calls)
			}

			if p == nil {
				return
			}

			if got := p.sequence(t, b) & cbPathDownClient; got != tc.flag {
				t.Errorf(
					"SEQUENCE on the kept session answered path down %#x, want %#x",
					got,
					tc.flag,
				)
			}
		})
	}
}

// A fore-only bind of a connection already bound to the back channel is
// NFS4ERR_INVAL and changes nothing: the path stays up and no ChannelDown is
// made (RFC 8881 section 18.34.3).
func TestForeOnlyRebindOfBackConn(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, a)

	if _, st := bind(t, a, sess, bindFore); st != uint32(wire.NFS4ErrInval) {
		t.Errorf("a fore-only bind of the back connection answered %d, want %d, NFS4ERR_INVAL",
			st, wire.NFS4ErrInval)
	}

	if got := p.sequence(t, a); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the refused bind answered flags %#x, want no path down", got)
	}

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the refused bind made the ChannelDowns %+v, want none", d)
	}
}

// A renewal that read the service before the path went down, and settles
// after, keeps nothing: the status a renewal made after the drop read stays
// the one SEQUENCE serves, SEQ4_STATUS_CB_PATH_DOWN with it, though both
// claimed at the same reading of a clock that has not moved (RFC 21 section
// 3.4).
func TestStaleRenewalDoesNotHideTheDrop(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	back := n.session(t, a, nil)

	b, c := client(t, n.addr), client(t, n.addr)
	// The held SEQUENCE keeps its receive charge, so neither peer waits for
	// the budget to empty until it is released.
	pb := &peer{sess: n.foreSession(t, b, back), seq: 2}
	pc := &peer{sess: n.foreSession(t, c, back), seq: 2}

	hold := n.faults.Hold(vfs.OpRenew)
	hold.AnswerRenew(vfs.ClientStatus{})
	t.Cleanup(hold.Release)

	n.pastRenewal(t)

	ctx := within(t)
	out := make(chan error, 1)

	go func() {
		_, err := b.Do(ctx, sessionCall(pb.sess, pb.seq, 0, false))
		out <- err
	}()

	select {
	case <-hold.Reached():
	case <-ctx.Done():
		t.Fatal("the SEQUENCE made no renewal")
	}

	_ = a.Close()

	pathDown(t, c, pc)
	hold.Release()

	if err := <-out; err != nil {
		t.Fatalf("the held SEQUENCE: %v", err)
	}

	pc.recv = n.recv
	if got := pc.sequence(t, c); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after the stale renewal settled answered flags %#x, want path down", got)
	}
}

// A node's Stop closes every connection and makes no ChannelDown: the client's
// back channel is not down at the service, only this node's (RFC 21 section
// 3.4). The adapter is the one New builds.
func TestStopMakesNoChannelDown(t *testing.T) {
	d := leakChecked(t)
	rec := vfstest.RecordMutations(d.VFS)
	d.VFS = rec

	srv := serve(t, d, nfsSettings(only4))
	c := client(t, serving(t, srv))
	backSession(t, c, srv.sessions, plainUID, 1, flavourNone, nil)

	if err := srv.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if d := downs(rec); len(d) != 0 {
		t.Errorf("Stop made the ChannelDowns %+v, want none", d)
	}
}

// Of a client's two sessions, each with its own back connection, the close of
// one session's only connection leaves the path up: the other session can
// still be called (RFC 21 section 3.4). A bind of the client, which waits for
// the close's cleanup to end, comes before the count.
func TestOtherSessionsBackChannelKeepsThePathUp(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	first := n.session(t, a, nil)

	b := client(t, n.addr)
	second := n.session(t, b, first)

	f := client(t, n.addr)
	bindOK(t, f, first, bindFore)

	pa := &peer{sess: first, seq: 2, recv: n.recv}
	pb := &peer{sess: second, seq: 2, recv: n.recv}

	pa.sequence(t, f)
	pb.sequence(t, b)

	_ = a.Close()

	unbound(t, first)

	if got := pa.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE on the first session answered flags %#x, want no path down", got)
	}

	if got := pb.sequence(t, b); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE on the second session answered flags %#x, want no path down", got)
	}

	bindOK(t, client(t, n.addr), second, bindBack)

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the close made the ChannelDowns %+v, want none", d)
	}
}

// A back bind drops a kept status that shows the path down though no mark of
// this node's is pending, the status a renewal keeps after a mark that landed
// between a registration's Connect and its Rebound, which took the mark: the
// next SEQUENCE renews and carries no SEQ4_STATUS_CB_PATH_DOWN (RFC 8881
// section 18.46.3; RFC 21 section 3.4). A held call waits before the service
// answers, so no hold lands a mark after Connect; the scripted renewal keeps
// the status that interleaving leaves.
func TestRebindDropsAKeptPathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	n.faults.AnswerRenew(vfs.ClientStatus{ChannelDown: true})

	n.pastRenewal(t)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Fatalf("SEQUENCE over a kept path down answered flags %#x, want path down", got)
	}

	bindOK(t, client(t, n.addr), sess, bindBack)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the re-bind answered flags %#x, want no path down", got)
	}
}

// A registration takes this node's mark once: after a back bind took it, a
// sibling's CREATE_SESSION keeps the status a renewal since kept, and that
// sibling's first SEQUENCE is served it (RFC 21 section 3.4).
func TestRegistrationAfterARebindKeepsTheKeptStatus(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	_ = a.Close()

	pathDown(t, f, p)
	bindOK(t, client(t, n.addr), sess, bindBack)

	n.faults.AnswerRenew(vfs.ClientStatus{AdminRevoked: true})

	if got := p.sequence(t, f); got&seqAdminRevoked == 0 {
		t.Fatalf("SEQUENCE after the re-bind answered flags %#x, want the renewal's %#x",
			got, seqAdminRevoked)
	}

	b := client(t, n.addr)
	ps := &peer{sess: n.foreSession(t, b, sess), seq: 2, recv: n.recv}

	if got := ps.sequence(t, b); got&seqAdminRevoked == 0 {
		t.Errorf("the sibling's first SEQUENCE answered flags %#x, want the kept status's %#x",
			got, seqAdminRevoked)
	}
}

// failBackBind sends a back bind of sess on a new connection whose
// registration fails, after the client's other back connection, on a, closed
// while the registration was out, and answers the calls that may change state
// the bind's request made.
func (n *downNode) failBackBind(
	t *testing.T,
	a *nfsclient.Client,
	sess *protocol.Session,
) []vfstest.Mutation {
	t.Helper()

	hold := n.faults.Hold(vfs.OpConnect)

	const xid = 0x7f000000

	b := client(t, n.addr)

	args := append(append([]byte(nil), sess.ID[:]...), words(bindBack, 0)...)
	from := len(n.rec.Calls())

	if err := b.Send(nfsclient.Encode(xid, loneCall(opBindConn, args))); err != nil {
		t.Fatal(err)
	}

	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("the back bind's registration never reached Connect")
	}

	_ = a.Close()

	waitConns(t, sess, 1)

	hold.Fail(&vfs.Delay{Cause: vfs.DelayResources})
	hold.Release()

	rec, err := b.Read(within(t))
	if err != nil {
		t.Fatalf("BIND_CONN_TO_SESSION: %v", err)
	}

	rep, err := nfsclient.Decode(rec)
	if err != nil {
		t.Fatal(err)
	}

	if st, _ := compoundStatus(t, rep); st == 0 {
		t.Fatal("BIND_CONN_TO_SESSION with a failed registration answered NFS4_OK")
	}

	return n.rec.Calls()[from:]
}

// A back bind whose registration fails takes its connection off again and,
// where that leaves the client with no back connection, leaves the path's
// ChannelDown to the next sweep: the request makes its Connect alone, one call
// that may change state (RFC 20 section 4.3), and the sweep marks the path
// down as a close does (RFC 21 section 3.4).
func TestFailedBackBindMarksThePathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	calls := n.failBackBind(t, a, sess)
	if len(calls) != 1 || calls[0].Op != vfs.OpConnect {
		t.Errorf("the failed back bind made the calls %+v, want its Connect alone", calls)
	}

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 || d[0].Client != sess.Client {
		t.Errorf("the sweep after the failed back bind made the ChannelDowns %+v, want one of %v",
			d, sess.Client)
	}
}

// A back bind that succeeds before the sweep makes the ChannelDown a failed
// bind left owed moot: the sweep makes none (RFC 21 section 3.4).
func TestBindBeforeTheSweepDropsAFailedBindsMark(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	n.failBackBind(t, a, sess)
	bindOK(t, client(t, n.addr), sess, bindBack)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the sweep after the re-bind made the ChannelDowns %+v, want none", d)
	}
}

// A renewal answered NFS4ERR_STALE_CLIENTID ends the client's sessions on the
// node and makes no ChannelDown: the client is gone, not its back channel (RFC
// 21 section 3.4).
func TestStaleClientRenewalMakesNoChannelDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	n.faults.Fail(vfs.OpRenew, &vfs.StateError{Kind: vfs.StateStaleClient})

	n.pastRenewal(t)

	rep, err := a.Do(within(t), sessionCall(sess, 2, 0, false))
	if err != nil {
		t.Fatalf("SEQUENCE: %v", err)
	}

	if st := sequenceStatus(t, rep); st != statusBadSession {
		t.Fatalf("SEQUENCE over a stale client answered %d, want %d", st, statusBadSession)
	}

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the stale client's end made the ChannelDowns %+v, want none", d)
	}

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the sweep after the stale client's end made the ChannelDowns %+v, want none", d)
	}
}

// errStoreDown is a ChannelDown the service fails for a reason of its own,
// not the client's: the call stays owed.
var errStoreDown = errors.New("the store is down")

// A ChannelDown the service fails is made again by the next sweep, and once
// it succeeds the client's next SEQUENCE carries SEQ4_STATUS_CB_PATH_DOWN, so
// the record does not keep offering delegations on a dead path (RFC 21
// section 3.4).
func TestFailedChannelDownIsRepeatedBySweep(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	n.faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = a.Close()

	n.closeMarked(t, 1)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 2 || d[1].Client != sess.Client {
		t.Fatalf("the close and one sweep made the ChannelDowns %+v, want two of client %v",
			d, sess.Client)
	}

	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after the sweep's ChannelDown answered flags %#x, want path down", got)
	}

	if typ, _, _ := n.offered(n.v4(f, p), "f"); typ != delegateNone {
		t.Errorf("an OPEN for read after the sweep's ChannelDown was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}
}

// A ChannelDown left owed is not made once the client binds a back
// connection again: the bind cleared what it would mark (RFC 21 section 3.4).
func TestOwedChannelDownClearedByBind(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	n.faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = a.Close()

	n.closeMarked(t, 1)
	bindOK(t, client(t, n.addr), sess, bindBack)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("the sweep after the re-bind made the ChannelDowns %+v, want the failed one", d)
	}
}

// A ChannelDown the service fails on the close and on the next sweep stays
// owed: the record is not marked and SEQUENCE carries no
// SEQ4_STATUS_CB_PATH_DOWN while it fails, and the sweep after makes it
// (RFC 21 section 3.4).
func TestChannelDownFailingTwiceStaysOwed(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, f)

	n.faults.Fail(vfs.OpChannelDown, errStoreDown)
	n.faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = a.Close()

	n.closeMarked(t, 1)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 2 {
		t.Fatalf("the close and one sweep made the ChannelDowns %+v, want two", d)
	}

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE while the ChannelDown fails answered flags %#x, want no path down", got)
	}

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 3 {
		t.Fatalf("the close and two sweeps made the ChannelDowns %+v, want three", d)
	}

	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after the ChannelDown succeeded answered flags %#x, want path down", got)
	}
}

// A ChannelDown the service answers NFS4ERR_STALE_CLIENTID is not owed: the
// client is gone, and no sweep makes it again (RFC 21 section 3.4).
func TestOwedChannelDownOfAReleasedClientIsDropped(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	n.session(t, a, nil)

	n.faults.Fail(vfs.OpChannelDown, &vfs.StateError{Kind: vfs.StateStaleClient})

	_ = a.Close()

	n.closeMarked(t, 1)
	n.tick(t, protocol.SweepPeriod)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("the close and two sweeps made the ChannelDowns %+v, want the stale one alone", d)
	}
}

// A silent channel's ChannelDown the service answers with a stale client is
// dropped, not repeated: the sweeps after it find the channel holding no
// connection and mark nothing, so the service is not called each period for
// a client it said is gone (RFC 21 section 3.4).
func TestSilentChannelStaleMarkIsNotRepeated(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	n.faults.Fail(vfs.OpChannelDown, &vfs.StateError{Kind: vfs.StateStaleClient})
	n.tick(t, callDeadline+protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Fatalf("the sweep past the deadline made the ChannelDowns %+v, want the stale one", d)
	}

	n.tick(t, protocol.SweepPeriod)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("two later sweeps made the ChannelDowns %+v, want the stale one alone", d)
	}
}

// A client that answers no recall for the whole callback deadline has every
// slot retired, so its back channel is silent: the sweep unbinds it, leaving
// the connection open for its fore channel, sends nothing more on it and
// marks the path down once, so an OPEN is offered no delegation (RFC 21
// section 3.4; RFC 24 section 5.1).
func TestSilentClientDownsThePath(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, a)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	n.tick(t, callDeadline+protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 || d[0].Client != sess.Client {
		t.Fatalf("the sweep past the deadline made the ChannelDowns %+v, want one of client %v",
			d, sess.Client)
	}

	if got := p.sequence(t, a); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE on the silent client's connection answered flags %#x, want path down",
			got)
	}

	if c := sess.Back.Conns(); c != 0 {
		t.Errorf("the silent back channel holds %d connections, want none", c)
	}

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("a second sweep left the ChannelDowns %+v, want one", d)
	}

	nothingRead(t, a)

	if typ, _, _ := n.offered(n.v4(a, p), "o"); typ != delegateNone {
		t.Errorf("an OPEN for read of the silent client was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}
}

// A silent back channel stays silent: a back bind to it and a BACKCHANNEL_CTL
// make no Connect, so the path stays down and the session's SEQUENCE answers
// both SEQ4_STATUS_BACKCHANNEL_FAULT and SEQ4_STATUS_CB_PATH_DOWN, with no
// second ChannelDown, and an OPEN is offered no delegation; the session's end
// and a new session with fresh slots clear both, and an OPEN there is offered
// one (RFC 8881 section 18.46.3; RFC 21 section 3.4).
func TestSilentRebindStaysDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	p := &peer{
		sess: sess,
		seq:  2,
		recv: n.recv,
	}
	if got := p.sequence(t, f); got&backchannelFault != 0 {
		t.Fatalf("SEQUENCE on a working back channel answered flags %#x, want no fault", got)
	}

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	n.tick(t, callDeadline+protocol.SweepPeriod)

	from := len(n.rec.Calls())

	bindOK(t, client(t, n.addr), sess, bindBack)

	args := words(cbProgram, 1, flavourNone)
	wantCompound(t, "BACKCHANNEL_CTL", f, endingCall(sess, p.seq, opBackchannelCtl, args), 0, 2)
	p.seq++

	for _, m := range n.rec.Calls()[from:] {
		if m.Op == vfs.OpConnect {
			t.Errorf("a bind to the silent channel made the calls %+v, want no Connect",
				n.rec.Calls()[from:])

			break
		}
	}

	const both = backchannelFault | cbPathDownClient
	if got := p.sequence(t, f); got&both != both {
		t.Errorf("SEQUENCE on the silent session answered flags %#x, want %#x set", got, both)
	}

	cl := n.v4(f, p)
	if typ, _, _ := n.offered(cl, "silent"); typ != delegateNone {
		t.Errorf("an OPEN for read on the silent session was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}

	p.seq = cl.seq

	// The sweep unbinds the rebound connection again, but the client is
	// marked down already: no second ChannelDown.
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("the sweep after the rebind left the ChannelDowns %+v, want one", d)
	}

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	fresh := &peer{
		sess: n.session(t, c, sess),
		seq:  2,
		recv: n.recv,
	}

	if got := fresh.sequence(t, c); got&both != 0 {
		t.Errorf("SEQUENCE on the new session answered flags %#x, want neither of %#x", got, both)
	}

	if typ, _, _ := n.offered(n.v4(c, fresh), "fresh"); typ != delegateRead {
		t.Errorf("an OPEN for read on the new session was offered type %d, want a read delegation",
			typ)
	}
}

// A recall held when its session's only back connection closed survives the
// session's end: the sweep after the client's next session with a back
// channel sends it as a new call, on that session's first slot at sequence
// ID 1, and the client's DELEGRETURN of it is served: the delegation is
// returned, not revoked (RFC 8881 sections 2.10.6.1 and 18.36.4; RFC 21
// section 3.4).
func TestHeldRecallSurvivesSessionEnd(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	_ = a.Close()

	n.closeMarked(t, 1)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	fresh := n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)

	at := seqAt(rec)
	if got := protocol.SessionID(rec[at-sessionIDLen : at]); got != fresh.ID {
		t.Errorf("the held recall went on session %x, want the new session %x", got, fresh.ID)
	}

	wantSlotSeq(t, "the held recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))

	sid := sidOf(recalled(t, rec, h))
	n.v4(c, &peer{sess: fresh, seq: 2, recv: n.recv}).do(putFH(h), delegReturn4(sid)).
		want(t, "the DELEGRETURN of the held recall's delegation", nfs4OK, nfs4OK)
}

// A recall the client answers NFS4ERR_DELAY or NFS4ERR_BAD_STATEID is sent
// again by the next sweep, as a new call on the slot's next sequence ID, and
// not by the one after, however it is answered: that sweep sends only a
// recall held since; one answered NFS4_OK is not sent again (RFC 8881 section
// 20.2.4).
func TestHeldRecallResentOnceBySweep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status uint32
	}{{"NFS4ERR_DELAY", cbDelay}, {"NFS4ERR_BAD_STATEID", cbBadStateid}} {
		t.Run(tc.name, func(t *testing.T) {
			n := newDownNode(t)
			// Two slots, so the channel holds two recalls, though the answers'
			// target highest slot of 0 keeps every call on slot 0.
			c, p, v := n.peer(t, 2)
			g, h := n.grant(t, p.sess, "f")

			mustRecall(t, v, g, h)
			answer(t, c, recallReply(t, readCall(t, c), tc.status))
			heldN(t, p.sess.Back, 1)

			n.tick(t, protocol.SweepPeriod)

			rec := readCall(t, c)
			recalled(t, rec, h)
			wantSlotSeq(t, "the recall sent again", rec, 0, 2)
			answer(t, c, recallReply(t, rec, tc.status))

			// A recall of another grant, answered the same: once both are
			// held, both answers have freed the slot, so the next sweep finds
			// it free and the one recall it sends shows which of the two it
			// sent again.
			other, oh := n.grant(t, p.sess, "other")
			mustRecall(t, v, other, oh)

			rec = readCall(t, c)
			wantSlotSeq(t, "the other recall", rec, 0, 3)
			answer(t, c, recallReply(t, rec, tc.status))
			heldN(t, p.sess.Back, 2)

			n.tick(t, protocol.SweepPeriod)

			rec = readCall(t, c)
			recalled(t, rec, oh)
			wantSlotSeq(t, "the other recall sent again", rec, 0, 4)
			answer(t, c, recallReply(t, rec, 0))

			nothingRead(t, c)
		})
	}
}

// A recall sent again keeps the deadline of its first send: when the client
// answers the resend NFS4ERR_DELAY or NFS4ERR_BAD_STATEID after that
// deadline, the channel holds nothing and sends it no third time.
func TestResentRecallIsNotSentAThirdTime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status uint32
	}{{"NFS4ERR_DELAY", cbDelay}, {"NFS4ERR_BAD_STATEID", cbBadStateid}} {
		t.Run(tc.name, func(t *testing.T) {
			n := newDownNode(t)
			c, p, v := n.peer(t, 2)
			g, h := n.grant(t, p.sess, "f")

			mustRecall(t, v, g, h)
			rec := readCall(t, c)

			n.tick(t, 25*time.Second)

			answer(t, c, recallReply(t, rec, tc.status))
			heldN(t, p.sess.Back, 1)

			n.tick(t, protocol.SweepPeriod) // 30 s: the one resend

			rec = readCall(t, c)
			recalled(t, rec, h)

			n.tick(t, protocol.SweepPeriod) // 35 s: the first send's deadline

			answer(t, c, recallReply(t, rec, tc.status))

			n.tick(t, protocol.SweepPeriod) // 40 s

			nothingRead(t, c)

			if got := len(p.sess.Back.Overtaken()); got != 0 {
				t.Errorf("the late answer to the resend held %d recalls, want none", got)
			}
		})
	}
}

// heldN waits until b holds n recalls, which its answers' handling sets
// under the same lock that frees their slots.
func heldN(t *testing.T, b *protocol.BackChannel, n int) {
	t.Helper()

	ctx := within(t)
	for len(b.Overtaken()) < n {
		if ctx.Err() != nil {
			t.Fatalf("the back channel holds %d recalls, want %d", len(b.Overtaken()), n)
		}

		runtime.Gosched()
	}
}

// The adapter's Start runs the sessions' sweep on the ticks it was built with,
// and its Stop ends it: a ChannelDown the service failed at a close is made
// again one sweep period later, with no sweep started by the test (RFC 21
// section 3.4).
func TestStartRunsTheSweep(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	faults := vfstest.Faults(mem)
	rec := vfstest.RecordMutations(faults)
	d.VFS = rec

	srv, err := build(d, nfsSettings(only4), wiring{clock: hostClock{}, ticks: mem.Clock})
	if err != nil {
		t.Fatal(err)
	}

	armed := mem.Clock.Armed(protocol.SweepPeriod)

	start(t, srv)

	select {
	case <-armed:
	case <-within(t).Done():
		t.Fatal("Start left the sessions' sweep unstarted")
	}

	c := client(t, serving(t, srv))
	sess := backSession(t, c, srv.sessions, plainUID, 1, flavourNone, nil)

	faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = c.Close()

	closeMarked(t, rec, 1)

	next := mem.Clock.Armed(protocol.SweepPeriod)
	mem.Clock.Advance(protocol.SweepPeriod)

	select {
	case <-next:
	case <-within(t).Done():
		t.Fatal("the sweep the clock fired never ended")
	}

	if d := downs(rec); len(d) != 2 || d[1].Client != sess.Client {
		t.Errorf("the close and one sweep made the ChannelDowns %+v, want two of client %v",
			d, sess.Client)
	}
}

// A recall the client answers NFS4ERR_DELAY near its deadline is held, and
// dropped by the first sweep past the deadline rather than sent again: a
// recall is never made past the bound of a callback to its client (RFC 24
// section 5.1; RFC 14 section 5.3).
func TestHeldRecallDroppedAtItsDeadline(t *testing.T) {
	n := newDownNode(t)
	c, p, v := n.peer(t, 1)
	g, h := n.grant(t, p.sess, "f")

	mustRecall(t, v, g, h)
	rec := readCall(t, c)

	n.tick(t, callDeadline-2*time.Second)

	answer(t, c, recallReply(t, rec, cbDelay))
	heldN(t, p.sess.Back, 1)

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, c)

	if held := p.sess.Back.Overtaken(); len(held) != 0 {
		t.Errorf("the sweep past the deadline left %d recalls held, want none", len(held))
	}
}

// A silent back channel lets its connection go: once the sweep unbinds it,
// the connection, which nothing else holds, closes at its idle deadline. core's
// clock is set only from core's own tests, so the idle deadline passes in real
// time (RFC 20 section 4.7; RFC 21 section 3.4).
func TestSilentChannelReleasesItsConnection(t *testing.T) {
	n := newIdleDownNode(t, time.Second)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	n.tick(t, callDeadline+protocol.SweepPeriod)

	if _, err := a.Read(within(t)); !errors.Is(err, io.EOF) {
		t.Fatalf("the silent channel's connection answered %v, want its close at the idle deadline",
			err)
	}
}

// A Send waiting for a slot when the channel goes silent is woken and
// answered ErrChannelSilent, not left to its context's end (RFC 21 section
// 3.4).
func TestSilentChannelWakesAWaitingSend(t *testing.T) {
	n := newDownNode(t)
	c, p, v := n.peer(t, 1)
	g, h := n.grant(t, p.sess, "f")

	mustRecall(t, v, g, h)
	readCall(t, c)

	ctx, ops := within(t), recall(t)
	sent := make(chan error, 1)

	go func() { sent <- p.sess.Back.Send(ctx, ops) }()

	sendWaits(t)

	n.tick(t, callDeadline+protocol.SweepPeriod)

	if err := <-sent; !errors.Is(err, protocol.ErrChannelSilent) {
		t.Errorf("the waiting Send answered %v, want %v", err, protocol.ErrChannelSilent)
	}
}

// A sweep makes no owed ChannelDown once the adapter's stop began: the one in
// flight ends, and the next client's waits for the node's return (RFC 21
// section 3.4).
func TestSweepMakesNoChannelDownOnceStopping(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	n.session(t, a, nil)

	// The other client's second session has its back channel on b.
	other := n.client41(plainUID, "the other client", 2, 8)
	b := client(t, n.addr)

	call := backSessionCall(plainUID, other.id, other.next, 1, flavourNone, nil)

	rep, err := b.Do(within(t), call)
	if err != nil || len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION of the other client answered %x (%v)", rep.Body, err)
	}

	n.faults.Fail(vfs.OpChannelDown, errStoreDown)
	n.faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = a.Close()

	n.closeMarked(t, 1)

	_ = b.Close()

	n.closeMarked(t, 2)

	hold := n.faults.Hold(vfs.OpChannelDown)
	next := n.mem.Clock.Armed(protocol.SweepPeriod)
	n.mem.Clock.Advance(protocol.SweepPeriod)

	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("the sweep made no owed ChannelDown")
	}

	n.reg.Stopping()
	hold.Release()

	select {
	case <-next:
	case <-within(t).Done():
		t.Fatal("the sweep the clock fired never ended")
	}

	if d := downs(n.rec); len(d) != 3 {
		t.Errorf("the sweep after the stop began made the ChannelDowns %+v, want 3", d)
	}
}

// A client whose session has no back channel owes no ChannelDown, so the
// sweep makes none and its kept status stays: its SEQUENCE carries no
// SEQ4_STATUS_CB_PATH_DOWN (RFC 21 section 3.4).
func TestSweepMarksNoClientWithoutABackChannel(t *testing.T) {
	n := newDownNode(t)

	cl := n.client41(plainUID, "a fore channel only", 2, 8)

	sess, ok := n.reg.Get(cl.sess)
	if !ok {
		t.Fatal("the node holds no session of the client")
	}

	p := &peer{sess: sess, seq: cl.seq, recv: n.recv}
	p.sequence(t, cl.c)

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the sweep made the ChannelDowns %+v, want none", d)
	}

	if got := p.sequence(t, cl.c); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the sweep answered flags %#x, want no path down", got)
	}
}

// Closing the registry ends the sweep's ChannelDown in flight rather than
// waiting for the service: the stop of the adapter is not held on a slow
// store (RFC 20 section 4.7).
func TestCloseEndsTheSweepsChannelDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	n.session(t, a, nil)

	n.faults.Fail(vfs.OpChannelDown, errStoreDown)

	_ = a.Close()

	n.closeMarked(t, 1)

	hold := n.faults.Hold(vfs.OpChannelDown)
	n.mem.Clock.Advance(protocol.SweepPeriod)

	select {
	case <-hold.Reached():
	case <-within(t).Done():
		t.Fatal("the sweep made no owed ChannelDown")
	}

	closed := make(chan struct{})

	go func() {
		n.reg.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-within(t).Done():
		hold.Release()
		t.Fatal("Close waited for the sweep's ChannelDown in flight")
	}
}

// heldAtClose is a session of a fresh client with its back channel on its
// own connection and its fore channel bound to f too, holding the recall of
// a fresh grant read on the back connection when that connection closed.
func (n *downNode) heldAtClose(t *testing.T, f *nfsclient.Client) *protocol.Session {
	t.Helper()

	a := client(t, n.addr)
	sess := n.session(t, a, nil)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	_ = a.Close()

	n.closeMarked(t, 1)

	return sess
}

// A recall the client carries from an ended session keeps the deadline of
// its first sending: the first sweep past it drops the recall rather than
// send it on the client's next session, whose slot stays free for the next
// recall (RFC 24 section 5.1; RFC 8881 section 2.10.6.2).
func TestCarriedRecallDroppedAtItsDeadline(t *testing.T) {
	n := newDownNode(t)

	f := client(t, n.addr)
	sess := n.heldAtClose(t, f)

	n.tick(t, callDeadline-protocol.SweepPeriod)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	fresh := n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, c)

	g, h := n.grant(t, fresh, "g")
	mustRecall(t, n.last(t), g, h)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the next recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
}

// A carried recall sent on the client's next session keeps the deadline of
// its first sending there too: unanswered, its slot is retired once that
// deadline passes, and not a whole deadline after it was carried, so the new
// session's SEQUENCE answers SEQ4_STATUS_BACKCHANNEL_FAULT (RFC 24 section
// 5.1; RFC 8881 section 18.46.3).
func TestCarriedRecallKeepsItsDeadline(t *testing.T) {
	n := newDownNode(t)

	f := client(t, n.addr)
	sess := n.heldAtClose(t, f)

	n.tick(t, callDeadline-2*protocol.SweepPeriod)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	fresh := &peer{
		sess: n.session(t, c, sess),
		seq:  2,
		recv: n.recv,
	}

	n.tick(t, protocol.SweepPeriod)

	readCall(t, c)

	n.tick(t, protocol.SweepPeriod)

	if got := fresh.sequence(t, c); got&backchannelFault == 0 {
		t.Errorf("SEQUENCE past the carried recall's first deadline answered flags %#x, "+
			"want SEQ4_STATUS_BACKCHANNEL_FAULT", got)
	}
}

// A session's end sends its held recall at once on the back channel of
// another session of the client still bound, with no sweep: on that
// session's first slot at sequence ID 1 (RFC 8881 sections 2.10.6.1 and
// 18.36.4).
func TestHeldRecallGoesToAnotherBoundSessionAtTheEnd(t *testing.T) {
	n := newDownNode(t)

	b := client(t, n.addr)
	other := n.session(t, b, nil)

	a := client(t, n.addr)
	sess := n.session(t, a, other)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	_ = a.Close()

	unbound(t, sess)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	rec := callOn(t, b, "B, the other session's back connection")
	recalled(t, rec, h)

	at := seqAt(rec)
	if got := protocol.SessionID(rec[at-sessionIDLen : at]); got != other.ID {
		t.Errorf("the held recall went on session %x, want the other session %x", got, other.ID)
	}

	wantSlotSeq(t, "the held recall", rec, 0, 1)
	answer(t, b, recallReply(t, rec, 0))
}

// A recall the client refused SYSTEM_ERR on the session's own connection,
// which then carries its DESTROY_SESSION, is carried to the client's next
// session, as pynfs's DSESS9003 does it.
func TestRecallRefusedThenDestroyedIsCarried(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	rec := readCall(t, a)

	r := golden(t, cbReplyGolden)[:cbrAccept]
	copy(r, rec[:wire.XIDLen])
	answer(t, a, append(r, words(wire.AcceptSystemErr)...))

	wantCompound(t, "DESTROY_SESSION", a, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	again := callOn(t, c, "C, the new session's back connection")
	recalled(t, again, h)
	answer(t, c, recallReply(t, again, 0))
}

// A recall still on a connection bound when its session ends, unanswered,
// is carried to the client's next session: the sweep after the client's next
// session sends it on that session's first slot at sequence ID 1, as pynfs's
// DSESS9003 expects (RFC 8881 sections 2.10.6.2 and 18.37.3).
func TestRecallInFlightAtTheEndIsCarried(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
}

// A recall the client answered NFS4ERR_DELAY, held for the sweep to send
// again, is carried when its session ends: the sweep after the client's
// next session sends it on that session's first slot at sequence ID 1
// (RFC 8881 sections 2.10.6.1, 18.36.4 and 20.2.4).
func TestRecallAnsweredDelayIsCarried(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	answer(t, a, recallReply(t, readCall(t, a), cbDelay))
	heldN(t, sess.Back, 1)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
}

// A session's end sends nothing on the client's other session whose back
// channel two refusals made silent, though its slot is free: a silent
// channel is never sent on again (RFC 21 section 3.4).
func TestHeldRecallNotSentOnASilentSession(t *testing.T) {
	n := newDownNode(t)

	f := client(t, n.addr)
	sess := n.heldAtClose(t, f)

	b := client(t, n.addr)
	p := &peer{
		sess: n.session(t, b, sess),
		seq:  2,
		recv: n.recv,
	}

	for range 2 {
		p.mustSend(t)
		answer(t, b, unavailReply(t, readCall(t, b)))
		p.sequence(t, b)
	}

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	nothingRead(t, b)
}

// A recall carried from an ended session while the client's other session
// has every back slot busy goes out on the wire in the first slot the client
// frees, at that slot's next sequence ID, before a recall already waiting
// for a slot there (RFC 8881 section 2.10.6.1).
func TestCarriedRecallTakesTheFirstFreedSlotOnTheWire(t *testing.T) {
	n := newDownNode(t)

	b := client(t, n.addr)
	other := n.session(t, b, nil)

	a := client(t, n.addr)
	sess := n.session(t, a, other)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	if err := other.Back.Send(within(t), recall(t)); err != nil {
		t.Fatalf("Send on the other session answered %v, want nil", err)
	}

	busy := callOn(t, b, "B, the other session's back connection")

	_ = a.Close()

	unbound(t, sess)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	done := make(chan error, 1)

	go func() { done <- other.Back.Send(within(t), recall(t)) }()

	sendWaits(t)

	answer(t, b, recallReply(t, busy, 0))

	// No hook reaches the delivery from here, so the bounded read is the
	// assertion: a carried recall never written fails it with this name.
	rec := callOn(t, b, "B, where the freed slot must carry the held recall")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 2)
	answer(t, b, recallReply(t, rec, 0))

	next := callOn(t, b, "B, where the waiting recall goes once the slot is free again")
	wantSlotSeq(t, "the waiting recall", next, 0, 3)
	answer(t, b, recallReply(t, next, 0))

	if err := <-done; err != nil {
		t.Errorf("the waiting Send answered %v, want nil", err)
	}
}

// twoSlotSession is a session of a fresh client made by CREATE_SESSION with
// its back channel on c and two back slots.
func (n *downNode) twoSlotSession(t *testing.T, c *nfsclient.Client) *protocol.Session {
	t.Helper()

	return n.twoSlotSessionOf(t, c, nil)
}

// twoSlotSessionOf is twoSlotSession of of's client when of is set.
func (n *downNode) twoSlotSessionOf(
	t *testing.T,
	c *nfsclient.Client,
	of *protocol.Session,
) *protocol.Session {
	t.Helper()

	const slots = 2

	rep, err := c.Do(within(t), exchangeIDCall(t, plainUID))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	if of != nil {
		seq = n.created + 1
	}

	rep, err = c.Do(within(t), backSessionCall(plainUID, cl, seq, slots, flavourNone, nil))
	if err != nil || len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x (%v)", rep.Body, err)
	}

	n.created = seq

	sess, ok := n.reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION")
	}

	if of != nil && sess.Client != of.Client {
		t.Fatal("the node holds no second session of the client")
	}

	if of == nil {
		n.held = append(n.held, sess.Client)
	}

	return sess
}

// A recall held on a back channel two refusals made silent is not sent on a
// back bind to it, which still binds, and is carried when the client then
// destroys the session: the sweep after the client's next session sends it
// there, on that session's first slot at sequence ID 1 (RFC 8881 sections
// 2.10.6.1 and 18.36.4).
func TestSilentChannelsHeldRecallGoesToTheNextSession(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.twoSlotSession(t, a)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	// Two recalls on the other slot, each refused at the RPC level, make the
	// channel silent with the grant's recall still on A.
	p := &peer{
		sess: sess,
		seq:  1,
		recv: n.recv,
	}

	for range 2 {
		p.mustSend(t)
		answer(t, a, unavailReply(t, readCall(t, a)))
		p.sequence(t, a)
	}

	_ = a.Close()

	unbound(t, sess)

	b := client(t, n.addr)
	if calls := bindOK(t, b, sess, bindBack); len(calls) != 0 {
		t.Fatalf("the back bind to the silent channel sent %d calls, want none", len(calls))
	}

	nothingRead(t, b)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
}

// A recall in flight on a connection the sweep unbinds from a channel two
// refusals made silent, the connection left open since the client carries
// its fore channel there, is held by the silencing and carried when the
// client destroys the session: the sweep after the client's next session
// sends it there, on that session's first slot at sequence ID 1 (RFC 8881
// sections 2.10.6.1 and 18.36.4; RFC 21 section 3.4).
func TestSilencedInFlightRecallGoesToTheNextSession(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.twoSlotSession(t, a)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, a)

	p := &peer{
		sess: sess,
		seq:  1,
		recv: n.recv,
	}

	for range 2 {
		p.mustSend(t)
		answer(t, a, unavailReply(t, readCall(t, a)))
		p.sequence(t, a)
	}

	n.tick(t, protocol.SweepPeriod)

	unbound(t, sess)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
}

// A recall the client answered NFS4ERR_DELAY, sent again by the sweep and
// then answered NFS4_OK, is not carried when its session ends: the client
// has it and owes the DELEGRETURN (RFC 8881 section 20.2.4), so its next
// session gets no second recall of the same delegation.
func TestResentDelayedRecallIsNotCarried(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	answer(t, a, recallReply(t, readCall(t, a), cbDelay))
	heldN(t, sess.Back, 1)

	n.tick(t, protocol.SweepPeriod)

	rec := readCall(t, a)
	recalled(t, rec, h)
	answer(t, a, recallReply(t, rec, 0))

	nothingRead(t, a)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, c)
}

// A recall whose CB_SEQUENCE the client answers NFS4ERR_BADSESSION is carried:
// the sweep after the client's next session sends it there once, on that
// session's first slot at sequence ID 1, and never again on either session
// (RFC 8881 sections 2.10.6.1 and 2.10.6.2). Catches the recall freed and
// lost, and the recall sent twice.
func TestRecallAnsweredBadSessionGoesToTheNewSession(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	answer(t, a, statusReply(t, readCall(t, a), wire.NFS4ErrBadSession))

	waitSilent(t, sess)

	c := client(t, n.addr)
	n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the new session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, c)
	nothingRead(t, a)
}

// A recall whose CB_SEQUENCE the client answers NFS4ERR_BADSESSION faults
// the back channel: the session's next SEQUENCE answers
// SEQ4_STATUS_BACKCHANNEL_FAULT, the sweep then marks the client down once,
// its next SEQUENCE answers SEQ4_STATUS_CB_PATH_DOWN, and an OPEN is offered
// no delegation (RFC 8881 section 18.46.3; RFC 21 section 3.4). Catches a
// channel left looking healthy after the client said it has no such session.
func TestRecallAnsweredBadSessionMarksPathDown(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	p := &peer{sess: sess, seq: 2, recv: n.recv}
	p.sequence(t, a)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	answer(t, a, statusReply(t, readCall(t, a), wire.NFS4ErrBadSession))

	waitSilent(t, sess)

	if got := p.sequence(t, a); got&backchannelFault == 0 {
		t.Errorf("SEQUENCE after the session error answered flags %#x, want %#x",
			got, backchannelFault)
	}

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 || d[0].Client != sess.Client {
		t.Fatalf("the sweep after the session error made the ChannelDowns %+v, "+
			"want one of client %v", d, sess.Client)
	}

	if got := p.sequence(t, a); got&cbPathDownClient == 0 {
		t.Errorf("SEQUENCE after the sweep answered flags %#x, want path down", got)
	}

	if typ, _, _ := n.offered(n.v4(a, p), "o"); typ != delegateNone {
		t.Errorf("an OPEN for read of the faulted client was offered type %d, "+
			"want OPEN_DELEGATE_NONE", typ)
	}
}

// waitSilent waits for the back channel of sess to go silent: the answer
// that faults it is read on the connection's own goroutine, which no hook
// reaches.
func waitSilent(t *testing.T, sess *protocol.Session) {
	t.Helper()

	ctx := within(t)
	for !sess.Back.Silent() {
		if ctx.Err() != nil {
			t.Fatal("the back channel never went silent")
		}

		runtime.Gosched()
	}
}
