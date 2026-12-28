package enginetest

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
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
			if !errors.As(err, &no) {
				t.Fatalf("Release of an offloaded and a dirty extent = %v, want a NotOffloadedError", err)
			}
			if no.File != id || !slices.Equal(no.Extents, []journal.Extent{{Off: 8, Len: 8}}) {
				t.Errorf("the refusal names file %v and extents %v, want %v and [{8 8}]", no.File, no.Extents, id)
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
// journal's used bytes stay until a repack. All reports the released entry
// gone and the rest with its bit, on a segment Segments lists, and once synced
// that segment reads unsealed, unfailed, undamaged, unsuspect, retaining
// nothing and owing no sync. A fake that freed bytes on release, which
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
			if _, err := h.Sync(t.Context(), id); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			synced := segmentOf(t, in, seg)
			if synced.HeldBytes != segAfter.HeldBytes || synced.Allocated != segAfter.Allocated {
				t.Errorf("segment %d once synced: held %d, allocated %d; want %d and %d, unmoved by the sync",
					seg, synced.HeldBytes, synced.Allocated, segAfter.HeldBytes, segAfter.Allocated)
			}
			synced.HeldBytes, synced.Allocated = 0, 0
			if want := (journal.SegmentInfo{ID: seg, SyncedThrough: -1}); !reflect.DeepEqual(synced, want) {
				t.Errorf("segment %d once synced, its figures zeroed = %+v, want %+v", seg, synced, want)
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
		})
	}
}

// RFC 1 §3.5: a refusal lists each dirty part once, joined and in offset
// order, however the named extents overlap; a release inside one held entry
// splits it, releasing the named bytes alone.
func TestReleaseJoinsAndSplitsAsTheJournalDoes(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'j'})
			first := write(t, h, id, 0, "aaaa")
			write(t, h, id, 4, "dirtydir")
			markOffloaded(t, h, id, first, journal.Extent{Off: 0, Len: 4})

			err := ev.Release(t.Context(), id, []journal.Extent{{Off: 8, Len: 4}, {Off: 0, Len: 12}, {Off: 6, Len: 1}})
			var no *journal.NotOffloadedError
			if !errors.As(err, &no) || !slices.Equal(no.Extents, []journal.Extent{{Off: 4, Len: 8}}) {
				t.Fatalf("Release naming the dirty part three times = %v, want a NotOffloadedError listing [{4 8}] once", err)
			}

			before := j.Stats().Shares[1]
			if err := ev.Release(t.Context(), id, []journal.Extent{{Off: 1, Len: 2}}); err != nil {
				t.Fatalf("Release of [1, 3) inside the offloaded entry: %v", err)
			}
			after := j.Stats().Shares[1]
			if after.HeldBytes != before.HeldBytes-2 || after.UnreclaimedBytes != before.UnreclaimedBytes+2 {
				t.Errorf("share after releasing two bytes: held %d, unreclaimed %d; want %d and %d",
					after.HeldBytes, after.UnreclaimedBytes, before.HeldBytes-2, before.UnreclaimedBytes+2)
			}
			type bit struct {
				x         journal.Extent
				offloaded bool
			}
			var got []bit
			for _, e := range entriesOf(in, id) {
				got = append(got, bit{e.Extent, e.Offloaded})
			}
			want := []bit{{journal.Extent{Off: 0, Len: 1}, true}, {journal.Extent{Off: 3, Len: 1}, true}, {journal.Extent{Off: 4, Len: 8}, false}}
			if !slices.Equal(got, want) {
				t.Errorf("All's entries after the split release = %+v, want %+v", got, want)
			}
		})
	}
}

