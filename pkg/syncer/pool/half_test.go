package pool_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// rig is a syncer with one store registered and one flow open on it, and the
// in-memory store, under the fault wrapper, that the attempts put to. The
// store registered is a codec over another in-memory store, which only its
// probes reach; the attempts reach the rig's store themselves.
type rig struct {
	s   syncer.Syncer
	mem *memory.Store
	w   *memory.Wrapper
	id  syncer.StoreID
	f   syncer.Flow
}

// newRig builds a rig with the two pool sizes over clock. Inside a bubble,
// build it there, with a pool.BubbleClock.
func newRig(t *testing.T, up, fetch int, clock pool.Clock) *rig {
	t.Helper()
	cfg := validConfig()
	cfg.UploadWorkers, cfg.FetchWorkers, cfg.Clock = up, fetch, clock
	return newRigOf(t, cfg)
}

// newRigOf builds a rig from cfg.
func newRigOf(t *testing.T, cfg pool.Config) *rig {
	t.Helper()
	s, err := pool.New(cfg)
	if err != nil {
		t.Fatalf("New(%+v) = %v, want nil", cfg, err)
	}
	closeAtCleanup(t, s)
	mem := memory.New(time.Now, remote.ChecksumNone)
	r := &rig{s: s, mem: mem, w: memory.Wrap(mem)}
	r.id = register(t, s, "a")
	r.f = openFlow(t, s, r.id)
	return r
}

// blockName is the name of block i, never the zero Name, which a fault
// rule reads as every name.
func blockName(i int) remote.Name {
	var n remote.Name
	binary.BigEndian.PutUint64(n[:], uint64(i))
	n[len(n)-1] = 1
	return n
}

// put is an attempt that puts body under name through w, metering each byte
// the store reads.
func put(w *memory.Wrapper, name remote.Name, body []byte) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		return w.Put(ctx, name, &metered{r: bytes.NewReader(body), m: m}, int64(len(body)), nil)
	}
}

type metered struct {
	r io.Reader
	m remote.Meter
}

func (r *metered) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 && r.m.Moved != nil {
		r.m.Moved(int64(n))
	}
	return n, err
}

// upload starts an upload of one byte under name i on f and sends its error
// to errs.
func (r *rig) upload(ctx context.Context, f syncer.Flow, i int, errs chan<- error) {
	go func() { errs <- f.Upload(ctx, blockName(i), 1, put(r.w, blockName(i), []byte{1})) }()
}

// storeStats is store id's counters in half, from one Stats snapshot of s.
func storeStats(tb testing.TB, s syncer.Syncer, id syncer.StoreID, half int) syncer.StoreStats {
	tb.Helper()
	st := s.Stats()
	h := st.Upload
	if half == pool.FetchHalf {
		h = st.Fetch
	}
	for _, ss := range h.Stores {
		if ss.Store == id {
			return ss
		}
	}
	tb.Fatalf("Stats() lists no store %d in half %d", id, half)
	return syncer.StoreStats{}
}

// collect reads n errors from errs, failing t on any that check refuses.
func collect(t *testing.T, errs <-chan error, n int, what string, check func(error) bool) {
	t.Helper()
	for range n {
		if err := <-errs; !check(err) {
			t.Errorf("%s = %v", what, err)
		}
	}
}

// returned reads n errors from errs once the bubble's goroutines are all
// blocked, failing t for each that has not been sent and each check refuses.
func returned(t *testing.T, errs <-chan error, n int, what string, check func(error) bool) {
	t.Helper()
	synctest.Wait()
	for i := range n {
		select {
		case err := <-errs:
			if !check(err) {
				t.Errorf("%s = %v", what, err)
			}
		default:
			t.Errorf("%s: %d of %d returned, want all", what, i, n)
			return
		}
	}
}

// foldOnce is the rate one transfer of b bytes held for n gives, folded into
// means seeded as the default rate over the seed window.
func foldOnce(b int64, n time.Duration) int64 {
	mb, mn := float64(pool.DefaultRate)*pool.SeedWindow.Seconds(), float64(pool.SeedWindow)
	const weight = 8 // RFC 3 §2.9's mean, weight one eighth
	mb += (float64(b) - mb) / weight
	mn += (float64(n) - mn) / weight
	return int64(mb / mn * float64(time.Second))
}

func isNil(err error) bool { return err == nil }

func isInvalid(err error) bool { return errors.Is(err, remote.ErrInvalid) }

func isThrottled(err error) bool { return errors.Is(err, remote.ErrThrottled) }

// syncerClosed is the refusal of a call caught by the syncer's Close, which
// names the syncer, not a flow nobody closed.
func syncerClosed(err error) bool {
	return isInvalid(err) && strings.Contains(err.Error(), "the syncer is closed")
}

