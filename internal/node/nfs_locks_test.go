package node_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The NFSv4.1 numbers the recall and share-entry rows send beyond those the
// durability, identity and clone rows name (RFC 8881 sections 18 and 20;
// RFC 1813 section 3).
const (
	op4DelegReturn = 8
	op4Lock        = 12
	op4LockU       = 14
	op4PutRootFH   = 24

	// The one lock type these rows send: WRITE_LT, a non-blocking exclusive
	// lock (RFC 8881 section 18.10.1).
	lockWriteLT = 2

	// OPEN's share_access bits (RFC 8881 section 18.16.1).
	openShareRead = 1
	openShareBoth = 3
	openWantNone  = 0x400 // OPEN4_SHARE_ACCESS_WANT_NO_DELEG

	// The open_delegation4 types (RFC 8881 section 18.16.2).
	openDelegRead  = 1
	openDelegWrite = 2

	// RFC 8881 section 18.16.1's CLAIM_FH: an OPEN of the file the
	// current filehandle names.
	claimFH = 4

	// NFS4ERR_DENIED, the status a lock that conflicts with another
	// holder's lock answers once no recall is in flight (section 15.1).
	nfs4ErrDenied = 10010
)

// The fixed widths the OPEN and lock results are read with.
const (
	stateidW    = xdrWord + stateOtherW // a stateid4: its seqid and other
	openInfoW   = 20                    // change_info4: a bool and two hypers
	nlmRangeLen = 10                    // the byte range every lock row asks
)

// msgCall is an ONC RPC record's CALL message type (RFC 5531 section 9),
// told apart at the record's head from a reply.
const msgCall uint32 = 0

// peer is one scripted NFSv4.1 client on a connection of its own: its
// session, the client ID its opens name, and the slot's last sequence ID.
// With a back channel it answers the callbacks the node sends on the same
// connection, keeping each CB_RECALL it is sent.
type peer struct {
	c        *nfsclient.Client
	cred     nfsclient.Auth
	clientID uint64
	sid      []byte
	seq      uint32
	recalls  []cb.RecallArgs
}

