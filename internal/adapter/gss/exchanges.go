package gss

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Key is the protocol's handle for an exchange, which the server gives it: an
// RPCSEC_GSS context handle, or the ID of the SMB session it sets up, not the 0
// the client's first request carries.
type Key string

// ErrNoExchange is a leg that finds no exchange waiting for it: none was
// started under its key, it was removed, or its last leg is still running.
// It is a logon failure, as every error of an exchange but
// ErrTooManyExchanges is.
var ErrNoExchange = fmt.Errorf("%w: gss: no exchange in progress", vfs.ErrLogonFailure)

// ErrTooManyExchanges is an exchange there is no room to hold: the count is
// full, or the connection-state budget, or the client address's part of it,
// refused what it keeps. It is no logon
// failure, so a protocol can answer that it is short of resources.
var ErrTooManyExchanges = errors.New("gss: too many exchanges in progress")

// exchangeCost is what holding an exchange takes beside what its mechanism
// keeps: its entry, its timer and its place in the table, rounded up.
const exchangeCost = 512

// Exchanges runs the exchanges of one protocol's sign-ins, each keyed by
// the protocol's handle for it. NewExchanges makes one that holds none
// between legs, and NewHeldExchanges one that does.
type Exchanges struct {
	max     int
	wait    time.Duration
	budget  *resources.Budget
	client  netip.Addr // what budget is charged for
	expired func(Key)

	mu      sync.Mutex
	held    map[Key]*exchange // waiting for a leg or running one; nil when none is ever held
	counted int               // of held, those counted against max
	waits   uint64            // begun so far, which numbers each one
	closed  bool
}

// exchange is one exchange in progress. Its mechanism is touched only by the
// leg that is running, the rest under its Exchanges' mutex.
type exchange struct {
	key     Key
	mech    Mechanism
	counted bool
	waiting uint64      // the number of the wait it is in; 0 while a leg runs
	timer   *time.Timer // the last wait's, nil before the first
	charged int64       // what charges add up to
	charges []resources.Reservation
}

// NewExchanges is an Exchanges that holds no exchange: one completes in its
// first leg or is refused, so concurrent sign-ins may share a key.
func NewExchanges() *Exchanges { return &Exchanges{} }

// NewHeldExchanges is an Exchanges that holds each exchange between its legs
// for at most wait, up to max at once beside those of StepEstablished, each
// charged to b for client, the address of the connection that carries them.
// expired is told the key of each one whose wait ran out, once it is removed. Its
// owner closes it.
func NewHeldExchanges(max int, wait time.Duration, b *resources.Budget, client netip.Addr, expired func(Key)) *Exchanges {
	return &Exchanges{max: max, wait: wait, budget: b, client: client, expired: expired, held: map[Key]*exchange{}}
}

// Step runs one leg under key on the peer's token in. It continues the
// exchange waiting under key; with none it starts one on the mechanism
// newMech makes, or with a nil newMech is ErrNoExchange.
//
// A leg that is not the last answers the mechanism's token and a nil Context,
// and the exchange is held for the next one. With no room for it, it is
// ErrTooManyExchanges and nothing is kept: a full count before its mechanism is
// made, a full budget once the leg has run, a first or a later one. The last
// answers the mechanism's token and its Context, and nothing is kept. A
// mechanism's error comes back as it is, and nothing is kept either. With
// NewExchanges the first leg is the last or is refused.
//
// decision: a leg that arrives while another runs under its key is refused,
// not queued. The two sides of an exchange take turns, so it answers no token
// this side sent, and queued it would hold its request for as long as the
// other's sign-in takes. Overturned if a client is shown to send one.
func (x *Exchanges) Step(ctx context.Context, key Key, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error) {
	return x.step(ctx, key, newMech, in, true)
}

// StepEstablished is Step for a session that is already set up, one
// re-authenticating or binding to this connection. Its exchange is held and
// timed out as any other but is outside the count, so a connection with its
// count full still re-authenticates its sessions, each at most once at a time.
// An exchange's legs all go through the one it started with.
func (x *Exchanges) StepEstablished(ctx context.Context, key Key, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error) {
	return x.step(ctx, key, newMech, in, false)
}

// Drop removes the exchange under key, if there is one. A leg of it that is
// running ends in ErrNoExchange, with no Context, whatever its mechanism
// answers.
func (x *Exchanges) Drop(key Key) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := x.held[key]; e != nil {
		x.removeLocked(e)
	}
}

