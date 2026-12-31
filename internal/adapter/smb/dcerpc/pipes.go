package dcerpc

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"

	"github.com/cubbit/dittofs/pkg/resources"
)

// What the pipes of one connection hold together, beside each one's own bounds.
//
// decision: they are counted for the connection and not for a session, so a
// client gains nothing by signing in again. 1,024 pipes are twice what a client
// is known to open, and 2 MiB is one whole request and reply with room over. The
// clients that proved no identity, whose pipes could otherwise fill the pool from
// a few connections, have 128 KiB of it between them. Overturned by a client
// whose use needs more.
const (
	maxPipes   = 1024
	maxHeld    = 2 << 20
	maxKeyless = 128 << 10
)

// pipeCost is what each open pipe is charged, beside the bytes it holds.
//
// ponytail: a proposed figure, over what an idle pipe and its entry in the FileId
// table took in one measurement. Replace it with the heap a pipe is measured to
// hold on the reference box.
const pipeCost = 1 << 10

// ErrTooMany refuses a pipe past its connection's bound, or one the pool cannot
// charge.
var ErrTooMany = errors.New("dcerpc: too many open pipes on the connection")

// ErrClosed is a pipe that was closed.
var ErrClosed = errors.New("dcerpc: the pipe is closed")

// Pipes counts the open pipes of one connection and the bytes they hold. Its
// zero value has none. It is safe for concurrent use.
type Pipes struct {
	mu            sync.Mutex
	open          int
	held, keyless int // keyless is the part of held that keyless pipes hold

	// running holds a token while no Write of a keyless pipe runs, made by the
	// first Open.
	//
	// decision: the clients that proved no identity have one Write running between
	// them on a connection, so what their calls run at once does not grow with
	// the pipes they open. A slow one holds up the others of its connection alone.
	// Overturned by a client that signs in as a guest and is slowed by it.
	running chan struct{}
}

// Client is who opens a pipe: the pool it and its bytes are charged to, the address
// they count for there, and whether it proved no identity.
type Client struct {
	Pool    *resources.Budget
	Addr    netip.Addr
	Keyless bool
	Null    bool // it presented no credentials, where a guest presented some

	// Lookup runs find, which looks one principal up for the client, and answers
	// its error, or refuses to run it. Whoever carries the pipe bounds with it
	// what the client's session asks.
	Lookup func(find func() error) error
}

// Open is a new pipe that serves i to c, or ErrTooMany. It is counted and charged
// until it is closed.
func (p *Pipes) Open(i Interface, c Client) (*Endpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open == maxPipes {
		return nil, ErrTooMany
	}
	place, err := c.Pool.ReserveFor(c.Addr, pipeCost)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTooMany, err)
	}
	p.open++
	if p.running == nil {
		p.running = make(chan struct{}, 1)
		p.running <- struct{}{}
	}
	e := &Endpoint{iface: i, account: account{pipes: p, client: c, place: place}, turn: make(chan struct{}, 1)}
	e.turn <- struct{}{}
	if i.State != nil {
		e.state = i.State(c)
	}
	return e, nil
}

// account is what one pipe is charged: a part of its connection's count, and of
// the pool. The fields past client are its Pipes' lock's.
type account struct {
	pipes  *Pipes
	client Client
	place  resources.Reservation // pipeCost, which no bound on the bytes counts

	held    int
	cost    resources.Reservation // held's
	closed  bool
	writing bool // a Write runs, which has the pipe's bytes
}

// take charges n bytes, or refuses them all: ErrLimit, or ErrClosed once the
// pipe is.
func (a *account) take(n int) error {
	p := a.pipes
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case a.closed:
		return ErrClosed
	case n > a.roomLocked():
		return ErrLimit
	}
	cost, err := a.client.Pool.ReserveFor(a.client.Addr, int64(n))
	if err != nil {
		return ErrLimit
	}
	a.cost.Merge(&cost)
	a.countLocked(n)
	return nil
}

// give returns n bytes that take charged. A closed pipe's go all together.
func (a *account) give(n int) {
	a.pipes.mu.Lock()
	defer a.pipes.mu.Unlock()
	if !a.closed {
		a.countLocked(-n)
		a.cost.Shrink(int64(a.held))
	}
}

// left is how many bytes take would charge now.
func (a *account) left() int {
	a.pipes.mu.Lock()
	defer a.pipes.mu.Unlock()
	return int(min(int64(a.roomLocked()), a.client.Pool.Left(a.client.Addr)))
}

// roomLocked is what the connection's bounds leave.
func (a *account) roomLocked() int {
	room := maxHeld - a.pipes.held
	if a.client.Keyless {
		room = min(room, maxKeyless-a.pipes.keyless)
	}
	return room
}

func (a *account) countLocked(n int) {
	a.held += n
	a.pipes.held += n
	if a.client.Keyless {
		a.pipes.keyless += n
	}
}

// begin marks a Write as running, or is ErrClosed, and finish as returned, which
// gives back what a pipe closed meanwhile was charged.
func (a *account) begin() error {
	a.pipes.mu.Lock()
	defer a.pipes.mu.Unlock()
	if a.closed {
		return ErrClosed
	}
	a.writing = true
	return nil
}

func (a *account) finish() {
	a.pipes.mu.Lock()
	defer a.pipes.mu.Unlock()
	a.writing = false
	if a.closed {
		a.releaseLocked()
	}
}

func (a *account) isClosed() bool {
	a.pipes.mu.Lock()
	defer a.pipes.mu.Unlock()
	return a.closed
}

// releaseLocked gives a closed pipe's bytes back to the pool and its place to
// its connection.
func (a *account) releaseLocked() {
	a.pipes.open--
	a.countLocked(-a.held)
	a.cost.Release()
	a.place.Release()
}

// Close ends the pipe and reports whether this call did. Its bytes and its place
// are given back at once, or, where a Write is running, which has them, when that
// returns. A Write from then on holds nothing more.
func (a *account) Close() bool {
	p := a.pipes
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.closed {
		return false
	}
	a.closed = true
	if !a.writing {
		a.releaseLocked()
	}
	return true
}
