package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// backCallDeadline is when a call on the back channel ends: a call
// unanswered 35 s after its first sending is dropped and its slot retired:
// the recall deadline of RFC 14 section 5.3, which RFC 24 section 5.1 makes
// the bound of a callback to a client. It is checked where this node comes to touch a held
// call again, at a bind and at a close's re-send on another connection. A call
// in flight on a live connection is not touched here: a sweep over the
// callback registry's calls ends it, and the channel runs none of its own, so
// without that sweep a client that never answers keeps its slots busy.
const backCallDeadline = 35 * time.Second

// backRefusalLimit is how many calls in a row, with no answer between, the
// client may refuse at the RPC level before the channel is silent: a client
// that refuses that many cannot run any callback it is sent.
const backRefusalLimit = 2

// msgTypeCall and msgTypeReply are an ONC RPC record's message-type words
// for a CALL and a REPLY (RFC 5531 section 9), read at the record's head,
// bare of the parse whose refusal of a call allocates: call records are the
// hot path of Route.
const (
	msgTypeCall  uint32 = 0
	msgTypeReply uint32 = 1
)

// The errors a back channel's sender answers, each naming one way the
// client cannot be called (RFC 21 sections 3.1 and 3.4).
var (
	// ErrNoBackChannel: no connection is bound to the channel.
	ErrNoBackChannel = errors.New("nfs: no connection is bound to the back channel")
	// ErrNoSlot: no usable slot freed before the caller's context ended.
	ErrNoSlot = errors.New("nfs: no back channel slot freed before the context ended")
	// ErrChannelSilent: no slot was granted, every slot is retired, or the
	// last two calls were refused at the RPC level with no answer between.
	ErrChannelSilent = errors.New("nfs: the client answers no call on the back channel")
)

// cbHead is the header of a call on the back channel, which the GSS stage
// finds is not its own and passes through: a callback is never sealed under
// the fore channel's RPCSEC_GSS context (RFC 21 section 3.4).
type cbHead struct{}

func (cbHead) Op() uint32 {
	return cb.ProcCompound
}

func (cbHead) Version() core.Version {
	return core.Version(cb.Vers)
}

func (cbHead) Next() int {
	return 0
}

func (cbHead) Related() bool {
	return false
}

// Has reports whether c is one of the connections the back channel is bound to.
func (b *BackChannel) Has(c *core.Conn) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.ContainsFunc(b.conns, isPair(c))
}

// Reset replaces how the client is called: the program and the credential it
// asked to be called under, which the connections bound are left as they
// were.
func (b *BackChannel) Reset(prog, flavour uint32, cred []byte) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.Program, b.Flavour, b.Cred = prog, flavour, cred
}

// draw takes the connection's next callback XID: one allocator per
// connection, since one can carry the back channels of several sessions.
func (b *Bound) draw() uint32 {
	b.xmu.Lock()

	defer b.xmu.Unlock()

	b.next++

	return b.next
}

// assume records the channel b as the one holding the call under xid, so a
// reply the connection reads reaches it. The map is built here, since a
// zero-value list, which no callback was sent on, has none.
func (b *Bound) assume(xid uint32, ch *BackChannel) {
	b.xmu.Lock()

	defer b.xmu.Unlock()

	if b.calls == nil {
		b.calls = make(map[uint32]*BackChannel)
	}

	b.calls[xid] = ch
}

// forget withdraws the call under xid, whose answer is applied: a reply
// that names it after this routes to no call.
func (b *Bound) forget(xid uint32) {
	b.xmu.Lock()

	defer b.xmu.Unlock()

	delete(b.calls, xid)
}

// issued reports the channel holding the call under xid, if the connection's
// allocator issued one. Read without deleting: the answer that does not fit
// the call leaves the entry where it is, so the answer that does can still
// find it.
func (b *Bound) issued(xid uint32) *BackChannel {
	b.xmu.Lock()

	defer b.xmu.Unlock()

	return b.calls[xid]
}

