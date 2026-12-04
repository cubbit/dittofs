package nfs

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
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

const cbPathDownClient = 0x1 // SEQ4_STATUS_CB_PATH_DOWN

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

	n := &downNode{callbackNode: &callbackNode{}, faults: faults, rec: rec}
	made := newCallbacks(h.Sessions, h.Owners)
	h.Callbacks = func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
		v := made(cl, p, minor)

		n.mu.Lock()
		n.vals = append(n.vals, v)
		n.mu.Unlock()

		return v
	}

	srv, err := core.NewServer(d, nfsSettings(only4), core.Listener{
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

		// A short pause between polls: each SEQUENCE allocates its reply.
		select {
		case <-ctx.Done():
		case <-time.After(time.Millisecond):
		}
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

	p := &peer{sess: sess, seq: 1}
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

	p := &peer{sess: sess, seq: 1}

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

	p := &peer{sess: sess, seq: 1}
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

	p := &peer{sess: sess, seq: 1}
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

	p := &peer{sess: sess, seq: 1}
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
				p = &peer{sess: kept, seq: 1}
				p.sequence(t, b)
			}

			before := len(downs(n.rec))

			wantCompound(t, "DESTROY_SESSION", a, loneCall(opDestroySession, gone.ID[:]), 0, 1)

			if d := downs(n.rec)[before:]; len(d) != tc.downs {
				t.Errorf("DESTROY_SESSION made the ChannelDowns %+v, want %d", d, tc.downs)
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

	p := &peer{sess: sess, seq: 1}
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
	pb := &peer{sess: n.foreSession(t, b, back), seq: 1}
	pc := &peer{sess: n.foreSession(t, c, back), seq: 1}

	hold := n.faults.Hold(vfs.OpRenew)
	hold.AnswerRenew(vfs.ClientStatus{})
	t.Cleanup(hold.Release)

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

	pa := &peer{sess: first, seq: 1}
	pb := &peer{sess: second, seq: 1}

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

	p := &peer{sess: sess, seq: 1}
	if got := p.sequence(t, f); got&cbPathDownClient == 0 {
		t.Fatalf("SEQUENCE over a kept path down answered flags %#x, want path down", got)
	}

	bindOK(t, client(t, n.addr), sess, bindBack)

	if got := p.sequence(t, f); got&cbPathDownClient != 0 {
		t.Errorf("SEQUENCE after the re-bind answered flags %#x, want no path down", got)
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

	rep, err := a.Do(within(t), sessionCall(sess, 1, 0, false))
	if err != nil {
		t.Fatalf("SEQUENCE: %v", err)
	}

	if st := sequenceStatus(t, rep); st != statusBadSession {
		t.Fatalf("SEQUENCE over a stale client answered %d, want %d", st, statusBadSession)
	}

	if d := downs(n.rec); len(d) != 0 {
		t.Errorf("the stale client's end made the ChannelDowns %+v, want none", d)
	}
}