// Sixteen uploads on a pool of 8, puts held: the store sees 8 at once, the
// other 8 wait in the flow's background queue, and the peak stays 8 after
// all have run.
func TestUploadInFlightPeakIsThePool(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 8, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		// The clock starts a second before the uploads, so a wait measured
		// from zero rather than from each call's queueing shows in the sum.
		// The sleep only moves the bubble's fake time forward; nothing runs
		// meanwhile.
		time.Sleep(time.Second)
		const uploads = 16
		errs := make(chan error, uploads)
		for i := range uploads {
			r.upload(t.Context(), r.f, i, errs)
		}
		synctest.Wait()

		if l := r.mem.Load(); l.InFlight != 8 || l.Peak != 8 {
			t.Errorf("store load with 16 uploads held on pool 8: InFlight %d, Peak %d; want 8, 8", l.InFlight, l.Peak)
		}
		ss := storeStats(t, r.s, r.id, pool.UploadHalf)
		if ss.WorkersBusy != 8 || ss.QueueDepth.Background != 8 || ss.Waiters.Background != 8 {
			t.Errorf("Stats with 16 uploads held on pool 8: busy %d, background depth %d, waiters %d; want 8, 8, 8",
				ss.WorkersBusy, ss.QueueDepth.Background, ss.Waiters.Background)
		}

		// The eight queued uploads each wait this long in fake time; the
		// eight dispatched at once wait none.
		const held = 5 * time.Second
		time.Sleep(held)
		close(release)
		collect(t, errs, uploads, "Upload with its put released", isNil)
		synctest.Wait()
		if l := r.mem.Load(); l.Peak != 8 || l.Puts == nil || len(l.Puts) != uploads {
			t.Errorf("store load after the uploads: Peak %d, %d names put; want 8, %d", l.Peak, len(l.Puts), uploads)
		}
		ss = storeStats(t, r.s, r.id, pool.UploadHalf)
		var waited uint64
		for _, n := range ss.QueueWait.Background.Counts {
			waited += n
		}
		if ss.WorkersBusy != 0 || ss.QueueDepth.Background != 0 || waited != uploads {
			t.Errorf("Stats after the uploads: busy %d, background depth %d, queue waits observed %d; want 0, 0, %d",
				ss.WorkersBusy, ss.QueueDepth.Background, waited, uploads)
		}
		if got, want := ss.QueueWait.Background.Sum, 8*held; got != want {
			t.Errorf("Stats after the uploads: background queue wait sum %v, want %v, eight uploads queued %v each", got, want, held)
		}
	})
}

// An upload whose ctx ends while queued returns ctx.Err() and leaves its
// queue and its waiter slot: Stats shows them empty, and the flow's queue and
// the half's waiter bound each take their full count again.
func TestUploadCancelledWhileQueuedLeavesItsQueue(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 16)
		r.upload(t.Context(), r.f, 0, errs)
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		cancelled := make(chan error, 1)
		r.upload(ctx, r.f, 1, cancelled)
		synctest.Wait()
		cancel()
		if err := <-cancelled; err != context.Canceled {
			t.Errorf("Upload whose ctx ended while queued = %v, want ctx.Err(), %v", err, context.Canceled)
		}
		if ss := storeStats(t, r.s, r.id, pool.UploadHalf); ss.QueueDepth.Background != 0 || ss.Waiters.Background != 0 {
			t.Errorf("Stats after the queued upload's ctx ended: background depth %d, waiters %d; want 0, 0",
				ss.QueueDepth.Background, ss.Waiters.Background)
		}

		// A flow's queue holds four times the pool and the half eight times
		// it: four more on this flow fit only if the cancelled call left its
		// queue, and four on a second flow only if it left its waiter slot.
		const queueLen, waiters = 4, 8
		other := openFlow(t, r.s, r.id)
		for i := range waiters {
			f := r.f
			if i >= queueLen {
				f = other
			}
			r.upload(t.Context(), f, 2+i, errs)
			synctest.Wait()
		}
		close(release)
		collect(t, errs, 1+waiters, "Upload queued after a cancelled one", isNil)
	})
}

// A ctx ending as its entry is dispatched, or while its put is in flight,
// loses no worker. On even runs the dispatch itself cancels the ctx before
// closing the wake-up, so the waiting caller's select takes the ctx, finds
// its entry already dispatched under the lock, and gives the worker back
// with no attempt run: it returns ctx.Err(). On odd runs the ctx ends while
// the dispatched upload's put is held: the put ends with ctx.Err(), which
// Upload returns, and the worker comes back when the attempt returns. On a
// pool of 1 the busy count returns to zero each run, so each next run's
// uploads are served on the same worker.
func TestUploadCancelledAsItIsDispatchedLosesNoWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		// atDispatch is set before the first put is released, and read
		// under the half's lock by the dispatch that release causes, before
		// the caller's wake-up is closed.
		var atDispatch context.CancelFunc
		pool.SetDispatchHook(r.s, pool.UploadHalf, func() {
			if atDispatch != nil {
				atDispatch()
				atDispatch = nil
			}
		})
		const runs = 4
		for i := range runs {
			release, releaseSecond := make(chan struct{}), make(chan struct{})
			removeFirst := r.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(0, release))
			removeSecond := r.w.Inject(memory.Rule{Op: "put", From: 2, Count: 1}, memory.Hold(0, releaseSecond))
			first := make(chan error, 1)
			r.upload(t.Context(), r.f, 2*i, first)
			synctest.Wait()

			ctx, cancel := context.WithCancel(t.Context())
			second := make(chan error, 1)
			r.upload(ctx, r.f, 2*i+1, second)
			synctest.Wait()
			if i%2 == 0 {
				atDispatch = cancel
			}
			close(release)
			if err := <-first; err != nil {
				t.Fatalf("run %d: the held upload = %v, want nil", i, err)
			}
			if i%2 == 1 {
				synctest.Wait()
				if busy := storeStats(t, r.s, r.id, pool.UploadHalf).WorkersBusy; busy != 1 {
					t.Fatalf("run %d: busy with the second put held = %d, want 1", i, busy)
				}
				cancel()
				synctest.Wait()
				close(releaseSecond)
			}
			if err := <-second; err != context.Canceled {
				t.Fatalf("run %d: the upload cancelled as it was dispatched (even) or with its put in flight (odd) = %v, want %v", i, err, context.Canceled)
			}
			synctest.Wait()
			if ss := storeStats(t, r.s, r.id, pool.UploadHalf); ss.WorkersBusy != 0 {
				t.Fatalf("run %d: busy after both uploads returned = %d, want 0", i, ss.WorkersBusy)
			}
			path, want := "cancelled at its dispatch, so no attempt runs", 0
			if i%2 == 1 {
				path, want = "cancelled with its put in flight", 1
			}
			if got := r.mem.Load().Puts[blockName(2*i+1)]; got != want {
				t.Fatalf("run %d, %s: puts of the second upload's block = %d, want %d", i, path, got, want)
			}
			cancel() // already ended on both paths; vet cannot see the hook's call
			removeFirst()
			removeSecond()
		}
		next := make(chan error, 1)
		r.upload(t.Context(), r.f, 2*runs, next)
		if err := <-next; err != nil {
			t.Errorf("Upload after %d cancelled uploads on pool 1 = %v, want nil", runs, err)
		}
	})
}

