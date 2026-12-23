package sched

import (
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
)

// B2's scheduler: a pool of 256, its cap three quarters of it, two queued
// entries a flow, and a waiter bound of eight times the pool, so the 2,000
// entries queued at 1,000 flows fit it and no Add displaces one.
const (
	b2Pool           = 256
	b2CapNum         = 3
	b2CapDen         = 4
	b2Cap            = b2Pool * b2CapNum / b2CapDen
	b2Queued         = 2 // entries each flow keeps queued
	b2WaiterMultiple = 8
	b2Waiters        = b2WaiterMultiple * b2Pool
	b2MaxFlows       = 1000
)

// The waiter bound below the entries queued at the most flows fails to
// compile, since an Add would then displace one.
var _ = [b2Waiters - b2Queued*b2MaxFlows]struct{}{}

// B2, the scheduler's cost (RFC 3 §7.4, §8.5): one dispatch, an Add, a Next
// and a Done, with 1, 10, 100 and 1,000 flows waiting on one store, every
// flow fresh or every flow in debt. Each flow keeps two entries queued and a
// spare: the spare of the flow dispatched is added before the dispatched
// entry's Done, and the two swap, so no entry is added while dispatched,
// nothing allocates and no flow's queue empties, which would reset its
// deficit (RFC 3 §2.9). Under flows=debt every flow is put one quantum in
// debt before the timer, and each Done reports the charge plus one quantum,
// so every pass leaves the flow in debt, whatever b.N.
//
// decision: B2 times the scheduler alone, not a dispatch through the pool.
// Through the pool a dispatch also wakes the waiting caller's goroutine,
// the Go runtime's cost rather than deficit round robin's, which would sit
// above RFC 3 §8.5's 1 µs at any number of flows; B1 measures that whole
// path. Withdraw this split if a profile of B1 shows dispatch, not the
// transfer, dominating.
func BenchmarkB2(b *testing.B) {
	prof.Watch(b, prof.Options{})
	for _, n := range []int{1, 10, 100, b2MaxFlows} {
		for _, debt := range []bool{false, true} {
			state := "fresh"
			if debt {
				state = "debt"
			}
			b.Run(fmt.Sprintf("waiting=%d/flows=%s", n, state), func(b *testing.B) { benchDispatch(b, n, debt) })
		}
	}
}

// benchDispatch times b.N dispatches over n flows on one store, each flow
// fresh, or in debt when debt is set.
func benchDispatch(b *testing.B, n int, debt bool) {
	s := New(Config{Pool: b2Pool, Cap: b2Cap, QueueLen: b2Queued, Waiters: b2Waiters, MaxBlock: block})
	s.AddStore(1, rate)
	spare := make([]*Entry, n)
	for f := range n {
		s.AddFlow(1, FlowKey(f))
		for range b2Queued {
			if v, err := s.Add(&Entry{Flow: FlowKey(f), Class: Background, Size: block}); err != nil || v != nil {
				b.Fatalf("Add on flow %d = %v, %v; want no victim and nil", f, v, err)
			}
		}
		spare[f] = &Entry{Flow: FlowKey(f), Class: Background, Size: block}
	}

	var over int64
	if debt {
		over = s.Quantum(Background)
	}
	// dispatch is one iteration: the head dispatched, the spare of its flow
	// added, its worker returned, and the two swapped.
	dispatch := func() *Entry {
		e := s.Next()
		if e == nil {
			b.Fatal("Next = nil with every flow holding queued entries and a worker free")
		}
		if v, err := s.Add(spare[e.Flow]); err != nil || v != nil {
			b.Fatalf("Add of flow %d's spare = %v, %v; want no victim and nil", e.Flow, v, err)
		}
		s.Done(e, time.Duration(e.charge+over))
		spare[e.Flow] = e
		return e
	}

	if debt {
		// One pass over the flows puts each one quantum in debt.
		seen := make([]bool, n)
		for range n {
			e := dispatch()
			if seen[e.Flow] {
				b.Fatalf("flow %d dispatched twice in the pass putting %d flows in debt, want each once", e.Flow, n)
			}
			seen[e.Flow] = true
		}
		if !s.cls[Background].ring.empty() {
			b.Fatalf("the store is still on the class's ring after the pass putting %d flows in debt, want every flow parked", n)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	var last *Entry
	for range b.N {
		last = dispatch()
	}
	b.StopTimer()
	if debt && last.fc.deficit >= 0 {
		b.Fatalf("flow %d's deficit after the last of %d dispatches over %d flows in debt = %d, want below 0", last.Flow, b.N, n, last.fc.deficit)
	}
	if !debt && s.Parked(last.Flow, Background) {
		b.Fatalf("flow %d parked in debt after the last of %d dispatches over %d fresh flows, want not parked", last.Flow, b.N, n)
	}
}
