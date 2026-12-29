package gss_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The bounds an SMB connection holds its sign-ins to.
const (
	setupMax  = 64
	setupWait = 60 * time.Second
)

// held is an Exchanges that holds at most max counted exchanges for setupWait,
// and the budget it charges.
func held(max int) (*gss.Exchanges, *resources.Budget) {
	b := resources.NewBudget("connection state", 1<<20)
	return gss.NewHeldExchanges(max, setupWait, b, netip.Addr{}, untold), b
}

// untold is an owner with nothing to do for an exchange whose wait ran out.
func untold(gss.Key) {}

// stepFunc is Step or StepEstablished of one Exchanges.
type stepFunc func(context.Context, gss.Key, func() gss.Mechanism, []byte) ([]byte, *gss.Context, error)

// makes is a newMech that makes m.
func makes(m gss.Mechanism) func() gss.Mechanism { return func() gss.Mechanism { return m } }

// never is a newMech no leg may call.
func never(t *testing.T) func() gss.Mechanism {
	t.Helper()
	return func() gss.Mechanism {
		t.Error("the leg made a mechanism, want none made")
		return nil
	}
}

// twoLegs is a fresh initiator, a mechanism of two legs: its first answers the
// AP-REQ, and its second takes the AP-REP and is done.
func (f *fixture) twoLegs(t *testing.T) *gsstest.KerberosInitiator {
	t.Helper()
	init, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin"})
	return init
}

// reply is the acceptor's AP-REP to the AP-REQ in tok.
func (f *fixture) reply(t *testing.T, tok []byte) []byte {
	t.Helper()
	out, done, err := gss.Kerberos(f.svc, nfsStep).Step(t.Context(), tok)
	if err != nil || !done {
		t.Fatalf("the acceptor's Step = done %v, %v; want its AP-REP", done, err)
	}
	return out
}

// first runs a first leg of m through step under key and answers the AP-REP
// its second leg takes. It fails the test unless the exchange is held.
func (f *fixture) first(t *testing.T, step stepFunc, key gss.Key, m gss.Mechanism) []byte {
	t.Helper()
	out, c, err := step(t.Context(), key, makes(m), nil)
	if err != nil || c != nil || len(out) == 0 {
		t.Fatalf("the first leg under %q = token %x, context %+v, %v; want a token and no context yet", key, out, c, err)
	}
	return f.reply(t, out)
}

// last runs the leg that ends the exchange under key and wants its Context.
func last(t *testing.T, step stepFunc, key gss.Key, newMech func() gss.Mechanism, in []byte) {
	t.Helper()
	if _, c, err := step(t.Context(), key, newMech, in); err != nil || c == nil {
		t.Errorf("the last leg under %q = context %+v, %v; want a Context", key, c, err)
	}
}

// refused runs a leg that wants an error and neither a token nor a Context.
func refused(t *testing.T, what string, step stepFunc, key gss.Key, newMech func() gss.Mechanism, in []byte, want error) {
	t.Helper()
	out, c, err := step(t.Context(), key, newMech, in)
	if !errors.Is(err, want) || out != nil || c != nil {
		t.Errorf("%s = token %x, context %+v, %v; want %v and nothing else", what, out, c, err, want)
	}
}

// empty wants nothing charged to b.
func empty(t *testing.T, when string, b *resources.Budget) {
	t.Helper()
	if n := b.Reserved(); n != 0 {
		t.Errorf("%s the budget holds %d bytes, want 0", when, n)
	}
}

// paused is a mechanism whose next leg waits inside Step: it sends on in once
// there, and goes on when out answers.
type paused struct {
	gss.Mechanism
	in, out chan struct{}
	armed   bool
}

func pausing(m gss.Mechanism) *paused {
	return &paused{Mechanism: m, in: make(chan struct{}), out: make(chan struct{})}
}

func (p *paused) Step(ctx context.Context, tok []byte) ([]byte, bool, error) {
	if p.armed {
		p.armed = false
		p.in <- struct{}{}
		<-p.out
	}
	return p.Mechanism.Step(ctx, tok)
}

