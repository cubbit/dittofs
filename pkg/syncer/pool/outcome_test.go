package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
	"github.com/cubbit/dittofs/pkg/transform"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The failure window, RFC 3 §2.10's.
const window = pool.FailureWindow

// trafficBlock is the size of each block traffic uploads, and cutAt where a
// reset cuts its body: past the header, before its end.
const (
	trafficBlock = 1000
	cutAt        = trafficBlock / 2
)

// traffic is a caller that uploads, or fetches, once per period until
// stopped.
type traffic struct {
	stop  chan struct{}
	ended chan struct{}
	once  sync.Once
	calls atomic.Int64
	ok    atomic.Int64
}

// end stops t's caller and returns once it has, with its calls and how many
// returned nil. It may be called more than once.
func (tr *traffic) end() (calls, ok int64) {
	tr.once.Do(func() { close(tr.stop) })
	<-tr.ended
	return tr.calls.Load(), tr.ok.Load()
}

// every runs one each period from now, the first at once, until the
// traffic ends: the caller's own loop, on the bubble's clock. t's cleanup
// ends it, so a test that fails first does not leave it running.
func every(t *testing.T, period time.Duration, one func(i int) error) *traffic {
	tr := &traffic{stop: make(chan struct{}), ended: make(chan struct{})}
	t.Cleanup(func() { tr.end() })
	go func() {
		defer close(tr.ended)
		for i := 0; ; i++ {
			tr.calls.Add(1)
			if one(i) == nil {
				tr.ok.Add(1)
			}
			select {
			case <-tr.stop:
				return
			case <-time.After(period):
			}
		}
	}()
	return tr
}

// uploads uploads a fresh block to m once per period, each put through
// attempt(p), or p's own attempt when attempt is nil.
func uploads(t *testing.T, m member, period time.Duration, attempt func(p syncertest.Put) func(context.Context, remote.Meter) error) *traffic {
	se := m.suite(t)
	return every(t, period, func(i int) error {
		p := blockOf(se, i, 1, trafficBlock)
		a := p.Attempt
		if attempt != nil {
			a = attempt(p)
		}
		return m.f.Upload(t.Context(), p.Name, 1, a)
	})
}

// fetches fetches name, whole, from m once per period.
func fetches(t *testing.T, m member, name remote.Name, period time.Duration) *traffic {
	return every(t, period, func(int) error {
		for _, err := range m.f.Fetch(context.Background(), name, nil, nil) {
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// trafficBytes is the body of a one-chunk block a row puts.
var trafficBytes = bytes.Repeat([]byte{1}, trafficBlock)

// offBeat is a put period off the whole-second grid that shared probes and
// most turns fall on: a put lands on the instant of a re-admission only when
// a backoff plus the gap inside its probe pair is a multiple of 73 s, the
// least common multiple of 730 ms and a second, which none of 10 s × 2^k to
// 15 minutes is. A put on that instant counts, and would turn the store again
// before a poll sees it healthy.
const offBeat = 730 * time.Millisecond

// denied is a store's refusal of cause c.
func denied(c remote.Cause) error {
	return &remote.DeniedError{Cause: c, Code: "Denied" + c.String()}
}

// isCause reports whether err carries want: a *remote.DeniedError of want's
// cause when want is one, else want itself through errors.Is.
func isCause(err, want error) bool {
	var wd *remote.DeniedError
	if errors.As(want, &wd) {
		var d *remote.DeniedError
		return errors.As(err, &d) && d.Cause == wd.Cause
	}
	return errors.Is(err, want)
}

// "§2.8 failure window" and "§2.8 shared probe" for a window trip: every put
// of the newer of two stores on one key failing, its puts reset mid-body
// included, turns it put-unhealthy once its failures span the window, with
// that failure's class as its cause, while the shared probe, which calls the
// older store, passes throughout; it stays get-healthy and the older store
// healthy. The shared probe passing over its backoff leaves it unhealthy; its
// own two put probes, sent as its backoff ends, re-admit it, one interval
// after it turned, two after a denial, and a put then succeeds (RFC 3 §2.8).
func TestFailureWindowTurnsOnlyItsDirection(t *testing.T) {
	for _, c := range []struct {
		name    string
		effect  memory.Effect
		cause   error
		backoff time.Duration
	}{
		{"transient", memory.Fail(remote.ErrTransient), remote.ErrTransient, backoff1},
		{"reset mid-body", memory.Cut(cutAt), remote.ErrTransient, backoff1},
		{"corrupt put", memory.Fail(remote.ErrCorrupt), remote.ErrCorrupt, backoff1},
		{"denied", memory.Fail(denied(remote.CauseAccess)), denied(remote.CauseAccess), 2 * interval},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				a := r.join(t, "a", "g", sharedKey, nil)
				b := r.join(t, "b", "g", sharedKey, nil)
				undo := b.w.Inject(memory.Rule{Op: "put"}, c.effect)

				start := r.clock.Elapsed()
				tr := uploads(t, b, time.Second, nil)
				turned := r.turnedAt(t, b, remote.DirPut, start+window+2*interval)
				undo()
				if _, ok := tr.end(); ok != 0 {
					t.Fatalf("%d puts succeeded while every put failed", ok)
				}
				if turned < start+window-pollStep || turned > start+window+interval {
					t.Errorf("put turned at %v, want within an interval past the window, %v after the first put at %v", turned, window, start)
				}
				if err := b.f.Health(remote.DirPut); !isCause(err, c.cause) {
					t.Errorf("b's Health(put) = %v, want its cause %v", err, c.cause)
				}
				if !b.f.Healthy(remote.DirGet) {
					t.Errorf("b's get unhealthy for put failures: %v", b.f.Health(remote.DirGet))
				}
				if !a.f.Healthy(remote.DirPut) {
					t.Errorf("a's put unhealthy for b's failures: %v", a.f.Health(remote.DirPut))
				}
				if es := r.log.of("b", remote.DirPut); len(es) != 0 {
					t.Fatalf("b probed %+v before its backoff ran, want no probe: the shared probe calls a", es)
				}

				r.sleepTo(turned + c.backoff - pollStep)
				if b.f.Healthy(remote.DirPut) {
					t.Fatalf("b's put re-admitted at %v, before its backoff of %v ran", r.clock.Elapsed(), c.backoff)
				}
				healed := r.healedAt(t, b, remote.DirPut, turned+c.backoff+interval)
				if healed > turned+c.backoff+pollStep {
					t.Errorf("b's put re-admitted at %v, want as its backoff of %v after %v ends", healed, c.backoff, turned)
				}
				es := r.log.of("b", remote.DirPut)
				if len(es) != pool.ProbesToTurn || es[0].in < turned+c.backoff-pollStep || es[1].in != es[0].in {
					t.Fatalf("b's put probes %+v, want its own pair as its backoff ends", es)
				}
				// The shared probe runs at least once an interval, ahead of own
				// probes due with it, so between the turn, a backoff before b's
				// own pair, and that pair it passed at least once.
				var shared bool
				for _, e := range r.log.all() {
					if e.store == "b" && e.dir == remote.DirPut {
						break
					}
					shared = shared || e.store == "a" && e.dir == remote.DirPut && e.in >= es[0].in-c.backoff
				}
				if !shared {
					t.Errorf("no shared probe of a passed between b's turn and its own pair at %v, want one that left b unhealthy", es[0].in)
				}
				p := blockOf(b.suite(t), 1<<10, 1, trafficBlock)
				if err := b.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
					t.Errorf("a put once re-admitted = %v, want nil", err)
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// Every put of a store reset mid-body, while its put probe passes, turns it
// again a window after each re-admission, a re-trip within the flap window:
// its backoff doubles each time, one interval, then two, then four
// (RFC 3 §2.8, §2.10).
func TestCutPutsBackOffOnEachRetrip(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		b.w.Inject(memory.Rule{Op: "put"}, memory.Cut(cutAt))
		start := r.clock.Elapsed()
		uploads(t, b, time.Second, nil)

		turned := r.turnedAt(t, b, remote.DirPut, start+window+2*interval)
		for _, backoff := range []time.Duration{backoff1, 2 * backoff1, 4 * backoff1} {
			healed := r.healedAt(t, b, remote.DirPut, turned+backoff+interval)
			if healed < turned+backoff-pollStep || healed > turned+backoff+pollStep {
				t.Errorf("b's put re-admitted at %v after its turn at %v, want as its backoff of %v ends", healed, turned, backoff)
			}
			turned = r.turnedAt(t, b, remote.DirPut, healed+window+2*interval)
		}
		r.log.noOverlap(t)
	})
}

// Each ended try hands health the instant it started, a retry its own, so
// health can tell a try dispatched before the last re-admission from one
// dispatched since (RFC 3 §2.8).
func TestAnOutcomeCarriesItsTrysStart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		m := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		var starts []time.Duration
		pool.SetOutcomeHook(r.s, pool.UploadHalf, func(o pool.Outcome) { starts = append(starts, o.Start) })
		defer m.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(remote.ErrTransient))()
		r.sleepTo(interval + offBeat)
		sent := r.clock.Elapsed()
		p := blockOf(m.suite(t), 0, 1, trafficBlock)
		if err := m.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload = %v, want nil after one retry", err)
		}
		if len(starts) != 2 || starts[0] != sent || starts[1] <= sent {
			t.Errorf("tries started at %v, want two: the first at %v, when the put was sent, and its retry after", starts, sent)
		}
	})
}