// newPeer dials addr and sets up a client under owner: EXCHANGE_ID,
// CREATE_SESSION with one fore-channel slot over the session's own connection
// as its back channel when back asks, and RECLAIM_COMPLETE (RFC 8881
// section 18.51.3). The connection is closed when the test ends.
func newPeer(t *testing.T, addr netip.AddrPort, owner string, back bool) *peer {
	t.Helper()
	c, err := nfsclient.Dial(durWithin(t), addr)
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	p := &peer{c: c, cred: nfsclient.AuthSys(0, 0)}

	// EXCHANGE_ID4args: the owner's verifier and name, no flags, SP4_NONE,
	// no implementation ID.
	var w nfswire.Writer
	w.Uint32(op4ExchangeID)
	w.Fixed([]byte("t16recal"))
	w.String(fmt.Sprint(owner, "-", owners.Add(1)))
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	st, r := result4(t, p.raw(t, v4Call(minor1, p.cred, w.Bytes()), "EXCHANGE_ID"), "EXCHANGE_ID")
	if st != nfsOK {
		t.Fatalf("EXCHANGE_ID of %s: status %d, want NFS4_OK", owner, st)
	}
	p.clientID = u64(t, r, "EXCHANGE_ID's client ID")
	csSeq := u32(t, r, "EXCHANGE_ID's sequence ID")

	// CREATE_SESSION4args: client ID, sequence, CONN_BACK_CHAN where the
	// client is callable, the two channels, the callback program and one
	// AUTH_NONE parameter.
	var flags uint32
	if back {
		flags = flagBackChan
	}
	w = nfswire.Writer{}
	w.Uint32(op4CreateSess)
	w.Uint64(p.clientID)
	w.Uint32(csSeq)
	w.Uint32(flags)
	for _, ch := range [][5]uint32{
		{foreMaxMessage, foreMaxMessage, foreMaxCached, foreMaxOps, 1},
		{backMaxMessage, backMaxMessage, 0, backMaxOps, backSlots},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, x := range ch {
			w.Uint32(x)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1)
	w.Uint32(authNoneFlav)
	st, r = result4(t, p.raw(t, v4Call(minor1, p.cred, w.Bytes()), "CREATE_SESSION"), "CREATE_SESSION")
	if st != nfsOK {
		t.Fatalf("CREATE_SESSION of %s: status %d, want NFS4_OK", owner, st)
	}
	sid, err := r.Fixed(sessionIDW)
	if err != nil {
		t.Fatalf("CREATE_SESSION of %s: the session ID: %v", owner, err)
	}
	p.sid = bytes.Clone(sid)

	var rc nfswire.Writer
	rc.Uint32(op4ReclaimCmp)
	rc.Uint32(0) // rca_one_fs false
	if st, _ := p.do(t, "RECLAIM_COMPLETE of "+owner, rc.Bytes()); st != nfsOK {
		t.Fatalf("RECLAIM_COMPLETE of %s: status %d, want NFS4_OK", owner, st)
	}
	return p
}

// flagBackChan is CREATE_SESSION4_FLAG_CONN_BACK_CHAN (RFC 8881 section
// 18.36.1): the session's back channel is the connection it is created on.
const flagBackChan = 0x2

// call is a COMPOUND of ops for the session, its SEQUENCE first at the slot's
// next number.
func (p *peer) call(ops ...[]byte) nfsclient.Call {
	p.seq++
	var w nfswire.Writer
	w.Uint32(op4Sequence)
	w.Fixed(p.sid)
	w.Uint32(p.seq)
	w.Uint32(0) // slot 0
	w.Uint32(0) // no other slot in use
	w.Uint32(0) // cachethis false
	return v4Call(minor1, p.cred, append([][]byte{w.Bytes()}, ops...)...)
}

// raw sends call and reads until its reply, answering any callback that
// arrives before it, and answers the reply's body.
func (p *peer) raw(t *testing.T, call nfsclient.Call, what string) []byte {
	t.Helper()
	xid := xids.Add(1)
	if err := p.c.Send(nfsclient.Encode(xid, call)); err != nil {
		t.Fatalf("%s: send: %v", what, err)
	}
	ctx := durWithin(t)
	for {
		rec, err := p.c.Read(ctx)
		if err != nil {
			t.Fatalf("%s: read: %v", what, err)
		}
		if typ, err := messageType(rec); err == nil && typ == msgCall {
			p.answer(t, rec)
			continue
		}
		rep, err := nfsclient.Decode(rec)
		if err != nil {
			t.Fatalf("%s: decode the reply: %v", what, err)
		}
		if rep.XID != xid {
			t.Fatalf("%s: reply to call %d, want %d", what, rep.XID, xid)
		}
		if rep.Denied || rep.Stat != 0 {
			t.Fatalf("%s: reply %+v, want an accepted reply", what, rep)
		}
		return rep.Body
	}
}

// do sends ops on the session and answers the last operation's status and a
// reader at its result past that status.
func (p *peer) do(t *testing.T, what string, ops ...[]byte) (uint32, *nfswire.Reader) {
	t.Helper()
	return result4(t, p.raw(t, p.call(ops...), what), what)
}

// messageType is a record's RPC message type, the second word of its head.
func messageType(rec []byte) (uint32, error) {
	if len(rec) < 2*xdrWord {
		return 0, fmt.Errorf("a record of %d bytes", len(rec))
	}
	return binary.BigEndian.Uint32(rec[xdrWord:]), nil
}

// answer replies to the CB_COMPOUND record rec and answers the recall it
// carried, nil for a callback of another operation.
func (p *peer) answer(t *testing.T, rec []byte) *cb.RecallArgs {
	t.Helper()
	call, err := wire.ParseCall(rec)
	if err != nil {
		t.Fatalf("decode a callback's call: %v", err)
	}
	if call.Program() != cbProgram || call.Version() != cb.Vers || call.Procedure() != cb.ProcCompound {
		t.Fatalf("callback program %d version %d procedure %d, want CB_COMPOUND",
			call.Program(), call.Version(), call.Procedure())
	}
	var a cb.CompoundArgs
	if _, err := a.DecodeWire(call.Args(), cb.Vers); err != nil {
		t.Fatalf("decode CB_COMPOUND's arguments: %v", err)
	}
	seq := a.Ops[0].Sequence
	res := cb.CompoundRes{Status: 0, Tag: a.Tag, Res: []cb.Resop{{
		Op: cb.OpSequence,
		Sequence: cb.SequenceRes{Status: 0, Ok: cb.SequenceResOk{
			SessionID: seq.SessionID, SequenceID: seq.SequenceID, SlotID: seq.SlotID,
			HighestSlot: seq.HighestSlot, TargetHighest: seq.HighestSlot,
		}},
	}}}
	var recall *cb.RecallArgs
	for _, op := range a.Ops[1:] {
		if op.Op != cb.OpRecall {
			t.Fatalf("callback operation %d, want CB_RECALL", op.Op)
		}
		r := op.Recall
		recall = &r
		p.recalls = append(p.recalls, r)
		res.Res = append(res.Res, cb.Resop{Op: cb.OpRecall, Recall: cb.StatusRes{Status: 0}})
	}
	var buf resources.Buf
	if err := res.EncodeWire(cb.Vers, &buf); err != nil {
		t.Fatalf("encode CB_COMPOUND's result: %v", err)
	}
	reply := append(wire.AppendAccepted(nil, call.XID(), wire.AcceptSuccess), buf.B...)
	if err := p.c.Send(reply); err != nil {
		t.Fatalf("answer the callback: %v", err)
	}
	return recall
}

// recall reads the next record as a callback and answers it, failing unless
// it carries a CB_RECALL the client was sent.
func (p *peer) recall(t *testing.T, what string) cb.RecallArgs {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), heldBackstop)
	defer cancel()
	rec, err := p.c.Read(ctx)
	if err != nil {
		t.Fatalf("%s: no callback within %v: %v", what, heldBackstop, err)
	}
	if typ, err := messageType(rec); err != nil || typ != msgCall {
		t.Fatalf("%s: the record is message type %d (err %v), want a callback", what, typ, err)
	}
	r := p.answer(t, rec)
	if r == nil {
		t.Fatalf("%s: the callback carried no CB_RECALL", what)
	}
	return *r
}

// openFH is OPEN4args of the current filehandle, CLAIM_FH (RFC 8881 sections
// 18.16.1 and 18.16.3), at owner, asking access with the want part want and
// denying nothing.
func openFH(clientID uint64, owner string, access, want uint32) []byte {
	var w nfswire.Writer
	w.Uint32(op4Open)
	w.Uint32(0) // seqid: NFSv4.1 ignores it
	w.Uint32(access | want)
	w.Uint32(0) // share_deny: none
	w.Uint64(clientID)
	w.String(owner)
	w.Uint32(0) // OPEN4_NOCREATE
	w.Uint32(claimFH)
	return w.Bytes()
}

