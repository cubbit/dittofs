package protocol

import (
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// BackChannel is one session's back channel on this node: how the client is
// called, the connections it is bound to, in the order bound, and the slot
// table of the calls it holds. The latest bound connection is the one
// called on.
type BackChannel struct {
	ID      SessionID
	Minor   uint32
	Program uint32
	Flavour uint32
	Cred    []byte
	Slots   uint32 // the callbacks in flight at once, at most maxBackSlots
	MaxOps  uint32 // the operations of one callback the client takes

	clk Clock // the sessions' clock: the 35 s callback deadline reads it

	mu sync.Mutex
	// cl is the client's own back-channel lock, taken by a bind before any
	// list of its own, so a closing connection's cleanup completes before
	// the client's next bind replaces it. A channel built outside the
	// sessions owns its own. The order of the locks is cl, the connection's
	// Bound.mu, mu, Bound.xmu, then the client's carried calls' carry.mu.
	// Bind and Unbind call Conn.Send with cl held, which is safe because
	// Conn.Send only queues the message on the connection's writer and never
	// waits for it (core/writer.go, put).
	cl     *sync.Mutex
	conns  []backPair
	tab    []backSlot
	free   chan int
	parked []int
	// target is the highest slot ID the client's last answer allows, and
	// refusals the RPC-level refusals with no answer between.
	target   uint32
	refusals uint
	// faulted is set once the client answers a CB_SEQUENCE with a session
	// error, saying it holds no such session or no such binding: the channel
	// stays silent from then on.
	faulted bool
	// wake is closed once no slot can come to a Send waiting for one, nil
	// while no Send waits.
	wake chan struct{}
	// ended is set by the session's end, after which nothing binds.
	ended bool
	// overtaken holds the recalls the client answered NFS4ERR_DELAY or
	// NFS4ERR_BAD_STATEID, each once, at most one per slot, oldest first.
	overtaken []heldRecall
	// refused holds the calls the client refused at the RPC level, which it
	// never ran, within their deadline, at most as many as the channel has
	// slots, oldest first, for the session's end to carry.
	refused []carriedCall
	// carry is the client's carried calls, which a freed slot sends first,
	// nil for a channel built outside the sessions.
	carry *carryList
	// stamp orders the client's binds across its sessions: the value binds
	// gave this channel's latest bind, 0 before any.
	stamp uint64
	// log gets what the channel handles on its own and no caller sees.
	log *slog.Logger
	// count gets the same events, for core to count.
	count func(core.Event)

	// afterFreeLen and beforeWait are set by tests only: the first runs in
	// takeLocked between its read of the free slots' count and its receive,
	// the second in open once a Send has registered to wait, before it
	// receives.
	afterFreeLen func()
	beforeWait   func()
}

// binds numbers every bind of this process, so of a client's back channels
// the one bound last is the one whose stamp is highest; a counter, not the
// clock, since two binds in one tick of a clock would tie.
var binds atomic.Uint64

// backPair is one connection bound to the back channel: the connection, the
// connection's own state (whose allocator draws the XIDs of the calls sent
// on it), and the release of the idle-timeout hold the pair holds on the
// connection from its bind to its unbind, nil for a connection the channel
// has no hold of (RFC 20 section 4.7).
type backPair struct {
	c   *core.Conn
	w   *Bound
	rel func()
}

// NewBackChannel builds the back channel of session id, called as program prog
// of minor version minor under flavour and cred, with slots slots, keeping the
// time of each call's first sending from clk, the sessions' clock. Its table
// holds one slot per slot granted up to the table's cap, each with its first
// sequence ID, and the free slots' channel them all, ready for a caller
// (RFC 21 section 3.1).
func NewBackChannel(
	id SessionID,
	minor, prog, flavour uint32,
	cred []byte,
	slots uint32,
	clk Clock,
) *BackChannel {
	n := int(min(slots, maxBackSlots))

	b := &BackChannel{
		ID:      id,
		Minor:   minor,
		Program: prog,
		Flavour: flavour,
		Cred:    cred,
		Slots:   slots,
		clk:     clk,
		cl:      new(sync.Mutex),
		tab:     make([]backSlot, n),
		free:    make(chan int, n),
		log:     quietLog,
		count:   func(core.Event) {},
	}

	for i := range b.tab {
		b.tab[i].seq = 1
		b.free <- i
	}

	if n > 0 {
		b.target = uint32(n - 1)
	}

	return b
}

// Bind makes c, whose connection state is w, the connection the channel's
// calls go on, moving it to the end when it was bound already. A list its
// connection's close already took binds nothing, since that connection's
// cleanup is not about to unbind what it serves, and neither does a channel
// whose session has ended, since its end released every connection already
// (RFC 20 section 3.2): both answer ErrBindClosed. A silent channel binds c
// and answers ErrChannelSilent, on which the handler skips Connect's
// registration, so the client's path stays down until a back channel is
// available, the session's SEQUENCE having the client destroy it (RFC 8881
// section 18.46.3).
//
// The client's back-channel lock comes first, which a closing connection's
// cleanup takes too, so a bind never lands on a pair being unbound: the
// cleanup completes, or the bind does and the cleanup then takes what it
// bound. A first binding of the pair takes the connection's idle-timeout
// hold and a re-binding takes no second one; the calls the channel holds
// from a connection that closed are dropped past their deadline and queued
// on c once the channel's mutex is released, under an XID w issues, so a
// new call can queue on c ahead of them, on another slot. A silent channel
// queues none: an answer to one would end its silence, so its held calls
// wait for the sweep, which carries them to the client's next live channel,
// or for the session's end.
//
// decision: under SP4_NONE whoever knows a session's ID can bind a
// connection to its back channel and so receive its recalls, since the
// owner is checked only under SP4_MACH_CRED. That leaks the recalled
// stateids and handles, and a recall no one answers costs the real holder
// its delegation at the deadline, but it grants no data: I/O under a
// delegation stateid is authorised afresh. Overturned if a deployment is
// seen relying on SP4_NONE sessions over a network where session IDs can
// be read, when the bind would check the session's principal whatever the
// state protection.
//
// decision: the client's back-channel lock Bind takes is held by a closing
// connection's cleanup across its ChannelDown, a service call, so a bind of
// that client waits for the mark and its own Connect then clears it; only
// that client's binds wait. Overturned if a bind is seen waiting on a slow
// ChannelDown in a profile.
func (b *BackChannel) Bind(c *core.Conn, w *Bound) error {
	b.cl.Lock()

	defer b.cl.Unlock()

	w.mu.Lock()

	if w.closed {
		w.mu.Unlock()

		return ErrBindClosed
	}

	b.mu.Lock()

	if b.ended {
		b.mu.Unlock()
		w.mu.Unlock()

		return ErrBindClosed
	}

	if i := slices.IndexFunc(b.conns, isPair(c)); i >= 0 {
		p := b.conns[i]
		b.conns = append(slices.Delete(b.conns, i, i+1), p)
	} else {
		b.conns = append(b.conns, backPair{c: c, w: w, rel: w.hold()})

		if !slices.Contains(w.backs, b) {
			w.backs = append(w.backs, b)
		}
	}

	b.stamp = binds.Add(1)

	held := b.retireHeldLocked()
	b.wakeLocked()

	p := b.conns[len(b.conns)-1]

	silent := b.silentLocked()

	var msgs [][]byte
	if !silent {
		msgs = b.resendLocked(held, p)
	}

	b.mu.Unlock()

	w.mu.Unlock()

	for _, m := range msgs {
		// The re-send is queued on the writer: its outcome is the
		// connection's own, whose close holds the call again.
		_ = p.c.Send(cbHead{}, &resources.Buf{B: m}, 0)
	}

	if silent {
		return ErrChannelSilent
	}

	return nil
}

// Unbind forgets c, keeping every call it carries held: its arguments, its
// slot and the slot's sequence ID unchanged, since a call the client may
// have read is never sent again as a fresh one. It reports whether no
// connection is left (RFC 8881 section 2.10.6.2). The pair's hold on the connection
// is released with no lock held, the calls past their deadline are dropped
// with their slot retired, and each call still held is queued on the
// connection bound last among those left once the channel's mutex is
// released, so a new call can queue there ahead of it, on another slot; on a
// silent channel none is queued, as Bind queues none there. It holds the
// client's back-channel lock throughout, as Bind does, so a bind of the
// client waits for it to complete.
//
// decision: a call goes on the connection bound last that is still live, so
// the client's latest bind wins on this node. Overturned if a client is seen
// expecting a callback on a connection other than its latest.
func (b *BackChannel) Unbind(c *core.Conn) (last bool) {
	b.cl.Lock()

	defer b.cl.Unlock()

	return b.unbindLocked(c)
}

// unbindLocked is Unbind with the client's back-channel lock held by the
// caller.
func (b *BackChannel) unbindLocked(c *core.Conn) (last bool) {
	b.mu.Lock()

	i := slices.IndexFunc(b.conns, isPair(c))

	var w *Bound

	var rel func()

	if i >= 0 {
		w, rel = b.conns[i].w, b.conns[i].rel
		b.conns = append(b.conns[:i], b.conns[i+1:]...)
	}

	for j := range b.tab {
		s := &b.tab[j]
		if s.busy && s.call != nil && s.call.c == c {
			// Held: no connection sends it and no reply routes to it, until
			// the re-send below or a bind sends it on a live connection.
			s.call.w.forget(s.call.xid)
			s.call.c, s.call.w, s.call.xid = nil, nil, 0
		}
	}

	held := b.retireHeldLocked()

	var msgs [][]byte

	var p backPair

	if len(b.conns) > 0 && !b.silentLocked() {
		p = b.conns[len(b.conns)-1]
		msgs = b.resendLocked(held, p)
	}

	last = len(b.conns) == 0

	b.wakeLocked()

	// The channel's own take on the connection's list of back channels ends
	// with its last pair there: one connection's close takes every pair.
	unlist := w != nil && !slices.ContainsFunc(b.conns, onBound(w))

	b.mu.Unlock()

	if rel != nil {
		rel()
	}

	if unlist {
		w.unlist(b)
	}

	for _, m := range msgs {
		// As a bind's re-send: the outcome is the connection's own.
		_ = p.c.Send(cbHead{}, &resources.Buf{B: m}, 0)
	}

	return last
}

// unbindAll is the session's end on its back channel: every connection is
// forgotten and its idle-timeout hold released, with no lock held, and no
// later Bind binds one, so a connection the ended session held closes at its
// idle deadline as any other. The calls held stay where they are, with no
// re-send.
func (b *BackChannel) unbindAll() {
	b.mu.Lock()

	b.ended = true
	gone := b.conns
	b.conns = nil

	b.wakeLocked()

	b.mu.Unlock()

	for _, p := range gone {
		p.w.unlist(b)

		if p.rel != nil {
			p.rel()
		}
	}
}

// unlist takes the channel out of the connection's own back-channel list,
// so the close of one the channel is not bound to unbinds it.
func (b *Bound) unlist(ch *BackChannel) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.backs = slices.DeleteFunc(b.backs, isBackChannel(ch))
}

