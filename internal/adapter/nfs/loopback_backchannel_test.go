package nfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

const (
	flagConnBackChan = 0x2 // CREATE_SESSION4_FLAG_CONN_BACK_CHAN
	flavourNone      = 0   // AUTH_NONE
	flavourSys       = 1   // AUTH_SYS
)

// backNode serves the node's own tables over a memory service wrapped in
// faults, as endingNode does, on the clock clk where it is set and with the
// idle timeout idle where it is set, and answers the faults, the node's
// sessions and the address to dial.
func backNode(
	t *testing.T, clk protocol.Clock, idle time.Duration,
) (*vfstest.FaultService, *protocol.Sessions, netip.AddrPort, *resources.WaitBudget) {
	t.Helper()

	d := leakChecked(t)
	faults := vfstest.Faults(d.VFS)
	d.VFS = faults

	h := handlers(d)

	if clk == nil {
		clk = hostClock{}
	} else {
		h.Sessions = protocol.NewSessions(d.Budgets, clk, rand.Reader)
		h.Callbacks = newCallbacks(h.Sessions, h.Owners)
	}

	s := nfsSettings(only4)
	if idle > 0 {
		s.IdleTimeout = idle
	}

	srv, err := core.NewServer(d, s, core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, clk),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	return faults, h.Sessions, serving(t, srv), d.Budgets.Receive
}

// backSessionCall is createSessionCall asking the connection it comes on to
// be bound to the back channel too, with slots back slots and one callback
// under flavour, whose body is cred.
func backSessionCall(
	uid uint32, cl uint64, seq, slots, flavour uint32, cred []byte,
) nfsclient.Call {
	args := binary.BigEndian.AppendUint64(nil, cl)
	args = append(args, words(seq, flagConnBackChan)...)
	args = append(args, words(0, 1<<20, 1<<20, 4096, 8, 1, 0)...) // the fore channel
	args = append(args, words(0, 4096, 4096, 0, 2, slots, 0)...)  // the back channel
	args = append(args, words(cbProgram, 1, flavour)...)          // one callback
	args = append(args, cred...)

	return nfsclient.Call{
		Prog: progNFS,
		Vers: 4,
		Proc: 1,
		Cred: nfsclient.AuthSys(uid, uid),
		Args: append(words(0, 1, 1, opCreateSession), args...),
	}
}

// atMinor is the COMPOUND call c, whose tag is empty, sent at minor version
// minor instead.
func atMinor(c nfsclient.Call, minor uint32) nfsclient.Call {
	c.Args = bytes.Clone(c.Args)
	binary.BigEndian.PutUint32(c.Args[wire.XDRUnit:], minor)

	return c
}

// backSession is backSessionAt minor version 1.
func backSession(
	t *testing.T, c *nfsclient.Client, reg *protocol.Sessions,
	uid, slots, flavour uint32, cred []byte,
) *protocol.Session {
	t.Helper()

	return backSessionAt(t, c, reg, 1, uid, slots, flavour, cred)
}

// backSessionAt makes the client of uid and its session over c in COMPOUNDs
// of minor version minor, the session's back channel bound to c with slots
// slots and one callback under flavour and cred, and answers the session as
// the node holds it, ended with the test.
func backSessionAt(
	t *testing.T, c *nfsclient.Client, reg *protocol.Sessions,
	minor, uid, slots, flavour uint32, cred []byte,
) *protocol.Session {
	t.Helper()

	rep, err := c.Do(within(t), atMinor(exchangeIDCall(t, uid), minor))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	rep, err = c.Do(within(t), atMinor(backSessionCall(uid, cl, seq, slots, flavour, cred), minor))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x, want %d bytes", rep.Body, createReplyLen)
	}

	sess, ok := reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION answered")
	}

	t.Cleanup(func() {
		reg.EndClient(sess.Client)
	})

	reclaimComplete(t, c, sess, uid, minor)

	return sess
}

// reclaimComplete4 is a global RECLAIM_COMPLETE, rca_one_fs false, which
// completes every file system's reclamation (RFC 8881 sections 18.51.1 and
// 18.51.3).
var reclaimComplete4 = words(opReclaimComplete, 0)

// reclaimComplete sends sess's global RECLAIM_COMPLETE over c at the session's
// first sequence ID, in a COMPOUND of minor version minor, as a real client
// does once its session exists: until it is sent, every non-reclaim OPEN and
// LOCK is NFS4ERR_GRACE (RFC 8881 section 18.51.3). The session's next
// SEQUENCE is 2 afterwards.
func reclaimComplete(t *testing.T, c *nfsclient.Client, sess *protocol.Session, uid, minor uint32) {
	t.Helper()

	args := append(sequence4(sess.ID, 1), reclaimComplete4...)
	rep, err := c.Do(within(t), nfsclient.Call{
		Prog: progNFS, Vers: 4, Proc: procCompound, Cred: nfsclient.AuthSys(uid, uid),
		Args: append(words(0, minor, 2), args...),
	})
	if err != nil {
		t.Fatalf("RECLAIM_COMPLETE: %v", err)
	}

	if status, results := compoundStatus(t, rep); (status != nfs4OK && status != wire.NFS4ErrCompleteAlready) || results != 2 {
		t.Fatalf("RECLAIM_COMPLETE answered %d with %d results, want NFS4_OK with 2", status, results)
	}
}

// A session's end releases the hold its back channel kept on its connection,
// so the connection closes at its idle deadline as any other: ended by
// DESTROY_SESSION, and by the end of the client's lease. core's clock is set
// only from core's own tests, so the idle deadline passes in real time: the
// connection's close is the event the test waits on, its read's deadline the
// bound (RFC 20 section 4.7).
func TestASessionsEndReleasesItsBackChannelsConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, c *nfsclient.Client, reg *protocol.Sessions, sess *protocol.Session)
	}{
		{
			"DESTROY_SESSION",
			func(t *testing.T, c *nfsclient.Client, _ *protocol.Sessions, sess *protocol.Session) {
				wantCompound(t, "DESTROY_SESSION", c, loneCall(opDestroySession, sess.ID[:]), 0, 1)
			},
		},
		{
			"lease end",
			func(
				t *testing.T, _ *nfsclient.Client, reg *protocol.Sessions, sess *protocol.Session,
			) {
				reg.EndClient(sess.Client)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reg, addr, _ := backNode(t, nil, time.Second)
			a := client(t, addr)
			sess := backSession(t, a, reg, plainUID, 1, flavourNone, nil)

			tc.end(t, a, reg, sess)

			if _, err := a.Read(within(t)); !errors.Is(err, io.EOF) {
				t.Errorf("after the session's end the read answered %v, want the close", err)
			}
		})
	}
}