// openResult reads OPEN4resok's open stateid, the delegation stateid it
// offered and that delegation's type (RFC 8881 section 18.16.2).
func openResult(t *testing.T, r *nfswire.Reader, what string) (open, deleg []byte, typ uint32) {
	t.Helper()
	var err error
	if open, err = r.Fixed(stateidW); err != nil {
		t.Fatalf("%s: the open stateid: %v", what, err)
	}
	if _, err := r.Fixed(openInfoW); err != nil {
		t.Fatalf("%s: change_info4: %v", what, err)
	}
	if _, err := r.Uint32(); err != nil { // rflags
		t.Fatalf("%s: rflags: %v", what, err)
	}
	n, err := r.Uint32() // the attrset bitmap's words
	if err != nil {
		t.Fatalf("%s: the attrset: %v", what, err)
	}
	if _, err := r.Fixed(int(n) * xdrWord); err != nil {
		t.Fatalf("%s: the attrset: %v", what, err)
	}
	if typ, err = r.Uint32(); err != nil {
		t.Fatalf("%s: the delegation type: %v", what, err)
	}
	switch typ {
	case openDelegRead, openDelegWrite:
		if deleg, err = r.Fixed(stateidW); err != nil {
			t.Fatalf("%s: the delegation stateid: %v", what, err)
		}
	}
	return open, bytes.Clone(deleg), typ
}

// delegReturn is DELEGRETURN4args of the delegation stateid sid.
func delegReturn(sid []byte) []byte {
	var w nfswire.Writer
	w.Uint32(op4DelegReturn)
	w.Fixed(sid)
	return w.Bytes()
}

// lockNew is LOCK4args introducing a lock owner (RFC 8881 section 18.10.1):
// a range of typ over the open stateid open, the owner owned by client.
func lockNew(typ uint32, off, n uint64, open []byte, clientID uint64, owner string) []byte {
	var w nfswire.Writer
	w.Uint32(op4Lock)
	w.Uint32(typ)
	w.Uint32(0) // reclaim false
	w.Uint64(off)
	w.Uint64(n)
	w.Uint32(1) // new_lock_owner
	w.Uint32(0) // open seqid: NFSv4.1 ignores it
	w.Fixed(open)
	w.Uint32(0) // lock seqid: ignored
	w.Uint64(clientID)
	w.String(owner)
	return w.Bytes()
}

// lockU is LOCKU4args of typ over the lock stateid sid (section 18.12.1).
func lockU(typ uint32, sid []byte, off, n uint64) []byte {
	var w nfswire.Writer
	w.Uint32(op4LockU)
	w.Uint32(typ)
	w.Uint32(0) // seqid: ignored
	w.Fixed(sid)
	w.Uint64(off)
	w.Uint64(n)
	return w.Bytes()
}

// stateidOf is a lock result's lock stateid.
func stateidOf(t *testing.T, r *nfswire.Reader, what string) []byte {
	t.Helper()
	sid, err := r.Fixed(stateidW)
	if err != nil {
		t.Fatalf("%s: the lock stateid: %v", what, err)
	}
	return bytes.Clone(sid)
}

// recallNames reports whether r names the delegation stateid sid.
func recallNames(r cb.RecallArgs, sid []byte) bool {
	return len(sid) == stateidW && r.Stateid.Seqid == binary.BigEndian.Uint32(sid) &&
		bytes.Equal(r.Stateid.Other[:], sid[xdrWord:])
}

// nlmRange is a lock range the recall rows ask of a file handle.
func nlmRecallRange(fh []byte) nlmRange {
	return nlmRange{fh: fh, svid: 1, oh: "t165", off: 0, n: nlmRangeLen}
}

// "§5.3 lock recall", its write-delegation variant: A holds a write
// delegation and a local write lock on a range; B's non-blocking NLM lock of
// that range recalls A's delegation before B is answered NLM4_DENIED_GRACE_PERIOD,
// never NLM4_DENIED. While the recall is in flight, B's NFSv4 OPEN of the file
// is NFS4ERR_DELAY; once A returns the delegation, B's OPEN is served and B's
// NFSv4 LOCK is NFS4ERR_DENIED by A's lock, a non-blocking NLM lock
// NLM4_DENIED, and a blocking one NLM4_BLOCKED until A unlocks, then
// NLMPROC4_GRANTED. R38, R39.
func TestNFSLockRecallAWriteDelegationIsRecalledBeforeTheLockIsDecided(t *testing.T) {
	n := newNLMNode(t)
	fh := n.f
	hb := n.newHost(t, host(4), acked)
	bNLM := n.lockMgr(t, host(4), "hostB")

	a := newPeer(t, n.addr, "t165-write-A", true)
	b := newPeer(t, n.addr, "t165-write-B", false)

	// A opens for write with no B open, so it is offered the write
	// delegation; A then takes the local lock B will meet.
	st, r := a.do(t, "A's OPEN for a write delegation", putFH(fh), openFH(a.clientID, "oa", openShareBoth, 0))
	if st != nfsOK {
		t.Fatalf("A's OPEN: status %d, want NFS4_OK", st)
	}
	aOpen, aDeleg, typ := openResult(t, r, "A's OPEN")
	if typ != openDelegWrite {
		t.Fatalf("A's OPEN offered delegation type %d, want a write delegation", typ)
	}
	st, r = a.do(t, "A's LOCK", putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, aOpen, a.clientID, "la"))
	if st != nfsOK {
		t.Fatalf("A's LOCK: status %d, want NFS4_OK", st)
	}
	aLock := stateidOf(t, r, "A's LOCK")

	// B's NLM lock of A's range recalls the delegation before B is
	// answered, and is retry-later, never a conflict.
	rng := nlmRecallRange(fh)
	if got := bNLM.lock(t, rng, false, false); got != nlmStatGrace {
		t.Fatalf("B's non-blocking NLM LOCK over A's range answered %d, want NLM4_DENIED_GRACE_PERIOD while the recall runs", got)
	}
	rec := a.recall(t, "A's write delegation")
	if !recallNames(rec, aDeleg) {
		t.Fatalf("CB_RECALL names stateid %x, want A's write delegation %x", sidBytes(rec), aDeleg)
	}

	// B's NFSv4 OPEN meets the same recall: a retry, never a refusal.
	if st, _ := b.do(t, "B's OPEN during the recall", putFH(fh), openFH(b.clientID, "ob", openShareRead, openWantNone)); st != nfs4Delay {
		t.Fatalf("B's NFSv4 OPEN during the recall: status %d, want NFS4ERR_DELAY", st)
	}

	// A returns the delegation; B's OPEN is served, and its LOCK meets
	// A's local lock.
	if st, _ := a.do(t, "A's DELEGRETURN", putFH(fh), delegReturn(aDeleg)); st != nfsOK {
		t.Fatalf("A's DELEGRETURN: status %d, want NFS4_OK", st)
	}
	st, r = b.do(t, "B's OPEN after the recall", putFH(fh), openFH(b.clientID, "ob", openShareRead, openWantNone))
	if st != nfsOK {
		t.Fatalf("B's OPEN after the recall: status %d, want NFS4_OK", st)
	}
	bOpen, _, _ := openResult(t, r, "B's OPEN")
	if st, _ := b.do(t, "B's LOCK after the recall", putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, bOpen, b.clientID, "lb")); st != nfs4ErrDenied {
		t.Fatalf("B's NFSv4 LOCK over A's lock after the recall: status %d, want NFS4ERR_DENIED", st)
	}
	if got := bNLM.lock(t, rng, false, false); got != nlmStatDenied {
		t.Fatalf("B's non-blocking NLM LOCK over A's lock after the recall answered %d, want NLM4_DENIED", got)
	}
	if got := bNLM.lock(t, rng, true, false); got != nlmStatBlocked {
		t.Fatalf("B's blocking NLM LOCK over A's lock answered %d, want NLM4_BLOCKED", got)
	}

	if got := calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant); len(got) != 0 {
		t.Fatalf("GRANTED sent %d times before A unlocked, want none", len(got))
	}

	// A unlocks: the waiting host is sent NLMPROC4_GRANTED.
	if st, _ := a.do(t, "A's LOCKU", putFH(fh), lockU(lockWriteLT, aLock, 0, nlmRangeLen)); st != nfsOK {
		t.Fatalf("A's LOCKU: status %d, want NFS4_OK", st)
	}
	if err := hb.Until(gssWithin(t), func() bool {
		return len(calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant)) > 0
	}); err != nil {
		t.Fatalf("B received no NLMPROC4_GRANTED once A unlocked: %v", err)
	}
}

