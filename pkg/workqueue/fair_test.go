package workqueue_test

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

func limits(concurrency, batchSize, weight int) workqueue.Limits {
	l := validLimits()
	l.Concurrency, l.Batch, l.Weight = concurrency, batchSize, weight
	l.Total = 1 << 20 // room for every post of these tests, which are not about it

	return l
}

func (r *rig) setWeight(src workqueue.SourceID, id workqueue.TenantID, weight int) {
	r.t.Helper()

	c := validTenant()
	c.Weight = weight

	if err := r.s.SetTenant(r.t.Context(), src, id, c); err != nil {
		r.t.Fatalf("SetTenant(%d, %v) = %v, want nil", src, id, err)
	}
}

// queue posts n items for id under the keys from, from+1 and on, due at epoch
// plus nb, or now for a zero nb.
func (r *rig) queue(src workqueue.SourceID, id workqueue.TenantID, from, n int, nb time.Duration) {
	r.t.Helper()

	for i := range n {
		it := workqueue.Item{Key: workqueue.Key{Tenant: id}}
		binary.BigEndian.PutUint64(it.Key.ID[8:], uint64(from+i))

		if nb != 0 {
			it.NotBefore = epoch.Add(nb)
		}

		if !r.s.Post(src, it) {
			r.t.Fatalf("Post(%d, %v) = false, want true", src, it.Key)
		}
	}
}

// take receives n batches, by tenant.
func (r *rig) take(n int) map[workqueue.TenantID][]*batch {
	r.t.Helper()

	out := map[workqueue.TenantID][]*batch{}

	for range n {
		b := r.batch()
		out[b.tenant()] = append(out[b.tenant()], b)
	}

	return out
}

func (b *batch) tenant() workqueue.TenantID {
	return b.items[0].Key.Tenant
}

// wantRuns checks the runs in flight of A and B.
func (r *rig) wantRuns(when string, a, b int) {
	r.t.Helper()

	if ra, rb := r.stats(tenantA).Runs, r.stats(tenantB).Runs; ra != a || rb != b {
		r.t.Fatalf("%s: runs of A, B = %d, %d, want %d, %d", when, ra, rb, a, b)
	}
}

// waitRunsOf passes until id has n runs in flight.
func (r *rig) waitRunsOf(src workqueue.SourceID, id workqueue.TenantID, n int) {
	r.t.Helper()

	deadline := time.Now().Add(guard)

	for r.s.Stats(src)[id].Runs != n {
		if time.Now().After(deadline) {
			r.t.Fatalf("Runs = %d after %v, want %d", r.s.Stats(src)[id].Runs, guard, n)
		}

		r.pass()
	}
}

// With nothing finished, each source holds at most its Concurrency in runs and
// each tenant at most its share of them, rounded up.
func TestRunBounds(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// Three of these share a Concurrency of 9 at just above 3 each in a float.
	const heavy = 1002359767438751

	for _, c := range []struct {
		name        string
		concurrency int
		weights     []int
		queued      []int
		want        []int // exact, or nil for sum and most
		sum, most   int
	}{
		{"one tenant takes every run", 4, []int{1}, []int{20}, []int{4}, 4, 4},
		{"two equal tenants", 4, []int{1, 1}, []int{20, 20}, []int{2, 2}, 4, 2},
		{"a run no tenant may take stays free", 4, []int{1, 1}, []int{20, 1}, []int{2, 1}, 3, 2},
		{"weights 1, 2, 3", 6, []int{1, 2, 3}, []int{20, 20, 20}, []int{1, 2, 3}, 6, 3},
		{"weights 1, 3", 4, []int{1, 3}, []int{20, 20}, []int{1, 3}, 4, 3},
		{"shares rounded up", 5, []int{1, 1}, []int{20, 20}, nil, 5, 3},
		{"more tenants than runs", 2, []int{1, 1, 1}, []int{20, 20, 20}, nil, 2, 1},
		{"a tiny weight still runs", 3, []int{1, 100}, []int{20, 20}, []int{1, 2}, 3, 3},
		{"a share just above 2", 4, []int{1<<40 + 1, 1 << 40}, []int{20, 1}, []int{3, 1}, 4, 3},
		{"the largest Concurrency", math.MaxInt, []int{1}, []int{20}, []int{20}, 20, 20},
		{"equal weights near 10¹⁵", 9, []int{heavy, heavy, heavy}, []int{20, 1, 1}, []int{3, 1, 1}, 5, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, newWorkload(), limits(c.concurrency, 1, 1))
			other := r.s.Register(newWorkload(), limits(3, 1, 1))
			r.setWeight(other, tenantA, 1)
			r.queue(other, tenantA, 0, 20, 0)

			ids := make([]workqueue.TenantID, len(c.weights))
			for i, weight := range c.weights {
				ids[i] = workqueue.TenantID{15: byte(i + 1)}
				r.setWeight(r.src, ids[i], weight)
				r.queue(r.src, ids[i], 0, c.queued[i], 0)
			}

			r.s.Start()
			r.pass()

			var (
				got []int
				sum int
			)

			for _, id := range ids {
				got = append(got, r.stats(id).Runs)
				sum += r.stats(id).Runs
			}

			if sum != c.sum || slices.Max(got) > c.most {
				t.Errorf("runs = %v, want %d in all and none above %d", got, c.sum, c.most)
			}

			if c.want != nil && !slices.Equal(got, c.want) {
				t.Errorf("runs = %v, want %v", got, c.want)
			}

			if n := r.s.Stats(other)[tenantA].Runs; n != 3 {
				t.Errorf("runs of the second source = %d, want its own 3", n)
			}
		})
	}
}