// late is a mechanism whose end comes one leg late, on an empty token. It
// keeps every token it is given.
type late struct {
	gss.Mechanism
	kept int64
	over bool
}

func (l *late) Step(ctx context.Context, tok []byte) ([]byte, bool, error) {
	if l.over {
		return nil, true, nil
	}
	l.kept += int64(len(tok))
	out, done, err := l.Mechanism.Step(ctx, tok)
	l.over = done
	return out, false, err
}

func (l *late) Size() int64 { return l.Mechanism.Size() + l.kept }

// stalls is a mechanism that never finishes: each leg asks for another.
type stalls struct{ gss.Mechanism }

func (*stalls) Step(context.Context, []byte) ([]byte, bool, error) { return nil, false, nil }

// panics is a mechanism whose Step panics.
type panics struct{ gss.Mechanism }

func (panics) Step(context.Context, []byte) ([]byte, bool, error) { panic("a mechanism's bug") }

// A second leg continues the mechanism the first one made and ends in its
// Context, and nothing is kept: a third leg finds none and the budget is
// empty. What waits is charged what its mechanism keeps, as of its last leg.
// Catches a second leg on a fresh mechanism, an exchange kept once done, one
// held uncharged, and a charge left at an earlier leg's size.
func TestHeldExchangeEndsInItsContext(t *testing.T) {
	f := newFixture(t)
	x, b := held(setupMax)
	init := f.twoLegs(t)
	m := &late{Mechanism: init}
	rep := f.first(t, x.Step, handle, m)
	charged := b.Reserved()
	if charged <= init.Size() {
		t.Errorf("a waiting exchange is charged %d bytes, want more than the %d its mechanism keeps", charged, init.Size())
	}
	if out, c, err := x.Step(t.Context(), handle, nil, rep); err != nil || out != nil || c != nil {
		t.Fatalf("the second leg of three = token %x, context %+v, %v; want none and no error", out, c, err)
	}
	if got, want := b.Reserved(), charged+int64(len(rep)); got != want {
		t.Errorf("after the second leg it is charged %d bytes, want %d: the first leg's and the token it now keeps", got, want)
	}
	_, c, err := x.Step(t.Context(), handle, nil, nil)
	if err != nil || c == nil || c != init.Context() {
		t.Errorf("the last leg = context %p, %v; want the mechanism's own %p", c, err, init.Context())
	}
	empty(t, "once done", b)
	refused(t, "a leg after the last", x.Step, handle, nil, rep, gss.ErrNoExchange)
}

// An exchange whose mechanism fails, or panics, is removed whichever leg it
// was: a good leg after it finds none, and its place and its charge are free.
// The mechanism's error comes back as it is. Catches a failed exchange left
// for another try, a place lost to one, and a leg left running for ever.
func TestHeldExchangeEndsInItsMechanismsError(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name string
		leg  func(t *testing.T, x *gss.Exchanges)
	}{
		{name: "a first leg", leg: func(t *testing.T, x *gss.Exchanges) {
			refused(t, "a token the mechanism refuses", x.Step, handle, makes(gss.Kerberos(f.svc, nfsStep)), []byte("no token"), vfs.ErrInvalid)
		}},
		{name: "a second leg", leg: func(t *testing.T, x *gss.Exchanges) {
			rep := f.first(t, x.Step, handle, f.twoLegs(t))
			_, _, err := x.Step(t.Context(), handle, nil, rep[:len(rep)-1])
			if err == nil || errors.Is(err, gss.ErrNoExchange) {
				t.Errorf("a cut AP-REP = %v, want the mechanism's own error", err)
			}
			refused(t, "a good leg after it", x.Step, handle, nil, rep, gss.ErrNoExchange)
		}},
		{name: "a panic", leg: func(t *testing.T, x *gss.Exchanges) {
			defer func() {
				if recover() == nil {
					t.Error("the mechanism's panic did not come through")
				}
			}()
			_, _, _ = x.Step(t.Context(), handle, makes(panics{}), nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, b := held(1)
			tc.leg(t, x)
			empty(t, "after it", b)
			f.first(t, x.Step, handle, f.twoLegs(t))
			refused(t, "a second exchange past a count of one", x.Step, "another", never(t), nil, gss.ErrTooManyExchanges)
		})
	}
}