// sidBytes renders a recall's stateid for a failure message.
func sidBytes(r cb.RecallArgs) []byte {
	out := binary.BigEndian.AppendUint32(nil, r.Stateid.Seqid)
	return append(out, r.Stateid.Other[:]...)
}

// "§5.3 lock recall", its read-delegation variant: with A holding a read
// delegation and no local lock, B's NFSv4 LOCK of the file recalls it before
// B is answered NFS4ERR_DELAY, never NFS4ERR_DENIED; a non-blocking NLM lock
// meanwhile is NLM4_DENIED_GRACE_PERIOD, never NLM4_DENIED; once A returns the
// delegation B's LOCK is served, and its later NLM lock is NLM4_GRANTED.
// R38, R39.
func TestNFSLockRecallAReadDelegationIsRecalledBeforeALockIsGranted(t *testing.T) {
	n := newNLMNode(t)
	fh := n.f
	bNLM := n.lockMgr(t, host(4), "hostB")

	a := newPeer(t, n.addr, "t165-read-A", true)
	b := newPeer(t, n.addr, "t165-read-B", false)

	// B opens read first, which leaves A's read delegation offerable.
	st, r := b.do(t, "B's OPEN", putFH(fh), openFH(b.clientID, "ob", openShareRead, openWantNone))
	if st != nfsOK {
		t.Fatalf("B's OPEN: status %d, want NFS4_OK", st)
	}
	bOpen, _, _ := openResult(t, r, "B's OPEN")

	st, r = a.do(t, "A's OPEN for a read delegation", putFH(fh), openFH(a.clientID, "oa", openShareRead, 0))
	if st != nfsOK {
		t.Fatalf("A's OPEN: status %d, want NFS4_OK", st)
	}
	_, aDeleg, typ := openResult(t, r, "A's OPEN")
	if typ != openDelegRead {
		t.Fatalf("A's OPEN offered delegation type %d, want a read delegation", typ)
	}

	// B's LOCK recalls the read delegation and is retry-later until A
	// returns it.
	ch := sendRPC(t, b.c, b.call(putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, bOpen, b.clientID, "lb")))
	rec := a.recall(t, "A's read delegation")
	if !recallNames(rec, aDeleg) {
		t.Fatalf("CB_RECALL names stateid %x, want A's read delegation %x", sidBytes(rec), aDeleg)
	}
	if got := bNLM.lock(t, nlmRecallRange(fh), false, false); got != nlmStatGrace {
		t.Fatalf("B's non-blocking NLM LOCK during the recall answered %d, want NLM4_DENIED_GRACE_PERIOD", got)
	}
	if st, _ := result4(t, replyOf(t, ch, "B's LOCK during the recall"), "B's LOCK during the recall"); st != nfs4Delay {
		t.Fatalf("B's NFSv4 LOCK during the recall: status %d, want NFS4ERR_DELAY, never NFS4ERR_DENIED", st)
	}
	if st, _ := a.do(t, "A's DELEGRETURN", putFH(fh), delegReturn(aDeleg)); st != nfsOK {
		t.Fatalf("A's DELEGRETURN: status %d, want NFS4_OK", st)
	}
	// A's round trip read and answered every callback queued before its reply.
	if len(a.recalls) != 1 {
		t.Fatalf("A was sent %d CB_RECALL, want one", len(a.recalls))
	}
	st, r = b.do(t, "B's LOCK once the delegation is returned", putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, bOpen, b.clientID, "lb"))
	if st != nfsOK {
		t.Fatalf("B's NFSv4 LOCK once the delegation is returned: status %d, want NFS4_OK", st)
	}
	bLock := stateidOf(t, r, "B's LOCK")
	if st, _ := b.do(t, "B's LOCKU", putFH(fh), lockU(lockWriteLT, bLock, 0, nlmRangeLen)); st != nfsOK {
		t.Fatalf("B's LOCKU: status %d, want NFS4_OK", st)
	}
	if got := bNLM.lock(t, nlmRecallRange(fh), false, false); got != nlmStatGranted {
		t.Fatalf("B's NLM LOCK once the delegation is returned and B unlocked answered %d, want NLM4_GRANTED", got)
	}
}

