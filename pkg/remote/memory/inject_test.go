package memory_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/remote/remotetest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// wrapped returns a fresh store and a wrapper over it.
func wrapped() (*memory.Store, *memory.Wrapper) {
	s := newStore(remote.ChecksumNone)
	return s, memory.Wrap(s)
}

func putThrough(t *testing.T, w *memory.Wrapper, n remote.Name, body []byte) error {
	t.Helper()
	return w.Put(t.Context(), n, bytes.NewReader(body), int64(len(body)), nil)
}

// stored lists the names the store holds.
func stored(t *testing.T, s *memory.Store) []remote.Name {
	t.Helper()

	page, _, _, err := s.List(t.Context(), "", 1000)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var out []remote.Name
	for _, i := range page {
		out = append(out, i.Name)
	}

	return out
}

// A Fail returns its error as given, on a put, a get and a probe, and never
// reaches the store: nothing is stored and the store records no call.
func TestAFailReturnsItsErrorAndLeavesTheStoreUntouched(t *testing.T) {
	errs := []error{
		remote.ErrNotFound, remote.ErrInvalid, remote.ErrTransient, remote.ErrCorrupt, remote.ErrThrottled,
		&remote.DeniedError{Cause: remote.CauseAccess, Code: "AccessDenied"},
		&remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"},
		&remote.DeniedError{Cause: remote.CauseSize, Code: "EntityTooLarge"},
	}

	for _, want := range errs {
		for _, op := range []string{"put", "get", "health"} {
			t.Run(fmt.Sprintf("%s/%v", op, want), func(t *testing.T) {
				s, w := wrapped()
				w.Inject(memory.Rule{Op: op}, memory.Fail(want))

				before := len(s.Load().Calls)

				var err error

				switch op {
				case "put":
					err = putThrough(t, w, blockA, first)
				case "get":
					_, _, err = w.Get(t.Context(), blockA, remote.Range{})
				case "health":
					err = w.Health(t.Context(), remote.DirGet)
				}

				if err != want {
					t.Errorf("%s under Fail: error %v, want %v as given", op, err, want)
				}

				if got := len(s.Load().Calls); got != before {
					t.Errorf("%s under Fail: the store recorded %d calls, want %d", op, got, before)
				}

				if got := stored(t, s); len(got) != 0 {
					t.Errorf("%s under Fail: the store holds %v, want nothing", op, got)
				}
			})
		}
	}
}

// failing is each effect that fails a put, and how to tell the put it failed
// did what that effect does.
var failing = []struct {
	name   string
	effect func() memory.Effect
	// stored is whether the failed put's block is in the store afterwards.
	stored bool
}{
	{"Fail", func() memory.Effect { return memory.Fail(remote.ErrTransient) }, false},
	{"Lose", memory.Lose, true},
	{"Cut", func() memory.Effect { return memory.Cut(10) }, false},
}

// From counts matching calls from 1: under From n and Count 1 only the nth
// put fails, and under From n and Count 0 every put from the nth does, for
// each effect that fails a call. The nth put's block is stored only under
// Lose.
func TestFromAndCountSelectTheNthCall(t *testing.T) {
	for _, f := range failing {
		for n := 1; n <= 5; n++ {
			for _, count := range []int{1, 0} {
				t.Run(fmt.Sprintf("%s/From%d/Count%d", f.name, n, count), func(t *testing.T) {
					s, w := wrapped()
					w.Inject(memory.Rule{Op: "put", From: n, Count: count}, f.effect())

					for i := 1; i <= 7; i++ {
						name := remote.Name{byte(i)}
						err := putThrough(t, w, name, first)

						wantFail := i == n || (count == 0 && i > n)
						if wantFail != (err != nil) {
							t.Errorf("put %d: error %v, want failed %v", i, err, wantFail)
						}

						if wantFail && !errors.Is(err, remote.ErrTransient) {
							t.Errorf("put %d: error %v, want it to wrap ErrTransient", i, err)
						}

						_, gerr := read(t, s, name)
						if isStored := gerr == nil; isStored != (!wantFail || f.stored) {
							t.Errorf("put %d: stored %v (get: %v), want %v", i, isStored, gerr, !wantFail || f.stored)
						}
					}
				})
			}
		}
	}
}

