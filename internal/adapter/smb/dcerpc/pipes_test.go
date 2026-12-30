package dcerpc

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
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
	if err := q.reply(1, func([]byte) error { return nil }); !errors.Is(err, ErrClosed) {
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

// watched is a reply of n bytes. during is told of each time it is encoded, with
// its buffer, once it is written there or counted.
type watched struct {
	n      int
	during func(out *resources.Buf) error
}

func (m *watched) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := NewWriter(out)
	w.Bytes(pattern(m.n)...)
	if err := m.during(out); err != nil {
		return err
	}
	return w.Err()
}
func (*watched) MaxWire(core.Version) int { return 0 }
func (m *watched) IsZero() bool           { return m.n == 0 }

// watching opens a pipe of p, already bound, whose opEcho answers what call does.
func watching(t *testing.T, p *Pipes, c Client, call func() watched) pipe {
	t.Helper()
	i := testInterface("test", nil)
	i.Table = core.NewOpTable(ErrorTable(), false, core.Row(opEcho, "Watched", core.NeedsNothing,
		func(context.Context, *core.Request, raws) (watched, error) { return call(), nil }))
	e, err := p.Open(i, c)
	if err != nil {
		t.Fatal(err)
	}
	q := pipe{t, e}
	q.bindTo(4280)
	return q
}

// carried is the bytes of the response that carries a stub of n in fragments of
// 4,280.
func carried(n int) int64 {
	const full = 4280 - stubAt
	return int64(n + (n+full-1)/full*stubAt)
}

// A reply is charged, whole and no more, before a byte of it is held, so two that
// fit their connection together are both answered, though the second is asked
// while the first is encoded.
func TestAReplyIsChargedBeforeItIsHeld(t *testing.T) {
	const stub = 900 << 10 // of 1 MiB a pipe and 2 MiB a connection
	var p Pipes
	pool := resources.NewBudget("connection", 64<<20)
	who := Client{Pool: pool, Addr: clientAddr}
	request := call(whole, 5, 0, opEcho, nil)
	ask := func(q pipe) { // not send, which fails the test from a write inside a write
		if err := q.Write(t.Context(), as(0), request); err != nil {
			t.Errorf("a call: %v", err)
		}
	}
	quiet := func(*resources.Buf) error { return nil }
	second := watching(t, &p, who, func() watched { return watched{stub, quiet} })

	encoded := 0
	first := watching(t, &p, who, func() watched {
		return watched{stub, func(out *resources.Buf) error {
			want := 2*int64(pipeCharge) + int64(len(request))
			if cap(out.B) != 0 {
				encoded++
				want += carried(stub)
			}
			if got := pool.Reserved(); got != want {
				t.Errorf("with a buffer of %d bytes for the reply %d are charged, want %d", cap(out.B), got, want)
			}
			if cap(out.B) != 0 {
				ask(second)
			}
			return nil
		}}
	})
	ask(first)
	if encoded != 1 {
		t.Errorf("the reply is written to a buffer %d times, want once", encoded)
	}
	for name, q := range map[string]pipe{"first": first, "second": second} {
		if got := response(t, q.drain(), 5, 4280); !bytes.Equal(got, pattern(stub)) {
			t.Errorf("the %s call is answered %d bytes others than sent", name, len(got))
		}
	}
	if got := pool.Reserved(); got != 2*pipeCharge {
		t.Errorf("once they are read %d bytes are charged, want the two pipes' %d", got, 2*pipeCharge)
	}
}