// "§5.3 lock recall", its delaying variant: while A delays its DELEGRETURN,
// B's NFSv4 LOCK is NFS4ERR_DELAY and a non-blocking NLM lock
// NLM4_DENIED_GRACE_PERIOD, never NFS4ERR_DENIED or NLM4_DENIED, and a
// blocking NLM lock NLM4_BLOCKED; once A returns the delegation the blocking
// host is sent NLMPROC4_GRANTED. R38, R39.
func TestNFSLockRecallWaitsWhileTheHolderDelaysItsDelegReturn(t *testing.T) {
	n := newNLMNode(t)
	fh := n.f
	hb := n.newHost(t, host(4), acked)
	bNLM := n.lockMgr(t, host(4), "hostB")

	a := newPeer(t, n.addr, "t165-delay-A", true)
	b := newPeer(t, n.addr, "t165-delay-B", false)

	st, r := b.do(t, "B's OPEN", putFH(fh), openFH(b.clientID, "ob", openShareRead, openWantNone))
	if st != nfsOK {
		t.Fatalf("B's OPEN: status %d, want NFS4_OK", st)
	}
	bOpen, _, _ := openResult(t, r, "B's OPEN")
	st, r = a.do(t, "A's OPEN for a read delegation", putFH(fh), openFH(a.clientID, "oa", openShareRead, 0))
	if st != nfsOK {
		t.Fatalf("A's OPEN: status %d, want NFS4_OK", st)
	}
	_, aDeleg, typ := openResult(t, r, "A's OPEN")
	if typ != openDelegRead {
		t.Fatalf("A's OPEN offered delegation type %d, want a read delegation", typ)
	}

	// B's first LOCK starts the recall; A answers the callback but holds
	// the delegation.
	ch := sendRPC(t, b.c, b.call(putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, bOpen, b.clientID, "lb")))
	if rec := a.recall(t, "A's read delegation"); !recallNames(rec, aDeleg) {
		t.Fatalf("CB_RECALL names stateid %x, want A's read delegation %x", sidBytes(rec), aDeleg)
	}
	if st, _ := result4(t, replyOf(t, ch, "B's first LOCK"), "B's first LOCK"); st != nfs4Delay {
		t.Fatalf("B's first NFSv4 LOCK: status %d, want NFS4ERR_DELAY", st)
	}

	// While A delays, every retry is a retry or a wait, never a conflict.
	if st, _ := b.do(t, "B's LOCK while A delays", putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, bOpen, b.clientID, "lb")); st != nfs4Delay {
		t.Fatalf("B's NFSv4 LOCK while A delays its DELEGRETURN: status %d, want NFS4ERR_DELAY, never NFS4ERR_DENIED", st)
	}
	if got := bNLM.lock(t, nlmRecallRange(fh), false, false); got != nlmStatGrace {
		t.Fatalf("B's non-blocking NLM LOCK while A delays answered %d, want NLM4_DENIED_GRACE_PERIOD, never NLM4_DENIED", got)
	}
	if got := bNLM.lock(t, nlmRecallRange(fh), true, false); got != nlmStatBlocked {
		t.Fatalf("B's blocking NLM LOCK while A delays answered %d, want NLM4_BLOCKED", got)
	}
	if got := calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant); len(got) != 0 {
		t.Fatalf("GRANTED sent %d times before A returned the delegation, want none", len(got))
	}

	// A returns: the waiting host is granted.
	if st, _ := a.do(t, "A's DELEGRETURN", putFH(fh), delegReturn(aDeleg)); st != nfsOK {
		t.Fatalf("A's DELEGRETURN: status %d, want NFS4_OK", st)
	}
	// A's round trip read and answered every callback queued before its reply.
	if len(a.recalls) != 1 {
		t.Fatalf("A was sent %d CB_RECALL while it delayed, want one", len(a.recalls))
	}
	if err := hb.Until(gssWithin(t), func() bool {
		return len(calls(hb, nfsclient.ServiceNLM, wire.ProgNLM, nlmProcGrant)) > 0
	}); err != nil {
		t.Fatalf("B received no NLMPROC4_GRANTED once A returned the delegation: %v", err)
	}
}

// The MOUNT status the share-entry rows want beyond the identity rows'
// (RFC 1813 section 5), and mntWait, how long MNT waits for a quiesced share
// to serve before it answers MNT3ERR_ACCES (RFC 21 section 6.3).
const (
	mnt3OK  = 0 // MNT3_OK
	mntWait = 3 * time.Second
)

// entryNode is a node serving NFS on loopback, its API authenticated as an
// administrator, with two shares: /frozen, quiesced through the API, and
// /closed, whose client rule admits only a netgroup that excludes the client.
// Each holds a file whose handle and open stateid the test took before either
// change.
type entryNode struct {
	h           *nodetest.Harness
	frozen      entity.Share
	closed      entity.Share
	frozenFH    []byte
	closedFH    []byte
	frozenOpen  []byte
	closedOpen  []byte
	p           *peer
	v3          *nfsclient.Client
	api         string
	clientID    uint64
	quiescedKey string
	resumedKey  string
}

// entrySigningKey is the API's signing key, fixed so a write carrying an
// Idempotency-Key is served.
func entrySigningKey(context.Context) ([]byte, error) { return make([]byte, entryKeyLen), nil }