// The nth get alone fails under From n and Count 1, with Fail and with Cut.
func TestFromSelectsTheNthGet(t *testing.T) {
	for _, eff := range []memory.Effect{memory.Fail(remote.ErrTransient), memory.Cut(10)} {
		for n := 1; n <= 5; n++ {
			s, w := wrapped()
			mustPut(t, s, blockA, first)
			w.Inject(memory.Rule{Op: "get", From: n, Count: 1}, eff)

			for i := 1; i <= 7; i++ {
				if _, err := readThrough(t, w, blockA); (err != nil) != (i == n) {
					t.Errorf("%T From %d: get %d: error %v, want failed %v", eff, n, i, err, i == n)
				}
			}
		}
	}
}

// Removing a rule stops it at once and leaves a rule injected after it
// counting the calls it saw while the first was in force.
func TestRemoveStopsARuleAndLaterRulesKeepCounting(t *testing.T) {
	_, w := wrapped()

	errA, errB := errors.New("rule A"), errors.New("rule B")
	removeA := w.Inject(memory.Rule{Op: "put"}, memory.Fail(errA))
	w.Inject(memory.Rule{Op: "put", From: 3, Count: 1}, memory.Fail(errB))

	if err := putThrough(t, w, blockA, first); err != errA {
		t.Fatalf("put 1: error %v, want rule A's", err)
	}

	removeA()
	removeA()

	for i, want := range []error{nil, errB, nil} {
		if err := putThrough(t, w, blockA, first); err != want {
			t.Errorf("put %d after removing A: error %v, want %v", i+2, err, want)
		}
	}
}

// Two Fails on one call: the first injected is the one the caller gets.
func TestTheFirstFailInjectedWins(t *testing.T) {
	_, w := wrapped()

	errA, errB := errors.New("rule A"), errors.New("rule B")
	w.Inject(memory.Rule{}, memory.Fail(errA))
	w.Inject(memory.Rule{}, memory.Fail(errB))

	if err := putThrough(t, w, blockA, first); err != errA {
		t.Errorf("put under two Fails: error %v, want the first injected's", err)
	}
}

// A lost reply leaves the block stored and listed, and the put failed
// wrapping ErrTransient.
func TestALostReplyLeavesTheBlockStored(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put"}, memory.Lose())

	err := putThrough(t, w, blockA, first)
	if !errors.Is(err, remote.ErrTransient) {
		t.Fatalf("put under Lose: error %v, want ErrTransient", err)
	}

	if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("get after a lost reply: %d bytes, %v, want the %d bytes put", len(got), err, len(first))
	}

	if got := stored(t, s); len(got) != 1 || got[0] != blockA {
		t.Errorf("listing after a lost reply: %v, want [%x]", got, blockA)
	}
}

// A Lose on a put the store refuses returns the store's error, not a lost
// reply.
func TestALoseOnARefusedPutReturnsTheStoresError(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put"}, memory.Lose())

	err := w.Put(t.Context(), blockA, bytes.NewReader(first), int64(len(first))+1, nil)
	checkErr(t, "a put declared one byte long under Lose", err, remote.ErrInvalid)

	if _, err := read(t, s, blockA); !errors.Is(err, remote.ErrNotFound) {
		t.Errorf("get after a refused put under Lose: error %v, want ErrNotFound", err)
	}
}