// A connection holds 64 exchanges: the 65th is refused before its mechanism is
// made, as short of resources and not as a logon failure, and one that ends
// frees one place. Catches a count that never falls, and one that falls twice.
func TestHeldExchangesAreCounted(t *testing.T) {
	f := newFixture(t)
	x, _ := held(setupMax)
	reps := make([][]byte, setupMax)
	for i := range reps {
		reps[i] = f.first(t, x.Step, gss.Key(fmt.Sprint(i)), f.twoLegs(t))
	}
	refused(t, "the 65th exchange", x.Step, "one more", never(t), nil, gss.ErrTooManyExchanges)
	if errors.Is(gss.ErrTooManyExchanges, vfs.ErrLogonFailure) {
		t.Error("ErrTooManyExchanges is a logon failure, want it apart")
	}
	last(t, x.Step, "0", nil, reps[0])
	f.first(t, x.Step, "one more", f.twoLegs(t))
	refused(t, "the 65th exchange again", x.Step, "yet another", never(t), nil, gss.ErrTooManyExchanges)
}

// With the count full, an established session's exchange is still held, and a
// second leg under its key continues it, even one that could start another.
// Ending it frees no counted place. Catches one that is counted, a second one
// held for one session, and a count lowered for one that never raised it.
func TestAnEstablishedSessionsExchangeIsNotCounted(t *testing.T) {
	f := newFixture(t)
	x, _ := held(1)
	f.first(t, x.Step, "in setup", f.twoLegs(t))
	rep := f.first(t, x.StepEstablished, "established", f.twoLegs(t))
	last(t, x.StepEstablished, "established", never(t), rep)
	refused(t, "an exchange past a count of one", x.Step, "another", never(t), nil, gss.ErrTooManyExchanges)
}

// An exchange waits 60 s for its next leg, from the end of the last: a leg at
// 59 s passes, and at 61 s it is gone with its charge and its place, so a leg
// finds none and another can start under the same key. An established session's
// is no different. Catches another bound, one measured from the first leg, one
// that only a later leg enforces, and an exchange that is never timed out.
func TestHeldExchangesTimeOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		step func(*gss.Exchanges) stepFunc
	}{
		{name: "in setup", step: func(x *gss.Exchanges) stepFunc { return x.Step }},
		{name: "established", step: func(x *gss.Exchanges) stepFunc { return x.StepEstablished }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				x, b := held(1)
				step := tc.step(x)
				rep := f.first(t, step, handle, &late{Mechanism: f.twoLegs(t)})
				time.Sleep(59 * time.Second)
				if _, c, err := step(t.Context(), handle, nil, rep); err != nil || c != nil {
					t.Fatalf("a leg 59 s after the first = context %+v, %v; want it to pass", c, err)
				}
				time.Sleep(59 * time.Second)
				last(t, step, handle, nil, nil)

				rep = f.first(t, step, handle, f.twoLegs(t))
				time.Sleep(61 * time.Second)
				synctest.Wait()
				empty(t, "61 s after its last leg", b)
				refused(t, "a leg 61 s after the last", step, handle, nil, rep, gss.ErrNoExchange)
				last(t, step, handle, nil, f.first(t, step, handle, f.twoLegs(t)))
			})
		})
	}
}

// An exchange is not timed out while a leg of it runs, however long: the leg
// ends in its Context, and one place is free after it. Catches a leg that does
// not end the wait before it, whose timeout then removes the exchange.
func TestARunningLegIsNotTimedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		x, b := held(1)
		p := pausing(f.twoLegs(t))
		rep := f.first(t, x.Step, handle, p)
		p.armed = true
		time.Sleep(50 * time.Second)
		var wg sync.WaitGroup
		wg.Go(func() { last(t, x.Step, handle, nil, rep) })
		<-p.in
		time.Sleep(2 * setupWait)
		synctest.Wait()
		refused(t, "another exchange while the leg runs", x.Step, "another", never(t), nil, gss.ErrTooManyExchanges)
		p.out <- struct{}{}
		wg.Wait()
		empty(t, "after the leg", b)
		f.first(t, x.Step, "another", f.twoLegs(t))
		refused(t, "a second exchange past a count of one", x.Step, "a third", never(t), nil, gss.ErrTooManyExchanges)
	})
}

