package pool_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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
)

// The health figures of RFC 3 §2.8 and §2.10 the rows read: the probe
// interval, the probe's bound, which is the first-byte bound, and the
// re-admission backoff at n = 1, one interval.
const (
	interval = pool.ProbeInterval
	bound    = pool.FirstByteBound
	backoff1 = interval
)

// pollStep is how far a row waiting on a turn moves the bubble's clock
// between looks; every probe of these rows starts on a whole second.
const pollStep = 100 * time.Millisecond

// probeEntry is one Health call that reached a store: its group, its store
// and direction, and when it entered and returned, out -1 while it runs.
type probeEntry struct {
	group, store string
	dir          remote.Direction
	in, out      time.Duration
}

// probeLog records each Health call of the stores wrapped by probed: the
// record of a wrapper that passes every call through and never answers in
// the store's place.
type probeLog struct {
	clock pool.Clock

	mu      sync.Mutex
	entries []probeEntry
}

func (l *probeLog) enter(group, store string, d remote.Direction) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, probeEntry{group: group, store: store, dir: d, in: l.clock.Elapsed(), out: -1})
	return len(l.entries) - 1
}

func (l *probeLog) exit(i int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries[i].out = l.clock.Elapsed()
}

// pairThenOwn checks that a store's probes in one direction before until are
// its failed pair at turned, then only its own re-admission probes, one per
// backoff: a shared or check probe that reached it would stand beside one of
// them, and a missing own probe leaves a gap.
func pairThenOwn(t *testing.T, es []probeEntry, name string, turned, backoff, until time.Duration) {
	t.Helper()
	var ins []time.Duration
	for _, e := range es {
		if e.in < until {
			ins = append(ins, e.in)
		}
	}
	want := []time.Duration{turned, turned}
	for at := turned + backoff; at < until; at += backoff {
		want = append(want, at)
	}
	if !slices.Equal(ins, want) {
		t.Errorf("%s's probes before %v at %v, want %v: its failed pair, then one own probe per backoff of %v", name, until, ins, want, backoff)
	}
}

// ownOnlyAfter checks that a store's probes in one direction after from and
// before until are its own re-admission probes alone, one per backoff, in
// step with its last probe at or before from, its failed pair or an own
// probe: a shared or check probe that reached it would stand off that step
// or beside one.
func ownOnlyAfter(t *testing.T, es []probeEntry, name string, from, backoff, until time.Duration) {
	t.Helper()
	last := time.Duration(-1)
	var ins []time.Duration
	for _, e := range es {
		switch {
		case e.in <= from:
			last = e.in
		case e.in < until:
			ins = append(ins, e.in)
		}
	}
	if last < 0 {
		t.Fatalf("%s had no probe at or before %v, want its failed pair", name, from)
	}
	var want []time.Duration
	for at := last + backoff; at < until; at += backoff {
		if at > from {
			want = append(want, at)
		}
	}
	if !slices.Equal(ins, want) {
		t.Errorf("%s's probes after %v and before %v at %v, want %v: only its own, one per backoff of %v after its probe at %v", name, from, until, ins, want, backoff, last)
	}
}

// of is store's entries in direction d, oldest first.
func (l *probeLog) of(store string, d remote.Direction) []probeEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []probeEntry
	for _, e := range l.entries {
		if e.store == store && e.dir == d {
			out = append(out, e)
		}
	}
	return out
}

// countAt is how many probes of store in direction d started at in.
func (l *probeLog) countAt(store string, d remote.Direction, in time.Duration) int {
	n := 0
	for _, e := range l.of(store, d) {
		if e.in == in {
			n++
		}
	}
	return n
}

// all is every entry, in the order the probes entered.
func (l *probeLog) all() []probeEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

// noOverlap fails t when two probes of one group and direction ran at once:
// each entered only once the one before it returned (RFC 3 §2.8).
func (l *probeLog) noOverlap(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	type slot struct {
		group string
		dir   remote.Direction
	}
	last := map[slot]probeEntry{}
	for _, e := range l.entries {
		k := slot{e.group, e.dir}
		if p, ok := last[k]; ok && (p.out < 0 || e.in < p.out) {
			t.Errorf("group %q direction %d: a probe of %q entered at %v while %q's, entered at %v, ran until %v; want one at a time", e.group, e.dir, e.store, e.in, p.store, p.in, p.out)
		}
		last[k] = e
	}
}

// probed is a registered Store whose Health calls log records. With deaf
// set, a probe waits for deaf to close before it reaches the store, its ctx
// ignored: a backend that does not honour cancellation, the fault no other
// wrapper gives. With rtt set, a probe takes rtt on the log's clock before it
// reaches the store, a round trip the in-memory wrapper's Link cannot give a
// probe; it ends early, with its ctx's error, once ctx ends.
type probed struct {
	syncer.Store
	log         *probeLog
	group, name string
	deaf        <-chan struct{}
	rtt         time.Duration
}

func (p *probed) Health(ctx context.Context, d remote.Direction) error {
	i := p.log.enter(p.group, p.name, d)
	defer p.log.exit(i)
	if p.deaf != nil {
		<-p.deaf
	}
	if p.rtt > 0 {
		select {
		case <-p.log.clock.After(p.rtt):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return p.Store.Health(ctx, d)
}

// member is a store registered on a row's syncer: its codec over its own
// in-memory store under the fault wrapper, its id and one flow on it.
type member struct {
	*env
	name string
	id   syncer.StoreID
	f    syncer.Flow
}

// rig is a row's syncer and the record of its probes.
type probeRig struct {
	*env
	log *probeLog
}

// newProbeRig builds a syncer of up upload workers and one fetch worker, on
// the bubble's clock; build it inside the bubble.
func newProbeRig(t *testing.T, up int) *probeRig {
	t.Helper()
	e := newEnv(t, up, 1, envMax)
	return &probeRig{env: e, log: &probeLog{clock: e.clock}}
}

// join registers a fresh store as name under key, its probes recorded under
// group and held, ignoring ctx, until deaf closes when deaf is set, and opens
// a flow on it.
func (r *probeRig) join(t *testing.T, name, group string, key syncer.ProbeKey, deaf <-chan struct{}) member {
	t.Helper()
	return r.joinWith(t, name, &probed{log: r.log, group: group, name: name, deaf: deaf}, key)
}

// joinWith registers a fresh store as name under key, its Health calls
// through p, whose Store it sets, and opens a flow on it.
func (r *probeRig) joinWith(t *testing.T, name string, p *probed, key syncer.ProbeKey) member {
	t.Helper()
	m := member{env: newCodec(t, envMax, remote.ChecksumNone), name: name}
	m.clock = r.clock
	p.Store = m.codec
	id, err := r.s.Register(name, p, key, bothProbes)
	if err != nil {
		t.Fatalf("Register(%q) = %v, want nil", name, err)
	}
	m.id, m.f = id, openFlow(t, r.s, id)
	return m
}

// leave closes m's flow and unregisters its store.
func (r *probeRig) leave(t *testing.T, m member) {
	t.Helper()
	if err := m.f.Close(); err != nil {
		t.Fatalf("Flow.Close(%s) = %v, want nil", m.name, err)
	}
	if err := r.s.Unregister(m.id); err != nil {
		t.Fatalf("Unregister(%s) = %v, want nil", m.name, err)
	}
}

// sharedKey is the non-zero probe key the rows' shared groups register
// under.
var sharedKey = syncer.ProbeKey{1}

// accessErr is the access refusal the rows fail a store's prefix with.
var accessErr = &remote.DeniedError{Cause: remote.CauseAccess, Code: "AccessDenied"}

// sleepTo moves the bubble's clock to d past the rig's start, and returns
// once every goroutine of the bubble is blocked again.
func (r *probeRig) sleepTo(d time.Duration) {
	time.Sleep(d - r.clock.Elapsed())
	synctest.Wait()
}

// turnedAt returns when direction d of m's store turns unhealthy, failing t
// once the clock passes limit with it still healthy.
func (r *probeRig) turnedAt(t *testing.T, m member, d remote.Direction, limit time.Duration) time.Duration {
	t.Helper()
	synctest.Wait()
	for m.f.Healthy(d) {
		if r.clock.Elapsed() >= limit {
			t.Fatalf("store %q direction %d still healthy at %v", m.name, d, r.clock.Elapsed())
		}
		r.sleepTo(r.clock.Elapsed() + pollStep)
	}
	return r.clock.Elapsed()
}

// healedAt returns when direction d of m's store turns healthy again,
// failing t once the clock passes limit with it still unhealthy.
func (r *probeRig) healedAt(t *testing.T, m member, d remote.Direction, limit time.Duration) time.Duration {
	t.Helper()
	synctest.Wait()
	for !m.f.Healthy(d) {
		if r.clock.Elapsed() >= limit {
			t.Fatalf("store %q direction %d still unhealthy at %v: %v", m.name, d, r.clock.Elapsed(), m.f.Health(d))
		}
		r.sleepTo(r.clock.Elapsed() + pollStep)
	}
	return r.clock.Elapsed()
}

// healthyUntil fails t if a store of ms is put-unhealthy at any second from
// now until the clock reaches until; why says what the row rules out.
func (r *probeRig) healthyUntil(t *testing.T, until time.Duration, why string, ms ...member) {
	t.Helper()
	for r.clock.Elapsed() < until {
		for _, m := range ms {
			if err := m.f.Health(remote.DirPut); err != nil {
				t.Fatalf("store %q Health(put) at %v = %v, want nil: %s", m.name, r.clock.Elapsed(), err, why)
			}
		}
		r.sleepTo(r.clock.Elapsed() + time.Second)
	}
}

// failHealth fails every probe of m's store in direction d with err.
func failHealth(m member, d remote.Direction, err error) (undo func()) {
	return m.w.Inject(memory.Rule{Op: "health", Dir: d}, memory.Fail(err))
}

// callsOf is how many calls of op reached mem.
func callsOf(mem *memory.Store, op string) int {
	n := 0
	for _, c := range mem.Load().Calls {
		if c.Op == op {
			n++
		}
	}
	return n
}

// probeCount is the probes Stats records on store id in half i.
func probeCount(tb testing.TB, s syncer.Syncer, id syncer.StoreID, i int) uint64 {
	tb.Helper()
	var n uint64
	for _, c := range storeStats(tb, s, id, i).ProbeDuration.Counts {
		n += c
	}
	return n
}

// Over 100 intervals, healthy, with uploads running every second, each store
// of a zero-key pair is probed once per interval in each direction, the
// first one interval after it registered, and Stats records each probe on
// the store it reached (RFC 3 §2.8).
func TestProbeEveryIntervalWhateverTheTraffic(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const intervals = 100
		r := newProbeRig(t, 2)
		stores := []member{r.join(t, "a", "a", syncer.ProbeKey{}, nil), r.join(t, "b", "b", syncer.ProbeKey{}, nil)}

		stop := make(chan struct{})
		uploaded := make(chan error, 1)
		go func() {
			se := stores[0].suite(t)
			for i := 0; ; i++ {
				select {
				case <-stop:
					uploaded <- nil
					return
				case <-time.After(time.Second):
				}
				p := blockOf(se, i, 1, 100)
				if err := stores[0].f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
					uploaded <- err
					return
				}
			}
		}()
		r.sleepTo(intervals*interval + interval/2)
		close(stop)
		if err := <-uploaded; err != nil {
			t.Fatalf("an upload during the probes = %v, want nil", err)
		}

		for _, m := range stores {
			for i, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
				es := r.log.of(m.name, d)
				if len(es) != intervals {
					t.Fatalf("store %q direction %d: %d probes over %d intervals, want %d", m.name, d, len(es), intervals, intervals)
				}
				for j, e := range es {
					if want := time.Duration(j+1) * interval; e.in != want {
						t.Fatalf("store %q direction %d: probe %d at %v, want %v", m.name, d, j, e.in, want)
					}
				}
				if got := probeCount(t, r.s, m.id, i); got != intervals {
					t.Errorf("store %q half %d: ProbeDuration counts %d probes, want %d", m.name, i, got, intervals)
				}
				if !m.f.Healthy(d) {
					t.Errorf("store %q direction %d unhealthy with every probe passing: %v", m.name, d, m.f.Health(d))
				}
			}
		}
		r.log.noOverlap(t)
	})
}