// A tenant's bound follows which tenants have work: an entry due or a run in
// flight.
func TestBoundsFollowWork(t *testing.T) {
	prof.Watch(t, prof.Options{})

	t.Run("a tenant gains work, then loses it", func(t *testing.T) {
		r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
		r.addTenant(tenantA)
		r.addTenant(tenantB)
		r.queue(r.src, tenantA, 0, 20, 0)
		r.s.Start()

		a := r.take(4)[tenantA]
		r.wantRuns("A alone", 4, 0)

		r.queue(r.src, tenantB, 0, 2, 0)
		r.pass()
		r.wantRuns("B posted, no run returned", 4, 0)

		var b []*batch

		for i := range 2 {
			a[i].finish()

			next := r.batch()
			if next.tenant() != tenantB {
				t.Fatalf("the run A returned went to %v, want B", next.tenant())
			}

			b = append(b, next)
		}

		r.pass()
		r.wantRuns("both have work", 2, 2)

		b[0].finish()
		r.waitRunsOf(r.src, tenantB, 1)
		r.wantRuns("B has one run and nothing queued", 2, 1)

		b[1].done(0, workqueue.Result{})
		r.pass()
		r.wantRuns("B's item is done, its run has not returned", 2, 1)

		close(b[1].release)

		if got := r.take(2); len(got[tenantA]) != 2 {
			t.Errorf("batches of A once B has no work = %d, want 2", len(got[tenantA]))
		}
	})

	t.Run("an entry not yet due is no work", func(t *testing.T) {
		r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
		r.addTenant(tenantA)
		r.addTenant(tenantB)
		r.queue(r.src, tenantA, 0, 20, 0)
		r.queue(r.src, tenantB, 0, 1, time.Hour)
		r.s.Start()
		r.pass()
		r.wantRuns("B's entry is due in an hour", 4, 0)
	})

	t.Run("a paused tenant's entries are no work", func(t *testing.T) {
		r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
		r.addTenant(tenantA)
		r.setTenant(tenantB, pausedTenant())
		r.queue(r.src, tenantA, 0, 20, 0)
		r.queue(r.src, tenantB, 0, 20, 0)
		r.s.Start()
		r.pass()
		r.wantRuns("B paused", 4, 0)

		a := r.take(4)[tenantA]

		r.setTenant(tenantB, validTenant())
		r.pass()
		r.wantRuns("B unpaused, no run returned", 4, 0)

		var held *batch

		for i := range 2 {
			a[i].finish()

			if held = r.batch(); held.tenant() != tenantB {
				t.Fatalf("the run A returned went to %v, want B", held.tenant())
			}
		}

		r.setTenant(tenantB, pausedTenant())
		a[2].finish()

		if next := r.batch(); next.tenant() != tenantA {
			t.Errorf("the run A returned went to %v, want A", next.tenant())
		}

		r.pass()
		r.wantRuns("B paused with two runs in flight", 2, 2)

		held.finish()
		r.waitRunsOf(r.src, tenantB, 1)
		r.pass()
		r.wantRuns("B paused, one of its runs returned", 2, 1)
	})

	t.Run("a key in backoff is no work until its retry", func(t *testing.T) {
		r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
		r.addTenant(tenantA)
		r.setTenant(tenantB, steadyTenant(time.Minute))
		r.queue(r.src, tenantB, 0, 1, 0)
		r.s.Start()
		r.batch().report(workqueue.Retry)
		r.waitRunsOf(r.src, tenantB, 0)

		r.queue(r.src, tenantA, 0, 20, 0)
		r.pass()
		r.wantRuns("B in backoff", 4, 0)

		a := r.take(4)[tenantA]

		r.clk.Advance(time.Minute)
		a[0].finish()

		if next := r.batch(); next.tenant() != tenantB {
			t.Errorf("the run A returned went to %v, want B's retry", next.tenant())
		}
	})
}

// A changed weight moves the bounds without waiting for a post or a return.
func TestWeightChangeActsAtOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
	r.addTenant(tenantA)
	r.addTenant(tenantB)
	r.queue(r.src, tenantA, 0, 20, 0)
	r.queue(r.src, tenantB, 0, 1, 0)
	r.s.Start()
	r.pass()
	r.wantRuns("equal weights", 2, 1)
	r.take(3)

	r.setWeight(r.src, tenantA, 3)

	if b := r.batch(); b.tenant() != tenantA {
		t.Errorf("batch after the change is of %v, want A", b.tenant())
	}
}

// An entry its tenant's bound holds back does not hide another tenant's later
// due time from the dispatcher's timer.
func TestHeldEntryKeepsTimer(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := newLimitedRig(t, newWorkload(), limits(4, 1, 1))
	r.addTenant(tenantA)
	r.addTenant(tenantB)
	r.addTenant(tenantC)
	r.queue(r.src, tenantA, 0, 20, 0)
	r.queue(r.src, tenantB, 0, 1, time.Second)
	r.queue(r.src, tenantC, 0, 1, 0)
	r.s.Start()
	r.pass()
	r.wantRuns("A at its bound, one run free", 2, 0)
	r.take(3)

	// The entries A's bound holds are now overdue.
	r.clk.Advance(time.Millisecond)
	r.pass()

	r.clk.Advance(time.Second - time.Millisecond)

	if b := r.batch(); b.tenant() != tenantB {
		t.Errorf("batch at B's due time is of %v, want B", b.tenant())
	}
}

