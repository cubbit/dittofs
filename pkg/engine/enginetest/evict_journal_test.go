package enginetest

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// evictor is the handle's two eviction calls, which the fake's handle and the
// journal's share.
type evictor interface {
	Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	Unmark(ctx context.Context, id journal.FileID, extents []journal.Extent) error
}

// inspector is the two reads of the journal's Inspector that eviction takes,
// which the fake's FakeInspector answers too.
type inspector interface {
	Segments() []journal.SegmentInfo
	All() iter.Seq2[journal.FileID, []journal.IndexEntry]
}

// evictJournals are the two journals each eviction row runs over: the fake
// with its segment model on, and the journal.
var evictJournals = []struct {
	name string
	open func(t *testing.T) (engine.Journal, inspector)
}{
	{"fake", func(t *testing.T) (engine.Journal, inspector) {
		j := openedFakeWithSegments(t).(*FakeJournal)
		return j, j.Inspect()
	}},
	{"journal", func(t *testing.T) (engine.Journal, inspector) {
		j := journaltest.New(t).J
		return engine.JournalOf(j), j.Inspect()
	}},
}

// evictShare opens tag 1 on j and returns it with its eviction calls.
func evictShare(t *testing.T, j engine.Journal) (engine.Handle, evictor) {
	t.Helper()
	h, err := j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	ev, ok := h.(evictor)
	if !ok {
		t.Fatalf("the handle %T has no Release and Unmark", h)
	}
	return h, ev
}

// markOffloaded sets the offloaded bit over x of id's content at or below
// through, as an offload's report does.
func markOffloaded(t *testing.T, h engine.Handle, id journal.FileID, through journal.Version, x journal.Extent) {
	t.Helper()
	err := h.OffloadMany(t.Context(), []journal.Capture{{ID: id, Through: through}}, 0, 0,
		func(_ context.Context, _ []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			return report(id, []journal.Extent{x})
		})
	if err != nil {
		t.Fatalf("offload of %+v through %v: %v", x, through, err)
	}
}

// entriesOf is id's entries in the inspector's All.
func entriesOf(in inspector, id journal.FileID) []journal.IndexEntry {
	for got, es := range in.All() {
		if got == id {
			return es
		}
	}
	return nil
}

// segmentOf is the row of segment id in the inspector's Segments.
func segmentOf(t *testing.T, in inspector, id journal.SegmentID) journal.SegmentInfo {
	t.Helper()
	for _, s := range in.Segments() {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("Segments has no row for segment %d: %+v", id, in.Segments())
	return journal.SegmentInfo{}
}

// RFC 1 §3.5: Release is all or nothing. A call naming an offloaded extent
// and a dirty one refuses with a NotOffloadedError listing the dirty one
// alone and releases neither, so a fake that released the offloaded half
// fails here.
func TestReleaseOfADirtyExtentAgreesWithTheJournal(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, _ := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'r'})
			first := write(t, h, id, 0, "offload!")
			write(t, h, id, 8, "dirtyyyy")
			markOffloaded(t, h, id, first, journal.Extent{Off: 0, Len: 8})
			before := j.Stats().Shares[1]

			err := ev.Release(t.Context(), id, []journal.Extent{{Off: 0, Len: 8}, {Off: 8, Len: 8}})
			var no *journal.NotOffloadedError
			if !errors.As(err, &no) || no.File != id || !slices.Equal(no.Extents, []journal.Extent{{Off: 8, Len: 8}}) {
				t.Fatalf("Release of an offloaded and a dirty extent = %v, want a NotOffloadedError of %v listing [{8 8}]", err, id)
			}
			if got, err := h.Extents(id); err != nil || !slices.Equal(got, []journal.Extent{{Off: 0, Len: 8}, {Off: 8, Len: 8}}) {
				t.Errorf("Extents after the refused Release = %v, %v; want both extents still held", got, err)
			}
			if after := j.Stats().Shares[1]; after.HeldBytes != before.HeldBytes || after.UnreclaimedBytes != before.UnreclaimedBytes {
				t.Errorf("share after the refused Release: held %d, unreclaimed %d; want %d and %d, unmoved",
					after.HeldBytes, after.UnreclaimedBytes, before.HeldBytes, before.UnreclaimedBytes)
			}
		})
	}
}