// hold takes the connection's idle-timeout Keep, once for each pair a
// channel binds with it (RFC 20 section 4.7): a bound connection is not
// closed idle under a callback's window. The release is answered for the
// caller to run with no lock held. A zero-value list keeps no connection and
// answers none.
func (b *Bound) hold() (release func()) {
	if b.keep == nil {
		return nil
	}

	return b.keep()
}

// heldCall is one held call the channel still holds, inside its deadline,
// with the slot it holds.
type heldCall struct {
	e   *backCall
	idx int
}

// retireHeldLocked drops the held calls past their deadline, each with its
// slot retired, and returns those still inside it: a client that answered
// nothing of a call for a whole callback deadline will not be asked on that
// slot again (RFC 24 section 5.1). The caller holds the channel's mutex.
//
// decision: a held call goes out on its own session alone, and the flag that
// asks the client for a new connection rides that session's SEQUENCE replies
// (RFC 8881 section 2.10.6.2). A client with a live back channel on another
// session that sends no SEQUENCE on this one never sees the flag, so the
// call waits for its deadline. Overturned if a client is seen doing so, when
// the call would also go out as a new call on the live back channel.
func (b *BackChannel) retireHeldLocked() []heldCall {
	var live []heldCall

	for i := range b.tab {
		s := &b.tab[i]
		if !s.busy || s.call == nil || s.call.c != nil {
			continue
		}

		if b.clk.Elapsed()-s.call.first < backCallDeadline {
			live = append(live, heldCall{e: s.call, idx: i})

			continue
		}

		s.busy, s.retired, s.call = false, true, nil
	}

	return live
}

// resendLocked rewrites each held call onto the pair p, under an XID p's
// state issues: the message is the same call, with its session, slot and
// sequence ID, so a client that read the first sending and answers the
// re-send arrives at the same slot (RFC 8881 section 2.10.6.2). Each message is
// copied, its XID word rewritten in the copy and the copy returned, for the
// caller to queue on the writer with the channel's mutex released. The caller holds
// the channel's mutex.
func (b *BackChannel) resendLocked(held []heldCall, p backPair) [][]byte {
	msgs := make([][]byte, len(held))

	for i, h := range held {
		e := h.e

		e.c, e.w, e.resent = p.c, p.w, true
		e.xid = p.w.draw()
		p.w.assume(e.xid, b)

		// The record's first word is its XID (RFC 5531 section 9), the only
		// part of the message the new connection's own call number changes.
		// The re-send rewrites a copy: the bytes an earlier sending handed a
		// writer stay that writer's, which may still be sending them.
		e.args = slices.Clone(e.args)
		binary.BigEndian.PutUint32(e.args, e.xid)

		msgs[i] = e.args
	}

	return msgs
}

// backCall is one call the client has not answered: the CB_COMPOUND's whole
// message (its XID is at its head, and a re-send rewrites it in a copy), the
// connection, state and XID it was last sent under, the sequence ID it
// carries, its first sending's reading on the sessions' clock and whether a
// bind or a close re-sent it already. Its slot's record holds it, so the
// node keeps it with no goroutine and no queue of its own, and holds no
// more of them than the channel has slots (RFC 21 section 3.1;
// RFC 24 section 6.1).
type backCall struct {
	args   []byte
	xid    uint32
	c      *core.Conn
	w      *Bound
	seq    uint32
	first  time.Duration
	resent bool
	op     cb.Argop // the operation the call carries past CB_SEQUENCE
}

// backSlot is one slot of the back channel's table: the sequence ID its
// next call carries, whether one is in flight or held for a re-send, and
// whether the slot is retired for the rest of the channel's life
// (RFC 8881 section 2.10.6.1).
//
// decision: the server refers to no call, so every CB_SEQUENCE names empty
// referring-call lists, and what the channel holds is bounded by the slot
// count alone. Its ceiling is the one re-send of a CB_RECALL the client
// answers with NFS4ERR_BAD_STATEID. Overturned if a client is seen
// misordering a recall against the OPEN reply that granted it past that
// re-send.
type backSlot struct {
	seq     uint32
	busy    bool
	retired bool
	call    *backCall
}