// The goldens of a CB_COMPOUND of CB_SEQUENCE and CB_RECALL and its answer,
// captured from knfsd, and the offsets read off them (RFC 5531 section 9,
// RFC 8881 sections 19.2, 20.2 and 20.9).
const (
	cbCallGolden  = "knfsd-nfs4-nfs41-cb-cbsequence-cbrecall-call"
	cbReplyGolden = "knfsd-nfs4-nfs41-cb-cbsequence-cbrecall-reply"

	cbcCredLen   = 28  // the call's credential body length word
	cbcCredBody  = 32  // the credential body
	cbcSysUID    = 52  // the AUTH_SYS body's uid
	cbcSysGID    = 56  // the AUTH_SYS body's gid
	cbcVerf      = 64  // the verifier, past the golden's 32-byte credential body
	cbcMinor     = 76  // CB_COMPOUND's minor version
	cbcSession   = 92  // CB_SEQUENCE's session ID
	cbcHighest   = 116 // CB_SEQUENCE's highest slot ID
	cbcStateid   = 136 // CB_RECALL's stateid other
	cbcTruncate  = 148 // CB_RECALL's truncate
	cbcFH        = 156 // CB_RECALL's file handle
	cbcSeqOfCred = 44  // CB_SEQUENCE's sequence ID past the credential body's end

	cbrAccept  = 20 // the reply's accept status
	cbrStatus  = 24 // the CB_COMPOUND's status
	cbrSession = 44 // CB_SEQUENCE's session ID in an NFS4_OK result
	cbrSeq     = 60 // its sequence ID
	cbrSlot    = 64 // its slot ID
	cbrHighest = 68 // its highest slot ID
	cbrTarget  = 72 // its target highest slot ID

	seqFlags = 52 // SEQUENCE's sr_status_flags in a COMPOUND reply's body
	msgReply = 1  // an RPC message's REPLY type

	opBackchannelCtl = 40    // OP_BACKCHANNEL_CTL
	bindFore         = 1     // CDFC4_FORE
	bindBack         = 2     // CDFC4_BACK
	cbPathDown       = 0x200 // SEQ4_STATUS_CB_PATH_DOWN_SESSION
	cbDelay          = 10008 // NFS4ERR_DELAY
	cbSeqMisordered  = 10063 // NFS4ERR_SEQ_MISORDERED
	cbRetryUncached  = 10068 // NFS4ERR_RETRY_UNCACHED_REP
	callDeadline     = 35 * time.Second
)

// recall is the CB_RECALL of the call golden: its stateid and file handle.
func recall(t *testing.T) []cb.Argop {
	t.Helper()

	g := golden(t, cbCallGolden)

	a := cb.Argop{Op: cb.OpRecall}
	a.Recall.Stateid.Seqid = binary.BigEndian.Uint32(g[cbcStateid-wire.XDRUnit:])
	copy(a.Recall.Stateid.Other[:], g[cbcStateid:cbcTruncate])
	a.Recall.FH = g[cbcFH:]

	return []cb.Argop{a}
}

// peer is a session the test holds, with the next sequence ID of its one
// fore slot and the receive budget of the node that serves it. A peer with no
// budget does not wait in applied: a test leaves it unset while it holds a
// request.
type peer struct {
	sess *protocol.Session
	seq  uint32
	recv *resources.WaitBudget
}

// sequence sends a SEQUENCE alone on c and answers its sr_status_flags,
// failing t unless it is NFS4_OK. On its return every record c sent before
// it was applied: see applied.
func (p *peer) sequence(t *testing.T, c *nfsclient.Client) uint32 {
	t.Helper()

	rep, err := c.Do(within(t), sessionCall(p.sess, p.seq, 0, false))
	if err != nil {
		t.Fatalf("SEQUENCE: %v", err)
	}

	p.seq++

	if st := sequenceStatus(t, rep); st != 0 || len(rep.Body) < seqFlags+wire.XDRUnit {
		t.Fatalf("SEQUENCE answered %d in %d bytes, want NFS4_OK", st, len(rep.Body))
	}

	p.applied(t)

	return binary.BigEndian.Uint32(rep.Body[seqFlags:])
}

// applied waits for the node to hold no record it read. Core runs each
// record on a goroutine of its own, so the answer to a call does not say a
// record read before it, a callback's answer among them, has run yet: core
// releases a record's receive charge only once it has, so with an answer
// read after them, an empty receive budget is the sign that every one was
// applied. A request the node holds keeps its charge, so a test that holds
// one leaves the peer's budget unset until it is released.
func (p *peer) applied(t *testing.T) {
	t.Helper()

	if p.recv == nil {
		return
	}

	ctx := within(t)
	for p.recv.Reserved() != 0 {
		if ctx.Err() != nil {
			t.Fatalf("the node still holds %d bytes of records read", p.recv.Reserved())
		}

		// A pause between polls, so a wait does not hold a CPU the node's
		// goroutines need on a loaded box.
		time.Sleep(time.Millisecond)
	}
}

// sendCall sends the golden's CB_RECALL on p's back channel within d.
func (p *peer) sendCall(t *testing.T, d time.Duration) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()

	return p.sess.Back.Send(ctx, recall(t))
}

// mustSend sends the golden's CB_RECALL on p's back channel, failing t on an
// error.
func (p *peer) mustSend(t *testing.T) {
	t.Helper()

	if err := p.sess.Back.Send(within(t), recall(t)); err != nil {
		t.Fatalf("Send answered %v, want nil", err)
	}
}

// readCall reads the next record on c, a callback.
func readCall(t *testing.T, c *nfsclient.Client) []byte {
	t.Helper()

	rec, err := c.Read(within(t))
	if err != nil {
		t.Fatalf("reading the callback: %v", err)
	}

	if len(rec) < cbcCredBody {
		t.Fatalf("the callback holds %d bytes, too few for a call", len(rec))
	}

	return rec
}

