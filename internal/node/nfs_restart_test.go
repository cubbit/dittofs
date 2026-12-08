package node_test

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 21 section 13's restart rows on the one node: a restart of the node
// under NFSv4.0 and NFSv4.1 clients and an NLM host, and what each is
// answered after it. The numbers are RFC 7530's and RFC 8881's: operation
// codes (section 16 and 18 headings), statuses (section 13), and the fields
// OPEN and LOCK carry.
const (
	minor40 = 0

	op4OpenConfirm  = 20
	op4Renew        = 30
	op4SetClientID  = 35
	op4SetClientIDC = 36

	nfs4ErrGrace         = 10013
	nfs4ErrStaleClientID = 10022
	nfs4ErrStaleStateid  = 10023
	nfs4ErrBadStateid    = 10025
	nfs4ErrNoGrace       = 10033
	nfs4ErrBadSeqid      = 10026
	nfs4ErrResource      = 10018
	nfs4ErrMoved         = 10019
	nfs4ErrNoFileHandle  = 10020
	nfs4ErrBadXDR        = 10036
	nfs4ErrBadSession    = 10052

	cbIdent      = 1    // SETCLIENTID's callback_ident
	unissuedFlip = 0x55 // the bits unissued changes in a stateid's token

	seq4StatusRestartReclaimNeeded = 0x100 // SEQ4_STATUS_RESTART_RECLAIM_NEEDED

	shareAccessBoth  = 3     // OPEN4_SHARE_ACCESS_BOTH
	shareWantNoDeleg = 0x400 // OPEN4_SHARE_ACCESS_WANT_NO_DELEG, NFSv4.1 on
	shareDenyNone    = 0
	openNoCreate     = 0   // OPEN4_NOCREATE
	claimNull        = 0   // CLAIM_NULL
	claimPrevious    = 1   // CLAIM_PREVIOUS
	delegateNone     = 0   // OPEN_DELEGATE_NONE
	openResultConf   = 0x2 // OPEN4_RESULT_CONFIRM
	writeLT          = 2   // WRITE_LT

	changeInfo = xdrWord + 2*8 // change_info4: atomic, before, after
	verifierW  = 8             // verifier4

	// graceStep is how far each probe of a grace's end advances the node's
	// clock; graceSteps of them pass any grace a lease period long.
	graceStep  = 10 * time.Second
	graceSteps = 30

	// leasePeriod is the lease the node grants, RFC 21 section 5.1's 90 s:
	// the shortest grace the NLM row's clients may be held to.
	leasePeriod = 90 * time.Second
)

// lockRange is the byte range every row's lock covers.
const lockOff, lockLen = 0, 10

// stateid4 is a stateid as the wire carries it.
type stateid4 [stateidW]byte

// v4c is one scripted NFSv4 client of the node at minor version minor, from
// the source address from: its owner, verifier and client ID, its NFSv4.0
// open-owner sequence or its NFSv4.1 session.
type v4c struct {
	n        *nlmNode
	minor    uint32
	from     netip.Addr
	owner    string
	verifier [verifierW]byte
	clientID uint64
	ownerSeq uint32 // NFSv4.0: the open owner's next seqid
	csSeq    uint32 // NFSv4.1: CREATE_SESSION's sequence ID
	sid      [sessionIDW]byte
	seq      uint32
	locks    uint32 // lock owners made, each new LOCK's owner unique
}

// reply4 is a COMPOUND's reply: its status, the code of the last operation
// answered, the first SEQUENCE's status flags, and a reader past that last
// operation's status.
type reply4 struct {
	status, last, flags uint32
	r                   *nfswire.Reader
}

// newV4c names a client; it sets nothing up on the node.
func newV4c(n *nlmNode, minor uint32, from netip.Addr, owner string) *v4c {
	c := &v4c{n: n, minor: minor, from: from, owner: owner, ownerSeq: 1}
	copy(c.verifier[:], owner)
	return c
}