// entryKeyLen is the fixed signing key's length, the API's HS256 key length.
const entryKeyLen = 32

// newEntryNode starts the node, creates the two shares and their files, opens
// each file over NFSv4.1, then quiesces /frozen through the API and restricts
// /closed's client rule to a netgroup that excludes the client's address.
// adaptertest.CheckLeaks runs first, so its check follows the node's stop.
func newEntryNode(t *testing.T) *entryNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	h := nodetest.New(t, nodetest.InMemory(), nodetest.WithNew(node.NewSigning(admin, entrySigningKey)))
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	configure(t, h, storeA)
	shs := createShares(t, h, storeA, "frozen", "closed")
	cp := h.Store().ControlPlane()
	for _, sh := range shs {
		if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
			t.Fatalf("grant everyone %s: %v", sh.Name, err)
		}
		pol, err := cp.ExportPolicy(t.Context(), sh.ID)
		if err != nil {
			t.Fatalf("read %s's export policy: %v", sh.Name, err)
		}
		pol.Squash = entity.SquashNone
		if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
			t.Fatalf("write %s's export policy: %v", sh.Name, err)
		}
	}
	started(t, h)
	caughtUp(t, h)
	addr, _ := h.Node().Addrs()
	n := &entryNode{h: h, frozen: shs[0], closed: shs[1], api: addr, quiescedKey: "t165-quiesce", resumedKey: "t165-resume"}
	n.p = newPeer(t, nfsAt(t, h), "t165-entry", false)
	n.clientID = n.p.clientID
	n.frozenFH = n.file(t, n.frozen, "f")
	n.closedFH = n.file(t, n.closed, "f")
	n.frozenOpen = n.open(t, n.frozenFH, "of")
	n.closedOpen = n.open(t, n.closedFH, "oc")
	n.v3 = n.dialV3(t)

	// Each change through the path a connection has: the state through the
	// management API, the client rule through the store the API writes.
	n.post(t, "/api/v1/shares/"+n.frozen.ID.String()+":quiesce", n.quiescedKey)
	if _, err := cp.PutNetgroup(t.Context(), entity.Netgroup{Name: "lab", Members: []string{"10.0.0.0/8"}}, 0); err != nil {
		t.Fatalf("create the netgroup: %v", err)
	}
	pol, err := cp.ExportPolicy(t.Context(), n.closed.ID)
	if err != nil {
		t.Fatalf("read /closed's export policy: %v", err)
	}
	pol.Clients = []entity.ClientRule{{Match: entity.ClientMatch{Netgroup: "lab"}, Access: entity.AccessReadWrite}}
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("restrict /closed: %v", err)
	}
	caughtUp(t, h)
	return n
}

// file creates the regular file name in share's root as root, mode 0666, and
// answers its handle.
func (n *entryNode) file(t *testing.T, share entity.Share, name string) []byte {
	t.Helper()
	r, err := n.h.Node().Service().Create(t.Context(), rootCall(), entity.NewHandle(share.ID, share.Root), []byte(name),
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return r.Handle
}

// open opens fh over NFSv4.1 as n.p under owner and answers the open stateid.
func (n *entryNode) open(t *testing.T, fh []byte, owner string) []byte {
	t.Helper()
	st, r := n.p.do(t, "OPEN of a share's file", putFH(fh), openFH(n.clientID, owner, openShareBoth, openWantNone))
	if st != nfsOK {
		t.Fatalf("OPEN under %s: status %d, want NFS4_OK", owner, st)
	}
	open, _, _ := openResult(t, r, "OPEN under "+owner)
	return open
}

// dialV3 is an NFSv3 client from the client address, closed when the test
// ends.
func (n *entryNode) dialV3(t *testing.T) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.DialFrom(t.Context(), host(1), nfsAt(t, n.h))
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// post writes path through the API with key as its Idempotency-Key and fails
// unless it answers 200.
func (n *entryNode) post(t *testing.T, path, key string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+n.api+path, nil)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	req.Header.Set("Idempotency-Key", key)
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	hc.CloseIdleConnections()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s: answered %d, want 200", path, resp.StatusCode)
	}
}

// restore resumes /frozen through the API and admits the client's address to
// /closed's netgroup, so both shares serve again.
func (n *entryNode) restore(t *testing.T) {
	t.Helper()
	n.resume(t)
	n.admit(t)
}

// resume resumes /frozen through the API.
func (n *entryNode) resume(t *testing.T) {
	t.Helper()
	n.post(t, "/api/v1/shares/"+n.frozen.ID.String()+":resume", n.resumedKey)
}

// admit admits the client's address to /closed's netgroup, and waits for the
// node to apply every change made so far.
func (n *entryNode) admit(t *testing.T) {
	t.Helper()
	cp := n.h.Store().ControlPlane()
	g, found, err := cp.Netgroup(t.Context(), "lab")
	if err != nil || !found {
		t.Fatalf("read the netgroup: found %v, %v", found, err)
	}
	g.Members = append(g.Members, host(1).String())
	if _, err := cp.PutNetgroup(t.Context(), g, g.Version); err != nil {
		t.Fatalf("admit the client's address: %v", err)
	}
	caughtUp(t, n.h)
}

// refused reads GETATTR of held's file handle after PUTFH: the admission the
// next operation makes refuses it as the share's state says.
func refusedGetattr(t *testing.T, p *peer, fh []byte, want uint32, what string) {
	t.Helper()
	if st, _ := p.do(t, what, putFH(fh), getattr4args()); st != want {
		t.Fatalf("%s: status %d, want %d", what, st, want)
	}
}

// getattr4args is GETATTR4args of FATTR4_SIZE: a bitmap4 of one word,
// attribute 4 (RFC 8881 section 18.7.1).
// fattr4Size is FATTR4_SIZE's bit in the attribute bitmap (RFC 8881
// section 5.8.1.4).
const fattr4Size = 4