// One source's runs divide its items by its tenants' weights.
func TestTenantsShareByWeight(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const items = 400

	t.Run("weights 1, 2, 3 in two sources", func(t *testing.T) {
		works := []*workload{newWorkload(), newWorkload()}
		r := newLimitedRig(t, works[0], limits(1, 4, 1))
		srcs := []workqueue.SourceID{r.src, r.s.Register(works[1], limits(1, 4, 1))}
		ids := []workqueue.TenantID{tenantA, tenantB, tenantC}

		for _, src := range srcs {
			for i, id := range ids {
				r.setWeight(src, id, i+1)
				r.queue(src, id, 0, items, 0)
			}
		}

		r.s.Start()

		for i, w := range works {
			got := map[workqueue.TenantID]int{}

			for n := 0; n < items; {
				b := within(t, w.batches, "batch")
				got[b.tenant()] += len(b.items)
				n += len(b.items)
				b.finish()
			}

			for j, id := range ids {
				if want := float64(items*(j+1)) / 6; !near(got[id], want, 4) {
					t.Errorf("source %d gave weight %d %d items, want %.1f within a batch of 4",
						i, j+1, got[id], want)
				}
			}
		}
	})

	t.Run("short batches cost what they hold", func(t *testing.T) {
		r := newLimitedRig(t, newWorkload(), limits(1, 4, 1))
		r.addTenant(tenantA)
		r.addTenant(tenantB)
		r.queue(r.src, tenantA, 0, 2*items, 0)
		r.queue(r.src, tenantB, 0, 1, 0)
		r.s.Start()

		got := map[workqueue.TenantID]int{}

		for n := 0; n < items; {
			b := r.batch()
			got[b.tenant()] += len(b.items)
			n += len(b.items)

			if b.tenant() == tenantB {
				r.queue(r.src, tenantB, 0, 1, 0)
			}

			b.finish()
		}

		if !near(got[tenantA], items/2, 4) || !near(got[tenantB], items/2, 4) {
			t.Errorf(
				"items of A in batches of 4, of B in batches of 1 = %d, %d, want 200 each within 4",
				got[tenantA],
				got[tenantB],
			)
		}
	})
}

func near(got int, want, by float64) bool {
	return float64(got) >= want-by && float64(got) <= want+by
}

// A weight changed while its tenant and another have work splits the dispatches
// after the change by the new weights. The tenant's earlier ones stay counted,
// so setting the same weight again and again gives it nothing.
func TestWeightChangeMovesShares(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const items = 400

	for _, c := range []struct {
		name     string
		from, to int // A's weight, beside B's 1
		every    int // dispatches from one SetTenant to the next
		want     float64
	}{
		{"raised", 1, 3, items, 300},
		{"lowered", 3, 1, items, 200},
		{"set again", 1, 1, 2, 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, newWorkload(), limits(1, 1, 1))
			r.setWeight(r.src, tenantA, c.from)
			r.setWeight(r.src, tenantB, 1)
			r.queue(r.src, tenantA, 0, 2*items, 0)
			r.queue(r.src, tenantB, 0, 2*items, 0)
			r.s.Start()

			// 100 dispatches end a round at either weight, so neither tenant is
			// owed a turn when the weight changes under the last one's run.
			cur := r.batch()

			for range 99 {
				cur.finish()
				cur = r.batch()
			}

			got := 0

			for i := range items {
				if i%c.every == 0 {
					r.setWeight(r.src, tenantA, c.to)
				}

				cur.finish()

				if cur = r.batch(); cur.tenant() == tenantA {
					got++
				}
			}

			if !near(got, c.want, 1) {
				t.Errorf("A took %d of the %d dispatches after the change, want %.0f within 1",
					got, items, c.want)
			}
		})
	}
}

// roomyWorkload holds n batches the test has not received, so none of their
// Runs waits on it.
func roomyWorkload(n int) *workload {
	w := newWorkload()
	w.batches = make(chan *batch, n)

	return w
}

// Among sources with a run free, launches follow the sources' weights, each
// source paying for the items it was given.
func TestSourcesShareByWeight(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const items = 400

	for _, c := range []struct {
		name string
		// Of the second source, its items split evenly among tenants of weight 1.
		// The first has weight 1 and one tenant of weight 3: that weight splits
		// its own items, and must not change what it gets beside the second.
		weight, tenants int
		first, second   int
	}{
		{"weights 1, 3", 3, 1, 100, 300},
		{"batches of 4 and of 1 out of 4", 1, items, 200, 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, roomyWorkload(items), limits(items, 4, 1))
			other := r.s.Register(roomyWorkload(items), limits(items, 4, c.weight))
			log := workqueue.WatchLaunches(r.s)

			r.setWeight(r.src, tenantA, 3)
			r.queue(r.src, tenantA, 0, items, 0)

			for i := range c.tenants {
				var id workqueue.TenantID
				binary.BigEndian.PutUint64(id[8:], uint64(i+1))

				r.setWeight(other, id, 1)
				r.queue(other, id, 0, items/c.tenants, 0)
			}

			r.s.Start()
			r.pass()

			got := map[workqueue.SourceID]int{}
			n := 0

			for _, l := range log.Launches() {
				if n >= items {
					break
				}

				got[l.Source] += l.Items
				n += l.Items
			}

			if !near(got[r.src], float64(c.first), 4) || !near(got[other], float64(c.second), 4) {
				t.Errorf("first %d items by source = %d, %d, want %d, %d within 4",
					n, got[r.src], got[other], c.first, c.second)
			}
		})
	}
}

