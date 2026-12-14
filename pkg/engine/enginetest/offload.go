package enginetest

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RunPass runs one offload pass over share's dirty files, at the pass's own
// limit, and returns once every file it offered has committed or failed,
// with the first failure. It promises what a row's pass relies on: the limit
// bounds the offer's total across files (RFC 1 §3.3); a pass skips a file a
// running pass already holds (RFC 8 §6.1, one run per key); and a pass
// leaves no re-run behind, so no pass runs that a row did not start. It never
// fails the test itself, so a row may call it from a goroutine: it answers
// the fixture's refusal as its error until the fixture composes the offload
// path.
func (f *Fixture) RunPass(ctx context.Context, share entity.ShareID) error {
	return errors.New(refuse("the offload pass"))
}

// RunPassUpTo is RunPass with the offer's limit set to limit bytes, across
// every file it offers, so a pass over a longer file is cut short there. It
// keeps RunPass's promises and refuses as RunPass does.
func (f *Fixture) RunPassUpTo(ctx context.Context, share entity.ShareID, limit int64) error {
	return errors.New(refuse("the offload pass"))
}

// PrimaryPair is a second fixture whose engine runs over the same metadata
// store and remote store as f's, with a journal directory and an offload
// guard of its own, so each engine believes it is primary for the share's
// files. The pair needs the store's epoch comparison of a cluster: on a
// single node neither the offload commit nor the existence commit compares
// epochs, so nothing would refuse the stale primary. It refuses by name until
// the fixture can start a second primary.
func (f *Fixture) PrimaryPair() *Fixture {
	f.t.Helper()
	f.t.Fatal(refuse("the second primary"))
	return nil
}

// CrashStore simulates a power loss of the metadata store's host: the store
// keeps only what it made durable, and the engine restarts over it and over
// the journal as the crash left it. It refuses by name until the fixture
// runs the store over a device it can crash.
func (f *Fixture) CrashStore() {
	f.t.Helper()
	f.t.Fatal(refuse("the metadata store host's crash"))
}

// Offloaded is the extents of file id, on the share's tag, that the real
// journal's index holds with the offloaded bit set, in offset order, adjacent
// entries joined into one extent. The engine's Handle declares no call that
// reads the bits, so the fixture reads them through the journal's own
// inspection. It fails the row over the fake journal.
//
// decision: it reports held entries only: a retained entry is superseded
// content a read no longer serves, so its bit marks nothing evictable. Report
// retained entries too if a row ever needs to see a bit an overwrite left.
func (f *Fixture) Offloaded(id entity.FileID) []entity.Extent {
	f.t.Helper()

	out, err := f.offloaded(id)
	if err != nil {
		f.t.Fatal(err)
	}

	return out
}

func (f *Fixture) offloaded(id entity.FileID) ([]entity.Extent, error) {
	in, err := f.inspector()
	if err != nil {
		return nil, err
	}
	entries, err := in.File(journal.NewFileID(id))
	if err != nil {
		return nil, fmt.Errorf("fixture: inspect file %v: %w", id, err)
	}

	var out []entity.Extent
	for _, e := range entries {
		// A retained entry is superseded content a read no longer serves.
		if !e.Offloaded || e.Kind != journal.EntryHeld {
			continue
		}
		if k := len(out) - 1; k >= 0 && out[k].End() == e.Extent.Off {
			out[k].Length += e.Extent.Len // one run, however the index split it
			continue
		}
		out = append(out, entity.Extent{Offset: e.Extent.Off, Length: e.Extent.Len})
	}

	return out, nil
}

// Evict releases every extent of file id that Offloaded reports, through the
// real journal's Release on the share's handle, as eviction does, and returns
// its error. It never fails the test itself, so a row may call it from a
// goroutine.
//
// decision: it calls the journal's Release directly rather than the engine's
// eviction, which chooses what to evict by occupancy and age, so a row can
// release one file's offloaded extents at the moment it names. It is safe
// only while every offloaded bit is covered by a committed ref, the invariant
// the engine keeps by marking after the commit; a row that breaks it reads
// Lost bytes, and it waits for nothing the engine's eviction would.
func (f *Fixture) Evict(id entity.FileID) error {
	xs, err := f.offloaded(id)
	if err != nil {
		return err
	}
	var extents []journal.Extent
	for _, x := range xs {
		extents = append(extents, journal.Extent{Off: x.Offset, Len: x.Length})
	}

	// Not Handle, which fails the test: Evict runs off the test goroutine.
	v, ok := f.handles.Load(f.Share.Tag)
	if !ok {
		return fmt.Errorf("fixture: the engine opened no handle on tag %d", f.Share.Tag)
	}
	h, ok := v.(interface {
		Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	})
	if !ok {
		return fmt.Errorf("fixture: the share's handle %T cannot release", v)
	}

	return h.Release(f.t.Context(), journal.NewFileID(id), extents)
}

// inspector is the inspection of the real journal the running engine opened.
func (f *Fixture) inspector() (journal.Inspector, error) {
	j := f.opened.Load()
	if j == nil {
		return journal.Inspector{}, errors.New("fixture: no real journal is open")
	}

	w, _ := (*j).(*wrappedJournal)
	if w == nil {
		return journal.Inspector{}, fmt.Errorf("fixture: the open journal %T is not the fixture's", *j)
	}

	in, ok := w.Journal.(interface{ Inspect() journal.Inspector })
	if !ok {
		return journal.Inspector{}, fmt.Errorf("fixture: the open journal %T cannot be inspected", w.Journal)
	}

	return in.Inspect(), nil
}
