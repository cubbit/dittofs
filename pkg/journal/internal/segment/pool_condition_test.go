package segment_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// conditioningPool is a pool over a fresh seam whose set holds segments of
// cap bytes, the Maker seeded with last, keeping t ready and conditioning
// its spares on a stopwatch clock the test drives. It is stopped when the
// test ends.
func conditioningPool(t *testing.T, t2 segment.Targets, cap int64, last core.SegmentID) (*kit.Seam, *segment.Pool, kit.DrivenClock) {
	t.Helper()

	seam := newSeam(t)
	set := segment.NewSet(cap, nil)
	p := segment.NewPool(segment.NewMaker(seam.FS(), set, noMax, last, nil), t2, nil, nil)
	clk := kit.NewStopwatchClock()
	p.SetConditioner(clk)
	t.Cleanup(p.Stop)
	return seam, p, clk
}

// plantSpare puts spare id on the seam's disk as the open finds one: cap
// bytes, synced, its name synced.
func plantSpare(t *testing.T, seam *kit.Seam, id core.SegmentID, cap int64) {
	t.Helper()

	f, err := seam.Create(format.SegmentName(id))
	if err != nil {
		t.Fatalf("create spare %d: %v", id, err)
	}
	if err := errors.Join(f.Truncate(cap), f.Sync(), f.Close(), seam.SyncDir()); err != nil {
		t.Fatalf("write spare %d: %v", id, err)
	}
}

// awaitHold fails t unless a call reaches h, bounded so a conditioner that
// never writes fails the test on its own line rather than hanging it.
func awaitHold(t *testing.T, what string, h *kit.Hold) {
	t.Helper()

	select {
	case <-h.Reached():
	case <-time.After(30 * time.Second):
		t.Fatalf("the conditioner never reached %s", what)
	}
}

// TestTakePrefersAConditionedSpareAndNeverRefusesForWantOfOne adopts an older
// allocated spare and a newer conditioned one into a pool that makes none:
// the first take is handed the conditioned one although it is the newer, and
// the second, finding only the allocated spare — the one the conditioner is
// writing, its first write held at the seam — is handed it at once rather
// than refused for want of conditioning.
func TestTakePrefersAConditionedSpareAndNeverRefusesForWantOfOne(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, p, _ := conditioningPool(t, segment.Targets{}, segCap, 10)
	const older, newer = core.SegmentID(3), core.SegmentID(4)
	plantSpare(t, seam, older, segCap)
	plantSpare(t, seam, newer, segCap)
	if err := p.Adopt(older, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt(%d, allocated): %v", older, err)
	}
	if err := p.Adopt(newer, segment.Content, segment.Conditioned); err != nil {
		t.Fatalf("Adopt(%d, conditioned): %v", newer, err)
	}
	if got := p.Counters().ReadyConditioned; got != 1 {
		t.Fatalf("ReadyConditioned after the adoptions = %d, want 1", got)
	}

	held := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(older))
	p.Start()
	awaitHold(t, "the allocated spare's first write", held)

	// The take runs beside the test: one handed the spare under
	// conditioning would wait on the held write, which the bound turns into
	// this row's own failure.
	first := make(chan core.SegmentID, 1)
	go func() {
		id, err := p.Take(segment.Content)
		if err != nil {
			t.Errorf("the first take: %v", err)
		}
		first <- id
	}()
	select {
	case id := <-first:
		if id != newer {
			t.Fatalf("the first take = %d, want the conditioned spare %d though %d is older", id, newer, older)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the first take waited on the spare under conditioning, want the conditioned spare %d handed at once", newer)
	}

	res := make(chan error, 1)
	go func() {
		got, err := p.Take(segment.Content)
		if err == nil && got != older {
			err = errors.New("handed another spare")
		}
		res <- err
	}()
	// The take claims the spare under conditioning and waits for the write
	// in flight, so the write is released once the claim is counted.
	awaitCounters(t, "the second take's claim", p, func(c segment.PoolCounters) bool { return c.TakesAllocated == 1 })
	held.Release()
	if err := <-res; err != nil {
		t.Fatalf("the second take, with only the spare under conditioning ready: %v, want spare %d", err, older)
	}
	if c := p.Counters(); c.TakesConditioned != 1 || c.TakesAllocated != 1 || c.ReadyConditioned != 0 {
		t.Errorf("the counters after both takes are %+v, want one take of each grade and none conditioned ready", c)
	}
}