// Every put held by the store until its caller's ctx ends, for twice the
// window, leaves the store put-healthy, each ended try reaching health as an
// uncounted failure (RFC 3 §2.8).
func TestCallerCancelLeavesTheStoreHealthy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		m := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		var failed, counted atomic.Int64
		pool.SetOutcomeHook(r.s, pool.UploadHalf, func(o pool.Outcome) {
			if !o.OK {
				failed.Add(1)
			}
			if o.Counts {
				counted.Add(1)
			}
		})
		defer m.w.Inject(memory.Rule{Op: "put"}, memory.Hold(memory.End, make(chan struct{})))()
		se := m.suite(t)
		tr := every(t, time.Second, func(i int) error {
			p := blockOf(se, i, 1, trafficBlock)
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			return m.f.Upload(ctx, p.Name, 1, p.Attempt)
		})
		end := r.clock.Elapsed() + 2*window
		for r.clock.Elapsed() < end {
			r.sleepTo(r.clock.Elapsed() + time.Second)
			if !m.f.Healthy(remote.DirPut) {
				tr.end()
				t.Fatalf("put unhealthy at %v with every put cancelled by its caller: %v", r.clock.Elapsed(), m.f.Health(remote.DirPut))
			}
		}
		calls, ok := tr.end()
		if ok != 0 || failed.Load() < int64(window/time.Second) || counted.Load() != 0 {
			t.Errorf("%d calls, %d succeeded, %d failed outcomes, %d counted; want every call cancelled, each an uncounted failure, a window's %d at least", calls, ok, failed.Load(), counted.Load(), window/time.Second)
		}
	})
}

// Every put of a store whose put probe passes failing for the window with an
// error that does not count toward health, or every fetch failing so with a
// fetch's ErrCorrupt, leaves both its directions healthy throughout (RFC 3
// §2.8).
func TestNonCountingFailuresLeaveTheStoreHealthy(t *testing.T) {
	local := errors.New("the caller's own disk failed")
	for _, c := range []struct {
		name string
		dir  remote.Direction
		// fault arms the failure on m; attempt, when set, replaces each put's.
		fault   func(m member) (undo func())
		attempt func(p syncertest.Put) func(context.Context, remote.Meter) error
	}{
		{name: "not found", dir: remote.DirPut, fault: func(m member) func() {
			return m.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrNotFound))
		}},
		{name: "throttled", dir: remote.DirPut, fault: func(m member) func() {
			return m.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrThrottled))
		}},
		{name: "fetch corrupt", dir: remote.DirGet, fault: func(m member) func() {
			return m.w.Inject(memory.Rule{Op: "get"}, memory.Fail(remote.ErrCorrupt))
		}},
		{name: "local", dir: remote.DirPut, attempt: func(syncertest.Put) func(context.Context, remote.Meter) error {
			return func(context.Context, remote.Meter) error { return local }
		}},
		{name: "material unavailable", dir: remote.DirPut, attempt: func(syncertest.Put) func(context.Context, remote.Meter) error {
			return func(context.Context, remote.Meter) error {
				return fmt.Errorf("encode: %w", keys.ErrMaterialUnavailable)
			}
		}},
		{name: "material destroyed", dir: remote.DirPut, attempt: func(syncertest.Put) func(context.Context, remote.Meter) error {
			return func(context.Context, remote.Meter) error {
				return fmt.Errorf("encode: %w", keys.ErrMaterialDestroyed)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				m := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
				name, _, _ := m.putBlock(t, 1)
				if c.fault != nil {
					defer c.fault(m)()
				}
				var tr *traffic
				if c.dir == remote.DirGet {
					tr = fetches(t, m, name, time.Second)
				} else {
					tr = uploads(t, m, time.Second, c.attempt)
				}
				end := r.clock.Elapsed() + 2*window
				for r.clock.Elapsed() < end {
					r.sleepTo(r.clock.Elapsed() + time.Second)
					for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
						if !m.f.Healthy(d) {
							tr.end()
							t.Fatalf("direction %d unhealthy at %v: %v", d, r.clock.Elapsed(), m.f.Health(d))
						}
					}
				}
				if calls, ok := tr.end(); ok != 0 || calls < pool.ProbesToTurn {
					t.Errorf("%d calls, %d succeeded, want calls over %v, every one failing", calls, ok, 2*window)
				}
			})
		})
	}
}

// "§1.3 destroyed material": every fetch of a block whose chain's material
// the in-memory key provider reports destroyed fails, unretried, with the
// transforms' ErrMaterialDestroyed and never ErrCorrupt, for twice the
// window, and the store stays get-healthy (RFC 3 §1.3, §2.8).
func TestDestroyedMaterialLeavesTheStoreGetHealthy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		m := r.joinEncrypted(t, "a")
		p := m.suitePut(chunksOf([]remote.Chunk{{Hash: sha256.Sum256(trafficBytes), Bytes: trafficBytes}}))
		if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Fatalf("put through the codec = %v, want nil", err)
		}
		name, census := p.Name, p.Census() // an encrypted block decodes only with its census
		id, err := m.keys.Current(t.Context(), codecNS, keys.KindDataKey)
		if err != nil {
			t.Fatalf("Current = %v, want nil", err)
		}
		m.keys.Destroy(id)
		before := callsOf(m.mem, "get")

		var fetched int
		end := r.clock.Elapsed() + 2*window
		for r.clock.Elapsed() < end {
			var errs []error
			for _, err := range m.f.Fetch(t.Context(), name, nil, census) {
				if err != nil {
					errs = append(errs, err)
				}
			}
			fetched++
			if len(errs) == 0 {
				t.Fatalf("fetch %d yielded no error, want keys.ErrMaterialDestroyed", fetched)
			}
			for _, err := range errs {
				if !errors.Is(err, keys.ErrMaterialDestroyed) || errors.Is(err, remote.ErrCorrupt) {
					t.Fatalf("fetch %d: %v, want keys.ErrMaterialDestroyed and not remote.ErrCorrupt", fetched, err)
				}
			}
			if !m.f.Healthy(remote.DirGet) {
				t.Fatalf("get unhealthy at %v for destroyed material: %v", r.clock.Elapsed(), m.f.Health(remote.DirGet))
			}
			r.sleepTo(r.clock.Elapsed() + time.Second)
		}
		if got := callsOf(m.mem, "get") - before; got != fetched {
			t.Errorf("%d gets reached the store for %d fetches, want one each: a destroyed material is not retried", got, fetched)
		}
	})
}