// A reply with no room is never held: past the pipe's own it is a fault, and
// where another pipe took the room while the call ran, the write is refused.
// Either way it leaves nothing charged, and the pipe serves the next call.
func TestAReplyWithNoRoomIsNeverHeld(t *testing.T) {
	const small = 100
	for _, c := range []struct {
		name  string
		stub  int
		taken bool // another pipe fills the connection while the call runs
		want  error
	}{
		{"past the pipe's bound", 1 << 20, false, nil},
		{"past what the connection has left by then", 900 << 10, true, ErrLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			var p Pipes
			pool := resources.NewBudget("connection", 64<<20)
			who := Client{Pool: pool, Addr: clientAddr}
			var others []pipe
			for range 5 {
				others = append(others, openOn(t, &p, who))
			}
			stub, before := c.stub, pool.Reserved()+pipeCharge
			var taken int64
			q := watching(t, &p, who, func() watched {
				if stub == c.stub && c.taken {
					for _, o := range others {
						if err := fill(o, pipeRequest-stubAt); err != nil {
							t.Errorf("another pipe's request: %v", err)
						}
						taken += pipeRequest - stubAt
					}
				}
				return watched{stub, func(out *resources.Buf) error {
					if stub == c.stub && cap(out.B) != 0 {
						t.Errorf("a reply with no room is given a buffer of %d bytes", cap(out.B))
					}
					return nil
				}}
			})
			request := call(whole, 5, 0, opEcho, nil)
			if err := q.Write(t.Context(), as(0), request); !errors.Is(err, c.want) {
				t.Errorf("the write: %v, want %v", err, c.want)
			}
			got := q.drain()
			if c.want == nil {
				want(t, "the call", got, fault(whole, 5, 0, faultReplyTooBig))
			} else if len(got) != 0 {
				t.Errorf("a refused write is answered %d bytes, want none", len(got))
			}
			if got := pool.Reserved(); got != before+taken {
				t.Errorf("it leaves %d bytes charged, want %d", got, before+taken)
			}
			stub = small
			if got := response(t, q.send(request), 5, 4280); !bytes.Equal(got, pattern(small)) {
				t.Errorf("the call after it is answered %x", got)
			}
		})
	}
}

// Whatever happens while a reply is encoded, its charge ends with its bytes: at
// once where it fails or panics, when the write returns where the pipe closed, and
// when it is read where only the write's context ended.
func TestAReplysChargeEndsWithIt(t *testing.T) {
	const stub = 64 << 10
	for _, c := range []struct {
		name string
		does func(*Endpoint, context.CancelFunc) error
		want error
		left int64 // what is charged once the write returned
	}{
		{"it fails", func(*Endpoint, context.CancelFunc) error { return errTest }, errTest, pipeCharge},
		{"it panics", func(*Endpoint, context.CancelFunc) error { panic(errTest) }, errTest, pipeCharge},
		{"the pipe closes", func(e *Endpoint, _ context.CancelFunc) error { e.Close(); return nil }, nil, 0},
		{"the context ends", func(_ *Endpoint, end context.CancelFunc) error { end(); return nil }, nil, pipeCharge + carried(stub)},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := resources.NewBudget("connection", 64<<20)
			ctx, end := context.WithCancel(t.Context())
			defer end()
			var q pipe
			q = watching(t, new(Pipes), Client{Pool: pool, Addr: clientAddr}, func() watched {
				return watched{stub, func(out *resources.Buf) error {
					if cap(out.B) == 0 {
						return nil
					}
					return c.does(q.Endpoint, end)
				}}
			})
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						err = r.(error)
					}
				}()
				return q.Write(ctx, as(0), call(whole, 5, 0, opEcho, nil))
			}()
			if !errors.Is(err, c.want) {
				t.Errorf("the write: %v, want %v", err, c.want)
			}
			if got := pool.Reserved(); got != c.left {
				t.Errorf("once it returned %d bytes are charged, want %d", got, c.left)
			}
			q.drain()
			q.Close()
			if got := pool.Reserved(); got != 0 {
				t.Errorf("the closed pipe leaves %d bytes charged, want none", got)
			}
		})
	}
}