// The eviction calls refuse as the journal's do: a done context, a file of
// another share, a malformed extent, a zero-length Unmark and a closed handle;
// a zero-length Release and calls over a file the share holds nothing of
// change nothing; and a closed journal's inspection reads nothing.
func TestEvictionRefusalsAgreeWithTheJournal(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			ctx := t.Context()
			id, theirs, none := journal.NewFileID([16]byte{'a'}), journal.NewFileID([16]byte{'b'}), journal.NewFileID([16]byte{'n'})
			v := write(t, h, id, 0, "offload!")
			x := journal.Extent{Off: 0, Len: 8}
			markOffloaded(t, h, id, v, x)
			other, err := j.Share(2, 0, journal.Version{})
			if err != nil {
				t.Fatal(err)
			}
			write(t, other, theirs, 0, "theirs")
			done, cancel := context.WithCancel(ctx)
			cancel()

			// Each call runs as its row is built, in order, before the checks below.
			var owner *journal.OtherShareError
			is := func(want error) func(error) bool { return func(err error) bool { return errors.Is(err, want) } }
			for _, r := range []struct {
				name, want string
				err        error
				ok         func(error) bool
			}{
				{"Release under a done context", "context.Canceled", ev.Release(done, id, []journal.Extent{x}), is(context.Canceled)},
				{"Unmark under a done context", "context.Canceled", ev.Unmark(done, id, []journal.Extent{x}), is(context.Canceled)},
				{"Release of another share's file", "an OtherShareError", ev.Release(ctx, theirs, []journal.Extent{x}), func(err error) bool { return errors.As(err, &owner) }},
				{"Unmark of another share's file", "an OtherShareError", ev.Unmark(ctx, theirs, []journal.Extent{x}), func(err error) bool { return errors.As(err, &owner) }},
				{"Release of a negative length", "ErrInvalidExtent", ev.Release(ctx, id, []journal.Extent{{Off: 0, Len: -1}}), is(journal.ErrInvalidExtent)},
				{"Unmark of a negative length", "ErrInvalidExtent", ev.Unmark(ctx, id, []journal.Extent{{Off: 0, Len: -1}}), is(journal.ErrInvalidExtent)},
				{"Unmark of a good and a malformed extent", "ErrInvalidExtent", ev.Unmark(ctx, id, []journal.Extent{x, {Off: 0, Len: -1}}), is(journal.ErrInvalidExtent)},
				{"Unmark of a zero length", "ErrZeroLength", ev.Unmark(ctx, id, []journal.Extent{{Off: 0, Len: 0}}), is(journal.ErrZeroLength)},
				{"Release of a zero length", "nil", ev.Release(ctx, id, []journal.Extent{{Off: 0, Len: 0}}), is(nil)},
				{"Release of a file held nothing of", "nil", ev.Release(ctx, none, []journal.Extent{x}), is(nil)},
				{"Unmark of a file held nothing of", "nil", ev.Unmark(ctx, none, []journal.Extent{x}), is(nil)},
			} {
				if !r.ok(r.err) {
					t.Errorf("%s = %v, want %s", r.name, r.err, r.want)
				}
			}
			if es := entriesOf(in, id); len(es) != 1 || !es[0].Offloaded || es[0].Extent != x {
				t.Errorf("All's entries after the refused calls = %+v, want %v held whole, offloaded", es, x)
			}

			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			if err := ev.Release(ctx, id, []journal.Extent{x}); !errors.Is(err, journal.ErrClosed) {
				t.Errorf("Release through a closed handle = %v, want ErrClosed", err)
			}
			if err := ev.Unmark(ctx, id, []journal.Extent{x}); !errors.Is(err, journal.ErrClosed) {
				t.Errorf("Unmark through a closed handle = %v, want ErrClosed", err)
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			n := 0
			for range in.All() {
				n++
			}
			if segs := in.Segments(); len(segs) != 0 || n != 0 {
				t.Errorf("a closed journal's inspection = %d segments and %d files, want none", len(segs), n)
			}
		})
	}
}

