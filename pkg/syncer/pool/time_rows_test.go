package pool_test

import (
	"context"
	"errors"
	"iter"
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
	"github.com/cubbit/dittofs/pkg/transform"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/lz4" // registers lz4
)

// The rows of RFC 3 §7.2 on time bounds, and the put's wire-bytes check,
// each through a half over codec.Store on the in-memory store under the
// fault wrapper, in a testing/synctest bubble.

// backoffs is the most the retries after attempts tries wait in all, each
// min(5 s, 100 ms × 2^attempt), attempt counting from one.
func backoffs(attempts int) time.Duration {
	var d time.Duration
	for a := 1; a < attempts; a++ {
		d += min(pool.BackoffCap, pool.BackoffBase<<a)
	}
	return d
}

// judged is when a transfer started at a watchdog's start is judged on the
// floor at the latest: once its window spans the interval, at a tick up to a
// second late.
const judged = pool.FloorWindow + 2*time.Second

// rateLink is the per-byte time of a link moving rate bytes a second.
func rateLink(rate int) time.Duration { return time.Second / time.Duration(rate) }

// RFC 3 §7.2, "§2.4 termination": on a backend that fails every call, hangs
// every call, or throttles every call, every upload and every fetch returns,
// failed, within its bound: four tries each cut by the first-byte bound at
// most, with their backoffs, or eight throttled tries with theirs. Throttled,
// the store's limit falls to one, so its transfers take turns and each waits
// at most every transfer's backoffs.
func TestTimeRowTermination(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		transfers = 4
		// workers gives each half a budget token for every transfer's three
		// error retries, so each transfer makes all four tries.
		workers = transfers * pool.MaxErrorAttempts
	)
	rows := []struct {
		name  string
		eff   func(never <-chan struct{}) memory.Effect
		want  error
		bound time.Duration
	}{
		{"every call fails", func(<-chan struct{}) memory.Effect { return memory.Fail(remote.ErrTransient) }, remote.ErrTransient, backoffs(pool.MaxErrorAttempts)},
		{"every call hangs", func(never <-chan struct{}) memory.Effect { return memory.Hold(0, never) }, remote.ErrTransient, pool.MaxErrorAttempts*(pool.FirstByteBound+time.Nanosecond) + backoffs(pool.MaxErrorAttempts)},
		{"every call is throttled", func(<-chan struct{}) memory.Effect { return memory.Fail(remote.ErrThrottled) }, remote.ErrThrottled, transfers * backoffs(pool.MaxThrottledAttempts)},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				never := make(chan struct{}) // made in the bubble, so a wait on it is durable
				e := newEnv(t, workers, workers, smallMax)
				e.register(t)
				se := e.suite(t)
				name, _, _ := e.putBlock(t, 1)
				defer e.w.Inject(memory.Rule{Op: "put"}, r.eff(never))()
				defer e.w.Inject(memory.Rule{Op: "get"}, r.eff(never))()
				var wg sync.WaitGroup
				check := func(what string, start time.Time, err error) {
					if took := time.Since(start); took > r.bound {
						t.Errorf("%s returned after %v, want within its bound, %v", what, took, r.bound)
					}
					if !errors.Is(err, r.want) {
						t.Errorf("%s = %v, want %v", what, err, r.want)
					}
				}
				for i := range transfers {
					p := blockOf(se, i+2, 1, 100)
					wg.Go(func() {
						start := time.Now()
						check("Upload", start, e.f.Upload(t.Context(), p.Name, 1, p.Attempt))
					})
					wg.Go(func() {
						start := time.Now()
						_, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
						if len(errs) != 1 {
							t.Errorf("Fetch yielded errors %v, want one", errs)
							return
						}
						check("Fetch", start, errs[0])
					})
				}
				wg.Wait()
			})
		})
	}
}