// The pipes of a connection's keyless sessions run one write at a time between
// them, one opened while a write runs among them. One that waits ends with its
// context, and neither a signed-in session's pipe nor another connection's waits.
func TestKeylessPipesRunOneWriteAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := vfstest.Faults(memory.New(t))
		pool := resources.NewBudget("connection", 64<<20)
		var conn, other Pipes
		open := func(p *Pipes, keyless bool) pipe {
			e, err := p.Open(testInterface("test", svc), Client{Pool: pool, Keyless: keyless})
			if err != nil {
				t.Fatal(err)
			}
			q := pipe{t, e}
			q.bindTo(4280)
			return q
		}
		write := func(ctx context.Context, q pipe) <-chan error {
			wrote := make(chan error, 1)
			go func() { wrote <- q.Write(ctx, as(1001), call(whole, 5, 0, opCaller, nil)) }()
			synctest.Wait()
			return wrote
		}
		running, waiting := open(&conn, true), open(&conn, true)
		ending, closing := open(&conn, true), open(&conn, true)
		signedIn, elsewhere := open(&conn, false), open(&other, true)

		hold := svc.Hold(vfs.OpListShares)
		defer hold.Release()
		ran := write(t.Context(), running)
		waited := write(t.Context(), waiting)
		if len(waited) != 0 {
			t.Error("a keyless pipe's write returned while another's runs")
		}
		late, err := conn.Open(testInterface("test", svc), Client{Pool: pool, Keyless: true})
		if err != nil {
			t.Fatal(err)
		}
		bind := make(chan error, 1)
		go func() {
			bind <- late.Write(t.Context(), as(1001), pdu(typeBind, whole, 1, bindBody(4280, proposal(0, srvsvc))))
		}()
		synctest.Wait()
		if len(bind) != 0 {
			t.Error("a keyless pipe opened while another's write runs did not wait for it")
		}
		for _, free := range []struct {
			whose string
			pipe
		}{{"a signed-in session's", signedIn}, {"another connection's", elsewhere}} {
			if wrote := write(t.Context(), free.pipe); len(wrote) != 1 {
				t.Errorf("%s write waits for a keyless pipe's", free.whose)
			}
		}

		ctx, cancel := context.WithCancel(t.Context())
		ended := write(ctx, ending)
		cancel()
		synctest.Wait()
		if len(ended) != 1 {
			t.Fatal("a write that waits did not end with its context")
		}
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("a write whose context ended while it waited: %v, want %v", err, context.Canceled)
		}
		if got := ending.drain(); len(got) != 0 {
			t.Errorf("the write that ended is answered %x, want nothing", got)
		}

		// One whose pipe is closed as it waits is told so, not that it ran out of time.
		ctx, cancel = context.WithCancel(t.Context())
		closed := write(ctx, closing)
		closing.Close()
		cancel()
		if err := <-closed; !errors.Is(err, ErrClosed) {
			t.Errorf("a write whose pipe closed while it waited: %v, want %v", err, ErrClosed)
		}

		hold.Release()
		synctest.Wait()
		for what, wrote := range map[string]<-chan error{"the write that ran": ran, "the write that waited": waited, "the late pipe's bind": bind} {
			if len(wrote) != 1 {
				t.Fatalf("%s did not return once the call was released", what)
			}
			if err := <-wrote; err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
		if got := response(t, waiting.drain(), 5, 4280); !bytes.Equal(got, u32(1001)) {
			t.Errorf("the write that waited is answered %x, want its caller, %x", got, u32(1001))
		}
	})
}

// A panic in a keyless pipe's call gives back the connection's token with the
// pipe's turn, so its other keyless pipes go on.
func TestAPanicOnAKeylessPipeLetsTheOthersRun(t *testing.T) {
	pool := resources.NewBudget("connection", 64<<20)
	var conn Pipes
	open := func(svc vfs.Service) pipe {
		e, err := conn.Open(testInterface("test", svc), Client{Pool: pool, Keyless: true})
		if err != nil {
			t.Fatal(err)
		}
		q := pipe{t, e}
		q.bindTo(4280)
		return q
	}
	panics, next := open(nil), open(memory.New(t))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a write whose service is nil did not panic")
			}
		}()
		panics.send(call(whole, 5, 0, opCaller, nil))
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := next.Write(ctx, as(0), call(whole, 6, 0, opEcho, echo(nil))); err != nil {
		t.Fatalf("another keyless pipe's write after a panic: %v", err)
	}
	response(t, next.drain(), 6, 4280)
}