// compound sends ops at the client's minor version on a connection of its
// own and reads the reply. Each operation before the last answered is
// SEQUENCE, PUTFH or one of no result past its status.
func (c *v4c) compound(t *testing.T, what string, ops ...[]byte) reply4 {
	t.Helper()
	body := replyOf(t, sendRPC(t, c.n.dialFrom(t, c.from), v4Call(c.minor, rootSys, ops...)), what)
	r := nfswire.NewReader(body)
	var out reply4
	out.status = u32(t, r, what+": the COMPOUND's status")
	if _, err := r.Opaque(); err != nil {
		t.Fatalf("%s: the COMPOUND's tag: %v", what, err)
	}
	n := u32(t, r, what+": the result count")
	for i := range n {
		code := u32(t, r, what+": an operation's code")
		st := u32(t, r, what+": an operation's status")
		out.last = code
		if code == op4Sequence && st == nfsOK {
			if _, err := r.Fixed(sessionIDW + sequenceResRest - xdrWord); err != nil {
				t.Fatalf("%s: SEQUENCE's result: %v", what, err)
			}
			out.flags = u32(t, r, what+": SEQUENCE's status flags")
		}
		if st != nfsOK || i == n-1 {
			out.r = r
			return out
		}
	}
	t.Fatalf("%s: a COMPOUND of no results", what)
	return out
}

// do sends ops, after SEQUENCE on the client's session at NFSv4.1.
func (c *v4c) do(t *testing.T, what string, ops ...[]byte) reply4 {
	t.Helper()
	if c.minor == minor40 {
		return c.compound(t, what, ops...)
	}
	c.seq++
	var w nfswire.Writer
	w.Uint32(op4Sequence)
	w.Fixed(c.sid[:])
	w.Uint32(c.seq)
	w.Uint32(0) // slot
	w.Uint32(0) // no other slot in use
	w.Uint32(0) // cachethis false
	return c.compound(t, what, append([][]byte{w.Bytes()}, ops...)...)
}

// must fails the test unless rep is NFS4_OK.
func must(t *testing.T, rep reply4, what string) *nfswire.Reader {
	t.Helper()
	if rep.status != nfsOK {
		t.Fatalf("%s: status %d at operation %d, want NFS4_OK", what, rep.status, rep.last)
	}
	return rep.r
}

// setUp makes the client known: SETCLIENTID and its confirm at NFSv4.0,
// EXCHANGE_ID and CREATE_SESSION at NFSv4.1, then RECLAIM_COMPLETE when
// complete says so.
func (c *v4c) setUp(t *testing.T, complete bool) {
	t.Helper()
	if c.minor == minor40 {
		// SETCLIENTID4args (RFC 7530 section 16.33.1): the client's
		// verifier and id, a callback no one answers, its ident.
		var w nfswire.Writer
		w.Uint32(op4SetClientID)
		w.Fixed(c.verifier[:])
		w.String(c.owner)
		w.Uint32(cbProgram)
		w.String("tcp")
		w.String("127.0.0.1.0.0")
		w.Uint32(cbIdent)
		r := must(t, c.compound(t, "SETCLIENTID", w.Bytes()), "SETCLIENTID of "+c.owner)
		c.clientID = u64(t, r, "SETCLIENTID's client ID")
		confirm, err := r.Fixed(verifierW)
		if err != nil {
			t.Fatalf("SETCLIENTID's confirm verifier: %v", err)
		}
		w = nfswire.Writer{}
		w.Uint32(op4SetClientIDC)
		w.Uint64(c.clientID)
		w.Fixed(confirm)
		must(t, c.compound(t, "SETCLIENTID_CONFIRM", w.Bytes()), "SETCLIENTID_CONFIRM of "+c.owner)
		return
	}
	var w nfswire.Writer
	w.Uint32(op4ExchangeID)
	w.Fixed(c.verifier[:])
	w.String(c.owner)
	w.Uint32(0) // flags
	w.Uint32(0) // SP4_NONE
	w.Uint32(0) // no implementation ID
	r := must(t, c.compound(t, "EXCHANGE_ID", w.Bytes()), "EXCHANGE_ID of "+c.owner)
	c.clientID = u64(t, r, "EXCHANGE_ID's client ID")
	c.csSeq = u32(t, r, "EXCHANGE_ID's sequence ID")

	w = nfswire.Writer{}
	w.Uint32(op4CreateSess)
	w.Uint64(c.clientID)
	w.Uint32(c.csSeq)
	w.Uint32(0) // no flags
	for _, ch := range [][5]uint32{
		{foreMaxMessage, foreMaxMessage, foreMaxCached, foreMaxOps, 1},
		{backMaxMessage, backMaxMessage, 0, backMaxOps, backSlots},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, v := range ch {
			w.Uint32(v)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1) // one security parameter
	w.Uint32(authSys)
	w.Uint32(0) // stamp
	w.String("")
	w.Uint32(0) // uid
	w.Uint32(0) // gid
	w.Uint32(0) // no other gids
	r = must(t, c.compound(t, "CREATE_SESSION", w.Bytes()), "CREATE_SESSION of "+c.owner)
	id, err := r.Fixed(sessionIDW)
	if err != nil {
		t.Fatalf("CREATE_SESSION's session ID: %v", err)
	}
	c.sid, c.seq = [sessionIDW]byte(id), 0
	if complete {
		c.reclaimComplete(t)
	}
}

// reclaimComplete sends RECLAIM_COMPLETE for every file system.
func (c *v4c) reclaimComplete(t *testing.T) {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4ReclaimCmp)
	w.Uint32(0) // rca_one_fs false
	must(t, c.do(t, "RECLAIM_COMPLETE", w.Bytes()), "RECLAIM_COMPLETE of "+c.owner)
}