// A read-only journal refuses both calls, Release after the extents' shape
// and before their bits, Unmark before the context and the shape; and a
// failed segment reads failed. Each journal is turned read-only and fails a
// segment its own way: the fake on cue, the journal through its storage
// faults and its next failed window.
func TestEvictionReadOnlyAndFailedSegmentAgreeWithTheJournal(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) (engine.Journal, inspector, func(engine.Handle), func(engine.Handle))
	}{
		{"fake", func(t *testing.T) (engine.Journal, inspector, func(engine.Handle), func(engine.Handle)) {
			j := openedFakeWithSegments(t).(*FakeJournal)
			fail := func(engine.Handle) { j.AddFailed(1, 4, false) }
			readOnly := func(engine.Handle) { j.ReadOnly(syscall.EROFS) }
			return j, j.Inspect(), fail, readOnly
		}},
		{"journal", func(t *testing.T) (engine.Journal, inspector, func(engine.Handle), func(engine.Handle)) {
			f := journaltest.New(t)
			other := journal.NewFileID([16]byte{'w'})
			unsynced := func(t *testing.T, h engine.Handle) { write(t, h, other, 0, "unsynced") }
			fail := func(h engine.Handle) {
				// The synced record keeps the failed segment held, so nothing retires
				// it before the listing. A segment holding only the lost write is
				// retired as soon as that write is lost, maybe before the listing.
				write(t, h, other, 8, "synced")
				if _, err := h.Sync(t.Context(), other); err != nil {
					t.Fatalf("Sync before the armed window: %v", err)
				}
				unsynced(t, h)
				if _, ok := f.FailNextWindow(); !ok {
					t.Fatal("FailNextWindow armed nothing behind an unsynced write")
				}
				if _, err := h.Sync(t.Context(), other); err == nil {
					t.Fatal("a Sync over the armed window = nil, want its failure")
				}
			}
			readOnly := func(h engine.Handle) {
				unsynced(t, h)
				// Every write and sync fails from here on: nothing after this needs a healthy journal.
				if err := f.Seam.Schedule(kit.Failing(kit.OpWrite, "*", 0, syscall.EROFS), kit.Failing(kit.OpSync, "*", 0, syscall.EROFS)); err != nil {
					t.Fatal(err)
				}
				if _, err := h.Sync(t.Context(), other); !errors.Is(err, journal.ErrJournalReadOnly) {
					t.Fatalf("a Sync whose sync failed with EROFS = %v, want ErrJournalReadOnly", err)
				}
			}
			return engine.JournalOf(f.J), f.J.Inspect(), fail, readOnly
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			j, in, fail, readOnly := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'o'})
			v := write(t, h, id, 0, "offload!")
			write(t, h, id, 8, "dirtyyyy")
			x, dirty := journal.Extent{Off: 0, Len: 8}, journal.Extent{Off: 8, Len: 8}
			markOffloaded(t, h, id, v, x)
			if _, err := h.Sync(t.Context(), id); err != nil {
				t.Fatalf("Sync of the file the row reads: %v", err)
			}

			fail(h)
			failed := 0
			for _, s := range in.Segments() {
				if s.Failed {
					failed++
				}
			}
			if failed != 1 {
				t.Errorf("Segments lists %d failed segments, want 1", failed)
			}

			readOnly(h)
			done, cancel := context.WithCancel(t.Context())
			cancel()
			if err := ev.Release(t.Context(), id, []journal.Extent{x, dirty}); !errors.Is(err, journal.ErrJournalReadOnly) {
				t.Errorf("Release of an offloaded and a dirty extent on a read-only journal = %v, want ErrJournalReadOnly before the bits are probed", err)
			}
			if err := ev.Release(t.Context(), id, []journal.Extent{{Off: 0, Len: -1}}); !errors.Is(err, journal.ErrInvalidExtent) {
				t.Errorf("Release of a negative length on a read-only journal = %v, want ErrInvalidExtent before the read-only refusal", err)
			}
			if err := ev.Unmark(done, id, []journal.Extent{x}); !errors.Is(err, journal.ErrJournalReadOnly) {
				t.Errorf("Unmark on a read-only journal under a done context = %v, want ErrJournalReadOnly first", err)
			}
			if err := ev.Unmark(t.Context(), id, []journal.Extent{{Off: 0, Len: -1}}); !errors.Is(err, journal.ErrJournalReadOnly) {
				t.Errorf("Unmark of a negative length on a read-only journal = %v, want ErrJournalReadOnly before the shape", err)
			}
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: x, Offloaded: true}, {Extent: dirty}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after the read-only refusals = %+v, want %+v, both held", got, want)
			}
		})
	}
}

