//go:build journal_conformance

package conformance

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The snapshot hold rows of RFC 1 §3.11: what a hold mark keeps, how an
// offer carries it, what ends it, the stamp an offer carries per extent,
// and the stranded tag's refusals (RFC 1 §3).

// hold raises one hold mark of cut on file id at version v through h.
func hold(t *testing.T, h *journal.Handle, cut journal.SnapshotCut, id journal.FileID, v journal.Version) {
	t.Helper()

	if err := h.Hold(t.Context(), journal.ShareID{}, cut, map[journal.FileID]journal.Version{id: v}); err != nil {
		t.Fatalf("hold cut %d of %v at %v: %v", cut, id, v, err)
	}
}

// unhold releases cut through h.
func unhold(t *testing.T, h *journal.Handle, cut journal.SnapshotCut) {
	t.Helper()

	if err := h.Unhold(t.Context(), journal.ShareID{}, cut); err != nil {
		t.Fatalf("unhold cut %d: %v", cut, err)
	}
}

// retainedAt reports whether file id's index retains content of version v.
func retainedAt(t *testing.T, f *journaltest.Fixture, id journal.FileID, v journal.Version) bool {
	t.Helper()

	for _, e := range entries(t, f, id) {
		if e.Kind == journal.EntryRetained && e.Version == v {
			return true
		}
	}
	return false
}

// offerOnce offloads id through v and answers the offer, reporting what pick
// returns from it.
func offerOnce(t *testing.T, h *journal.Handle, id journal.FileID, through journal.Version, pick func(journal.Offer) []journal.Extent) journal.Offer {
	t.Helper()

	var got journal.Offer
	offload(t, h, id, through, journaltest.FixtureMaxBytes, 0, func(o journal.Offer, report func([]journal.Extent) error) error {
		got = o
		if put := pick(o); len(put) > 0 {
			if err := report(put); err != nil {
				return called("report", err)
			}
		}
		return nil
	})
	return got
}

// TestRFC1A_OverwriteUnderACut checks a hold over an overwrite: the held
// version outlives its superseder's sync, the newer version is offered
// first over the bytes both share — its report marks the newer alone, the
// held version still offered after it — then the held version is offered in
// Superseded with the cut its stamp recorded, and its report ends the hold
// for it.
func TestRFC1A_OverwriteUnderACut(t *testing.T) {
	f := journaltest.New(t)
	const n = 64 << 10
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		existence(t, h, id, v1, journal.SnapshotCut(10+k))
		cut := journal.SnapshotCut(k + 1)
		hold(t, h, cut, id, v1)
		v2 := write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the held version %v left the index at its superseder's sync", k, v1)
		}

		o := offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Dirty) })
		if len(o.Dirty) == 0 || o.Dirty[0].Version != v2 || len(o.Superseded) != 0 {
			t.Fatalf("share %d: the first offer = dirty %+v superseded %+v, want v2 alone over the shared bytes", k, o.Dirty, o.Superseded)
		}
		o = offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Superseded) != 1 || o.Superseded[0].Version != v1 || o.Superseded[0].Extent != (journal.Extent{Off: 0, Len: n}) {
			t.Fatalf("share %d: the offer after v2's report carries superseded %+v, want v1 [0,%d) — v2's report must not mark it", k, o.Superseded, n)
		}
		if se := o.Superseded[0]; !se.Stamped || se.Cut != journal.SnapshotCut(10+k) {
			t.Fatalf("share %d: the superseded v1 carries cut %d stamped %v, want the stamp's cut %d", k, se.Cut, se.Stamped, 10+k)
		}

		offerOnce(t, h, id, v2, func(o journal.Offer) []journal.Extent { return extentsOf(o.Superseded) })
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after its offload was reported under the cut", k)
		}
		unhold(t, h, cut)
	}
}

