package nfs

import (
	"bytes"
	"testing"
)

// readwLock is READW_LT, a read lock its client is willing to wait for (RFC
// 8881 section 18.10.1).
const readwLock = 3

// B's LOCKT of a file whose write delegation A holds, while the recall B's
// OPEN started runs, is NFS4ERR_DELAY and never NFS4ERR_DENIED, and sends A no
// second CB_RECALL; once A returns the delegation, the same LOCKT answers
// from the lock table, NFS4_OK (RFC 21 section 5.3). Catches a test answered
// from the table while the holder may still hand back locks it took, and a
// recall sent again for each request that meets it.
func TestLoopbackLockTestDuringARecallIsDelay(t *testing.T) {
	n := newCallbackNode(t)
	a, b, h, sid := recallUnacted(t, n)

	r := b.do(putFH(h), lockt4(writeLock, 0, 10, b.id, "lb"))
	r.want(t, "B's LOCKT during the recall", nfs4OK, nfs4ErrDelay)
	nothingRead(t, a.c)

	a.do(putFH(h), delegReturn4(sid)).want(t, "A's DELEGRETURN", nfs4OK, nfs4OK)

	b.do(putFH(h), lockt4(writeLock, 0, 10, b.id, "lb")).
		want(t, "B's LOCKT once the delegation is returned", nfs4OK, nfs4OK)
}

// B's READW_LT LOCK of a file whose read delegation A holds, B holding a read
// open of it, recalls the delegation to none: it is NFS4ERR_DELAY and never
// NFS4ERR_DENIED, A reads one CB_RECALL and no other, and once A returns the
// delegation the same LOCK is granted at once (RFC 21 section 5.3). Catches
// a waiting lock refused, or queued as a waiter, while the recall runs, and
// a recall sent again for the retry.
func TestLoopbackLockDuringARecallIsDelay(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	h := n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	typ, sid, _ := a.openOffered(n.mem.Store.Root, "f", "oa", shareAccessRead)
	if typ != delegateRead {
		t.Fatalf("A's OPEN offered delegation type %d, want a read one", typ)
	}

	b := n.client41(plainUID, "b", 1, fewOps)
	r := b.do(putFH(n.mem.Store.Root), open4(0, shareAccessRead, b.id, "ob", false, "f"))
	r.want(t, "B's read OPEN beside A's read delegation", nfs4OK, nfs4OK)
	open := r.stateid(t, 1)
	nothingRead(t, a.c)

	lock := lockNew4(readwLock, 0, 10, 0, open, 0, b.id, "lb")
	b.do(putFH(h), lock).want(t, "B's READW_LT LOCK during the recall", nfs4OK, nfs4ErrDelay)

	rec := callOn(t, a.c, "A")
	if got := sidOf(recalled(t, rec, h)); !bytes.Equal(got, sid) {
		t.Fatalf("CB_RECALL names the stateid %x, want A's delegation %x", got, sid)
	}

	answer(t, a.c, recallReply(t, rec, nfs4OK))

	b.do(putFH(h), lock).want(t, "B's READW_LT LOCK again during the recall", nfs4OK, nfs4ErrDelay)
	nothingRead(t, a.c)

	a.do(putFH(h), delegReturn4(sid)).want(t, "A's DELEGRETURN", nfs4OK, nfs4OK)
	b.do(putFH(h), lock).
		want(t, "B's READW_LT LOCK once the delegation is returned", nfs4OK, nfs4OK)
}
