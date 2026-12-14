package nfs

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The statuses a revoked stateid is answered (RFC 8881 section 15.1.5).
const (
	nfs4ErrAdminRevoked = 10047 // NFS4ERR_ADMIN_REVOKED
	nfs4ErrDelegRevoked = 10087 // NFS4ERR_DELEG_REVOKED
)

// recallDeadlineSweeps is how many sweeps a recall the client answers but
// never acts on runs before the service revokes the delegation: its deadline
// is one lease period, 90 s, past the recall (RFC 21 section 5.3), and the
// sweep that reaches it is the ninth of 10 s each.
const recallDeadlineSweeps = int(leaseFor / memory.SweepEvery)

// sweeps moves mem's clock n sweeps on, one memory.SweepEvery at a time,
// each waited for until the next is armed, and after each sends a SEQUENCE of
// every client in renew, so their leases stay renewed: a sweep is one renewal
// interval long, so each of those SEQUENCEs claims a renewal. The next sweep
// armed shows only the sweep's own pass ran: the serving it hands to a
// goroutine of its own, where a recall past its deadline is revoked, may still
// be running, so a SEQUENCE sent here can read the status from before it. A
// test that needs that serving's effect in a client's flags waits on it, as
// recallRevoked does, before the client's renewal.
func sweeps(t *testing.T, mem *memory.Service, n int, renew ...*v4client) {
	t.Helper()

	clock, bound := mem.Clock, time.Now().Add(time.Minute)
	for clock.Pending() == 0 {
		if time.Now().After(bound) {
			t.Fatal("the service armed no sweep")
		}

		runtime.Gosched()
	}

	for range n {
		swept := clock.Armed(memory.SweepEvery)
		clock.Advance(memory.SweepEvery)

		select {
		case <-swept:
		case <-time.After(time.Minute):
			t.Fatal("no sweep ran")
		}

		for _, c := range renew {
			c.do()
		}
	}
}

// recallPoll is the pause between recallRevoked's polls: each renewal is a
// call the service records, so a poll that never sees the revoke stays within
// a bounded count of them up to the backstop.
const recallPoll = time.Millisecond

// recallRevoked waits until the service reports a grant of c revoked at its
// recall deadline, polling the status a renewal of c reads: the revoke the
// deadline sweep made on its own goroutine has then landed, and c's next
// SEQUENCE that claims a renewal reports it.
func recallRevoked(t *testing.T, mem *memory.Service, c *v4client) {
	t.Helper()

	bound := time.Now().Add(time.Minute)
	for {
		st, err := mem.Renew(t.Context(), mem.Admin(), vfs.ClientID(c.id))
		if err != nil {
			t.Fatalf("the service's renewal of the client whose recall lapsed: %v", err)
		}

		if st.RecallableRevoked {
			return
		}

		if time.Now().After(bound) {
			t.Fatal("the service revoked no grant of the client whose recall lapsed")
		}

		time.Sleep(recallPoll)
	}
}

// recallUnacted gives A, the client of the node's user alice, a write
// delegation of a new file f, and has B's OPEN of f answered NFS4ERR_DELAY,
// which recalls it: A reads the CB_RECALL and answers it NFS4_OK, and never
// returns the delegation. It answers A, B, f's handle and the delegation's
// stateid.
func recallUnacted(t *testing.T, n *callbackNode) (a, b *v4client, h vfs.Handle, sid []byte) {
	t.Helper()

	n.user("alice", aliceUID)
	h = n.file("f", []byte("held"))
	a = n.delegated(t, aliceUID)

	typ, sid, _ := a.openOffered(n.mem.Store.Root, "f", "oa", shareAccessBoth)
	if typ != delegateWrite {
		t.Fatalf("A's OPEN offered delegation type %d, want a write one", typ)
	}

	b = n.client41(plainUID, "b", 1, fewOps)
	b.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, b.id, "ob", false, "f")).
		want(t, "B's OPEN of the file A holds a delegation of", nfs4OK, nfs4ErrDelay)

	rec := callOn(t, a.c, "A")
	if got := sidOf(recalled(t, rec, h)); !bytes.Equal(got, sid) {
		t.Fatalf("CB_RECALL names the stateid %x, want A's delegation %x", got, sid)
	}

	answer(t, a.c, recallReply(t, rec, nfs4OK))

	return a, b, h, sid
}