// TestATakeClaimingTheSpareUnderConditioningMeetsNoLaterWrite holds the
// conditioner inside its second write of a three-chunk spare, the only one
// ready, and takes it: the take waits for that write and for nothing else,
// and no conditioning write reaches the spare after the take returned — the
// bytes the test then writes as the stream would are all there once the pool
// has stopped. The spare is handed allocated: its conditioning was cut short.
func TestATakeClaimingTheSpareUnderConditioningMeetsNoLaterWrite(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const cap = 3 << 20
	seam, p, _ := conditioningPool(t, segment.Targets{}, cap, 10)
	const id = core.SegmentID(3)
	plantSpare(t, seam, id, cap)
	if err := p.Adopt(id, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt: %v", err)
	}

	first := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(id))
	p.Start()
	awaitHold(t, "the spare's first write", first)
	second := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(id))
	first.Release()
	awaitHold(t, "the spare's second write", second)

	res := make(chan core.SegmentID, 1)
	go func() {
		got, err := p.Take(segment.Content)
		if err != nil {
			t.Errorf("Take with the spare under conditioning: %v", err)
		}
		res <- got
	}()
	awaitCounters(t, "the take's claim", p, func(c segment.PoolCounters) bool { return c.TakesAllocated == 1 })

	// A bounded wait is the assertion here, for no clock stands between the
	// claim and the take's return: the take must still be waiting for the
	// write held in flight.
	for range poolAttempts / 64 {
		select {
		case got := <-res:
			t.Fatalf("the take returned spare %d while a conditioning write into it was still in flight", got)
		default:
		}
		runtime.Gosched()
	}
	second.Release()
	if got := <-res; got != id {
		t.Fatalf("the take = %d, want the spare under conditioning %d", got, id)
	}
	// The take waited for the write in flight and nothing more: the
	// conditioner, finding the spare claimed, began no third write.
	if got := seam.CallsFor(kit.OpWrite, format.SegmentName(id)); got != 2 {
		t.Fatalf("the conditioner made %d writes into the claimed spare by the take's return, want 2: the one held when the take claimed it and the one before", got)
	}

	f, err := seam.Open(format.SegmentName(id))
	if err != nil {
		t.Fatalf("open the taken spare: %v", err)
	}
	mine := bytes.Repeat([]byte{0xa5}, cap)
	if _, err := f.WriteAt(mine, 0); err != nil {
		t.Fatalf("write the taken spare: %v", err)
	}
	p.Stop() // joins the conditioner: every write it would make is made
	got := make([]byte, cap)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("read the taken spare: %v", err)
	}
	_ = f.Close()
	if i := bytes.IndexByte(got, 0); i >= 0 {
		t.Errorf("byte %d of the taken spare reads 0 after the take's own write: a conditioning write landed after the take returned", i)
	}
}