// RFC 3 §7.2, "§2.4 trickle fails": 32 uploads share a healthy link, each at
// 32 KiB/s, so the store's aggregate is far above the floor though each is
// below it, and one trickles at 1 KiB/s. The trickling one's try fails as a
// trickle within the floor's interval, uncounted toward health, and its
// retry, no longer slowed, stores the block; the other 31 complete
// untripped.
func TestTimeRowTrickleFails(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const (
			uploads   = 32
			chunk     = 8 << 10
			rate      = 32 << 10
			slowRate  = 1 << 10
			fastBytes = 40 * rate     // 40 s at the healthy rate, past the trickle's judgement
			slowBytes = 64 * slowRate // 64 s at the trickle
		)
		e, o := loopEnv(t, uploads)
		se := e.suite(t)
		var errs []<-chan error
		for i := range uploads - 1 {
			p := blockOf(se, i, fastBytes/chunk, chunk)
			defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, rateLink(rate)))()
			errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
		}
		slow := blockOf(se, uploads, slowBytes/chunk, chunk)
		defer e.w.Inject(memory.Rule{Op: "put", Name: slow.Name, Count: 1}, memory.Link(e.clock, 0, rateLink(slowRate)))()
		slowErr := uploadAsync(t.Context(), e.f, slow, slow.Attempt)

		time.Sleep(judged)
		synctest.Wait()
		if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Retries.Trickle != 1 {
			t.Errorf("trickle retries %v into the uploads = %d, want 1: the trickling try failed within the interval", judged, st.Retries.Trickle)
		}
		for i, ch := range errs {
			if err := <-ch; err != nil {
				t.Errorf("healthy Upload %d = %v, want nil", i, err)
			}
		}
		if err := <-slowErr; err != nil {
			t.Errorf("trickling Upload = %v, want nil after its retry, no longer slowed", err)
		}
		st := storeStats(t, e.s, e.id, pool.UploadHalf)
		if st.Retries.Trickle != 1 || st.Retries.Floor+st.Retries.Stalled+st.Retries.Transient != 0 {
			t.Errorf("retries = %+v, want exactly 1 trickle", st.Retries)
		}
		failed := 0
		for i, x := range o.list() {
			if x.Counts {
				t.Errorf("outcome %d = %+v, want none counted: a trickle never counts", i, x)
			}
			if !x.OK {
				failed++
			}
		}
		if failed != 1 {
			t.Errorf("failed outcomes = %d, want 1: the trickling try", failed)
		}
	})
}