// Flow.Close with three uploads queued and two running: the three fail with
// remote.ErrInvalid and count under closed, the two finish, and Close
// returns only after the last of them leaves.
func TestFlowCloseRefusesQueuedUploadsAndLetsRunningOnesFinish(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 5)
		for i := range 5 {
			r.upload(t.Context(), r.f, i, errs)
		}
		synctest.Wait()

		if err := r.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		returned(t, errs, 3, "a queued Upload at Flow.Close", isInvalid)
		ss := storeStats(t, r.s, r.id, pool.UploadHalf)
		if ss.Refused.Closed != 3 || ss.WorkersBusy != 2 || ss.QueueDepth.Background != 0 {
			t.Errorf("Stats after Flow.Close: refused closed %d, busy %d, background depth %d; want 3, 2, 0",
				ss.Refused.Closed, ss.WorkersBusy, ss.QueueDepth.Background)
		}

		closed := make(chan error, 1)
		go func() { closed <- r.s.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v with two uploads running, want it to wait for them", err)
		default:
		}
		close(release)
		collect(t, errs, 2, "a running Upload at Flow.Close", isNil)
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
		default:
			t.Error("Close did not return once the running uploads returned")
		}
	})
}

// Close refuses the queued uploads as closed and returns only once the one
// that already entered and holds a worker has returned.
func TestCloseRefusesQueuedUploadsAndWaitsForOneThatEntered(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		running := make(chan error, 1)
		r.upload(t.Context(), r.f, 0, running)
		synctest.Wait()
		queued := make(chan error, 2)
		r.upload(t.Context(), r.f, 1, queued)
		r.upload(t.Context(), r.f, 2, queued)
		synctest.Wait()

		closed := make(chan error, 1)
		go func() { closed <- r.s.Close() }()
		returned(t, queued, 2, "a queued Upload at Close", syncerClosed)
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v with an upload running, want it to wait for it", err)
		default:
		}
		close(release)
		if err := <-running; err != nil {
			t.Errorf("the running Upload at Close = %v, want nil", err)
		}
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
		default:
			t.Error("Close did not return once the running upload returned")
		}
	})
}

// Flow.Close with two uploads running, then Unregister: Unregister succeeds,
// the two finish and return their workers, and the store leaves the upload
// half's scheduler after the last of them.
func TestUnregisterWithUploadsRunningDropsTheStoreAfterTheLast(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 2, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		remove := r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 2)
		r.upload(t.Context(), r.f, 0, errs)
		r.upload(t.Context(), r.f, 1, errs)
		synctest.Wait()

		if err := r.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := r.s.Unregister(r.id); err != nil {
			t.Fatalf("Unregister with its flow closed and two uploads running = %v, want nil", err)
		}
		if !pool.SchedHolds(r.s, pool.UploadHalf, r.id) {
			t.Error("the upload half's scheduler dropped the store with two of its uploads running")
		}
		if pool.SchedHolds(r.s, pool.FetchHalf, r.id) {
			t.Error("the fetch half's scheduler kept the store, which holds no worker there")
		}
		close(release)
		collect(t, errs, 2, "a running Upload after Unregister", isNil)
		if pool.SchedHolds(r.s, pool.UploadHalf, r.id) {
			t.Error("the upload half's scheduler kept the store after its last upload returned")
		}
		remove()

		// Both workers came back: a second store's two puts run at once.
		b := openFlow(t, r.s, register(t, r.s, "b"))
		release = make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		r.upload(t.Context(), b, 2, errs)
		r.upload(t.Context(), b, 3, errs)
		synctest.Wait()
		if l := r.mem.Load(); l.InFlight != 2 {
			t.Errorf("puts in flight on a new store after the dropped one's uploads = %d, want 2, the whole pool", l.InFlight)
		}
		close(release)
		collect(t, errs, 2, "an Upload on the new store", isNil)
	})
}

// Unregister racing the last running upload's end: the store is dropped from
// the scheduler once, after that upload ends, whichever comes first.
func TestUnregisterRacingTheLastDoneDropsTheStore(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		errs := make(chan error, 1)
		for i := range 100 {
			id := register(t, r.s, fmt.Sprint("store-", i))
			f := openFlow(t, r.s, id)
			release := make(chan struct{})
			remove := r.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(0, release))
			r.upload(t.Context(), f, i, errs)
			synctest.Wait()
			if err := f.Close(); err != nil {
				t.Fatalf("run %d: Flow.Close = %v, want nil", i, err)
			}
			go close(release)
			if err := r.s.Unregister(id); err != nil {
				t.Fatalf("run %d: Unregister = %v, want nil", i, err)
			}
			if err := <-errs; err != nil {
				t.Fatalf("run %d: the running Upload = %v, want nil", i, err)
			}
			if pool.SchedHolds(r.s, pool.UploadHalf, id) {
				t.Fatalf("run %d: the scheduler kept the store after Unregister and its last upload's end", i)
			}
			remove()
		}
	})
}

// Flow.Close racing a thousand uploads: each is refused as closed or runs,
// every refusal is counted under closed, and none is left queued.
func TestFlowCloseRacingUploadsLeavesNoneQueued(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		// A pool of 256 queues four times that per flow, so no upload is
		// refused for a full queue or the waiter bound.
		r := newRig(t, 256, 1, pool.NewBubbleClock())
		const uploads = 1000
		errs := make(chan error, uploads)
		for i := range uploads {
			r.upload(t.Context(), r.f, i, errs)
		}
		if err := r.f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		var refused uint64
		for range uploads {
			switch err := <-errs; {
			case err == nil:
			case isInvalid(err):
				refused++
			default:
				t.Errorf("Upload racing Flow.Close = %v, want nil or remote.ErrInvalid", err)
			}
		}
		ss := storeStats(t, r.s, r.id, pool.UploadHalf)
		if ss.Refused.Closed != refused || ss.WorkersBusy != 0 || ss.QueueDepth.Background != 0 {
			t.Errorf("Stats after Flow.Close raced %d uploads: refused closed %d, busy %d, background depth %d; want %d, 0, 0",
				uploads, ss.Refused.Closed, ss.WorkersBusy, ss.QueueDepth.Background, refused)
		}
	})
}

