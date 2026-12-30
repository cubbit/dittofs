// Package resources holds the node's memory budgets and the pooled buffers
// drawn from them. It is a leaf: it imports only the standard library
// and the metrics registry, and every component that charges memory imports
// it, never the reverse.
//
// Nothing here has a lifecycle: NewBudget, NewWaitBudget, NewConnLimit and
// NewBufPool start no goroutine and open nothing, and there is no Start or
// Close.
//
// ponytail: RFC 24's Detect, Split, ShareCap, Reclaim and §4.1's turns are
// absent. ShareCap, Reclaim and the turns each land with their first caller;
// Detect and SplitFor replace the fixed figures the node builds its budgets
// at.
package resources

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// underflow is a count's rule at a release past zero (RFC 24 section 2.7):
// the count's owner clamps it under its own mutex, then the rule panics in a
// test binary or, outside one, logs once. A budget's count and the connection
// count each hold one.
type underflow struct {
	name   string       // the count's, in the panic and the record
	panics bool         // a release past zero panics: set in a test binary, read once at construction
	log    *slog.Logger // where a clamp or a refused address is logged; nil is slog's default

	pastZero bool // a release past zero was already logged, under the owner's mutex
}

func newUnderflow(name string) underflow {
	return underflow{name: name, panics: testing.Testing()}
}

// pastLocked records a release past zero, under the owner's mutex, and
// reports whether it is the first on this count.
func (u *underflow) pastLocked() (first bool) {
	first = !u.pastZero
	u.pastZero = true
	return first
}

// count is the bytes reserved from one budget of either kind, under its one
// mutex.
type count struct {
	underflow
	ceiling int64

	mu       sync.Mutex
	reserved int64
}

func newCount(name string, ceiling int64) count {
	return count{underflow: newUnderflow(name), ceiling: ceiling}
}

func (c *count) read() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reserved
}

// lowerLocked takes n bytes off the count. It reports whether they would have
// taken it below zero, and whether that is the first time on this budget.
//
// decision: a count that would go below zero is clamped to zero before
// anything else happens, so a test that recovers the panic, and production
// after the clamp, both read zero. A second Release through one Reservation
// never gets here, since Release zeroes it; a copy released twice does, and
// only once the count would go negative. Withdraw the clamp if a budget is
// ever allowed to run a debt.
func (c *count) lowerLocked(n int64) (past, first bool) {
	c.reserved -= n
	if c.reserved >= 0 {
		return false, false
	}
	c.reserved = 0
	return true, c.pastLocked()
}

// negative refuses a charge below zero, which would lower the count with no
// trace.
func negative(c *count, n int64) error {
	return fmt.Errorf("resources: reserve %d bytes from %s: a charge cannot be negative", n, c.name)
}

// reportPastZero is called with the owner's mutex released, so the count
// stays usable after the panic.
func (u *underflow) reportPastZero(first bool) {
	if u.panics {
		panic(fmt.Sprintf("resources: release past zero on %s", u.name))
	}
	// ponytail: one Error record per count stands in for the count of releases
	// past zero RFC 24 §2.7 asks for, since neither a budget nor the connection
	// count is given a registry; the counter replaces it when they can reach one.
	if first {
		u.logger().Error("resources: release past zero, count clamped", "pool", u.name)
	}
}

func (u *underflow) logger() *slog.Logger {
	if u.log == nil {
		return slog.Default()
	}
	return u.log
}

// Budget is a counter of bytes reserved that refuses at its ceiling: the
// connection-state and hold budgets, and what parked requests keep of the reply
// pool.
type Budget struct {
	c     count
	addrs map[netip.Addr]share // what ReserveFor charged, under c's mutex
}

// addressShare is the part of a Budget's ceiling one address may hold: one in
// addressShare, a quarter (RFC 24 sections 3.3 and 4.5).
const addressShare = 4

// lineEvery is how often one address's refusals are logged at most (RFC 25
// section 5.2).
const lineEvery = time.Minute

// share is one address's part of a Budget.
type share struct {
	held     int64
	logged   time.Time // when a refusal was last logged; zero for never
	unlogged int64     // the refusals since
}