// RFC 1 §3.8: an overwritten write's bytes stay on their segment as a
// retained extent until the superseding write syncs. The fake holds its sync
// timer; the journal's cannot fire, as the fixture's clock never advances.
func TestSegmentsRetainAsTheJournalDoes(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			if fj, ok := j.(*FakeJournal); ok {
				fj.HoldSyncTimer(true)
			}
			h, _ := evictShare(t, j)
			id := journal.NewFileID([16]byte{'t'})
			write(t, h, id, 0, "original")
			write(t, h, id, 0, "rewrite!")
			seg := entriesOf(in, id)[0].Location.Segment
			if s := segmentOf(t, in, seg); s.HeldBytes != 8 || s.RetainedBytes != 8 {
				t.Errorf("segment %d after an unsynced overwrite: held %d, retained %d; want 8 and 8", seg, s.HeldBytes, s.RetainedBytes)
			}
			if _, err := h.Sync(t.Context(), id); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if s := segmentOf(t, in, seg); s.HeldBytes != 8 || s.RetainedBytes != 0 {
				t.Errorf("segment %d once the overwrite synced: held %d, retained %d; want 8 and 0", seg, s.HeldBytes, s.RetainedBytes)
			}
		})
	}
}

// The fake's segment rows after a roll and a repack, which no agreement row
// reaches cheaply: a rolled segment reads sealed with what it holds, and a
// repack's retired segment leaves the rows while the bytes it kept move to a
// listed one.
func TestTheFakesSegmentsAfterARollAndARepack(t *testing.T) {
	j, h := segFake(t, 0)
	in := j.Inspect()
	v := write(t, h, fileA, 0, strings.Repeat("a", 60))
	write(t, h, fileA, 60, strings.Repeat("b", 60)) // rolls past the 100-byte segment
	old := entriesOf(in, fileA)[0].Location.Segment
	if s := segmentOf(t, in, old); !s.Sealed || s.HeldBytes != 60 {
		t.Errorf("the rolled segment %d: sealed %v, held %d; want sealed, holding 60", old, s.Sealed, s.HeldBytes)
	}
	markOffloaded(t, h, fileA, v, ext(0, 60))
	if err := h.(evictor).Release(t.Context(), fileA, []journal.Extent{ext(0, 40)}); err != nil {
		t.Fatalf("Release [0, 40): %v", err)
	}
	if _, err := j.Repack(t.Context(), 100, journal.RepackScope{Segments: []journal.SegmentID{old}}); err != nil {
		t.Fatalf("Repack of segment %d: %v", old, err)
	}
	for _, s := range in.Segments() {
		if s.ID == old {
			t.Errorf("Segments still lists the retired segment %d: %+v", old, s)
		}
	}
	es := entriesOf(in, fileA)
	if len(es) == 0 || es[0].Extent != ext(40, 20) {
		t.Fatalf("All after the repack = %+v, want the kept [40, 60) first", es)
	}
	if s := segmentOf(t, in, es[0].Location.Segment); s.HeldBytes < 20 {
		t.Errorf("segment %d holding the kept [40, 60): held %d, want at least 20", s.ID, s.HeldBytes)
	}
}

// bits is each of id's entries in All as its extent and offloaded bit.
func bits(in inspector, id journal.FileID) []journal.IndexEntry {
	var out []journal.IndexEntry
	for _, e := range entriesOf(in, id) {
		out = append(out, journal.IndexEntry{Extent: e.Extent, Offloaded: e.Offloaded})
	}
	return out
}

// RFC 1 §4: adjacent bytes of one record whose offloaded bits agree are one
// index entry. Unmarking the half a mark split off rejoins the write, and
// marking its two halves in turn leaves one offloaded entry. A fake that kept
// the pieces its marks split fails here.
func TestBitsMergeAsTheJournalsDo(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'m'})
			v := write(t, h, id, 0, "mergeme!")
			lo, hi := journal.Extent{Off: 0, Len: 4}, journal.Extent{Off: 4, Len: 4}
			whole := journal.Extent{Off: 0, Len: 8}

			markOffloaded(t, h, id, v, lo)
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: lo, Offloaded: true}, {Extent: hi}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after marking %v = %+v, want %+v", lo, got, want)
			}
			if err := ev.Unmark(t.Context(), id, []journal.Extent{lo}); err != nil {
				t.Fatalf("Unmark %v: %v", lo, err)
			}
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: whole}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after unmarking %v = %+v, want %+v, one dirty entry", lo, got, want)
			}
			markOffloaded(t, h, id, v, lo)
			markOffloaded(t, h, id, v, hi)
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: whole, Offloaded: true}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after marking %v then %v = %+v, want %+v, one offloaded entry", lo, hi, got, want)
			}
		})
	}
}