// nothingRead fails t unless no record comes on c for 50 ms.
func nothingRead(t *testing.T, c *nfsclient.Client) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if rec, err := c.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the client read %x (%v), want nothing", rec, err)
	}
}

// seqAt is the offset of a callback's CB_SEQUENCE sequence ID: past its
// credential body, whatever the flavour.
func seqAt(rec []byte) int {
	return cbcCredBody + int(binary.BigEndian.Uint32(rec[cbcCredLen:])) + cbcSeqOfCred
}

// slotSeq is the slot ID and sequence ID a callback's CB_SEQUENCE names.
func slotSeq(rec []byte) (slot, seq uint32) {
	at := seqAt(rec)

	return binary.BigEndian.Uint32(rec[at+wire.XDRUnit:]), binary.BigEndian.Uint32(rec[at:])
}

// wantSlotSeq fails t unless the callback rec names slot and seq.
func wantSlotSeq(t *testing.T, name string, rec []byte, slot, seq uint32) {
	t.Helper()

	if gotSlot, gotSeq := slotSeq(rec); gotSlot != slot || gotSeq != seq {
		t.Errorf("%s went on slot %d seq %d, want slot %d seq %d", name, gotSlot, gotSeq, slot, seq)
	}
}

// okReply is the golden answer to the callback rec, NFS4_OK, naming rec's
// session, slot, sequence ID and highest slot and the target highest slot
// target.
func okReply(t *testing.T, rec []byte, target uint32) []byte {
	t.Helper()

	r := golden(t, cbReplyGolden)
	at := seqAt(rec)

	copy(r, rec[:wire.XIDLen])
	copy(r[cbrSession:], rec[at-sessionIDLen:at])
	copy(r[cbrSeq:], rec[at:at+wire.XDRUnit])
	copy(r[cbrSlot:], rec[at+wire.XDRUnit:at+2*wire.XDRUnit])
	copy(r[cbrHighest:], rec[at+2*wire.XDRUnit:at+3*wire.XDRUnit])
	binary.BigEndian.PutUint32(r[cbrTarget:], target)

	return r
}

// statusReply is the answer to the callback rec whose CB_SEQUENCE failed
// with status: no result past it.
func statusReply(t *testing.T, rec []byte, status uint32) []byte {
	t.Helper()

	r := golden(t, cbReplyGolden)[:cbrStatus]
	copy(r, rec[:wire.XIDLen])

	return append(r, words(status, 0, 1, cb.OpSequence, status)...)
}

// unavailReply is the answer to the callback rec that refuses its program.
func unavailReply(t *testing.T, rec []byte) []byte {
	t.Helper()

	r := golden(t, cbReplyGolden)[:cbrAccept]
	copy(r, rec[:wire.XIDLen])

	return append(r, words(progUnavail)...)
}

// answer writes the reply r on c.
func answer(t *testing.T, c *nfsclient.Client, r []byte) {
	t.Helper()

	if err := c.Send(r); err != nil {
		t.Fatalf("writing the answer: %v", err)
	}
}

// bind sends BIND_CONN_TO_SESSION alone for sess in direction dir on c and
// answers the callbacks read before its reply, those the bind sent again,
// and the COMPOUND's status.
func bind(
	t *testing.T,
	c *nfsclient.Client,
	sess *protocol.Session,
	dir uint32,
) ([][]byte, uint32) {
	t.Helper()

	const xid = 0x7f000000

	args := append(append([]byte(nil), sess.ID[:]...), words(dir, 0)...)
	if err := c.Send(nfsclient.Encode(xid, loneCall(opBindConn, args))); err != nil {
		t.Fatal(err)
	}

	var calls [][]byte

	for {
		rec, err := c.Read(within(t))
		if err != nil {
			t.Fatalf("BIND_CONN_TO_SESSION: %v", err)
		}

		if binary.BigEndian.Uint32(rec[wire.XIDLen:]) != msgReply {
			calls = append(calls, rec)

			continue
		}

		rep, err := nfsclient.Decode(rec)
		if err != nil {
			t.Fatal(err)
		}

		st, _ := compoundStatus(t, rep)

		return calls, st
	}
}

// bindOK is bind, failing t unless the bind is answered NFS4_OK.
func bindOK(t *testing.T, c *nfsclient.Client, sess *protocol.Session, dir uint32) [][]byte {
	t.Helper()

	calls, st := bind(t, c, sess, dir)
	if st != 0 {
		t.Fatalf("BIND_CONN_TO_SESSION in direction %d answered %d, want NFS4_OK", dir, st)
	}

	return calls
}

// pathDownWait waits for sess's back channel to hold a call with no
// connection bound: the close's cleanup has run.
func pathDownWait(t *testing.T, sess *protocol.Session) {
	t.Helper()

	ctx := within(t)
	for !sess.Back.PathDown() {
		if ctx.Err() != nil {
			t.Fatal("the closed connection's cleanup never held its call")
		}

		runtime.Gosched()
	}
}

// sendWaits waits for a Send to wait for a slot: its goroutine is parked in
// a select under Send, whose only select that parks is the wait on the free
// slots. A hook set from protocol's export_test.go is not compiled into this
// package's tests, so the goroutines' stacks are read, the condition itself.
// Send's frame name comes from the method itself, so a rename of Send fails
// the build here rather than the wait.
func sendWaits(t *testing.T) {
	t.Helper()

	ctx := within(t)
	buf := make([]byte, 1<<20)
	frame := runtime.FuncForPC(reflect.ValueOf((*protocol.BackChannel).Send).Pointer()).Name()

	for {
		n := runtime.Stack(buf, true)
		for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "[select") && strings.Contains(g, frame+"(") {
				return
			}
		}

		if ctx.Err() != nil {
			t.Fatalf("no goroutine parked in a select under %s", frame)
		}

		runtime.Gosched()
	}
}

// node is a back-channel test's node, a client on it and a session of slots
// back slots under AUTH_NONE bound to that client's connection.
func node(
	t *testing.T,
	slots uint32,
) (*protocol.Sessions, netip.AddrPort, *nfsclient.Client, *peer) {
	t.Helper()

	_, reg, addr, recv := backNode(t, nil, 0)
	c := client(t, addr)

	return reg, addr, c, &peer{
		sess: backSession(t, c, reg, plainUID, slots, flavourNone, nil),
		seq:  2,
		recv: recv,
	}
}