// silentLocked reports whether no call of the channel can reach the client:
// nothing was granted, every slot is retired, or the last backRefusalLimit
// calls came back refused at the RPC level with no answer between.
func (b *BackChannel) silentLocked() bool {
	if b.refusals >= backRefusalLimit {
		return true
	}

	for i := range b.tab {
		if !b.tab[i].retired {
			return false
		}
	}

	return true
}

// waitLocked is what a Send waiting for a slot waits on beside the free
// slots and its context: closed by wakeLocked once no slot can come.
func (b *BackChannel) waitLocked() <-chan struct{} {
	if b.wake == nil {
		b.wake = make(chan struct{})
	}

	return b.wake
}

// wakeLocked ends the wait of every Send waiting for a slot once none can
// come: the channel is silent or has no connection left. Each waiter then
// checks the channel again and answers why, so only a context that ends
// first answers ErrNoSlot.
func (b *BackChannel) wakeLocked() {
	if b.wake != nil && (b.silentLocked() || len(b.conns) == 0) {
		close(b.wake)
		b.wake = nil
	}
}

// takeLocked returns a usable slot's index, one the client's last answer
// still allows it to send on and that is free now, taken without waiting: it
// holds the channel's mutex, and a waiting Send receives from the free slots
// with none. A popped index the client will not take any more goes to the
// parked list, so no usable slot is lost waiting for one that is not.
func (b *BackChannel) takeLocked() (int, bool) {
	for n := len(b.free); n > 0; n-- {
		if b.afterFreeLen != nil {
			b.afterFreeLen()
		}

		var idx int

		select {
		case idx = <-b.free:
		default:
			// A Send waiting for a slot took it first, and a receive that
			// blocked here would hold the channel's mutex, which that
			// waiter needs next.
			return 0, false
		}

		if uint32(idx) <= b.target {
			return idx, true
		}

		b.parked = append(b.parked, idx)
	}

	return 0, false
}

// offerLocked gives the slot idx to the free slots' channel, or parks it
// when the client's last answer stopped it being sent on: a parked slot
// goes back when the answer that allows it comes.
func (b *BackChannel) offerLocked(idx int) {
	if uint32(idx) > b.target {
		b.parked = append(b.parked, idx)

		return
	}

	b.free <- idx
}

// retargetLocked takes the highest slot ID the client's answer allows and
// gives the parked slots it lets back: a client that lowers its target stops
// the slots above it being sent on, and one that raises it again lets the
// calls waiting for a slot take them.
func (b *BackChannel) retargetLocked(target uint32) {
	b.target = target

	for i := 0; i < len(b.parked); i++ {
		if b.parked[i] > int(target) {
			continue
		}

		b.free <- b.parked[i]

		b.parked = append(b.parked[:i], b.parked[i+1:]...)
		i--
	}
}

// encodeLocked writes the CB_COMPOUND of the call on slot idx as the entry
// the slot holds: CB_SEQUENCE naming the channel's session, the slot's
// next sequence ID and the highest slot the client allows, then the one
// operation ops holds, under the credential the client asked to be called
// with, read here each time so BACKCHANNEL_CTL's change reaches the next
// call (RFC 21 section 3.4).
func (b *BackChannel) encodeLocked(idx, xid uint32, ops []cb.Argop) error {
	seq := cb.Argop{Op: cb.OpSequence, Sequence: cb.SequenceArgs{
		SessionID:   b.ID,
		SequenceID:  b.tab[idx].seq,
		SlotID:      idx,
		HighestSlot: min(uint32(len(b.tab)-1), b.target),
		CacheThis:   false,
	}}

	args := cb.CompoundArgs{Minor: b.Minor, Ops: []cb.Argop{seq, ops[0]}}

	var buf resources.Buf
	if err := args.EncodeWire(cb.Vers, &buf); err != nil {
		return err
	}

	// The call's header comes first and its arguments after it (RFC 5531
	// section 9).
	head := wire.AppendCall(nil, xid, b.Program, cb.Vers, cb.ProcCompound,
		wire.Auth{Flavour: b.Flavour, Body: b.Cred}, wire.Auth{})
	b.tab[idx].call.args = append(head, buf.B...)

	return nil
}

