package dcerpc

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The figures of RFC 22 section 5.2, written apart from the package's.
const (
	connectionPipes   = 1024
	connectionBytes   = 2 << 20
	keylessBytes      = 128 << 10
	pipeRequest       = 256 << 10
	pipeCharge        = 1 << 10 // an open pipe, beside its bytes
	addressPoolShares = 4       // an address holds at most a quarter of the pool
)

var clientAddr = netip.AddrFrom4([4]byte{192, 0, 2, 1})

// openOn opens a pipe of p for c, already bound.
func openOn(t *testing.T, p *Pipes, c Client) pipe {
	t.Helper()
	e, err := p.Open(testInterface("test", nil), c)
	if err != nil {
		t.Fatal(err)
	}
	q := pipe{t, e}
	q.bindTo(4280)
	return q
}

// fill has q hold n bytes: the first fragment of a request that never ends.
func fill(q pipe, n int) error {
	const fragment = 4096
	for flags := byte(first); n > 0; flags = 0 {
		k := min(n, fragment)
		if err := q.Write(q.t.Context(), as(0), call(flags, 9, 0, opEcho, make([]byte, k))); err != nil {
			return err
		}
		n -= k
	}
	return nil
}

// A connection opens 1,024 pipes, whoever their sessions are, and one more once
// one is closed.
func TestAConnectionsPipesAreBounded(t *testing.T) {
	var p Pipes
	pool := resources.NewBudget("connection", 1<<20)
	var last *Endpoint
	for i := range connectionPipes {
		e, err := p.Open(testInterface("test", nil), Client{Pool: pool, Keyless: i%2 == 0})
		if err != nil {
			t.Fatalf("pipe %d: %v", i+1, err)
		}
		last = e
	}
	if _, err := p.Open(testInterface("test", nil), Client{Pool: pool}); !errors.Is(err, ErrTooMany) {
		t.Errorf("a pipe past %d: %v, want %v", connectionPipes, err, ErrTooMany)
	}
	last.Close()
	last.Close() // gives no second place back
	if _, err := p.Open(testInterface("test", nil), Client{Pool: pool}); err != nil {
		t.Errorf("a pipe after one closed: %v", err)
	}
	if _, err := p.Open(testInterface("test", nil), Client{Pool: pool}); !errors.Is(err, ErrTooMany) {
		t.Errorf("a second pipe after one closed: %v, want %v", err, ErrTooMany)
	}
}

// An open pipe is charged 1 KiB, for its client's address, and gives it back once
// when it closes. One the pool, or the address's quarter of it, has no room for is
// refused as one past the connection's bound is, and takes no place.
func TestAnOpenPipeIsCharged(t *testing.T) {
	for _, c := range []struct {
		name string
		addr netip.Addr
		pool int64
	}{
		{"the pool", netip.Addr{}, 2 * pipeCharge},
		{"an address's quarter", clientAddr, addressPoolShares * 2 * pipeCharge},
	} {
		t.Run(c.name, func(t *testing.T) {
			var p Pipes
			pool := resources.NewBudget("connection", c.pool)
			open := func() (*Endpoint, error) {
				return p.Open(testInterface("test", nil), Client{Pool: pool, Addr: c.addr})
			}
			var pipes []*Endpoint
			for i := range int64(2) {
				e, err := open()
				if err != nil {
					t.Fatalf("pipe %d: %v", i+1, err)
				}
				pipes = append(pipes, e)
				if got, left := pool.Reserved(), pool.Left(c.addr); got != (i+1)*pipeCharge || left != (1-i)*pipeCharge {
					t.Errorf("%d open pipes are charged %d bytes and leave %d, want %d and %d", i+1, got, left, (i+1)*pipeCharge, (1-i)*pipeCharge)
				}
			}
			if _, err := open(); !errors.Is(err, ErrTooMany) || p.open != 2 {
				t.Errorf("a pipe with no room for it: %v with %d counted, want %v and 2", err, p.open, ErrTooMany)
			}
			pipes[0].Close()
			pipes[0].Close() // gives nothing back again
			if got := pool.Reserved(); got != pipeCharge {
				t.Errorf("one pipe of two closed twice leaves %d bytes charged, want %d", got, pipeCharge)
			}
			if _, err := open(); err != nil {
				t.Errorf("a pipe once one closed: %v", err)
			}
		})
	}
}