// sysCred is the golden's AUTH_SYS body with uid and gid.
func sysCred(t *testing.T, uid, gid uint32) []byte {
	t.Helper()

	cred := bytes.Clone(golden(t, cbCallGolden)[cbcCredBody:cbcVerf])
	binary.BigEndian.PutUint32(cred[cbcSysUID-cbcCredBody:], uid)
	binary.BigEndian.PutUint32(cred[cbcSysGID-cbcCredBody:], gid)

	return cred
}

// A callback goes out on the connection bound to the back channel as knfsd's
// own does, byte for byte past the fields of this session: the program,
// version and procedure the session asked, its credential, and a
// CB_SEQUENCE naming the session's slot 0 at sequence ID 1 (RFC 8881
// section 20.9).
func TestBackChannelCallIsKnfsdsCall(t *testing.T) {
	const uid = 1000

	for _, tc := range []struct {
		name    string
		flavour uint32
		cred    []byte
	}{
		{"AUTH_SYS", flavourSys, sysCred(t, uid, uid)},
		{"AUTH_NONE", flavourNone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reg, addr, recv := backNode(t, nil, 0)
			c := client(t, addr)
			p := &peer{sess: backSession(t, c, reg, uid, 2, tc.flavour, tc.cred), seq: 2, recv: recv}

			p.mustSend(t)

			got := readCall(t, c)

			g := golden(t, cbCallGolden)
			want := append(
				append(
					bytes.Clone(g[:cbcCredLen-wire.XDRUnit]),
					words(tc.flavour, uint32(len(tc.cred)))...),
				tc.cred...)
			tail := bytes.Clone(g[cbcVerf:])
			copy(tail[cbcSession-cbcVerf:], p.sess.ID[:])
			binary.BigEndian.PutUint32(tail[cbcHighest-cbcVerf:], 1)
			want = append(want, tail...)
			copy(want, got[:wire.XIDLen])

			if !bytes.Equal(got, want) {
				t.Errorf("the callback is\n%x\nwant\n%x", got, want)
			}
		})
	}
}

// BACKCHANNEL_CTL's credential is the one the next callback goes under, not
// the one CREATE_SESSION named (RFC 8881 section 18.33; RFC 21 section 3.4).
func TestBackChannelCallTakesBackchannelCtlsCredential(t *testing.T) {
	_, reg, addr, recv := backNode(t, nil, 0)
	c := client(t, addr)
	p := &peer{sess: backSession(t, c, reg, 1000, 2, flavourSys, sysCred(t, 1000, 1000)), seq: 2, recv: recv}

	ctl := words(0, 0, 2000, 3000, 0) // stamp, empty machine name, uid, gid, no gids
	args := append(words(cbProgram, 1, flavourSys), ctl...)
	wantCompound(t, "BACKCHANNEL_CTL", c, endingCall(p.sess, p.seq, opBackchannelCtl, args), 0, 2)
	p.seq++

	p.mustSend(t)

	rec := readCall(t, c)

	got, n := rec[cbcCredBody:cbcCredBody+len(ctl)], binary.BigEndian.Uint32(rec[cbcCredLen:])
	if n != uint32(len(ctl)) || !bytes.Equal(got, ctl) {
		t.Errorf("the callback's credential is %x, want %x (uid 2000, gid 3000)",
			rec[cbcCredLen:cbcCredBody+len(ctl)], ctl)
	}
}

// Send returns once the call is queued, before the client answers, and the
// client then reads it (RFC 20 section 3.3).
func TestBackChannelSendDoesNotWaitForTheAnswer(t *testing.T) {
	_, _, c, p := node(t, 2)

	ctx := within(t)

	if err := p.sess.Back.Send(ctx, recall(t)); err != nil {
		t.Fatalf("Send before any answer returned %v, want nil", err)
	}

	// Send is back before its context ends: one that waited for the answer
	// would be back only at the context's end.
	if err := ctx.Err(); err != nil {
		t.Fatalf("Send returned once its context ended (%v), want it back before", err)
	}

	wantSlotSeq(t, "the call", readCall(t, c), 0, 1)
}

// An NFS4_OK answer advances its slot's sequence ID, and the slot it frees
// goes to the next calls after the free one waiting before it (RFC 8881
// section 2.10.6.1).
func TestBackChannelOKAdvancesTheSlot(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	answer(t, c, okReply(t, readCall(t, c), 1))
	p.sequence(t, c)

	p.mustSend(t)
	p.mustSend(t)

	wantSlotSeq(t, "the call after the answer", readCall(t, c), 1, 1)
	wantSlotSeq(t, "the call on the freed slot", readCall(t, c), 0, 2)
}

// With every slot busy a Send waits no longer than its context, and nothing
// past the client's slots goes out (RFC 21 section 3.1).
func TestBackChannelSendPastTheSlotsEndsWithItsContext(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	p.mustSend(t)
	readCall(t, c)
	readCall(t, c)

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
		t.Fatalf("the third Send answered %v, want ErrNoSlot", err)
	}

	nothingRead(t, c)
}

// A Send waiting for a slot takes the one an answer frees, its wait bounded
// by its context (RFC 24 section 5.1).
func TestBackChannelWaitingSendTakesTheFreedSlot(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	p.mustSend(t)
	readCall(t, c)
	second := readCall(t, c)

	done := make(chan error, 1)
	ops := recall(t)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), callDeadline)
		defer cancel()

		done <- p.sess.Back.Send(ctx, ops)
	}()

	sendWaits(t)
	answer(t, c, okReply(t, second, 1))

	wantSlotSeq(t, "the waiting call", readCall(t, c), 1, 2)

	if err := <-done; err != nil {
		t.Errorf("the waiting Send answered %v, want nil", err)
	}
}