// Upload returns attempt's error itself, not wrapped, and calls it once.
func TestUploadReturnsTheAttemptsErrorUnwrapped(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		errAttempt := errors.New("the attempt's own error")
		calls := 0
		err := r.f.Upload(t.Context(), blockName(0), 1, func(context.Context, remote.Meter) error {
			calls++
			return errAttempt
		})
		if err != errAttempt || calls != 1 {
			t.Errorf("Upload of a failing attempt = %v after %d calls, want %v after 1", err, calls, errAttempt)
		}
	})
}

// The two halves share no pool and no counter: each saturated with the other
// idle runs its own pool size, and the idle one's busy count stays zero.
func TestHalvesAreSaturatedApart(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 2, 3, pool.NewBubbleClock())
		for _, tc := range []struct {
			half, idle, pool int
		}{{pool.UploadHalf, pool.FetchHalf, 2}, {pool.FetchHalf, pool.UploadHalf, 3}} {
			release := make(chan struct{})
			remove := r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
			errs := make(chan error, 2*tc.pool)
			for i := range 2 * tc.pool {
				go func() {
					errs <- pool.RunInHalf(tc.half, r.f, t.Context(), pool.Background, 1, put(r.w, blockName(i), []byte{1}))
				}()
			}
			synctest.Wait()
			busy, idle := storeStats(t, r.s, r.id, tc.half).WorkersBusy, storeStats(t, r.s, r.id, tc.idle).WorkersBusy
			if l := r.mem.Load(); l.InFlight != tc.pool || busy != tc.pool || idle != 0 {
				t.Errorf("half %d saturated: puts in flight %d, its busy %d, the idle half's busy %d; want %d, %d, 0",
					tc.half, l.InFlight, busy, idle, tc.pool, tc.pool)
			}
			close(release)
			collect(t, errs, 2*tc.pool, "a transfer in the saturated half", isNil)
			remove()
		}
	})
}

// The cap is three quarters of the pool, rounded down, at least one worker,
// and with a pool of more than one at most the pool less one.
func TestWorkerCap(t *testing.T) {
	for _, tc := range []struct{ pool, want int }{{1, 1}, {2, 1}, {3, 2}, {4, 3}, {8, 6}, {9, 6}, {64, 48}} {
		if got := pool.WorkerCap(tc.pool); got != tc.want {
			t.Errorf("WorkerCap(%d) = %d, want %d", tc.pool, got, tc.want)
		}
	}
}

// The largest encoded block is tight: the worst block a fold can close, its
// header at the cap and MaxChunks chunks whose raw bytes reach BlockTarget +
// Max - 1, each at its raw length plus the overhead at Max, encodes to the
// figure less at most one byte, at three chunk caps and targets. The figure
// saturates rather than overflowing, whichever field is too large.
func TestLargestBlockIsTheWorstBlockItBounds(t *testing.T) {
	with := func(target, header int64, chunks int) pool.Config {
		c := validConfig()
		c.BlockTarget, c.HeaderCap, c.MaxChunks = target, header, chunks
		return c
	}
	for _, cfg := range []pool.Config{
		validConfig(),
		with(4<<20, 4096, 16),
		with(carver.MaxBlockTarget, 4096, 1024),
	} {
		n := int64(cfg.MaxChunks)
		// The fold closes a block at the chunk cap, or at the first chunk
		// that takes it to the target, so its raw bytes reach at most
		// BlockTarget + Max - 1, which n chunks of at most Max can hold here.
		most := cfg.BlockTarget + cfg.Max - 1
		if n*cfg.Max < most {
			t.Fatalf("config %+v: %d chunks of Max cannot reach %d raw bytes, so the worst case below is not one", cfg, n, most)
		}
		worst := cfg.HeaderCap + most + n*(cfg.MaxDecodeLen-cfg.Max)
		if got, err := pool.LargestBlock(cfg); err != nil || got < worst || got > worst+1 {
			t.Errorf("LargestBlock with block target %d, header cap %d, %d chunks = %d, %v; want %d to %d, the worst block, and nil",
				cfg.BlockTarget, cfg.HeaderCap, n, got, err, worst, worst+1)
		}
	}
	for name, bad := range map[string]func(*pool.Config){
		"MaxDecodeLen": func(c *pool.Config) { c.MaxDecodeLen = math.MaxInt64 },
		"HeaderCap":    func(c *pool.Config) { c.HeaderCap = math.MaxInt64 - c.BlockTarget },
		"Max, the header cap past it": func(c *pool.Config) {
			c.BlockTarget, c.HeaderCap, c.MaxChunks = 4<<20, 1, 2
			c.Max = math.MaxInt64 - c.BlockTarget
			c.MaxDecodeLen = c.Max
		},
	} {
		cfg := validConfig()
		bad(&cfg)
		if got, err := pool.LargestBlock(cfg); err != nil || got != math.MaxInt64 {
			t.Errorf("LargestBlock with %s too large to sum = %d, %v; want %d, nil", name, got, err, int64(math.MaxInt64))
		}
	}
}