// The pipes of a connection hold 2 MiB together, those of its keyless sessions
// 128 KiB of it, and those of an address a quarter of the pool. Past a bound
// nothing of a write is taken, a pipe under none is served, and what a closed
// pipe held is free again.
func TestPipesBytesAreBounded(t *testing.T) {
	for _, c := range []struct {
		name    string
		pool    int64
		keyless bool
		bound   int
		other   bool // a signed-in session's pipe on the connection is still served
	}{
		{"a connection's", 64 << 20, false, connectionBytes, false},
		{"its keyless sessions'", 64 << 20, true, keylessBytes, true},
		{"an address's", addressPoolShares * (1<<20 + 4*pipeCharge), false, 1 << 20, false}, // which four pipes hold
		{"a keyless session's address's", addressPoolShares * (64<<10 + pipeCharge), true, 64 << 10, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var p Pipes
			pool := resources.NewBudget("connection", c.pool)
			who := Client{Pool: pool, Addr: clientAddr, Keyless: c.keyless}
			var pipes []pipe
			for left := c.bound; left > 0; left -= min(left, pipeRequest) {
				q := openOn(t, &p, who)
				pipes = append(pipes, q)
				// A fragment is charged with its header while it is taken.
				if err := fill(q, min(left, pipeRequest)-stubAt); err != nil {
					t.Fatalf("with %d bytes held: %v", pool.Reserved(), err)
				}
			}
			held := pool.Reserved()
			if want := int64(c.bound) + int64(len(pipes))*(pipeCharge-stubAt); held != want {
				t.Fatalf("%d bytes are charged, want %d", held, want)
			}
			late := call(whole, 5, 0, opEcho, echo(pattern(stubAt*len(pipes))))
			q := pipes[0]
			if err := q.Write(t.Context(), as(0), late); !errors.Is(err, ErrLimit) {
				t.Errorf("a write past the bound: %v, want %v", err, ErrLimit)
			}
			if got := pool.Reserved(); got != held {
				t.Errorf("a refused write leaves %d bytes charged, want %d", got, held)
			}
			signedIn := Client{Pool: pool, Addr: clientAddr}
			if c.other {
				q := openOn(t, &p, signedIn)
				response(t, q.send(late), 5, 4280)
				pipes = append(pipes, q)
			}
			for _, q := range pipes {
				q.Close()
			}
			if got := pool.Reserved(); got != 0 {
				t.Errorf("closed pipes leave %d bytes charged, want none", got)
			}
			if err := fill(openOn(t, &p, who), min(c.bound, pipeRequest)-stubAt); err != nil {
				t.Errorf("once they are closed: %v", err)
			}
		})
	}
}

// A call is told the room its connection and the pool leave where that is less
// than the pipe's own, which is what a share list is cut to.
func TestACallIsToldTheRoomLeft(t *testing.T) {
	const frag, full = 4280, 4280 - stubAt
	request := call(whole, 5, 0, opRoom, u32(0))
	for _, c := range []struct {
		name   string
		client Client
		room   int
	}{
		{"a keyless session", Client{Pool: resources.NewBudget("connection", 64<<20), Keyless: true}, keylessBytes},
		{"a small pool", Client{Pool: resources.NewBudget("connection", 100<<10+pipeCharge)}, 100 << 10},
	} {
		left := c.room - len(request)
		got := le.Uint32(response(t, openOn(t, new(Pipes), c.client).send(request), 5, frag))
		if want := left/frag*full + left%frag - stubAt; int(got) != want {
			t.Errorf("%s: a call has room for %d bytes, want %d", c.name, got, want)
		}
	}
}