// TestTheConditionerRunsOnlyWhileItPays drives the pay-off rule on the
// pool's clock. The stock's one spare is made conditioned; the take of it
// lets the refill make an allocated spare, whose conditioning, taking ten
// seconds, sets the measure. A take arriving within it of the one before
// pauses the conditioner, which then leaves a fresh allocated spare unwritten
// while the clock stays short of twice the measure past the last take, and
// resumes on the tick that reaches it. Takes spaced between one and two
// measures apart leave it running.
func TestTheConditionerRunsOnlyWhileItPays(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const d = 10 * time.Second
	seam, p, clk := conditioningPool(t, segment.Targets{Content: 1}, segCap, 0)

	// The ids the refill draws, one after another. Each hold is set before
	// the take that lets the refill make its spare, so the conditioner's
	// first write into it is caught whenever it comes.
	spare := func(n int) string { return format.SegmentName(core.SegmentID(n)) }
	hold := func(n int) *kit.Hold { return seam.HoldFirst(t, kit.OpWrite, spare(n)) }
	take := func(want segment.PoolCounters) {
		t.Helper()
		if _, err := p.Take(segment.Content); err != nil {
			t.Fatalf("Take: %v", err)
		}
		if c := p.Counters(); c.TakesConditioned != want.TakesConditioned || c.TakesAllocated != want.TakesAllocated {
			t.Fatalf("after the take the counters are %+v, want %d conditioned and %d allocated takes", c, want.TakesConditioned, want.TakesAllocated)
		}
	}

	// The stock: spare 1, conditioned at its making.
	p.Start()
	awaitCounters(t, "the stock's spare conditioned", p, func(c segment.PoolCounters) bool { return c.ReadyConditioned == 1 })

	// The first take (t=0) sets the take clock; spare 2 is conditioned in
	// d, the measure, and the take after it, d+1s after the first, leaves
	// the rule running: one to two measures apart is inside the band.
	h2 := hold(2)
	take(segment.PoolCounters{TakesConditioned: 1})
	awaitHold(t, spare(2), h2)
	clk.Advance(d)
	h2.Release()
	awaitCounters(t, "the second spare conditioned", p, func(c segment.PoolCounters) bool { return c.ReadyConditioned == 1 })
	clk.Advance(time.Second)
	h3 := hold(3)
	take(segment.PoolCounters{TakesConditioned: 2})

	// Spare 3 starts at once, for the rule still runs. The take one second
	// after the last claims it: within the measure, so the rule pauses.
	awaitHold(t, spare(3), h3)
	clk.Advance(time.Second)
	h4 := hold(4)
	res := make(chan error, 1)
	go func() { _, err := p.Take(segment.Content); res <- err }()
	awaitCounters(t, "the claim of spare 3", p, func(c segment.PoolCounters) bool { return c.TakesAllocated == 1 })
	h3.Release()
	if err := <-res; err != nil {
		t.Fatalf("the take claiming spare 3: %v", err)
	}

	// Spare 4 lands allocated and stays so: the conditioner waits on the
	// clock for twice the measure past the last take.
	awaitCounters(t, "spare 4 ready", p, func(c segment.PoolCounters) bool { return c.Spares == 1 })
	for range poolAttempts {
		if clk.Pending() > 0 {
			break
		}
		runtime.Gosched()
	}
	if clk.Pending() == 0 {
		t.Fatalf("the paused conditioner armed no wait on the clock")
	}
	clk.Advance(2*d - time.Nanosecond)
	// A bounded wait is the assertion: a conditioner whose wait the clock
	// already fired reaches spare 4's held write within it.
	for range poolAttempts / 64 {
		select {
		case <-h4.Reached():
			t.Fatalf("the paused conditioner wrote spare 4 a tick before twice the measure had passed since the last take")
		default:
		}
		runtime.Gosched()
	}
	clk.Advance(time.Nanosecond)
	awaitHold(t, "spare 4 once twice the measure had passed", h4)
	h4.Release()
	awaitCounters(t, "spare 4 conditioned", p, func(c segment.PoolCounters) bool { return c.ReadyConditioned == 1 })
	take(segment.PoolCounters{TakesConditioned: 3, TakesAllocated: 1})
}

// TestThePoolsStockIsMadeConditioned lets a conditioning pool fill its stock
// with every write into a segment's final name held at the seam, where the
// conditioner writes and the maker, writing under the spare's temporary name,
// does not: the settled pool holds every spare conditioned all the same, its
// zeros written at its making, before its rename. The refill behind a take
// then makes an allocated spare, which the conditioner reaches.
func TestThePoolsStockIsMadeConditioned(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, p, _ := conditioningPool(t, segment.Targets{Content: 2, Headroom: 1, Reserve: 1}, segCap, 0)
	const stock = 4
	for n := 1; n <= stock; n++ {
		seam.HoldFirst(t, kit.OpWrite, format.SegmentName(core.SegmentID(n)))
	}
	next := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(stock+1))

	p.Start()
	if err := p.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	if c := p.Counters(); c.ReadyConditioned != stock {
		t.Fatalf("the settled stock holds %d conditioned spares, want all %d conditioned at their making", c.ReadyConditioned, stock)
	}

	if _, err := p.Take(segment.Content); err != nil {
		t.Fatalf("Take: %v", err)
	}
	if c := p.Counters(); c.TakesConditioned != 1 {
		t.Fatalf("the take was handed a spare of the allocated grade, counters %+v, want a conditioned one from the stock", c)
	}
	awaitHold(t, "the allocated spare the refill made behind the take", next)
	next.Release()
	awaitCounters(t, "the refill's spare conditioned", p, func(c segment.PoolCounters) bool { return c.ReadyConditioned == stock })
}