// tested fails t unless c's TEST_STATEID of sid answers want for it, and
// answers the reply, its SEQUENCE's flags read.
func tested(t *testing.T, c *v4client, name string, sid []byte, want uint32) reply4 {
	t.Helper()

	r := c.do(testStateid4(sid))
	r.want(t, name, nfs4OK)

	if got := r.body(0); !bytes.Equal(got, words(1, want)) {
		t.Errorf("%s answered %x, want %x", name, got, words(1, want))
	}

	return r
}

// A delegation whose recall A answers but never acts on, A renewing its
// lease meanwhile, is revoked by the service at the recall deadline: A's
// READ, WRITE and TEST_STATEID under it are each NFS4ERR_DELEG_REVOKED, its
// SEQUENCEs report SEQ4_STATUS_RECALLABLE_STATE_REVOKED and not an
// administrator's revoke, FREE_STATEID of it is served, and after that A's
// SEQUENCE reports nothing revoked and the stateid is NFS4ERR_BAD_STATEID
// (RFC 21 section 5.3, RFC 8881 sections 8.2.3 and 18.46.3). Catches a
// revoked delegation answered NFS4ERR_BAD_STATEID, the flag never set and the
// flag left set once the stateid is freed.
func TestLoopbackUnansweredRecallRevokesTheDelegation(t *testing.T) {
	n := newCallbackNode(t)
	a, b, h, sid := recallUnacted(t, n)

	// A renews up to the sweep before the deadline, and sends its first
	// SEQUENCE of the deadline sweep's interval only once the revoke landed.
	sweeps(t, n.mem, recallDeadlineSweeps-1, a, b)
	sweeps(t, n.mem, 1, b)
	recallRevoked(t, n.mem, a)

	// The revocation reaches the adapter on a goroutine of the service's, so
	// wait for the flag before the operations that read what it raised.
	flagged(t, a, seqRecallable, "after the delegation's revoke")

	for _, op := range []struct {
		name string
		args []byte
	}{
		{"READ", read4(sid, 0, 4)},
		{"WRITE", write4(sid, 0, []byte("lost"))},
	} {
		r := a.do(putFH(h), op.args)
		r.want(t, "A's "+op.name+" under the revoked delegation", nfs4OK, nfs4ErrDelegRevoked)

		if r.flags&seqRecallable == 0 || r.flags&seqAdminRevoked != 0 {
			t.Errorf("the SEQUENCE leading A's %s set the status flags %#x, want %#x and not %#x",
				op.name, r.flags, seqRecallable, seqAdminRevoked)
		}
	}

	tested(t, a, "TEST_STATEID of the revoked delegation", sid, nfs4ErrDelegRevoked)
	a.do(freeStateid4(sid)).want(t, "FREE_STATEID of the revoked delegation", nfs4OK)

	sweeps(t, n.mem, 1, b)

	r := tested(t, a, "TEST_STATEID of the freed delegation", sid, nfs4ErrBadStateid)
	if r.flags&seqRevoked != 0 {
		t.Errorf(
			"the SEQUENCE after FREE_STATEID set the status flags %#x, want no revoked-state flag",
			r.flags,
		)
	}
}

// The same recall one sweep short of its deadline is still in flight, the
// delegation A's: its WRITE and TEST_STATEID under it are served and its
// SEQUENCE reports nothing revoked (RFC 21 section 5.3). Catches the adapter
// or the service revoking on a deadline shorter than one lease period.
func TestLoopbackRecallShortOfItsDeadlineIsServed(t *testing.T) {
	n := newCallbackNode(t)
	a, b, h, sid := recallUnacted(t, n)

	sweeps(t, n.mem, recallDeadlineSweeps-1, a, b)

	r := a.do(putFH(h), write4(sid, 0, []byte("kept")))
	r.want(t, "A's WRITE under the delegation being recalled", nfs4OK, nfs4OK)

	if r.flags&seqRevoked != 0 {
		t.Errorf(
			"the SEQUENCE leading A's WRITE set the status flags %#x, want no revoked-state flag",
			r.flags,
		)
	}

	tested(t, a, "TEST_STATEID of the delegation being recalled", sid, nfs4OK)
}