// open4 is OPEN4args (RFC 8881 section 18.16.1) for both access and no deny,
// without creating, under claim: CLAIM_NULL of name, or CLAIM_PREVIOUS
// of the current file.
func (c *v4c) open4(claim uint32, name string) []byte {
	access := uint32(shareAccessBoth)
	if c.minor != minor40 {
		access |= shareWantNoDeleg
	}
	var w nfswire.Writer
	w.Uint32(op4Open)
	w.Uint32(c.ownerSeq)
	w.Uint32(access)
	w.Uint32(shareDenyNone)
	w.Uint64(c.clientID)
	w.String(c.owner + "/open")
	w.Uint32(openNoCreate)
	w.Uint32(claim)
	if claim == claimNull {
		w.String(name)
	} else {
		w.Uint32(delegateNone)
	}
	return w.Bytes()
}

// open opens name, the file fh, in the share's root, confirming the open at
// NFSv4.0 when asked, and answers the reply and, on NFS4_OK, the open's stateid.
func (c *v4c) open(t *testing.T, name string, fh []byte) (reply4, stateid4) {
	t.Helper()
	return c.opened(t, "OPEN of "+name, fh, putFH(c.n.root), c.open4(claimNull, name))
}

// reclaimOpen reclaims the client's open of fh, CLAIM_PREVIOUS.
func (c *v4c) reclaimOpen(t *testing.T, fh []byte) (reply4, stateid4) {
	t.Helper()
	return c.opened(t, "OPEN's reclaim", fh, putFH(fh), c.open4(claimPrevious, ""))
}

// opened sends an OPEN's ops and confirms the open of fh when the reply asks.
func (c *v4c) opened(t *testing.T, what string, fh []byte, ops ...[]byte) (reply4, stateid4) {
	t.Helper()
	rep := c.do(t, what, ops...)
	var sid stateid4
	if !seqidKept(rep.status) {
		c.ownerSeq++
	}
	if rep.status != nfsOK {
		return rep, sid
	}
	b, err := rep.r.Fixed(stateidW)
	if err != nil {
		t.Fatalf("%s: OPEN's stateid: %v", what, err)
	}
	sid = stateid4(b)
	if _, err := rep.r.Fixed(changeInfo); err != nil {
		t.Fatalf("%s: OPEN's change_info: %v", what, err)
	}
	if u32(t, rep.r, what+": OPEN's rflags")&openResultConf == 0 {
		return rep, sid
	}
	var w nfswire.Writer
	w.Uint32(op4OpenConfirm)
	w.Fixed(sid[:])
	w.Uint32(c.ownerSeq)
	r := must(t, c.do(t, what+": OPEN_CONFIRM", putFH(fh), w.Bytes()), what+": OPEN_CONFIRM")
	c.ownerSeq++
	b, err = r.Fixed(stateidW)
	if err != nil {
		t.Fatalf("%s: OPEN_CONFIRM's stateid: %v", what, err)
	}
	return rep, stateid4(b)
}