// LargestBlock refuses, naming it, each field the figure reads that New would
// refuse, with no Clock or Logger set, so the store's limit is never figured
// from a Config nobody checked.
func TestLargestBlockRefusesAnInvalidField(t *testing.T) {
	for _, tc := range []struct {
		field string
		bad   func(*pool.Config)
	}{
		{"Max", func(c *pool.Config) { c.Max = 1<<20 - 1 }},
		{"MaxDecodeLen", func(c *pool.Config) { c.MaxDecodeLen = c.Max - 1 }},
		{"HeaderCap", func(c *pool.Config) { c.HeaderCap = 0 }},
		{"BlockTarget", func(c *pool.Config) { c.BlockTarget = carver.MaxBlockTarget + 1 }},
		{"MaxChunks", func(c *pool.Config) { c.MaxChunks = 0 }},
		{"HeaderCap", func(c *pool.Config) { c.HeaderCap, c.MaxChunks = 0, 0 }}, // HeaderCap before MaxChunks
	} {
		cfg := validConfig()
		cfg.Clock, cfg.Logger = nil, nil
		tc.bad(&cfg)
		got, err := pool.LargestBlock(cfg)
		if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(fmt.Sprint(err), "Config."+tc.field+" ") || got != 0 {
			t.Errorf("LargestBlock with an invalid %s = %d, %v; want 0 and remote.ErrInvalid naming Config.%s", tc.field, got, err, tc.field)
		}
	}
	cfg := validConfig()
	cfg.Clock, cfg.Logger = nil, nil
	if _, err := pool.LargestBlock(cfg); err != nil {
		t.Errorf("LargestBlock of a valid Config with no Clock or Logger = %v, want nil", err)
	}
}

// The put limit is the worst block at the format's largest block target,
// whatever the current target: never below the figure for memory and
// charges, equal to it at the largest target, and above it at any lower
// target, so a block cut before the target was lowered still fits. It
// saturates where LargestBlock does, and refuses what LargestBlock refuses.
func TestPutLimitBoundsABlockCutAtTheLargestTarget(t *testing.T) {
	with := func(target, header int64, chunks int) pool.Config {
		c := validConfig()
		c.BlockTarget, c.HeaderCap, c.MaxChunks = target, header, chunks
		return c
	}
	for _, cfg := range []pool.Config{
		validConfig(),
		with(carver.MinBlockTarget, 4096, 1024),
		with(16<<20, 4096, 128),
		with(carver.MaxBlockTarget, 4096, 1024),
	} {
		n := int64(cfg.MaxChunks)
		most := int64(carver.MaxBlockTarget) + cfg.Max - 1
		if n*cfg.Max < most {
			t.Fatalf("config %+v: %d chunks of Max cannot reach %d raw bytes, so the worst case below is not one", cfg, n, most)
		}
		worst := cfg.HeaderCap + most + n*(cfg.MaxDecodeLen-cfg.Max)
		figure, err := pool.LargestBlock(cfg)
		if err != nil {
			t.Fatalf("LargestBlock(%+v) = %v, want nil", cfg, err)
		}
		if cfg.BlockTarget < carver.MaxBlockTarget && worst <= figure {
			t.Fatalf("row with block target %d is not a lower target: the worst block at target %d, %d, is not above LargestBlock, %d",
				cfg.BlockTarget, carver.MaxBlockTarget, worst, figure)
		}
		limit, err := pool.PutLimit(cfg)
		if err != nil || limit < worst || limit > worst+1 {
			t.Errorf("PutLimit with block target %d, %d chunks = %d, %v; want %d to %d, the worst block at target %d, and nil",
				cfg.BlockTarget, n, limit, err, worst, worst+1, carver.MaxBlockTarget)
		}
		if limit < figure {
			t.Errorf("PutLimit with block target %d = %d, want at least LargestBlock, %d", cfg.BlockTarget, limit, figure)
		}
		if cfg.BlockTarget == carver.MaxBlockTarget && limit != figure {
			t.Errorf("PutLimit at the largest target = %d, want LargestBlock, %d", limit, figure)
		}
	}
	for name, bad := range map[string]func(*pool.Config){
		"MaxDecodeLen": func(c *pool.Config) { c.MaxDecodeLen = math.MaxInt64 },
		"HeaderCap":    func(c *pool.Config) { c.HeaderCap = math.MaxInt64 - carver.MaxBlockTarget },
		"Max": func(c *pool.Config) {
			c.Max, c.MaxDecodeLen = math.MaxInt64-carver.MaxBlockTarget+1, math.MaxInt64-carver.MaxBlockTarget+1
		},
	} {
		cfg := validConfig()
		bad(&cfg)
		if got, err := pool.PutLimit(cfg); err != nil || got != math.MaxInt64 {
			t.Errorf("PutLimit with %s too large to sum = %d, %v; want %d, nil", name, got, err, int64(math.MaxInt64))
		}
	}
	for _, tc := range []struct {
		field string
		bad   func(*pool.Config)
	}{
		{"Max", func(c *pool.Config) { c.Max = 1<<20 - 1 }},
		{"MaxDecodeLen", func(c *pool.Config) { c.MaxDecodeLen = c.Max - 1 }},
		{"HeaderCap", func(c *pool.Config) { c.HeaderCap = 0 }},
		{"BlockTarget", func(c *pool.Config) { c.BlockTarget = carver.MaxBlockTarget + 1 }},
		{"MaxChunks", func(c *pool.Config) { c.MaxChunks = 0 }},
	} {
		cfg := validConfig()
		cfg.Clock, cfg.Logger = nil, nil
		tc.bad(&cfg)
		got, err := pool.PutLimit(cfg)
		if !errors.Is(err, remote.ErrInvalid) || !strings.Contains(fmt.Sprint(err), "Config."+tc.field+" ") || got != 0 {
			t.Errorf("PutLimit with an invalid %s = %d, %v; want 0 and remote.ErrInvalid naming Config.%s", tc.field, got, err, tc.field)
		}
	}
}

