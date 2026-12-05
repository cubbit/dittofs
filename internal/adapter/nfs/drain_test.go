package nfs

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	fattr4FSID        = 8     // FATTR4_FSID (RFC 7530 section 5.8.1)
	fattr4FSLocations = 24    // FATTR4_FS_LOCATIONS (RFC 7530 section 5.8.2)
	nfs4ErrOpIllegal  = 10044 // NFS4ERR_OP_ILLEGAL

	// refusedWait is how long a refused request is waited for: the drain
	// answers it nothing, and no clock the test moves governs that silence,
	// so the bounded wait is the assertion, as in
	// TestReclaimCompleteIsRefusedWhileTheServerDrains.
	refusedWait = 2 * time.Second
)

// anonStateid is the anonymous stateid, all zeros (RFC 8881 section 8.2.3).
var anonStateid = make([]byte, stateidLen)

// getattr4 is GETATTR (RFC 8881 section 18.7) of the attributes of the
// bitmap4's first word whose numbers are bits.
func getattr4(bits ...uint32) []byte {
	var w uint32
	for _, b := range bits {
		w |= 1 << b
	}

	return words(opGetattr, 1, w)
}

// callOf is cl's COMPOUND of ops as they are, no SEQUENCE added.
func callOf(cl *v4client, ops ...[]byte) nfsclient.Call {
	args := words(0, cl.minor, uint32(len(ops)))
	for _, op := range ops {
		args = append(args, op...)
	}

	return nfsclient.Call{
		Prog: progNFS,
		Vers: 4,
		Proc: procCompound,
		Cred: nfsclient.AuthSys(cl.uid, cl.uid),
		Args: args,
	}
}

// drainServed sends cl's COMPOUND of a SEQUENCE and ops and answers its
// reply, the SEQUENCE's result kept: no reply fails t naming the compound.
func drainServed(t *testing.T, cl *v4client, name string, ops ...[]byte) reply4 {
	t.Helper()

	ops = append([][]byte{sequence4(cl.sess, cl.seq)}, ops...)
	rep, err := cl.c.Do(within(t), callOf(cl, ops...))
	cl.seq++

	if err != nil {
		t.Fatalf("%s under the drain was answered nothing: %v", name, err)
	}

	if rep.Denied || rep.Stat != 0 {
		t.Fatalf("%s under the drain was answered %+v, want an accepted success", name, rep)
	}

	return parseCompound(t, rep.Body)
}

// drainRefused fails t if cl's COMPOUND of ops, as they are, is answered
// within refusedWait.
func drainRefused(t *testing.T, cl *v4client, name string, ops ...[]byte) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), refusedWait)
	defer cancel()

	if rep, err := cl.c.Do(ctx, callOf(cl, ops...)); err == nil {
		t.Errorf("%s under the drain was answered %x, want no reply", name, rep.Body)
	}
}

// heldRead starts an NFSv4.0 READ of h, under the anonymous stateid, on a
// connection of its own, and holds it in the service until the function it
// answers is called, which waits for its reply: a request that keeps the
// node draining. The read is released when the test ends at the latest, so
// a t.Fatal still lets Stop return.
func heldRead(t *testing.T, n *callbackNode, h vfs.Handle) (release func()) {
	t.Helper()

	hold := n.faults.Hold(vfs.OpRead)
	c := n.conn(plainUID, 0)
	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = c.c.Do(context.Background(), callOf(c, putFH(h), read4(anonStateid, 0, 4)))
	}()

	select {
	case <-hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the held READ never reached the service")
	}

	release = func() {
		hold.Release()
		<-done
	}

	t.Cleanup(hold.Release)

	return release
}

// drained begins n's Stop and answers once the server no longer says it
// serves, with the channel Stop's result arrives on: a Stop that ends at
// once, never draining, is then caught by the row's own replies.
func drained(t *testing.T, n *callbackNode) <-chan error {
	t.Helper()

	stopped := make(chan error, 1)

	go func() { stopped <- n.srv.Stop(context.Background()) }()

	ctx := within(t)

	for n.srv.Health().State == adapter.StateServing {
		select {
		case <-ctx.Done():
			t.Fatal("the server never began to stop")
		case <-time.After(time.Millisecond):
		}
	}

	return stopped
}