// A put failing with an error that counts toward health brings its group's
// shared probe forward to the moment it failed, and a second one within an
// interval of the first does not; a failure that does not count brings
// nothing forward (RFC 3 §2.8).
func TestCountingFailureBringsTheProbeForward(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := a.suite(t)
		put := func(i int, err error) {
			t.Helper()
			undo := a.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(err))
			defer undo()
			p := blockOf(se, i, 1, trafficBlock)
			_ = a.f.Upload(t.Context(), p.Name, 1, p.Attempt) // its outcome, not its error, is the row's
		}
		const (
			first   = interval + interval/2 // between two scheduled probes
			second  = first + time.Second
			notOnce = first + 2*interval + 2*time.Second // between the forward probe's next two
		)
		r.sleepTo(first)
		put(1, remote.ErrTransient)
		r.sleepTo(second)
		put(2, remote.ErrTransient)
		r.sleepTo(notOnce)
		put(3, remote.ErrNotFound)
		r.sleepTo(first + 3*interval - time.Second)

		var ins []time.Duration
		for _, e := range r.log.of("a", remote.DirPut) {
			ins = append(ins, e.in)
		}
		want := []time.Duration{interval, first, first + interval, first + 2*interval}
		if fmt.Sprint(ins) != fmt.Sprint(want) {
			t.Errorf("put probes at %v, want %v: brought forward once, by the first counting failure", ins, want)
		}
		if es := r.log.of("a", remote.DirGet); len(es) != 4 {
			t.Errorf("get probes %+v, want one per interval, none brought forward by a put", es)
		}
	})
}

// "§2.8 re-admission backoff" under a denial: every put of a store denied
// while its put probe passes turns it by the window, then re-admits it after
// two intervals, four, eight and so on to 15 minutes, each re-admission
// letting exactly one put reach the store, the first after it, whose denial
// turns it at once. The denial lifted, the next put succeeds and n returns to
// one, so a later denial turns it by the window again and is re-admitted
// after two intervals (RFC 3 §2.8).
func TestReadmissionBacksOffUnderADenial(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		var tries atomic.Int64
		pool.SetOutcomeHook(r.s, pool.UploadHalf, func(pool.Outcome) { tries.Add(1) })
		deny := func() func() { return b.w.Inject(memory.Rule{Op: "put"}, memory.Fail(denied(remote.CauseAccess))) }
		undo := deny()
		tr := uploads(t, b, offBeat, nil)
		defer func() { tr.end() }()

		defer func() {
			if t.Failed() {
				t.Logf("b's put probes: %+v", r.log.of("b", remote.DirPut))
			}
		}()
		turned := r.turnedAt(t, b, remote.DirPut, window+2*interval)
		before := tries.Load()
		for k, want := 1, 2*interval; ; k++ {
			if want == pool.ReadmitCap {
				undo() // lifted before the last re-admission, whose next put then succeeds
			}
			healed := r.healedAt(t, b, remote.DirPut, turned+want+interval)
			if got := healed - turned; got < want-pollStep || got > want+pollStep {
				t.Fatalf("re-admission %d after %v, want %v", k, got, want)
			}
			if want == pool.ReadmitCap {
				break
			}
			turned = r.turnedAt(t, b, remote.DirPut, healed+2*time.Second)
			if got := tries.Load() - before; got != 1 {
				t.Fatalf("re-admission %d let %d puts through, want the one whose denial turned it at once", k, got)
			}
			before = tries.Load()
			want = min(2*want, pool.ReadmitCap)
		}

		r.sleepTo(r.clock.Elapsed() + 2*time.Second)
		if !b.f.Healthy(remote.DirPut) {
			t.Fatalf("put unhealthy after the denial was lifted: %v", b.f.Health(remote.DirPut))
		}
		if _, ok := tr.end(); ok == 0 {
			t.Fatalf("no put succeeded once the denial was lifted")
		}
		tr = uploads(t, b, offBeat, nil)
		undo = deny()
		defer undo()
		start := r.clock.Elapsed()
		turned = r.turnedAt(t, b, remote.DirPut, start+window+2*interval)
		if turned < start+window {
			t.Errorf("a later denial turned put at %v, %v after it began, want by the window: n back to one", turned, turned-start)
		}
		if healed := r.healedAt(t, b, remote.DirPut, turned+3*interval); healed-turned > 2*interval+pollStep {
			t.Errorf("re-admitted %v after the later turn, want two intervals", healed-turned)
		}
	})
}

// A probe alternating two failures and two passes, with no traffic: the store
// turns healthy only on two consecutive passes, each re-admission comes no
// sooner than a backoff that doubled with each turn within 60 s of the last
// re-admission, and the store changes state less often as time goes on (RFC
// 3 §2.8).
func TestFlappingProbeBacksOff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		var n int
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { n++; return n%4 == 1 || n%4 == 2 }}, memory.Fail(remote.ErrTransient))

		const span = 20 * time.Minute
		var flips []time.Duration // the times of each change of state, a turn first
		healthy := true
		for r.clock.Elapsed() < span {
			r.sleepTo(r.clock.Elapsed() + pollStep)
			if h := a.f.Healthy(remote.DirPut); h != healthy {
				healthy = h
				flips = append(flips, r.clock.Elapsed())
			}
		}
		if len(flips) < 4 {
			t.Fatalf("%d changes of state over %v, want the store to flap", len(flips), span)
		}
		want := backoff1
		for k := 1; k < len(flips); k += 2 {
			if got := flips[k] - flips[k-1]; got < want {
				t.Errorf("re-admission %d %v after its turn, want no sooner than its backoff of %v", (k+1)/2, got, want)
			}
			want = min(2*want, pool.ReadmitCap)
		}
		perFiveMinutes := func(from time.Duration) (n int) {
			for _, f := range flips {
				if f >= from && f < from+5*time.Minute {
					n++
				}
			}
			return n
		}
		if early, late := perFiveMinutes(0), perFiveMinutes(span-5*time.Minute); late >= early {
			t.Errorf("%d changes of state in the first 5 minutes and %d in the last, want fewer as the backoff grows", early, late)
		}
	})
}

// "§2.8 cause per direction" through the window: four stores turned
// put-unhealthy by puts denied for quota, for access and for size, and
// failing transiently, each report that cause at Flow.Health(put), found by
// errors.As or errors.Is, and are put-unhealthy and get-healthy (RFC 3 §2.8).
func TestCausePerDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 4)
		causes := []error{denied(remote.CauseQuota), denied(remote.CauseAccess), denied(remote.CauseSize), remote.ErrTransient}
		var ms []member
		var trs []*traffic
		for k, cause := range causes {
			m := r.join(t, fmt.Sprintf("s%d", k), fmt.Sprintf("s%d", k), syncer.ProbeKey{}, nil)
			m.w.Inject(memory.Rule{Op: "put"}, memory.Fail(cause))
			ms = append(ms, m)
			trs = append(trs, uploads(t, m, time.Second, nil))
		}
		for k, m := range ms {
			r.turnedAt(t, m, remote.DirPut, window+2*interval)
			err := m.f.Health(remote.DirPut)
			var d *remote.DeniedError
			if !isCause(err, causes[k]) || m.f.Healthy(remote.DirPut) {
				t.Errorf("store %q: Health(put) = %v, Healthy %v, want unhealthy with cause %v", m.name, err, m.f.Healthy(remote.DirPut), causes[k])
			}
			if errors.Is(causes[k], remote.ErrTransient) && errors.As(err, &d) {
				t.Errorf("store %q: Health(put) = %v carries a denial, want the transient failure alone", m.name, err)
			}
			if !m.f.Healthy(remote.DirGet) {
				t.Errorf("store %q: get unhealthy: %v", m.name, m.f.Health(remote.DirGet))
			}
		}
		for _, tr := range trs {
			tr.end()
		}
	})
}