// NewBudget builds a refusing budget of ceiling bytes.
func NewBudget(name string, ceiling int64) *Budget {
	return &Budget{c: newCount(name, ceiling), addrs: map[netip.Addr]share{}}
}

// LogTo has the budget log to l, where slog's default is what it logs to
// otherwise. It is called once, before the budget is used and never on one in
// use, since the budget reads its logger without a lock.
func (b *Budget) LogTo(l *slog.Logger) { b.c.log = l }

// Reserve charges n bytes, or refuses at once past the ceiling. It decides
// from the count alone and never waits.
func (b *Budget) Reserve(n int64) (Reservation, error) {
	c := &b.c
	if n < 0 {
		return Reservation{}, negative(c, n)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := b.fullLocked(n); err != nil {
		return Reservation{}, err
	}
	c.reserved += n
	return Reservation{b: b, n: n}, nil
}

// fullLocked is the refusal of n bytes past the ceiling, nil where they fit.
func (b *Budget) fullLocked(n int64) error {
	if c := &b.c; n > c.ceiling-c.reserved {
		return fmt.Errorf("resources: reserve %d bytes from %s: %d of %d reserved", n, c.name, c.reserved, c.ceiling)
	}
	return nil
}

// ReserveFor is Reserve for what addr holds: it also refuses, with
// ErrAddrQuarter, what would take addr's charges past a quarter of the ceiling
// (RFC 24 sections 3.3 and 4.5), and logs that, naming addr, at most once a
// minute for each address. For the zero Addr, a connection that has none, it is
// Reserve.
//
// decision: addr counts whole, as in ConnLimit.Take, so a host with several
// IPv6 addresses has a quarter for each. Overturned with Take's.
func (b *Budget) ReserveFor(addr netip.Addr, n int64) (Reservation, error) {
	c := &b.c
	if n < 0 || !addr.IsValid() {
		return b.Reserve(n)
	}
	c.mu.Lock()
	if err := b.fullLocked(n); err != nil {
		c.mu.Unlock()
		return Reservation{}, err
	}
	s, most := b.addrs[addr], c.ceiling/addressShare
	if n > most-s.held {
		logs, unlogged := b.refuseLocked(addr, s, time.Now())
		c.mu.Unlock()
		err := fmt.Errorf("resources: reserve %d bytes from %s: %d of an address's %d reserved: %w", n, c.name, s.held, most, ErrAddrQuarter)
		if logs {
			c.logger().Warn("resources: refused an address more of the pool",
				"pool", c.name, "client", addr.String(), "error", err, "suppressed", unlogged)
		}
		return Reservation{}, err
	}
	s.held += n
	b.addrs[addr] = s
	c.reserved += n
	c.mu.Unlock()
	return Reservation{b: b, key: addr, n: n}, nil
}

// Left is what ReserveFor would still charge for addr now: the rest of its
// quarter, or of the ceiling where that is less. For the zero Addr it is the
// rest of the ceiling.
func (b *Budget) Left(addr netip.Addr) int64 {
	c := &b.c
	c.mu.Lock()
	defer c.mu.Unlock()
	left := c.ceiling - c.reserved
	if addr.IsValid() {
		left = min(left, c.ceiling/addressShare-b.addrs[addr].held)
	}
	return left
}

// refuseLocked counts one refusal of addr, whose share is s, at now. It reports
// whether to log it, and how many before it were not. It forgets the addresses
// that hold nothing a minute after their line, with the refusals not told of, so
// that addrs does not grow with every address ever refused.
func (b *Budget) refuseLocked(addr netip.Addr, s share, now time.Time) (logs bool, unlogged int64) {
	if !s.logged.IsZero() && now.Sub(s.logged) < lineEvery {
		s.unlogged++
		b.addrs[addr] = s
		return false, 0
	}
	maps.DeleteFunc(b.addrs, func(_ netip.Addr, o share) bool { return o.held == 0 && now.Sub(o.logged) >= lineEvery })
	unlogged, s.logged, s.unlogged = s.unlogged, now, 0
	b.addrs[addr] = s
	return true, unlogged
}

// Reserved is the bytes reserved now, for gauges and the leak check.
func (b *Budget) Reserved() int64 {
	return b.c.read()
}

// release returns n bytes, charged for addr where it is not the zero Addr.
func (b *Budget) release(addr netip.Addr, n int64) {
	var past, first bool
	c := &b.c
	c.mu.Lock()
	if addr.IsValid() {
		s := b.addrs[addr]
		if n > s.held {
			// A copy released twice: what addr does not hold is other charges'
			// bytes, which stay counted.
			past, first, n = true, c.pastLocked(), s.held
		}
		if s.held -= n; s == (share{}) {
			delete(b.addrs, addr)
		} else {
			b.addrs[addr] = s
		}
	}
	if p, f := c.lowerLocked(n); p {
		past, first = p, f
	}
	c.mu.Unlock()
	if past {
		c.reportPastZero(first)
	}
}

// ErrTooLarge is what a WaitBudget's Reserve, and so a BufPool's Get, wraps
// when it refuses at once, under any ctx, a charge past the ceiling. It
// matches no context error, so a caller tells it from a wait's end.
var ErrTooLarge = errors.New("resources: charge past the ceiling")

// WaitBudget is a counter of bytes reserved that waits at its ceiling: the
// receive and reply budgets.
//
// ponytail: waiters are granted in arrival order from one queue, and nothing
// passes the head, so a large reservation is not starved by small ones but
// one busy address can take the whole budget while the others wait their
// place. RFC 24 §4.1's turns per key replace the queue before an adapter
// serves clients it does not trust on a WaitBudget; the key is already in
// Reserve's signature and in the Reservation, so no caller changes.
//
// ponytail: one mutex over the count and the queue; take the fast path as one
// atomic step with no waiter when a profile shows the lock limiting the
// request rate.
type WaitBudget struct {
	c       count
	waiters list.List // of *waiter, oldest first
}

// waiter is one Reserve that did not fit. ready is closed, under the mutex,
// by the release that charged its bytes.
type waiter struct {
	n     int64
	ready chan struct{}
}

// NewWaitBudget builds a waiting budget of ceiling bytes.
func NewWaitBudget(name string, ceiling int64) *WaitBudget {
	return &WaitBudget{c: newCount(name, ceiling)}
}

// Reserve charges n bytes for key. When they do not fit under the ceiling, or
// another Reserve is already waiting, it waits its place within ctx, holding
// nothing. Under a ctx already past its deadline or cancelled it tries once:
// it takes the charge when it fits and no waiter is ahead of it, and
// otherwise refuses at once.
func (b *WaitBudget) Reserve(ctx context.Context, key netip.Addr, n int64) (Reservation, error) {
	c := &b.c
	if n < 0 {
		return Reservation{}, negative(c, n)
	}
	// decision: a charge that can never fit is refused at once, under any ctx,
	// with an error that matches no context error: waiting could not grant it,
	// it would hold every waiter behind it, and the caller must read it as a
	// fault of configuration, not as a delay to retry. Withdraw it if a caller
	// is found that must queue a charge larger than its budget.
	if n > c.ceiling {
		return Reservation{}, fmt.Errorf("resources: reserve %d bytes from %s, whose ceiling is %d: %w", n, c.name, c.ceiling, ErrTooLarge)
	}

	c.mu.Lock()
	if b.chargeLocked(n) {
		c.mu.Unlock()
		return Reservation{w: b, key: key, n: n}, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return Reservation{}, fmt.Errorf("resources: reserve %d bytes from %s: %w", n, c.name, err)
	}
	w := &waiter{n: n, ready: make(chan struct{})}
	elem := b.waiters.PushBack(w)
	c.mu.Unlock()

	select {
	case <-w.ready:
		return Reservation{w: b, key: key, n: n}, nil
	case <-ctx.Done():
	}

	c.mu.Lock()
	var past, first bool
	select {
	case <-w.ready:
		// A release granted it before the lock was taken: the bytes go back,
		// which may be the room the next waiter needs.
		past, first = b.releaseLocked(n)
	default:
		// If it was the head, those it held back may fit now.
		b.waiters.Remove(elem)
		b.grantLocked()
	}
	c.mu.Unlock()
	if past {
		c.reportPastZero(first)
	}
	return Reservation{}, fmt.Errorf("resources: reserve %d bytes from %s: %w", n, c.name, ctx.Err())
}

// try charges n bytes for key only when they fit and no waiter is ahead of
// them, and otherwise returns false at once, allocating nothing.
func (b *WaitBudget) try(key netip.Addr, n int64) (Reservation, bool) {
	c := &b.c
	c.mu.Lock()
	ok := b.chargeLocked(n)
	c.mu.Unlock()
	if !ok {
		return Reservation{}, false
	}
	return Reservation{w: b, key: key, n: n}, true
}

// chargeLocked charges n bytes when they fit under the ceiling and no waiter
// is ahead of them: Reserve's path that does not wait, and try's.
func (b *WaitBudget) chargeLocked(n int64) bool {
	c := &b.c
	if b.waiters.Len() > 0 || n > c.ceiling-c.reserved {
		return false
	}
	c.reserved += n
	return true
}

// grantLocked charges each waiter from the head while the head's bytes fit,
// on the calling goroutine, and stops at the first that does not.
func (b *WaitBudget) grantLocked() {
	c := &b.c
	for e := b.waiters.Front(); e != nil; e = b.waiters.Front() {
		w := e.Value.(*waiter)
		if w.n > c.ceiling-c.reserved {
			return
		}
		c.reserved += w.n
		b.waiters.Remove(e)
		close(w.ready)
	}
}

// Reserved is the bytes reserved now, for gauges and the leak check.
func (b *WaitBudget) Reserved() int64 {
	return b.c.read()
}

// ceiling is the most the budget reserves at once, and so the largest charge
// Reserve can grant.
func (b *WaitBudget) ceiling() int64 {
	return b.c.ceiling
}

func (b *WaitBudget) release(n int64) {
	c := &b.c
	c.mu.Lock()
	past, first := b.releaseLocked(n)
	c.mu.Unlock()
	if past {
		c.reportPastZero(first)
	}
}

// releaseLocked lowers the count by n and grants each waiter that then fits,
// under the mutex. Release and a cancelled waiter giving back its grant both
// call it, so the two stay one code.
func (b *WaitBudget) releaseLocked(n int64) (past, first bool) {
	past, first = b.c.lowerLocked(n)
	b.grantLocked()
	return past, first
}

// Reservation is bytes charged to one budget of either kind, for one key on
// a WaitBudget, and for one address on a Budget where ReserveFor took it. It is
// a value, moved and never copied, so a grant that does not wait allocates
// nothing.
type Reservation struct {
	b *Budget
	w *WaitBudget
	// ponytail: a WaitBudget keeps no count per key, since nothing reads one;
	// RFC 24 §4.1's cap adds the count when the turns land.
	key netip.Addr
	n   int64
}

// Release returns the reservation's bytes to its budget, granting on a
// WaitBudget every waiter they make room for before it returns, and zeroes
// the Reservation, so a second Release does nothing.
func (r *Reservation) Release() {
	was := *r
	*r = Reservation{}
	switch {
	case was.b != nil:
		was.b.release(was.key, was.n)
	case was.w != nil:
		was.w.release(was.n)
	}
}

// Shrink lowers the reservation to n bytes and returns the rest to its
// budget, and to the count of the address it was charged for, as Release does;
// an n at or above what it holds changes nothing, and a negative n is taken as
// zero, so a Shrink never grows it.
func (r *Reservation) Shrink(n int64) {
	n = max(n, 0)
	if n >= r.n {
		return
	}
	d := r.n - n
	r.n = n
	switch {
	case r.b != nil:
		r.b.release(r.key, d)
	case r.w != nil:
		r.w.release(d)
	}
}

// Merge moves o's bytes into r, which then returns them, so what grows in many
// small steps keeps one reservation. o is of r's budget and key; Merge panics
// otherwise. A zero r takes o whole.
func (r *Reservation) Merge(o *Reservation) {
	if *r == (Reservation{}) {
		*r = *o
	} else {
		if o.b != r.b || o.w != r.w || o.key != r.key {
			panic("resources: Merge of reservations of another budget or key")
		}
		r.n += o.n
	}
	*o = Reservation{}
}

// Budgets is what an adapter is handed (RFC 20 section 3.4): the four budgets
// on the request path, and the node's connection count.
type Budgets struct {
	Receive, Reply   *WaitBudget
	Connection, Hold *Budget
	Conns            *ConnLimit // section 4.4: one count per node, shared by every adapter
}

// ConnLimit counts a node's open connections against connection_limit and
// each address's quarter of it (RFC 24 section 4.4), across every adapter. It
// counts connections, not bytes: their memory is the connection-state
// budget's.
type ConnLimit struct {
	under underflow // named conns, as the zero check names the count (RFC 24 section 2.7)

	mu    sync.Mutex
	limit int
	open  int                // the node's connections open now
	addrs map[netip.Addr]int // one address's connections open now, its entry dropped at zero
}

// quarter is the most connections one address may hold of l's limit now: a
// quarter of it, rounded down and at least one (RFC 24 section 4.4).
func (l *ConnLimit) quarter() int { return max(l.limit/4, 1) }

// NewConnLimit builds a count of limit connections for the node, its
// addresses each held to a quarter of it.
func NewConnLimit(limit int) *ConnLimit {
	return &ConnLimit{under: newUnderflow("conns"), limit: limit, addrs: map[netip.Addr]int{}}
}

// Take counts one connection from addr at accept, or refuses at once:
// ErrConnLimit at the limit, ErrConnQuarter at addr's quarter. The node's
// limit is read before the address's quarter, the order RFC 24 section 4.4
// names them in, which decides the reason a socket both bounds would count
// its close under.
//
// decision: the addrs key is the address whole, so one host can fill the
// node's limit through four source addresses of one IPv6 /64: the line does
// not narrow to a /128 until RFC 24 grows that keying for it.
func (l *ConnLimit) Take(addr netip.Addr) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open >= l.limit {
		return ErrConnLimit
	}
	if l.addrs[addr] >= l.quarter() {
		return ErrConnQuarter
	}
	l.open++
	l.addrs[addr]++
	return nil
}

