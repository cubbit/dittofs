package datapath

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// A retirement waits for a claim only when the claim ends: the one a corrupt
// record's copy keeps while the copy itself no longer reads never does, so the
// call answers that the segment still stands rather than waiting on it,
// whether the hold has the claim before the call looks or takes it, after
// another holder's silent release, once the call is parked.
func TestRetireAckedAnswersBesideACopyHoldThatNeverEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		// parkFirst parks the call on another holder's claim before the hold
		// exists; owed has the hold ask while that claim still stands.
		parkFirst, owed bool
	}{
		{"held before the call", false, false},
		{"claimed once the call is parked", true, false},
		{"owed, then claimed once the call is parked", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := kit.NewStopwatchClock()
			c, seam := newTestCore(t, func(o *coreOptions) {
				o.clock = clk
				o.targets = segment.Targets{Content: 2 * testStreams, Headroom: 2, Reserve: 2}
			})
			s := mustShare(t, c, 1)
			ctx := context.Background()
			f := testFile(1)
			orig, cp := writeWithCopy(t, c, seam, s, f, pattern(4<<10, 11))
			seg := cp.Segment
			// A second file's write holds the copy's segment beside the copy.
			g := sameStreamFile(c, f)
			if _, err := c.WriteAt(ctx, s, g, 0, pattern(4<<10, 3), 1); err != nil {
				t.Fatalf("WriteAt of the second file: %v", err)
			}
			if _, err := c.Streams().For(f).Seal(false); err != nil {
				t.Fatalf("Seal: %v", err)
			}
			syncFiles(t, c, f)
			syncFiles(t, c, g)
			if got := recordOf(t, c, g, 0).Record.Segment; got != seg {
				t.Fatalf("the second file's record is in segment %d, want the copy's %d", got, seg)
			}

			// The copy goes bad after the read served it and before its first
			// re-append reads it, so every re-append fails and the hold stays.
			served, bad := make(chan struct{}), make(chan struct{})
			var once, serveOnce sync.Once
			serve := func() { serveOnce.Do(func() { close(served) }) }
			t.Cleanup(serve) // a failed read still frees the worker before the core closes
			c.SetBeforeReappendAppend(func(core.ShareTag) {
				once.Do(func() {
					<-served
					flip(t, seam, seg, cp.Off+format.RecordHeaderSize+8+100)
					close(bad)
				})
			})
			parked := make(chan struct{})
			var parkOnce sync.Once
			c.SetAckParked(func(core.SegmentID) { parkOnce.Do(func() { close(parked) }) })
			flip(t, seam, orig.Record.Segment, payloadStart(orig.Record)+100)

			bounded, cancel := context.WithTimeout(ctx, 10*time.Second) // backstop only
			defer cancel()
			acked := make(chan error, 1)
			call := func() { acked <- c.retireAcked(bounded, seg) }
			readFromCopy := func() {
				t.Helper()
				if _, missing, _, _, err := c.ReadAt(ctx, s, f, 0, sentinels(4<<10)); err != nil || len(missing) != 0 {
					t.Fatalf("ReadAt served from the copy = missing %v, err %v, want the whole range", missing, err)
				}
				serve()
			}

			if tc.parkFirst {
				if !c.set.Claim(seg) {
					t.Fatalf("Claim(%d) = false, want the segment claimed by another path", seg)
				}
				go call()
				select {
				case <-parked:
				case err := <-acked:
					t.Fatalf("retireAcked = %v beside another path's claim, want it parked", err)
				}
				if tc.owed {
					readFromCopy()
				}
				// The other holder's release reports nothing, as the
				// retirement worker's plain requeue.
				c.set.Release(seg)
			}
			if !tc.owed {
				readFromCopy()
			}
			// The worker retries an owed claim on its tick, which only the
			// clock's advance reaches. It arms the tick again until the claim
			// lands, so an advance that comes before the tick is armed is
			// made up by the next.
			for deadline, tried := time.Now().Add(time.Minute), false; !tried; {
				select {
				case <-bad:
					tried = true
				case <-time.After(time.Millisecond):
					clk.Advance(core.SyncBound)
				}
				if !tried && time.Now().After(deadline) { // backstop only
					t.Fatal("the held copy was never re-appended")
				}
			}
			if !c.dur.HoldsCopy(seg) {
				t.Fatalf("HoldsCopy(%d) = false, want the hold of a copy that no longer reads to stand", seg)
			}
			if !tc.parkFirst {
				go call()
			}
			if err := <-acked; err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("retireAcked beside the hold = %v, want an error that the segment still stands, before the backstop", err)
			}
		})
	}
}