// A leg that arrives while another runs under its key is refused and changes
// nothing for the one running. Catches a mechanism stepped twice at once, and
// a running exchange removed by a leg that was not its turn.
func TestLegsUnderOneKeyTakeTurns(t *testing.T) {
	f := newFixture(t)
	x, _ := held(setupMax)
	p := pausing(f.twoLegs(t))
	rep := f.first(t, x.Step, handle, p)
	p.armed = true
	var wg sync.WaitGroup
	wg.Go(func() { last(t, x.Step, handle, nil, rep) })
	<-p.in
	refused(t, "a leg while another runs", x.Step, handle, nil, rep, gss.ErrNoExchange)
	refused(t, "one that could start an exchange", x.StepEstablished, handle, never(t), rep, gss.ErrNoExchange)
	p.out <- struct{}{}
	wg.Wait()
}

// Of many legs sent at once under one key, one ends the exchange and the rest
// find none. Catches, under the race detector, a leg that reaches the
// exchange's state with no lock.
func TestOneOfManyLegsEndsTheExchange(t *testing.T) {
	f := newFixture(t)
	x, b := held(setupMax)
	rep := f.first(t, x.Step, handle, f.twoLegs(t))
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		ended int
	)
	for range 16 {
		wg.Go(func() {
			_, c, err := x.Step(t.Context(), handle, nil, rep)
			if (c == nil) != errors.Is(err, gss.ErrNoExchange) {
				t.Errorf("a leg = context %+v, %v; want a Context or ErrNoExchange", c, err)
			}
			if c != nil {
				mu.Lock()
				defer mu.Unlock()
				ended++
			}
		})
	}
	wg.Wait()
	if ended != 1 {
		t.Errorf("%d legs ended the exchange, want 1", ended)
	}
	empty(t, "once done", b)
}

// Drop and Close remove an exchange a leg of which is running: its place and
// its charge are free at once, and the leg, when it ends, finds no exchange,
// whether it was the last, or not, or its mechanism fails. Another exchange
// started under the same key meanwhile is untouched. Catches a session set up
// after its connection closed, an exchange held again once dropped, a place
// freed twice, and a mechanism's error answered for a session that is gone.
func TestALegWhoseExchangeIsRemovedAnswersNoContext(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name   string
		mech   func(t *testing.T) gss.Mechanism
		remove func(*gss.Exchanges)
		closed bool
		cut    bool // the leg's token is cut short, which its mechanism refuses
	}{
		{name: "Drop in the last leg", mech: func(t *testing.T) gss.Mechanism { return f.twoLegs(t) }, remove: func(x *gss.Exchanges) { x.Drop(handle) }},
		{name: "Drop in a leg before it", mech: func(t *testing.T) gss.Mechanism { return &late{Mechanism: f.twoLegs(t)} }, remove: func(x *gss.Exchanges) { x.Drop(handle) }},
		{name: "Drop in a leg that fails", mech: func(t *testing.T) gss.Mechanism { return f.twoLegs(t) }, remove: func(x *gss.Exchanges) { x.Drop(handle) }, cut: true},
		{name: "Close in the last leg", mech: func(t *testing.T) gss.Mechanism { return f.twoLegs(t) }, remove: (*gss.Exchanges).Close, closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, b := held(1)
			p := pausing(tc.mech(t))
			rep := f.first(t, x.Step, handle, p)
			if tc.cut {
				rep = rep[:len(rep)-1]
			}
			p.armed = true
			var wg sync.WaitGroup
			wg.Go(func() { refused(t, "the leg", x.Step, handle, nil, rep, gss.ErrNoExchange) })
			<-p.in
			tc.remove(x)
			empty(t, "with the leg still running", b)
			var again []byte
			if !tc.closed {
				again = f.first(t, x.Step, handle, f.twoLegs(t))
			}
			p.out <- struct{}{}
			wg.Wait()
			if tc.closed {
				empty(t, "after the leg", b)
				return
			}
			refused(t, "a second exchange past a count of one", x.Step, "another", never(t), nil, gss.ErrTooManyExchanges)
			last(t, x.Step, handle, nil, again)
		})
	}
}