// A Send waiting for a slot ends as soon as no slot can come: with
// ErrChannelSilent once the client retires the last slot or refuses two calls
// in a row, with ErrNoBackChannel once the last connection closes or the
// session ends, and never with ErrNoSlot, which only its context's end
// answers. The two refusals come on slots past the client's target, which
// go back to no waiter, so only the channel turning silent ends the wait.
func TestBackChannelWaitingSendEndsWhenNoSlotCanCome(t *testing.T) {
	type ender func(
		t *testing.T, c *nfsclient.Client, reg *protocol.Sessions, p *peer, recs [][]byte,
	)

	// oneBusy fills the only slot and returns its call.
	oneBusy := func(t *testing.T, c *nfsclient.Client, p *peer) [][]byte {
		p.mustSend(t)

		return [][]byte{readCall(t, c)}
	}

	// pastTheTarget fills three slots, has the client lower its target to
	// slot 0 and fills slot 0 again, and returns the calls on slots 1 and 2.
	pastTheTarget := func(t *testing.T, c *nfsclient.Client, p *peer) [][]byte {
		p.mustSend(t)
		p.mustSend(t)
		p.mustSend(t)

		first, second, third := readCall(t, c), readCall(t, c), readCall(t, c)
		wantSlotSeq(t, "the first call", first, 0, 1)

		answer(t, c, okReply(t, first, 0))
		p.sequence(t, c)
		p.mustSend(t)
		wantSlotSeq(t, "the call after the answer", readCall(t, c), 0, 2)

		return [][]byte{second, third}
	}

	for _, tc := range []struct {
		name  string
		slots uint32
		busy  func(t *testing.T, c *nfsclient.Client, p *peer) [][]byte
		end   ender
		want  error
	}{
		{
			"the only slot retired", 1, oneBusy,
			func(t *testing.T, c *nfsclient.Client, _ *protocol.Sessions, _ *peer, recs [][]byte) {
				answer(t, c, statusReply(t, recs[0], cbSeqMisordered))
			},
			protocol.ErrChannelSilent,
		},
		{
			"two refusals in a row", 3, pastTheTarget,
			func(t *testing.T, c *nfsclient.Client, _ *protocol.Sessions, _ *peer, recs [][]byte) {
				answer(t, c, unavailReply(t, recs[0]))
				answer(t, c, unavailReply(t, recs[1]))
			},
			protocol.ErrChannelSilent,
		},
		{
			"the last connection closed", 1, oneBusy,
			func(_ *testing.T, c *nfsclient.Client, _ *protocol.Sessions, _ *peer, _ [][]byte) {
				_ = c.Close()
			},
			protocol.ErrNoBackChannel,
		},
		{
			"the session ended", 1, oneBusy,
			func(_ *testing.T, _ *nfsclient.Client, reg *protocol.Sessions, p *peer, _ [][]byte) {
				reg.EndClient(p.sess.Client)
			},
			protocol.ErrNoBackChannel,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, _, c, p := node(t, tc.slots)

			recs := tc.busy(t, c, p)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			done := make(chan error, 1)
			ops := recall(t)

			go func() {
				done <- p.sess.Back.Send(ctx, ops)
			}()

			sendWaits(t)
			tc.end(t, c, reg, p, recs)

			if err := <-done; !errors.Is(err, tc.want) || ctx.Err() != nil {
				t.Errorf("the waiting Send answered %v (context %v), "+
					"want %v before its context ended", err, ctx.Err(), tc.want)
			}
		})
	}
}

// Once its only connection closed, the channel takes no new call: Send says
// no connection is bound, before any wait for a slot (RFC 21 section 3.4).
func TestBackChannelSendWithNoConnection(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	readCall(t, c)
	_ = c.Close()

	pathDownWait(t, p.sess)

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoBackChannel) {
		t.Errorf("Send with no connection answered %v, want ErrNoBackChannel", err)
	}
}

// An outstanding call holds no goroutine of its own (RFC 24 section 6.1).
//
// decision: the count is the whole process's, so a goroutine the setup
// started may still be ending when the first count is taken; the check
// fails on growth only. A goroutine per call would add one for each of
// the sixteen, which no setup goroutine ending can hide.
func TestBackChannelCallsHoldNoGoroutine(t *testing.T) {
	const calls = 16

	_, _, _, p := node(t, calls)

	before := runtime.NumGoroutine()

	for range calls {
		p.mustSend(t)
	}

	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("%d outstanding calls left %d goroutines, want at most the %d before them", calls, after, before)
	}
}

// A connection bound to a back channel stays open while the channel is bound
// to it, and one whose bind was undone closes at its idle deadline. core's
// clock is set only from core's own tests, so the idle deadline passes in
// real time: B's close is the event waited on, its read's deadline the
// bound (RFC 20 section 4.7).
func TestBackChannelHoldsItsConnectionOpenWhenIdle(t *testing.T) {
	faults, reg, addr, recv := backNode(t, nil, time.Second)
	a := client(t, addr)
	p := &peer{sess: backSession(t, a, reg, plainUID, 1, flavourNone, nil), seq: 2, recv: recv}

	b := client(t, addr)

	faults.Fail(vfs.OpConnect, vfs.ErrIO)

	if _, st := bind(t, b, p.sess, bindBack); st == 0 {
		t.Fatal("BIND_CONN_TO_SESSION with the register failing answered NFS4_OK")
	}

	if _, err := b.Read(within(t)); !errors.Is(err, io.EOF) {
		t.Fatalf("B, unbound, answered %v, want its close at the idle deadline", err)
	}

	p.sequence(t, a)
}

// A reply whose XID the node never issued is no call: no answer is written,
// the connection goes on, and the call outstanding keeps its slot (RFC 5531
// section 9; RFC 20 section 4.1).
func TestBackChannelStrayReplyIsDropped(t *testing.T) {
	_, _, c, p := node(t, 1)

	p.mustSend(t)
	rec := readCall(t, c)

	stray := okReply(t, rec, 0)
	binary.BigEndian.PutUint32(stray, binary.BigEndian.Uint32(rec)+1000)
	answer(t, c, stray)

	nothingRead(t, c)
	p.sequence(t, c)

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
		t.Errorf("Send after the stray reply answered %v, want ErrNoSlot", err)
	}
}