// RFC 3 §7.2, "§2.4 throughput floor", one subtest per clause.
func TestTimeRowThroughputFloor(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const chunk = 8 << 10

	// Puts that all trickle below the floor, together too, fail on it
	// within the interval, each trip counted toward health.
	t.Run("every put below the floor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				uploads = 4
				rate    = 8 << 10 // the four together move half the floor
				bytes   = 64 * rate
			)
			e, o := loopEnv(t, uploads)
			se := e.suite(t)
			defer e.w.Inject(memory.Rule{Op: "put"}, memory.Link(e.clock, 0, rateLink(rate)))()
			var errs []<-chan error
			for i := range uploads {
				p := blockOf(se, i, bytes/chunk, chunk)
				errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
			}
			time.Sleep(judged)
			synctest.Wait()
			if got := storeStats(t, e.s, e.id, pool.UploadHalf).Retries.Floor; got != uploads {
				t.Errorf("floor retries %v into the uploads = %d, want %d: each failed within the interval", judged, got, uploads)
			}
			for i, ch := range errs {
				if err := <-ch; !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "below the throughput floor") {
					t.Errorf("Upload %d = %v, want a floor trip wrapping remote.ErrTransient", i, err)
				}
			}
			for i, x := range o.list() {
				if x.OK || !x.Counts || !errors.Is(x.Cause, remote.ErrTransient) {
					t.Errorf("outcome %d = %+v, want a counted failure, cause remote.ErrTransient", i, x)
				}
			}
		})
	})

	// A link just above the floor shared by the whole pool leaves each put
	// below it, and the aggregate above it: none fails.
	t.Run("a shared link just above the floor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				uploads = 8
				rate    = 9 << 10 // the eight together move 72 KiB/s
				bytes   = 45 * chunk
			)
			e, _ := loopEnv(t, uploads)
			se := e.suite(t)
			defer e.w.Inject(memory.Rule{Op: "put"}, memory.Link(e.clock, 0, rateLink(rate)))()
			var errs []<-chan error
			for i := range uploads {
				p := blockOf(se, i, bytes/chunk, chunk)
				errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
			}
			for i, ch := range errs {
				if err := <-ch; err != nil {
					t.Errorf("Upload %d = %v, want nil", i, err)
				}
			}
			if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Retries != (syncer.Retries{}) {
				t.Errorf("retries = %+v, want none", st.Retries)
			}
		})
	})

	// A put whose bytes stop entirely, beside puts keeping the aggregate
	// healthy, fails as stalled, uncounted; its retry stores the block. It
	// sends three quarters of its block at once and then nothing, so its
	// window holds above a quarter of the store's mean per transfer until
	// that second leaves it, and then nothing.
	t.Run("one put stalled beside healthy ones", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				healthy       = 4
				rate          = 32 << 10
				bytes         = 40 * rate
				stalledChunks = 64
				heldAt        = stalledChunks * chunk * 3 / 4
			)
			e, o := loopEnv(t, healthy+1)
			se := e.suite(t)
			var errs []<-chan error
			for i := range healthy {
				p := blockOf(se, i, bytes/chunk, chunk)
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, rateLink(rate)))()
				errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
			}
			stalled := blockOf(se, healthy, stalledChunks, chunk)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "put", Name: stalled.Name, Count: 1}, memory.Hold(heldAt, never))()
			if err := e.f.Upload(t.Context(), stalled.Name, 1, stalled.Attempt); err != nil {
				t.Errorf("stalled Upload = %v, want nil after its retry", err)
			}
			for i, ch := range errs {
				if err := <-ch; err != nil {
					t.Errorf("healthy Upload %d = %v, want nil", i, err)
				}
			}
			st := storeStats(t, e.s, e.id, pool.UploadHalf)
			if st.Retries.Stalled != 1 || st.Retries.Floor+st.Retries.Trickle+st.Retries.Transient != 0 {
				t.Errorf("retries = %+v, want exactly 1 stalled", st.Retries)
			}
			for i, x := range o.list() {
				if x.Counts {
					t.Errorf("outcome %d = %+v, want none counted: the aggregate was healthy", i, x)
				}
			}
		})
	})

	// A fetch whose reader stalls, holding a chunk past the interval, does
	// not fail: only the store's side counts.
	t.Run("a fetch reader stalled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, o := getEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			first, goOn, done := pausedFetch(e.f.Fetch(t.Context(), name, nil, nil), nil)
			<-first
			time.Sleep(2 * pool.FloorWindow)
			close(goOn)
			res := <-done
			if len(res.errs) != 0 || !slices.Equal(hashes(res.cs), hashes(cs)) {
				t.Errorf("the stalled reader's fetch yielded chunks %x and errors %v, want every chunk and no error", hashes(res.cs), res.errs)
			}
			if got := o.list(); len(got) != 1 || !got[0].OK {
				t.Errorf("outcomes = %+v, want one success", got)
			}
		})
	})

	// A put held inside src past the first-byte bound fails at the bound, as
	// a stalled network would: the syncer cannot tell src's time from the
	// network's. Its retry, src no longer slow, stores the block.
	t.Run("a put held inside src", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const held = pool.FirstByteBound + 5*time.Second
			e, o := loopEnv(t, 1)
			se := e.suite(t)
			c := se.Chunk([]byte("a chunk src is slow to give"))
			var ranges atomic.Int32
			src := iter.Seq2[remote.Chunk, error](func(yield func(remote.Chunk, error) bool) {
				// The suite's NewPut ranges src once to name the block; the
				// codec's first range, the first try's, is slow.
				if ranges.Add(1) == 2 {
					time.Sleep(held)
				}
				yield(c, nil)
			})
			p := se.NewPut(src)
			start := time.Now()
			var cutAt atomic.Int64 // when the first try's ctx ended, from start
			var calls atomic.Int32
			err := e.f.Upload(t.Context(), p.Name, 1, func(ctx context.Context, m remote.Meter) error {
				if calls.Add(1) == 1 {
					context.AfterFunc(ctx, func() { cutAt.Store(int64(time.Since(start))) })
				}
				return p.Attempt(ctx, m)
			})
			if err != nil {
				t.Fatalf("Upload = %v, want nil after its retry", err)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("calls of attempt = %d, want 2", got)
			}
			if d := time.Duration(cutAt.Load()); d <= pool.FirstByteBound || d > pool.FirstByteBound+time.Nanosecond {
				t.Errorf("the first try was cut %v after its start, want at the first-byte bound, just past %v", d, pool.FirstByteBound)
			}
			if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Retries.Transient != 1 {
				t.Errorf("transient retries = %d, want 1: the first-byte trip", st.Retries.Transient)
			}
			if got := o.list(); len(got) != 2 || !got[0].Counts || !got[1].OK {
				t.Errorf("outcomes = %+v, want a counted failure, the store's aggregate below the floor, then a success", got)
			}
		})
	})
}