// An administrator's revoke of an NFSv4.1 client holding an open, a lock and
// a delegation keeps its session: its next SEQUENCE is served on the same
// session and reports SEQ4_STATUS_ADMIN_STATE_REVOKED and not a missed
// recall; READ under the open, and TEST_STATEID of the lock and of the
// delegation, are each NFS4ERR_ADMIN_REVOKED; FREE_STATEID of each is
// served; then its SEQUENCE reports nothing revoked, and a new OPEN under the
// same client ID is served (RFC 21 section 5.1, RFC 8881 section 18.46.3).
// Catches the session torn down, the delegation answered
// NFS4ERR_DELEG_REVOKED and the reopen refused.
func TestLoopbackAdminRevokeKeepsTheSession(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	h := n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	r := a.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, a.id, "oa", false, "f"))
	r.want(t, "A's OPEN", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)

	typ, deleg, _ := offer(t, r.body(1))
	if typ != delegateWrite {
		t.Fatalf("A's OPEN offered delegation type %d, want a write one", typ)
	}

	r = a.do(putFH(h), lockNew4(writeLock, 0, 10, 0, open, 0, a.id, "la"))
	r.want(t, "A's LOCK", nfs4OK, nfs4OK)
	lock := r.stateid(t, 1)

	n.mem.Revoke(t, vfs.ClientID(a.id))
	flagged(t, a, seqAdminRevoked, "after the administrator's revoke")
	sweeps(t, n.mem, 1)

	r = a.do(putFH(h), read4(open, 0, 4))
	r.want(t, "A's READ under the revoked open", nfs4OK, nfs4ErrAdminRevoked)

	if r.flags&seqAdminRevoked == 0 || r.flags&seqRecallable != 0 {
		t.Errorf("the SEQUENCE after the revoke set the status flags %#x, want %#x and not %#x",
			r.flags, seqAdminRevoked, seqRecallable)
	}

	tested(t, a, "TEST_STATEID of the revoked lock", lock, nfs4ErrAdminRevoked)
	tested(t, a, "TEST_STATEID of the revoked delegation", deleg, nfs4ErrAdminRevoked)

	for _, s := range []struct {
		name string
		sid  []byte
	}{{"lock", lock}, {"delegation", deleg}, {"open", open}} {
		a.do(freeStateid4(s.sid)).want(t, "FREE_STATEID of the revoked "+s.name, nfs4OK)
	}

	sweeps(t, n.mem, 1)

	r = a.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, a.id, "ob", false, "f"))
	r.want(t, "A's OPEN after the revoke, under the same client ID", nfs4OK, nfs4OK)

	if r.flags&seqRevoked != 0 {
		t.Errorf(
			"the SEQUENCE after every FREE_STATEID set the flags %#x, want no revoked-state flag",
			r.flags,
		)
	}
}

// An administrator's revoke of an NFSv4.0 client: READ under its open is
// NFS4ERR_ADMIN_REVOKED once, the stateid then freed on its behalf, so the
// next READ is NFS4ERR_BAD_STATEID; a new open and its OPEN_CONFIRM under
// the same client ID are served (RFC 21 section 5.1). Catches the stateid
// never freed over NFSv4.0, which has no FREE_STATEID, and the reopen
// refused.
func TestLoopbackAdminRevokeV40(t *testing.T) {
	n := newStateNode(t, only4)
	n.user("alice", aliceUID)
	file := putFH(n.file("f", []byte("held")))

	c := n.client40(aliceUID, "v40", 1)
	open := c.opened("f", "o", shareAccessBoth)

	n.mem.Revoke(t, vfs.ClientID(c.id))

	c.do(file, read4(open, 0, 4)).
		want(t, "the first READ under the revoked open", nfs4OK, nfs4ErrAdminRevoked)
	c.do(file, read4(open, 0, 4)).
		want(t, "the next READ under the revoked open", nfs4OK, nfs4ErrBadStateid)

	c.opened("f", "o2", shareAccessBoth)
}

// flagged sends SEQUENCEs of c, the clock left where it is, until one answers
// flag, and fails t as name if none does within the guard: the revocation
// reaches the adapter on a goroutine of the service's, which no hook reaches,
// and a SEQUENCE before it reads the status its client kept.
func flagged(t *testing.T, c *v4client, flag uint32, name string) {
	t.Helper()

	ctx := within(t)
	for c.do().flags&flag == 0 {
		if ctx.Err() != nil {
			t.Fatalf("no SEQUENCE %s answered the flag %#x", name, flag)
		}

		runtime.Gosched()
	}
}