// After Close nothing is held and every leg fails as a logon failure: one that
// continues an exchange, and one that would start one, counted or not. Catches
// a sign-in begun on a closed connection, which nothing would remove.
func TestAClosedExchangesRefusesEveryLeg(t *testing.T) {
	f := newFixture(t)
	x, b := held(setupMax)
	rep := f.first(t, x.Step, "in setup", f.twoLegs(t))
	f.first(t, x.StepEstablished, "established", f.twoLegs(t))
	x.Close()
	empty(t, "after Close", b)
	refused(t, "a leg of an exchange it held", x.Step, "in setup", nil, rep, gss.ErrNoExchange)
	refused(t, "a first leg", x.Step, "new", never(t), nil, vfs.ErrLogonFailure)
	refused(t, "an established session's first leg", x.StepEstablished, "established", never(t), nil, vfs.ErrLogonFailure)
}

// Exchanges begun, continued and removed one after another, each on a
// connection of its own, leave no memory behind, though each could have waited
// an hour. Catches a timer left running when a leg begins, an exchange is
// dropped or its connection closes: a client that signs in over and over would
// have the server keep them all, charged to no one.
func TestRemovedExchangesLeaveNoTimers(t *testing.T) {
	const rounds, keySize = 2000, 1 << 10
	inUse := func() uint64 {
		runtime.GC()
		var s runtime.MemStats
		runtime.ReadMemStats(&s)
		return s.HeapAlloc
	}
	for _, tc := range []struct {
		name   string
		remove func(*gss.Exchanges, gss.Key)
	}{
		{name: "dropped", remove: (*gss.Exchanges).Drop},
		{name: "closed", remove: func(x *gss.Exchanges, _ gss.Key) { x.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &stalls{newFixture(t).twoLegs(t)}
			b := resources.NewBudget("connection state", 1<<20)
			before := inUse()
			for range rounds {
				x := gss.NewHeldExchanges(1, time.Hour, b, netip.Addr{}, untold)
				key := gss.Key(bytes.Repeat([]byte{'k'}, keySize)) // which a timer left running keeps
				for range 2 {
					if _, _, err := x.Step(t.Context(), key, makes(m), nil); err != nil {
						t.Fatalf("a leg = %v, want the exchange held", err)
					}
				}
				tc.remove(x, key)
				runtime.Gosched() // so the runtime clears the timers stopped
			}
			if after := inUse(); after > before+rounds*keySize/2 {
				t.Errorf("%d exchanges %s left %d bytes in use, want under %d", rounds, tc.name, after-before, rounds*keySize/2)
			}
		})
	}
}

// The owner is told the key of each exchange whose wait ran out, once it is gone,
// and of no other. Catches an owner never told, which keeps what it set aside for
// the exchange, one told of an exchange that goes on, is done or was dropped or
// closed, and one told with the table locked, which cannot use it.
func TestTheOwnerIsToldOfAWaitThatRanOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		var mu sync.Mutex // the timers that tell run beside the test
		var told []gss.Key
		var x *gss.Exchanges
		x = gss.NewHeldExchanges(setupMax, setupWait, resources.NewBudget("connection state", 1<<20), netip.Addr{}, func(k gss.Key) {
			if _, _, err := x.Step(t.Context(), k, nil, nil); !errors.Is(err, gss.ErrNoExchange) {
				t.Errorf("a leg of %q from its owner = %v, want ErrNoExchange", k, err)
			}
			mu.Lock()
			defer mu.Unlock()
			told = append(told, k)
		})
		leg := func(k gss.Key) {
			if _, _, err := x.Step(t.Context(), k, makes(&stalls{f.twoLegs(t)}), nil); err != nil {
				t.Fatalf("a leg of %q = %v, want it held", k, err)
			}
		}
		are := func(when string, want ...gss.Key) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(told, want) {
				t.Errorf("%s, told of %q, want %q", when, told, want)
			}
		}
		rep := f.first(t, x.Step, "done", f.twoLegs(t))
		for _, k := range []gss.Key{"left", "goes on", "dropped"} {
			leg(k)
		}
		time.Sleep(setupWait / 2)
		last(t, x.Step, "done", nil, rep)
		x.Drop("dropped")
		leg("goes on")
		time.Sleep(setupWait/2 - time.Nanosecond)
		are("just before the first wait is over")
		time.Sleep(time.Nanosecond)
		are("once it is", "left")
		time.Sleep(setupWait / 2)
		are("once the second leg's is", "left", "goes on")
		leg("closed")
		x.Close()
		time.Sleep(setupWait)
		are("after a close", "left", "goes on")
	})
}

