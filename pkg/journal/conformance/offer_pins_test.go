//go:build journal_conformance

package conformance

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestOffload_PerOfferPinBound checks that one offer pins at most the
// per-offer bound of segments and offers the rest in later calls: a file
// whose dirty extents each sit alone in a segment is offered 64 extents at a
// time, and the pin gauge is the bound while the callback runs and zero once
// it returns.
func TestOffload_PerOfferPinBound(t *testing.T) {
	const extents, size = journaltest.OfferPins + 6, 4 << 10
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = size })
	h, id := f.Share(0), journaltest.File(0)

	through := write(t, h, id, 0, pattern("first", size))
	sealNow(t, f, segmentOf(t, f, id, 0))
	for i := int64(1); i < extents; i++ {
		through = write(t, h, id, i<<20, pattern(fmt.Sprint("extent", i), size))
		sealNow(t, f, segmentOf(t, f, id, i<<20))
	}

	peak := pinPeak(t, f)
	var took []int
	for pass := 0; len(took) == 0 || took[len(took)-1] != 0; pass++ {
		if pass > 2 {
			t.Fatalf("the file was still offered after %d passes", pass)
		}
		var dirty []journal.OfferedExtent
		var pinned int
		offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, report func([]journal.Extent) error) error {
			dirty = o.Dirty
			pinned = f.J.Stats().PinnedSegments
			return report(extentsOf(o.Dirty))
		})
		took = append(took, len(dirty))
		want := journaltest.OfferPins
		if pass > 0 {
			want = extents - journaltest.OfferPins*pass
		}
		want = max(want, 0)
		if len(dirty) != want {
			t.Fatalf("pass %d offered %d extents, want %d: one offer pins at most %d segments", pass, len(dirty), want, journaltest.OfferPins)
		}
		if pinned > journaltest.OfferPins {
			t.Fatalf("pass %d pinned %d segments inside the callback, past the bound of %d", pass, pinned, journaltest.OfferPins)
		}
		if got := f.J.Stats().PinnedSegments; got != 0 {
			t.Fatalf("pass %d left PinnedSegments = %d, want 0 once the callback returned", pass, got)
		}
	}
	if got := peak(); got > journaltest.OfferPins {
		t.Fatalf("PinnedSegments reached %d over one offer, past the bound of %d", got, journaltest.OfferPins)
	}
}

// TestOffload_PinsBoundedAcrossOffers checks that running offers pin no more
// segments together than the journal-wide bound plus one per offer, each
// still taking its first extent, and that the gauge falls back to zero when
// they end.
func TestOffload_PinsBoundedAcrossOffers(t *testing.T) {
	const offers, perFile, size = 8, 40, 4 << 10
	if journaltest.JournalPins+offers >= offers*min(journaltest.OfferPins, perFile) {
		t.Fatalf("%d offers capped at %d segments each cannot pin past the journal-wide bound of %d plus one each: the check cannot fail", offers, min(journaltest.OfferPins, perFile), journaltest.JournalPins)
	}
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = size })

	hs := make([]*journal.Handle, offers)
	throughs := make([]journal.Version, offers)
	for i := int64(0); i < perFile; i++ {
		for k := range offers {
			hs[k] = f.Share(k % 2)
			id := journaltest.File(k)
			throughs[k] = write(t, hs[k], id, i<<20, pattern(fmt.Sprint("pin", k, i), size))
			sealNow(t, f, segmentOf(t, f, id, i<<20))
		}
	}

	st := newStall(t)
	took := make([]int, offers)
	done := make(chan error, offers)
	for k := range offers {
		go func() {
			done <- hs[k].Offload(t.Context(), journaltest.File(k), throughs[k], 1<<30, 0,
				func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
					took[k] = len(o.Dirty)
					st.park()
					return nil
				})
		}()
	}
	waitParked(t, f, st, offers, done)

	bound := journaltest.JournalPins + offers
	if got := f.J.Stats().PinnedSegments; got < offers || got > bound {
		t.Fatalf("PinnedSegments = %d with %d offers parked, want at least one each and at most %d", got, offers, bound)
	}
	for k, n := range took {
		if n == 0 {
			t.Fatalf("offer %d offered nothing while its file's dirty extents remained", k)
		}
	}
	st.letGo()
	joinOffers(t, f, done, offers)
	if got := f.J.Stats().PinnedSegments; got != 0 {
		t.Fatalf("PinnedSegments = %d once every offer returned, want 0", got)
	}
}