// TestRFC1A_StampSurvivesACrash checks that an offer carries the cut a stamp
// recorded, and that a stamp made durable by the file's next Sync carries it
// after a crash too.
func TestRFC1A_StampSurvivesACrash(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v := write(t, h, id, 0, distinct(k, 4096))
		existence(t, h, id, v, journal.SnapshotCut(30+k))
		syncFile(t, h, id)

		f.Crash()
		h = f.Share(k)
		o := offerOnce(t, h, id, v, func(o journal.Offer) []journal.Extent { return nil })
		if len(o.Dirty) != 1 || !o.Dirty[0].Stamped || o.Dirty[0].Cut != journal.SnapshotCut(30+k) {
			t.Fatalf("share %d: after the crash the offer carries %+v, want v stamped with cut %d", k, o.Dirty, 30+k)
		}
	}
}

// TestRFC1A_UnholdKeepsWhatAnotherCutCovers checks the unhold's rule: content
// two live cuts cover stays through the first cut's unhold, is counted by
// Held, and becomes reclaimable — leaving the index — at the second's.
func TestRFC1A_UnholdKeepsWhatAnotherCutCovers(t *testing.T) {
	f := journaltest.New(t)
	const n = 4096
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, n))
		syncFile(t, h, id)
		hold(t, h, 1, id, v1)
		hold(t, h, 2, id, v1)
		write(t, h, id, 0, distinct(20+k, n))
		syncFile(t, h, id)
		if got := h.Held(journal.ShareID{}); got < n {
			t.Fatalf("share %d: Held = %d under two cuts, want at least the held version's %d bytes", k, got, n)
		}

		unhold(t, h, 1)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 left at cut 1's unhold though cut 2 still covers it", k)
		}
		unhold(t, h, 2)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: v1 is still retained after the last cut covering it was unheld", k)
		}
		if got := h.Held(journal.ShareID{}); got != 0 {
			t.Fatalf("share %d: Held = %d after every cut was unheld, want 0", k, got)
		}
	}
}

// TestRFC1A_HoldSurvivesACrash checks that a hold is durable when Hold
// returns: after a crash the reopened journal keeps the held version past
// its superseder's sync, and an unhold through the reopened handle ends it.
func TestRFC1A_HoldSurvivesACrash(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		v1 := write(t, h, id, 0, distinct(k, 4096))
		syncFile(t, h, id)
		hold(t, h, 5, id, v1)

		f.Crash()
		h = f.Share(k)
		write(t, h, id, 0, distinct(20+k, 4096))
		syncFile(t, h, id)
		if !retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: after the crash the held v1 left the index at its superseder's sync", k)
		}
		unhold(t, h, 5)
		if retainedAt(t, f, id, v1) {
			t.Fatalf("share %d: the unhold through the reopened handle left v1 retained", k)
		}
	}
}

// TestRFC1A_StrandedTagOffersReleasesAndMarksNothing checks RFC 1 §3's
// stranded tag: none of its extents is offered, released or marked through
// its handle, and its handle still reads them.
func TestRFC1A_StrandedTagOffersReleasesAndMarksNothing(t *testing.T) {
	f := journaltest.New(t)
	for k := range 2 {
		h, id := f.Share(k), journaltest.File(k)
		p := distinct(k, 4096)
		v := write(t, h, id, 0, p)
		syncFile(t, h, id)
		if err := f.J.Strand(journaltest.Tag(k)); err != nil {
			t.Fatalf("share %d: Strand: %v", k, err)
		}
		e := []journal.Extent{{Off: 0, Len: 4096}}
		if err := offloadErr(t, h, id, v, 0, 0, func(journal.Offer, func([]journal.Extent) error) error {
			t.Fatalf("share %d: the stranded tag's offer reached its callback", k)
			return nil
		}); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: Offload through a stranded tag = %v, want ErrStranded", k, err)
		}
		if err := h.MarkOffloaded(t.Context(), id, e, v, v); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: MarkOffloaded through a stranded tag = %v, want ErrStranded", k, err)
		}
		if err := h.Release(t.Context(), id, e); !errors.Is(err, journal.ErrStranded) {
			t.Fatalf("share %d: Release through a stranded tag = %v, want ErrStranded", k, err)
		}
		if got, missing := readBack(t, h, id, 0, 4096); len(missing) != 0 || string(got) != string(p) {
			t.Fatalf("share %d: the stranded tag's own handle reads missing %+v or other bytes", k, missing)
		}
	}
}