// A tenant that was idle for 100 dispatches takes its share of the next 20, not
// the dispatches it did not ask for.
func TestIdleTenantGetsNoCredit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name  string
		added bool // B is added when it gains work, not idle from the start
		stuck bool // C holds a second run from the start, so its pass stays low
		freed bool // C's run returns and C is the last served before B joins
		again bool // B has worked and drained before the 100 dispatches
		retry bool // that work of B's failed, and waits out its backoff meanwhile
	}{
		{name: "idle from the start"},
		{name: "back after it drained", again: true},
		{name: "back from a backoff", again: true, retry: true},
		{name: "added late", added: true},
		{name: "beside a stuck tenant", stuck: true},
		{name: "after a stuck tenant is freed", stuck: true, freed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			slots := 1
			if c.stuck {
				slots = 2
			}

			r := newLimitedRig(t, newWorkload(), limits(slots, 1, 1))
			r.addTenant(tenantA)
			r.addTenant(tenantC)

			if !c.added {
				r.addTenant(tenantB)
			}

			if c.again {
				r.setTenant(tenantB, steadyTenant(time.Minute))
				r.queue(r.src, tenantB, 0, 1, 0)
				r.s.Start()

				if first := r.batch(); c.retry {
					first.report(workqueue.Retry)
				} else {
					first.finish()
				}

				r.waitRunsOf(r.src, tenantB, 0)
			}

			r.queue(r.src, tenantA, 0, 200, 0)

			if c.stuck {
				r.queue(r.src, tenantC, 0, 2, 0)
			}

			r.s.Start()

			first := r.take(slots)
			if len(first[tenantA]) != 1 {
				t.Fatalf("A has %d of the first %d runs, want 1", len(first[tenantA]), slots)
			}

			cur := first[tenantA][0]

			for range 99 {
				cur.finish()

				if cur = r.batch(); cur.tenant() != tenantA {
					t.Fatalf("batch while B is idle is of %v, want A", cur.tenant())
				}
			}

			if c.freed {
				first[tenantC][0].finish()

				if b := r.batch(); b.tenant() != tenantC {
					t.Fatalf("batch once C is freed is of %v, want C", b.tenant())
				}
			}

			if c.added {
				r.addTenant(tenantB)
			}

			r.clk.Advance(time.Minute)
			r.queue(r.src, tenantB, 0, 50, 0)

			got := 0

			for range 20 {
				cur.finish()

				if cur = r.batch(); cur.tenant() == tenantB {
					got++
				}
			}

			if got != 10 && got != 11 {
				t.Errorf("B took %d of the 20 dispatches after it gained work, want 10 or 11", got)
			}
		})
	}
}

// Paused with entries due, a tenant or a source takes no turn: once unpaused it
// shares the next launches evenly, with no credit for the pause.
func TestPauseEarnsNoCredit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		before = 100 // items served during the pause
		burst  = 20
		room   = 2 * (before + 2*burst) // so no bound holds a launch back
	)

	for _, c := range []struct {
		name    string
		sources int
	}{
		{"tenant", 1},
		{"source", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, roomyWorkload(room), limits(room, 1, 1))
			src := r.src

			if c.sources == 2 {
				src = r.s.Register(roomyWorkload(room), limits(room, 1, 1))
			}

			log := workqueue.WatchLaunches(r.s)

			pause := func(paused bool) {
				conf := validTenant()
				conf.Paused = paused

				if err := r.s.SetTenant(t.Context(), src, tenantB, conf); err != nil {
					t.Fatalf("SetTenant(Paused: %v) = %v, want nil", paused, err)
				}
			}

			r.addTenant(tenantA)
			pause(true)
			r.queue(r.src, tenantA, 0, before, 0)
			r.queue(src, tenantB, 0, burst, 0)
			r.s.Start()

			held, release := r.passes.Hold()
			within(t, held, "held dispatcher pass")

			if n := len(log.Launches()); n != before {
				t.Fatalf("launches during the pause = %d, want A's %d", n, before)
			}

			// Both before the next pass, so it finds the two with entries due.
			pause(false)
			r.queue(r.src, tenantA, before, burst, 0)
			release()
			r.pass()

			launches := log.Launches()
			if want := before + 2*burst; len(launches) != want {
				t.Fatalf("launches = %d, want %d", len(launches), want)
			}

			got := 0

			for _, l := range launches[before:][:burst] {
				if l.Tenant == tenantB {
					got++
				}
			}

			if got != 10 && got != 11 {
				t.Errorf("B took %d of the 20 launches after its pause, want 10 or 11", got)
			}
		})
	}
}

// deafRig is a rig whose Runs go on past a cancel, until the test releases them
// or ends.
func deafRig(t *testing.T, l workqueue.Limits) *rig {
	t.Helper()

	w := newWorkload()
	w.ignoreCancel, w.ended = true, make(chan struct{})
	r := newLimitedRig(t, w, l)

	t.Cleanup(func() { close(w.ended) })

	return r
}