// A leg that comes just as its exchange's wait runs out is either in time, and the
// owner told nothing, or too late, and the owner told. Catches an owner told of an
// exchange whose leg was taken, which would then end what that leg signs in.
func TestALegAsItsWaitRunsOutIsTakenOrTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		var mu sync.Mutex // the legs and the timers that tell run side by side
		taken, told := map[gss.Key]bool{}, map[gss.Key]bool{}
		x := gss.NewHeldExchanges(setupMax, setupWait, resources.NewBudget("connection state", 1<<20), netip.Addr{}, func(k gss.Key) {
			mu.Lock()
			defer mu.Unlock()
			told[k] = true
		})
		mech := makes(&stalls{f.twoLegs(t)})
		var wg sync.WaitGroup
		for i := range setupMax { // each a leg and a timer at one instant, in either order
			key := gss.Key(fmt.Sprint(i))
			wg.Go(func() {
				if _, _, err := x.Step(t.Context(), key, mech, nil); err != nil {
					t.Errorf("a first leg = %v, want it held", err)
				}
				time.Sleep(setupWait)
				_, _, err := x.Step(t.Context(), key, nil, nil)
				mu.Lock()
				defer mu.Unlock()
				taken[key] = err == nil
			})
		}
		wg.Wait()
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		for key, in := range taken {
			if in == told[key] {
				t.Errorf("exchange %q: its leg was taken: %t, and its owner told it ran out: %t", key, in, told[key])
			}
		}
	})
}

// A leg sent on another connection, to its own Exchanges, finds none under the
// key and leaves the exchange waiting where it was started. Catches a table
// two connections share.
func TestExchangesAreAConnectionsOwn(t *testing.T) {
	f := newFixture(t)
	x, _ := held(setupMax)
	other, _ := held(setupMax)
	rep := f.first(t, x.Step, handle, f.twoLegs(t))
	refused(t, "the leg on another connection", other.Step, handle, nil, rep, gss.ErrNoExchange)
	last(t, x.Step, handle, nil, rep)
}

// An exchange the budget has no room for is refused as short of resources, and
// neither it nor its place is held. Catches one held uncharged, one refused as
// a logon failure, and a place lost to one.
func TestAnExchangeTheBudgetRefusesIsNotHeld(t *testing.T) {
	f := newFixture(t)
	init := f.twoLegs(t)
	b := resources.NewBudget("connection state", init.Size()+1)
	x := gss.NewHeldExchanges(1, setupWait, b, netip.Addr{}, untold)
	refused(t, "a first leg", x.Step, handle, makes(init), nil, gss.ErrTooManyExchanges)
	empty(t, "after it", b)
	refused(t, "its second leg", x.Step, handle, nil, nil, gss.ErrNoExchange)
	last(t, x.Step, handle, makes(gss.Kerberos(f.svc, nfsStep)), firstToken(t, f.twoLegs(t)))
}