// cancelLocked gives the slot idx back with its sequence ID unchanged: a
// call that never went out is one the client never saw, so the next call on
// the slot carries the same ID and the two sides stay in step
// (RFC 8881 section 2.10.6.2).
func (b *BackChannel) cancelLocked(idx int) {
	var e *backCall

	e, b.tab[idx].call = b.tab[idx].call, nil
	e.w.forget(e.xid)

	b.tab[idx].busy = false
	b.offerLocked(idx)
}

// Send queues the one callback operation ops holds as a CB_COMPOUND whose
// first operation is CB_SEQUENCE, on the connection bound to the channel
// last (RFC 8881 section 20.9; RFC 21 section 3.4). It returns once the
// connection's writer holds the message, before the client answers, and
// within the caller's context: a message whose write finds the connection
// closing stays the writer's, whose cleanup keeps the call and sends it
// again.
//
// decision: a send that finds no usable slot waits on its caller's goroutine
// for a slot to free or its context to end, the free slots' buffered
// channel handing a freed slot to the waiter that has waited longest, or to
// a Send that never waited and takes it first; the adapter
// holds a pending call in no queue of its own and gives it no goroutine,
// so the wait ends by the caller's deadline (RFC 24 section 5.1), or
// sooner once no slot can come: the channel turned silent or lost its last
// connection. Overturned if a caller is seen passing a context with no
// deadline its own caller does not bound.
func (b *BackChannel) Send(ctx context.Context, ops []cb.Argop) error {
	if len(ops) != 1 {
		return fmt.Errorf(
			"nfs: a callback carries CB_SEQUENCE and one operation, %d given",
			len(ops),
		)
	}

	idx, err := b.open(ctx)
	if err != nil {
		return err
	}

	return b.dispatchLocked(idx, ops)
}

// open returns a usable slot with the channel's mutex held, waiting for one
// within the caller's context when every one is busy, so nothing can unbind
// the channel's last connection between the slot's taking and the call's
// recording. A slot a wait receives is the waiter's
// own: given back when the channel stopped taking calls meanwhile, parked
// when the client's last answer stopped it being sent on.
func (b *BackChannel) open(ctx context.Context) (int, error) {
	b.mu.Lock()

	if b.silentLocked() {
		b.mu.Unlock()

		return 0, ErrChannelSilent
	}

	if len(b.conns) == 0 {
		b.mu.Unlock()

		return 0, ErrNoBackChannel
	}

	if idx, ok := b.takeLocked(); ok {
		return idx, nil
	}

	wake := b.waitLocked()

	b.mu.Unlock()

	if b.beforeWait != nil {
		b.beforeWait()
	}

	for {
		var idx int

		select {
		case idx = <-b.free:
		case <-wake:
			b.mu.Lock()

			if b.silentLocked() {
				b.mu.Unlock()

				return 0, ErrChannelSilent
			}

			if len(b.conns) == 0 {
				b.mu.Unlock()

				return 0, ErrNoBackChannel
			}

			// A bind came back before this waiter woke: it waits again.
			wake = b.waitLocked()

			b.mu.Unlock()

			continue
		case <-ctx.Done():
			return 0, ErrNoSlot
		}

		b.mu.Lock()

		if b.silentLocked() {
			b.offerLocked(idx)
			b.mu.Unlock()

			return 0, ErrChannelSilent
		}

		if len(b.conns) == 0 {
			b.offerLocked(idx)
			b.mu.Unlock()

			return 0, ErrNoBackChannel
		}

		if uint32(idx) <= b.target {
			return idx, nil
		}

		b.parked = append(b.parked, idx)

		b.mu.Unlock()
	}
}