// A stranded tag's content is never released or offered. Release answers
// ErrStranded before it looks at the extents' shape and releases nothing, and
// OffloadMany answers it offering nothing. Unmark, which the journal does not
// gate on a strand, still clears the bit.
func TestAStrandedTagRefusesReleaseAndOfferAsTheJournalDoes(t *testing.T) {
	for _, c := range evictJournals {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			id := journal.NewFileID([16]byte{'s'})
			v := write(t, h, id, 0, "stranded")
			x := journal.Extent{Off: 0, Len: 8}
			markOffloaded(t, h, id, v, x)
			if err := j.Strand(1); err != nil {
				t.Fatalf("Strand: %v", err)
			}

			if err := ev.Release(t.Context(), id, []journal.Extent{x}); !errors.Is(err, journal.ErrStranded) {
				t.Errorf("Release of a stranded tag's offloaded extent = %v, want ErrStranded", err)
			}
			err := h.OffloadMany(t.Context(), []journal.Capture{{ID: id, Through: v}}, 0, 0,
				func(context.Context, []journal.Offer, func(journal.FileID, []journal.Extent) error) error {
					t.Error("OffloadMany of a stranded tag called its callback, want it refused first")
					return nil
				})
			if !errors.Is(err, journal.ErrStranded) {
				t.Errorf("OffloadMany of a stranded tag = %v, want ErrStranded", err)
			}
			if err := ev.Release(t.Context(), id, []journal.Extent{{Off: 0, Len: -1}}); !errors.Is(err, journal.ErrStranded) {
				t.Errorf("Release of a negative length on a stranded tag = %v, want ErrStranded before the shape", err)
			}
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: x, Offloaded: true}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after the refused releases = %+v, want %+v, held and offloaded", got, want)
			}
			if err := ev.Unmark(t.Context(), id, []journal.Extent{x}); err != nil {
				t.Errorf("Unmark on a stranded tag = %v, want nil", err)
			}
			if got, want := bits(in, id), []journal.IndexEntry{{Extent: x}}; !reflect.DeepEqual(got, want) {
				t.Errorf("All after Unmark on a stranded tag = %+v, want %+v, its bit clear", got, want)
			}
		})
	}
}

// Two fills of one version are two records, which the journal never joins:
// after an Unmark splits the first, the second stays its own entry. A fake
// that merged pieces by version alone fails here. The fake runs without its
// segment model, which refuses a fill.
func TestFillsOfOneVersionStayApartAsTheJournalsDo(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) (engine.Journal, inspector)
	}{
		{"fake", func(t *testing.T) (engine.Journal, inspector) {
			j := openedFake(t).(*FakeJournal)
			return j, j.Inspect()
		}},
		evictJournals[1],
	} {
		t.Run(c.name, func(t *testing.T) {
			j, in := c.open(t)
			h, ev := evictShare(t, j)
			ctx := t.Context()
			id := journal.NewFileID([16]byte{'f'})
			v := write(t, h, journal.NewFileID([16]byte{'v'}), 0, "v") // the fills' version
			for _, off := range []int64{0, 4} {
				_, _, _, asOf, err := h.ReadAt(ctx, id, off, make([]byte, 4))
				if err != nil {
					t.Fatal(err)
				}
				if err := h.Fill(ctx, id, off, []byte("fill"), asOf, v); err != nil {
					t.Fatalf("Fill at %d: %v", off, err)
				}
			}
			if err := ev.Unmark(ctx, id, []journal.Extent{{Off: 0, Len: 1}}); err != nil {
				t.Fatalf("Unmark [0, 1): %v", err)
			}
			want := []journal.IndexEntry{
				{Extent: journal.Extent{Off: 0, Len: 1}},
				{Extent: journal.Extent{Off: 1, Len: 3}, Offloaded: true},
				{Extent: journal.Extent{Off: 4, Len: 4}, Offloaded: true},
			}
			if got := bits(in, id); !reflect.DeepEqual(got, want) {
				t.Errorf("All after two fills of one version and an Unmark of [0, 1) = %+v, want %+v", got, want)
			}
		})
	}
}