// A delegation revoked at its recall deadline is reported on A's SEQUENCEs
// once the revocation reaches the adapter, with no clock step after it,
// though A renewed its lease less than one renewal interval before: A renews
// at every sweep up to two before the deadline's and skips the one
// after the next, so its SEQUENCE halfway to the deadline's sweep is a real
// renewal, 15 s after its last, and keeps a status with nothing revoked; the
// sweep that revokes runs 5 s later (RFC 8881 section 10.4.5). Catches the
// flag served one renewal interval late from the status A kept.
func TestLoopbackRevokedFlagWithoutAClockStep(t *testing.T) {
	n := newCallbackNode(t)
	a, b, _, _ := recallUnacted(t, n)

	sweeps(t, n.mem, recallDeadlineSweeps-2, a, b)
	sweeps(t, n.mem, 1, b)

	n.mem.Clock.Advance(memory.SweepEvery / 2)

	if r := a.do(); r.flags&seqRevoked != 0 {
		t.Fatalf("A's SEQUENCE before the deadline set the flags %#x, want no revoked-state flag",
			r.flags)
	}

	swept := n.mem.Clock.Armed(memory.SweepEvery)
	n.mem.Clock.Advance(memory.SweepEvery / 2)

	select {
	case <-swept:
	case <-time.After(time.Minute):
		t.Fatal("no sweep ran at the recall deadline")
	}

	flagged(t, a, seqRecallable, "after the delegation's revoke")
}

// An administrator's revoke of a client is reported on its SEQUENCEs once the
// revoke reaches the adapter, with no clock step after it, though the status
// it kept is from its session's first SEQUENCE, a real renewal (RFC 21
// section 5.1). Catches the kept status dropped for a grant's revocation
// alone.
func TestLoopbackAdminRevokeFlagWithoutAClockStep(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	r := a.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, a.id, "oa", false, "f"))
	r.want(t, "A's OPEN", nfs4OK, nfs4OK)

	if r.flags&seqRevoked != 0 {
		t.Fatalf("A's SEQUENCE before the revoke set the flags %#x, want no revoked-state flag",
			r.flags)
	}

	n.mem.Revoke(t, vfs.ClientID(a.id))

	flagged(t, a, seqAdminRevoked, "after the administrator's revoke")
}

// A's SEQUENCE right after FREE_STATEID of its only revoked delegation,
// with the clock not moved since the renewal that reported it, reports
// nothing revoked (RFC 8881 section 18.46.3). Catches the flag served from
// the status A kept until the next renewal interval.
func TestLoopbackRevokedFlagClearsAfterFreeStateid(t *testing.T) {
	n := newCallbackNode(t)
	a, b, _, sid := recallUnacted(t, n)

	sweeps(t, n.mem, recallDeadlineSweeps, a, b)
	flagged(t, a, seqRecallable, "after the delegation's revoke")

	a.do(freeStateid4(sid)).want(t, "FREE_STATEID of the revoked delegation", nfs4OK)

	if r := a.do(); r.flags&seqRevoked != 0 {
		t.Errorf("A's SEQUENCE right after FREE_STATEID set the flags %#x, "+
			"want no revoked-state flag", r.flags)
	}
}

// After an administrator's revoke of A, FREE_STATEID of its revoked
// delegation leaves its revoked open, so A's next SEQUENCE still reports
// SEQ4_STATUS_ADMIN_STATE_REVOKED; FREE_STATEID of the open then leaves
// nothing revoked, and A's next SEQUENCE reports no revoked-state flag, the
// clock not moved throughout (RFC 21 section 5.1, RFC 8881 section 18.46.3).
// Catches the admin flag served from the status A kept after its last
// revoked state is freed, and a flag cleared while revoked state is left.
func TestLoopbackAdminRevokedFlagClearsAfterFreeStateid(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	r := a.do(putFH(n.mem.Store.Root), open4(0, shareAccessBoth, a.id, "oa", false, "f"))
	r.want(t, "A's OPEN", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)

	typ, deleg, _ := offer(t, r.body(1))
	if typ != delegateWrite {
		t.Fatalf("A's OPEN offered delegation type %d, want a write one", typ)
	}

	n.mem.Revoke(t, vfs.ClientID(a.id))
	flagged(t, a, seqAdminRevoked, "after the administrator's revoke")

	a.do(freeStateid4(deleg)).want(t, "FREE_STATEID of the revoked delegation", nfs4OK)

	if r := a.do(); r.flags&seqAdminRevoked == 0 {
		t.Errorf("A's SEQUENCE with its revoked open left set the flags %#x, want %#x",
			r.flags, seqAdminRevoked)
	}

	a.do(freeStateid4(open)).want(t, "FREE_STATEID of the revoked open", nfs4OK)

	if r := a.do(); r.flags&seqRevoked != 0 {
		t.Errorf("A's SEQUENCE right after FREE_STATEID of its last revoked state "+
			"set the flags %#x, want no revoked-state flag", r.flags)
	}
}