// A put probe failing every other time: each failure is followed by a probe
// at once, the pair's second, and each pass by one an interval later, so no
// two probes are closer than an interval but a pair's two, and the store
// never turns (RFC 3 §2.8).
func TestProbePairIsSentAtOnceAndOnlyThen(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const intervals = 20
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		var n int
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { n++; return n%2 == 1 }}, memory.Fail(remote.ErrTransient))

		for k := 1; k <= intervals; k++ {
			r.sleepTo(time.Duration(k) * interval)
			if !a.f.Healthy(remote.DirPut) {
				t.Fatalf("put unhealthy at %v with failures never two in a row: %v", r.clock.Elapsed(), a.f.Health(remote.DirPut))
			}
		}
		es := r.log.of("a", remote.DirPut)
		if len(es) != 2*intervals {
			t.Fatalf("%d put probes over %d intervals, want %d: a pair each", len(es), intervals, 2*intervals)
		}
		for j := 1; j < len(es); j++ {
			gap, want := es[j].in-es[j-1].in, interval
			if j%2 == 1 {
				want = 0 // the pair's second, after a failure while healthy
			}
			if gap != want {
				t.Fatalf("put probe %d at %v, %v after the one before, want %v", j, es[j].in, gap, want)
			}
		}
		r.log.noOverlap(t)
	})
}

// "§2.8 one spurious failure" and "§2.8 recovery", with §8.5 on the clock: one
// failed probe costs a probe at once and nothing else; probes failing at once
// turn the store at the interval, with no transfer reaching the backend; once
// they pass, the store is re-admitted as its backoff ends, within one
// interval of it, and accepts work (RFC 3 §2.8, §8.5).
func TestProbeSpuriousFailureAndRecovery(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)

		once := a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		r.sleepTo(2*interval + interval/2)
		once()
		if !a.f.Healthy(remote.DirPut) {
			t.Fatalf("put unhealthy after one failed probe: %v", a.f.Health(remote.DirPut))
		}
		if es := r.log.of("a", remote.DirPut); len(es) != 3 || es[1].in != interval || es[2].in != 2*interval {
			t.Fatalf("put probes %+v, want at %v, again at once, then at %v", es, interval, 2*interval)
		}

		start := r.clock.Elapsed()
		undo := failHealth(a, remote.DirPut, remote.ErrTransient)
		turned := r.turnedAt(t, a, remote.DirPut, start+2*interval)
		if want := 3 * interval; turned != want {
			t.Fatalf("put turned at %v, want %v: the next probe and its pair's second at once", turned, want)
		}
		p := blockOf(a.suite(t), 1, 1, 100)
		err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt)
		if want := a.f.Health(remote.DirPut); err == nil || err != want {
			t.Fatalf("Upload to a put-unhealthy store = %v, want Flow.Health's error %v", err, want)
		}
		if n := callsOf(a.mem, "put"); n != 0 {
			t.Fatalf("a refused upload reached the store: %d puts, want 0", n)
		}

		undo()
		healed := r.healedAt(t, a, remote.DirPut, turned+backoff1+2*interval)
		if healed < turned+backoff1 || healed > turned+backoff1+interval {
			t.Fatalf("put healthy at %v, turned at %v: want within one interval past the backoff's end at %v", healed, turned, turned+backoff1)
		}
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload after re-admission = %v, want nil", err)
		}
		r.log.noOverlap(t)
	})
}

// "§2.8 per direction": a put probe refused for quota turns put alone, its
// Flow.Health naming the store and wrapping the cause, while fetches go on;
// a get probe answered ErrNotFound twice turns get alone, its Flow.Health
// wrapping ErrTransient, not ErrNotFound, a class no direction is unhealthy
// with; one answered ErrThrottled is neither a pass nor a failure and turns
// nothing (RFC 3 §2.8).
func TestProbeHealthIsPerDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		b := r.join(t, "b", "b", syncer.ProbeKey{}, nil)
		c := r.join(t, "c", "c", syncer.ProbeKey{}, nil)
		p := blockOf(a.suite(t), 1, 1, 100)
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("seed Upload = %v, want nil", err)
		}

		quota := &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"}
		failHealth(a, remote.DirPut, quota)
		failHealth(b, remote.DirGet, remote.ErrNotFound)
		failHealth(c, remote.DirPut, remote.ErrThrottled)
		failHealth(c, remote.DirGet, remote.ErrThrottled)
		r.sleepTo(10 * interval)

		herr := a.f.Health(remote.DirPut)
		var denied *remote.DeniedError
		if herr == nil || !errors.As(herr, &denied) || denied.Cause != remote.CauseQuota || !strings.Contains(herr.Error(), `"a"`) {
			t.Fatalf("a's Health(put) = %v, want an error naming store \"a\" and wrapping the quota refusal", herr)
		}
		if a.f.Healthy(remote.DirPut) {
			t.Errorf("a's Healthy(put) = true while Health(put) = %v", herr)
		}
		if !a.f.Healthy(remote.DirGet) {
			t.Fatalf("a's get unhealthy with only its put probe failing: %v", a.f.Health(remote.DirGet))
		}
		for _, err := range a.f.Fetch(t.Context(), p.Name, nil, nil) {
			if err != nil {
				t.Fatalf("Fetch from a put-unhealthy store = %v, want its chunks", err)
			}
		}

		if herr := b.f.Health(remote.DirGet); !errors.Is(herr, remote.ErrTransient) || errors.Is(herr, remote.ErrNotFound) {
			t.Errorf("b's Health(get) = %v, want an error wrapping remote.ErrTransient, not remote.ErrNotFound", herr)
		}
		if !b.f.Healthy(remote.DirPut) {
			t.Errorf("b's put unhealthy with only its get probe failing: %v", b.f.Health(remote.DirPut))
		}
		for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
			if !c.f.Healthy(d) {
				t.Errorf("c's direction %d unhealthy with every probe throttled: %v", d, c.f.Health(d))
			}
			if es := r.log.of("c", d); len(es) != 10 {
				t.Errorf("c's direction %d: %d probes over 10 intervals of throttled answers, want 10: one per interval, none at once", d, len(es))
			}
		}
		if err := a.f.Health(0); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Health of direction 0 = %v, want remote.ErrInvalid", err)
		}
		r.log.noOverlap(t)
	})
}

// "§2.8 refusal contained": an upload to a put-unhealthy store and a fetch
// and a prefetch from a get-unhealthy one fail at once with Flow.Health's
// error, counted once each under Refused.Unhealthy, holding no waiter and
// reaching no backend, while another store's transfers go on (RFC 3
// §2.8).
func TestRefusalIsContained(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		b := r.join(t, "b", "b", syncer.ProbeKey{}, nil)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(a, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirGet, 2*interval)

		p := blockOf(a.suite(t), 1, 1, 100)
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != a.f.Health(remote.DirPut) {
			t.Fatalf("Upload = %v, want Flow.Health(put)'s error", err)
		}
		for name, seq := range map[string]func() error{
			"Fetch":    func() error { return firstErr(a.f.Fetch(t.Context(), p.Name, nil, nil)) },
			"Prefetch": func() error { return firstErr(a.f.Prefetch(t.Context(), p.Name, nil, nil)) },
		} {
			if err := seq(); err != a.f.Health(remote.DirGet) {
				t.Fatalf("%s = %v, want Flow.Health(get)'s error", name, err)
			}
		}
		if n := callsOf(a.mem, "put") + callsOf(a.mem, "get"); n != 0 {
			t.Fatalf("refused transfers reached the store: %d calls, want 0", n)
		}
		up, fetch := storeStats(t, r.s, a.id, pool.UploadHalf), storeStats(t, r.s, a.id, pool.FetchHalf)
		if up.Refused.Unhealthy != 1 || fetch.Refused.Unhealthy != 2 {
			t.Fatalf("Refused.Unhealthy = %d put, %d get; want 1 and 2, one per refused call", up.Refused.Unhealthy, fetch.Refused.Unhealthy)
		}
		if up.QueueDepth != (syncer.ByClass[int]{}) || up.Waiters != (syncer.ByClass[int]{}) || up.WorkersBusy != 0 {
			t.Fatalf("a's upload half holds %+v queued, %+v waiters, %d busy after a refusal; want none", up.QueueDepth, up.Waiters, up.WorkersBusy)
		}

		q := blockOf(b.suite(t), 2, 1, 100)
		if err := b.f.Upload(t.Context(), q.Name, 1, q.Attempt); err != nil {
			t.Fatalf("Upload to the healthy store = %v, want nil", err)
		}
		if err := firstErr(b.f.Fetch(t.Context(), q.Name, nil, nil)); err != nil {
			t.Fatalf("Fetch from the healthy store = %v, want nil", err)
		}
		r.log.noOverlap(t)
	})
}

// firstErr ranges seq and returns its first error, nil if it yields none.
func firstErr(seq func(func(remote.Chunk, error) bool)) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}