// TestAHeadroomRefillIsMadeConditioned takes the stock's headroom spare and
// lets the refill make its replacement with every write into the new
// segment's final name held at the seam: the settled pool holds every spare
// conditioned without that hold reached, the headroom refill's zeros written
// at its making, so a record the headroom serves never converts an unwritten
// extent once the pool settles.
func TestAHeadroomRefillIsMadeConditioned(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, p, _ := conditioningPool(t, segment.Targets{Content: 1, Headroom: 1}, segCap, 0)
	const stock = 2
	p.Start()
	if err := p.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares: %v", err)
	}
	next := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(stock+1))

	if _, err := p.Take(segment.Headroom); err != nil {
		t.Fatalf("Take(Headroom): %v", err)
	}
	if err := p.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares after the headroom take: %v", err)
	}
	if c := p.Counters(); c.ReadyConditioned != stock {
		t.Fatalf("the settled pool holds %d conditioned spares after the headroom refill, want all %d: the refill made its headroom spare allocated", c.ReadyConditioned, stock)
	}
	select {
	case <-next.Reached():
		t.Fatalf("a write reached the headroom refill's final name: it was conditioned after its making, not at it")
	default:
	}
}

// TestWriteZerosStopsBetweenChunksOnceCancelled holds the first chunk of a
// three-chunk conditioning at the seam, cancels its context while that write
// is in flight and releases it: WriteZeros answers the cancellation and makes
// no second write, so an open cancelled while it conditions a spare stops
// within one chunk.
func TestWriteZerosStopsBetweenChunksOnceCancelled(t *testing.T) {
	const chunk = 1 << 20
	seam := newSeam(t)
	name := format.SegmentName(3)
	plantSpare(t, seam, 3, 3*chunk)
	f, err := seam.Open(name)
	if err != nil {
		t.Fatalf("open the spare: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	first := seam.HoldFirst(t, kit.OpWrite, name)
	ctx, cancel := context.WithCancel(t.Context())
	res := make(chan error, 1)
	go func() { res <- segment.WriteZeros(ctx, f, 3*chunk) }()
	awaitHold(t, "the first chunk's write", first)
	cancel()
	first.Release()
	if err := <-res; !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteZeros after a cancel mid-chunk = %v, want context.Canceled", err)
	}
	if got := seam.CallsFor(kit.OpWrite, name); got != 1 {
		t.Fatalf("WriteZeros made %d writes after a cancel during its first, want only that one", got)
	}
}

// TestWaitIdleWaitsOutTheConditioningWaitSparesDoesNot adopts one allocated
// spare into a pool whose targets the adoption already meets, and holds the
// conditioner's first write into it: WaitSpares answers at once, the pool
// being at its goal, while WaitIdle, its context already done, answers the
// context's error, for the pool is still writing. Released, the conditioning
// ends and WaitIdle answers nil with the spare counted conditioned.
func TestWaitIdleWaitsOutTheConditioningWaitSparesDoesNot(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, p, _ := conditioningPool(t, segment.Targets{}, segCap, 10)
	const id = core.SegmentID(3)
	plantSpare(t, seam, id, segCap)
	if err := p.Adopt(id, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt(%d, allocated): %v", id, err)
	}
	held := seam.HoldFirst(t, kit.OpWrite, format.SegmentName(id))
	p.Start()
	awaitHold(t, "the allocated spare's first write", held)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second) // backstop only
	defer cancel()
	if err := p.WaitSpares(ctx); err != nil {
		t.Fatalf("WaitSpares with the pool at its goal: %v, want nil", err)
	}
	done, stop := context.WithCancel(t.Context())
	stop()
	if err := p.WaitIdle(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitIdle with a conditioning write held = %v, want context.Canceled: it answered while the pool still writes", err)
	}

	held.Release()
	if err := p.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle once the conditioning was released: %v, want nil", err)
	}
	if got := p.Counters().ReadyConditioned; got != 1 {
		t.Errorf("ReadyConditioned when WaitIdle answered = %d, want 1: it answered before the conditioning ended", got)
	}
}