// RFC 1 §3.5 and §4.4: a release frees no storage. The released bytes leave
// the share's held bytes and their segment's, and become unreclaimed; the
// journal's used bytes stay until a repack. All reports the entry gone and the
// rest with its segment and bit. A fake that freed bytes on release, which
// would let every eviction test pass without a repack, fails here.
func TestReleaseFiguresAgreeWithTheJournal(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'f'})
			first := write(t, h, id, 0, "offload!")
			second := write(t, h, id, 8, "dirtyyyy")
			markOffloaded(t, h, id, first, journal.Extent{Off: 0, Len: 8})

			es := entriesOf(in, id)
			want := []journal.IndexEntry{
				{Kind: journal.EntryHeld, Extent: journal.Extent{Off: 0, Len: 8}, Version: first, Tag: 1, Offloaded: true},
				{Kind: journal.EntryHeld, Extent: journal.Extent{Off: 8, Len: 8}, Version: second, Tag: 1},
			}
			if len(es) != len(want) {
				t.Fatalf("All's entries of the file = %+v, want %d held entries", es, len(want))
			}
			for i := range es {
				got := es[i]
				got.Location = journal.RecordRef{}
				if !reflect.DeepEqual(got, want[i]) {
					t.Errorf("All's entry %d = %+v, want %+v", i, got, want[i])
				}
			}
			seg := es[0].Location.Segment
			segBefore := segmentOf(t, in, seg)
			before := j.Stats()

			if err := ev.Release(t.Context(), id, []journal.Extent{{Off: 0, Len: 8}}); err != nil {
				t.Fatalf("Release of the offloaded extent: %v", err)
			}
			after := j.Stats()
			if got, want := after.Shares[1].HeldBytes, before.Shares[1].HeldBytes-8; got != want {
				t.Errorf("share's HeldBytes after the release = %d, want %d", got, want)
			}
			if got, want := after.Shares[1].UnreclaimedBytes, before.Shares[1].UnreclaimedBytes+8; got != want {
				t.Errorf("share's UnreclaimedBytes after the release = %d, want %d", got, want)
			}
			if after.UsedBytes != before.UsedBytes {
				t.Errorf("journal's UsedBytes after the release = %d, want %d, unchanged until a repack", after.UsedBytes, before.UsedBytes)
			}
			segAfter := segmentOf(t, in, seg)
			if segAfter.HeldBytes != segBefore.HeldBytes-8 || segAfter.Allocated != segBefore.Allocated {
				t.Errorf("segment %d after the release: held %d, allocated %d; want held %d, allocated %d",
					seg, segAfter.HeldBytes, segAfter.Allocated, segBefore.HeldBytes-8, segBefore.Allocated)
			}
			if got := entriesOf(in, id); len(got) != 1 || got[0].Extent != (journal.Extent{Off: 8, Len: 8}) || got[0].Offloaded {
				t.Errorf("All's entries after the release = %+v, want the dirty extent [8, 16) alone", got)
			}
			if got, err := h.Extents(id); err != nil || !slices.Equal(got, []journal.Extent{{Off: 8, Len: 8}}) {
				t.Errorf("Extents after the release = %v, %v; want [{8 8}]", got, err)
			}
		})
	}
}

// Unmark clears the bits it names, so a later Release of the same extent is
// refused. A fake that kept the bit fails here.
func TestUnmarkThenReleaseAgreesWithTheJournal(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'u'})
			v := write(t, h, id, 0, "unmarked")
			x := journal.Extent{Off: 0, Len: 8}
			markOffloaded(t, h, id, v, x)

			if err := ev.Unmark(t.Context(), id, []journal.Extent{x}); err != nil {
				t.Fatalf("Unmark: %v", err)
			}
			if es := entriesOf(in, id); len(es) != 1 || es[0].Offloaded {
				t.Errorf("All's entries after Unmark = %+v, want one entry, its bit unset", es)
			}
			if got := j.Stats().Shares[1].DirtyBytes; got != 8 {
				t.Errorf("share's DirtyBytes after Unmark = %d, want 8", got)
			}
			err := ev.Release(t.Context(), id, []journal.Extent{x})
			var no *journal.NotOffloadedError
			if !errors.As(err, &no) || !slices.Equal(no.Extents, []journal.Extent{x}) {
				t.Errorf("Release after Unmark = %v, want a NotOffloadedError listing %v", err, x)
			}
			if err := ev.Unmark(t.Context(), id, []journal.Extent{{Off: 0, Len: 0}}); !errors.Is(err, journal.ErrZeroLength) {
				t.Errorf("Unmark of a zero-length extent = %v, want ErrZeroLength", err)
			}
		})
	}
}
