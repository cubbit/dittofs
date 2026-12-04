//go:build vfs_load

package integration

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/test/stress"
)

// stressBenchSeed is the seed every benchmark run of a scenario takes, so
// every count of every night makes the same calls with the same bytes.
const stressBenchSeed = 1

// BenchmarkStress runs each scenario, one run per iteration, through the VFS
// driver over a fresh node composition on the device under test, at the
// scale loadScaleEnv names, and reports the run's figures: bytes and calls
// per second, each kind of call's p50 and p99, and the live heap after the
// run and its peak. A run whose tree differs from its model, or whose call
// errs, fails the benchmark; no figure does. The time per op includes the
// check that reads every file back, and the restart scenario's own stop and
// start, never the composition's first start or its last stop.
func BenchmarkStress(b *testing.B) {
	p, scale := loadScale(b)
	sc := stress.Small()
	if scale == "full" {
		sc = stress.Full()
	}
	p.clients = sc.Clients
	seed := uint64(stressBenchSeed)
	if *stressSeed != 0 {
		seed = *stressSeed
	}
	for _, s := range stress.Scenarios() {
		// Only the clients scenario runs its drivers at once; the others run
		// over the first.
		concurrency := 1
		if s.Name == "clients" {
			concurrency = sc.Clients
		}
		b.Run(fmt.Sprintf("%s/clients=%d/seed=%d", s.Name, concurrency, seed), func(b *testing.B) {
			// Registered first, so its checks run after every composition's stop.
			prof.Watch(b, prof.Options{})
			base := loadBase(b)
			if scale == "full" {
				// The journal's mount probe takes a RAM-backed directory, where
				// fsync is free and the figures measure no device.
				if err := benchdir.Refusal(base); err != nil {
					b.Fatalf("bench: %v", err)
				}
			}
			printLoadBox(b, base, scale, concurrency)

			rec := stress.NewRecorder()
			var elapsed time.Duration
			var live uint64
			for b.Loop() {
				b.StopTimer()
				nc, ds := composeStress(b, base, p)
				b.StartTimer()
				fig, err := stress.Run(b.Context(), s, ds, stress.NewModel(), seed, sc, rec)
				b.StopTimer()
				if err != nil {
					b.Fatalf("%v; rerun it with -stress.seed=%d", err, seed)
				}
				elapsed += fig.Elapsed
				live = max(live, fig.LiveHeap)
				release(b, nc)
				b.StartTimer()
			}
			reportStress(b, rec.Figures(elapsed), live)
		})
	}
}

// composeStress builds a node composition in a fresh directory under base,
// with a VFS driver per client, the first able to restart the composition.
func composeStress(b *testing.B, base string, p nodeParams) (*nodeComposition, []stress.Driver) {
	b.Helper()
	dir, err := os.MkdirTemp(base, "run-")
	if err != nil {
		b.Fatalf("bench: a run's directory under %s: %v", base, err)
	}
	nc := composeNode(b, dir, p)
	var ds []stress.Driver
	for i, call := range nc.clients {
		d, err := newVFSDriver(b.Context(), nc.fs, call, vfs.ShareRef{Path: nc.store.Share.Path})
		if err != nil {
			b.Fatalf("bench: client %d's driver: %v", i, err)
		}
		ds = append(ds, d)
	}
	ds[0] = &restartingDriver{vfsDriver: ds[0].(*vfsDriver), tb: b, nc: nc}
	return nc, ds
}

// release stops nc and drops its filesystem, engine and open state, so a
// later iteration runs beside no engine of an earlier one. Testing keeps
// every cleanup closure until the benchmark itself is collected, and
// composeNode's hold nc, so without the drop the stopped journal's index,
// tens of megabytes at the full scale, would count against the heap check
// at the benchmark's end. The store stays open, and the directory on the
// device, for the cleanups' checks of the store.
func release(b *testing.B, nc *nodeComposition) {
	b.Helper()
	nc.stop(b)
	nc.fs, nc.e, nc.opens = nil, nil, nil
}

// reportStress reports f, every iteration's calls over their summed run
// time, with live the largest heap any iteration left.
func reportStress(b *testing.B, f stress.Figures, live uint64) {
	b.ReportMetric(f.BytesPerSec, "B/s")
	b.ReportMetric(f.OpsPerSec, "calls/s")
	b.ReportMetric(float64(live), "live-heap-B")
	b.ReportMetric(float64(f.PeakHeap), "peak-heap-B")
	for _, o := range f.Ops {
		b.ReportMetric(float64(o.P50)/float64(time.Microsecond), fmt.Sprintf("%s-p50-µs", o.Op))
		b.ReportMetric(float64(o.P99)/float64(time.Microsecond), fmt.Sprintf("%s-p99-µs", o.Op))
	}
}