// dispatchLocked puts the call on the slot idx, draws its XID from the
// connection's allocator and queues the message on the connection, with
// the channel's mutex, which the caller holds from the slot's taking,
// released only once the call is recorded, so nothing between them can
// answer for a call not yet recorded. A write that
// finds the connection closing answers nothing: the call stays outstanding
// for the close's own cleanup, which holds it and sends it on the next
// bind; any other write fault gives the slot back with its sequence ID
// unchanged, since the client saw nothing.
func (b *BackChannel) dispatchLocked(idx int, ops []cb.Argop) error {
	p := b.conns[len(b.conns)-1]

	xid := p.w.draw()

	e := &backCall{
		xid: xid,
		c:   p.c,
		w:   p.w,
		seq: b.tab[idx].seq,
		op:  ops[0],
	}

	e.first = b.clk.Elapsed()
	b.tab[idx].busy, b.tab[idx].call = true, e
	p.w.assume(xid, b)

	if err := b.encodeLocked(uint32(idx), xid, ops); err != nil {
		b.cancelLocked(idx)

		b.mu.Unlock()

		return fmt.Errorf("nfs: encode the callback to send: %w", err)
	}

	args := e.args

	b.mu.Unlock()

	switch err := p.c.Send(cbHead{}, &resources.Buf{B: args}, 0); {
	case err == nil:
		return nil
	case errors.Is(err, net.ErrClosed):
		return nil
	default:
		b.mu.Lock()

		defer b.mu.Unlock()

		// The close's cleanup did not take the call first: the write fault
		// is the sender's own, and the slot is free for the next call.
		if b.tab[idx].call == e && e.c == p.c {
			b.cancelLocked(idx)
		}

		return err
	}
}

// PathDown reports whether the channel's path is down: one call of the
// channel is held, with no connection bound to send it on, which its
// session's SEQUENCE answers the flag of (RFC 8881 section 2.10.6.2).
func (b *BackChannel) PathDown() bool {
	if b == nil {
		return false
	}

	b.mu.Lock()

	defer b.mu.Unlock()

	if len(b.conns) != 0 {
		return false
	}

	for i := range b.tab {
		if b.tab[i].busy && b.tab[i].call != nil && b.tab[i].call.c == nil {
			return true
		}
	}

	return false
}

// Reply applies r, the answer the connection c holds under r's XID, to the
// call that drew it, and reports whether one of the channel's calls was
// found: a reply that names no call of this channel, or one whose session,
// slot or sequence ID is another's, is dropped whole, leaving its slot busy
// so the answer the call waits for can still come; bytes that decode to no
// CB_COMPOUND are not an answer either (RFC 20 section 4.1). The answer is
// matched by the connection and XID it was sent under and read only where
// CB_SEQUENCE's result is NFS4_OK, whose arm alone carries the session,
// slot and sequence ID the answer must name (RFC 8881 section 20.9.2), and
// the connection's own record of the call is withdrawn only when the
// answer is applied, never before.
func (b *BackChannel) Reply(c *core.Conn, r wire.Reply) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	idx := slices.IndexFunc(b.tab, func(s backSlot) bool {
		return s.busy && s.call != nil && s.call.c == c && s.call.xid == r.XID
	})
	if idx < 0 {
		return false
	}

	e := b.tab[idx].call

	if r.Denied || r.Stat != wire.AcceptSuccess {
		// A refusal at the RPC level is a call the client never ran, so the
		// slot's sequence ID stays, and two of them in a row with no answer
		// between say the client answers nothing.
		e.w.forget(e.xid)

		b.refusals++

		b.tab[idx].busy, b.tab[idx].call = false, nil
		b.offerLocked(idx)
		b.wakeLocked()

		return true
	}

	var res cb.CompoundRes
	if _, err := res.DecodeWire(r.Body, cb.Vers); err != nil {
		return false
	}

	if len(res.Res) < 1 || res.Res[0].Op != cb.OpSequence {
		return false
	}

	seq := res.Res[0].Sequence

	switch {
	case seq.Status == 0:
		if seq.Ok.SessionID != b.ID || seq.Ok.SlotID != uint32(idx) ||
			seq.Ok.SequenceID != e.seq {
			// The reply names another call, not this one: dropped whole,
			// and the answer this call waits for can still come.
			return false
		}

		e.w.forget(e.xid)

		b.refusals = 0

		// The answer itself allows the next use of the slot: the target it
		// names and the sequence ID one past the call it answers
		// (RFC 8881 section 20.9).
		b.retargetLocked(seq.Ok.TargetHighest)
		b.holdOvertakenLocked(e.op, res.Res[1:])
		b.tab[idx].seq++
		b.tab[idx].busy, b.tab[idx].call = false, nil
		b.offerLocked(idx)

		return true
	case seq.Status == wire.NFS4ErrBadSlot, seq.Status == wire.NFS4ErrSeqMisordered:
		// The client refuses the slot's use: retired, never sent on again,
		// so the two sides cannot disagree on where its sequence stands
		// (RFC 8881 section 2.10.6).
		e.w.forget(e.xid)

		b.refusals = 0
		b.tab[idx].busy, b.tab[idx].call, b.tab[idx].retired = false, nil, true
		b.wakeLocked()

		return true
	case seq.Status == wire.NFS4ErrRetryUncachedRep && e.resent:
		// A re-sent call the client answers with the answer of the one
		// before it: the slot advances as the answer it names would have
		// (RFC 8881 section 2.10.6.1.3).
		e.w.forget(e.xid)

		b.refusals = 0
		b.tab[idx].seq++
		b.tab[idx].busy, b.tab[idx].call = false, nil
		b.offerLocked(idx)

		return true
	default:
		// Any other status carries no result: the call is freed with its
		// sequence ID unchanged, and the client's next use of the slot
		// answers it again, answered as it was before
		// (RFC 8881 section 2.10.6.1.2).
		e.w.forget(e.xid)

		b.refusals = 0
		b.tab[idx].busy, b.tab[idx].call = false, nil
		b.offerLocked(idx)

		return true
	}
}

