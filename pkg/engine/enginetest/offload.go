package enginetest

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RunPass runs one offload pass over share's dirty files and returns once
// every file it offered has committed or failed, with the first failure. It
// refuses by name until the fixture composes the offload path.
func (f *Fixture) RunPass(ctx context.Context, share entity.ShareID) error {
	f.t.Helper()
	f.t.Fatal(refuse("the offload pass"))
	return nil
}

// PrimaryPair is a second fixture whose engine runs over the same store and
// journal directory as f's, with an offload guard of its own, so each believes
// it is primary for the share's files. It refuses by name until the fixture
// can start a second primary.
func (f *Fixture) PrimaryPair() *Fixture {
	f.t.Helper()
	f.t.Fatal(refuse("the second primary"))
	return nil
}

// Offloaded is the extents of file id, on the share's tag, that the real
// journal's index holds with the offloaded bit set, in offset order, adjacent
// entries joined into one extent. The
// engine's Handle declares no call that reads the bits, so the fixture reads
// them through the journal's own inspection. It fails the row over the fake
// journal.
func (f *Fixture) Offloaded(id entity.FileID) []entity.Extent {
	f.t.Helper()

	entries, err := f.inspector().File(journal.NewFileID(id))
	if err != nil {
		f.t.Fatalf("fixture: inspect file %v: %v", id, err)
	}

	var out []entity.Extent
	for _, e := range entries {
		if !e.Offloaded {
			continue
		}
		if k := len(out) - 1; k >= 0 && out[k].End() == e.Extent.Off {
			out[k].Length += e.Extent.Len // one run, however the index split it
			continue
		}
		out = append(out, entity.Extent{Offset: e.Extent.Off, Length: e.Extent.Len})
	}

	return out
}

// Evict releases every extent of file id that Offloaded reports, through the
// real journal's Release on the share's handle, as eviction does, and returns
// its error. It fails the row over the fake journal.
//
// decision: it calls the journal's Release directly rather than the engine's
// eviction, which chooses what to evict by occupancy and age, so a row can
// release one file's offloaded extents at the moment it names.
func (f *Fixture) Evict(id entity.FileID) error {
	f.t.Helper()

	var extents []journal.Extent
	for _, x := range f.Offloaded(id) {
		extents = append(extents, journal.Extent{Off: x.Offset, Len: x.Length})
	}

	h, ok := f.Handle().(interface {
		Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	})
	if !ok {
		f.t.Fatalf("fixture: the share's handle %T cannot release", f.Handle())
	}

	return h.Release(f.t.Context(), journal.NewFileID(id), extents)
}

// inspector is the inspection of the real journal the running engine opened.
func (f *Fixture) inspector() journal.Inspector {
	f.t.Helper()

	j := f.opened.Load()
	if j == nil {
		f.t.Fatal("fixture: no real journal is open")
	}

	w, _ := (*j).(*wrappedJournal)
	if w == nil {
		f.t.Fatalf("fixture: the open journal %T is not the fixture's", *j)
	}

	in, ok := w.Journal.(interface{ Inspect() journal.Inspector })
	if !ok {
		f.t.Fatalf("fixture: the open journal %T cannot be inspected", w.Journal)
	}

	return in.Inspect()
}
