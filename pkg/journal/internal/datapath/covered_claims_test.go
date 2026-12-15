package datapath

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestWriteAt_ADisplacedCoveredWritesTailDoesNotSpendALaterClaim pins that a
// covered write displaced into a second piece holds the room that piece will
// consume before a later covered take claims the stream: the later write is
// granted with a spare for its own displaced tail while one is ready, and
// refused at its take, with nothing landed, on a pool that cannot serve one.
// It must never be granted the tail's room and then meet the spare refusal
// mid-flight, past the first piece it landed.
func TestWriteAt_ADisplacedCoveredWritesTailDoesNotSpendALaterClaim(t *testing.T) {
	for _, tc := range []struct {
		name        string
		drainBefore bool
		wantGranted bool
	}{
		{name: "a spare held against the tail lets the later write land whole", drainBefore: false, wantGranted: true},
		{name: "a drained pool refuses the later write at its take", drainBefore: true, wantGranted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stage atomic.Int32
			p1, p3, p5 := make(chan struct{}), make(chan struct{}), make(chan struct{})
			g1, g3, g5 := make(chan struct{}), make(chan struct{}), make(chan struct{})
			c, seam := newTestCore(t, func(o *coreOptions) {
				o.beforeAppend = func() {
					if stage.CompareAndSwap(1, 2) {
						close(p1)
						<-g1
					} else if stage.CompareAndSwap(5, 6) {
						close(p5)
						<-g5
					}
				}
				o.afterAppend = func() {
					if stage.CompareAndSwap(3, 4) {
						close(p3)
						<-g3
					}
				}
			})
			let1, let3, let5 := releaser(t, g1), releaser(t, g3), releaser(t, g5)
			s := mustShare(t, c, 1)
			warm, v1, ts, x, c4 := testFile(1), testFile(3), testFile(5), testFile(7), testFile(9)
			for _, f := range []core.FileID{v1, ts, x, c4} {
				if streamOf(c, f) != streamOf(c, warm) {
					t.Fatal("files must share one stream")
				}
			}
			ctx := context.Background()
			awaitSettledSpares(t, c, 2*testStreams+testOpeningSpares)
			if _, err := c.WriteAt(ctx, s, warm, 0, make([]byte, 8), 1); err != nil {
				t.Fatal(err)
			}
			awaitSettledSpares(t, c, 2*testStreams)
			room := c.Streams().For(warm).Room()
			if err := seam.Schedule(kit.Failing(kit.OpAllocate, "*", 0, errMakeSpares)); err != nil {
				t.Fatal(err)
			}

			// V1: covered, claims the whole room, parks before its first piece.
			v1Ask := room - 16
			claim0 := min(recordBytes(v1Ask)+format.CatalogEntrySize, room)
			stage.Store(1)
			v1Err := make(chan error, 1)
			go func() {
				_, err := c.WriteAt(ctx, s, v1, 0, make([]byte, v1Ask), 1)
				v1Err <- err
			}()
			within(t, p1, "V1 reaching its append")

			// Ts: a small roomless spare-holder; lands whole in V1's claim, releases.
			if _, err := c.WriteAt(ctx, s, ts, 0, make([]byte, 300), 1); err != nil {
				t.Fatalf("Ts: %v", err)
			}

			// V1 lands its first piece in what Ts left and parks after it.
			stage.Store(3)
			let1()
			within(t, p3, "V1 landing its first piece")
			recs := fileWrites(t, seam, v1)
			if len(recs) != 1 {
				t.Fatalf("V1 landed %d records, want its first piece alone", len(recs))
			}
			piece1 := recs[0].Header.Extent.Len
			if piece1 >= v1Ask {
				t.Fatalf("V1 landed whole (%d of %d): not displaced", piece1, v1Ask)
			}
			left := claim0 - min(recordBytes(piece1)+format.CatalogEntrySize, claim0)

			// X: rolls the full segment onto its own spare, lands, releases.
			seg1 := recs[0].Header.Segment
			if _, err := c.WriteAt(ctx, s, x, 0, make([]byte, 64), 1); err != nil {
				t.Fatalf("X: %v", err)
			}
			if xr := fileWrites(t, seam, x); len(xr) != 1 || xr[0].Header.Segment == seg1 {
				t.Fatalf("X did not roll into a fresh segment: %+v", xr)
			}
			room2 := c.Streams().For(warm).Room()

			drain := func() *segment.Hold {
				n := int(c.pool.ReadyContent())
				if n == 0 {
					return nil
				}
				h, err := c.pool.Hold(n, 0)
				if err != nil {
					t.Fatalf("drain: %v", err)
				}
				t.Cleanup(h.Close)
				return h
			}
			if tc.drainBefore {
				drain()
			}

			// C4: claims the room left after V1's claim before V1's tail lands.
			c4Ask := room2 - left
			stage.Store(5)
			c4Done := make(chan error, 1)
			go func() {
				_, err := c.WriteAt(ctx, s, c4, 0, make([]byte, c4Ask), 1)
				c4Done <- err
			}()

			var (
				c4Err   error
				granted bool
			)
			select {
			case c4Err = <-c4Done:
			case <-p5:
				granted = true
				drain()
				let3()
				if err := <-v1Err; err != nil {
					t.Fatalf("V1: %v", err)
				}
				drain()
				let5()
				c4Err = <-c4Done
			case <-time.After(watchdog):
				t.Fatal("C4 neither reached its append nor returned")
			}
			if !granted {
				let3()
				if err := <-v1Err; err != nil {
					t.Fatalf("V1: %v", err)
				}
				if tc.wantGranted {
					t.Fatalf("C4 refused at its take: %v", c4Err)
				}
				if c4Err == nil {
					t.Fatal("C4 left before its append with no error")
				}
				if n := len(fileWrites(t, seam, c4)); n != 0 {
					t.Fatalf("C4 refused at its take left %d records on disk, want none", n)
				}
				return
			}
			if c4Err != nil {
				if n := len(fileWrites(t, seam, c4)); n > 0 {
					t.Fatalf("C4 was refused mid-flight past %d landed records: %v", n, c4Err)
				}
				if tc.wantGranted {
					t.Fatalf("C4 refused with nothing landed: %v", c4Err)
				}
				return
			}
			if !tc.wantGranted {
				t.Fatal("C4 was granted and wrote, want a refusal at its take")
			}
			readBack(t, c, c4, 0, c4Ask)
		})
	}
}