// RFC 3 §7.2, "§2.4 first byte, per direction", and how a first-byte trip
// counts toward health: as a stall does, only with the
// store's aggregate in that direction below the floor.
func TestTimeRowFirstBytePerDirection(t *testing.T) {
	prof.Watch(t, prof.Options{})
	// Past the bound and its retry's backoff, the most a try's trip and the
	// next try's start may lag the bound.
	const late = 2*pool.BackoffBase + time.Nanosecond

	// A get held before its first encoded byte fails its try at the bound;
	// its retry yields the block.
	t.Run("a get held before its first byte", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, o := getEnv(t, 1)
			name, cs, _ := e.putBlock(t, 1)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "get", Count: 1}, memory.Hold(0, never))()
			start := time.Now()
			got, errs := drain(e.f.Fetch(t.Context(), name, nil, nil))
			if took := time.Since(start); took <= pool.FirstByteBound || took > pool.FirstByteBound+late {
				t.Errorf("Fetch took %v, want just past the first-byte bound, %v", took, pool.FirstByteBound)
			}
			if len(errs) != 0 || !sameChunks(got, cs) {
				t.Errorf("Fetch yielded chunks %x and %v, want every chunk after the retry", hashes(got), errs)
			}
			if st := e.storeStats(t); st.Retries.Transient != 1 {
				t.Errorf("transient retries = %d, want 1: the first-byte trip", st.Retries.Transient)
			}
			if got := o.list(); len(got) != 2 || got[0].OK || !got[1].OK {
				t.Errorf("outcomes = %+v, want a failure then a success", got)
			}
		})
	})

	// A put held after its last byte sent fails its try at the bound from
	// that byte, the acknowledgement's; its retry stores the block.
	t.Run("a put held after its last byte", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, o := loopEnv(t, 1)
			p := blockOf(e.suite(t), 1, 1, 100)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(memory.End, never))()
			start := time.Now()
			if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
				t.Fatalf("Upload = %v, want nil after its retry", err)
			}
			if took := time.Since(start); took <= pool.FirstByteBound || took > pool.FirstByteBound+late {
				t.Errorf("Upload took %v, want just past the first-byte bound, %v", took, pool.FirstByteBound)
			}
			if got := o.list(); len(got) != 2 || got[0].OK || !got[1].OK {
				t.Errorf("outcomes = %+v, want a failure then a success", got)
			}
		})
	})

	// A store that accepts every get and sends no byte: each first-byte trip
	// counts toward health, its aggregate being below the floor, so the
	// failure window can turn such a direction unhealthy.
	t.Run("a store sending no byte", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, o := getEnv(t, 1)
			name, _, _ := e.putBlock(t, 1)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "get"}, memory.Hold(0, never))()
			if _, errs := drain(e.f.Fetch(t.Context(), name, nil, nil)); len(errs) != 1 || !strings.Contains(errs[0].Error(), "no first byte") {
				t.Fatalf("Fetch yielded %v, want one first-byte trip", errs)
			}
			got := o.list()
			if len(got) == 0 {
				t.Fatalf("outcomes = none, want one per try")
			}
			for i, x := range got {
				if x.OK || !x.Counts || !errors.Is(x.Cause, remote.ErrTransient) {
					t.Errorf("outcome %d = %+v, want a counted failure, cause remote.ErrTransient", i, x)
				}
			}
		})
	})

	// One get hung before its first byte, beside gets moving the store's
	// aggregate above the floor: its trip is not counted toward health, the
	// store being evidently able to send.
	t.Run("one hung get beside gets moving above the floor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				moving = 2
				chunk  = 64 << 10
				chunks = 64                    // 4 MiB a block
				rate   = 256 << 10             // each moving get's rate: 16 s a block, 5 MiB in the first 10 s together
				lanes  = moving + 1            // a worker each
				before = 50 * time.Millisecond // the moving gets start first
			)
			e, o := getEnv(t, lanes)
			var bodies []<-chan result
			for i := range moving {
				name := e.putChunks(t, chunksOfSize(i, chunks, chunk))
				defer e.w.Inject(memory.Rule{Op: "get", Name: name}, memory.Link(e.clock, 0, rateLink(rate)))()
				bodies = append(bodies, fetchAsync(e.f.Fetch(t.Context(), name, nil, nil)))
			}
			time.Sleep(before)
			hung, cs, _ := e.putBlock(t, moving)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "get", Name: hung, Count: 1}, memory.Hold(0, never))()
			got, errs := drain(e.f.Fetch(t.Context(), hung, nil, nil))
			if len(errs) != 0 || !sameChunks(got, cs) {
				t.Errorf("the hung Fetch yielded chunks %x and %v, want every chunk after its retry", hashes(got), errs)
			}
			for i, ch := range bodies {
				if res := <-ch; len(res.errs) != 0 {
					t.Errorf("moving Fetch %d yielded %v, want none", i, res.errs)
				}
			}
			if st := e.storeStats(t); st.Retries.Transient != 1 {
				t.Errorf("transient retries = %d, want 1: the hung get's first-byte trip", st.Retries.Transient)
			}
			var failed []pool.Outcome
			for _, x := range o.list() {
				if !x.OK {
					failed = append(failed, x)
				}
			}
			if len(failed) != 1 || failed[0].Counts {
				t.Errorf("failed outcomes = %+v, want one, the hung get's trip, uncounted", failed)
			}
		})
	})

	// The same on the put side: one put hung before its first byte, beside
	// puts moving the store's aggregate above the floor, hands health a trip
	// it does not count.
	t.Run("one hung put beside puts moving above the floor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				moving = 2
				chunk  = 64 << 10
				chunks = 64        // 4 MiB a block
				rate   = 256 << 10 // each moving put's rate: 16 s a block, 5 MiB in the first 10 s together
				before = 50 * time.Millisecond
			)
			e, o := loopEnv(t, moving+1)
			se := e.suite(t)
			var errs []<-chan error
			for i := range moving {
				p := blockOf(se, i, chunks, chunk)
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, rateLink(rate)))()
				errs = append(errs, uploadAsync(t.Context(), e.f, p, p.Attempt))
			}
			time.Sleep(before)
			hung := blockOf(se, moving, 1, 100)
			never := make(chan struct{})
			defer e.w.Inject(memory.Rule{Op: "put", Name: hung.Name, Count: 1}, memory.Hold(0, never))()
			if err := e.f.Upload(t.Context(), hung.Name, 1, hung.Attempt); err != nil {
				t.Errorf("the hung Upload = %v, want nil after its retry", err)
			}
			for i, ch := range errs {
				if err := <-ch; err != nil {
					t.Errorf("moving Upload %d = %v, want nil", i, err)
				}
			}
			if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Retries.Transient != 1 {
				t.Errorf("transient retries = %d, want 1: the hung put's first-byte trip", st.Retries.Transient)
			}
			var failed []pool.Outcome
			for _, x := range o.list() {
				if !x.OK {
					failed = append(failed, x)
				}
			}
			if len(failed) != 1 || failed[0].Counts {
				t.Errorf("failed outcomes = %+v, want one, the hung put's trip, uncounted", failed)
			}
		})
	})
}

