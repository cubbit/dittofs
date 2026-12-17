package journal_test

import (
	"context"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// A removal or clone call through a context carrying suspended times records
// the mask on its record, yields it in Since and keeps it across a crash.
func TestRemovalAndCloneRecordsCarryTheSuspendedMask(t *testing.T) {
	mask := journal.TimeModify
	for _, c := range []struct {
		name string
		op   func(t *testing.T, h *journal.Handle, id journal.FileID)
		kind journal.ChangeKind
	}{
		{
			name: "truncate",
			op: func(t *testing.T, h *journal.Handle, id journal.FileID) {
				if _, err := h.Truncate(journal.WithSuspended(context.Background(), mask), id, 4); err != nil {
					t.Fatalf("Truncate: %v", err)
				}
			},
			kind: journal.ChangeTruncate,
		},
		{
			name: "deallocate",
			op: func(t *testing.T, h *journal.Handle, id journal.FileID) {
				if _, err := h.Deallocate(journal.WithSuspended(context.Background(), mask), id, journal.Extent{Off: 0, Len: 4}); err != nil {
					t.Fatalf("Deallocate: %v", err)
				}
			},
			kind: journal.ChangeDeallocate,
		},
		{
			name: "delete",
			op: func(t *testing.T, h *journal.Handle, id journal.FileID) {
				if _, err := h.Delete(journal.WithSuspended(context.Background(), mask), id); err != nil {
					t.Fatalf("Delete: %v", err)
				}
			},
			kind: journal.ChangeDelete,
		},
		{
			name: "clone target",
			op: func(t *testing.T, h *journal.Handle, id journal.FileID) {
				if _, err := h.CloneTarget(journal.WithSuspended(context.Background(), mask), id,
					journal.CloneSpec{SrcShare: journal.ShareID{1}, Src: journaltest.File(1), Len: 4, AsOf: journal.Version{Counter: 1}}); err != nil {
					t.Fatalf("CloneTarget: %v", err)
				}
			},
			kind: journal.ChangeCloneTarget,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := journaltest.NewWithOptions(t, nil, journal.WithFormatVersion(journal.FormatVersion))
			id := journaltest.File(0)
			c.op(t, f.Share(0), id)
			check := func(t *testing.T, h *journal.Handle) {
				t.Helper()
				var got []journal.Change
				for ch, err := range h.Since(context.Background(), id, journal.Version{}) {
					if err != nil {
						t.Fatalf("Since: %v", err)
					}
					if ch.Kind == c.kind {
						got = append(got, ch)
					}
				}
				if len(got) != 1 || got[0].Suspend != mask {
					t.Errorf("%s change = %+v, want one change kind %d with mask %#x", c.name, slices.Clone(got), c.kind, mask)
				}
			}
			check(t, f.Share(0))
			f.Crash()
			check(t, f.Share(0))
		})
	}
}

// A removal record with a mask survives a segment sealed and read back by its
// catalog, not only one recovered by scanning.
func TestASealedSegmentCatalogCarriesTheSuspendedMask(t *testing.T) {
	const segCap = 8 << 10
	f := journaltest.NewWithSegmentCapOptions(t, segCap, nil, journal.WithFormatVersion(journal.FormatVersion))
	h := f.Share(0)
	id := journaltest.File(0)
	mask := journal.TimeModify
	f.WaitSpares()
	if _, err := h.Truncate(journal.WithSuspended(t.Context(), mask), id, 4); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if _, err := h.WriteAt(t.Context(), id, 0, make([]byte, segCap+1024), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	f.WaitSeals()
	f.Reopen()

	if got := f.J.Stats().Recovery.CatalogSegments; got == 0 {
		t.Fatal("the reopened journal read no segment by its catalog")
	}
	var got []journal.Change
	for ch, err := range f.Share(0).Since(t.Context(), id, journal.Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		if ch.Kind == journal.ChangeTruncate {
			got = append(got, ch)
		}
	}
	if len(got) != 1 || got[0].Suspend != mask {
		t.Errorf("truncate markers after the catalog read = %+v, want one with mask %#x", got, mask)
	}
}

// Bits outside the times defined for a suspended mask are ignored, so a
// context carrying them records and replays only the defined times.
func TestUnknownSuspendedBitsAreIgnored(t *testing.T) {
	f := journaltest.NewWithOptions(t, nil, journal.WithFormatVersion(journal.FormatVersion))
	id := journaltest.File(0)
	if _, err := f.Share(0).Truncate(journal.WithSuspended(t.Context(), journal.TimeMask(0xff)), id, 4); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	want := journal.TimeModify | journal.TimeAccess
	_, b := firstSegment(t, f)
	if got := recordHeaderAt(t, b, format.KindTruncate)[5]; got != uint8(want) {
		t.Errorf("truncate record suspended-times mask = %#x, want %#x", got, want)
	}
	check := func(t *testing.T, h *journal.Handle) {
		t.Helper()
		var got []journal.Change
		for ch, err := range h.Since(t.Context(), id, journal.Version{}) {
			if err != nil {
				t.Fatalf("Since: %v", err)
			}
			if ch.Kind == journal.ChangeTruncate {
				got = append(got, ch)
			}
		}
		if len(got) != 1 || got[0].Suspend != want {
			t.Errorf("truncate markers = %+v, want one with mask %#x", got, want)
		}
	}
	check(t, f.Share(0))
	f.Crash()
	check(t, f.Share(0))
}

// A call whose context carries no mask records zero, so Since yields zero for
// it.
func TestARemovalWithoutASuspendedMaskRecordsZero(t *testing.T) {
	f := journaltest.New(t)
	id := journaltest.File(0)
	if _, err := f.Share(0).Truncate(context.Background(), id, 4); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	for ch, err := range f.Share(0).Since(context.Background(), id, journal.Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		if ch.Kind == journal.ChangeTruncate && ch.Suspend != 0 {
			t.Errorf("truncate marker mask = %#x, want 0", ch.Suspend)
		}
	}
}