// lock sends LOCK4args (RFC 8881 section 18.10.1) of lockRange for writing
// under a new lock owner of the open open on fh, reclaiming as asked, and
// answers the status and, on NFS4_OK, the lock's stateid.
func (c *v4c) lock(t *testing.T, fh []byte, open stateid4, reclaim bool) (uint32, stateid4) {
	t.Helper()
	c.locks++
	var w nfswire.Writer
	w.Uint32(op4Lock)
	w.Uint32(writeLT)
	w.Uint32(xdrBool(reclaim))
	w.Uint64(lockOff)
	w.Uint64(lockLen)
	w.Uint32(xdrBool(true)) // new_lock_owner
	w.Uint32(c.ownerSeq)
	w.Fixed(open[:])
	w.Uint32(0) // lock_seqid
	w.Uint64(c.clientID)
	w.String(c.owner + "/lock/" + string(rune('a'+c.locks)))
	rep := c.do(t, "LOCK", putFH(fh), w.Bytes())
	var sid stateid4
	if !seqidKept(rep.status) {
		c.ownerSeq++
	}
	if rep.status != nfsOK {
		return rep.status, sid
	}
	b, err := rep.r.Fixed(stateidW)
	if err != nil {
		t.Fatalf("LOCK's stateid: %v", err)
	}
	return nfsOK, stateid4(b)
}

// seqidKept reports whether a seqid-mutating operation answered status
// leaves its owner's seqid where it was: RFC 7530 section 9.1.7 lists the
// statuses that do; every other one, NFS4ERR_GRACE among them, advances it.
func seqidKept(status uint32) bool {
	switch status {
	case nfs4ErrStaleClientID, nfs4ErrStaleStateid, nfs4ErrBadStateid, nfs4ErrBadSeqid, nfs4ErrBadXDR, nfs4ErrResource, nfs4ErrNoFileHandle, nfs4ErrMoved:
		return true
	}
	return false
}

// xdrBool is an XDR bool's word.
func xdrBool(v bool) uint32 {
	if v {
		return 1
	}
	return 0
}

// write is the status of a WRITE of one byte to fh under sid, FILE_SYNC4.
func (c *v4c) write(t *testing.T, fh []byte, sid stateid4) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4Write)
	w.Fixed(sid[:])
	w.Uint64(0)
	w.Uint32(uint32(fileSync))
	w.Opaque([]byte{1})
	return c.do(t, "WRITE", putFH(fh), w.Bytes()).status
}

// read is the status of a READ of one byte of fh under sid.
func (c *v4c) read(t *testing.T, fh []byte, sid stateid4) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4Read)
	w.Fixed(sid[:])
	w.Uint64(0)
	w.Uint32(1)
	return c.do(t, "READ", putFH(fh), w.Bytes()).status
}

// renew renews the client's lease: RENEW at NFSv4.0, a SEQUENCE alone at
// NFSv4.1. It answers the reply.
func (c *v4c) renew(t *testing.T) reply4 {
	t.Helper()
	if c.minor != minor40 {
		return c.do(t, "SEQUENCE")
	}
	var w nfswire.Writer
	w.Uint32(op4Renew)
	w.Uint64(c.clientID)
	return c.compound(t, "RENEW", w.Bytes())
}

// shard is the share's shard record: its incarnation and grace instance.
func (n *nlmNode) shard(t *testing.T) entity.Shard {
	t.Helper()
	sh, err := n.h.Store().Shard(t.Context(), n.sh.Shard)
	if err != nil {
		t.Fatalf("read the share's shard record: %v", err)
	}
	return sh
}

// restarted restarts the node and checks the shard was raised: a higher
// incarnation and a higher grace instance than before.
func (n *nlmNode) restarted(t *testing.T) {
	t.Helper()
	before := n.shard(t)
	n.restart(t)
	after := n.shard(t)
	if after.Incarnation <= before.Incarnation || after.GraceInstance <= before.GraceInstance {
		t.Fatalf("the restart left the shard at incarnation %d, grace instance %d, from %d and %d; want both raised", after.Incarnation, after.GraceInstance, before.Incarnation, before.GraceInstance)
	}
}