// TestWaitIdleWaitsOutAMake holds a pool's first make at its allocate: a
// WaitIdle whose context is already done answers the context's error, for the
// make is in flight, and once the make is released WaitIdle answers nil with
// the spare ready.
func TestWaitIdleWaitsOutAMake(t *testing.T) {
	prof.Watch(t, prof.Options{})

	seam, _, _, p := poolOf(t, segment.Targets{Content: 1}, noMax, 0, nil)
	t.Cleanup(p.Stop)
	held := seam.HoldFirst(t, kit.OpAllocate, format.SpareName(1))
	p.Start()
	awaitHold(t, "the first make's allocate", held)

	done, stop := context.WithCancel(t.Context())
	stop()
	if err := p.WaitIdle(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitIdle with a make held = %v, want context.Canceled: it answered while the pool still writes", err)
	}

	held.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second) // backstop only
	defer cancel()
	if err := p.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle once the make was released: %v, want nil", err)
	}
	if got := p.Counters().Spares; got != 1 {
		t.Errorf("Spares when WaitIdle answered = %d, want 1: it answered before the make landed", got)
	}
}

// TestStopAbandonsTheConditionedMakeInFlight holds the refill's first
// conditioned make at one storage call of its fill and stops the pool: once
// the call is let go the make writes, syncs and names nothing more, and Stop
// returns with no spare made, so a stop waits for the piece under way and not
// for a whole cap of zeros to reach the device. Each case reaches one of the
// fill's halt points: the check before a chunk's write, the check after a
// piece, and the check before the next piece once a piece's sync returns.
func TestStopAbandonsTheConditionedMakeInFlight(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const pieceWrites = segment.FillPiece / segment.CondChunk // the writes of one whole piece
	for _, c := range []struct {
		name       string
		cap        int64
		hold       string // the first call of this op on the spare is held
		wantWrites int
		wantSyncs  int
	}{
		// Two chunks in one piece: the halt lands before the second chunk's
		// write.
		{"before a chunk's write", 2 * segment.CondChunk, kit.OpWrite, 1, 0},
		// One chunk, one piece: the held write is the piece's last, so only
		// the check after the piece stands between it and the make's own
		// sync.
		{"after a piece", segment.CondChunk, kit.OpWrite, 1, 0},
		// A whole piece and one chunk more: the held call is the sync after
		// the first piece, and the halt lands before the second piece.
		{"after a piece's sync", segment.FillPiece + segment.CondChunk, kit.OpSync, pieceWrites, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			const id = core.SegmentID(11) // the first id a Maker seeded with 10 draws
			seam, p, _ := conditioningPool(t, segment.Targets{Content: 1}, c.cap, id-1)
			spare := format.SpareName(id)
			held := seam.HoldFirst(t, c.hold, spare)
			p.Start()
			awaitHold(t, "the conditioned make's first "+c.hold, held)

			stopped := make(chan struct{})
			go func() {
				p.Stop()
				close(stopped)
			}()
			// WaitSpares answers ErrClosed only once Stop has marked the pool
			// stopped, which halts the fill in the same step: the call is let
			// go after the halt, never before it.
			if err := p.WaitSpares(t.Context()); !errors.Is(err, core.ErrClosed) {
				t.Fatalf("WaitSpares during Stop = %v, want core.ErrClosed", err)
			}
			held.Release()
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				t.Fatal("Stop did not return once the held call was let go")
			}

			if n := seam.CallsFor(kit.OpWrite, spare); n != c.wantWrites {
				t.Errorf("writes into the spare = %d, want %d: none after the stop", n, c.wantWrites)
			}
			if n := seam.CallsFor(kit.OpSync, spare); n != c.wantSyncs {
				t.Errorf("syncs of the spare = %d, want %d: a stopped fill is abandoned, not synced", n, c.wantSyncs)
			}
			names, err := seam.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			for _, name := range names {
				if name == spare || name == format.SegmentName(id) {
					t.Errorf("the abandoned make left %s on disk, want it unlinked", name)
				}
			}
		})
	}
}