// A direction flipping to unhealthy while an upload runs: the running upload
// completes, one queued behind it in a pool of one fails at its dispatch
// with Flow.Health's error and no put, and one called after the turn fails at
// once, holding no waiter (RFC 3 §2.8, §8.2).
func TestTurnRefusesTheQueuedAndLetsTheRunningFinish(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := a.suite(t)
		release, ok := se.Faults.Hold(remote.DirPut, 0, 1)
		if !ok {
			t.Fatal("Hold of a put refused")
		}
		running, queued := blockOf(se, 1, 1, 100), blockOf(se, 2, 1, 100)
		first := uploadAsync(t.Context(), a.f, running, running.Attempt)
		synctest.Wait()
		second := uploadAsync(t.Context(), a.f, queued, queued.Attempt)
		synctest.Wait()

		failHealth(a, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, 2*interval)
		late := blockOf(se, 3, 1, 100)
		third := uploadAsync(t.Context(), a.f, late, late.Attempt)
		synctest.Wait()
		select {
		case err := <-third:
			if err != a.f.Health(remote.DirPut) {
				t.Fatalf("an upload after the turn, the pool full = %v, want Flow.Health(put)'s error", err)
			}
		default:
			t.Fatalf("an upload after the turn waits for a worker, want refused at once")
		}
		release()
		if err := <-first; err != nil {
			t.Fatalf("the upload running at the turn = %v, want nil", err)
		}
		if err := <-second; err != a.f.Health(remote.DirPut) {
			t.Fatalf("the upload queued at the turn = %v, want Flow.Health(put)'s error", err)
		}
		if n := callsOf(a.mem, "put"); n != 1 {
			t.Fatalf("%d puts reached the store, want 1: the running upload's", n)
		}
		if st := storeStats(t, r.s, a.id, pool.UploadHalf); st.Refused.Unhealthy != 2 || st.WorkersBusy != 0 {
			t.Fatalf("Refused.Unhealthy = %d, WorkersBusy = %d; want 2, one at admission and one at dispatch, and 0", st.Refused.Unhealthy, st.WorkersBusy)
		}
		r.log.noOverlap(t)
	})
}

// The get direction flipping to unhealthy while a fetch runs: the running
// fetch completes, and one queued behind it in the pool of one fails at its
// dispatch with Flow.Health's error, no get of its own reaching the store
// (RFC 3 §2.8).
func TestTurnRefusesTheQueuedFetchAndLetsTheRunningFinish(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := a.suite(t)
		// Two blocks, so the second fetch queues rather than joins the first.
		p, q := blockOf(se, 1, 1, 100), blockOf(se, 2, 1, 100)
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the first block = %v, want nil", err)
		}
		if err := a.f.Upload(t.Context(), q.Name, 1, q.Attempt); err != nil {
			t.Fatalf("Upload of the second block = %v, want nil", err)
		}
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		running := fetchAsync(a.f.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		gets := callsOf(a.mem, "get")
		queued := fetchAsync(a.f.Fetch(t.Context(), q.Name, nil, q.Census()))
		synctest.Wait()

		failHealth(a, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirGet, 2*interval)
		release()
		if res := <-running; len(res.errs) != 0 || len(res.cs) != 1 {
			t.Fatalf("the fetch running at the turn yielded %d chunks and errors %v, want 1 and none", len(res.cs), res.errs)
		}
		if res := <-queued; len(res.cs) != 0 || len(res.errs) != 1 || res.errs[0] != a.f.Health(remote.DirGet) {
			t.Fatalf("the fetch queued at the turn yielded %d chunks and errors %v, want none and Flow.Health(get)'s error once", len(res.cs), res.errs)
		}
		if n := callsOf(a.mem, "get"); n != gets {
			t.Fatalf("%d gets reached the store, want %d: the running fetch's alone", n, gets)
		}
		if st := storeStats(t, r.s, a.id, pool.FetchHalf); st.Refused.Unhealthy != 1 || st.WorkersBusy != 0 {
			t.Fatalf("Refused.Unhealthy = %d, WorkersBusy = %d; want 1, the queued fetch at its dispatch, and 0", st.Refused.Unhealthy, st.WorkersBusy)
		}
	})
}

// §8.2's hung probe: a probe held past its bound fails with an error
// wrapping remote.ErrTransient, the next is sent only once the held call
// returned, and the direction turns within §8.5's one interval plus five
// bounds: at two bounds on a zero key and three on a two-store key whose
// check probe hangs too, no own probe being in flight to wait behind (RFC 3
// §2.8, §8.5).
func TestHungProbeFailsAtItsBound(t *testing.T) {
	for _, c := range []struct {
		name   string
		stores int
		key    syncer.ProbeKey
		turn   time.Duration // the pair's two bounds, and the check's on a shared key
	}{
		{"zero key", 1, syncer.ProbeKey{}, interval + 2*bound},
		{"two-store key", 2, sharedKey, interval + 3*bound},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				var ms []member
				for _, name := range []string{"a", "b"}[:c.stores] {
					m := r.join(t, name, "g", c.key, nil)
					ms = append(ms, m)
					m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut}, memory.Hold(0, make(chan struct{})))
				}
				turned := r.turnedAt(t, ms[0], remote.DirPut, interval+5*bound)
				if turned != c.turn {
					t.Fatalf("put turned at %v, want %v, within §8.5's one interval plus five bounds", turned, c.turn)
				}
				for _, m := range ms {
					if err := m.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) {
						t.Errorf("store %q Health(put) = %v, want an error wrapping remote.ErrTransient", m.name, err)
					}
				}
				if st := storeStats(t, r.s, ms[0].id, pool.UploadHalf); st.ProbeDuration.Sum != 2*bound {
					t.Errorf("ProbeDuration.Sum = %v on the called store, want %v: two probes, each cut at its bound", st.ProbeDuration.Sum, 2*bound)
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// A probe whose backend ignores its ctx: the next probe due is not sent
// while the held call has not returned, and fails a bound after it fell due,
// so a zero-key store turns at two bounds and a two-store key at three, its
// check probe never sent (RFC 3 §2.8).
func TestProbeIgnoringCtxHoldsTheSlotNotTheVerdict(t *testing.T) {
	for _, c := range []struct {
		name   string
		stores int
		key    syncer.ProbeKey
		turn   time.Duration
	}{
		{"zero key", 1, syncer.ProbeKey{}, interval + 2*bound},
		{"two-store key", 2, sharedKey, interval + 3*bound},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				deaf := make(chan struct{})
				// Registered after the syncer's Close, so it runs first and
				// Close's wait for the probe ends.
				t.Cleanup(func() { close(deaf) })
				a := r.join(t, "a", "g", c.key, deaf)
				ms := []member{a}
				if c.stores == 2 {
					ms = append(ms, r.join(t, "b", "g", c.key, nil))
				}
				turned := r.turnedAt(t, a, remote.DirPut, interval+5*bound)
				if turned != c.turn {
					t.Fatalf("put turned at %v, want %v", turned, c.turn)
				}
				for _, m := range ms {
					if m.f.Healthy(remote.DirPut) {
						t.Errorf("store %q put healthy, want turned with the group", m.name)
					}
				}
				if es := r.log.of("a", remote.DirPut); len(es) != 1 || es[0].out != -1 {
					t.Errorf("a's put probes %+v, want one, still held", es)
				}
				if es := r.log.of("b", remote.DirPut); len(es) != 0 {
					t.Errorf("b's put probes %+v, want none: the check is not sent while the slot waits", es)
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// The oldest store's prefix denied, its health object included: the check
// probe of the next member passes twice, so the oldest alone turns, with its
// own denial as the cause, and the next member's probe then serves the group
// once per interval while it stays healthy (RFC 3 §2.8).
func TestOldestStoresDeniedPrefixTurnsItAlone(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, accessErr)

		r.sleepTo(interval)
		var denied *remote.DeniedError
		if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseAccess {
			t.Fatalf("a's Health(put) = %v, want its access denial", err)
		}
		r.sleepTo(11 * interval)
		if !b.f.Healthy(remote.DirPut) {
			t.Fatalf("b's put unhealthy for a's prefix: %v", b.f.Health(remote.DirPut))
		}
		// A denial raises n to two, so a's own probes come two intervals apart.
		pairThenOwn(t, r.log.of("a", remote.DirPut), "a", interval, 2*interval, r.clock.Elapsed())
		es := r.log.of("b", remote.DirPut)
		var ins []time.Duration
		for _, e := range es {
			ins = append(ins, e.in)
		}
		want := []time.Duration{interval, interval} // the check, paired
		for k := 2; k <= 11; k++ {
			want = append(want, time.Duration(k)*interval)
		}
		if !slices.Equal(ins, want) {
			t.Errorf("b's put probes at %v, want %v: the check pair, then one per interval", ins, want)
		}
		r.log.noOverlap(t)
	})
}

// Every probe failing but the check probe's first: the check is a pair, so
// one spurious pass does not single out the called store, and the whole key
// turns, the shared probe staying with the oldest (RFC 3 §2.8).
func TestCheckProbeIsPaired(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		b.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2}, memory.Fail(remote.ErrTransient))

		r.sleepTo(interval)
		for _, m := range []member{a, b} {
			if m.f.Healthy(remote.DirPut) {
				t.Errorf("store %q put healthy, want the key turned", m.name)
			}
		}
		r.sleepTo(2 * interval)
		if es := r.log.of("a", remote.DirPut); len(es) != 3 || es[2].in != 2*interval {
			t.Errorf("a's put probes %+v, want the pair and the next shared probe at %v", es, 2*interval)
		}
		r.log.noOverlap(t)
	})
}

// A key turned by a key-wide outage, which then ends for every store but the
// oldest: the oldest's failure, which would hold the others, is checked on
// the next member, whose two passes single the oldest out, with its own
// cause, and re-admit the others as their backoff ends (RFC 3 §2.8).
func TestOldestStoresPrefixDoesNotHoldTheKey(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, accessErr)
		outage := failHealth(b, remote.DirPut, remote.ErrTransient)
		if turned := r.turnedAt(t, b, remote.DirPut, 2*interval); turned != interval {
			t.Fatalf("the key turned at %v, want %v", turned, interval)
		}

		var denied *remote.DeniedError
		if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseAccess {
			t.Fatalf("a's Health(put) at the turn = %v, want its own access denial", err)
		}
		if err := b.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) || errors.As(err, &denied) {
			t.Fatalf("b's Health(put) = %v, want its own check's transient failure, not a's denial", err)
		}
		outage()

		if healed := r.healedAt(t, b, remote.DirPut, 5*interval); healed != interval+backoff1 {
			t.Fatalf("b healthy at %v, want %v: checked on b at the next shared probe, re-admitted as its backoff ends", healed, interval+backoff1)
		}
		if es := r.log.of("b", remote.DirPut); len(es) < 3 || es[1].in != 2*interval || es[2].in != 2*interval {
			t.Errorf("b's put probes %+v, want the check pair at %v", es, 2*interval)
		}
		if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseAccess {
			t.Fatalf("a's Health(put) = %v, want its own access denial", err)
		}
		r.log.noOverlap(t)
	})
}