// After a window trip and its re-admission, 96 puts in flight with one put
// call in 33 failing transiently all complete over the retries, and the store
// stays healthy; so does it under one put a second for three windows, its
// failures more than a window apart: a success between the failures clears
// the window (RFC 3 §2.8).
func TestRareFailuresAfterReadmissionStayHealthy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			inFlight = 96
			oneIn    = 33 // about 3% of put calls fail
		)
		r := newProbeRig(t, inFlight/pool.QueueMultiple) // every put queued or running
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		undo := a.w.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))
		tr := uploads(t, a, time.Second, nil)
		turned := r.turnedAt(t, a, remote.DirPut, window+2*interval)
		undo()
		tr.end()
		r.healedAt(t, a, remote.DirPut, turned+2*interval)

		var n atomic.Int64
		a.w.Inject(memory.Rule{Op: "put", When: func(memory.Match) bool { return n.Add(1)%oneIn == 0 }}, memory.Fail(remote.ErrTransient))
		se := a.suite(t)
		errs := make(chan error, inFlight)
		for i := range inFlight {
			p := blockOf(se, 1<<12+i, 1, trafficBlock)
			go func() { errs <- a.f.Upload(t.Context(), p.Name, 1, p.Attempt) }()
		}
		for range inFlight {
			if err := <-errs; err != nil {
				t.Errorf("a put with 1 in %d calls failing = %v, want nil over its retries", oneIn, err)
			}
			if !a.f.Healthy(remote.DirPut) {
				t.Fatalf("put unhealthy with 1 in %d calls failing: %v", oneIn, a.f.Health(remote.DirPut))
			}
		}

		tr = uploads(t, a, time.Second, nil)
		for end := r.clock.Elapsed() + 3*window; r.clock.Elapsed() < end; {
			r.sleepTo(r.clock.Elapsed() + time.Second)
			if !a.f.Healthy(remote.DirPut) {
				t.Fatalf("put unhealthy at %v under one put a second, 1 in %d calls failing: %v", r.clock.Elapsed(), oneIn, a.f.Health(remote.DirPut))
			}
		}
		if calls, ok := tr.end(); ok != calls {
			t.Errorf("%d of %d spread puts succeeded, want all over their retries", ok, calls)
		}
	})
}

// A put trickling below the throughput floor on every try, alone on its
// store, so the store's aggregate is below the floor too, turns the store
// put-unhealthy once its counted trips span the window; one put held mid-body
// until it stalls, while other puts carry the store above the floor, turns
// nothing, though its trips wrap ErrTransient (RFC 3 §2.8).
func TestFloorTripsCountOnlyBelowTheAggregate(t *testing.T) {
	t.Run("trickle", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			const trickle = 1 << 20 // a block that takes far past the floor's window at the trickle's rate
			r := newProbeRig(t, 1)
			a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
			a.w.Inject(memory.Rule{Op: "put"}, memory.Link(r.clock, 0, time.Second/pool.FloorRate*4))
			se := a.suite(t)
			tr := every(t, time.Second, func(i int) error {
				p := blockOf(se, i, 1, trickle)
				return a.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			})
			r.turnedAt(t, a, remote.DirPut, 4*pool.FloorWindow+window)
			if err := a.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) {
				t.Errorf("Health(put) = %v, want the floor trip's remote.ErrTransient", err)
			}
			tr.end()
		})
	})
	t.Run("stall", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			const (
				chunk     = 8 << 10
				fast      = 4
				fastBytes = 5 << 20 // 40 s at the fast rate, past the held put's stall
				fastRate  = 128 << 10
			)
			r := newProbeRig(t, fast+1)
			a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
			o := &outcomes{}
			pool.SetOutcomeHook(r.s, pool.UploadHalf, o.hook)
			se := a.suite(t)
			var errs []<-chan error
			for i := range fast {
				p := blockOf(se, i, fastBytes/chunk, chunk)
				a.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(r.clock, 0, time.Second/fastRate))
				errs = append(errs, uploadAsync(t.Context(), a.f, p, p.Attempt))
			}
			// The held put moves its first chunk at once, too much to trickle
			// over the window, then nothing: once that chunk leaves the
			// window it has moved no byte over it, a stall.
			held := blockOf(se, fast, 2, envMax)
			release := make(chan struct{})
			defer close(release)
			a.w.Inject(memory.Rule{Op: "put", Name: held.Name, Count: 1}, memory.Hold(envMax, release))
			errs = append(errs, uploadAsync(t.Context(), a.f, held, held.Attempt))
			for i, ch := range errs {
				if err := <-ch; err != nil {
					t.Errorf("Upload %d = %v, want nil: the held one stored by its retry", i, err)
				}
			}
			if st := storeStats(t, r.s, a.id, pool.UploadHalf); st.Retries.Stalled != 1 {
				t.Errorf("retries = %+v, want the held put's stall", st.Retries)
			}
			for i, x := range o.list() {
				if x.Counts {
					t.Errorf("outcome %d = %+v, want none counted: a stall beside a healthy aggregate never counts", i, x)
				}
			}
			if !a.f.Healthy(remote.DirPut) {
				t.Errorf("put unhealthy after one stalled put: %v", a.f.Health(remote.DirPut))
			}
		})
	})
}

