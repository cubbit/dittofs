package datapath

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// segmentName is the file name of segment id as the format spells it, for
// arming the seam's faults on one segment alone.
func segmentName(id core.SegmentID) string { return format.SegmentName(id) }

// reportAll offers the file's dirty extents and reports every one, the
// callback of a caller that offloaded its whole offer: what this file's
// tests mark with, since the offloaded records' own path is the offer's.
func reportAll(t *testing.T, c *Core, s *Share, f core.FileID, through core.Version) {
	t.Helper()
	ctx := context.Background()
	err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: through}}, 0, 0,
		func(_ context.Context, offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
			for _, o := range offers {
				var es []core.Extent
				for _, d := range o.Dirty {
					es = append(es, d.Extent)
				}
				if err := report(o.ID, es); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		t.Fatalf("the offload marking the file: %v", err)
	}
}

// TestRelease_WaitsDurableBeforeTheEmptiedSegmentRetires drives the
// durability rule of release records on the assembled core: a release that
// empties a sealed segment arms the retirement worker — the segment must
// not leave the set until the release record making it empty is durable,
// and must leave it once it is. The worker's gate consults the location the
// release offered with, so the wait is the gate's own: no repack runs, and
// the segment's departure is what the release's offer alone caused.
func TestRelease_WaitsDurableBeforeTheEmptiedSegmentRetires(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)

	// One small write, then the stream's early seal, so the first segment
	// holds nothing but that write's record and the release of it leaves
	// the sealed segment empty — while its own release record lands in the
	// segment after, unsynced, the record the gate must wait on.
	const piece = 4 << 10
	v := mustWrite(t, c, s, f, 0, make([]byte, piece))
	seg0, _ := c.Streams().For(f).OpenSegment()
	if _, err := c.Streams().For(f).Seal(true); err != nil {
		t.Fatalf("the early seal of the first segment: %v", err)
	}
	// Filler in another file past the cap, so the stream rolls the sealed
	// segment onto a fresh one holding the filler and, later, the release
	// record.
	g := testFile(9)
	if c.Streams().IndexFor(f) != c.Streams().IndexFor(g) {
		t.Fatalf("files %v and %v sit on different streams; the filler must share the released file's", f, g)
	}
	mustWrite(t, c, s, g, 0, make([]byte, int(2*testSegmentCap)))
	reportAll(t, c, s, f, v)

	sealed := []core.SegmentID{seg0}
	if r, ok := func() (segment.Row, bool) {
		for _, r := range c.set.Snapshot() {
			if r.ID == seg0 {
				return r, true
			}
		}
		return segment.Row{}, false
	}(); !ok || r.State != segment.Sealed {
		t.Fatalf("segment %d is not sealed after the early seal", seg0)
	}
	if !c.Liveness().Held(seg0) {
		t.Fatalf("the sealed segment holds the file's un-released bytes, so the release cannot empty it")
	}

	// The release empties the sealed segment's one written piece and offers
	// the worker its causality record; the record is unsynced, so the gate
	// refuses the retirement until the sync below.
	if err := c.Release(context.Background(), s, f, []core.Extent{{Off: 0, Len: piece}}); err != nil {
		t.Fatalf("Release of the written piece: %v", err)
	}
	if c.Liveness().Held(seg0) {
		t.Fatal("the released segment still answers held after the release emptied it")
	}

	// The worker's passes, tick by tick, before and after the sync: the
	// ticks before it prove the gate holds the retirement back while the
	// release record is unsynced — the record is the causality location the
	// offer named — and the ticks after prove the same offer retires the
	// segment once the record is durable. No repack runs: the retirement is
	// the release's offer alone.
	ticks := make(chan struct{}, 64)
	c.AfterRetirementTick(func() {
		select {
		case ticks <- struct{}{}:
		default:
		}
	})
	nextTick := func(what string) {
		t.Helper()
		select {
		case <-ticks:
		case <-time.After(30 * time.Second): // backstop only: the tick comes each second
			t.Fatalf("%s: the retirement worker completed no tick", what)
		}
	}
	seenGone := func() bool {
		for _, r := range c.set.Snapshot() {
			if slices.Contains(sealed, r.ID) {
				return false
			}
		}
		return true
	}
	for range 3 {
		nextTick("the gate to refuse the retirement on the unsynced record")
		if seenGone() {
			t.Fatal("the emptied segment retired while its release record was unsynced: the causality record's durability gates the unlink")
		}
	}
	syncFiles(t, c, f)
	wait := "the emptied segments to retire once the release record is durable"
	for range 16 {
		nextTick(wait)
		if seenGone() {
			return
		}
	}
	t.Fatalf("%s within %d ticks", wait, 16)
}