// A cut put stores nothing under its name, whatever byte it is cut at, and
// fails wrapping ErrTransient; a body shorter than the cut is stored whole.
func TestACutPutStoresNothing(t *testing.T) {
	for _, after := range []int64{0, 1, int64(len(first)) / 2, int64(len(first))} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			s, w := wrapped()
			w.Inject(memory.Rule{Op: "put"}, memory.Cut(after))

			if err := putThrough(t, w, blockA, first); !errors.Is(err, remote.ErrTransient) {
				t.Errorf("put cut after %d bytes: error %v, want ErrTransient", after, err)
			}

			if _, err := read(t, s, blockA); !errors.Is(err, remote.ErrNotFound) {
				t.Errorf("get after a put cut at %d: error %v, want ErrNotFound", after, err)
			}

			if got := stored(t, s); len(got) != 0 {
				t.Errorf("listing after a put cut at %d: %v, want nothing", after, got)
			}
		})
	}

	// A body that reports its end with its last bytes is cut at its length too.
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put"}, memory.Cut(int64(len(first))))

	if err := w.Put(t.Context(), blockA, iotest.DataErrReader(bytes.NewReader(first)), int64(len(first)), nil); !errors.Is(err, remote.ErrTransient) {
		t.Errorf("put whose last Read ends it, cut at its length: error %v, want ErrTransient", err)
	}

	if _, err := read(t, s, blockA); !errors.Is(err, remote.ErrNotFound) {
		t.Errorf("get after that cut put: error %v, want ErrNotFound", err)
	}

	s, w = wrapped()
	w.Inject(memory.Rule{Op: "put"}, memory.Cut(int64(len(first))+1))

	if err := putThrough(t, w, blockA, first); err != nil {
		t.Errorf("put of %d bytes cut after %d: %v, want stored", len(first), len(first)+1, err)
	}

	if got, err := read(t, s, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("get of a put shorter than its cut: %d bytes, %v, want the block whole", len(got), err)
	}
}

// A cut get's reader yields exactly the bytes before the cut, then fails
// wrapping ErrTransient, a cut at the block's length included; closing it ends
// the get in the store's record.
func TestACutGetFailsAfterExactlyItsBytes(t *testing.T) {
	for _, after := range []int{0, 1, 37, len(first) - 1, len(first)} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			s, w := wrapped()
			mustPut(t, s, blockA, first)
			w.Inject(memory.Rule{Op: "get"}, memory.Cut(int64(after)))

			got, err := readThrough(t, w, blockA)
			if !errors.Is(err, remote.ErrTransient) {
				t.Errorf("reading a get cut after %d bytes: error %v, want ErrTransient", after, err)
			}

			if !bytes.Equal(got, first[:after]) {
				t.Errorf("a get cut after %d bytes yielded %d bytes, want the block's first %d", after, len(got), after)
			}

			if l := s.Load(); l.InFlight != 0 {
				t.Errorf("InFlight after a cut get's reader closed: %d, want 0", l.InFlight)
			}
		})
	}
}

// A short get's reader yields exactly the bytes before its end, then io.EOF
// with no error, a body shorter than the cut yielded whole; closing it ends
// the get in the store's record.
func TestAShortGetEndsAfterExactlyItsBytes(t *testing.T) {
	for _, after := range []int{0, 1, 37, len(first) - 1, len(first), len(first) + 1} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			s, w := wrapped()
			mustPut(t, s, blockA, first)
			w.Inject(memory.Rule{Op: "get"}, memory.Short(int64(after)))

			got, err := readThrough(t, w, blockA)
			if err != nil {
				t.Errorf("reading a get short after %d bytes: error %v, want none", after, err)
			}

			if want := first[:min(after, len(first))]; !bytes.Equal(got, want) {
				t.Errorf("a get short after %d bytes yielded %d bytes, want the block's first %d", after, len(got), len(want))
			}

			if l := s.Load(); l.InFlight != 0 {
				t.Errorf("InFlight after a short get's reader closed: %d, want 0", l.InFlight)
			}
		})
	}
}

// gatedReader closes entered on its first Read, then blocks there until
// release closes and yields r. A put over it is in the store's call, and in
// its record of calls in flight, once entered closes, since the store records
// a put before it reads its body.
type gatedReader struct {
	r       io.Reader
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (g *gatedReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.entered)
		<-g.release
	})

	return g.r.Read(p)
}

// backstop bounds every wait on an event, so a hang fails the test.
const backstop = 30 * time.Second

// heldPut starts a put of first under n through st that stays in the store's
// call until release closes, and returns once the store is reading its body,
// with the channel its result arrives on. A put that returns before that fails
// the test with its error.
func heldPut(t *testing.T, st remote.Store, n remote.Name, release <-chan struct{}) <-chan error {
	t.Helper()

	g := &gatedReader{r: bytes.NewReader(first), entered: make(chan struct{}), release: release}
	done := make(chan error, 1)

	go func() { done <- st.Put(t.Context(), n, g, int64(len(first)), nil) }()

	select {
	case <-g.entered:
	case err := <-done:
		t.Fatalf("put of %x returned %v before the store read its body", n[:1], err)
	case <-time.After(backstop):
		t.Fatalf("put of %x never reached the store", n[:1])
	}

	return done
}