// TestConditioningSyncsEachPiece adopts one allocated spare whose cap spans
// two whole pieces and a last one short of a piece, and lets the conditioner
// finish it: the spare is synced at each whole piece's end and once more for
// the last, never in one sync over the whole cap, so a commit on the same
// device waits behind one piece's write rather than the cap's, which on a
// slow device is the cap's whole write time.
func TestConditioningSyncsEachPiece(t *testing.T) {
	prof.Watch(t, prof.Options{})

	piece := int64(segment.ConditionPiece)
	if piece%segment.CondChunk != 0 {
		t.Fatalf("ConditionPiece %d is not a multiple of CondChunk %d: a piece no longer ends on a write's boundary", piece, segment.CondChunk)
	}
	size := 2*piece + segment.CondChunk // two whole pieces and a last one short of a piece
	seam, p, _ := conditioningPool(t, segment.Targets{}, size, 10)
	const id = core.SegmentID(3)
	plantSpare(t, seam, id, size)
	if err := p.Adopt(id, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt(%d, allocated): %v", id, err)
	}
	name := format.SegmentName(id)
	planted := seam.CallsFor(kit.OpSync, name) // the planting's own sync
	held := seam.HoldFirst(t, kit.OpSync, name)
	p.Start()
	awaitHold(t, "the first piece's sync", held)
	if got, want := int64(seam.CallsFor(kit.OpWrite, name)), piece/segment.CondChunk; got != want {
		t.Errorf("writes into the spare when its first piece synced = %d, want %d, one piece's", got, want)
	}
	if got := p.Counters().ReadyConditioned; got != 0 {
		t.Errorf("ReadyConditioned with a piece's sync in flight = %d, want 0: the spare is not whole yet", got)
	}
	// The second piece's sync, armed once the first call is already parked: a
	// call matches the holds it finds on arrival, so it does not wait on this
	// one, while the second sync — a piece's writes away — finds only this.
	second := seam.HoldFirst(t, kit.OpSync, name)
	held.Release()
	awaitHold(t, "the second piece's sync", second)
	if got, want := int64(seam.CallsFor(kit.OpWrite, name)), 2*piece/segment.CondChunk; got != want {
		t.Errorf("writes into the spare when its second piece synced = %d, want %d, two pieces'", got, want)
	}
	second.Release()

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second) // backstop only
	defer cancel()
	if err := p.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle while the spare conditions: %v, want nil", err)
	}
	if got := p.Counters().ReadyConditioned; got != 1 {
		t.Fatalf("ReadyConditioned once the conditioning ended = %d, want 1", got)
	}
	// One sync at each whole piece's end and one for the last, short piece.
	if got, want := int64(seam.CallsFor(kit.OpSync, name)-planted), (size+piece-1)/piece; got != want {
		t.Errorf("syncs of the conditioned spare = %d, want %d, one at each piece's end before the last, and the final one", got, want)
	}
}