// holdOvertakenLocked holds the recall op when the client's result for it,
// the first of rest, is NFS4ERR_DELAY or NFS4ERR_BAD_STATEID, to be sent
// again as a new call: a recall answered NFS4ERR_DELAY is not complete
// (RFC 8881 section 20.2.4), and with no referring calls named,
// NFS4ERR_BAD_STATEID is most often a recall that overtook the reply
// granting the delegation. Any other result counts as delivered. The caller
// holds the channel's mutex.
//
// decision: a recall is held once however often the client answers it so,
// matched by its stateid, and the channel holds at most one recall per slot,
// the slot count being the bound on a channel's calls; when full it drops
// the one held longest, in the order the client's answers arrived.
// Overturned if a re-send needs to know how many times a recall was
// answered so.
//
// ponytail: nothing sends a held recall again or drops it at its callback
// deadline yet; it stays until newer ones push it out. Overturned when the
// registry's sweep resends and expires held calls, which then takes them
// from here (Overtaken and the hold tests read the list as it stands).
func (b *BackChannel) holdOvertakenLocked(op cb.Argop, rest []cb.Resop) {
	if op.Op != cb.OpRecall || len(rest) == 0 || rest[0].Op != cb.OpRecall {
		return
	}

	if st := rest[0].Recall.Status; st != wire.NFS4ErrDelay && st != wire.NFS4ErrBadStateid {
		return
	}

	for _, r := range b.overtaken {
		if r.Stateid.Other == op.Recall.Stateid.Other {
			return
		}
	}

	b.overtaken = append(b.overtaken, op.Recall)
	if len(b.overtaken) > len(b.tab) {
		b.overtaken = slices.Delete(b.overtaken, 0, 1)
	}
}

// Conns is the number of connections bound to the channel.
//
// decision: it has no caller in production, as the registry's Conns has
// none: the close of a connection unbinds its back channels after its fore
// channels, so the tests of the NFS adapter that wait for a closed
// connection to leave a back channel can see it only here. Overturned if a
// metric reports the count.
func (b *BackChannel) Conns() int {
	b.mu.Lock()

	defer b.mu.Unlock()

	return len(b.conns)
}

// Overtaken is a copy of the recalls the channel holds to send again, in
// the order first held.
//
// decision: it has no caller in production until the re-send of a held
// recall exists, as Conns has none: the tests of the NFS adapter that a
// recall answered NFS4ERR_DELAY or NFS4ERR_BAD_STATEID is held can see it
// only here. Overturned when the re-send reads the recalls itself.
func (b *BackChannel) Overtaken() []cb.RecallArgs {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.Clone(b.overtaken)
}