// A key turned by a key-wide outage that then ends for every store but the
// oldest, whose next probe passes once before failing again: that failure
// would only hold the others, which have a pass in their run, and it is
// checked all the same, so they are re-admitted at once (RFC 3 §2.8).
func TestFailureHoldingTheKeyAfterAPassIsChecked(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		const passing = 3 // a's third probe, the first at the second interval
		var n int
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { n++; return n != passing }}, memory.Fail(remote.ErrTransient))
		outage := failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirPut, 2*interval)
		outage()

		if healed := r.healedAt(t, b, remote.DirPut, 5*interval); healed != 2*interval {
			t.Fatalf("b healthy at %v, want %v: a's failure after its pass checked on b", healed, 2*interval)
		}
		if a.f.Healthy(remote.DirPut) {
			t.Errorf("a's put healthy, want it singled out")
		}
		r.log.noOverlap(t)
	})
}

// Each store the check singles out in turn is passed over by later checks,
// its own namespace known to fail: once every other member is singled out,
// the last one's failed pair stands with no check, and the stores singled
// out get only their own re-admission probes (RFC 3 §2.8).
func TestCheckSkipsAStoreKnownToFail(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		ms := []member{r.join(t, "a", "g", sharedKey, nil), r.join(t, "b", "g", sharedKey, nil), r.join(t, "c", "g", sharedKey, nil)}
		for k, m := range ms {
			failHealth(m, remote.DirPut, remote.ErrTransient)
			if turned := r.turnedAt(t, m, remote.DirPut, time.Duration(k+2)*interval); turned != time.Duration(k+1)*interval {
				t.Fatalf("store %q turned at %v, want %v", m.name, turned, time.Duration(k+1)*interval)
			}
		}
		pairThenOwn(t, r.log.of("a", remote.DirPut), "a", interval, interval, r.clock.Elapsed())
		// b's check pair at the first interval, then its own failed pair and
		// own probes: c's failure, which no store is sound to check, pauses
		// none of them.
		es := r.log.of("b", remote.DirPut)
		if len(es) < 2 || es[0].in != interval || es[1].in != interval {
			t.Fatalf("b's put probes %+v, want its check pair at %v first", es, interval)
		}
		pairThenOwn(t, es[2:], "b", 2*interval, interval, r.clock.Elapsed())
		r.log.noOverlap(t)
	})
}

// A check probe answered ErrThrottled is neither a pass nor a failure: the
// held failure is dropped, so the oldest store's failing prefix turns
// nobody while its check cannot be judged (RFC 3 §1.3, §2.8).
func TestThrottledCheckTurnsNobody(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(b, remote.DirPut, remote.ErrThrottled)

		r.sleepTo(10 * interval)
		for _, m := range []member{a, b} {
			if !m.f.Healthy(remote.DirPut) {
				t.Errorf("store %q put unhealthy with every check throttled: %v", m.name, m.f.Health(remote.DirPut))
			}
		}
		if es := r.log.of("b", remote.DirPut); len(es) != 10 {
			t.Errorf("b checked %d times over 10 intervals, want 10: one check per interval, each throttled", len(es))
		}
		r.log.noOverlap(t)
	})
}

// A store joining a group that is unhealthy starts healthy and takes the
// results of the group's next round, so it is refused at the group's next
// probe, not an interval later (RFC 3 §2.8).
func TestStoreJoiningAnUnhealthyGroup(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, 2*interval)

		r.sleepTo(interval + interval/2)
		c := r.join(t, "c", "g", sharedKey, nil)
		if !c.f.Healthy(remote.DirPut) {
			t.Fatalf("c's put unhealthy as it joins: %v", c.f.Health(remote.DirPut))
		}
		// The key's outage reaches c too, which the paused check calls first,
		// c being the only healthy member.
		failHealth(c, remote.DirPut, remote.ErrTransient)
		if turned := r.turnedAt(t, c, remote.DirPut, 4*interval); turned != 2*interval {
			t.Fatalf("c turned at %v, want %v: the group's next round, whose check calls c and gives it both failures", turned, 2*interval)
		}
		r.log.noOverlap(t)
	})
}

// The closed check stays ahead of the health refusal: a call on a closed
// flow of a put-unhealthy store, and a call after the syncer's Close, wrap
// remote.ErrInvalid, and the flow's counts under Closed, not Unhealthy (RFC 3
// §1.3, §2.8).
func TestCallAfterCloseOnAnUnhealthyStoreIsClosed(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		other := openFlow(t, r.s, a.id)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, 2*interval)

		if err := other.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		p := blockOf(a.suite(t), 1, 1, 100)
		if err := other.Upload(t.Context(), p.Name, 1, p.Attempt); !errors.Is(err, remote.ErrInvalid) {
			t.Fatalf("Upload on a closed flow of a put-unhealthy store = %v, want remote.ErrInvalid", err)
		}
		if st := storeStats(t, r.s, a.id, pool.UploadHalf); st.Refused.Closed != 1 || st.Refused.Unhealthy != 0 {
			t.Fatalf("Refused = %+v, want one Closed and no Unhealthy", st.Refused)
		}
		if err := r.s.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		if err := a.f.Upload(t.Context(), p.Name, 1, p.Attempt); !errors.Is(err, remote.ErrInvalid) {
			t.Fatalf("Upload after Close to a put-unhealthy store = %v, want remote.ErrInvalid", err)
		}
		r.log.noOverlap(t)
	})
}

// "§1.3 unregister", its probe half: Unregister while the oldest store's
// probe is held returns once that probe has returned, its failure turning
// nothing; the next member's probe serves the group, no probe of the
// unregistered store is sent again, and with the last member gone the loop
// ends, which the leak check sees (RFC 3 §1.3, §2.8).
func TestUnregisterEndsTheStoresProbes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut}, memory.Hold(0, make(chan struct{})))

		r.sleepTo(interval + time.Second)
		if es := r.log.of("a", remote.DirPut); len(es) != 1 || es[0].out != -1 {
			t.Fatalf("a's put probes %+v, want one held", es)
		}
		if err := a.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := r.s.Unregister(a.id); err != nil {
			t.Fatalf("Unregister(a) = %v, want nil", err)
		}
		if es := r.log.of("a", remote.DirPut); es[0].out == -1 {
			t.Fatalf("Unregister returned with a's probe still held")
		}

		r.sleepTo(10 * interval)
		if !b.f.Healthy(remote.DirPut) {
			t.Fatalf("b's put unhealthy after a's cancelled probe: %v", b.f.Health(remote.DirPut))
		}
		if es := r.log.of("a", remote.DirPut); len(es) != 1 {
			t.Errorf("a's put probes %+v after Unregister, want the held one only", es)
		}
		if es := r.log.of("b", remote.DirPut); len(es) < 9 {
			t.Errorf("b's put probes %+v, want one per interval after a left", es)
		}

		if err := b.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := r.s.Unregister(b.id); err != nil {
			t.Fatalf("Unregister(b) = %v, want nil", err)
		}
		n := len(r.log.of("b", remote.DirPut))
		r.sleepTo(20 * interval)
		if got := len(r.log.of("b", remote.DirPut)); got != n {
			t.Errorf("b probed %d times after its Unregister, want none", got-n)
		}
		r.log.noOverlap(t)
	})
}

// A store registering under a key whose last store just left, while that
// store's cancelled probe is still held by a backend ignoring its ctx: the
// new group's first probe is not sent until the held call returned, so the
// key never carries two probes in one direction (RFC 3 §2.8, RFC 4 §4.10).
func TestReRegisteringWaitsForTheKeysCancelledProbe(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		deaf := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(deaf) }) }
		// Registered after the syncer's Close, so it runs first.
		t.Cleanup(release)
		a := r.join(t, "a", "g", sharedKey, deaf)
		r.sleepTo(interval + time.Second)
		if err := a.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		left := make(chan error, 1)
		go func() { left <- r.s.Unregister(a.id) }()
		synctest.Wait()

		b := r.join(t, "b", "g", sharedKey, nil)
		r.sleepTo(4 * interval)
		if es := r.log.of("b", remote.DirPut); len(es) != 0 {
			t.Fatalf("b's put probes %+v while a's cancelled probe is held, want none", es)
		}
		select {
		case err := <-left:
			t.Fatalf("Unregister(a) = %v returned with its cancelled probe still held, want it to wait", err)
		default:
		}
		release()
		if err := <-left; err != nil {
			t.Fatalf("Unregister(a) = %v, want nil", err)
		}
		r.sleepTo(6 * interval)
		if es := r.log.of("b", remote.DirPut); len(es) == 0 {
			t.Errorf("b never probed once a's probe returned")
		}
		if !b.f.Healthy(remote.DirPut) {
			t.Errorf("b's put unhealthy: %v", b.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// Close racing an Unregister that is still ending its store's loop, its own
// under the zero key and the key's last otherwise, behind a probe a backend
// holds past its cancel: Close waits for that loop too, so no probe runs once
// it returned.
func TestCloseWaitsForALoopUnregisterIsEnding(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  syncer.ProbeKey
	}{{"zero key", syncer.ProbeKey{}}, {"shared key", sharedKey}} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				deaf := make(chan struct{})
				var once sync.Once
				release := func() { once.Do(func() { close(deaf) }) }
				t.Cleanup(release)
				a := r.join(t, "a", "g", tc.key, deaf)
				r.sleepTo(interval + time.Second)
				if es := r.log.of("a", remote.DirPut); len(es) != 1 || es[0].out != -1 {
					t.Fatalf("a's put probes %+v, want one, still held", es)
				}
				if err := a.f.Close(); err != nil {
					t.Fatalf("Flow.Close = %v, want nil", err)
				}
				left := make(chan error, 1)
				go func() { left <- r.s.Unregister(a.id) }()
				synctest.Wait()
				closed := make(chan error, 1)
				go func() { closed <- r.s.Close() }()
				synctest.Wait()
				select {
				case err := <-closed:
					t.Fatalf("Close = %v returned with a's cancelled probe still held, want it to wait", err)
				case err := <-left:
					t.Fatalf("Unregister(a) = %v returned with its cancelled probe still held, want it to wait", err)
				default:
				}
				release()
				if err := <-closed; err != nil {
					t.Fatalf("Close = %v, want nil", err)
				}
				if err := <-left; err != nil {
					t.Fatalf("Unregister(a) = %v, want nil", err)
				}
				for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
					for _, e := range r.log.of("a", d) {
						if e.out == -1 {
							t.Errorf("a's %v probe %+v still running once Close returned", d, e)
						}
					}
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// Flow.Health and Flow.Healthy read the published snapshot and take no lock:
// they return while the test holds the store's health locks, both halves'
// locks and the registry's (RFC 3 §1.3).
func TestHealthTakesNoLock(t *testing.T) {
	prof.Watch(t, prof.Options{})
	e := newEnv(t, 1, 1, envMax)
	e.register(t)
	unlock := []func(){
		pool.LockHealth(e.s, e.id, pool.UploadHalf), pool.LockHealth(e.s, e.id, pool.FetchHalf),
		pool.LockRegistry(e.s), pool.LockHalf(e.s, pool.UploadHalf), pool.LockHalf(e.s, pool.FetchHalf),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.f.Health(remote.DirPut)
		_ = e.f.Healthy(remote.DirGet)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // bounded wait is the assertion: a call blocked on a lock never returns
		t.Errorf("Flow.Health did not return while the locks were held")
	}
	for _, u := range unlock {
		u()
	}
	<-done
}

// A key turned by a key-wide outage that a's own probe and x's denied check
// saw, so c took x's denial as its cause and a doubled backoff: x then leaves,
// b joins, and a is re-admitted at 2 intervals while c waits for 3. It returns
// the key at 2 intervals plus a second: a and b healthy, c unhealthy, the
// members a, c, b in that order, so a's next failure is held and checked on c.
func heldBehindC(t *testing.T, r *probeRig) (a, b, c member) {
	t.Helper()
	a = r.join(t, "a", "g", sharedKey, nil)
	x := r.join(t, "x", "g", sharedKey, nil)
	c = r.join(t, "c", "g", sharedKey, nil)
	aOutage := failHealth(a, remote.DirPut, remote.ErrTransient)
	failHealth(x, remote.DirPut, accessErr)
	if turned := r.turnedAt(t, c, remote.DirPut, 2*interval); turned != interval {
		t.Fatalf("the key turned at %v, want %v", turned, interval)
	}
	var denied *remote.DeniedError
	if err := a.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) || errors.As(err, &denied) {
		t.Fatalf("a's Health(put) at the turn = %v, want its own transient failure, not x's denial", err)
	}
	aOutage()
	r.leave(t, x)
	b = r.join(t, "b", "g", sharedKey, nil)
	r.sleepTo(2*interval + time.Second)
	if !a.f.Healthy(remote.DirPut) || !b.f.Healthy(remote.DirPut) || c.f.Healthy(remote.DirPut) {
		t.Fatalf("at %v: a's put healthy %v, b's %v, c's %v; want a and b healthy, c not yet re-admitted", r.clock.Elapsed(), a.f.Healthy(remote.DirPut), b.f.Healthy(remote.DirPut), c.f.Healthy(remote.DirPut))
	}
	return a, b, c
}

// One failed probe of a, held because c is unhealthy and found a's alone by
// c's two passes, is one failure of a's run, not a pair: a stays healthy
// (RFC 3 §2.8, "one spurious failure"), and is probed again at once, so a
// failure that persists turns it alone at that probe, with its own cause.
func TestHeldFailureFoundOwnTurnsOnlyAPair(t *testing.T) {
	t.Run("once", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			r := newProbeRig(t, 1)
			a, b, c := heldBehindC(t, r)
			a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))

			r.sleepTo(3*interval + time.Second)
			if n := r.log.countAt("a", remote.DirPut, 3*interval); n != 2 {
				t.Fatalf("a had %d put probes at %v, want 2: the failed one and the next at once", n, 3*interval)
			}
			r.healthyUntil(t, 6*interval, "one failed probe of a turns nobody", a, b, c)
			r.log.noOverlap(t)
		})
	})
	t.Run("persisting", func(t *testing.T) {
		prof.Watch(t, prof.Options{})
		synctest.Test(t, func(t *testing.T) {
			r := newProbeRig(t, 1)
			a, b, c := heldBehindC(t, r)
			failHealth(a, remote.DirPut, accessErr)

			if turned := r.turnedAt(t, a, remote.DirPut, 4*interval); turned != 3*interval {
				t.Fatalf("a turned at %v, want %v: its second failure at once, checked again", turned, 3*interval)
			}
			if n := r.log.countAt("a", remote.DirPut, 3*interval); n != 2 {
				t.Fatalf("a had %d put probes at %v, want 2: the held failure is the first of the pair", n, 3*interval)
			}
			var denied *remote.DeniedError
			if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseAccess {
				t.Fatalf("a's Health(put) = %v, want its own access denial", err)
			}
			for _, m := range []member{b, c} {
				if !m.f.Healthy(remote.DirPut) {
					t.Errorf("store %q put unhealthy for a's prefix: %v", m.name, m.f.Health(remote.DirPut))
				}
			}
			r.log.noOverlap(t)
		})
	})
}

