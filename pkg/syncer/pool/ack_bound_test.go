package pool_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
)

// The rows where the codec's wait for overlapping tries, on a store that
// checks no checksum, meets the pool's time bounds: the acknowledgement
// bound starts at a try's first Sent and covers everything the codec does
// after it, its wait in settle and its put again included.

// seedTail puts one small block through e's flow and waits a second, so
// the store's first-byte percentile is set and a try held before its first
// byte is slow beside it.
func seedTail(t *testing.T, e *env, se syncertest.Env) {
	t.Helper()
	seed := blockOf(se, 0, 1, 100)
	if err := e.f.Upload(t.Context(), seed.Name, 1, seed.Attempt); err != nil {
		t.Fatalf("seeding Upload = %v, want nil", err)
	}
	time.Sleep(time.Second) // the percentile is recomputed once a second
}

// largestBlock is a put of a block at the largest decoded size the format
// allows at e's figures: chunks of Max summing to the block target plus one
// chunk less a byte. pool.LargestBlock is its encoded bound, with the header
// and each chunk's overhead.
func largestBlock(se syncertest.Env, cfg pool.Config) syncertest.Put {
	n := int((cfg.BlockTarget + cfg.Max - 1) / cfg.Max)
	cs := make([]remote.Chunk, 0, n+1)
	left := cfg.BlockTarget + cfg.Max - 1
	for i := 0; left > 0; i++ {
		size := min(left, cfg.Max)
		b := make([]byte, size)
		for j := range b {
			b[j] = byte(i*7 + j%251)
		}
		cs = append(cs, se.Chunk(b))
		left -= size
	}
	return se.NewPut(chunksOf(cs))
}

// A block of the largest size, put again by the codec within one try on a
// link slow enough that each put of it takes most of the acknowledgement
// bound, or longer than it. Its first try is cut as a slow tail and runs on;
// it and its retry both put the block, the first's reply lost after its
// whole body went out, so the retry, which stored the block, puts it again.
// The retry's acknowledgement bound started at its first put's last byte and
// is not restarted by the put again. Within the bound the put again ends
// inside it, and Upload returns nil with no trip. Past it the bound cuts the
// put again, and the next try, overlapping none, puts the block once and
// returns nil: a re-put longer than the bound costs one error retry, not
// every try. The link's time, not the block's size, sets the row: a block
// of the format's largest target on a link as many times faster is the
// same row.
func TestReputOfTheLargestBlockOnASlowLinkMeetsTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	rows := []struct {
		name     string
		each     time.Duration // one put of the block on the link
		puts     int
		why      string // which puts make up puts
		ackTrips uint64
	}{
		{name: "a put takes most of the bound", each: 8 * time.Second, puts: 3, why: "the cut try's, the retry's and its put again"},
		{name: "a put takes longer than the bound", each: pool.FirstByteBound + 2*time.Second, puts: 4, why: "the cut try's, the retry's, its put again cut by the bound, and the next try's", ackTrips: 1},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, _ := loopEnv(t, 1)
				se := e.suite(t)
				seedTail(t, e, se)
				// A put of the same size outside the syncer gives the wire
				// bytes the link spreads over each.
				var wire atomic.Int64
				probe := largestBlock(se, e.cfg)
				if err := probe.Attempt(t.Context(), remote.Meter{Moved: func(n int64) { wire.Add(n) }}); err != nil {
					t.Fatalf("probe put = %v, want nil", err)
				}
				p := largestBlock(se, e.cfg)
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name}, memory.Link(e.clock, 0, row.each/time.Duration(wire.Load())))()

				release := make(chan struct{})
				free := sync.OnceFunc(func() { close(release) })
				time.AfterFunc(2*pool.FirstByteBound, free) // a try never cut still ends, so the row fails rather than hangs
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name, Count: 1}, memory.Hold(0, release))()
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name, Count: 1}, memory.Lose())()
				var calls atomic.Int32
				var r recorder
				err := e.f.Upload(t.Context(), p.Name, 1, r.wrap(func(ctx context.Context, m remote.Meter) error {
					switch calls.Add(1) {
					case 1:
						return p.Attempt(context.WithoutCancel(ctx), m) // runs on past its cut
					case 2:
						free()
					}
					return p.Attempt(ctx, m)
				}))
				if err != nil {
					t.Fatalf("Upload = %v, want nil", err)
				}
				if got := e.mem.Load().Puts[p.Name]; got != row.puts {
					t.Errorf("puts of the block = %d, want %d: %s", got, row.puts, row.why)
				}
				st := storeStats(t, e.s, e.id, pool.UploadHalf)
				if st.Retries.SlowTail != 1 || st.Retries.Transient != row.ackTrips {
					t.Errorf("retries = %+v, want 1 slow tail and %d acknowledgement trips", st.Retries, row.ackTrips)
				}
				if returned, entered := r.returned.Load(), r.entered.Load(); returned != entered {
					t.Errorf("calls returned at Upload's return = %d, want all %d", returned, entered)
				}
			})
		})
	}
}