// A When reading the store's record of calls in flight, as the call enters,
// fails the put that finds eight in flight and lets every earlier one through.
// The held puts go through the wrapper, or straight to the store so the
// wrapper never sees them: the condition is the store's record, which counts
// both alike.
func TestAWhenOnTheStoresLoadFailsAPutPastEightInFlight(t *testing.T) {
	for _, c := range []struct {
		name   string
		direct bool
		held   int
	}{{"through the wrapper", false, 8}, {"straight to the store", true, 16}} {
		t.Run(c.name, func(t *testing.T) {
			s, w := wrapped()
			w.Inject(memory.Rule{Op: "put", When: func(memory.Match) bool { return s.Load().InFlight >= 8 }}, memory.Fail(remote.ErrThrottled))

			release := make(chan struct{})
			stop := sync.OnceFunc(func() { close(release) })
			t.Cleanup(stop)

			var st remote.Store = w
			if c.direct {
				st = s
			}

			var held []<-chan error
			for i := 1; i <= c.held; i++ {
				held = append(held, heldPut(t, st, remote.Name{byte(i)}, release))
			}

			if err := putThrough(t, w, remote.Name{0xff}, first); !errors.Is(err, remote.ErrThrottled) {
				t.Errorf("a put through the wrapper with %d in flight: error %v, want ErrThrottled", c.held, err)
			}

			stop()

			for i, done := range held {
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("held put %d of %d: %v, want stored", i+1, c.held, err)
					}
				case <-time.After(backstop):
					t.Fatalf("held put %d never returned after its release", i+1)
				}
			}
		})
	}
}

// A When on Attempt fails only a name's first put.
func TestAWhenOnTheAttemptFailsOnlyANamesFirstPut(t *testing.T) {
	_, w := wrapped()
	w.Inject(memory.Rule{Op: "put", When: func(m memory.Match) bool { return m.Attempt == 1 }}, memory.Fail(remote.ErrTransient))

	for _, step := range []struct {
		name remote.Name
		fail bool
	}{{blockA, true}, {blockA, false}, {remote.Name{0xb}, true}, {remote.Name{0xb}, false}, {blockA, false}} {
		if err := putThrough(t, w, step.name, first); (err != nil) != step.fail {
			t.Errorf("put of %x: error %v, want failed %v", step.name[:1], err, step.fail)
		}
	}
}

// A rule on a name matches and counts only the calls naming it.
func TestARuleOnANameCountsOnlyThatName(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put", Name: blockA, From: 2}, memory.Fail(remote.ErrTransient))

	blockB := remote.Name{0xb}
	for i, step := range []struct {
		name remote.Name
		fail bool
	}{{blockA, false}, {blockB, false}, {blockB, false}, {blockA, true}} {
		if err := putThrough(t, w, step.name, first); (err != nil) != step.fail {
			t.Errorf("put %d, of %x: error %v, want failed %v", i+1, step.name[:1], err, step.fail)
		}
	}

	if _, err := read(t, s, blockB); err != nil {
		t.Errorf("get of the name the rule does not name: %v, want stored", err)
	}
}

// A rule on one direction's probe fails that probe and passes the other's;
// removing it passes both, and a rule of no direction fails both.
func TestAProbeRuleFailsOneDirection(t *testing.T) {
	for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
		other := remote.DirGet
		if d == remote.DirGet {
			other = remote.DirPut
		}

		_, w := wrapped()
		remove := w.Inject(memory.Rule{Op: "health", Dir: d}, memory.Fail(remote.ErrTransient))

		if err := w.Health(t.Context(), d); !errors.Is(err, remote.ErrTransient) {
			t.Errorf("probe %d under its rule: %v, want ErrTransient", d, err)
		}

		if err := w.Health(t.Context(), other); err != nil {
			t.Errorf("probe %d under a rule on %d: %v, want nil", other, d, err)
		}

		remove()

		for _, dd := range []remote.Direction{d, other} {
			if err := w.Health(t.Context(), dd); err != nil {
				t.Errorf("probe %d after removing the rule: %v, want nil", dd, err)
			}
		}
	}

	_, w := wrapped()
	w.Inject(memory.Rule{Op: "health"}, memory.Fail(remote.ErrTransient))

	for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
		if err := w.Health(t.Context(), d); !errors.Is(err, remote.ErrTransient) {
			t.Errorf("probe %d under a rule of no direction: %v, want ErrTransient", d, err)
		}
	}
}