// The put's half of RFC 3 §2.4's wire bytes: syncer_bytes_total counts
// the encoded bytes the store received for a compressible block, never its
// decoded ones, and a put whose wire bytes trickle below the floor fails on
// it, though its chunks decode to far more than the floor over the interval.
func TestTimeRowPutWireBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		chunks = 4
		chunk  = envMax // 4 MiB decoded
	)
	t.Run("bytes are the encoded ones", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, _ := loopEnvOver(t, 1, remote.ChecksumNone, transform.Config{Name: "lz4"})
			p := blockOf(e.suite(t), 1, chunks, chunk)
			if err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
				t.Fatalf("Upload = %v, want nil", err)
			}
			got, stored := storeStats(t, e.s, e.id, pool.UploadHalf).Bytes, uint64(e.mem.Load().Bytes)
			if got != stored {
				t.Errorf("bytes = %d, want the %d encoded bytes the store received", got, stored)
			}
			if stored >= chunks*chunk {
				t.Fatalf("the stored block is %d bytes, want it compressed below its %d decoded", stored, chunks*chunk)
			}
		})
	})
	t.Run("wire bytes below the floor fail on it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The put's wire bytes are spread over spread, so its decoded
			// bytes move well above the floor while its wire bytes trickle.
			const spread = 40 * time.Second
			e, o := loopEnvOver(t, 1, remote.ChecksumNone, transform.Config{Name: "lz4"})
			se := e.suite(t)
			// A put of the same chunks, outside the syncer, gives the block's
			// wire size, which the link spreads.
			var wire atomic.Int64
			probe := blockOf(se, 1, chunks, chunk)
			if err := probe.Attempt(t.Context(), remote.Meter{Moved: func(n int64) { wire.Add(n) }}); err != nil {
				t.Fatalf("probe put = %v, want nil", err)
			}
			if rate := int64(chunks*chunk) * int64(time.Second) / int64(spread); rate <= pool.FloorRate {
				t.Fatalf("decoded rate %d B/s, want it above the floor's %d", rate, pool.FloorRate)
			}
			if w := wire.Load(); w >= pool.FloorRate*int64(pool.FloorSlots) {
				t.Fatalf("wire bytes %d, want them below what the floor moves over its window", w)
			}
			p := blockOf(se, 1, chunks, chunk)
			defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, spread/time.Duration(wire.Load())))()
			err := e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
			if !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "below the throughput floor") {
				t.Fatalf("Upload of wire bytes below the floor = %v, want a floor trip wrapping remote.ErrTransient", err)
			}
			if st := storeStats(t, e.s, e.id, pool.UploadHalf); st.Retries.Floor != 1 {
				t.Errorf("floor retries = %d, want 1 before the pool's one token ran out", st.Retries.Floor)
			}
			for i, x := range o.list() {
				if !x.Counts {
					t.Errorf("outcome %d = %+v, want counted: alone on its store, the aggregate is below the floor", i, x)
				}
			}
		})
	})
}