func getattr4args() []byte {
	var w nfswire.Writer
	w.Uint32(op4GetAttr)
	w.Uint32(1)
	w.Uint32(1 << fattr4Size)
	return w.Bytes()
}

// putRootFH is PUTROOTFH (RFC 8881 section 18.19).
func putRootFH() []byte {
	var w nfswire.Writer
	w.Uint32(op4PutRootFH)
	return w.Bytes()
}

// walkStatus walks from the pseudo-root to the share named name and answers
// the LOOKUP's status.
func walkStatus(t *testing.T, p *peer, name string, what string) uint32 {
	t.Helper()
	body := p.raw(t, p.call(putRootFH(), lookup4(name)), what)
	return binary.BigEndian.Uint32(body)
}

// lockOnlyAnOpen sends a LOCK through the open stateid open, naming nothing
// else, and answers its status; a success answers the lock stateid too.
func lockOnlyAnOpen(t *testing.T, p *peer, fh, open []byte, clientID uint64, what string) (uint32, []byte) {
	t.Helper()
	st, r := p.do(t, what, putFH(fh), lockNew(lockWriteLT, 0, nlmRangeLen, open, clientID, "entry-lock"))
	if st != nfsOK {
		return st, nil
	}
	return st, stateidOf(t, r, what)
}

// mountMNT sends MNT of path over the v3 client and answers its mountstat3.
func mountMNT(t *testing.T, c *nfsclient.Client, path, what string) uint32 {
	t.Helper()
	xid := xids.Add(1)
	rep, err := c.Do(gssWithin(t), nfsclient.Call{XID: &xid, Prog: progMount, Vers: 3, Proc: procMnt,
		Cred: nfsclient.AuthSys(0, 0), Args: xdrOpaque([]byte(path))})
	if err != nil || rep.XID != xid || rep.Denied || rep.Stat != 0 || len(rep.Body) < xdrWord {
		t.Fatalf("%s = %+v, %v; want an accepted reply to call %d carrying a mountstat3", what, rep, err, xid)
	}
	return binary.BigEndian.Uint32(rep.Body)
}

// mountSent sends MNT of path over the v3 client without reading its reply,
// and answers the call's XID.
func mountSent(t *testing.T, c *nfsclient.Client, path, what string) uint32 {
	t.Helper()
	xid := xids.Add(1)
	if err := c.Send(nfsclient.Encode(xid, nfsclient.Call{Prog: progMount, Vers: 3, Proc: procMnt,
		Cred: nfsclient.AuthSys(0, 0), Args: xdrOpaque([]byte(path))})); err != nil {
		t.Fatalf("%s: send: %v", what, err)
	}
	return xid
}

// mountAnswered reads the next reply on the v3 client, which must be the MNT
// xid's, and answers its mountstat3.
func mountAnswered(t *testing.T, c *nfsclient.Client, xid uint32, what string) uint32 {
	t.Helper()
	rec, err := c.Read(gssWithin(t))
	if err != nil {
		t.Fatalf("%s: no reply: %v", what, err)
	}
	rep, err := nfsclient.Decode(rec)
	if err != nil || rep.XID != xid || rep.Denied || rep.Stat != 0 || len(rep.Body) < xdrWord {
		t.Fatalf("%s = %+v, %v; want an accepted reply to call %d carrying a mountstat3", what, rep, err, xid)
	}
	return binary.BigEndian.Uint32(rep.Body)
}

// v3Getattr sends GETATTR of fh over NFSv3 and answers its nfsstat3.
func v3Getattr(t *testing.T, c *nfsclient.Client, fh []byte, what string) uint32 {
	t.Helper()
	st, _ := call(t, c, nfsclient.AuthSys(0, 0), progNFS, procGetattr, xdrOpaque(fh), what)
	return st
}

// Share-entry row, PUTFH of a held handle: a GETATTR through the handle taken
// before /frozen was quiesced and before /closed's rule excluded the client is
// NFS4ERR_DELAY and NFS4ERR_ACCESS, and is served once each change is undone.
// R40, RFC 20 §7.4.
func TestShareEntryAPutFHOfAHeldHandleIsRefused(t *testing.T) {
	n := newEntryNode(t)

	refusedGetattr(t, n.p, n.frozenFH, nfs4Delay, "GETATTR through /frozen's held handle")
	refusedGetattr(t, n.p, n.closedFH, nfs4Access, "GETATTR through /closed's held handle")

	n.restore(t)
	for _, c := range []struct {
		name string
		fh   []byte
	}{{"frozen", n.frozenFH}, {"closed", n.closedFH}} {
		if st, _ := n.p.do(t, "GETATTR through "+c.name+"'s held handle once admitted", putFH(c.fh), getattr4args()); st != nfsOK {
			t.Errorf("GETATTR through %s's held handle once admitted: status %d, want NFS4_OK", c.name, st)
		}
	}
}

// Share-entry row, a walk from PUTROOTFH: LOOKUP of each share's name from
// the pseudo-root is NFS4ERR_DELAY and NFS4ERR_ACCESS, and crosses into the
// share once each change is undone. R40, RFC 20 §7.4.
func TestShareEntryAWalkFromPutRootFHIsRefused(t *testing.T) {
	n := newEntryNode(t)

	if st := walkStatus(t, n.p, "frozen", "LOOKUP of /frozen from the pseudo-root"); st != nfs4Delay {
		t.Errorf("LOOKUP of /frozen: status %d, want NFS4ERR_DELAY", st)
	}
	if st := walkStatus(t, n.p, "closed", "LOOKUP of /closed from the pseudo-root"); st != nfs4Access {
		t.Errorf("LOOKUP of /closed: status %d, want NFS4ERR_ACCESS", st)
	}

	n.restore(t)
	for _, name := range []string{"frozen", "closed"} {
		if st := walkStatus(t, n.p, name, "LOOKUP of /"+name+" once admitted"); st != nfsOK {
			t.Errorf("LOOKUP of /%s once admitted: status %d, want NFS4_OK", name, st)
		}
	}
}