// a failing for an outage while the check store's prefix is refused for
// quota: a's held failure and the failed check turn it with its own outage as
// the cause, not the check store's quota refusal (RFC 3 §2.8).
func TestCalledStoreTurnsOnItsOwnCause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c := heldBehindC(t, r)
		failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(c, remote.DirPut, &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"})

		if turned := r.turnedAt(t, a, remote.DirPut, 4*interval); turned != 3*interval {
			t.Fatalf("a turned at %v, want %v", turned, 3*interval)
		}
		var denied *remote.DeniedError
		if err := a.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) || errors.As(err, &denied) {
			t.Fatalf("a's Health(put) = %v, want its own transient failure, not c's quota refusal", err)
		}
		if err := b.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseQuota {
			t.Fatalf("b's Health(put) = %v, want the failed check's quota refusal", err)
		}
		r.log.noOverlap(t)
	})
}

// A store joining a key whose probed store is singled out takes that store's
// failure as the first of its pair and the second at once, deciding the wait
// on its own state: it turns at the group's next probe, not an interval later
// (RFC 3 §2.8).
func TestJoinerBehindASingledOutStoreTakesItsSecondAtOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		singledOutHolder(t, r)
		c := r.join(t, "c", "g", sharedKey, nil)
		failHealth(c, remote.DirPut, remote.ErrTransient)
		if turned := r.turnedAt(t, c, remote.DirPut, 4*interval); turned != 2*interval {
			t.Fatalf("c turned at %v, want %v: the group's next probe and its pair's second at once", turned, 2*interval)
		}
		r.log.noOverlap(t)
	})
}

// The probed store leaving hands the shared probe to a sound member, passing
// over one already singled out: only its own re-admission probes reach the
// singled-out store after (RFC 3 §2.8).
func TestLeaveHandsTheProbeToASoundMember(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		failHealth(a, remote.DirPut, accessErr)
		r.turnedAt(t, a, remote.DirPut, 2*interval)
		failHealth(b, remote.DirPut, accessErr)
		r.turnedAt(t, b, remote.DirPut, 3*interval)

		r.leave(t, c) // the probe wraps to a, with no sound member left
		d := r.join(t, "d", "g", sharedKey, nil)
		r.leave(t, a) // the next member, b, is singled out; d is sound
		left := r.clock.Elapsed()

		r.sleepTo(6 * interval)
		ownOnlyAfter(t, r.log.of("b", remote.DirPut), "b", left, 2*interval, 6*interval) // a denial raised n to two
		if es := r.log.of("d", remote.DirPut); len(es) < 3 {
			t.Errorf("d's put probes %+v, want one per interval once a left", es)
		}
		if !d.f.Healthy(remote.DirPut) {
			t.Errorf("d's put unhealthy: %v", d.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// A probe failing for a class a direction can be unhealthy with keeps it: a
// get probe's ErrCorrupt, or an ErrDenied, reaches the refused Fetch as it
// is. One failing for no such class, a get probe's ErrNotFound or an
// ErrInvalid, even one also matching ErrTransient, reaches it wrapping
// remote.ErrTransient and not that class, so it never reads as a missing
// block (RFC 3 §2.8).
func TestRefusalCauseIsAHealthClass(t *testing.T) {
	for _, c := range []struct {
		name         string
		cause, class error
		kept         bool
	}{
		{"corrupt", remote.ErrCorrupt, remote.ErrCorrupt, true},
		{"denied", accessErr, remote.ErrDenied, true},
		{"not found", remote.ErrNotFound, remote.ErrNotFound, false},
		{"invalid", remote.ErrInvalid, remote.ErrInvalid, false},
		{"transient and not found", fmt.Errorf("%w: %w", remote.ErrTransient, remote.ErrNotFound), remote.ErrNotFound, false},
		{"transient and invalid", fmt.Errorf("%w: %w", remote.ErrTransient, remote.ErrInvalid), remote.ErrInvalid, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
				failHealth(a, remote.DirGet, c.cause)
				r.turnedAt(t, a, remote.DirGet, 2*interval)

				p := blockOf(a.suite(t), 1, 1, 100)
				err := firstErr(a.f.Fetch(t.Context(), p.Name, nil, nil))
				if err != a.f.Health(remote.DirGet) {
					t.Fatalf("Fetch = %v, want Flow.Health(get)'s error", err)
				}
				switch {
				case c.kept && !errors.Is(err, c.class):
					t.Fatalf("Fetch = %v, want an error wrapping %v", err, c.class)
				case !c.kept && (errors.Is(err, c.class) || !errors.Is(err, remote.ErrTransient)):
					t.Fatalf("Fetch = %v, want an error wrapping remote.ErrTransient and not %v", err, c.class)
				}
				r.log.noOverlap(t)
			})
		})
	}
}

// A probe falling due behind a cancelled call that ignores its ctx and
// returns inside the wait is sent with a bound of its own, so its answer two
// seconds later passes rather than failing on what was left of the wait's
// bound (RFC 3 §2.8).
func TestProbeAfterTheWaitHasItsOwnBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		deaf, slow := make(chan struct{}), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(deaf) }) }
		t.Cleanup(release)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, deaf)
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2, Count: 1}, memory.Hold(0, slow))

		const returns = 9 * time.Second // the held call returns this far into the next probe's wait
		const answer = 2 * time.Second  // and the next probe answers this long after it is sent
		sent := interval + bound + returns
		r.sleepTo(sent)
		release()
		r.sleepTo(sent + answer)
		close(slow)
		synctest.Wait()

		es := r.log.of("a", remote.DirPut)
		if len(es) != 2 || es[1].in != sent || es[1].out != sent+answer {
			t.Fatalf("a's put probes %+v, want the held one and one sent at %v answering at %v", es, sent, sent+answer)
		}
		if err := a.f.Health(remote.DirPut); err != nil {
			t.Fatalf("a's Health(put) = %v, want nil: the second probe passed within its own bound", err)
		}
		r.log.noOverlap(t)
	})
}