// Time away earns no credit either when the tenant has a run in flight and an
// entry its bound held back: neither a pause nor a cancel, which the run outlives.
func TestAwayWithARunEarnsNoCredit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name string
		away func(r *rig)
		back func(r *rig)
	}{
		{
			"paused",
			func(r *rig) { r.setTenant(tenantB, pausedTenant()) },
			func(r *rig) { r.setTenant(tenantB, validTenant()) },
		},
		{
			"cancelled",
			func(r *rig) { r.s.CancelTenant(r.src, tenantB) },
			func(r *rig) {
				r.addTenant(tenantB)
				r.queue(r.src, tenantB, 1, 200, 0)
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := deafRig(t, limits(2, 1, 1))

			for _, id := range []workqueue.TenantID{tenantA, tenantB, tenantC} {
				r.addTenant(id)
			}

			r.queue(r.src, tenantB, 0, 1, 0)
			r.s.Start()

			held := r.batch()

			r.queue(r.src, tenantA, 0, 200, 0)
			r.queue(r.src, tenantB, 1, 200, 0)
			r.queue(r.src, tenantC, 0, 200, 0)

			cur := r.batch()

			r.pass()
			c.away(r)

			for range 100 {
				cur.finish()

				if cur = r.batch(); cur.tenant() == tenantB {
					t.Fatal("a batch of B while it is away")
				}
			}

			c.back(r)
			r.pass()

			live := []*batch{held, cur}
			got := 0

			for range 30 {
				live[0].finish()

				next := r.batch()
				if next.tenant() == tenantB {
					got++
				}

				live = []*batch{live[1], next}
			}

			if got < 9 || got > 11 {
				t.Errorf("B took %d of the 30 launches once back, want its third", got)
			}
		})
	}
}

// A run from before a cancel holds a slot of its source until it returns, and
// one of its tenant's once that is added back.
func TestCancelledRunHoldsItsSlot(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := deafRig(t, limits(2, 1, 1))
	r.addTenant(tenantA)
	r.addTenant(tenantB)
	r.queue(r.src, tenantA, 0, 1, 0)
	r.queue(r.src, tenantB, 0, 20, 0)
	r.s.Start()

	runs := r.take(2)
	old, b := runs[tenantA][0], runs[tenantB][0]

	r.s.CancelTenant(r.src, tenantA)
	r.queue(r.src, tenantB, 20, 1, 0)
	r.pass()
	r.wantRuns("A cancelled, its run going", 1, 1)

	r.addTenant(tenantA)
	r.queue(r.src, tenantA, 1, 20, 0)
	r.pass()
	r.wantRuns("A added back", 1, 1)

	b.finish()

	if next := r.batch(); next.tenant() != tenantB {
		t.Errorf("the run B returned went to %v, want B", next.tenant())
	}

	old.finish()

	if next := r.batch(); next.tenant() != tenantA {
		t.Errorf("the run A returned went to %v, want A", next.tenant())
	}
}

// A tenant that joins gets as many items as the batch last picked before that
// batch's tenant is served again: it joins at the pass the batch was picked at.
func TestJoinerMatchesTheLastBatch(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const size = 20

	r := newLimitedRig(t, newWorkload(), limits(1, size, 1))
	r.addTenant(tenantA)
	r.addTenant(tenantB)
	r.queue(r.src, tenantA, 0, 12*size, 0)
	r.s.Start()

	cur := r.batch()

	for range 9 {
		cur.finish()
		cur = r.batch()
	}

	r.queue(r.src, tenantB, 0, 1, 0)

	got := 0

	for range size {
		cur.finish()

		if cur = r.batch(); cur.tenant() == tenantB {
			got++

			// Posted before its run returns, so B always has work.
			r.queue(r.src, tenantB, 0, 1, 0)
		}
	}

	if got != size {
		t.Errorf("B took %d of the %d dispatches after A's batch of %d, want all", got, size, size)
	}
}

// A tenant held at its bound with entries due keeps its turn: once its run
// returns it goes before the tenants served meanwhile, for the two batches this
// source may owe it, and then takes every second one. One with only that run had
// nothing to dispatch, so it joins like an idle one.
func TestOnlyDueWorkKeepsTheTurn(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name   string
		queued bool // C has entries due while it is held, not only its run
		want   int  // of the 20 dispatches after C's run returns
	}{
		{"a run and entries due", true, 11},
		{"a run and nothing queued", false, 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, newWorkload(), limits(2, 1, 1))
			r.addTenant(tenantA)
			r.addTenant(tenantB)
			r.addTenant(tenantC)
			r.queue(r.src, tenantC, 0, 1, 0)
			r.s.Start()

			held := r.batch()

			r.queue(r.src, tenantA, 0, 200, 0)
			cur := r.batch()
			r.queue(r.src, tenantB, 0, 200, 0)

			if c.queued {
				r.queue(r.src, tenantC, 1, 30, 0)
			}

			for range 100 {
				cur.finish()

				if cur = r.batch(); cur.tenant() == tenantC {
					t.Fatal("C got a second run, want it held at 1")
				}
			}

			if !c.queued {
				r.queue(r.src, tenantC, 1, 30, 0)
			}

			// cur keeps its run, so C and one other tenant compete for the
			// run that held gives back.
			got := 0

			for range 20 {
				held.finish()

				if held = r.batch(); held.tenant() == tenantC {
					got++
				}
			}

			if got != c.want {
				t.Errorf("C took %d of 20 dispatches after its run returned, want %d", got, c.want)
			}
		})
	}
}