// An upload of a block larger than the figure for memory and charges, as a
// raw copy of a block cut before the target was lowered is, is admitted and
// put whole: the figure caps its charge, never its admission.
func TestUploadAdmitsABlockLargerThanTheLargestBlock(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		cfg := validConfig()
		cfg.BlockTarget, cfg.HeaderCap, cfg.UploadWorkers, cfg.Clock = carver.MinBlockTarget, 4096, 1, pool.NewBubbleClock()
		r := newRigOf(t, cfg)
		figure, err := pool.LargestBlock(cfg)
		if err != nil {
			t.Fatalf("LargestBlock = %v, want nil", err)
		}
		size := figure + 1
		if err := r.f.Upload(t.Context(), blockName(0), size, put(r.w, blockName(0), make([]byte, size))); err != nil {
			t.Fatalf("Upload of %d bytes, over the largest block %d = %v, want nil", size, figure, err)
		}
		infos, _, _, err := r.mem.List(t.Context(), "", 1)
		if err != nil || len(infos) != 1 || infos[0].Size != size {
			t.Errorf("List after the upload = %v, %v; want one block of %d bytes", infos, err, size)
		}
	})
}

// A store's rate starts at the default, and moves only for a transfer that
// took time and moved bytes: one ending at the instant it started, or one
// moving no byte, leaves it as it was.
func TestUploadFoldsOnlyATransferThatTookTimeAndMovedBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		clock := pool.NewBubbleClock()
		r := newRig(t, 1, 1, clock)
		rate := func() int64 { return pool.Rate(r.s, pool.UploadHalf, r.id) }
		if got := rate(); got != pool.DefaultRate {
			t.Fatalf("rate of a store not yet used = %d, want the default, %d", got, pool.DefaultRate)
		}

		// Held and released before any fake time passes.
		release := make(chan struct{})
		remove := r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 1)
		r.upload(t.Context(), r.f, 0, errs)
		synctest.Wait()
		close(release)
		if err := <-errs; err != nil {
			t.Fatalf("the held Upload = %v, want nil", err)
		}
		remove()
		if got := rate(); got != pool.DefaultRate {
			t.Errorf("rate after an upload ending at the instant it started = %d, want it unchanged, %d", got, pool.DefaultRate)
		}

		errFailed := errors.New("failed before its first byte")
		err := r.f.Upload(t.Context(), blockName(1), 1, func(context.Context, remote.Meter) error {
			time.Sleep(time.Second)
			return errFailed
		})
		if err != errFailed {
			t.Fatalf("Upload of an attempt moving no byte = %v, want %v", err, errFailed)
		}
		if got := rate(); got != pool.DefaultRate {
			t.Errorf("rate after an upload moving no byte in 1s = %d, want it unchanged, %d", got, pool.DefaultRate)
		}

		// A link of 1 µs a byte: 1 MiB in 1.048576 s is 10^6 bytes a second.
		r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, time.Microsecond))
		const size = 1 << 20
		if err := r.f.Upload(t.Context(), blockName(2), size, put(r.w, blockName(2), make([]byte, size))); err != nil {
			t.Fatalf("Upload over the link = %v, want nil", err)
		}
		// The means move one eighth of the way from their seed toward it.
		if got, want := rate(), foldOnce(size, size*time.Microsecond); got != want {
			t.Errorf("rate after 1 MiB in 1.048576 s, the first transfer folded = %d, want the one-eighth blend, %d", got, want)
		}
	})
}

// Stats takes no half's lock, and a transfer call takes no lock of the
// registry's: each returns while a test holds the other's lock. Neither lock
// can be seen from a bubble, so each wait is bounded in real time, and the
// bound is the assertion.
func TestStatsAndUploadTakeNoLockTheOtherHolds(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const bound = 10 * time.Second
	r := newRig(t, 1, 1, sim.NewTestClock(time.Unix(0, 0)))

	unlock := pool.LockHalf(r.s, pool.UploadHalf)
	stats := make(chan syncer.Stats, 1)
	go func() { stats <- r.s.Stats() }()
	select {
	case <-stats:
	case <-time.After(bound):
		t.Errorf("Stats did not return within %v while the upload half's lock was held", bound)
	}
	unlock()

	unlock = pool.LockRegistry(r.s)
	var wg sync.WaitGroup
	errs := make(chan error, 1)
	wg.Go(func() { errs <- r.f.Upload(t.Context(), blockName(0), 1, put(r.w, blockName(0), []byte{1})) })
	select {
	case err := <-errs:
		if err != nil {
			t.Errorf("Upload while the registry's lock was held = %v, want nil", err)
		}
	case <-time.After(bound):
		t.Errorf("Upload was not admitted and run within %v while the registry's lock was held", bound)
	}
	unlock()
	wg.Wait()
}

// A caller whose ctx ends, paused before it takes the half's lock while its
// entry is dispatched, finds the entry dispatched and gives the worker back:
// it returns ctx.Err(), its dispatch is counted, the busy count returns to
// zero, and on a pool of 1 the next caller is served.
func TestUploadCancelledAfterItsDispatchGivesTheWorkerBack(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		paused, resume := make(chan struct{}), make(chan struct{})
		pool.SetWaitHook(r.s, pool.UploadHalf, func() {
			paused <- struct{}{}
			<-resume
		})
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(0, release))
		first := make(chan error, 1)
		r.upload(t.Context(), r.f, 0, first)
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		second := make(chan error, 1)
		r.upload(ctx, r.f, 1, second)
		synctest.Wait()

		cancel()
		<-paused
		close(release)
		if err := <-first; err != nil {
			t.Fatalf("the held upload = %v, want nil", err)
		}
		synctest.Wait()
		close(resume)
		if err := <-second; err != context.Canceled {
			t.Errorf("the upload cancelled before its dispatch was settled = %v, want %v", err, context.Canceled)
		}
		ss := storeStats(t, r.s, r.id, pool.UploadHalf)
		var dispatched uint64
		for _, n := range ss.QueueWait.Background.Counts {
			dispatched += n
		}
		if dispatched != 2 || ss.WorkersBusy != 0 {
			t.Fatalf("Stats after the cancelled upload was dispatched: dispatches %d, busy %d; want 2, 0", dispatched, ss.WorkersBusy)
		}
		nextCtx, cancelNext := context.WithCancel(t.Context())
		defer cancelNext()
		next := make(chan error, 1)
		r.upload(nextCtx, r.f, 2, next)
		synctest.Wait()
		select {
		case err := <-next:
			if err != nil {
				t.Errorf("Upload after the cancelled dispatch on pool 1 = %v, want nil", err)
			}
		default:
			t.Error("Upload after the cancelled dispatch on pool 1 was not served: the worker was lost")
		}
	})
}

