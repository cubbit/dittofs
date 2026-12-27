package protocol

import (
	"context"
	"errors"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// errMessageID is a request whose message ID the connection did not grant or
// has received before. It is not answered and the connection closes (MS-SMB2
// 3.3.5.2.3, RFC 22 §4.1).
var errMessageID = errors.New("smb: a message ID outside the connection's window")

// creditTarget is the most credits a client holds and is still owed (RFC 22
// §3.3). The one past it that keeps a client's balance at one is never needed:
// a reply that withholds leaves the client a credit, so at most 511 are owed,
// and one that holds none can be granted one.
//
// ponytail: one target for every connection, no setting. Adapt it to the
// node's memory when idle connections exhaust a node.
const creditTarget = 512

// windowSpan is the most message IDs a window spans, from the lowest not yet
// received to the highest granted. A client that leaves one unused while it
// goes on with later ones is granted no more once the window is this wide, as
// MS-SMB2 3.3.1.1 allows, and holds the one it left.
const windowSpan = 2 * creditTarget

const wordBits = 64 // the IDs one word of credits.used has a bit for

// credits is what one connection's client may send: the message IDs granted
// and not received, one credit each (MS-SMB2 3.3.1.1, 3.3.1.2). The zero value
// is a connection just accepted, whose client holds one, ID 0.
type credits struct {
	mu   sync.Mutex
	low  uint64 // the lowest ID not received
	last uint64 // the highest ID granted: low-1 where every one was received
	// used has a bit, at the ID modulo windowSpan, for each ID past low that
	// was received, and spent counts them.
	used  [windowSpan / wordBits]uint64
	spent uint64
	owed  uint64 // withheld by interim replies, for their final ones to grant
}

// bit is where used says id was received.
func (c *credits) bit(id uint64) (word *uint64, mask uint64) {
	return &c.used[id%windowSpan/wordBits], 1 << (id % wordBits)
}

// span is how many IDs the window spans, and held how many of them were not
// received: the credits the client holds. The caller has mu.
func (c *credits) span() (span, held uint64) {
	span = c.last + 1 - c.low
	return span, span - c.spent
}

// take receives a request that spends charge credits, whose IDs are the
// charge from id on, and reports whether each was granted and not received
// before. Where one was not, it takes none.
func (c *credits) take(id uint64, charge uint16) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id < c.low || id > c.last || uint64(charge) > c.last+1-id {
		return false
	}
	end := id + uint64(charge)
	for i := id; i < end; i++ {
		if w, m := c.bit(i); *w&m != 0 {
			return false
		}
	}
	for i := id; i < end; i++ {
		w, m := c.bit(i)
		*w |= m
	}
	c.spent += uint64(charge)
	for ; c.low <= c.last; c.low++ {
		w, m := c.bit(c.low)
		if *w&m == 0 {
			break
		}
		*w &^= m
		c.spent--
	}
	return true
}

// room is the credits a client that asks for ask can be given: what it asks,
// at least 1, up to the target and the window's span, both counting what is
// owed (RFC 22 §3.3, MS-SMB2 3.3.1.2). none says it holds none, and n is then
// 1 at least. The caller has mu.
func (c *credits) room(ask uint16) (n uint16, none bool) {
	span, held := c.span()
	left := min(creditTarget-held-c.owed, windowSpan-span-c.owed)
	return uint16(min(uint64(max(ask, 1)), left)), held == 0 //nolint:gosec // at most the larger of ask and 1
}

// grant is the credits a synchronous reply, or an interim that withholds none,
// gives a client that asks for ask.
func (c *credits) grant(ask uint16) uint16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, _ := c.room(ask)
	c.last += uint64(n)
	return n
}

// withhold is grant for an interim that withholds its request's credits: now
// is what it gives, 1 to a client that holds none and otherwise 0, and owed is
// the rest, for settle.
func (c *credits) withhold(ask uint16) (now, owed uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, none := c.room(ask)
	if none {
		now = 1
	}
	owed = n - now
	c.last += uint64(now)
	c.owed += uint64(owed)
	return now, owed
}

// settle grants what withhold owed, in the request's final reply.
func (c *credits) settle(owed uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.owed -= uint64(owed)
	c.last += uint64(owed)
}

// charge is the credits the request spends: its CreditCharge, and 1 where that
// is 0 or no dialect is chosen yet, since only a dialect from 2.1 on has
// requests of more (MS-SMB2 3.3.5.2.3).
func (v *header) charge() uint16 {
	if v.conn.dialect() == 0 {
		return 1
	}
	return max(v.h.CreditCharge(), 1)
}

// flow is SMB's core.FlowControl: a place for each credit of the target. The
// window bounds what a client may send, flow what is in flight: a client that
// is granted more with each reply can send past the places while its earlier
// requests run, and the reader then waits for one of them to end.
type flow chan struct{}

func newFlow() flow { return make(flow, creditTarget) }

// Admit takes a place, waiting within ctx for one to free; under a ctx already
// ended it tries once. Its release frees the place, and is called once.
func (f flow) Admit(ctx context.Context, _ core.Header) (release func(), err error) {
	select {
	case f <- struct{}{}:
	default:
		select {
		case f <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() { <-f }, nil
}

// InFlight is the requests admitted and not released, and the credit target.
func (f flow) InFlight() (n, limit int) { return len(f), cap(f) }