// unboundBacks takes the back channels the connection is bound to, which its
// close unbinds: every one, leaving the list empty, so a bind landing after
// the close binds nothing (RFC 20 section 3.2).
func (b *Bound) unboundBacks() []*BackChannel {
	b.mu.Lock()

	defer b.mu.Unlock()

	gone := b.backs
	b.backs = nil

	return gone
}

// isBackChannel matches the channel ch, for slices.DeleteFunc.
func isBackChannel(ch *BackChannel) func(*BackChannel) bool {
	return func(x *BackChannel) bool {
		return x == ch
	}
}

// Bound is one connection's list of the sessions it is bound to, in the order
// bound, under its own mutex: the one place a close and a bind meet (RFC 21
// section 3.4's list). The zero value is an open, empty list.
type Bound struct {
	mu     sync.Mutex
	closed bool
	ids    []SessionID

	// keep takes the connection's idle-timeout hold, set where the node
	// builds its own connections: a zero list keeps none.
	keep func() func()

	// xmu holds the connection's callback XID allocator and its reply table
	// (the calls map): a leaf lock, taken by a back channel's sender under
	// the channel's mutex and by the reply router alone, never above either.
	xmu   sync.Mutex
	next  uint32
	calls map[uint32]*BackChannel

	// backs are the back channels bound on the connection, which its close
	// unbinds: a back-only bind puts no session in ids.
	backs []*BackChannel
}

// IDs is the sessions the connection is bound to, in the order bound.
func (b *Bound) IDs() []SessionID {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.Clone(b.ids)
}

// Has reports whether the connection is bound to the session id names.
func (b *Bound) Has(id SessionID) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.Contains(b.ids, id)
}

// drop takes id off the list.
func (b *Bound) drop(id SessionID) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.ids = slices.DeleteFunc(b.ids, isID(id))
}

// isPair matches the pair of the connection c, for slices.DeleteFunc and
// slices.ContainsFunc.
func isPair(c *core.Conn) func(backPair) bool {
	return func(p backPair) bool {
		return p.c == c
	}
}

// onBound matches every pair whose connection state is w.
func onBound(w *Bound) func(backPair) bool {
	return func(p backPair) bool {
		return p.w == w
	}
}