// Close removes every exchange, as Drop does, and has every later Step
// refused with ErrNoExchange. It changes nothing for an Exchanges that holds
// none, NewExchanges's.
func (x *Exchanges) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.closed = true
	for _, e := range x.held {
		x.removeLocked(e)
	}
}

func (x *Exchanges) step(ctx context.Context, key Key, newMech func() Mechanism, in []byte, counted bool) (out []byte, done *Context, err error) {
	if x.held == nil {
		return oneLeg(ctx, newMech, in)
	}
	e, err := x.begin(key, newMech != nil, counted)
	if err != nil {
		return nil, nil, err
	}
	waits := false
	// Deferred, so that a mechanism that panics leaves nothing held.
	defer func() {
		if !waits {
			x.remove(e)
		}
	}()
	if e.mech == nil {
		e.mech = newMech()
	}
	out, ok, err := e.mech.Step(ctx, in)
	if err == nil && !ok {
		if err := x.hold(e); err != nil {
			return nil, nil, err
		}
		waits = true
		return out, nil, nil
	}
	if !x.remove(e) {
		return nil, nil, ErrNoExchange
	}
	if err != nil {
		return nil, nil, err
	}
	return out, e.mech.Context(), nil
}

// oneLeg runs the only leg of an exchange that is never held.
func oneLeg(ctx context.Context, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error) {
	if newMech == nil {
		return nil, nil, ErrNoExchange
	}
	m := newMech()
	out, ok, err := m.Step(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%w: gss: a mechanism that takes a second leg", vfs.ErrLogonFailure)
	}
	return out, m.Context(), nil
}

// begin is the exchange under key with a leg running, a new one with no
// mechanism yet when there is none and start allows it.
func (x *Exchanges) begin(key Key, start, counted bool) (*exchange, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	e := x.held[key]
	switch {
	case x.closed, e == nil && !start, e != nil && e.waiting == 0:
		return nil, ErrNoExchange
	case e != nil:
		e.timer.Stop()
	case counted && x.counted == x.max:
		return nil, ErrTooManyExchanges
	default:
		e = &exchange{key: key, counted: counted}
		x.held[key] = e
		if counted {
			x.counted++
		}
	}
	e.waiting = 0
	return e, nil
}

// hold ends e's running leg and has it wait for the next, charged what its
// mechanism keeps now. It reserves only what the leg added and never gives a
// charge back while e lasts: the budget is every connection's, and one with no
// room left would hand the bytes to another before this one took them again.
//
// ponytail: each waiting exchange has a timer of its own: at most max of
// them, and one more for each session re-authenticating or binding. One timer
// for the whole table replaces them if a profile shows them.
func (x *Exchanges) hold(e *exchange) error {
	keeps := exchangeCost + e.mech.Size()
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.held[e.key] != e {
		return ErrNoExchange
	}
	if more := keeps - e.charged; more > 0 {
		c, err := x.budget.ReserveFor(x.client, more)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTooManyExchanges, err)
		}
		e.charges, e.charged = append(e.charges, c), keeps
	}
	x.waits++
	e.waiting = x.waits
	// The timer holds the key and the number, not e: the runtime may keep a
	// stopped timer for a while, and with it all that its function holds.
	key, n := e.key, e.waiting
	e.timer = time.AfterFunc(x.wait, func() { x.expire(key, n) })
	return nil
}

// expire removes the exchange under key if it is still in wait n. The timer of
// a wait that has ended may fire all the same, having lost the race to its
// Stop, and by then another exchange may be held under the key.
func (x *Exchanges) expire(key Key, n uint64) {
	x.mu.Lock()
	e := x.held[key]
	over := e != nil && e.waiting == n
	if over {
		x.removeLocked(e)
	}
	x.mu.Unlock()
	if over {
		x.expired(key)
	}
}

func (x *Exchanges) remove(e *exchange) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.removeLocked(e)
}

// removeLocked frees e's place and its charge, and reports whether it still
// held them: a second call changes nothing, even once another exchange is
// held under e's key.
func (x *Exchanges) removeLocked(e *exchange) bool {
	if x.held[e.key] != e {
		return false
	}
	delete(x.held, e.key)
	if e.counted {
		x.counted--
	}
	if e.timer != nil {
		e.timer.Stop()
	}
	for i := range e.charges {
		e.charges[i].Release()
	}
	return true
}