// An upload whose ctx has already ended returns ctx.Err() without queuing:
// not a refusal for a full queue, and never a call of attempt.
func TestUploadWithAnEndedCtxNeverQueues(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		attempt := func(context.Context, remote.Meter) error {
			calls++
			return nil
		}
		if err := r.f.Upload(ended, blockName(0), 1, attempt); err != context.Canceled || calls != 0 {
			t.Errorf("Upload with an ended ctx on an idle pool = %v after %d attempts, want %v after none", err, calls, context.Canceled)
		}

		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		const queueLen = 4
		errs := make(chan error, 1+queueLen)
		for i := range 1 + queueLen {
			r.upload(t.Context(), r.f, 1+i, errs)
			synctest.Wait()
		}
		if err := r.f.Upload(ended, blockName(9), 1, attempt); err != context.Canceled {
			t.Errorf("Upload with an ended ctx on a full queue = %v, want %v", err, context.Canceled)
		}
		if ss := storeStats(t, r.s, r.id, pool.UploadHalf); ss.Refused != (syncer.Refused{}) {
			t.Errorf("Stats after an upload with an ended ctx: refused %+v, want none", ss.Refused)
		}
		close(release)
		collect(t, errs, 1+queueLen, "an Upload filling the queue", isNil)
	})
}

// On a pool of 1, a queue of 4 per flow and class and a waiter bound of 8:
// each throttled refusal fails with remote.ErrThrottled and is counted on the
// store of the call it refuses, the caller's for a full queue or bound, the
// victim's for a displacement or an eviction.
func TestUploadHalfRefusalsCountOnTheirStores(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		ids := map[string]syncer.StoreID{}
		flows := map[string]syncer.Flow{}
		for _, n := range []string{"A", "B", "C", "D"} {
			ids[n] = register(t, r.s, n)
			flows[n] = openFlow(t, r.s, ids[n])
		}
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 16)
		name := 0
		start := func(store string, class int, out chan<- error) {
			i := name
			name++
			go func() {
				out <- pool.RunInHalf(pool.UploadHalf, flows[store], t.Context(), class, 1, put(r.w, blockName(i), []byte{1}))
			}()
			synctest.Wait()
		}

		start("D", pool.Background, errs) // holds the one worker
		start("A", pool.Speculation, errs)
		start("A", pool.Speculation, errs)
		for range 4 {
			start("B", pool.Background, errs)
		}
		start("B", pool.Demand, errs)
		start("B", pool.Demand, errs) // eight waiters: A 2, B 6

		refused := make(chan error, 2)
		start("B", pool.Background, refused) // B's background queue is full
		returned(t, refused, 1, "a background call on a full queue", isThrottled)
		start("B", pool.Speculation, refused) // B is at its share of a full bound
		returned(t, refused, 1, "a call at its share of a full waiter bound", isThrottled)
		start("C", pool.Background, errs) // below its share: B's youngest background is displaced
		returned(t, errs, 1, "the displaced upload", isThrottled)
		start("B", pool.Demand, errs) // at its share: A's youngest speculation is evicted
		returned(t, errs, 1, "the evicted upload", isThrottled)

		want := map[string]syncer.Refused{
			"A": {Evicted: 1},
			"B": {QueueFull: 1, WaitersFull: 1, Displaced: 1},
			"C": {},
			"D": {},
		}
		matched := 0
		for _, ss := range r.s.Stats().Upload.Stores {
			w, ok := want[ss.Name]
			if !ok {
				continue
			}
			matched++
			if ss.Refused != w {
				t.Errorf("store %s refused %+v, want %+v", ss.Name, ss.Refused, w)
			}
		}
		if matched != len(want) {
			t.Errorf("Stats lists %d of the stores %v, want all %d", matched, want, len(want))
		}
		close(release)
		collect(t, errs, 9, "a queued upload", isNil)
	})
}

// holdEach holds each put named blockName(i) for i in [from, to) until its
// own channel closes, and returns the channels.
func holdEach(w *memory.Wrapper, from, to int) map[int]chan struct{} {
	out := map[int]chan struct{}{}
	for i := from; i < to; i++ {
		out[i] = make(chan struct{})
		w.Inject(memory.Rule{Op: "put", Name: blockName(i)}, memory.Hold(0, out[i]))
	}
	return out
}

// On a pool of 8 the cap is 6: store A, alone, runs all 8, and once store B
// has work waiting no dispatch takes A past 6: A is not preempted, but
// gets no worker back while at or above the cap. On pool 1 the cap's floor of
// one lets the first store run, and the second runs once its transfer ends.
func TestUploadStoreCapBindsWhileAnotherStoreWaits(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 8, 1, pool.NewBubbleClock())
		other := register(t, r.s, "b")
		b := openFlow(t, r.s, other)
		holds := holdEach(r.w, 0, 13)
		errs := make(chan error, 13)
		for i := range 10 { // in order, so uploads 0 to 7 hold the workers
			r.upload(t.Context(), r.f, i, errs)
			synctest.Wait()
		}
		busy := func() (a, b int) {
			for _, ss := range r.s.Stats().Upload.Stores {
				if ss.Store == r.id {
					a = ss.WorkersBusy
				} else {
					b = ss.WorkersBusy
				}
			}
			return a, b
		}
		if a, _ := busy(); a != 8 {
			t.Fatalf("store A alone with 10 uploads on pool 8 runs %d, want 8, the whole pool", a)
		}
		for i := 10; i < 13; i++ {
			r.upload(t.Context(), b, i, errs)
		}
		synctest.Wait()
		// A store above its cap is not preempted: each of A's ends frees a
		// worker, which A may take back only while it stays under the cap.
		const cap8 = 6
		prevA := 8
		for i := range 3 {
			close(holds[i])
			synctest.Wait()
			a, bb := busy()
			if want := max(cap8, prevA-1); a > want {
				t.Errorf("after %d of A's uploads ended with B waiting: A runs %d, B %d; want A at most %d", i+1, a, bb, want)
			}
			prevA = a
		}
		for i := 3; i < 13; i++ {
			close(holds[i])
		}
		collect(t, errs, 13, "an upload", isNil)
	})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		b := openFlow(t, r.s, register(t, r.s, "b"))
		holds := holdEach(r.w, 0, 1)
		errs := make(chan error, 2)
		r.upload(t.Context(), r.f, 0, errs)
		synctest.Wait()
		r.upload(t.Context(), b, 1, errs)
		synctest.Wait()
		if l := r.mem.Load(); l.InFlight != 1 || len(l.Puts) != 1 {
			t.Errorf("pool 1 with A's put held and B's queued: %d in flight, %d names put; want 1, 1", l.InFlight, len(l.Puts))
		}
		close(holds[0])
		collect(t, errs, 2, "an upload on pool 1 beside another store's", isNil)
	})
}