// A key turned by a key-wide outage, after which only the oldest store's
// prefix refuses, for quota: the check singles it out, and its Flow.Health
// wraps the quota refusal, not the outage that turned it (RFC 3 §2.8).
func TestSingledOutStoreTakesItsOwnCause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		aOutage := failHealth(a, remote.DirPut, remote.ErrTransient)
		bOutage := failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, 2*interval)
		if err := a.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) {
			t.Fatalf("a's Health(put) at the turn = %v, want the outage's transient failure", err)
		}
		aOutage()
		bOutage()
		failHealth(a, remote.DirPut, &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"})

		r.sleepTo(2*interval + time.Second)
		var denied *remote.DeniedError
		if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseQuota {
			t.Fatalf("a's Health(put) once the check singled it out = %v, want its own quota refusal", err)
		}
		if !b.f.Healthy(remote.DirPut) {
			t.Errorf("b's put still unhealthy at %v: %v", r.clock.Elapsed(), b.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// Close stops a loop whose probe is in flight and returns only once that
// probe has returned, so no probe runs once Close has (RFC 3 §1.3).
func TestCloseWaitsForItsLoopsProbe(t *testing.T) {
	for _, c := range []struct {
		name string
		at   time.Duration
	}{
		{"within its bound", interval + time.Second},
		{"past its bound", interval + bound + time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				r := newProbeRig(t, 1)
				deaf := make(chan struct{})
				var once sync.Once
				release := func() { once.Do(func() { close(deaf) }) }
				t.Cleanup(release)
				r.join(t, "a", "g", sharedKey, deaf)
				r.sleepTo(c.at)
				if es := r.log.of("a", remote.DirPut); len(es) != 1 || es[0].out != -1 {
					t.Fatalf("a's put probes at %v %+v, want one, still held", c.at, es)
				}
				closed := make(chan error, 1)
				go func() { closed <- r.s.Close() }()
				synctest.Wait()
				select {
				case err := <-closed:
					t.Fatalf("Close = %v returned with a's probe still held, want it to wait", err)
				default:
				}
				release()
				if err := <-closed; err != nil {
					t.Fatalf("Close = %v, want nil", err)
				}
				for _, d := range []remote.Direction{remote.DirPut, remote.DirGet} {
					for _, e := range r.log.of("a", d) {
						if e.out == -1 {
							t.Errorf("a's %v probe %+v still running once Close returned", d, e)
						}
					}
				}
			})
		})
	}
}

// A throttled probe while a store is part way through its failed run counts
// for nothing and hurries nothing: the next probe goes an interval later, not
// at once, so a service that asked to be sent less is not probed back to
// back (RFC 3 §1.3, §2.8).
func TestThrottledProbeMidRunWaitsAnInterval(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2}, memory.Fail(remote.ErrThrottled))

		r.sleepTo(2*interval + time.Second)
		es := r.log.of("a", remote.DirPut)
		if len(es) != 3 || es[0].in != interval || es[1].in != interval || es[2].in != 2*interval {
			t.Fatalf("a's put probes %+v, want the failed one and the throttled second at %v, then one at %v", es, interval, 2*interval)
		}
		if !a.f.Healthy(remote.DirPut) {
			t.Errorf("a's put unhealthy on one failure and throttled answers: %v", a.f.Health(remote.DirPut))
		}
		r.log.noOverlap(t)
	})
}

// a failing twice, each failure held because c is unhealthy: c's first check
// fails, so a's first failure is a's alone; at the second, c's check passes
// and its second fails, and the results reach b in the order they came, a
// failure, a pass and a failure, so b sees no two failures in a row and
// stays healthy, while a, failing twice, turns with its own cause (RFC 3
// §2.8).
func TestCheckPassThenFailKeepsOthersHealthy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c := heldBehindC(t, r)
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 2}, memory.Fail(remote.ErrTransient))
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		cErr := fmt.Errorf("c's check: %w", remote.ErrTransient)
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 3, Count: 1}, memory.Fail(cErr))

		r.sleepTo(3*interval + time.Second)
		if es := r.log.of("c", remote.DirPut); len(es) < 3 || es[len(es)-3].in != 3*interval {
			t.Fatalf("c's put probes %+v, want its three checks at %v", es, 3*interval)
		}
		if err := a.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) || errors.Is(err, cErr) {
			t.Fatalf("a's Health(put) = %v, want its own transient failure, not c's check error", err)
		}
		r.healthyUntil(t, 6*interval, "a failure, a pass and a failure are no pair", b)
		r.log.noOverlap(t)
	})
}

// One failed probe of a, held because c is unhealthy, and c's check failing
// for c's own refusal: a's failure is one failure of a's run, so a is probed
// again at once, and its pass leaves a and b healthy rather than turning them
// on one failure of a (RFC 3 §2.8).
func TestFailedCheckAfterAFirstFailureProbesItAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c := heldBehindC(t, r)
		failHealth(c, remote.DirPut, accessErr)
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		r.sleepTo(3*interval + time.Second)
		if !a.f.Healthy(remote.DirPut) || !b.f.Healthy(remote.DirPut) {
			t.Errorf("a's put healthy %v, b's %v, want both: one failure of a and c's refusal are no pair", a.f.Healthy(remote.DirPut), b.f.Healthy(remote.DirPut))
		}
		if n := r.log.countAt("a", remote.DirPut, 3*interval); n != 2 {
			t.Errorf("a had %d put probes at %v, want 2: its failure and the probe again at once", n, 3*interval)
		}
		r.log.noOverlap(t)
	})
}

// A store singled out holds the shared probe once the member it had left
// leaves, and a store joining after is sound: the joiner takes the shared
// probe before the singled-out store is probed again, so the joiner stays
// healthy and the singled-out store is probed only by its own re-admission
// probes (RFC 3 §2.8).
func TestSingledOutHolderHandsTheProbeToAJoiner(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		singledOutHolder(t, r)
		d := r.join(t, "d", "g", sharedKey, nil)
		joined := r.clock.Elapsed()

		r.healthyUntil(t, 6*interval, "a's prefix is a's alone", d)
		ownOnlyAfter(t, r.log.of("a", remote.DirPut), "a", joined, 2*interval, 6*interval) // a denial raised n to two
		probedAt := map[time.Duration]bool{}
		for _, e := range r.log.of("d", remote.DirPut) {
			probedAt[e.in] = true
		}
		for at := 3 * interval; at < 6*interval; at += interval {
			if !probedAt[at] {
				t.Errorf("d's put probes %+v, want one at %v: d holds the shared probe", r.log.of("d", remote.DirPut), at)
			}
		}
		r.log.noOverlap(t)
	})
}

// A store joining behind a singled-out holder takes the shared probe before
// the holder is probed again, so the holder's refusals never reach it: one
// failure of the joiner's own is one failure of its run, not a turn
// (RFC 3 §2.8).
func TestJoinerBehindASingledOutHolderTurnsOnlyOnItsOwnPair(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		singledOutHolder(t, r)
		c := r.join(t, "c", "g", sharedKey, nil)
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		joined := r.clock.Elapsed()

		r.healthyUntil(t, 6*interval, "one failure of c and a's refusals are no pair", c)
		ownOnlyAfter(t, r.log.of("a", remote.DirPut), "a", joined, 2*interval, 6*interval) // a denial raised n to two
		r.log.noOverlap(t)
	})
}

// singledOutHolder makes a, refused for access, singled out by its own
// failures while b is in the group, then lets b leave, so a holds the shared
// probe with no sound member left.
func singledOutHolder(t *testing.T, r *probeRig) member {
	t.Helper()
	a := r.join(t, "a", "g", sharedKey, nil)
	b := r.join(t, "b", "g", sharedKey, nil)
	failHealth(a, remote.DirPut, accessErr)
	r.turnedAt(t, a, remote.DirPut, 2*interval)
	r.leave(t, b)
	return a
}

// outage turns a, b and c on the shared key with a failure of every probe;
// end ends it.
func outage(t *testing.T, r *probeRig) (a, b, c member, end func()) {
	t.Helper()
	a = r.join(t, "a", "g", sharedKey, nil)
	b = r.join(t, "b", "g", sharedKey, nil)
	c = r.join(t, "c", "g", sharedKey, nil)
	var undo []func()
	for _, m := range []member{a, b, c} {
		undo = append(undo, failHealth(m, remote.DirPut, remote.ErrTransient))
	}
	r.turnedAt(t, c, remote.DirPut, 2*interval)
	for _, m := range []member{a, b} {
		if m.f.Healthy(remote.DirPut) {
			t.Fatalf("store %q put healthy after the key-wide outage, want unhealthy", m.name)
		}
	}
	return a, b, c, func() {
		for _, u := range undo {
			u()
		}
	}
}

// refuseAfterAPass refuses every put probe of m's store for access but the
// first: that pass lifts the pause of own probes an outage confirmed by a
// check sets, so the rounds after it run as they do with own probes not
// paused.
func refuseAfterAPass(m member) {
	var n atomic.Int64
	m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { return n.Add(1) > 1 }}, memory.Fail(accessErr))
}

// passFailPass answers m's put probes pass, fail, pass, then fails every
// one, counting them in n.
func passFailPass(m member, n *atomic.Int64) {
	passFirstAndThird := func(memory.Match) bool { k := n.Add(1); return k != 1 && k != 3 }
	m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: passFirstAndThird}, memory.Fail(remote.ErrTransient))
}

// A called store whose probes answer throttled after an outage hands the
// shared probe on, so the other stores are probed and re-admitted rather than
// held unhealthy behind it (RFC 3 §2.8).
func TestThrottledHolderHandsTheProbeOn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c, end := outage(t, r)
		failHealth(a, remote.DirPut, remote.ErrThrottled)
		end()
		for _, m := range []member{b, c} {
			r.healedAt(t, m, remote.DirPut, 20*interval)
		}
		r.log.noOverlap(t)
	})
}

// A throttled member the rotation does not reach holds no store behind it:
// after an outage, with a refused and b throttled, the rotation, left on b by
// the outage's confirming check, checks a's failure on c and b is never
// probed. c's passes find a's refusal a's alone,
// so c is re-admitted and a stays unhealthy. a's first probe after the
// outage passes, so the checks run as they do with own probes not paused
// (RFC 3 §2.8).
func TestAnUnreachedThrottledMemberHoldsNoStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c, end := outage(t, r)
		failHealth(b, remote.DirPut, remote.ErrThrottled)
		end()
		probesOfB := len(r.log.of("b", remote.DirPut))
		refuseAfterAPass(a)
		healed := r.healedAt(t, c, remote.DirPut, 20*interval)
		if a.f.Healthy(remote.DirPut) {
			t.Errorf("a's put healthy at %v, refused for access, want unhealthy: c's passes are not a's", healed)
		}
		if got := len(r.log.of("b", remote.DirPut)) - probesOfB; got != 0 {
			t.Errorf("b had %d put probes after the outage by %v, want none: the rotation checks a's failure on c", got, healed)
		}
		r.log.noOverlap(t)
	})
}