// TestAClaimDuringAPiecesLastWriteStopsTheConditioningBeforeItsSync adopts one
// allocated spare whose cap spans two pieces and holds the first piece's last
// write while a take claims the spare: the conditioner re-reads the claim
// before the piece's sync and makes none, so the take waits for the write in
// flight and not for a sync of a spare nothing will be graded on, and the
// spare stays of the allocated grade.
func TestAClaimDuringAPiecesLastWriteStopsTheConditioningBeforeItsSync(t *testing.T) {
	piece := int64(segment.ConditionPiece)
	// The seam keeps every write the conditioning has not synced, and this
	// one is stopped before its piece's sync: its undo log holds the piece
	// written and the bytes the piece covered, so twice one piece on top of
	// what a test otherwise costs.
	prof.Watch(t, prof.Options{HeapSlack: uint64(2*piece) + 16<<20})

	size := 2 * piece
	seam, p, _ := conditioningPool(t, segment.Targets{}, size, 10)
	const id = core.SegmentID(3)
	plantSpare(t, seam, id, size)
	if err := p.Adopt(id, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt(%d, allocated): %v", id, err)
	}
	name := format.SegmentName(id)
	planted := seam.CallsFor(kit.OpSync, name) // the planting's own sync

	// Each of the first piece's writes is held in its turn, a hold armed
	// before the one before it is let go, so the last of them is the write in
	// flight when the take claims the spare.
	held := seam.HoldFirst(t, kit.OpWrite, name)
	p.Start()
	awaitHold(t, "the first piece's first write", held)
	for i := int64(1); i < piece/segment.CondChunk; i++ {
		next := seam.HoldFirst(t, kit.OpWrite, name)
		held.Release()
		awaitHold(t, "the first piece's next write", next)
		held = next
	}

	res := make(chan core.SegmentID, 1)
	go func() {
		got, err := p.Take(segment.Content)
		if err != nil {
			t.Errorf("Take with the spare under conditioning: %v", err)
		}
		res <- got
	}()
	awaitCounters(t, "the take's claim", p, func(c segment.PoolCounters) bool { return c.TakesAllocated == 1 })
	held.Release()
	if got := <-res; got != id {
		t.Fatalf("the take = %d, want the spare under conditioning %d", got, id)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second) // backstop only
	defer cancel()
	if err := p.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after the take: %v, want nil", err)
	}
	if got := seam.CallsFor(kit.OpSync, name) - planted; got != 0 {
		t.Errorf("syncs of the claimed spare = %d, want 0: the piece's sync is skipped once a take holds the spare", got)
	}
	if got := p.Counters().ReadyConditioned; got != 0 {
		t.Errorf("ReadyConditioned after the claimed spare's conditioning = %d, want 0: the spare was not graded", got)
	}
}

// TestConditioningSyncsACapThatEndsOnAPieceOncePerPiece adopts one allocated
// spare whose cap is a whole number of pieces, as the format's is, and lets
// the conditioner finish it: the loop leaves the sync at the cap's end to the
// final one, so the spare is synced once at each piece's end before the last
// and once more for the last, and never a second time at its end.
func TestConditioningSyncsACapThatEndsOnAPieceOncePerPiece(t *testing.T) {
	prof.Watch(t, prof.Options{})

	piece := int64(segment.ConditionPiece)
	const pieces = 2
	if core.SegmentCap%segment.ConditionPiece != 0 {
		t.Fatalf("the format's cap %d is not a whole number of pieces of %d: a spare no longer ends on a piece's boundary", core.SegmentCap, segment.ConditionPiece)
	}
	size := pieces * piece
	seam, p, _ := conditioningPool(t, segment.Targets{}, size, 10)
	const id = core.SegmentID(3)
	plantSpare(t, seam, id, size)
	if err := p.Adopt(id, segment.Content, segment.Allocated); err != nil {
		t.Fatalf("Adopt(%d, allocated): %v", id, err)
	}
	name := format.SegmentName(id)
	planted := seam.CallsFor(kit.OpSync, name) // the planting's own sync
	p.Start()

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second) // backstop only
	defer cancel()
	if err := p.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle while the spare conditions: %v, want nil", err)
	}
	if got := p.Counters().ReadyConditioned; got != 1 {
		t.Fatalf("ReadyConditioned once the conditioning ended = %d, want 1", got)
	}
	if got, want := int64(seam.CallsFor(kit.OpSync, name)-planted), int64(pieces); got != want {
		t.Errorf("syncs of the conditioned spare = %d, want %d, one per piece: a cap that ends on a piece's boundary is not synced there", got, want)
	}
}