// A call the client may have read before its connection closed goes again,
// the same call on the same slot and sequence ID, on the next connection
// bound, under that connection's XID; its answer advances the slot once
// (RFC 8881 section 2.10.6.2).
func TestBackChannelHeldCallGoesOnTheNextBind(t *testing.T) {
	_, addr, a, p := node(t, 1)

	p.mustSend(t)
	first := readCall(t, a)
	_ = a.Close()

	pathDownWait(t, p.sess)

	b := client(t, addr)

	calls := bindOK(t, b, p.sess, bindBack)
	if len(calls) != 1 || !bytes.Equal(calls[0][wire.XIDLen:], first[wire.XIDLen:]) {
		t.Fatalf("the bind sent %d callbacks, want the held call once", len(calls))
	}

	answer(t, b, okReply(t, calls[0], 0))
	p.sequence(t, b)

	p.mustSend(t)

	next := readCall(t, b)
	wantSlotSeq(t, "the call after the answered re-send", next, 0, 2)

	answer(t, b, okReply(t, next, 0))
	p.sequence(t, b)

	if err := p.sendCall(t, 100*time.Millisecond); err != nil {
		t.Errorf("Send after the answer answered %v, want nil", err)
	}
}

// A re-sent call the client answers NFS4ERR_RETRY_UNCACHED_REP advances its
// slot as the answer it names would have: the next call on the slot carries
// the next sequence ID and is answered (RFC 8881 section 2.10.6.1.3).
func TestBackChannelRetryUncachedOnTheResendAdvancesTheSlot(t *testing.T) {
	_, addr, a, p := node(t, 1)

	p.mustSend(t)
	readCall(t, a)
	_ = a.Close()

	pathDownWait(t, p.sess)

	b := client(t, addr)

	calls := bindOK(t, b, p.sess, bindBack)
	if len(calls) != 1 {
		t.Fatalf("the bind sent %d callbacks, want the held call once", len(calls))
	}

	answer(t, b, statusReply(t, calls[0], cbRetryUncached))
	p.sequence(t, b)

	p.mustSend(t)

	next := readCall(t, b)
	wantSlotSeq(t, "the call after the re-send answered RETRY_UNCACHED_REP", next, 0, 2)

	answer(t, b, okReply(t, next, 0))
	p.sequence(t, b)

	if err := p.sendCall(t, 100*time.Millisecond); err != nil {
		t.Errorf("Send after the answer answered %v, want nil", err)
	}
}

// Re-sent calls and a new one on the same connection carry different XIDs,
// both of that connection, so each answer frees its own slot.
func TestBackChannelResendTakesTheConnectionsXID(t *testing.T) {
	const slots = 3

	_, addr, a, p := node(t, slots)

	p.mustSend(t)
	p.mustSend(t)
	readCall(t, a)
	readCall(t, a)
	_ = a.Close()

	pathDownWait(t, p.sess)

	b := client(t, addr)

	calls := bindOK(t, b, p.sess, bindBack)
	if len(calls) != 2 {
		t.Fatalf("the bind sent %d callbacks, want the 2 held calls", len(calls))
	}

	p.mustSend(t)

	recs := [][]byte{calls[0], calls[1], readCall(t, b)}
	xids := make(map[uint32]bool, len(recs))

	for _, rec := range recs {
		x := binary.BigEndian.Uint32(rec)
		if xids[x] {
			t.Fatalf("two of the calls on the new connection carry XID %d", x)
		}

		xids[x] = true
	}

	for _, rec := range recs {
		answer(t, b, okReply(t, rec, slots-1))
	}

	p.sequence(t, b)

	for range recs {
		p.mustSend(t)
	}

	// Each answer advanced its own slot once, in whatever order they were
	// applied, so the next calls take every slot at sequence ID 2.
	taken := make(map[uint32]bool, slots)

	for range recs {
		slot, seq := slotSeq(readCall(t, b))
		if seq != 2 || taken[slot] || slot >= slots {
			t.Errorf(
				"a call after the answers went on slot %d seq %d, "+
					"want each of the %d slots once at seq 2",
				slot,
				seq,
				slots,
			)
		}

		taken[slot] = true
	}
}

// NFS4ERR_SEQ_MISORDERED retires the slot: no later call is sent on it
// (RFC 8881 section 2.10.6).
func TestBackChannelSeqMisorderedRetiresTheSlot(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	answer(t, c, statusReply(t, readCall(t, c), cbSeqMisordered))
	p.sequence(t, c)

	for i := range 3 {
		p.mustSend(t)

		rec := readCall(t, c)
		if slot, _ := slotSeq(rec); slot != 1 {
			t.Errorf("call %d after the retirement went on slot %d, want 1", i, slot)
		}

		answer(t, c, okReply(t, rec, 1))
		p.sequence(t, c)
	}
}

// A session whose one slot the client answered NFS4ERR_SEQ_MISORDERED has
// every slot retired, so the next Send answers at once that the channel is
// silent instead of waiting for a slot that never comes back (RFC 8881
// section 2.10.6).
func TestBackChannelSeqMisorderedOnTheOnlySlotMakesItSilent(t *testing.T) {
	_, _, c, p := node(t, 1)

	p.mustSend(t)
	answer(t, c, statusReply(t, readCall(t, c), cbSeqMisordered))
	p.sequence(t, c)

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrChannelSilent) {
		t.Errorf("Send with the only slot retired answered %v, want ErrChannelSilent", err)
	}
}

// A call the client did not run, refused by its program, or answered
// NFS4ERR_RETRY_UNCACHED_REP though it was never sent before, leaves its
// slot's sequence ID as it was (RFC 8881 section 2.10.6.1.2).
func TestBackChannelRefusedCallKeepsTheSequenceID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(t *testing.T, rec []byte) []byte
	}{
		{"PROG_UNAVAIL", unavailReply},
		{"NFS4ERR_RETRY_UNCACHED_REP on a fresh call", func(t *testing.T, rec []byte) []byte {
			return statusReply(t, rec, cbRetryUncached)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, c, p := node(t, 1)

			p.mustSend(t)
			answer(t, c, tc.reply(t, readCall(t, c)))
			p.sequence(t, c)

			p.mustSend(t)

			rec := readCall(t, c)
			wantSlotSeq(t, "the call after the refusal", rec, 0, 1)

			answer(t, c, okReply(t, rec, 0))
			p.sequence(t, c)
			p.mustSend(t)
			wantSlotSeq(t, "the call after the answer", readCall(t, c), 0, 2)
		})
	}
}

// Two calls in a row refused by the client's program make the channel
// silent.
func TestBackChannelTwoRefusalsMakeItSilent(t *testing.T) {
	_, _, c, p := node(t, 2)

	for range 2 {
		p.mustSend(t)
		answer(t, c, unavailReply(t, readCall(t, c)))
		p.sequence(t, c)
	}

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrChannelSilent) {
		t.Errorf("Send after two refusals answered %v, want ErrChannelSilent", err)
	}
}

