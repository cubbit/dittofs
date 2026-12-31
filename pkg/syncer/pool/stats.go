package pool

import (
	"cmp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// histogram is a syncer.Histogram kept in atomics, so observed and read by
// Stats with no lock.
type histogram struct {
	counts [len(syncer.Histogram{}.Counts)]atomic.Uint64
	sum    atomic.Int64
}

func (h *histogram) observe(d time.Duration) {
	bounds := syncer.Histogram{}.Bounds()
	i, _ := slices.BinarySearch(bounds[:], d)
	h.counts[i].Add(1)
	h.sum.Add(int64(d))
}

func (h *histogram) load() syncer.Histogram {
	var out syncer.Histogram
	for i := range h.counts {
		out.Counts[i] = h.counts[i].Load()
	}
	out.Sum = time.Duration(h.sum.Load())
	return out
}

func byClass[T any](v [classes]T) syncer.ByClass[T] {
	return syncer.ByClass[T]{Demand: v[sched.Demand], Background: v[sched.Background], Speculation: v[sched.Speculation]}
}

// Stats walks the registry under its lock, reading each store's and flow's
// counters in each half, which the halves move without that lock: no
// transfer call and no dispatch takes it. Each half lists every registered
// store and every open flow, in the order their ids were minted. A store's
// queue depth is the sum of its open flows', since a closed flow holds no
// queued call. An unregistered store is no longer listed, though uploads that
// Flow.Close let finish may still be running on it, and flows stay listed
// after Close, which closes them in the halves but not in the registry.
//
// Each counter is read atomically, but the counters are not read together,
// so across fields they can disagree while calls move: a call being
// dispatched may show in neither a store's busy count nor its queue depth.
// Waiters is the callers waiting: the queued calls whose entry no join
// converted, which the scheduler counts against the waiter bound; the joined
// callers, each on its own flow and class, which it caps per flow and class
// instead; and each converted entry's starter, outside both.
func (p *pool) Stats() syncer.Stats {
	st := syncer.Stats{
		Upload: syncer.Half{Workers: p.cfg.UploadWorkers},
		Fetch:  syncer.Half{Workers: p.cfg.FetchWorkers},
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for i, h := range []*syncer.Half{&st.Upload, &st.Fetch} {
		h.DetachedBuffers = len(p.halves[i].bufs)
		for _, s := range p.stores {
			sh := &s.halves[i]
			ss := syncer.StoreStats{Store: s.id, Name: s.name, WorkersBusy: int(sh.busy.Load())}
			var depth, waiters [classes]int
			var hist [classes]syncer.Histogram
			for c := range classes {
				hist[c] = sh.wait[c].load()
			}
			for _, f := range s.flows {
				var fd, fw [classes]int
				for c := range classes {
					fd[c] = int(f.halves[i].depth[c].Load())
					fw[c] = int(f.halves[i].waiters[c].Load())
					depth[c] += fd[c]
					waiters[c] += fw[c]
				}
				h.Flows = append(h.Flows, syncer.FlowStats{Flow: f.id, Store: s.id, QueueDepth: byClass(fd), Waiters: byClass(fw)})
			}
			ss.QueueDepth, ss.Waiters, ss.QueueWait = byClass(depth), byClass(waiters), byClass(hist)
			ss.Joined, ss.Rehomed = sh.joined.Load(), sh.rehomed.Load()
			ss.Detached = syncer.Detached{Behind: sh.detachedBehind.Load(), FlowClosed: sh.detachedClosed.Load()}
			ss.SpeculationPreempted = sh.preempted.Load()
			ss.Transfers = syncer.Outcomes{
				OK:      sh.outcomes[outcomeOK].Load(),
				Failed:  sh.outcomes[outcomeFailed].Load(),
				Unknown: sh.outcomes[outcomeUnknown].Load(),
			}
			ss.Bytes = sh.moved.Load()
			ss.TransferDuration, ss.FirstByte = sh.duration.load(), sh.firstByte.load()
			rt := &sh.retries
			ss.Retries = syncer.Retries{
				Transient: rt[retryTransient].Load(),
				Throttled: rt[retryThrottled].Load(),
				SlowTail:  rt[retrySlowTail].Load(),
				Floor:     rt[retryFloor].Load(),
				Stalled:   rt[retryStalled].Load(),
				Trickle:   rt[retryTrickle].Load(),
				Verify:    rt[retryVerify].Load(),
			}
			ss.RetryBudgetExhausted = sh.exhausted.Load()
			ss.ThrottleLimit = int(sh.limit.Load())
			ss.Throttled = time.Duration(sh.throttled.Load())
			ss.Throughput = sh.throughput.Load()
			r := &sh.refused
			ss.Refused = syncer.Refused{
				QueueFull:   r[sched.QueueFull].Load(),
				WaitersFull: r[sched.WaitersFull].Load(),
				Displaced:   r[sched.Displaced].Load(),
				Evicted:     r[sched.Evicted].Load(),
				Closed:      r[sched.Closed].Load(),
				Unhealthy:   sh.refusedUnhealthy.Load(),
			}
			ss.ProbeDuration = sh.probeDur.load()
			ss.Healthy, ss.Unhealthy = sh.healthSeries(p.cfg.Clock)
			ss.Transitions = sh.transitions.Load()
			h.Stores = append(h.Stores, ss)
		}
		slices.SortFunc(h.Stores, func(a, b syncer.StoreStats) int { return cmp.Compare(a.Store, b.Store) })
		slices.SortFunc(h.Flows, func(a, b syncer.FlowStats) int { return cmp.Compare(a.Flow, b.Flow) })
	}
	return st
}

// healthSeries is syncer_store_healthy and syncer_store_unhealthy_seconds_total,
// the time unhealthy including the current outage, from one load of the
// snapshot, taken before the clock is read so the outage is never negative.
// A re-admission that read its clock before this read can publish after it,
// recording less than was shown, so the most shown is returned.
func (sh *storeHalf) healthSeries(c Clock) (healthy bool, unhealthyFor time.Duration) {
	u := sh.health.Load()
	d := sh.unhealthyFor.Load()
	if u != nil {
		d = int64(u.before + c.Elapsed() - u.turned)
	}
	for {
		shown := sh.shownUnhealthy.Load()
		if d <= shown {
			return u == nil, time.Duration(shown)
		}
		if sh.shownUnhealthy.CompareAndSwap(shown, d) {
			return u == nil, time.Duration(d)
		}
	}
}