// "§2.8 shared probe": 100 stores on one key share one probe per interval in
// each direction, which calls the oldest; denying the puts of one of them,
// through the window, turns that store alone put-unhealthy (RFC 3 §2.8).
func TestSharedProbeServesAHundredStores(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			stores    = 100
			deniedAt  = stores / 2
			intervals = 10
		)
		r := newProbeRig(t, 1)
		ms := make([]member, stores)
		for k := range ms {
			ms[k] = r.join(t, fmt.Sprintf("s%d", k), "g", sharedKey, nil)
		}
		undo := ms[deniedAt].w.Inject(memory.Rule{Op: "put"}, memory.Fail(denied(remote.CauseAccess)))
		tr := uploads(t, ms[deniedAt], time.Second, nil)
		r.turnedAt(t, ms[deniedAt], remote.DirPut, window+2*interval)
		tr.end()
		undo()
		for k, m := range ms {
			if want := k != deniedAt; m.f.Healthy(remote.DirPut) != want {
				t.Errorf("store %q put healthy = %v, want %v", m.name, m.f.Healthy(remote.DirPut), want)
			}
		}

		// With no traffic, over the next intervals: one probe per interval
		// in each direction, the oldest's, beside the denied store's own put
		// pair, which re-admits it. The interval of the turn is left out: the
		// last failed upload's request may bring a second shared probe into it.
		r.sleepTo(r.clock.Elapsed() + interval)
		from := r.clock.Elapsed()
		r.sleepTo(from + intervals*interval)
		for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
			var shared int
			for k, m := range ms {
				var n int
				for _, e := range r.log.of(m.name, d) {
					if e.in >= from && e.in < from+intervals*interval {
						n++
					}
				}
				switch {
				case k == 0:
					shared = n
				case k == deniedAt && d == remote.DirPut:
					if n != pool.ProbesToTurn {
						t.Errorf("store %q: %d own put probes, want its re-admitting pair", m.name, n)
					}
				case n != 0:
					t.Errorf("store %q probed %d times in direction %d, want none: the shared probe calls the oldest", m.name, n, d)
				}
			}
			if shared != intervals {
				t.Errorf("direction %d: %d shared probes over %d intervals from %v for %d stores, want %d: %+v", d, shared, intervals, from, stores, intervals, r.log.of(ms[0].name, d))
			}
		}
		if !ms[deniedAt].f.Healthy(remote.DirPut) {
			t.Errorf("store %q put unhealthy with its denial lifted: %v", ms[deniedAt].name, ms[deniedAt].f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// With K = 200 stores on one key tripped by their windows and a 50 ms round
// trip on every probe, each is re-admitted within its backoff plus 2·K round
// trips and the shared probes sent meanwhile, the shared probe still runs
// every interval, and never two probes of the key run at once (RFC 3 §2.8).
func TestOwnProbesQueueBehindTheSharedProbe(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			k   = 200
			rtt = 50 * time.Millisecond
		)
		r := newProbeRig(t, 1)
		r.joinWith(t, "rep", &probed{log: r.log, group: "g", name: "rep", rtt: rtt}, sharedKey)
		ms := make([]member, k)
		for j := range ms {
			name := fmt.Sprintf("s%d", j)
			ms[j] = r.joinWith(t, name, &probed{log: r.log, group: "g", name: name, rtt: rtt}, sharedKey)
		}
		// One denied put per store, then another a window later, turns every
		// store by its window at once.
		turned := r.tripByWindow(t, ms...)
		backoff := 2 * interval // a denial raised n to two

		healed := make([]time.Duration, k)
		for left := k; left > 0; {
			r.sleepTo(r.clock.Elapsed() + pollStep)
			if r.clock.Elapsed() > turned+backoff+2*k*rtt+2*interval {
				t.Fatalf("%d stores still unhealthy at %v", left, r.clock.Elapsed())
			}
			for j, m := range ms {
				if healed[j] == 0 && m.f.Healthy(remote.DirPut) {
					healed[j], left = r.clock.Elapsed(), left-1
				}
			}
		}

		reps := r.log.of("rep", remote.DirPut)
		last := slices.Max(healed)
		shared := 0
		for _, e := range reps {
			if e.in >= turned && e.in < last {
				shared++
			}
		}
		if limit := backoff + time.Duration(2*k+shared)*rtt + pollStep; last-turned > limit {
			t.Errorf("the last store re-admitted %v after the turn, want within %v: the backoff, 2·K round trips and the %d shared probes between", last-turned, limit, shared)
		}
		if first := slices.Min(healed); first < turned+backoff {
			t.Errorf("a store re-admitted %v after the turn, want no sooner than its backoff of %v", first-turned, backoff)
		}
		// Each store's own pair runs back to back: the second probe of a
		// store whose first passed goes before any other store's first.
		var seq []string
		for _, e := range r.log.all() {
			if e.store != "rep" && e.dir == remote.DirPut && e.in >= turned {
				seq = append(seq, e.store)
			}
		}
		for j := 0; j+1 < len(seq); j += 2 {
			if seq[j] != seq[j+1] {
				t.Fatalf("own probes %d and %d after the turn are of %q and %q, want one store's pair", j, j+1, seq[j], seq[j+1])
			}
		}
		for j := 1; j < len(reps); j++ {
			if gap := reps[j].in - reps[j-1].in; gap > interval+rtt {
				t.Errorf("shared probes at %v and %v, %v apart, want every interval while own probes queue", reps[j-1].in, reps[j].in, gap)
			}
		}
		r.log.noOverlap(t)
	})
}

// joinEncrypted registers, as name, a store whose codec encrypts through
// aes-gcm with keys from the in-memory provider, and opens a flow on it.
func (r *probeRig) joinEncrypted(t *testing.T, name string) encMember {
	t.Helper()
	k := keystest.NewMemory()
	k.Give(codecNS, keys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, dataKeyLen))
	e := newCodecChain(t, envMax, remote.ChecksumNone, []transform.Config{{Name: "aes-gcm"}}, k)
	m := member{env: e, name: name}
	m.clock = r.clock
	id, err := r.s.Register(name, &probed{Store: m.codec, log: r.log, group: name, name: name}, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		t.Fatalf("Register(%q) = %v, want nil", name, err)
	}
	m.id, m.f = id, openFlow(t, r.s, id)
	return encMember{member: m, keys: k}
}

// dataKeyLen is an aes-gcm data key's length: AES-256.
const dataKeyLen = 32

// encMember is a member whose codec encrypts, with the key provider it reads.
type encMember struct {
	member
	keys *keystest.Memory
}