// Share-entry row, LOCK naming only an open: a LOCK through the open stateid
// taken before the changes is NFS4ERR_DELAY and NFS4ERR_ACCESS, and is granted
// once each change is undone. R40, RFC 20 §7.4, §4.10.
func TestShareEntryALockNamingOnlyAnOpenIsRefused(t *testing.T) {
	n := newEntryNode(t)

	if st, _ := lockOnlyAnOpen(t, n.p, n.frozenFH, n.frozenOpen, n.clientID, "LOCK through /frozen's open"); st != nfs4Delay {
		t.Errorf("LOCK through /frozen's open: status %d, want NFS4ERR_DELAY", st)
	}
	if st, _ := lockOnlyAnOpen(t, n.p, n.closedFH, n.closedOpen, n.clientID, "LOCK through /closed's open"); st != nfs4Access {
		t.Errorf("LOCK through /closed's open: status %d, want NFS4ERR_ACCESS", st)
	}

	n.restore(t)
	for _, c := range []struct {
		name string
		fh   []byte
		open []byte
	}{{"frozen", n.frozenFH, n.frozenOpen}, {"closed", n.closedFH, n.closedOpen}} {
		st, lock := lockOnlyAnOpen(t, n.p, c.fh, c.open, n.clientID, "LOCK through "+c.name+"'s open once admitted")
		if st != nfsOK {
			t.Errorf("LOCK through %s's open once admitted: status %d, want NFS4_OK", c.name, st)
			continue
		}
		if st, _ := n.p.do(t, "LOCKU through "+c.name+"'s lock", putFH(c.fh), lockU(lockWriteLT, lock, 0, nlmRangeLen)); st != nfsOK {
			t.Errorf("LOCKU of %s's lock: status %d, want NFS4_OK", c.name, st)
		}
	}
}

// Share-entry row, MNT: a quiesced share's MNT waits for the share, since
// MOUNT has no retry status and no reply would leave the client waiting: it
// is answered MNT3ERR_ACCES once the wait passes, and the mount when the
// share is resumed within it. A restricted share's MNT is MNT3ERR_ACCES at
// once, and is served once its change is undone. R40, RFC 20 §7.4, RFC 21
// §6.3.
func TestShareEntryMNTIsRefused(t *testing.T) {
	n := newEntryNode(t)

	start := time.Now()
	if got := mountMNT(t, n.v3, n.frozen.Path, "MNT of /frozen"); got != mnt3ErrAcces {
		t.Errorf("MNT of /frozen: status %d, want MNT3ERR_ACCES", got)
	}
	if took := time.Since(start); took < mntWait {
		t.Errorf("MNT of /frozen was answered after %v, want no sooner than its wait for the share, %v", took, mntWait)
	}
	if got := mountMNT(t, n.v3, n.closed.Path, "MNT of /closed"); got != mnt3ErrAcces {
		t.Errorf("MNT of /closed: status %d, want MNT3ERR_ACCES", got)
	}

	// The node counts the MNT in flight until it answers, so one in flight is
	// the MNT waiting for /frozen when the resume is sent. A call leaves flight
	// only after its reply is sent, so /closed's can still count here: wait for
	// none, or the one counted below could be it and the resume land before
	// /frozen waits.
	awaitInFlight(t, n.h, 0, "MNT of /closed ended")
	xid := mountSent(t, n.v3, n.frozen.Path, "MNT of /frozen, resumed while it waits")
	awaitInFlight(t, n.h, 1, "MNT of /frozen waiting for the share")
	n.resume(t)
	if got := mountAnswered(t, n.v3, xid, "MNT of /frozen, resumed while it waits"); got != mnt3OK {
		t.Errorf("MNT of /frozen, resumed while it waits: status %d, want MNT3_OK", got)
	}

	n.admit(t)
	for _, path := range []string{n.frozen.Path, n.closed.Path} {
		if got := mountMNT(t, n.v3, path, "MNT of "+path+" once admitted"); got != mnt3OK {
			t.Errorf("MNT of %s once admitted: status %d, want MNT3_OK", path, got)
		}
	}
}

// Share-entry row, an NFSv3 operation on a handle held from before the change:
// GETATTR is NFS3ERR_JUKEBOX and NFS3ERR_ACCES, and is served once each change
// is undone (RFC 20 §4.10). R40.
func TestShareEntryAnNFSv3GetattrOnAPreChangeHandleIsRefused(t *testing.T) {
	n := newEntryNode(t)

	if got := v3Getattr(t, n.v3, n.frozenFH, "NFSv3 GETATTR of /frozen's held handle"); got != nfsJukebox {
		t.Errorf("NFSv3 GETATTR of /frozen's held handle: status %d, want NFS3ERR_JUKEBOX", got)
	}
	if got := v3Getattr(t, n.v3, n.closedFH, "NFSv3 GETATTR of /closed's held handle"); got != nfs3ErrAcces {
		t.Errorf("NFSv3 GETATTR of /closed's held handle: status %d, want NFS3ERR_ACCES", got)
	}

	n.restore(t)
	for _, c := range []struct {
		name string
		fh   []byte
	}{{"frozen", n.frozenFH}, {"closed", n.closedFH}} {
		if got := v3Getattr(t, n.v3, c.fh, "NFSv3 GETATTR of "+c.name+"'s held handle once admitted"); got != nfs3OK {
			t.Errorf("NFSv3 GETATTR of %s's held handle once admitted: status %d, want NFS3_OK", c.name, got)
		}
	}
}