// TestWriteAt_ATightPoolStillProtectsACoveredClaimFromAReservationDraw pins
// that a reservation-drawn write on a pool whose free content spares cannot
// serve a borrowed protection spare still protects the covered claim it
// spends: the draw is not refused, the covered write's displaced tail lands
// on the spare lent from the reservation's hold, and the reserved write lands
// too.
func TestWriteAt_ATightPoolStillProtectsACoveredClaimFromAReservationDraw(t *testing.T) {
	var armed, claimerParked, thiefParked atomic.Bool
	claimerAt, thiefAt := make(chan struct{}), make(chan struct{})
	claimerGo, thiefGo := make(chan struct{}), make(chan struct{})
	c, seam := newTestCore(t, func(o *coreOptions) {
		o.beforeAppend = func() {
			if armed.Load() && claimerParked.CompareAndSwap(false, true) {
				close(claimerAt)
				<-claimerGo
			}
		}
		o.afterAppend = func() {
			if armed.Load() && thiefParked.CompareAndSwap(false, true) {
				close(thiefAt)
				<-thiefGo
			}
		}
	})
	letClaimer := releaser(t, claimerGo)
	letThief := releaser(t, thiefGo)
	s := mustShare(t, c, 1)
	warm, claimer, thief := testFile(1), testFile(3), testFile(5)
	for _, f := range []core.FileID{warm, claimer, thief} {
		if streamOf(c, f) != streamOf(c, warm) {
			t.Fatal("files must share one stream")
		}
	}
	ctx := context.Background()
	awaitSettledSpares(t, c, 2*testStreams+testOpeningSpares)
	if _, err := c.WriteAt(ctx, s, warm, 0, make([]byte, 8), 1); err != nil {
		t.Fatalf("the warm-up write: %v", err)
	}
	awaitSettledSpares(t, c, 2*testStreams)
	room := c.Streams().For(warm).Room()
	claimAsk := room - 512
	claim := recordBytes(claimAsk) + format.CatalogEntrySize
	thiefLeft := room - claim
	if thiefLeft <= 0 || thiefLeft >= room {
		t.Fatalf("the claimer leaves %d of room %d, want a partly covered thief", thiefLeft, room)
	}
	thiefAsk := thiefLeft + 120
	if err := seam.Schedule(kit.Failing(kit.OpAllocate, "*", 0, errMakeSpares)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	r := reserve(t, c, s, capacity.WriteCharge(thiefAsk, testSegmentCap), 1)
	t.Cleanup(r.Release)
	// Drain every free content spare: the pool can serve the draw's own hold
	// but has none left for a borrowed protection hold.
	var drained *segment.Hold
	if n := int(c.pool.ReadyContent()); n > 0 {
		drain, err := c.pool.Hold(n, 0)
		if err != nil {
			t.Fatalf("draining the free spares: %v", err)
		}
		drained = drain
		defer drained.Close()
	}
	if got := c.pool.ReadyContent(); got >= 1 {
		t.Fatalf("the fixture leaves %d free content spares for one covered claim, want a tight pool", got)
	}

	armed.Store(true)
	claimerErr := make(chan error, 1)
	go func() {
		_, err := c.WriteAt(ctx, s, claimer, 0, make([]byte, claimAsk), 1)
		claimerErr <- err
	}()
	within(t, claimerAt, "the covered write reaching its append")
	thiefErr := make(chan error, 1)
	go func() {
		_, err := c.WriteReserved(ctx, s, r, thief, 0, make([]byte, thiefAsk), 1)
		thiefErr <- err
	}()
	within(t, thiefAt, "the reserved write landing its first piece")

	letClaimer()
	if err := <-claimerErr; err != nil {
		if recs := fileWrites(t, seam, claimer); len(recs) > 0 {
			t.Fatalf("the covered write was refused mid-flight past %d landed records: %v", len(recs), err)
		}
		t.Fatalf("the covered write: %v, want nil", err)
	}
	letThief()
	if err := <-thiefErr; err != nil {
		t.Fatalf("the reserved write: %v", err)
	}
	readBack(t, c, claimer, 0, claimAsk)
	readBack(t, c, thief, 0, thiefAsk)
}