// What waits for one address is held to a quarter of the budget, whatever
// connections it comes on: past it a first leg is refused as short of resources,
// while another address's is held, and one that ends makes room. Catches a limit
// for each connection, and one client whose unfinished sign-ins keep every other
// from signing in.
func TestTheExchangesOfAnAddressStopAtAQuarterOfTheBudget(t *testing.T) {
	m := &stalls{newFixture(t).twoLegs(t)}
	waits := func(what string, x *gss.Exchanges) {
		t.Helper()
		if _, _, err := x.Step(t.Context(), handle, makes(m), nil); err != nil {
			t.Errorf("%s = %v, want it held", what, err)
		}
	}
	alone, size := held(1)
	waits("a first leg", alone)
	b := resources.NewBudget("connection state", 4*size.Reserved()) // one for each address
	on := func(client string) *gss.Exchanges {
		x := gss.NewHeldExchanges(setupMax, setupWait, b, netip.MustParseAddr(client), untold)
		t.Cleanup(x.Close)
		return x
	}
	first, second, other := on("192.0.2.1"), on("192.0.2.1"), on("192.0.2.2")
	waits("the address's first", first)
	refused(t, "its second, on another connection", second.Step, handle, makes(m), nil, gss.ErrTooManyExchanges)
	waits("another address's", other)
	first.Drop(handle)
	waits("its second, once its first is gone", second)
	alone.Close()
}

// A later leg whose growth the budget has no room for ends its exchange as short
// of resources, and gives back all it was charged. Catches the growth held
// uncharged, and the first leg's charge kept by an exchange no one can continue.
func TestAnExchangeThatOutgrowsTheBudgetEnds(t *testing.T) {
	f := newFixture(t)
	x, b := held(1)
	rep := f.first(t, x.Step, handle, &late{Mechanism: f.twoLegs(t)})
	rest, err := b.Reserve(1<<20 - b.Reserved())
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "a second leg that keeps its token", x.Step, handle, nil, rep, gss.ErrTooManyExchanges)
	rest.Release()
	empty(t, "after it", b)
	refused(t, "a third leg", x.Step, handle, nil, nil, gss.ErrNoExchange)
	f.first(t, x.Step, handle, f.twoLegs(t))
}

// A leg that leaves its exchange no larger gives up none of its charge: with
// the budget full, someone who asks for one more byte all along never gets it,
// and no leg is refused. Catches a charge given back and taken again, which
// fails a sign-in already held whenever another connection comes between.
func TestAWaitingExchangeKeepsItsCharge(t *testing.T) {
	m := &stalls{newFixture(t).twoLegs(t)}
	alone, size := held(1)
	if _, _, err := alone.Step(t.Context(), handle, makes(m), nil); err != nil {
		t.Fatal(err)
	}
	b := resources.NewBudget("connection state", size.Reserved())
	x := gss.NewHeldExchanges(1, setupWait, b, netip.Addr{}, untold)
	if _, _, err := x.Step(t.Context(), handle, makes(m), nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if r, err := b.Reserve(1); err == nil {
				r.Release()
				t.Error("a byte of the full budget came free while the exchange was held")
				return
			}
		}
	})
	for range 10_000 {
		if _, _, err := x.Step(t.Context(), handle, nil, nil); err != nil {
			t.Errorf("a leg that keeps no more than the last = %v, want it held", err)
			break
		}
	}
	close(stop)
	wg.Wait()
	x.Close()
	empty(t, "after Close", b)
	alone.Close()
}

// NFS's sign-ins, all under the empty key, run at once: one that waits inside
// its leg holds no other back. Catches them sharing one exchange by its key.
func TestOneLegExchangesDoNotShareTheirKey(t *testing.T) {
	f := newFixture(t)
	x := gss.NewExchanges()
	p := pausing(gss.Kerberos(f.svc, nfsStep))
	p.armed = true
	slow, quick := firstToken(t, f.twoLegs(t)), firstToken(t, f.twoLegs(t))
	var wg sync.WaitGroup
	wg.Go(func() { last(t, x.Step, "", makes(p), slow) })
	<-p.in
	last(t, x.Step, "", makes(gss.Kerberos(f.svc, nfsStep)), quick)
	p.out <- struct{}{}
	wg.Wait()
}