// stoppedOK fails t unless Stop returned no error once release freed the
// request that kept the node draining.
func stoppedOK(t *testing.T, release func(), stopped <-chan error) {
	t.Helper()

	release()

	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// While a stopping node drains, what the Linux client sends to give its
// state back is served whole: SEQUENCE PUTFH GETATTR CLOSE and SEQUENCE
// PUTFH GETATTR DELEGRETURN, each NFS4_OK, each reaching the service (Close,
// AckRecall), and NFSv4.0's PUTFH GETATTR(fsid, fs_locations) RENEW (RFC 21
// section 11.6). Catches a release refused while draining, which leaves the
// client's open and delegation held until the lease ends, and a compound cut
// short.
func TestDrainServesLinuxReleases(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	h := n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	r := a.do(putFH(n.mem.Store.Root), open4(0, shareAccessRead, a.id, "oa", false, "f"))
	r.want(t, "A's OPEN", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)

	typ, deleg, _ := offer(t, r.body(1))
	if typ != delegateRead {
		t.Fatalf("A's OPEN offered delegation type %d, want a read one", typ)
	}

	v40 := n.client40(plainUID, "v40", 1)

	release := heldRead(t, n, h)
	stopped := drained(t, n)

	const closing, returning = "SEQUENCE PUTFH GETATTR CLOSE", "SEQUENCE PUTFH GETATTR DELEGRETURN"

	drainServed(t, a, closing, putFH(h), getattr4(fattr4Type), close4(0, open)).
		want(t, closing, nfs4OK, nfs4OK, nfs4OK, nfs4OK)
	drainServed(t, a, returning, putFH(h), getattr4(fattr4Type), delegReturn4(deleg)).
		want(t, returning, nfs4OK, nfs4OK, nfs4OK, nfs4OK)

	ops := n.mem.Ops()
	for _, op := range []vfs.Op{vfs.OpClose, vfs.OpAckRecall} {
		if !slices.Contains(ops, op) {
			t.Errorf("the service's state-changing calls are %v, want %v among them", ops, op)
		}
	}

	v40.lone(putFH(h), getattr4(fattr4FSID, fattr4FSLocations), renew4(v40.id)).
		want(t, "NFSv4.0 PUTFH GETATTR RENEW under the drain", nfs4OK, nfs4OK, nfs4OK)

	stoppedOK(t, release, stopped)
}

// While a stopping node drains, a request that is no release is answered
// nothing: EXCHANGE_ID; SEQUENCE PUTFH WRITE, whose slot keeps its sequence
// ID so its retransmission is no reply either, never RETRY_UNCACHED_REP, and
// whose WRITE never reaches the service; and
// SEQUENCE PUTFH CLOSE PUTFH READ, whose CLOSE never reaches the service, and
// whose retransmission is no reply either. A SEQUENCE at NFSv4.0 is still
// NFS4ERR_OP_ILLEGAL (RFC 21 section 11.6, RFC 20 section 3.1). Catches a
// refusal answered NFS4_OK with its results cut, a slot advanced by a request
// that never ran, and a WRITE or a CLOSE applied whose reply the client never
// reads.
func TestDrainRefusesTheRestWithNoReply(t *testing.T) {
	n := newCallbackNode(t)
	h := n.file("f", []byte("held"))

	b := n.client41(plainUID, "b", 1, fewOps)
	r := b.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, b.id, "ob", false, "f"))
	r.want(t, "B's OPEN", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)

	sess, ok := n.reg.Get(b.sess)
	if !ok {
		t.Fatal("the node holds no session of B")
	}

	fresh, v40 := n.conn(plainUID, 1), n.conn(plainUID, 0)

	seen := len(n.mem.Ops())
	release := heldRead(t, n, h)
	stopped := drained(t, n)

	drainRefused(t, fresh, "EXCHANGE_ID", exchangeID4("fresh", 1))

	v40.lone(sequence4(b.sess, b.seq)).
		want(t, "SEQUENCE at NFSv4.0 under the drain", nfs4ErrOpIllegal)

	write := [][]byte{sequence4(b.sess, b.seq), putFH(h), write4(open, 0, []byte("lost"))}
	drainRefused(t, b, "SEQUENCE PUTFH WRITE", write...)
	drainRefused(t, b, "the retransmission of SEQUENCE PUTFH WRITE", write...)

	closing := [][]byte{
		sequence4(b.sess, b.seq), putFH(h), close4(0, open), putFH(h), read4(open, 0, 4),
	}
	drainRefused(t, b, "SEQUENCE PUTFH CLOSE PUTFH READ", closing...)
	drainRefused(t, b, "the retransmission of SEQUENCE PUTFH CLOSE PUTFH READ", closing...)

	ops := n.mem.Ops()[seen:]
	if slices.Contains(ops, vfs.OpWrite) || slices.Contains(ops, vfs.OpClose) {
		t.Errorf(
			"the service's state-changing calls under the drain are %v, want no Write and no Close",
			ops,
		)
	}

	if st := sess.Check(0, b.seq, 0, nil); st != protocol.SlotNew {
		t.Errorf("slot 0 says %d of sequence ID %d, want it still the next one", st, b.seq)
	}

	stoppedOK(t, release, stopped)
}

// A compound begun before the drain runs to its end and is answered whole:
// SEQUENCE PUTFH CLOSE PUTFH READ whose READ is held in the service after
// CLOSE ran, the node's Stop begun meanwhile, is answered NFS4_OK for each
// member once the READ is released (RFC 21 section 11.6, RFC 20 section
// 3.1). Catches the drain abandoning a request that was running at its
// start, whose CLOSE the service applied while the client reads no reply.
func TestDrainRunsACompoundBegunBeforeIt(t *testing.T) {
	n := newCallbackNode(t)
	h := n.file("f", []byte("held"))

	b := n.client41(plainUID, "b", 1, fewOps)
	r := b.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, b.id, "ob", false, "f"))
	r.want(t, "B's OPEN", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)

	hold := n.faults.Hold(vfs.OpRead)
	t.Cleanup(hold.Release)

	call := callOf(b, sequence4(b.sess, b.seq), putFH(h), close4(0, open), putFH(h),
		read4(anonStateid, 0, 4))
	b.seq++

	type answer struct {
		rep nfsclient.Reply
		err error
	}

	replied := make(chan answer, 1)

	go func() {
		rep, err := b.c.Do(context.Background(), call)
		replied <- answer{rep, err}
	}()

	select {
	case <-hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the compound's READ never reached the service")
	}

	if ops := n.mem.Ops(); !slices.Contains(ops, vfs.OpClose) {
		t.Fatalf("the service's state-changing calls are %v, want the compound's Close", ops)
	}

	stopped := drained(t, n)

	stoppedOK(t, func() {
		hold.Release()

		got := <-replied
		if got.err != nil {
			t.Fatalf("the compound begun before the drain was answered nothing: %v", got.err)
		}

		whole := parseCompound(t, got.rep.Body)
		whole.want(t, "SEQUENCE PUTFH CLOSE PUTFH READ begun before the drain",
			nfs4OK, nfs4OK, nfs4OK, nfs4OK, nfs4OK)
	}, stopped)
}
