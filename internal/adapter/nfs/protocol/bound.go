package protocol

import (
	"slices"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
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

	clk Clock // the sessions' clock: the 35 s callback deadline reads it

	mu sync.Mutex
	// cl is the client's own back-channel lock, taken by a bind before any
	// list of its own, so a closing connection's cleanup completes before
	// the client's next bind replaces it. A channel built outside the
	// sessions owns its own.
	cl     *sync.Mutex
	conns  []backPair
	tab    []backSlot
	free   chan int
	parked []int
	// target is the highest slot ID the client's last answer allows, and
	// refusals the RPC-level refusals with no answer between.
	target   uint32
	refusals uint
	// wake is closed once no slot can come to a Send waiting for one, nil
	// while no Send waits.
	wake chan struct{}
	// ended marks a channel whose session ended, which no later bind
	// reopens: the end unbound its connections and its calls wait for no
	// one (RFC 21 section 3.4).
	ended bool
}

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
// calls go on, moving it to the end when it was bound already, and reports
// whether it did: a list its connection's close already took binds nothing,
// since that connection's cleanup is not about to unbind what it serves
// (RFC 21 section 3.4).
func (b *BackChannel) Bind(c *core.Conn, w *Bound) bool {
	b.cl.Lock()

	defer b.cl.Unlock()

	w.mu.Lock()

	defer w.mu.Unlock()

	if w.closed {
		return false
	}

	b.mu.Lock()

	defer b.mu.Unlock()

	b.conns = append(slices.DeleteFunc(b.conns, isPair(c)), backPair{c: c, w: w})

	if !slices.Contains(w.backs, b) {
		w.backs = append(w.backs, b)
	}

	return true
}

// Unbind forgets c, keeping every call it carries held: its arguments, its
// slot and the slot's sequence ID unchanged, since a call the client may
// have read is never sent again as a fresh one, and it reports whether no
// connection is left (RFC 21 section 3.4). The held call goes on to the
// channel its next bind sends it on.
func (b *BackChannel) Unbind(c *core.Conn) (last bool) {
	b.mu.Lock()

	i := slices.IndexFunc(b.conns, isPair(c))

	var w *Bound

	if i >= 0 {
		w = b.conns[i].w
		b.conns = append(b.conns[:i], b.conns[i+1:]...)
	}

	for j := range b.tab {
		s := &b.tab[j]
		if s.busy && s.call != nil && s.call.c == c {
			// Held: no connection sends it and no reply routes to it, until
			// a bind sends it on the connection that came.
			s.call.c, s.call.w, s.call.xid = nil, nil, 0
		}
	}

	last = len(b.conns) == 0

	b.mu.Unlock()

	if w != nil {
		w.unlist(b)
	}

	return last
}

// unlist takes the channel out of the connection's own back-channel list,
// so the close of one the channel is not bound to unbinds it.
func (b *Bound) unlist(ch *BackChannel) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.backs = slices.DeleteFunc(b.backs, isBackChannel(ch))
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
//
// decision: the back channels' Unbind is not called when a connection ends,
// which the code that serves a back channel's connection adds. Overturned by
// that code.
type Bound struct {
	mu     sync.Mutex
	closed bool
	ids    []SessionID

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