// While others catch up on the turns they were owed, a tenant with an entry due
// waits for a bounded number of runs to return: for each of them, the batches the
// source may owe it and one more. Every hold here passes that limit, so a longer
// one adds nothing to the wait. What they are owed under the limit they get back
// first (RFC 8 §6.1.1).
func TestCatchUpIsBounded(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const slots = 4

	for _, c := range []struct {
		name   string
		batch  int
		held   int // tenants held at their bound while the light ones are served
		light  int // tenants that take rounds batches each meanwhile
		weight int // of the held and the light ones, 1 for any other
		rounds int
		steady bool // a tenant of weight 1 has a run in flight throughout
		thin   bool // a held tenant never has more than one entry due
		back   bool // the one that waits is a light one that drained
		fewest int  // returns until the one that waits is served
		most   int
	}{
		{"batches of 1", 1, 2, 2, 1, 20, false, false, false, 7, 10},
		{"batches of 1, held 10 times longer", 1, 2, 2, 1, 200, false, false, false, 7, 10},
		{"batches of 8", 8, 2, 2, 1, 20, false, false, false, 7, 10},
		{"batches of 8, held 5 times longer", 8, 2, 2, 1, 100, false, false, false, 7, 10},
		// The limit counts items, which batches of one would take 8 times longer
		// to give back.
		{"batches of 8 with one entry", 8, 2, 2, 1, 20, false, true, false, 1, 10},
		// The limit follows the lightest tenant, so weight 8 is owed 8 times more.
		{"weight 8", 1, 1, 1, 8, 60, true, false, false, 32, 33},
		{"weight 8 in batches of 8", 8, 1, 1, 8, 60, true, false, false, 32, 33},
		// The one that waits has weight 1, but no work during the hold.
		{"weight 8 beside an idle weight 1", 1, 1, 1, 8, 60, false, false, false, 1, 5},
		// It may not have paid for its last batch yet, so each goes once more.
		{"a tenant that comes back", 1, 2, 2, 1, 20, false, false, true, 7, 12},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, newWorkload(), limits(slots, c.batch, 1))
			ids := tenants[:c.held+c.light]
			waiting := tenantE

			if c.back {
				waiting = ids[c.held]
			}

			isHeld := func(b *batch) bool {
				return slices.Contains(ids[:c.held], b.tenant())
			}

			// Enough for one held tenant to keep the waiting one past most on its
			// own, or one entry behind its run.
			queued := (slots + c.most + 1) * c.batch
			if c.thin {
				queued = c.batch + 1
			}

			r.setWeight(r.src, tenantE, 1)

			free := slots
			if c.steady {
				free--

				r.setWeight(r.src, tenantD, 1)
				r.queue(r.src, tenantD, 0, 1, 0)
			}

			for i, id := range ids {
				r.setWeight(r.src, id, c.weight)

				if i < c.held {
					r.queue(r.src, id, 0, queued, 0)
				} else {
					r.queue(r.src, id, 0, c.rounds*c.batch, 0)
				}
			}

			r.s.Start()

			var held, light []*batch

			keep := func(b *batch) {
				if !isHeld(b) {
					light = append(light, b)

					return
				}

				held = append(held, b)

				if c.thin {
					queued++
					r.queue(r.src, b.tenant(), queued, 1, 0)
				}
			}

			for range slots {
				if b := r.batch(); !c.steady || b.tenant() != tenantD {
					keep(b)
				}
			}

			// Once the light ones have nothing queued, their last runs return, and
			// the held ones get those slots.
			for left := c.light*c.rounds - len(light); len(light) > 0; {
				b := light[0]
				light = light[1:]

				b.finish()

				if left > 0 {
					next := r.batch()
					keep(next)

					if !isHeld(next) {
						left--
					}
				}
			}

			for len(held) < free {
				keep(r.batch())
			}

			r.queue(r.src, waiting, c.rounds*c.batch, 1, 0)

			for returns := 1; ; returns++ {
				b := held[0]
				held = held[1:]

				b.finish()

				next := r.batch()
				if next.tenant() != waiting {
					keep(next)

					continue
				}

				if returns < c.fewest || returns > c.most {
					t.Errorf("served after %d runs returned, want %d to %d",
						returns, c.fewest, c.most)
				}

				return
			}
		})
	}
}

// Tenants that always have work share a source of several slots by weight: the
// limit on what a held tenant is owed takes nothing from the heavy one.
func TestTenantsShareByWeightAcrossSlots(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		slots   = 4
		returns = 1100
		want    = 800 // 8 of every 11
	)

	for _, size := range []int{1, 8} {
		t.Run(fmt.Sprintf("batches of %d", size), func(t *testing.T) {
			r := newLimitedRig(t, newWorkload(), limits(slots, size, 1))
			r.setWeight(r.src, tenantA, 8)
			r.queue(r.src, tenantA, 0, (want+10)*size, 0)

			for _, id := range []workqueue.TenantID{tenantB, tenantC, tenantD} {
				r.setWeight(r.src, id, 1)
				r.queue(r.src, id, 0, returns/8*size, 0)
			}

			r.s.Start()

			var running []*batch

			for range slots {
				running = append(running, r.batch())
			}

			got := 0

			for range returns {
				running[0].finish()

				b := r.batch()
				if b.tenant() == tenantA {
					got++
				}

				running = append(running[1:], b)
			}

			if !near(got, want, 1) {
				t.Errorf("weight 8 beside three of 1 took %d of %d, want %d within 1",
					got, returns, want)
			}
		})
	}
}

// A source with every run taken and an entry due keeps its turn too.
func TestFullSourceKeepsItsTurn(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		slots = 20
		each  = slots / 2 // the most runs of A, and of B
	)

	r := newLimitedRig(t, roomyWorkload(2*slots), limits(slots, 1, 1))
	other := r.s.Register(roomyWorkload(200), limits(200, 1, 1))
	log := workqueue.WatchLaunches(r.s)

	r.setWeight(r.src, tenantA, 1)
	r.setWeight(r.src, tenantB, 1)
	r.setWeight(other, tenantA, 1)

	// A's last entry stays due to the end: B keeps a run, so A's bound never rises.
	r.queue(r.src, tenantA, 0, each+1, 0)
	r.queue(r.src, tenantB, 0, each, 0)
	// Launched in the pass that fills the first source, most of them after it.
	r.queue(other, tenantA, 0, 100, 0)
	r.s.Start()

	full := r.take(slots)[tenantB]

	// Another pass finds the source full.
	r.pass()

	for _, b := range full[1:] {
		b.finish()
	}

	r.waitRunsOf(r.src, tenantB, 1)

	r.queue(r.src, tenantB, each, each-1, time.Second)
	r.queue(other, tenantA, 100, 30, time.Second)
	r.pass()
	r.clk.Advance(time.Second)
	r.pass()

	launches := log.Launches()
	if want := slots + 100 + each - 1 + 30; len(launches) != want {
		t.Fatalf("launches = %d, want %d", len(launches), want)
	}

	got := 0

	for _, l := range launches[slots+100:][:each-1] {
		if l.Source == r.src {
			got++
		}
	}

	if got != each-1 {
		t.Errorf("the source that was full took %d of the next %d launches, want all", got, each-1)
	}
}