// Release returns one connection of addr, at the connection's teardown, its
// address's entry dropped at zero. A Release for an address holding no
// connection is a release past zero: it changes no count, and panics in a
// test binary or, outside one, logs once at Error (RFC 24 section 2.7).
//
// decision: past zero is read on the address's count. Every connection the
// node counts is counted under its address, so the node's count never goes
// below zero, and a Release for an address holding none leaves it alone
// rather than lower it for another address's connection, whose leak the zero
// check would then miss. Withdraw it if Take ever counts a connection under
// no address.
func (l *ConnLimit) Release(addr netip.Addr) {
	l.mu.Lock()
	switch held := l.addrs[addr]; held {
	case 0:
		first := l.under.pastLocked()
		l.mu.Unlock()
		l.under.reportPastZero(first)
		return
	case 1:
		delete(l.addrs, addr)
	default:
		l.addrs[addr] = held - 1
	}
	l.open--
	l.mu.Unlock()
}

// InUse is how many connections l counts now, which the node's zero check
// reads once its adapters have stopped (RFC 24 section 2.7).
func (l *ConnLimit) InUse() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open
}

// Limit is the connection_limit l counts against now: NewConnLimit's, or the
// last SetLimit's.
func (l *ConnLimit) Limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// SetLimit applies a changed connection_limit to connections accepted
// afterwards; those open stay. An address's quarter is limit / 4, at least 1.
// It changes nothing else: the connections open stay counted, per address
// too, so a Take after it tells the new limit from the count as it was.
func (l *ConnLimit) SetLimit(limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
}

var (
	// ErrConnLimit is what Take refuses a connection at the node's
	// connection_limit with.
	ErrConnLimit = errors.New("resources: at the connection limit")
	// ErrConnQuarter is what Take refuses a connection from an address
	// already holding a quarter of the limit with.
	ErrConnQuarter = errors.New("resources: address at its quarter of the connection limit")
	// ErrAddrQuarter is what ReserveFor refuses an address that would pass a
	// quarter of the budget with.
	ErrAddrQuarter = errors.New("resources: address at its quarter of the pool")
)