// A first transfer that moves one byte in 30 s moves the seeded estimate one
// eighth of the way, to about a fifth of the default whatever the block size,
// at the rig's block and at the smallest block target with a small header cap;
// each normal transfer after it raises the rate again.
func TestUploadSlowFirstFoldLeavesTheRateNearTheDefault(t *testing.T) {
	prof.Watch(t, prof.Options{})
	// The smallest block target with a small header cap guards against
	// seeding from the block size: the blend must not move with it.
	small := validConfig()
	small.BlockTarget, small.HeaderCap = carver.MinBlockTarget, 4096
	for _, tc := range []struct {
		name string
		cfg  pool.Config
	}{{"rig's block", validConfig()}, {"smallest block target", small}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := pool.NewBubbleClock()
				cfg := tc.cfg
				cfg.UploadWorkers, cfg.FetchWorkers, cfg.Clock = 1, 1, clock
				r := newRigOf(t, cfg)
				rate := func() int64 { return pool.Rate(r.s, pool.UploadHalf, r.id) }
				const hang = 30 * time.Second
				errHung := errors.New("hung after one byte")
				err := r.f.Upload(t.Context(), blockName(0), 1, func(_ context.Context, m remote.Meter) error {
					m.Moved(1)
					time.Sleep(hang)
					return errHung
				})
				if err != errHung {
					t.Fatalf("the slow first Upload = %v, want %v", err, errHung)
				}
				prev := rate()
				if want := foldOnce(1, hang); prev != want {
					t.Fatalf("rate after one byte in 30 s, the first transfer folded = %d, want the one-eighth blend, %d", prev, want)
				}
				if prev <= pool.DefaultRate/6 || prev >= pool.DefaultRate/5 {
					t.Errorf("rate after one byte in 30 s = %d, want about the default over 5.3, between %d and %d",
						prev, pool.DefaultRate/6, pool.DefaultRate/5)
				}

				// 50 ns a byte is 2*10^7 bytes a second, about the default.
				r.w.Inject(memory.Rule{Op: "put"}, memory.Link(clock, 0, 50*time.Nanosecond))
				const size = 1 << 20
				for i := 1; i <= 8; i++ {
					if err := r.f.Upload(t.Context(), blockName(i), size, put(r.w, blockName(i), make([]byte, size))); err != nil {
						t.Fatalf("normal upload %d = %v, want nil", i, err)
					}
					if got := rate(); got <= prev {
						t.Errorf("rate after normal upload %d = %d, want above %d, the rate before it", i, got, prev)
					} else {
						prev = got
					}
				}
			})
		})
	}
}

// A call on a flow Flow.Close has marked closed, but not yet taken out of the
// halves, is refused as closed at admission, before it can displace another
// flow's waiter at a full bound.
func TestUploadOnAClosingFlowDisplacesNoWaiter(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		other := register(t, r.s, "other")
		y := openFlow(t, r.s, other)
		paused, resume := make(chan struct{}), make(chan struct{})
		pool.SetCloseHook(r.s, func() {
			paused <- struct{}{}
			<-resume
		})
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 10)
		name := 0
		start := func(f syncer.Flow, class int, out chan<- error) {
			i := name
			name++
			go func() {
				out <- pool.RunInHalf(pool.UploadHalf, f, t.Context(), class, 1, put(r.w, blockName(i), []byte{1}))
			}()
			synctest.Wait()
		}
		start(y, pool.Background, errs) // holds the one worker
		for range 4 {
			start(y, pool.Background, errs)
			start(y, pool.Speculation, errs)
		} // the waiter bound of 8 is full, all on y

		closed := make(chan error, 1)
		go func() { closed <- r.f.Close() }()
		<-paused
		refused := make(chan error, 1)
		start(r.f, pool.Background, refused) // below its share: it would displace y's speculation
		returned(t, refused, 1, "Upload on a flow Flow.Close has marked closed", isInvalid)
		close(resume)
		if err := <-closed; err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}

		speculation := func() int {
			for _, fs := range r.s.Stats().Upload.Flows {
				if fs.Flow == y.ID() {
					return fs.QueueDepth.Speculation
				}
			}
			t.Fatalf("Stats lists no flow %d", y.ID())
			return 0
		}
		if got := speculation(); got != 4 {
			t.Errorf("the other flow's queued speculation after a call on the closing flow = %d, want 4, none displaced", got)
		}

		// The control: the same call on an open flow does displace one, so
		// the count above can tell.
		z := openFlow(t, r.s, register(t, r.s, "third"))
		start(z, pool.Background, errs)
		returned(t, errs, 1, "the speculation an open flow's call displaced", isThrottled)
		if got := speculation(); got != 3 {
			t.Errorf("the other flow's queued speculation after a call on an open flow = %d, want 3, one displaced", got)
		}
		close(release)
		collect(t, errs, 9, "an upload on the other flow", isNil)
	})
}