// TestOffload_NoPinOnSegmentUnderRepack checks that an offer made while a
// repack pass has selected a segment takes nothing from it — the extent
// stays dirty for the call after the pass repointed it — and that the pass
// is not held up by a running offer.
func TestOffload_NoPinOnSegmentUnderRepack(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	dead, live := journal.Extent{Off: 0, Len: 8 << 10}, journal.Extent{Off: 8 << 10, Len: 8 << 10}

	// One segment holds a write superseded after it synced (dead bytes a
	// repack can reclaim) and a dirty extent an offer through its version
	// carries.
	write(t, h, id, dead.Off, pattern("dead", int(dead.Len)))
	through := write(t, h, id, live.Off, pattern("live", int(live.Len)))
	seg := segmentOf(t, f, id, live.Off)
	write(t, h, id, dead.Off, pattern("newer", int(dead.Len)))
	syncFile(t, h, id)
	sealNow(t, f, seg)

	first := f.Seam.Hold(t, kit.OpWrite, "*.seg")
	repacked := make(chan error, 1)
	go func() {
		_, err := f.J.Repack(t.Context(), 2*journaltest.FixtureSegmentCap, journal.RepackScope{Segments: []journal.SegmentID{seg}})
		repacked <- err
	}()
	select {
	case <-first.Reached():
	case err := <-repacked:
		stub(t, "Repack", err)
		t.Fatalf("the repack of segment %d returned (%v) without copying anything", seg, err)
	}

	// The pass has selected the segment: the offer must not take its extent,
	// and must return rather than wait the pass out.
	done := make(chan error, 1)
	var took []journal.Extent
	go func() {
		done <- h.Offload(t.Context(), id, through, 1<<30, 0, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
			took = extentsOf(o.Dirty)
			return nil
		})
	}()
	select {
	case err := <-done:
		stub(t, "Offload", err)
		if err != nil {
			t.Fatalf("the offer beside the repack: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("an offer beside a repack pass parked on segment %d did not return", seg)
	}
	if len(took) != 0 {
		t.Fatalf("the offer carried %+v from segment %d, which a repack pass has selected", took, seg)
	}

	first.Release()
	select {
	case err := <-repacked:
		stub(t, "Repack", err)
		if err != nil {
			t.Fatalf("repack: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the repack did not finish once the offer had taken nothing from its segment")
	}

	// The extent is offered from the copy the pass made and repointed.
	var offered []journal.OfferedExtent
	var got []byte
	offload(t, h, id, through, 1<<30, 0, func(o journal.Offer, _ func([]journal.Extent) error) error {
		offered = o.Dirty
		if len(o.Dirty) > 0 {
			got = make([]byte, o.Dirty[0].Extent.Len)
			if _, err := o.Offered.ReadAt(got, o.Dirty[0].Extent.Off); err != nil {
				return called("Offered.ReadAt", err)
			}
		}
		return nil
	})
	if covered(extentsOf(offered), live) != live.Len {
		t.Fatalf("the offer after the repack carried %+v, want the whole extent %+v", offered, live)
	}
	if want := pattern("live", int(live.Len)); !bytes.Equal(got, want) {
		t.Fatalf("the offer after the repack served %q for the moved extent, want the bytes it held", got)
	}
	if got := f.J.Stats().PinnedSegments; got != 0 {
		t.Fatalf("PinnedSegments = %d after the offers returned, want 0", got)
	}
}

// TestOffload_WidenedNeighbourIsPinnedAndSurvivesRepack checks that a
// widened neighbour's segment is pinned like a dirty one's — counted by
// PinnedSegments and untouched by a repack that runs beside the parked
// offer, which still serves the neighbour's bytes — and that the pins fall
// when the callback returns.
func TestOffload_WidenedNeighbourIsPinnedAndSurvivesRepack(t *testing.T) {
	f := journaltest.NewWith(t, func(s *journal.Settings) { s.IdleSealBytes = 4 << 10 })
	h, id := f.Share(0), journaltest.File(0)
	const size = 8 << 10
	d, n, junk := ext(8<<10, size), ext(0, size), ext(24<<10, 4<<10)

	// The dirty extent, alone in a sealed segment of its own.
	through := write(t, h, id, d.Off, pattern("dirty", int(d.Len)))
	dSeg := segmentOf(t, f, id, d.Off)
	sealNow(t, f, dSeg)

	// The neighbour: offloaded content filled into the hole before it, in a
	// second segment beside a record of its own that dies before the offer —
	// a newer write superseded it and a sync buried it — so the segment holds
	// live offloaded bytes beside bytes a repack could reclaim, and only the
	// offer's pin keeps those bytes frozen where they are.
	fill(t, h, id, n.Off, pattern("neighbour", int(n.Len)), through)
	nSeg := segmentOf(t, f, id, n.Off)
	if nSeg == dSeg {
		t.Fatalf("the neighbour's fill landed in segment %d, the dirty extent's own, want a segment of its own", nSeg)
	}
	write(t, h, id, junk.Off, pattern("junk", int(junk.Len)))
	write(t, h, id, junk.Off, pattern("junk2", int(junk.Len)))
	syncFiles(t, h, id)
	sealNow(t, f, nSeg)

	st := newStall(t)
	done := make(chan error, 1)
	var pinned int
	go func() {
		done <- h.Offload(t.Context(), id, through, 1<<30, size, func(_ context.Context, o journal.Offer, _ func([]journal.Extent) error) error {
			want := []journal.Held{{Extent: n, Version: through}}
			if !slices.EqualFunc(o.Neighbours, want, func(a, b journal.Held) bool { return a.Extent == b.Extent && a.Version == b.Version }) {
				return fmt.Errorf("the widened offer carried neighbours %+v, want %+v", o.Neighbours, want)
			}
			buf := make([]byte, n.Len)
			if _, err := o.Offered.ReadAt(buf, n.Off); err != nil {
				return fmt.Errorf("Offered.ReadAt of the neighbour: %v", err)
			}
			if want := pattern("neighbour", int(n.Len)); !bytes.Equal(buf, want) {
				return fmt.Errorf("the offer served %q for the neighbour, want its bytes", buf)
			}
			pinned = f.J.Stats().PinnedSegments
			st.park()
			return nil
		})
	}()
	waitParked(t, f, st, 1, done)

	if pinned != 2 {
		t.Fatalf("PinnedSegments = %d with the offer and its widening parked, want 2: a neighbour's segment pins like a dirty one's", pinned)
	}

	// The repack that runs beside the parked offer takes no claim on either
	// pinned segment: nothing of them moves, and their records stay frozen
	// where they are.
	_, err := f.J.Repack(t.Context(), 2*journaltest.FixtureSegmentCap, journal.RepackScope{Segments: []journal.SegmentID{dSeg, nSeg}})
	st.wantParked(t, "a repack beside the parked offer")
	if err != nil {
		t.Fatalf("repack beside the parked offer: %v", err)
	}
	if _, ok := segmentInfo(f, nSeg); !ok {
		t.Fatalf("segment %d, holding the offered neighbour, was retired under the parked offer", nSeg)
	}
	if _, ok := segmentInfo(f, dSeg); !ok {
		t.Fatalf("segment %d, holding the offered dirty extent, was retired under the parked offer", dSeg)
	}

	st.letGo()
	joinOffers(t, f, done, 1)
	if got := f.J.Stats().PinnedSegments; got != 0 {
		t.Fatalf("PinnedSegments = %d once the callback returned, want 0", got)
	}
}