// A tenant that empties and comes back keeps the place its last item paid for.
func TestReturningTenantKeepsItsTurn(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const items = 400

	r := newLimitedRig(t, newWorkload(), limits(1, 1, 1))
	r.setWeight(r.src, tenantA, 3)
	r.setWeight(r.src, tenantB, 1)
	r.queue(r.src, tenantA, 0, 2*items, 0)
	r.queue(r.src, tenantB, 0, 1, 0)
	r.s.Start()

	got := 0
	away := false

	for range items {
		b := r.batch()

		switch {
		case b.tenant() == tenantB:
			got++
			away = true
		case away:
			// A's batch shows a pass saw B with neither entry nor run.
			r.queue(r.src, tenantB, 0, 1, 0)

			away = false
		}

		b.finish()
	}

	if !near(got, items/4, 1) {
		t.Errorf("the tenant of weight 1 beside 3 took %d of %d, want 100 within 1", got, items)
	}
}

// A source that was idle, or had only a run in flight, takes its share of the
// launches once it has entries due.
func TestIdleSourceGetsNoCredit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name  string
		run   int // runs the idle source holds from the start, with nothing queued
		stuck int // runs a third source holds, full and with an entry due, so its pass stays low
	}{
		{"alone", 0, 0},
		{"with a run in flight", 1, 0},
		{"beside a stuck source", 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Weight 3 over tenants of 1 keeps a source's pass apart from its
			// tenants', so an idle source that joins at theirs is seen.
			r := newLimitedRig(t, roomyWorkload(200), limits(200, 1, 3))
			idle := r.s.Register(roomyWorkload(200), limits(200, 1, 3))
			stuck := r.s.Register(newWorkload(), limits(1, 1, 1))
			log := workqueue.WatchLaunches(r.s)

			r.setWeight(r.src, tenantA, 1)
			r.setWeight(r.src, tenantB, 1)
			r.setWeight(idle, tenantA, 1)
			r.setWeight(stuck, tenantA, 1)
			r.queue(idle, tenantA, 0, c.run, 0)
			r.queue(stuck, tenantA, 0, 2*c.stuck, 0)
			r.s.Start()
			r.pass()

			// B's run holds A at 100 of the 200, so A's last entry stays due and
			// this source never joins.
			r.queue(r.src, tenantB, 0, 1, 0)
			r.queue(r.src, tenantA, 0, 101, 0)
			r.pass()

			r.queue(r.src, tenantB, 1, 30, time.Second)
			r.queue(idle, tenantA, c.run, 30, time.Second)
			r.pass()
			r.clk.Advance(time.Second)
			r.pass()

			launches := log.Launches()
			if want := c.run + c.stuck + 161; len(launches) != want {
				t.Fatalf("launches = %d, want %d", len(launches), want)
			}

			got := 0

			for _, l := range launches[c.run+c.stuck+101:][:20] {
				if l.Source == idle {
					got++
				}
			}

			if got != 10 && got != 11 {
				t.Errorf("the idle source took %d of the next 20 launches, want 10 or 11", got)
			}
		})
	}
}

// A source back from idle has joined the order before the first pick, not only
// after it: it takes one launch, not two, before the other source's turn.
func TestIdleSourceJoinsBeforeTheFirstPick(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// Weight 3 beside 1: the two passes never tie at the second pick.
	r := newLimitedRig(t, roomyWorkload(40), limits(40, 1, 3))
	idle := r.s.Register(roomyWorkload(10), limits(10, 1, 1))
	log := workqueue.WatchLaunches(r.s)

	r.setWeight(r.src, tenantA, 1)
	r.setWeight(idle, tenantA, 1)
	r.s.Start()
	r.pass()

	r.queue(r.src, tenantA, 0, 30, 0)
	r.pass()

	r.queue(r.src, tenantA, 30, 5, time.Second)
	r.queue(idle, tenantA, 0, 5, time.Second)
	r.pass()
	r.clk.Advance(time.Second)
	r.pass()

	launches := log.Launches()
	if len(launches) != 40 {
		t.Fatalf("launches = %d, want 40", len(launches))
	}

	if first, second := launches[30].Source, launches[31].Source; first != idle || second != r.src {
		t.Errorf("the first two launches after the wait are from sources %d and %d, want %d then %d",
			first, second, idle, r.src)
	}
}