// A store tripped by its window has no own probe while a failure of its
// group's shared probe is confirmed by a check probe on another store, its
// checks failing outright or passing once then failing: it is probed only by
// the checks that rotate onto it, each right after the shared probe, and
// once the shared probe passes again, its own pair runs and re-admits it.
// Should the store the checks call leave during the pause, the called store's
// next failure finds no store to check, and lifts the pause (RFC 3 §2.8).
func TestOwnProbesPauseWhileTheSharedProbeFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		check func(n int64) bool // whether the check store's nth probe fails
		leave bool               // the check store unregisters during the pause
		// repTripped trips the called store by its window too, so once the
		// check store leaves no store is left to suspect.
		repTripped bool
	}{
		{"checks fail", func(int64) bool { return true }, false, false},
		{"each check pair passes then fails", func(n int64) bool { return n%2 == 0 }, false, false},
		{"the check store leaves", func(int64) bool { return true }, true, false},
		{"the check store leaves, the called store tripped", func(int64) bool { return true }, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				rep := r.join(t, "rep", "g", sharedKey, nil)
				b := r.join(t, "b", "g", sharedKey, nil)
				chk := r.join(t, "c", "g", sharedKey, nil) // sound: the check probe calls it
				tripped := []member{b}
				if c.repTripped {
					tripped = append(tripped, rep)
				}
				turned := r.tripByWindow(t, tripped...)
				backoff := 2 * interval // a denial raised n to two

				// The key's outage, seen by the shared probe and by its check, from
				// before b's backoff runs out until well after it.
				outRep := failHealth(rep, remote.DirPut, remote.ErrTransient)
				var n atomic.Int64
				outC := chk.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { return c.check(n.Add(1)) }}, memory.Fail(remote.ErrTransient))
				outB := func() {}
				if !c.leave {
					outB = failHealth(b, remote.DirPut, remote.ErrTransient) // the outage reaches b's prefix too
				}
				down := r.turnedAt(t, chk, remote.DirPut, turned+backoff) // the check confirmed the outage
				if c.leave {
					// rep's own prefix fails on past the outage: b is re-admitted by the
					// lifted pause, or by a check that singles rep out.
					if err := chk.f.Close(); err != nil {
						t.Fatalf("c's Flow.Close = %v, want nil", err)
					}
					if err := r.s.Unregister(chk.id); err != nil {
						t.Fatalf("Unregister(c) = %v, want nil", err)
					}
					r.healedAt(t, b, remote.DirPut, max(r.clock.Elapsed(), turned+backoff)+2*interval)
					if rep.f.Healthy(remote.DirPut) {
						t.Errorf("rep put healthy with its prefix still failing")
					}
					r.log.noOverlap(t)
					return
				}
				r.sleepTo(turned + 4*backoff)
				outRep()
				outC()
				outB()
				up := r.healedAt(t, rep, remote.DirPut, r.clock.Elapsed()+3*interval)
				healed := r.healedAt(t, b, remote.DirPut, up+interval)
				var prev probeEntry
				for _, e := range r.log.all() {
					if e.group != "g" || e.dir != remote.DirPut {
						continue
					}
					if e.store == "b" && e.in > down && e.in < up && prev.store != "rep" {
						t.Errorf("b probed at %v after a probe of %q, between the outage confirmed at %v and the shared probe passing at %v: want only checks, each right after the shared probe", e.in, prev.store, down, up)
					}
					prev = e
				}
				if healed < up {
					t.Errorf("b re-admitted at %v, before the shared probe passed at %v", healed, up)
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// An outage that ends between the shared probe's failed pair and its check
// singles out the called store: the check passes, so the failure reads as
// that store's own. Its own probes, which now pass, re-admit it once its
// backoff has run, and not before (RFC 3 §2.8).
func TestAStoreSingledOutByAnEndedOutageIsReadmittedByItsOwnProbes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		// The outage reaches rep's pair only; it has ended when b is checked.
		rep.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: pool.ProbesToTurn}, memory.Fail(remote.ErrTransient))

		turned := r.turnedAt(t, rep, remote.DirPut, 2*interval)
		healed := r.healedAt(t, rep, remote.DirPut, turned+backoff1+interval)
		if healed < turned+backoff1 {
			t.Errorf("rep re-admitted at %v, before its backoff of %v from its turn at %v ran out", healed, backoff1, turned)
		}
		if !b.f.Healthy(remote.DirPut) {
			t.Errorf("b put unhealthy: %v; want healthy, its checks passed", b.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// A store tripped by its window, beside the oldest store whose own prefix
// refuses its probes: the shared probe calls the oldest, and its failures,
// which no other store is sound to check, pause no own probes, whether the
// oldest is tripped by its window too or turned by those failures; so the
// tripped store is re-admitted as its backoff ends (RFC 3 §2.8).
func TestCalledStoresOwnFailureLeavesOthersReadmitted(t *testing.T) {
	for _, repTripped := range []bool{true, false} {
		t.Run(fmt.Sprintf("oldest tripped %v", repTripped), func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				rep := r.join(t, "rep", "g", sharedKey, nil)
				b := r.join(t, "b", "g", sharedKey, nil)
				tripped := []member{b}
				if repTripped {
					tripped = append(tripped, rep)
				}
				turned := r.tripByWindow(t, tripped...)
				failHealth(rep, remote.DirPut, denied(remote.CauseQuota))
				backoff := 2 * interval // a denial raised n to two

				healed := r.healedAt(t, b, remote.DirPut, turned+backoff+interval)
				if healed < turned+backoff {
					t.Errorf("b re-admitted at %v, before its backoff ran out at %v", healed, turned+backoff)
				}
				if rep.f.Healthy(remote.DirPut) {
					t.Errorf("rep put healthy with its own prefix refusing its probes")
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// The called store and the first check store both refuse probes on their own
// prefixes, so the first check confirms the shared failure and pauses own
// probes; a third store tripped by its window and sound is still re-admitted,
// because the checks rotate onto it while the pause lasts (RFC 3 §2.8).
func TestChecksRotateOntoASoundStoreWhilePaused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		failHealth(rep, remote.DirPut, denied(remote.CauseQuota))
		failHealth(b, remote.DirPut, denied(remote.CauseQuota))
		backoff := 2 * interval // a denial raised n to two

		r.turnedAt(t, b, remote.DirPut, turned+2*interval) // b's check confirmed the failure
		healed := r.healedAt(t, x, remote.DirPut, turned+backoff+2*interval)
		if healed < turned+backoff {
			t.Errorf("x re-admitted at %v, before its backoff ran out at %v", healed, turned+backoff)
		}
		var prev probeEntry
		for _, e := range r.log.all() {
			if e.dir != remote.DirPut || e.in < turned {
				continue
			}
			if e.store == "x" {
				if prev.store != "rep" {
					t.Errorf("x's first probe after the turn at %v follows a probe of %q, want a check right after the shared probe", e.in, prev.store)
				}
				break
			}
			prev = e
		}
		if rep.f.Healthy(remote.DirPut) {
			t.Errorf("rep put healthy with its own prefix refusing its probes")
		}
		r.log.noOverlap(t)
	})
}

// While own probes are paused, a healthy store that joins is checked first,
// before the rotation reaches a store tripped by its window and refused on
// its own prefix: so it learns at the next round what the failure says of it
// (RFC 3 §2.8).
func TestAJoinerIsCheckedFirstWhilePaused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		r.tripByWindow(t, x)
		failHealth(rep, remote.DirPut, denied(remote.CauseQuota))
		failHealth(x, remote.DirPut, denied(remote.CauseQuota))
		outB := failHealth(b, remote.DirPut, remote.ErrTransient)

		r.turnedAt(t, b, remote.DirPut, r.clock.Elapsed()+2*interval) // b's check confirmed the failure: paused
		outB()
		joined := r.clock.Elapsed()
		c := r.join(t, "c", "g", sharedKey, nil)
		// The next round checks c and hands it the shared probe; the one after
		// calls it.
		for end := joined + 2*interval; r.clock.Elapsed() < end; {
			r.sleepTo(r.clock.Elapsed() + pollStep)
			if !c.f.Healthy(remote.DirPut) {
				t.Fatalf("c put unhealthy at %v, after joining at %v: %v; want healthy, x's refusal being x's own", r.clock.Elapsed(), joined, c.f.Health(remote.DirPut))
			}
		}
		cs := r.log.of("c", remote.DirPut)
		if len(cs) == 0 {
			t.Fatalf("c never probed in the two intervals after joining at %v, want it checked at the next round", joined)
		}
		for _, e := range r.log.of("x", remote.DirPut) {
			if e.in > joined && e.in < cs[0].in {
				t.Errorf("x probed at %v, before c's first check at %v, after c joined at %v: want the healthy joiner checked first", e.in, cs[0].in, joined)
			}
		}
		r.log.noOverlap(t)
	})
}

// While own probes are paused, a healthy store handed the shared probe by a
// store that left has its failures checked on a sound store, not on the
// rotation, whose check of a store tripped by its window and refused on its
// own prefix would drop the round: so it turns within one interval of being
// handed the probe (RFC 3 §2.8, §8.5).
func TestAHealthyHolderTurnsWithinAnIntervalWhilePaused(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		b := r.join(t, "b", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		a := r.join(t, "a", "g", sharedKey, nil)
		r.tripByWindow(t, x)
		failHealth(x, remote.DirPut, denied(remote.CauseQuota)) // x's checks fail on its own prefix

		// One throttled shared probe hands the probe from b past x to a.
		throttled := b.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrThrottled))
		from := r.clock.Elapsed()
		for !slices.ContainsFunc(r.log.of("a", remote.DirPut), func(e probeEntry) bool { return e.in > from }) {
			if r.clock.Elapsed() > from+3*interval {
				t.Fatalf("a not probed in the 3 intervals after b's throttled probe at %v, want the probe handed to it", from)
			}
			r.sleepTo(r.clock.Elapsed() + pollStep)
		}
		throttled()

		failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirPut, r.clock.Elapsed()+2*interval) // b's check confirmed the outage: paused
		// j joins right after a, so a's leaving hands it the probe.
		j := r.join(t, "j", "g", sharedKey, nil)
		failHealth(j, remote.DirPut, remote.ErrTransient)
		r.leave(t, a)
		left := r.clock.Elapsed()
		r.turnedAt(t, j, remote.DirPut, left+interval)
		r.log.noOverlap(t)
	})
}