// TestRelease_RefundsTheHeadroomOnARefusal checks the at-limit margin: a
// release of more pieces than the headroom holds records for is refused by
// the exhausted admission, and the headroom its first record drew comes
// back with the refusal — no partial progress of any kind, the ledger's
// included.
func TestRelease_RefundsTheHeadroomOnARefusal(t *testing.T) {
	const maxBytes = (4 + testHeadroomSpares) * testSegmentCap
	c, _ := newTestCore(t,
		capacityCoreOption(maxBytes),
		func(o *coreOptions) { o.headroomRecords = acceptanceRecords },
	)
	s := mustShare(t, c, 1)
	// The released file and its two pieces, marked below the limit where
	// the records draw nothing.
	f := testFile(1)
	const size = 4 << 10
	mustWrite(t, c, s, f, 0, make([]byte, size))
	v2 := mustWrite(t, c, s, f, size, make([]byte, size))
	reportAll(t, c, s, f, v2)

	// The warm write fills the journal, and the headroom draws only while
	// the journal is at its limit; the pool refills the spare the write
	// took on its own goroutine, so the draws below are admitted only once
	// the refill has the footprint past the maximum again. Waiting on the
	// limit itself — not a sleep — is what makes every admission draw.
	if _, err := c.WriteAt(context.Background(), s, testFile(3), 0, make([]byte, roomAfter(0)+1), 1); err != nil {
		t.Fatalf("the warm write: %v", err)
	}
	waitIn(t, 5*time.Second, "the journal to reach its limit with the pool refilled", func() bool {
		return c.set.Counters().UsedBytes+testSegmentCap > maxBytes
	})
	// Draw the headroom down until exactly one record of it is free.
	for c.headroom.Unused() > capacity.RecordCharge {
		mustAdmit(t, c, capacity.Release)
	}
	if got, want := c.headroom.Unused(), int64(capacity.RecordCharge); got != want {
		t.Fatalf("the headroom holds %d unused, want the one record %d the draw-down left", got, want)
	}
	before := c.headroom.Unused()

	// The two-piece release draws the one free record for its first and is
	// refused on its second: both draws come back with the refusal.
	err := c.Release(context.Background(), s, f, []core.Extent{{Off: 0, Len: 2 * size}})
	if err == nil {
		t.Fatal("a two-piece release against a one-record headroom succeeded")
	}
	var ns *core.NoSpaceError
	if !errors.As(err, &ns) || ns.Limit != core.LimitHeadroom {
		t.Fatalf("the release answered %v, want a NoSpaceError naming the headroom", err)
	}
	if got := c.headroom.Unused(); got != before {
		t.Fatalf("the refused release moved the headroom's free records from %d to %d; the draw its first record made is owed back with the refusal", before, got)
	}
	// Nothing was released: both pieces still read held.
	for _, e := range []core.Extent{{Off: 0, Len: size}, {Off: size, Len: size}} {
		if p, ok := c.index.Lookup(f, e.Off); !ok || p.Extent.Off > e.Off || p.Extent.Off+p.Extent.Len < e.Off+e.Len {
			t.Fatalf("piece %+v reads %+v (found %v) after the refused release: nothing was cut", e, p, ok)
		}
	}
	// The margin came back whole: the release refuses twice the same way.
	if err := c.Release(context.Background(), s, f, []core.Extent{{Off: 0, Len: 2 * size}}); err == nil {
		t.Fatal("the release after the refused one succeeded, want the headroom still holding its one record")
	}
}

// TestRelease_AppendFailureAppliesTheLandedPrefix checks the half-failed
// call: a fault that fails the second record's write leaves the first
// record on disk, and the call answers its error having cut the landed
// piece alone — memory never falls behind disk, and the caller learns
// exactly what failed.
func TestRelease_AppendFailureAppliesTheLandedPrefix(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// Two writes at two versions, so the release names two pieces that
	// cannot join: each carries its own version, and each its own release
	// record.
	const size = 4 << 10
	mustWrite(t, c, s, f, 0, make([]byte, size))
	v2 := mustWrite(t, c, s, f, size, make([]byte, size))
	reportAll(t, c, s, f, v2)
	syncFiles(t, c, f)

	// The second release record's write is the fault's own: each append is
	// one write on the segment holding them, the first append is call 1 on
	// it and the second call 2. The fault is armed on that one segment's
	// name, so no background write on any other segment — a seal marker, a
	// spare — can spend the ordinal first.
	seg, _ := c.Streams().For(f).OpenSegment()
	err := seam.Schedule(kit.FailingFrom(kit.OpWrite, segmentName(seg), 2, 1, syscall.EIO))
	if err != nil {
		t.Fatalf("schedule the write fault: %v", err)
	}

	err = c.Release(context.Background(), s, f, []core.Extent{{Off: 0, Len: 2 * size}})
	if err == nil {
		t.Fatal("the release whose second record failed returned nil")
	}

	// The landed piece is cut in memory — the only honest answer to the
	// record that is on disk — and the failed one stays held: a restart
	// applies the same, and the caller that retried the failed half found
	// the landed half already gone.
	if p, ok := c.index.Lookup(f, 0); ok {
		t.Fatalf("the landed piece still reads %+v after the failed call, want it cut", p)
	}
	if p, ok := c.index.Lookup(f, size); !ok || p.Extent.Off != size {
		t.Fatalf("the failed piece reads %+v (found %v) after the failed call, want it held", p, ok)
	}
	if got := c.ReleasedBytes(); got != size {
		t.Fatalf("ReleasedBytes = %d after the half-failed call, want the landed piece's %d alone", got, size)
	}
}