// A closed pipe takes nothing, and the answer of a call that was running when it
// closed is charged to nobody.
func TestAClosedPipeHoldsNothing(t *testing.T) {
	pool := resources.NewBudget("connection", 1<<20)
	q := openOn(t, new(Pipes), Client{Pool: pool, Addr: clientAddr})
	if err := fill(q, 100); err != nil {
		t.Fatal(err)
	}
	q.Close()
	if err := q.Write(t.Context(), as(0), call(last, 9, 0, opEcho, nil)); !errors.Is(err, ErrClosed) {
		t.Errorf("a write to a closed pipe: %v, want %v", err, ErrClosed)
	}
	if err := q.reply(func(out *resources.Buf) { out.B = append(out.B, 1) }); !errors.Is(err, ErrClosed) {
		t.Errorf("a reply on a closed pipe: %v, want %v", err, ErrClosed)
	}
	if got := pool.Reserved(); got != 0 {
		t.Errorf("the closed pipe is charged %d bytes, want none", got)
	}
}

// A peek takes nothing: it says what it left out, and the read after it is whole.
func TestAPeekTakesNothing(t *testing.T) {
	p := bound(t, 4280)
	if err := p.Write(t.Context(), as(0), call(whole, 5, 0, opEcho, echo(pattern(64)))); err != nil {
		t.Fatal(err)
	}
	all := len(p.out)
	b := make([]byte, 10)
	for range 2 {
		if n, left := p.Peek(b); n != len(b) || left != all-len(b) {
			t.Fatalf("a peek of %d bytes answers %d and leaves %d, want %d and %d", len(b), n, left, len(b), all-len(b))
		}
	}
	got := p.drain()
	if len(got) != all || string(got[:len(b)]) != string(b) {
		t.Errorf("after a peek a read answers %d bytes, want %d that begin as it did", len(got), all)
	}
}

// A write whose pipe is closed, or whose context ends, while its first request
// runs does not run its second. The bytes it holds stay charged, and the pipe
// counted and charged, until it returns, and a pipe that lost bytes takes no more.
func TestAWriteThatIsEndedRunsNoMore(t *testing.T) {
	for _, c := range []struct {
		name       string
		end        func(*Endpoint, context.CancelFunc)
		want, then error // the write's error, and that of one after it
		left       int   // the pipes counted once it returned
	}{
		{"its pipe closed", func(e *Endpoint, _ context.CancelFunc) { e.Close() }, ErrClosed, ErrClosed, 0},
		{"its context ended", func(_ *Endpoint, cancel context.CancelFunc) { cancel() }, context.Canceled, ErrBroken, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := vfstest.Faults(memory.New(t))
			var pipes Pipes
			pool := resources.NewBudget("connection", 1<<20)
			e, err := pipes.Open(testInterface("test", svc), Client{Pool: pool, Addr: clientAddr})
			if err != nil {
				t.Fatal(err)
			}
			q := pipe{t, e}
			q.bindTo(4280)
			two := slices.Concat(call(whole, 5, 0, opCaller, nil), call(whole, 6, 0, opCaller, nil))
			hold := svc.Hold(vfs.OpListShares)
			t.Cleanup(hold.Release)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wrote := make(chan error, 1)
			go func() { wrote <- q.Write(ctx, as(0), two) }()
			<-hold.Reached()
			second := svc.Hold(vfs.OpListShares) // which tells of a second call, and holds none
			second.Release()
			c.end(e, cancel)
			if ctx.Err() == nil { // the call still waits
				if got := pool.Reserved() - pipeCharge; got != int64(len(two)) || pipes.open != 1 {
					t.Errorf("while the write runs %d bytes are charged and %d pipes counted, want its %d beside the pipe and 1", got, pipes.open, len(two))
				}
			}
			hold.Release()
			if err := <-wrote; !errors.Is(err, c.want) {
				t.Errorf("the write: %v, want %v", err, c.want)
			}
			select {
			case <-second.Reached():
				t.Error("it ran its second request")
			default:
			}
			if err := q.Write(t.Context(), as(0), call(whole, 7, 0, opEcho, echo(nil))); !errors.Is(err, c.then) {
				t.Errorf("a write after it: %v, want %v", err, c.then)
			}
			if pipes.open != c.left {
				t.Errorf("%d pipes are counted once it returned, want %d", pipes.open, c.left)
			}
			e.Close()
			if got := pool.Reserved(); got != 0 || pipes.open != 0 {
				t.Errorf("the closed pipe leaves %d bytes charged and %d pipes counted, want none", got, pipes.open)
			}
		})
	}
}