// A check store whose failure window trips while its check is in flight
// failed that check on its own prefix: it confirms no key-wide failure, so a
// third store stays healthy, and the next round checks that store, whose
// passes single out the called store refused on its own prefix (RFC 3 §2.8).
func TestACheckStoreTrippedDuringItsCheckConfirmsNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		deaf := make(chan struct{})
		rep := r.join(t, "rep", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, deaf) // its check answers only at the bound
		x := r.join(t, "x", "g", sharedKey, nil)
		deny := func() {
			undo := c.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(denied(remote.CauseAccess)))
			p := blockOf(c.suite(t), 0, 1, trafficBlock)
			err := c.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			undo()
			if !errors.Is(err, remote.ErrDenied) {
				t.Fatalf("store \"c\": Upload = %v, want its denial", err)
			}
		}
		start := r.clock.Elapsed()
		deny() // c's failed run starts; its request starts the rounds now
		// rep's prefix is refused from the round whose check, held a bound,
		// spans the end of c's window.
		held := start + window - interval
		r.sleepTo(held - interval + pollStep)
		failHealth(rep, remote.DirPut, accessErr)
		r.sleepTo(start + window)
		deny() // a window after the first: c trips while its check is held
		if c.f.Healthy(remote.DirPut) {
			t.Fatalf("store \"c\" put healthy after its denials spanned the window")
		}
		r.sleepTo(held + bound + pollStep)
		close(deaf)
		r.healthyUntil(t, held+bound+4*interval, "c's failed check is about c's own prefix", x)
		r.turnedAt(t, rep, remote.DirPut, held+bound+4*interval) // x's passing pair singles rep out
		r.log.noOverlap(t)
	})
}

// A store tripped by its window recovers while the sound members, which
// confirmed an outage, answer every probe throttled: their throttled answers
// say nothing of the key, so once they span the failure window they lift the
// pause of own probes, and the store's own probes re-admit it (RFC 3 §2.8).
func TestThrottledMembersDoNotHoldThePause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		backoff := 2 * interval // a denial raised n to two
		undoA := failHealth(a, remote.DirPut, remote.ErrTransient)
		undoC := failHealth(c, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval) // c's check confirmed the outage: paused
		undoA()
		undoC()
		if x.f.Healthy(remote.DirPut) {
			t.Fatalf("x re-admitted by %v, before own probes were paused: the row proves nothing", r.clock.Elapsed())
		}
		from := r.clock.Elapsed()
		failHealth(a, remote.DirPut, remote.ErrThrottled)
		failHealth(c, remote.DirPut, remote.ErrThrottled)
		healed := r.healedAt(t, x, remote.DirPut, max(from+window, turned+backoff)+3*interval)
		if healed < from+window {
			t.Errorf("x re-admitted at %v, the members throttled from %v: want the pause held until throttled rounds span the window of %v", healed, from, window)
		}
		r.log.noOverlap(t)
	})
}

// Throttled answers that a confirmed failure interrupts start their count
// again: the sound members throttle, then fail again, confirming the outage,
// then throttle again, so the pause holds for the failure window after the
// second run begins, though the first began more than a window before (RFC 3
// §2.8).
func TestAConfirmedFailureRestartsTheThrottledCount(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		backoff := 2 * interval // a denial raised n to two
		// swap makes both members answer err from now on: the new rule is
		// injected before the old one is lifted, so no probe passes between.
		// While they fail, x's prefix fails too, so a rotating check of x
		// drops its round rather than lifting the pause on x's passes.
		var undo []func()
		swap := func(err error) {
			next := []func(){failHealth(a, remote.DirPut, err), failHealth(c, remote.DirPut, err)}
			if !errors.Is(err, remote.ErrThrottled) {
				next = append(next, failHealth(x, remote.DirPut, err))
			}
			for _, u := range undo {
				u()
			}
			undo = next
		}
		swap(remote.ErrTransient)
		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval) // c's check confirmed the outage: paused
		swap(remote.ErrThrottled)
		first := r.clock.Elapsed()
		r.sleepTo(first + window - 2*interval)
		swap(remote.ErrTransient) // a round in the next three, its check on c, confirms the outage again
		r.sleepTo(r.clock.Elapsed() + 3*interval)
		swap(remote.ErrThrottled)
		second := r.clock.Elapsed()
		for r.clock.Elapsed() < second+window {
			if x.f.Healthy(remote.DirPut) {
				t.Fatalf("x re-admitted at %v, throttled from %v and again from %v after a confirmed failure: want the pause held until %v", r.clock.Elapsed(), first, second, second+window)
			}
			r.sleepTo(r.clock.Elapsed() + pollStep)
		}
		r.healedAt(t, x, remote.DirPut, max(second+window, turned+backoff)+3*interval)
		r.log.noOverlap(t)
	})
}

// While own probes are paused, a healthy store holding the shared probe
// fails on its own prefix and the only sound store left to check it answers
// throttled, so the shared probe is handed back to the holder: such hands
// over the failure window lift the pause too, and a store tripped by its
// window that recovered is re-admitted by its own probes (RFC 3 §2.8).
func TestAHandBackToTheHolderLiftsThePause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		backoff := 2 * interval // a denial raised n to two
		failHealth(a, remote.DirPut, remote.ErrTransient)
		undoC := failHealth(c, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval) // c's check confirmed the outage: paused
		// c answers throttled from here on: injected behind its failure, so
		// no probe of c passes in between and lifts the pause.
		failHealth(c, remote.DirPut, remote.ErrThrottled)
		undoC()
		if x.f.Healthy(remote.DirPut) {
			t.Fatalf("x re-admitted by %v, before own probes were paused: the row proves nothing", r.clock.Elapsed())
		}
		// j, healthy, joins with its own prefix refused; a leaves, c's
		// throttled probe hands the shared probe on to j, and c, the only
		// sound store left to check j, hands it back each round.
		j := r.join(t, "j", "g", sharedKey, nil)
		failHealth(j, remote.DirPut, denied(remote.CauseQuota))
		left := r.clock.Elapsed()
		r.leave(t, a)
		healed := r.healedAt(t, x, remote.DirPut, max(left+window, turned+backoff)+3*interval)
		if healed < left+window {
			t.Errorf("x re-admitted at %v, the only check store throttled from %v: want the pause held until throttled rounds span the window of %v", healed, left, window)
		}
		if !j.f.Healthy(remote.DirPut) {
			t.Errorf("j put unhealthy: %v; want its refusal unconfirmed, every check of it throttled", j.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// While own probes are paused, the rotating check reaches a store tripped by
// its window that has recovered: its passing pair singles out the called
// store, refused on its own prefix, and lifts the pause, and the shared probe
// goes on past the checked store to a sound one, so the checked store's own
// pair runs in that same round rather than an interval later (RFC 3 §2.8).
func TestAPassingCheckPairDoesNotDelayTheStoreItChecked(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		backoff := 2 * interval // a denial raised n to two
		// x's first own probe, as its backoff ends, fails, so its next falls
		// due a backoff later, inside the pause below.
		undoX := failHealth(x, remote.DirPut, remote.ErrTransient)
		r.sleepTo(turned + backoff + pollStep)
		failHealth(rep, remote.DirPut, denied(remote.CauseQuota))
		failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirPut, r.clock.Elapsed()+2*interval) // b's check confirmed the failure: paused
		undoX()

		paused := r.clock.Elapsed()
		healed := r.healedAt(t, x, remote.DirPut, paused+backoff+2*interval)
		var lastCheck time.Duration
		for _, e := range r.log.of("x", remote.DirPut) {
			if e.in > paused && e.in <= healed && r.log.countAt("rep", remote.DirPut, e.in) > 0 {
				lastCheck = e.in // a check of x, right after a shared probe of rep
			}
		}
		if lastCheck == 0 {
			t.Fatalf("x not checked between the pause at %v and its re-admission at %v, want the rotation on it", paused, healed)
		}
		if healed > lastCheck+pollStep {
			t.Errorf("x re-admitted at %v, its passing checks at %v, its own probe due by then: want its own pair in that round", healed, lastCheck)
		}
		r.log.noOverlap(t)
	})
}