// Inject refuses an effect on an operation it cannot apply to, naming both.
func TestInjectPanicsOnAnEffectItsOpCannotTake(t *testing.T) {
	for _, c := range []struct {
		rule   memory.Rule
		effect memory.Effect
		want   []string
	}{
		{memory.Rule{Op: "get"}, memory.Lose(), []string{"Lose", "get"}},
		{memory.Rule{Op: "health"}, memory.Lose(), []string{"Lose", "health"}},
		{memory.Rule{Op: "health"}, memory.Cut(1), []string{"Cut", "health"}},
		{memory.Rule{Op: "put"}, memory.Short(1), []string{"Short", "put"}},
		{memory.Rule{Op: "health"}, memory.Short(1), []string{"Short", "health"}},
		{memory.Rule{Op: "delete"}, memory.Fail(remote.ErrTransient), []string{"Fail", "delete"}},
		{memory.Rule{Op: "put", Dir: remote.DirPut}, memory.Fail(remote.ErrTransient), []string{"Fail", "put"}},
		{memory.Rule{Op: "put", From: -1}, memory.Lose(), []string{"Lose", "From -1"}},
		{memory.Rule{Op: "health", Name: blockA}, memory.Fail(remote.ErrTransient), []string{"Fail", "health"}},
		{memory.Rule{}, nil, []string{"nil Effect"}},
		{memory.Rule{Op: "put"}, memory.Flip(0), []string{"Flip", "put"}},
		{memory.Rule{Op: "health"}, memory.Flip(0), []string{"Flip", "health"}},
		{memory.Rule{Op: "get"}, memory.Hold(memory.End, make(chan struct{})), []string{"Hold", "get"}},
		{memory.Rule{Op: "health"}, memory.Hold(memory.End, make(chan struct{})), []string{"Hold", "health"}},
		{memory.Rule{Op: "health"}, memory.Hold(1, make(chan struct{})), []string{"Hold", "health"}},
		{memory.Rule{Op: "health"}, memory.Link(sim.NewTestClock(epoch), 0, 0), []string{"Link", "health"}},
	} {
		_, w := wrapped()

		func() {
			defer func() {
				msg := fmt.Sprint(recover())
				for _, want := range c.want {
					if !strings.Contains(msg, want) {
						t.Errorf("Inject(%+v, %T): panic %q, want it to name %q", c.rule, c.effect, msg, want)
					}
				}
			}()

			w.Inject(c.rule, c.effect)
		}()
	}
}

// Under Op "" an effect matches only the calls it applies to: a Lose lets a
// get through untouched and uncounted, and fires on the next put.
func TestAnEmptyOpMatchesOnlyTheCallsTheEffectTakes(t *testing.T) {
	s, w := wrapped()
	mustPut(t, s, blockA, first)
	w.Inject(memory.Rule{Count: 1}, memory.Lose())

	if got, err := readThrough(t, w, blockA); err != nil || !bytes.Equal(got, first) {
		t.Errorf("get under a Lose of no op: %d bytes, %v, want the block whole", len(got), err)
	}

	if err := putThrough(t, w, remote.Name{0xb}, first); !errors.Is(err, remote.ErrTransient) {
		t.Errorf("first put under a Lose of Count 1: %v, want ErrTransient", err)
	}
}

func readThrough(t *testing.T, w *memory.Wrapper, n remote.Name) ([]byte, error) {
	t.Helper()

	r, _, err := w.Get(t.Context(), n, remote.Range{})
	if err != nil {
		return nil, err
	}

	got, err := io.ReadAll(r)
	if cerr := r.Close(); err == nil {
		err = cerr
	}

	return got, err
}

