package pool_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// rig is a syncer with one store registered and one flow open on it, and the
// in-memory store, under the fault wrapper, that the attempts put to. The
// registry makes no Store call, so the store is registered with none and the
// attempts reach the in-memory store themselves.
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
	s, err := pool.New(cfg)
	if err != nil {
		t.Fatalf("New(%+v) = %v, want nil", cfg, err)
	}
	mem := memory.New(time.Now, remote.ChecksumNone)
	r := &rig{s: s, mem: mem, w: memory.Wrap(mem)}
	r.id = register(t, s, "a")
	r.f = openFlow(t, s, r.id)
	return r
}

func blockName(i int) remote.Name {
	var n remote.Name
	binary.BigEndian.PutUint64(n[:], uint64(i))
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

func (r *rig) storeStats(t *testing.T, half int) syncer.StoreStats {
	t.Helper()
	st := r.s.Stats()
	h := st.Upload
	if half == pool.FetchHalf {
		h = st.Fetch
	}
	for _, ss := range h.Stores {
		if ss.Store == r.id {
			return ss
		}
	}
	t.Fatalf("Stats() lists no store %d in half %d", r.id, half)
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

func isNil(err error) bool { return err == nil }

func isInvalid(err error) bool { return errors.Is(err, remote.ErrInvalid) }

// Sixteen uploads on a pool of 8, puts held: the store sees 8 at once, the
// other 8 wait in the flow's background queue, and the peak stays 8 after
// all have run.
func TestUploadInFlightPeakIsThePool(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 8, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		const uploads = 16
		errs := make(chan error, uploads)
		for i := range uploads {
			r.upload(t.Context(), r.f, i, errs)
		}
		synctest.Wait()

		if l := r.mem.Load(); l.InFlight != 8 || l.Peak != 8 {
			t.Errorf("store load with 16 uploads held on pool 8: InFlight %d, Peak %d; want 8, 8", l.InFlight, l.Peak)
		}
		ss := r.storeStats(t, pool.UploadHalf)
		if ss.WorkersBusy != 8 || ss.QueueDepth.Background != 8 || ss.Waiters.Background != 8 {
			t.Errorf("Stats with 16 uploads held on pool 8: busy %d, background depth %d, waiters %d; want 8, 8, 8",
				ss.WorkersBusy, ss.QueueDepth.Background, ss.Waiters.Background)
		}

		close(release)
		collect(t, errs, uploads, "Upload with its put released", isNil)
		synctest.Wait()
		if l := r.mem.Load(); l.Peak != 8 || l.Puts == nil || len(l.Puts) != uploads {
			t.Errorf("store load after the uploads: Peak %d, %d names put; want 8, %d", l.Peak, len(l.Puts), uploads)
		}
		ss = r.storeStats(t, pool.UploadHalf)
		var waited uint64
		for _, n := range ss.QueueWait.Background.Counts {
			waited += n
		}
		if ss.WorkersBusy != 0 || ss.QueueDepth.Background != 0 || waited != uploads {
			t.Errorf("Stats after the uploads: busy %d, background depth %d, queue waits observed %d; want 0, 0, %d",
				ss.WorkersBusy, ss.QueueDepth.Background, waited, uploads)
		}
	})
}

// An upload whose ctx ends while queued returns ctx.Err() and leaves its
// queue: Stats shows it empty, and the flow's queue takes its full length
// again.
func TestUploadCancelledWhileQueuedLeavesItsQueue(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		release := make(chan struct{})
		r.w.Inject(memory.Rule{Op: "put"}, memory.Hold(0, release))
		errs := make(chan error, 8)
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
		if ss := r.storeStats(t, pool.UploadHalf); ss.QueueDepth.Background != 0 || ss.Waiters.Background != 0 {
			t.Errorf("Stats after the queued upload's ctx ended: background depth %d, waiters %d; want 0, 0",
				ss.QueueDepth.Background, ss.Waiters.Background)
		}

		// The queue holds four times the pool: four more fit only if the
		// cancelled call left it.
		const queueLen = 4
		for i := range queueLen {
			r.upload(t.Context(), r.f, 2+i, errs)
		}
		synctest.Wait()
		close(release)
		collect(t, errs, 1+queueLen, "Upload queued after a cancelled one", isNil)
	})
}

// A ctx ending at the instant its entry is dispatched loses no worker,
// whichever of the wake-up and the ctx the caller's select takes: on a pool
// of 1, the busy count returns to zero each time and the next caller is
// served.
func TestUploadCancelledAsItIsDispatchedLosesNoWorker(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, 1, 1, pool.NewBubbleClock())
		const runs = 200
		for i := range runs {
			release := make(chan struct{})
			remove := r.w.Inject(memory.Rule{Op: "put", Count: 1}, memory.Hold(0, release))
			first := make(chan error, 1)
			r.upload(t.Context(), r.f, 2*i, first)
			synctest.Wait()

			ctx, cancel := context.WithCancel(t.Context())
			second := make(chan error, 1)
			r.upload(ctx, r.f, 2*i+1, second)
			synctest.Wait()
			close(release)
			cancel()
			if err := <-first; err != nil {
				t.Fatalf("run %d: the held upload = %v, want nil", i, err)
			}
			if err := <-second; err != nil && err != context.Canceled {
				t.Fatalf("run %d: the upload cancelled at its dispatch = %v, want nil or %v", i, err, context.Canceled)
			}
			synctest.Wait()
			if ss := r.storeStats(t, pool.UploadHalf); ss.WorkersBusy != 0 {
				t.Fatalf("run %d: busy after both uploads returned = %d, want 0", i, ss.WorkersBusy)
			}
			remove()
		}
		next := make(chan error, 1)
		r.upload(t.Context(), r.f, 2*runs, next)
		if err := <-next; err != nil {
			t.Errorf("Upload after %d cancelled dispatches on pool 1 = %v, want nil", runs, err)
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
		ss := r.storeStats(t, pool.UploadHalf)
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
		returned(t, queued, 2, "a queued Upload at Close", isInvalid)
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
		ss := r.storeStats(t, pool.UploadHalf)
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
					errs <- pool.RunInHalf(tc.half, r.f, t.Context(), 1, put(r.w, blockName(i), []byte{1}))
				}()
			}
			synctest.Wait()
			busy, idle := r.storeStats(t, tc.half).WorkersBusy, r.storeStats(t, tc.idle).WorkersBusy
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

// The largest encoded block is the header cap plus the block target and one
// chunk, in chunks of Max each at MaxDecodeLen, and saturates rather than
// overflowing.
func TestLargestBlock(t *testing.T) {
	cfg := validConfig()
	const chunks = 4 + 1 // a 4 MiB target in 1 MiB chunks, and one more
	if got, want := pool.LargestBlock(cfg), cfg.HeaderCap+chunks*cfg.MaxDecodeLen; got != want {
		t.Errorf("LargestBlock(%+v) = %d, want %d", cfg, got, want)
	}
	cfg.MaxDecodeLen = math.MaxInt64
	if got := pool.LargestBlock(cfg); got != math.MaxInt64 {
		t.Errorf("LargestBlock with MaxDecodeLen at the largest int64 = %d, want %d", got, int64(math.MaxInt64))
	}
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
		if got, want := rate(), int64(1_000_000); got != want {
			t.Errorf("rate after 1 MiB in 1.048576 s, the first transfer folded = %d, want %d", got, want)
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