// A CB_SEQUENCE answered NFS4ERR_DELAY is an answer: it ends a run of
// refusals, so a refusal before it and one after leave the channel live.
func TestBackChannelSequenceDelayEndsARefusalRun(t *testing.T) {
	_, _, c, p := node(t, 2)

	for _, reply := range []func(t *testing.T, rec []byte) []byte{
		unavailReply,
		func(t *testing.T, rec []byte) []byte {
			return statusReply(t, rec, cbDelay)
		},
		unavailReply,
	} {
		p.mustSend(t)
		answer(t, c, reply(t, readCall(t, c)))
		p.sequence(t, c)
	}

	if err := p.sendCall(t, 100*time.Millisecond); err != nil {
		t.Errorf("Send after a refusal, a delay and a refusal answered %v, want it sent", err)
	}
}

// A target highest slot of 0 keeps every call on slot 0: one waits for it
// rather than taking slot 1 (RFC 8881 section 20.9.3).
func TestBackChannelTargetLimitsTheSlots(t *testing.T) {
	_, _, c, p := node(t, 2)

	p.mustSend(t)
	answer(t, c, okReply(t, readCall(t, c), 0))
	p.sequence(t, c)

	p.mustSend(t)

	a := readCall(t, c)
	wantSlotSeq(t, "call A", a, 0, 2)

	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
		t.Fatalf("call B with slot 0 busy answered %v, want ErrNoSlot", err)
	}

	done := make(chan error, 1)
	ctx, ops := within(t), recall(t)

	go func() {
		done <- p.sess.Back.Send(ctx, ops)
	}()

	sendWaits(t)
	answer(t, c, okReply(t, a, 0))

	wantSlotSeq(t, "call B", readCall(t, c), 0, 3)

	if err := <-done; err != nil {
		t.Errorf("call B answered %v, want nil", err)
	}
}

// A call outstanding on a connection that closes goes at once on the other
// connection bound (RFC 8881 section 2.10.6.2).
func TestBackChannelCallMovesToTheOtherConnection(t *testing.T) {
	_, addr, a, p := node(t, 1)

	b := client(t, addr)
	bindOK(t, b, p.sess, bindBack)

	p.mustSend(t)
	onB := readCall(t, b)
	_ = b.Close()

	if onA := readCall(t, a); !bytes.Equal(onA[wire.XIDLen:], onB[wire.XIDLen:]) {
		t.Errorf("A read\n%x\nwant the call B held\n%x", onA, onB)
	}
}

// A call on a closed connection goes again on the connection bound last
// among those left, not the first: of A, B and C bound in that order, C's
// close sends its call on B and nothing on A.
func TestBackChannelCallMovesToTheLatestBoundConnection(t *testing.T) {
	_, addr, a, p := node(t, 1)

	b := client(t, addr)
	bindOK(t, b, p.sess, bindBack)

	c := client(t, addr)
	bindOK(t, c, p.sess, bindBack)

	p.mustSend(t)
	onC := readCall(t, c)
	_ = c.Close()

	if onB := readCall(t, b); !bytes.Equal(onB[wire.XIDLen:], onC[wire.XIDLen:]) {
		t.Errorf("B read\n%x\nwant the call C held\n%x", onB, onC)
	}

	nothingRead(t, a)
}

// SEQUENCE tells the client its back channel's path is down while a call is
// held with no connection, and stops once a bind sends it (RFC 8881 section
// 2.10.6.2).
func TestBackChannelPathDownFlag(t *testing.T) {
	_, addr, a, p := node(t, 1)

	p.mustSend(t)
	held := readCall(t, a)
	_ = a.Close()

	pathDownWait(t, p.sess)

	c2 := client(t, addr)
	bindOK(t, c2, p.sess, bindFore)

	// The session flag is set before the close's cleanup tells the service,
	// so wait for the client flag before the exact comparison.
	pathDown(t, c2, p)

	if flags := p.sequence(t, c2); flags != cbPathDown|cbPathDownClient {
		t.Errorf(
			"SEQUENCE with the path down answered flags %#x, want %#x",
			flags,
			cbPathDown|cbPathDownClient,
		)
	}

	// A connection bound to the fore channel is refused a back-only bind, so
	// the back channel goes on a third.
	c3 := client(t, addr)

	calls := bindOK(t, c3, p.sess, bindBack)
	if len(calls) != 1 || !bytes.Equal(calls[0][wire.XIDLen:], held[wire.XIDLen:]) {
		t.Fatalf("the back bind sent %d callbacks, want the held call", len(calls))
	}

	if flags := p.sequence(t, c2); flags != 0 {
		t.Errorf("SEQUENCE after the bind answered flags %#x, want 0", flags)
	}
}

// deadlineNode is a node on a clock the test moves, with a 1-slot session on
// a.
func deadlineNode(t *testing.T) (*gssClock, netip.AddrPort, *nfsclient.Client, *peer) {
	t.Helper()

	clk := &gssClock{}
	_, reg, addr, recv := backNode(t, clk, 0)
	a := client(t, addr)

	return clk, addr, a, &peer{sess: backSession(t, a, reg, plainUID, 1, flavourNone, nil), seq: 2, recv: recv}
}

// A held call past its callback deadline is dropped, its slot retired, and
// never sent on the next bind; one a nanosecond inside it is (RFC 24 section
// 5.1).
func TestBackChannelHeldCallPastItsDeadlineAtBind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
		resent  bool
	}{
		{"at the deadline", callDeadline, false},
		{"inside it", callDeadline - time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk, addr, a, p := deadlineNode(t)

			p.mustSend(t)
			held := readCall(t, a)
			_ = a.Close()

			pathDownWait(t, p.sess)
			clk.advance(tc.advance)

			b := client(t, addr)
			calls := bindOK(t, b, p.sess, bindBack)

			if !tc.resent {
				if len(calls) != 0 {
					t.Fatalf("the bind sent %d callbacks, want none past the deadline", len(calls))
				}

				nothingRead(t, b)

				err := p.sendCall(t, 100*time.Millisecond)
				if !errors.Is(err, protocol.ErrChannelSilent) {
					t.Errorf(
						"Send with the one slot retired answered %v, want ErrChannelSilent",
						err,
					)
				}

				return
			}

			if len(calls) != 1 || !bytes.Equal(calls[0][wire.XIDLen:], held[wire.XIDLen:]) {
				t.Errorf("the bind sent %d callbacks, want the held call", len(calls))
			}
		})
	}
}