// On a store that checks no checksum, a try whose put stored the block waits
// in the codec for an overlapping try before it returns, and that wait falls
// under its acknowledgement bound. Here the first try is cut as a slow tail
// and held inside the store's put; each retry stores the block at once and
// waits for it in the codec until the bound cuts it, an ordinary error
// retry. Released before the error attempts run out, the held try returns and
// the retry waiting for it returns nil, so Upload does; held past
// them, the last retry's acknowledgement trip is reported, and Upload still
// returns only once the held try has.
func TestUploadSettleWaitMeetsTheAcknowledgementBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const workers = 4 // a token for each error retry
	rows := []struct {
		name string
		held time.Duration // how long the first try is held, from the Upload's start
		ok   bool
		acks uint64 // the retries the acknowledgement bound cut
	}{
		// The retries cut at about 10 s and 20 s; the third is waiting when
		// the held try returns.
		{name: "released before the attempts run out", held: 2*pool.FirstByteBound + 5*time.Second, ok: true, acks: 2},
		// The third retry is cut too, at about 31 s, with no attempt left.
		{name: "held past them", held: 4 * pool.FirstByteBound, acks: 2},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, _ := loopEnv(t, workers)
				se := e.suite(t)
				seedTail(t, e, se)
				p := blockOf(se, 1, 1, 100)
				release := make(chan struct{})
				defer e.w.Inject(memory.Rule{Op: "put", Name: p.Name, Count: 1}, memory.Hold(0, release))()
				var calls atomic.Int32
				var r recorder
				errs := uploadAsync(t.Context(), e.f, p, r.wrap(func(ctx context.Context, m remote.Meter) error {
					if calls.Add(1) == 1 {
						ctx = context.WithoutCancel(ctx) // runs on past its cut, until released
					}
					return p.Attempt(ctx, m)
				}))
				time.Sleep(row.held)
				synctest.Wait()
				select {
				case err := <-errs:
					t.Fatalf("Upload returned %v with its first try held, want it waiting", err)
				default:
				}
				close(release)
				err := <-errs
				if got, back := r.entered.Load(), r.returned.Load(); got != pool.MaxErrorAttempts || back != got {
					t.Errorf("attempt calls: %d entered, %d returned, want %d and %d", got, back, pool.MaxErrorAttempts, pool.MaxErrorAttempts)
				}
				st := storeStats(t, e.s, e.id, pool.UploadHalf)
				if st.Retries.SlowTail != 1 || st.Retries.Transient != row.acks {
					t.Errorf("retries = %+v, want 1 slow tail and %d acknowledgement trips", st.Retries, row.acks)
				}
				if row.ok {
					if err != nil {
						t.Errorf("Upload = %v, want nil: the held try stored the block and the waiting retry returned", err)
					}
				} else if !errors.Is(err, remote.ErrTransient) || !strings.Contains(err.Error(), "acknowledgement") {
					t.Errorf("Upload = %v, want the last retry's acknowledgement trip wrapping remote.ErrTransient", err)
				}
			})
		})
	}
}