// A shared probe slower than the interval, with a healthy store's transfers
// failing every other put, keeps a request pending at the end of every round:
// a requested round yields to an own probe already due, so a store tripped by
// its window that has recovered is still re-admitted by its own probes
// (RFC 3 §2.8).
func TestRequestedRoundsDoNotStarveOwnProbes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		const slow = interval + time.Second // each shared probe outlasts the interval
		rep := r.joinWith(t, "rep", &probed{log: r.log, group: "g", name: "rep", rtt: slow}, sharedKey)
		x := r.join(t, "x", "g", sharedKey, nil)
		turned := r.tripByWindow(t, x)
		backoff := 2 * interval // a denial raised n to two
		var n atomic.Int64
		rep.w.Inject(memory.Rule{Op: "put", When: func(memory.Match) bool { return n.Add(1)%2 == 0 }}, memory.Fail(remote.ErrTransient))
		uploads(t, rep, offBeat, nil)
		r.healedAt(t, x, remote.DirPut, turned+backoff+2*slow+interval)
		if !rep.f.Healthy(remote.DirPut) {
			t.Errorf("rep put unhealthy: %v; want healthy, every other put succeeding", rep.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// A store tripped by its window that holds its group's shared probe, alone
// on the zero key, takes the shared probe's results as its own evidence and
// gets no own probe beside them: every probe of it after its turn falls on
// the shared probe's cadence, though its backoff ends between two (RFC 3
// §2.8).
func TestTheCalledStoreGetsNoOwnProbe(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		x := r.join(t, "x", "g", syncer.ProbeKey{}, nil)
		deny := func(j int) {
			undo := x.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(denied(remote.CauseAccess)))
			p := blockOf(x.suite(t), j, 1, trafficBlock)
			err := x.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			undo()
			if !errors.Is(err, remote.ErrDenied) {
				t.Fatalf("store \"x\": Upload = %v, want its denial", err)
			}
		}
		start := r.clock.Elapsed()
		deny(0)
		// A denial a second before the window ends brings the shared probe
		// forward, so the one that trips x, inside the same interval, does
		// not: the shared probe's cadence then runs from beat, and x's
		// backoff, from its turn, ends between two of its probes.
		beat := start + window - time.Second
		r.sleepTo(beat)
		deny(1)
		r.sleepTo(start + window)
		deny(2)
		turned := r.clock.Elapsed()
		if x.f.Healthy(remote.DirPut) {
			t.Fatalf("store \"x\" put healthy after its denials spanned the window")
		}
		healed := r.healedAt(t, x, remote.DirPut, turned+4*interval)
		for _, e := range r.log.of("x", remote.DirPut) {
			if e.in > turned && (e.in-beat)%interval != 0 {
				t.Errorf("x probed at %v, off the shared probe's cadence of %v from %v, re-admitted at %v: want no own probe of the store the shared probe calls", e.in, interval, beat, healed)
			}
		}
		r.log.noOverlap(t)
	})
}

// The rotation keeps its own place: a throttled healthy store checked every
// other round, with a store tripped by its window and refused on its own
// prefix right after it, does not hold the checks between the two, so a
// third store, tripped and sound, is still reached (RFC 3 §2.8).
func TestTheRotationKeepsItsPlacePastAThrottledJoiner(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		tr := r.join(t, "t", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		r.tripByWindow(t, tr, x)
		failHealth(rep, remote.DirPut, denied(remote.CauseQuota))
		failHealth(tr, remote.DirPut, denied(remote.CauseQuota))
		failHealth(b, remote.DirPut, remote.ErrTransient)
		outX := failHealth(x, remote.DirPut, denied(remote.CauseQuota)) // x's prefix is refused until the joiner is in
		r.turnedAt(t, b, remote.DirPut, r.clock.Elapsed()+2*interval)   // b's check confirmed the failure: paused

		h := r.join(t, "h", "g", sharedKey, nil) // last, so a rotation started from it would wrap to t
		failHealth(h, remote.DirPut, remote.ErrThrottled)
		outX()
		// Rounds check h, h again past b, t (dropped), h, then x's passing
		// pair; x's own pair re-admits it the round after: six, and slack.
		for limit := r.clock.Elapsed() + 8*interval; !x.f.Healthy(remote.DirPut); r.sleepTo(r.clock.Elapsed() + pollStep) {
			if !h.f.Healthy(remote.DirPut) {
				t.Fatalf("h put unhealthy at %v: %v; want t's refusal, about t's own prefix, to turn no one", r.clock.Elapsed(), h.f.Health(remote.DirPut))
			}
			if r.clock.Elapsed() >= limit {
				t.Fatalf("store \"x\" still unhealthy at %v: %v", r.clock.Elapsed(), x.f.Health(remote.DirPut))
			}
		}
		r.log.noOverlap(t)
	})
}

// Once the store that confirmed a pause leaves, and every store left to
// check is tripped by its window and refused on its own prefix, their failed
// checks do not hold the pause: own probes resume, so the two tripped stores,
// due together, are probed at the same instant, which the one check per round
// never does. The probes answer at once, so a pair runs on one instant (RFC 3
// §2.8).
func TestThePauseLiftsWhenOnlyTrippedStoresAreLeft(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		rep := r.join(t, "rep", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		y := r.join(t, "y", "g", sharedKey, nil)
		r.tripByWindow(t, x, y)
		failHealth(rep, remote.DirPut, remote.ErrTransient) // rep's prefix fails on past the outage
		failHealth(c, remote.DirPut, remote.ErrTransient)
		failHealth(x, remote.DirPut, denied(remote.CauseQuota))
		failHealth(y, remote.DirPut, denied(remote.CauseQuota))

		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval) // c's check confirmed the outage: paused
		paused := r.clock.Elapsed()
		r.sleepTo(paused + interval) // a round checks x
		if !slices.ContainsFunc(r.log.of("x", remote.DirPut), func(e probeEntry) bool { return e.in > paused }) {
			t.Fatalf("x not checked in the interval after the pause at %v, want the rotation on it before c leaves", paused)
		}
		if err := c.f.Close(); err != nil {
			t.Fatalf("c's Flow.Close = %v, want nil", err)
		}
		if err := r.s.Unregister(c.id); err != nil {
			t.Fatalf("Unregister(c) = %v, want nil", err)
		}
		left := r.clock.Elapsed()
		r.sleepTo(left + 2*interval) // the lift is due at the first round after c left

		ys := map[time.Duration]bool{}
		for _, e := range r.log.of("y", remote.DirPut) {
			ys[e.in] = true
		}
		for _, e := range r.log.of("x", remote.DirPut) {
			if e.in > left && ys[e.in] {
				r.log.noOverlap(t)
				return
			}
		}
		t.Errorf("x and y never probed at the same instant in the 2 intervals after c left at %v: want their own probes, due together, resumed with no sound store left to check", left)
	})
}

// tripByWindow turns each of ms put-unhealthy by its own failure window: one
// denied put each, then another a window later, which also raises n to two.
// It returns when they turned.
func (r *probeRig) tripByWindow(t *testing.T, ms ...member) time.Duration {
	t.Helper()
	deny := func() {
		for j, m := range ms {
			undo := m.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Fail(denied(remote.CauseAccess)))
			p := blockOf(m.suite(t), j, 1, trafficBlock)
			err := m.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			undo()
			if !errors.Is(err, remote.ErrDenied) {
				t.Fatalf("store %q: Upload = %v, want its denial", m.name, err)
			}
		}
	}
	deny()
	r.sleepTo(r.clock.Elapsed() + window)
	deny()
	synctest.Wait() // the round the last denial asked for ends before the caller injects more
	for _, m := range ms {
		if m.f.Healthy(remote.DirPut) {
			t.Fatalf("store %q put healthy after its denials spanned the window", m.name)
		}
	}
	return r.clock.Elapsed()
}