// Five stores after an outage, a refused and b, c and d throttled: a's
// failure is checked on the member the rotation reaches, whose throttled
// answer moves the check once, to the next sound member, and a second
// throttled answer hands the shared probe on, so e is re-admitted rather
// than held unhealthy behind them. a's first probe after the outage passes,
// so the checks run as they do with own probes not paused (RFC 3 §2.8).
func TestThrottledChecksHandTheProbeOn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c, end := outage(t, r)
		d := r.join(t, "d", "g", sharedKey, nil)
		e := r.join(t, "e", "g", sharedKey, nil)
		var outs []func()
		for _, m := range []member{d, e} {
			outs = append(outs, failHealth(m, remote.DirPut, remote.ErrTransient))
			r.turnedAt(t, m, remote.DirPut, 6*interval)
		}
		throttled := []string{b.name, c.name, d.name}
		for _, m := range []member{b, c, d} {
			failHealth(m, remote.DirPut, remote.ErrThrottled)
		}
		start := r.clock.Elapsed()
		end()
		for _, out := range outs {
			out()
		}
		refuseAfterAPass(a)
		r.healedAt(t, e, remote.DirPut, start+20*interval)
		// a's rounds are the instants a is probed at: count the throttled
		// checks beside each, and e's probes.
		var movedAt time.Duration = -1 // a's first round with two throttled checks
		var last time.Duration = -1
		for _, x := range r.log.of(a.name, remote.DirPut) {
			if x.in < start || x.in == last {
				continue
			}
			last = x.in
			k := 0 // the throttled stores probed in the round
			for _, name := range throttled {
				if r.log.countAt(name, remote.DirPut, x.in) > 0 {
					k++
				}
			}
			if k > 2 {
				t.Errorf("%d throttled stores put-checked at %v in a's round, want at most 2: the check moves once", k, x.in)
			}
			if n := r.log.countAt(e.name, remote.DirPut, x.in); k == 2 && n != 0 {
				t.Errorf("e had %d put probes at %v beside two throttled checks, want none: the second hands the shared probe on", n, x.in)
			}
			if k == 2 && movedAt < 0 {
				movedAt = x.in
			}
		}
		if movedAt < 0 {
			t.Fatalf("no round of a after the outage had two throttled put checks, want the first moved to a second throttled store")
		}
		for _, x := range r.log.of(a.name, remote.DirPut) {
			if x.in > movedAt && x.in <= movedAt+interval {
				t.Errorf("a put-probed at %v, the round after its two throttled checks at %v, want the shared probe handed on past a", x.in, movedAt)
			}
		}
		r.log.noOverlap(t)
	})
}

// After a key-wide outage pauses own probes, a, the called store, answers
// pass and fail in turn while c keeps failing, and x, tripped by its window,
// has recovered. Each pass of a lifts the pause, and its next failure, checked
// on c, would set it again at once if the check went to the next sound store
// every time. The rotation runs whenever a is unhealthy, so the check reaches
// x, whose pass lifts the pause for good, and x's own probes re-admit it
// (RFC 3 §2.8).
func TestAnAlternatingStoreDoesNotHoldThePause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		r.tripByWindow(t, x)
		undoA := failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(c, remote.DirPut, remote.ErrTransient)
		undoX := failHealth(x, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval) // the pause
		undoA()
		undoX()
		var n atomic.Int64
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: func(memory.Match) bool { return n.Add(1)%2 == 0 }}, memory.Fail(remote.ErrTransient))
		r.healedAt(t, x, remote.DirPut, r.clock.Elapsed()+time.Hour)
		r.log.noOverlap(t)
	})
}

// cycle answers m's put probes from now on by answers, in turn: P passes, F
// fails, T is throttled, until the test ends. The turn is read from the
// probe log, so it holds while m's probes do not overlap (noOverlap).
func cycle(r *probeRig, m member, answers string) {
	from := len(r.log.of(m.name, remote.DirPut))
	at := func(want byte) func(memory.Match) bool {
		return func(memory.Match) bool {
			return answers[(len(r.log.of(m.name, remote.DirPut))-from-1)%len(answers)] == want
		}
	}
	m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: at('F')}, memory.Fail(remote.ErrTransient))
	m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: at('T')}, memory.Fail(remote.ErrThrottled))
}

// After a key-wide outage pauses own probes, a and h answer pass, fail and
// throttled in step, a's failures checked on h and h's on a, while x, tripped
// by its window, has recovered. Were the check of an unhealthy called store
// to go to the first healthy member whenever the last round chose another,
// a's throttled check would hand the probe to h, h's round would choose a,
// and a's next failure would go to h again, so the rotation never reaches x.
// The healthy pick and the rotation take turns, so a check reaches x, whose
// pass lifts the pause, and x's own probes re-admit it (RFC 3 §2.8).
func TestStoresInStepDoNotHoldThePause(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		r.tripByWindow(t, x)
		undoX := failHealth(x, remote.DirPut, remote.ErrTransient)
		undoA := failHealth(a, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, r.clock.Elapsed()+2*interval)
		h := r.join(t, "h", "g", sharedKey, nil)
		undoA()
		cycle(r, a, "PFTF")
		cycle(r, h, "PFFT")
		r.sleepTo(r.clock.Elapsed() + interval + time.Second) // the pause
		undoX()
		r.healedAt(t, x, remote.DirPut, r.clock.Elapsed()+10*time.Minute)
		r.log.noOverlap(t)
	})
}

// Seven stores under one key, own probes not paused: a and b unhealthy and
// throttled, c unhealthy and failing, x unhealthy from an outage and sound
// again, y and z healthy and throttled, h healthy and failing. Each failure
// of h is checked on the next sound stores, a and b, whose throttled answers
// hand the probe on to c; c's failures are checked in turn on y and z on
// alternate rounds, the rotation taking the others, and y's and z's
// throttled answers hand it back to h. Were h's checks to set the rotation's
// place back to the store after h each time, the rotation would never get
// past a and b to x, which the shared probe and its checks are then the only
// way to re-admit (RFC 3 §2.8).
func TestThrottledChecksOfAHealthyStoreDoNotHoldTheRotation(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 2)
		ms, undo := map[string]member{}, map[string]func(){}
		for _, n := range []string{"a", "b", "c", "x"} {
			ms[n] = r.join(t, n, "g", sharedKey, nil)
			undo[n] = failHealth(ms[n], remote.DirPut, remote.ErrTransient)
		}
		x := ms["x"]
		r.turnedAt(t, x, remote.DirPut, r.clock.Elapsed()+3*interval)
		for n, until := len(r.log.of("x", remote.DirPut)), r.clock.Elapsed()+time.Minute; len(r.log.of("x", remote.DirPut)) == n; {
			if r.clock.Elapsed() >= until {
				t.Fatalf("no check called x by %v, want one while it still fails", until)
			}
			r.sleepTo(r.clock.Elapsed() + time.Second) // until a check calls x, failing still
		}
		for _, n := range []string{"y", "z", "h"} {
			ms[n] = r.join(t, n, "g", sharedKey, nil)
		}
		for _, n := range []string{"a", "b", "x"} {
			undo[n]()
		}
		for _, n := range []string{"a", "b", "y", "z"} {
			failHealth(ms[n], remote.DirPut, remote.ErrThrottled)
		}
		failHealth(ms["h"], remote.DirPut, remote.ErrTransient)
		r.healedAt(t, x, remote.DirPut, r.clock.Elapsed()+10*time.Minute)
		r.log.noOverlap(t)
	})
}

// After a key-wide outage pauses own probes, a, the called store, answers
// pass, fail, pass, while c keeps failing and x, tripped by its window, fails
// too. The failure between the passes is checked on x, whose failure is its
// own prefix's, so the round is dropped; the failure still ends a's run of
// passes, so the pass after it does not pair with the one before, and no
// store shared evidence turned is re-admitted on one pass (RFC 3 §2.8).
func TestPassFailPassReadmitsNoStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		c := r.join(t, "c", "g", sharedKey, nil)
		x := r.join(t, "x", "g", sharedKey, nil)
		r.tripByWindow(t, x)
		undoA := failHealth(a, remote.DirPut, remote.ErrTransient)
		failHealth(c, remote.DirPut, remote.ErrTransient)
		failHealth(x, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, c, remote.DirPut, r.clock.Elapsed()+2*interval)
		undoA()
		var n atomic.Int64
		passFailPass(a, &n)
		start := r.clock.Elapsed()
		for r.clock.Elapsed() < start+2*time.Minute {
			r.sleepTo(r.clock.Elapsed() + time.Second)
			for _, m := range []member{a, c} {
				if m.f.Healthy(remote.DirPut) {
					t.Fatalf("store %q re-admitted at +%v after a's put probes answered pass, fail, pass (%d so far), want two consecutive passes first", m.name, r.clock.Elapsed()-start, n.Load())
				}
			}
		}
		if got := n.Load(); got < 3 {
			t.Errorf("a had %d put probes in two minutes, want at least 3: the row needs its pass, fail, pass", got)
		}
	})
}

// After a key-wide outage, a, the called store, answers pass, fail, pass,
// while b answers throttled: a's failure is checked on b, whose throttled
// answer, with no other sound member to move the check to (the next after b
// is a itself), leaves the shared probe with a and drops the round; the
// failure still ends a's run of passes, so the pass after it does not pair
// with the one before (RFC 3 §2.8).
func TestAThrottledCheckEndsTheRunOfPasses(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		b := r.join(t, "b", "g", sharedKey, nil)
		undoA := failHealth(a, remote.DirPut, remote.ErrTransient)
		undoB := failHealth(b, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirPut, r.clock.Elapsed()+2*interval)
		if a.f.Healthy(remote.DirPut) {
			t.Fatalf("a's put healthy after the key-wide outage, want unhealthy")
		}
		undoA()
		undoB()
		failHealth(b, remote.DirPut, remote.ErrThrottled)
		var n atomic.Int64
		passFailPass(a, &n)
		for start := r.clock.Elapsed(); r.clock.Elapsed() < start+time.Minute; {
			r.sleepTo(r.clock.Elapsed() + time.Second)
			if a.f.Healthy(remote.DirPut) {
				t.Fatalf("a re-admitted after %d put probes (pass, fail, pass), want two consecutive passes first", n.Load())
			}
		}
		if got := n.Load(); got < 3 {
			t.Errorf("a had %d put probes, want at least 3", got)
		}
	})
}

// After a key-wide outage pauses own probes, a, the called store, answers
// pass, fail, pass. The check of its failure is held until its check store
// leaves, so the round is dropped; the failure still ends a's run of passes,
// so the pass after it does not pair with the one before, and no store shared
// evidence turned is re-admitted on one pass (RFC 3 §2.8).
func TestALeavingCheckStoreEndsTheRunOfPasses(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c, end := outage(t, r)
		end()
		var n atomic.Int64
		release := make(chan struct{})
		defer close(release)
		var once atomic.Bool
		held := make(chan member, 1)
		for _, m := range []member{b, c} {
			holdCheck := func(memory.Match) bool {
				if n.Load() == 2 && once.CompareAndSwap(false, true) {
					held <- m
					return true
				}
				return false
			}
			m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: holdCheck}, memory.Hold(0, release))
			failHealth(m, remote.DirPut, remote.ErrTransient) // after the hold, so a held check waits first
		}
		passFailPass(a, &n)
		var left member
		select {
		case left = <-held:
		case <-r.clock.After(time.Minute):
			t.Fatalf("no check of a's failure reached b or c in a minute (%d put probes of a), want one held", n.Load())
		}
		r.leave(t, left)
		stays := b
		if left.name == b.name {
			stays = c
		}
		for start := r.clock.Elapsed(); r.clock.Elapsed() < start+time.Minute; {
			r.sleepTo(r.clock.Elapsed() + time.Second)
			for _, m := range []member{a, stays} {
				if m.f.Healthy(remote.DirPut) {
					t.Fatalf("store %q re-admitted after a's put probes answered pass, fail, pass (%d so far) and %s left mid-check, want two consecutive passes first", m.name, n.Load(), left.name)
				}
			}
		}
		if got := n.Load(); got < 3 {
			t.Errorf("a had %d put probes, want at least 3: the row needs its pass, fail, pass", got)
		}
	})
}