// A tenant, or a source, whose queue every pass empties and that has a new entry
// before the next pass is idle between the two: however many passes that lasts,
// it takes only its share once it has real work.
func TestEmptiedInAPassGetsNoCredit(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		passes = 20
		busy   = 5 // the entries of the other owner in each pass
		burst  = 40
	)

	for _, c := range []struct {
		name    string
		sources int
	}{
		{"tenant", 1},
		{"source", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitedRig(t, roomyWorkload(400), limits(400, 1, 1))
			src, id := r.src, tenantB

			if c.sources == 2 {
				src, id = r.s.Register(roomyWorkload(400), limits(400, 1, 1)), tenantA
			}

			log := workqueue.WatchLaunches(r.s)

			r.setWeight(r.src, tenantA, 1)
			r.setWeight(src, id, 1)

			// Posted before Start, so the dispatcher wakes once per second, and
			// each pass finds both owners with an entry due.
			for i := range passes {
				due := time.Duration(i+1) * time.Second
				r.queue(r.src, tenantA, i*busy, busy, due)
				r.queue(src, id, i, 1, due)
			}

			r.queue(r.src, tenantA, passes*busy, burst, (passes+1)*time.Second)
			r.queue(src, id, passes, burst, (passes+1)*time.Second)

			armed := r.clk.Armed(time.Second)
			r.s.Start()

			for range passes {
				within(t, armed, "timer for the next second")
				armed = r.clk.Armed(time.Second)
				r.clk.Advance(time.Second)
			}

			within(t, armed, "timer for the last second")
			r.clk.Advance(time.Second)
			r.pass()

			launches := log.Launches()
			if want := passes*(busy+1) + 2*burst; len(launches) != want {
				t.Fatalf("launches = %d, want %d", len(launches), want)
			}

			got := 0

			for _, l := range launches[passes*(busy+1):][:20] {
				if l.Source == src && l.Tenant == id {
					got++
				}
			}

			if got != 10 && got != 11 {
				t.Errorf("it took %d of the first 20 launches of its real work, want 10 or 11", got)
			}
		})
	}
}

// shareModel is TestBoundsHoldAtRandom's view of one source.
type shareModel struct {
	id      workqueue.SourceID
	work    *workload
	slots   int
	weights map[workqueue.TenantID]int
	runs    map[workqueue.TenantID]int // at the last check, less a run ended since
	live    []*batch                   // received, not ended
	posted  int
}

// check compares the source's runs with the bounds of the tenants that have
// work now, and receives the batches launched since the last check.
func (m *shareModel) check(r *rig, round int) {
	r.t.Helper()

	stats := r.s.Stats(m.id)
	total, sum := 0, 0

	for id, st := range stats {
		total += st.Runs

		if st.Pending > 0 || st.Runs > 0 {
			sum += m.weights[id]
		}
	}

	if total > m.slots {
		r.t.Fatalf("round %d: source %d has %d runs, want at most %d", round, m.id, total, m.slots)
	}

	for id, st := range stats {
		bound := 0
		if sum > 0 {
			bound = (m.slots*m.weights[id] + sum - 1) / sum
		}

		if st.Runs > m.runs[id] && st.Runs > bound {
			r.t.Fatalf("round %d: source %d started run %d of tenant %d, want at most %d",
				round, m.id, st.Runs, id[15], bound)
		}

		if st.Pending > 0 && st.Runs < bound && total < m.slots {
			r.t.Fatalf(
				"round %d: source %d left tenant %d waiting at %d runs of %d, with %d of %d used",
				round,
				m.id,
				id[15],
				st.Runs,
				bound,
				total,
				m.slots,
			)
		}

		m.runs[id] = st.Runs
	}

	for len(m.live) < total {
		m.live = append(m.live, within(r.t, m.work.batches, "batch"))
	}
}

// The bounds hold after every step while tenants gain and lose work, and no
// tenant below its bound waits while its source has a run free.
func TestBoundsHoldAtRandom(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		seeds  = 10
		rounds = 150
	)

	for seed := range uint64(seeds) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 0))
			r := newLimitedRig(t, newWorkload(), limits(1, 1, 1))

			models := make([]*shareModel, 2)
			for i := range models {
				m := &shareModel{
					work:    newWorkload(),
					slots:   1 + rng.IntN(8),
					weights: map[workqueue.TenantID]int{},
					runs:    map[workqueue.TenantID]int{},
				}
				m.id = r.s.Register(m.work, limits(m.slots, 1+rng.IntN(3), 1+rng.IntN(3)))

				for id := range 2 + rng.IntN(4) {
					tenant := workqueue.TenantID{15: byte(id + 1)}
					m.weights[tenant] = 1 + rng.IntN(5)
					r.setWeight(m.id, tenant, m.weights[tenant])
				}

				models[i] = m
			}

			r.s.Start()

			for round := range rounds {
				m := models[rng.IntN(len(models))]

				// LastDone tells this round's return from an earlier one only
				// if the clock moved between them.
				r.clk.Advance(time.Millisecond)

				if len(m.live) > 0 && rng.IntN(3) > 0 {
					i := rng.IntN(len(m.live))
					b := m.live[i]
					m.live = slices.Delete(m.live, i, i+1)
					m.runs[b.tenant()]--
					b.finish()
					r.waitReturn(m.id, b.tenant())
				} else {
					id := workqueue.TenantID{15: byte(1 + rng.IntN(len(m.weights)))}
					n := 1 + rng.IntN(4)
					r.queue(m.id, id, m.posted, n, 0)
					m.posted += n
				}

				r.pass()

				for _, m := range models {
					m.check(r, round)
				}
			}
		})
	}
}

// waitReturn passes until a run of id has returned at the clock's current time.
func (r *rig) waitReturn(src workqueue.SourceID, id workqueue.TenantID) {
	r.t.Helper()

	deadline := time.Now().Add(guard)

	for !r.s.Stats(src)[id].LastDone.Equal(r.clk.Now()) {
		if time.Now().After(deadline) {
			r.t.Fatalf("no return of a run of %v within %v", id, guard)
		}

		r.pass()
	}
}