// Twenty concurrent puts under Count 3: exactly three fail, and only the
// others reach the store.
func TestCountHoldsUnderConcurrentCalls(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{Op: "put", Count: 3}, memory.Fail(remote.ErrTransient))

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed int
	)

	for i := range 20 {
		wg.Go(func() {
			if err := putThrough(t, w, remote.Name{byte(i)}, first); err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	if failed != 3 {
		t.Errorf("twenty concurrent puts under Count 3: %d failed, want 3", failed)
	}

	if got := stored(t, s); len(got) != 17 {
		t.Errorf("blocks stored after twenty puts under Count 3: %d, want 17", len(got))
	}
}

// A closed store refuses before any fault: a Fail on every call does not hide
// ErrInvalid after Close.
func TestAClosedStoreRefusesBeforeAFault(t *testing.T) {
	s, w := wrapped()
	w.Inject(memory.Rule{}, memory.Fail(remote.ErrTransient))

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := putThrough(t, w, blockA, first); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("put after Close under Fail: %v, want ErrInvalid", err)
	}

	if _, _, err := w.Get(t.Context(), blockA, remote.Range{}); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("get after Close under Fail: %v, want ErrInvalid", err)
	}

	if err := w.Health(t.Context(), remote.DirGet); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("probe after Close under Fail: %v, want ErrInvalid", err)
	}
}

// The wrapper passes the conformance suite with rules injected that never
// fire, on every wrapper over the namespace: a rule that matches nothing
// changes nothing it passes through. With nothing injected, TestConformance
// holds it.
func TestConformanceUnderARuleThatNeverFires(t *testing.T) {
	never := func(w remote.Store) remote.Store {
		w.(*memory.Wrapper).Inject(memory.Rule{When: func(memory.Match) bool { return false }}, memory.Fail(remote.ErrTransient))
		w.(*memory.Wrapper).Inject(memory.Rule{Name: remote.Name{0xff, 0xfe}}, memory.Cut(0)) // a name no row of remotetest puts

		return w
	}

	remotetest.Run(t, func(t *testing.T) remotetest.Subject {
		s := newStore(remote.ChecksumCRC32C)
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})

		sub := subject(s)
		sub.Store = never(sub.Store)

		reopen := sub.Reopen
		sub.Reopen = func(ctx context.Context) (remote.Store, error) {
			st, err := reopen(ctx)
			if err != nil {
				return nil, err
			}

			return never(st), nil
		}

		return sub
	})
}

// A range of no bytes is refused before any fault, as before any request: a
// Fail on every call does not hide ErrInvalid.
func TestAnEmptyRangeRefusesBeforeAFault(t *testing.T) {
	_, w := wrapped()
	w.Inject(memory.Rule{}, memory.Fail(remote.ErrTransient))

	for _, r := range []remote.Range{{Off: 1}, {Off: -1, Len: 1}} {
		if _, _, err := w.Get(t.Context(), blockA, r); !errors.Is(err, remote.ErrInvalid) || errors.Is(err, remote.ErrTransient) {
			t.Errorf("get of %+v under Fail: %v, want ErrInvalid alone", r, err)
		}
	}
}

// A put the store refuses before reading its body is refused before any
// fault, as before any byte is sent: a Fail on every call does not hide
// ErrInvalid, and the refused put uses up no rule's Count.
func TestARefusedPutRefusesBeforeAFault(t *testing.T) {
	body := []byte("block")
	for _, c := range []struct {
		name string
		body io.Reader
		size int64
		sum  []byte
	}{
		{"no body", nil, 0, sumOf(remote.ChecksumCRC32C, nil)},
		{"a negative size", bytes.NewReader(body), -1, sumOf(remote.ChecksumCRC32C, body)},
		{"a checksum of the wrong length", bytes.NewReader(body), int64(len(body)), []byte{1}},
	} {
		w := memory.Wrap(newStore(remote.ChecksumCRC32C))
		w.Inject(memory.Rule{Count: 1}, memory.Fail(remote.ErrTransient))

		if err := w.Put(t.Context(), blockA, c.body, c.size, c.sum); !errors.Is(err, remote.ErrInvalid) || errors.Is(err, remote.ErrTransient) {
			t.Errorf("put with %s under Fail: %v, want ErrInvalid alone", c.name, err)
		}

		err := w.Put(t.Context(), blockA, bytes.NewReader(body), int64(len(body)), sumOf(remote.ChecksumCRC32C, body))
		if !errors.Is(err, remote.ErrTransient) {
			t.Errorf("first accepted put after a put with %s: %v, want the rule's ErrTransient", c.name, err)
		}
	}
}