// timerClock is the bubble's clock, counting the waits armed on it, each
// passed through to the clock: the waits a loop arms are what a row about its
// wake-ups checks.
type timerClock struct {
	pool.BubbleClock
	armed atomic.Int64
}

func (c *timerClock) After(d time.Duration) <-chan struct{} {
	c.armed.Add(1)
	return c.BubbleClock.After(d)
}

// A transfer's request within an interval of the last honoured one waits in
// its slot unread: the slot neither wakes for it nor arms another wait, so a
// store failing every transfer costs its probe loop nothing between
// intervals (RFC 3 §2.8).
func TestARefusedRequestDoesNotWakeTheProbe(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newCodec(t, envMax, remote.ChecksumNone)
		clock := &timerClock{BubbleClock: pool.NewBubbleClock()}
		e.cfg.UploadWorkers, e.cfg.FetchWorkers = 1, 1
		e.cfg.Clock, e.cfg.Logger = clock, slog.New(slog.DiscardHandler)
		s, err := pool.New(e.cfg)
		if err != nil {
			t.Fatalf("New(%+v) = %v, want nil", e.cfg, err)
		}
		defer func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
		}()
		id := registerStore(t, s, "a", e.codec)
		synctest.Wait()
		pool.AskProbe(s, id, pool.UploadHalf) // honoured: the probe runs at once
		synctest.Wait()
		before, probes := clock.armed.Load(), callsOf(e.mem, "health")
		const refused = 100
		for range refused {
			pool.AskProbe(s, id, pool.UploadHalf)
			synctest.Wait()
		}
		if n := clock.armed.Load() - before; n != 0 {
			t.Errorf("%d requests within the interval armed %d waits, want 0: a refused request waits unread", refused, n)
		}
		if n := callsOf(e.mem, "health") - probes; n != 0 {
			t.Errorf("%d requests within the interval sent %d probes, want 0", refused, n)
		}
	})
}

// A transfer's request made while a request honoured within the interval
// has its round still running is honoured once the interval ends: the probe
// runs then, not an interval after the slow round returned (RFC 3 §2.8).
func TestARequestWithinTheIntervalIsHonouredAtItsEnd(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		const rtt = interval / 2 // the round's length, which pushes the next scheduled probe past the interval
		a := r.joinWith(t, "a", &probed{log: r.log, group: "a", name: "a", rtt: rtt}, syncer.ProbeKey{})
		synctest.Wait()
		asked := r.clock.Elapsed()
		pool.AskProbe(r.s, a.id, pool.UploadHalf) // honoured: its round runs at once
		r.sleepTo(asked + rtt/2)
		pool.AskProbe(r.s, a.id, pool.UploadHalf) // within the interval: held
		r.sleepTo(asked + interval + rtt/2)
		var ins []time.Duration
		for _, e := range r.log.of(a.name, remote.DirPut) {
			ins = append(ins, e.in-asked)
		}
		if want := []time.Duration{0, interval}; !slices.Equal(ins, want) {
			t.Errorf("a's put probes at %v after the first request, want %v: the held request is honoured once the interval ends", ins, want)
		}
	})
}

// b joins an unhealthy a, and the key then answers fail, pass, fail, pass:
// each failure leaves b part way through its failed run and each pass leaves
// a part way through its passed one, so every result asks for the next probe
// at once. The slot still starts at most three rounds per interval, a
// pair's second and a joiner's second behind it, rather than probing back to
// back at one instant (RFC 3 §2.8).
func TestAlternatingResultsAreBoundedPerInterval(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a := r.join(t, "a", "g", sharedKey, nil)
		end := failHealth(a, remote.DirPut, remote.ErrTransient)
		r.turnedAt(t, a, remote.DirPut, 2*interval)
		end()
		b := r.join(t, "b", "g", sharedKey, nil)
		const calls = 1000 // ends the alternation, so a slot with no bound stops too
		var n atomic.Int64
		alternate := func(memory.Match) bool { k := n.Add(1); return k <= calls && k%2 == 1 }
		for _, m := range []member{a, b} {
			m.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, When: alternate}, memory.Fail(remote.ErrTransient))
		}

		r.sleepTo(6 * interval)
		// a holds the shared probe throughout, so its probes are the rounds.
		// The limit is written out, not read from the code, so a cap that
		// grows fails here.
		const rounds = 3
		at := map[time.Duration]int{}
		for _, e := range r.log.of("a", remote.DirPut) {
			at[e.in]++
		}
		capped := false
		for in, k := range at {
			if k > rounds {
				t.Errorf("%d rounds of the key at %v, want at most %d per instant", k, in, rounds)
			}
			capped = capped || k == rounds
		}
		if !capped {
			t.Errorf("a's put probes per instant %v, want one instant at the cap of %d: a holds the shared probe and every result asks for the next at once", at, rounds)
		}
		r.log.noOverlap(t)
	})
}

// a fails twice, each failure held because c is unhealthy. c's first check
// fails, so a's first failure is a's alone; c's second check is held, and d
// joins while it is. The failed check then counts for the group, but d takes
// none of that round's results: it is refused only on a result taken after
// it joined (RFC 3 §2.8).
func TestJoinerDuringACheckTakesNoneOfItsRound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, _, c := heldBehindC(t, r)
		rel := make(chan struct{})
		a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 2}, memory.Fail(remote.ErrTransient))
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2, Count: 1}, memory.Hold(0, rel))
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2, Count: 1}, memory.Fail(remote.ErrTransient))

		r.sleepTo(3*interval + time.Second)
		if es := r.log.of("c", remote.DirPut); len(es) == 0 || es[len(es)-1].out != -1 {
			t.Fatalf("c's put probes %+v, want its second check held", es)
		}
		d := r.join(t, "d", "g", sharedKey, nil)
		close(rel)
		synctest.Wait()
		if err := d.f.Health(remote.DirPut); err != nil {
			t.Fatalf("d's Health(put) = %v, want nil: it joined after a's failure was held", err)
		}
		if a.f.Healthy(remote.DirPut) {
			t.Fatalf("a's put healthy after two failures and a failed check, want unhealthy")
		}
		r.log.noOverlap(t)
	})
}

// borrowedFailure has a's one failure reach every member and a's next probe
// answer throttled, so the shared probe moves to b with b's run holding a's
// failure; b's own first count probes fail, every one when count is 0.
func borrowedFailure(t *testing.T, r *probeRig, count int) (a, b, c member) {
	t.Helper()
	a = r.join(t, "a", "g", sharedKey, nil)
	b = r.join(t, "b", "g", sharedKey, nil)
	c = r.join(t, "c", "g", sharedKey, nil)
	a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: 1}, memory.Fail(remote.ErrTransient))
	a.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2, Count: 1}, memory.Fail(remote.ErrThrottled))
	b.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, Count: count}, memory.Fail(remote.ErrTransient))
	return a, b, c
}

// With b's run holding a's failure, b's own first failure, found b's alone by
// c's two passes, is one failure of b's run, not a second: b stays healthy
// and is not singled out (RFC 3 §2.8).
func TestAFailureTakenFromAnotherStoreIsNotThisStoresOwn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		_, b, _ := borrowedFailure(t, r, 1)
		r.healthyUntil(t, 6*interval, "a's failure and one of b's own are no pair", b)
		if es := r.log.of("b", remote.DirPut); len(es) < 2 {
			t.Fatalf("b's put probes %+v, want b to hold the shared probe after a's throttled answer", es)
		}
		r.log.noOverlap(t)
	})
}

// As above, but c's check fails for c's own refusal: b's own first failure is
// one failure of b's run, which b alone takes, and b is probed again at once,
// so b stays healthy rather than turning on a's failure and one of its own
// (RFC 3 §2.8).
func TestAFailedCheckAfterABorrowedFailureProbesAgain(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		_, b, c := borrowedFailure(t, r, 1)
		failHealth(c, remote.DirPut, accessErr)
		r.healthyUntil(t, 3*interval, "a's failure and one of b's own are no pair", b)
		if n := r.log.countAt("b", remote.DirPut, 2*interval); n != 2 {
			t.Errorf("b had %d put probes at %v, want 2: its failure and the probe again at once", n, 2*interval)
		}
		r.log.noOverlap(t)
	})
}

// With b's run holding a's failure, b's own prefix failing for good turns b
// alone at its second failure of its own, with its own cause, and a and c,
// whose probes pass, stay healthy (RFC 3 §2.8).
func TestABorrowedFailureStillTurnsOnTwoOwn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, b, c := borrowedFailure(t, r, 0)
		if turned := r.turnedAt(t, b, remote.DirPut, 3*interval); turned != 2*interval {
			t.Fatalf("b turned at %v, want %v: its two failures at once", turned, 2*interval)
		}
		if err := b.f.Health(remote.DirPut); !errors.Is(err, remote.ErrTransient) {
			t.Fatalf("b's Health(put) = %v, want its own transient failure", err)
		}
		for _, m := range []member{a, c} {
			if !m.f.Healthy(remote.DirPut) {
				t.Errorf("store %q put unhealthy for b's prefix: %v", m.name, m.f.Health(remote.DirPut))
			}
		}
		r.log.noOverlap(t)
	})
}

// a refused, held behind c: c's first check passes and its next answers
// throttled, so the check moves to b, whose pass completes the pair. a is
// probed again for its second failure and singled out with its own refusal,
// rather than handing the probe on with its refusal dropped (RFC 3 §2.8).
func TestThrottledCheckAfterAPassMoves(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		a, _, c := heldBehindC(t, r)
		failHealth(a, remote.DirPut, accessErr)
		before := len(r.log.of("c", remote.DirPut))
		c.w.Inject(memory.Rule{Op: "health", Dir: remote.DirPut, From: 2}, memory.Fail(remote.ErrThrottled))
		r.turnedAt(t, a, remote.DirPut, 5*interval)
		const throttled = 1 // c's second call from here on, after its pass
		cs := r.log.of("c", remote.DirPut)
		if len(cs) <= before+throttled {
			t.Fatalf("c's put probes %+v, want a pass and a throttled answer after %d", cs, before)
		}
		if at := cs[before+throttled].in; r.log.countAt("b", remote.DirPut, at) == 0 {
			t.Errorf("b had no put probe at %v, with c's throttled check after its pass, want the check moved to b", at)
		}
		var denied *remote.DeniedError
		if err := a.f.Health(remote.DirPut); !errors.As(err, &denied) || denied.Cause != remote.CauseAccess {
			t.Fatalf("a's Health(put) = %v, want its own access denial", err)
		}
		r.log.noOverlap(t)
	})
}