// warm waits out the new journal's retry-later while it makes its spare
// segments, with one write through the service, before a row writes over
// NFS.
func (n *nlmNode) warm(t *testing.T) {
	t.Helper()
	f, err := n.h.Node().Service().Create(t.Context(), rootCall(), n.root, []byte("warm-up"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create the warm-up file: %v", err)
	}
	if err := writeSpared(t, n.h, n.sh.ID, f.File.ID, 0, []byte("x")); err != nil {
		t.Fatalf("the warm-up write: %v", err)
	}
}

// graceEnds advances the node's clock by graceStep until probe stops
// answering NFS4ERR_GRACE, renewing each holder's lease before each step so
// none ends with the grace, and answers probe's first other status.
func (n *nlmNode) graceEnds(t *testing.T, probe func() uint32, holders ...*v4c) uint32 {
	t.Helper()
	for range graceSteps {
		if st := probe(); st != nfs4ErrGrace {
			return st
		}
		for _, h := range holders {
			must(t, h.renew(t), "the lease's renewal of "+h.owner)
		}
		n.h.Clock().Advance(graceStep)
	}
	t.Fatalf("still in grace %v after the restart", graceSteps*graceStep)
	return 0
}

// unissued is sid with its other field changed in its last byte: a stateid
// of the same shard and grace instance that the node never issued.
func unissued(sid stateid4) stateid4 {
	sid[stateidW-1] ^= unissuedFlip
	return sid
}

// "§5.4 single-node restart" and "§5.2, §5.4 lock across a restart" at
// NFSv4.1, RFC 20 section 7.5's reconnect and N13, on the node: client A's
// lock across two restarts. After each, A's old session is
// NFS4ERR_BADSESSION, its new session's SEQUENCE carries
// SEQ4_STATUS_RESTART_RECLAIM_NEEDED, A's reclaim of the open and the lock is
// granted, and client B's conflicting lock is refused, NFS4ERR_GRACE in
// grace and NFS4ERR_DENIED after it.
func TestRestartRowReclaimV41(t *testing.T) {
	n := newNLMNode(t)
	a := newV4c(n, minor41, host(1), "t164-a")
	b := newV4c(n, minor41, host(3), "t164-b")
	a.setUp(t, true)
	b.setUp(t, true)
	_, aOpen := a.open(t, "f", n.f)
	if st, _ := a.lock(t, n.f, aOpen, false); st != nfsOK {
		t.Fatalf("A's LOCK before the restart: status %d, want NFS4_OK", st)
	}
	_, bOpen := b.open(t, "f", n.f)

	for round := 1; round <= 2; round++ {
		n.restarted(t)
		if rep := a.do(t, "A's SEQUENCE on its old session"); rep.status != nfs4ErrBadSession {
			t.Errorf("restart %d: A's SEQUENCE on its old session: status %d, want NFS4ERR_BADSESSION", round, rep.status)
		}
		a.setUp(t, false)
		b.setUp(t, false)
		rep := a.do(t, "A's first SEQUENCE")
		if must(t, rep, "A's first SEQUENCE"); rep.flags&seq4StatusRestartReclaimNeeded == 0 {
			t.Errorf("restart %d: A's first SEQUENCE of its new session carries flags %#x, want SEQ4_STATUS_RESTART_RECLAIM_NEEDED", round, rep.flags)
		}

		var st uint32
		if _, bOpen = b.reclaimOpen(t, n.f); bOpen == (stateid4{}) {
			t.Fatalf("restart %d: B's reclaim of its open was refused", round)
		}
		if st, _ = b.lock(t, n.f, bOpen, false); st != nfs4ErrGrace {
			t.Errorf("restart %d: B's LOCK of A's range in grace: status %d, want NFS4ERR_GRACE", round, st)
		}
		if rep, aOpen = a.reclaimOpen(t, n.f); rep.status != nfsOK {
			t.Fatalf("restart %d: A's reclaim of its open: status %d, want NFS4_OK, not NFS4ERR_NO_GRACE", round, rep.status)
		}
		if st, _ = a.lock(t, n.f, aOpen, true); st != nfsOK {
			t.Fatalf("restart %d: A's reclaim of its lock: status %d, want NFS4_OK", round, st)
		}
		a.reclaimComplete(t)
		b.reclaimComplete(t)
		probe := func() uint32 { st, _ := b.lock(t, n.f, bOpen, false); return st }
		if st = n.graceEnds(t, probe, a, b); st != nfs4ErrDenied {
			t.Errorf("restart %d: B's LOCK of A's range after grace: status %d, want NFS4ERR_DENIED", round, st)
		}
	}
}

// "§5.4 NFSv4.0 signal", "§5.2, §5.4 lock across a restart" at NFSv4.0 and
// N24, on the node: client C's open and lock across a restart. After it,
// C's RENEW is NFS4ERR_STALE_CLIENTID, a WRITE under its lock and a READ under
// its open NFS4ERR_STALE_STATEID, never NFS4ERR_BAD_STATEID; a stateid of the
// new instance the node never issued is NFS4ERR_STALE_STATEID in grace and
// NFS4ERR_BAD_STATEID after; C's SETCLIENTID and its confirm give back the
// same client ID and its reclaims are granted, while client D's conflicting
// lock is refused throughout.
func TestRestartRowNFSv40Signal(t *testing.T) {
	n := newNLMNode(t)
	n.warm(t)
	c := newV4c(n, minor40, host(1), "t164-c")
	d := newV4c(n, minor40, host(3), "t164-d")
	c.setUp(t, false)
	d.setUp(t, false)
	before := c.clientID
	_, cOpen := c.open(t, "f", n.f)
	st, cLock := c.lock(t, n.f, cOpen, false)
	if st != nfsOK {
		t.Fatalf("C's LOCK before the restart: status %d, want NFS4_OK", st)
	}
	if st := c.write(t, n.f, cLock); st != nfsOK {
		t.Fatalf("C's WRITE under its lock before the restart: status %d, want NFS4_OK", st)
	}
	d.open(t, "f", n.f) // D holds an open of f across the restart, reclaimed below

	n.restarted(t)
	if rep := c.renew(t); rep.status != nfs4ErrStaleClientID {
		t.Errorf("C's RENEW after the restart: status %d, want NFS4ERR_STALE_CLIENTID", rep.status)
	}
	if st := c.write(t, n.f, cLock); st != nfs4ErrStaleStateid {
		t.Errorf("C's WRITE under its lock from before the restart: status %d, want NFS4ERR_STALE_STATEID", st)
	}
	if st := c.read(t, n.f, cOpen); st != nfs4ErrStaleStateid {
		t.Errorf("C's READ under its open from before the restart: status %d, want NFS4ERR_STALE_STATEID", st)
	}

	c.setUp(t, false)
	if c.clientID != before {
		t.Errorf("C's client ID after the restart's SETCLIENTID and confirm: %#x, want the unchanged %#x", c.clientID, before)
	}
	d.setUp(t, false)
	rep, cOpen := c.reclaimOpen(t, n.f)
	if rep.status != nfsOK {
		t.Fatalf("C's reclaim of its open: status %d, want NFS4_OK", rep.status)
	}
	if st, _ := c.lock(t, n.f, cOpen, true); st != nfsOK {
		t.Fatalf("C's reclaim of its lock: status %d, want NFS4_OK", st)
	}
	_, dOpen := d.reclaimOpen(t, n.f)
	if dOpen == (stateid4{}) {
		t.Fatal("D's reclaim of its open was refused")
	}
	never := unissued(cOpen)
	if st := c.read(t, n.f, never); st != nfs4ErrStaleStateid {
		t.Errorf("a READ under a stateid never issued, in grace: status %d, want NFS4ERR_STALE_STATEID", st)
	}
	probe := func() uint32 { st, _ := d.lock(t, n.f, dOpen, false); return st }
	if st := n.graceEnds(t, probe, c, d); st != nfs4ErrDenied {
		t.Errorf("D's LOCK of C's range after grace: status %d, want NFS4ERR_DENIED", st)
	}
	if st := c.read(t, n.f, never); st != nfs4ErrBadStateid {
		t.Errorf("a READ under a stateid never issued, after grace: status %d, want NFS4ERR_BAD_STATEID", st)
	}
}

// "§5.1 revoke across a restart"'s NFSv4 steps and N24's revoke, on the
// node: client X's open and lock revoked by the administrator and taken by
// client Y, then a restart: X's reclaims are NFS4ERR_NO_GRACE and Y's are
// granted; after grace X's new OPEN is granted and X's record lists the shard
// again.
func TestRestartRowRevokeV41(t *testing.T) {
	n := newNLMNode(t)
	ctx := t.Context()
	x := newV4c(n, minor41, host(1), "t164-x")
	y := newV4c(n, minor41, host(3), "t164-y")
	x.setUp(t, true)
	y.setUp(t, true)
	_, xOpen := x.open(t, "f", n.f)
	if st, _ := x.lock(t, n.f, xOpen, false); st != nfsOK {
		t.Fatalf("X's LOCK: status %d, want NFS4_OK", st)
	}
	record := func(what string) vfs.ClientRecord {
		t.Helper()
		rec, found, _, err := n.h.Node().Service().ClientByName(ctx, rootCall(), vfs.ProtocolNFSv4, []byte(x.owner))
		if err != nil || !found {
			t.Fatalf("X's record %s: found %v, %v", what, found, err)
		}
		return rec
	}
	if err := n.h.Node().OpenState().Clients().Revoke(ctx, record("before the revoke").ID); err != nil {
		t.Fatalf("revoke X: %v", err)
	}
	_, yOpen := y.open(t, "f", n.f)
	if st, _ := y.lock(t, n.f, yOpen, false); st != nfsOK {
		t.Fatalf("Y's LOCK of X's revoked range: status %d, want NFS4_OK", st)
	}

	n.restarted(t)
	x.setUp(t, false)
	y.setUp(t, false)
	if rep, _ := x.reclaimOpen(t, n.f); rep.status != nfs4ErrNoGrace {
		t.Errorf("X's reclaim of its revoked open: status %d, want NFS4ERR_NO_GRACE", rep.status)
	}
	rep, yOpen := y.reclaimOpen(t, n.f)
	if rep.status != nfsOK {
		t.Fatalf("Y's reclaim of its open: status %d, want NFS4_OK", rep.status)
	}
	if st, _ := y.lock(t, n.f, yOpen, true); st != nfsOK {
		t.Fatalf("Y's reclaim of the lock it took: status %d, want NFS4_OK", st)
	}
	x.reclaimComplete(t)
	y.reclaimComplete(t)
	probe := func() uint32 { rep, _ := x.open(t, "g", n.g); return rep.status }
	if st := n.graceEnds(t, probe, y); st != nfsOK {
		t.Fatalf("X's new OPEN after grace: status %d, want NFS4_OK", st)
	}
	if rec := record("after its new OPEN"); !slices.ContainsFunc(rec.Shards, func(m entity.ShardMark) bool { return m.Shard == n.sh.Shard }) {
		t.Errorf("X's record after its new OPEN lists shards %v, want the share's shard %d", rec.Shards, n.sh.Shard)
	}
}

// "§5.4 single-node restart" at NFSv4.1 for a client that held no state:
// client Z's record survives the restart, so its new session is made over the
// same client ID, and its first SEQUENCE asks no reclaim. Z, like a Linux
// client told nothing to reclaim, sends no RECLAIM_COMPLETE, which RFC 8881
// section 18.51.3 asks once per new client ID; once grace ends Z's OPEN is
// granted, never held in NFS4ERR_GRACE. Client W, new after the restart,
// probes the grace's end.
func TestRestartRowNoStateV41(t *testing.T) {
	n := newNLMNode(t)
	z := newV4c(n, minor41, host(1), "t7704-z")
	z.setUp(t, true)
	before := z.clientID

	n.restarted(t)
	if rep := z.do(t, "Z's SEQUENCE on its old session"); rep.status != nfs4ErrBadSession {
		t.Errorf("Z's SEQUENCE on its old session: status %d, want NFS4ERR_BADSESSION", rep.status)
	}
	z.setUp(t, false)
	if z.clientID != before {
		t.Fatalf("Z's client ID after the restart: %#x, want the surviving %#x", z.clientID, before)
	}
	rep := z.do(t, "Z's first SEQUENCE")
	if must(t, rep, "Z's first SEQUENCE"); rep.flags&seq4StatusRestartReclaimNeeded != 0 {
		t.Errorf("Z's first SEQUENCE carries flags %#x, want no SEQ4_STATUS_RESTART_RECLAIM_NEEDED: Z held nothing", rep.flags)
	}

	w := newV4c(n, minor41, host(3), "t7704-w")
	w.setUp(t, true)
	probe := func() uint32 { rep, _ := w.open(t, "g", n.g); return rep.status }
	if st := n.graceEnds(t, probe, z, w); st != nfsOK {
		t.Fatalf("W's OPEN after grace: status %d, want NFS4_OK", st)
	}
	if rep, _ := z.open(t, "f", n.f); rep.status != nfsOK {
		t.Errorf("Z's OPEN after grace, with nothing to reclaim: status %d, want NFS4_OK", rep.status)
	}
}

// "§6.1 NLM grace" and "§6 NLM"'s SM_NOTIFY step on a restart, on the node:
// host H holds an NLM lock and client A an NFSv4.1 lock. After the restart H
// is sent SM_NOTIFY; A's reclaims and RECLAIM_COMPLETE do not end grace
// before a lease period, with H's lock unreclaimed; H's reclaim is granted.
func TestRestartRowNLMGrace(t *testing.T) {
	n := newNLMNode(t)
	hh := n.newHost(t, host(2), nil)
	h := n.lockMgr(t, host(2), "hostH")
	hl := nlmRange{fh: n.g, svid: 1, oh: "o", off: 0, n: 10}
	if s := h.lock(t, hl, false, false); s != nlmStatGranted {
		t.Fatalf("H's LOCK answered %d, want NLM4_GRANTED", s)
	}
	a := newV4c(n, minor41, host(1), "t164-a")
	a.setUp(t, true)
	_, aOpen := a.open(t, "f", n.f)
	if st, _ := a.lock(t, n.f, aOpen, false); st != nfsOK {
		t.Fatalf("A's LOCK: status %d, want NFS4_OK", st)
	}

	n.restarted(t)
	if err := hh.Until(gssWithin(t), func() bool { return len(calls(hh, nfsclient.ServiceNSM, wire.ProgNSM, smProcNotify)) > 0 }); err != nil {
		t.Fatalf("H, which holds a lock, was sent no SM_NOTIFY after the restart: %v", err)
	}
	a.setUp(t, false)
	rep, aOpen := a.reclaimOpen(t, n.f)
	if rep.status != nfsOK {
		t.Fatalf("A's reclaim of its open: status %d, want NFS4_OK", rep.status)
	}
	if st, _ := a.lock(t, n.f, aOpen, true); st != nfsOK {
		t.Fatalf("A's reclaim of its lock: status %d, want NFS4_OK", st)
	}
	a.reclaimComplete(t)

	e := newV4c(n, minor41, host(3), "t164-e")
	e.setUp(t, true)
	for elapsed := time.Duration(0); elapsed+graceStep < leasePeriod; elapsed += graceStep {
		if rep, _ := e.open(t, "g", n.g); rep.status != nfs4ErrGrace {
			t.Fatalf("E's OPEN %v after the restart, every NFSv4 client's RECLAIM_COMPLETE in and H's lock unreclaimed: status %d, want NFS4ERR_GRACE until a lease period", elapsed, rep.status)
		}
		must(t, a.renew(t), "A's renewal")
		must(t, e.renew(t), "E's renewal")
		n.h.Clock().Advance(graceStep)
	}
	h = n.lockMgr(t, host(2), "hostH")
	if s := h.lock(t, hl, false, true); s != nlmStatGranted {
		t.Errorf("H's reclaim after its SM_NOTIFY answered %d, want NLM4_GRANTED", s)
	}
	noticesEnded(t)
}