// A call past its callback deadline when its connection closes is dropped,
// not sent on the other connection bound; one a nanosecond inside it is
// (RFC 24 section 5.1).
func TestBackChannelHeldCallPastItsDeadlineAtClose(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
		resent  bool
	}{
		{"at the deadline", callDeadline, false},
		{"inside it", callDeadline - time.Nanosecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk, addr, a, p := deadlineNode(t)

			b := client(t, addr)
			bindOK(t, b, p.sess, bindBack)

			p.mustSend(t)
			onB := readCall(t, b)

			clk.advance(tc.advance)

			_ = b.Close()

			if tc.resent {
				if onA := readCall(t, a); !bytes.Equal(onA[wire.XIDLen:], onB[wire.XIDLen:]) {
					t.Errorf("A read\n%x\nwant the call B held\n%x", onA, onB)
				}

				return
			}

			ctx := within(t)
			for {
				err := p.sendCall(t, 100*time.Millisecond)
				if errors.Is(err, protocol.ErrChannelSilent) {
					break
				}

				if !errors.Is(err, protocol.ErrNoSlot) || ctx.Err() != nil {
					t.Fatalf("Send after the close answered %v, want ErrChannelSilent", err)
				}
			}

			nothingRead(t, a)
		})
	}
}

// One connection bound to two sessions' back channels: each answer frees its
// own session's slot, and an answer naming the other session frees nothing.
func TestBackChannelTwoSessionsOneConnection(t *testing.T) {
	_, reg, addr, recv := backNode(t, nil, 0)
	c := client(t, addr)

	rep, err := c.Do(within(t), exchangeIDCall(t, plainUID))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	var sessions [2]*peer

	for i := range sessions {
		rep, err = c.Do(
			within(t),
			backSessionCall(plainUID, cl, seq+uint32(i), 1, flavourNone, nil),
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(rep.Body) != createReplyLen {
			t.Fatalf("CREATE_SESSION %d answered %x, want %d bytes", i, rep.Body, createReplyLen)
		}

		sess, ok := reg.Get(protocol.SessionID(rep.Body[replySession : replySession+sessionIDLen]))
		if !ok {
			t.Fatal("the node holds no session of the CREATE_SESSION answered")
		}

		sessions[i] = &peer{sess: sess, seq: 1, recv: recv}
	}

	t.Cleanup(func() {
		reg.EndClient(sessions[0].sess.Client)
	})

	one, two := sessions[0], sessions[1]

	one.mustSend(t)
	r1 := readCall(t, c)
	two.mustSend(t)
	r2 := readCall(t, c)

	answer(t, c, okReply(t, r2, 0))
	answer(t, c, okReply(t, r1, 0))
	one.sequence(t, c)

	one.mustSend(t)
	r3 := readCall(t, c)
	wantSlotSeq(t, "the first session's next call", r3, 0, 2)
	two.mustSend(t)
	wantSlotSeq(t, "the second session's next call", readCall(t, c), 0, 2)

	wrong := okReply(t, r3, 0)
	copy(wrong[cbrSession:], two.sess.ID[:])
	answer(t, c, wrong)
	one.sequence(t, c)

	if err := one.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
		t.Errorf("Send after an answer naming the other session answered %v, want ErrNoSlot", err)
	}
}

// An NFS4_OK answer naming another slot, or another sequence ID, than the
// call's is dropped: the call's slot stays busy, and the right answer still
// frees it (RFC 20 section 4.1).
func TestBackChannelAnswerNamingAnotherCallIsDropped(t *testing.T) {
	t.Run("slot", func(t *testing.T) {
		_, _, c, p := node(t, 2)

		p.mustSend(t)

		wrong := okReply(t, readCall(t, c), 1)
		binary.BigEndian.PutUint32(wrong[cbrSlot:], 1)
		answer(t, c, wrong)
		p.sequence(t, c)

		if err := p.sendCall(t, 100*time.Millisecond); err != nil {
			t.Fatalf("Send with slot 1 free answered %v, want nil", err)
		}

		wantSlotSeq(t, "the call after the wrong answer", readCall(t, c), 1, 1)

		if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
			t.Errorf("Send with both slots busy answered %v, want ErrNoSlot", err)
		}
	})

	t.Run("sequence ID", func(t *testing.T) {
		_, _, c, p := node(t, 1)

		p.mustSend(t)
		rec := readCall(t, c)

		wrong := okReply(t, rec, 0)
		binary.BigEndian.PutUint32(wrong[cbrSeq:], 2)
		answer(t, c, wrong)
		p.sequence(t, c)

		if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
			t.Fatalf("Send after the wrong answer answered %v, want ErrNoSlot", err)
		}

		answer(t, c, okReply(t, rec, 0))
		p.sequence(t, c)
		p.mustSend(t)
		wantSlotSeq(t, "the call after the right answer", readCall(t, c), 0, 2)
	})
}

// Sixteen Sends at once take sixteen different slots (RFC 21 section 3.1).
func TestBackChannelConcurrentSendsTakeDistinctSlots(t *testing.T) {
	const n = 16

	_, _, c, p := node(t, n)

	errs := make(chan error, n)
	ctx, ops := within(t), recall(t)

	for range n {
		go func() {
			errs <- p.sess.Back.Send(ctx, ops)
		}()
	}

	for range n {
		if err := <-errs; err != nil {
			t.Errorf("a concurrent Send answered %v, want nil", err)
		}
	}

	seen := make(map[uint32]bool, n)

	for range n {
		slot, _ := slotSeq(readCall(t, c))
		if seen[slot] || slot >= n {
			t.Errorf("slot %d taken twice or past the table", slot)
		}

		seen[slot] = true
	}

	// Every slot is now taken, so a seventeenth Send finds none: one that
	// went out would be a second call on a slot already in use.
	if err := p.sendCall(t, 100*time.Millisecond); !errors.Is(err, protocol.ErrNoSlot) {
		t.Errorf("Send with all %d slots taken answered %v, want ErrNoSlot", n, err)
	}
}
