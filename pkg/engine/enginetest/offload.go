package enginetest

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/remote"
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
func (f *Fixture) Evict(id entity.FileID) error { return f.EvictOn(f.Share.Tag, id) }

// EvictOn is Evict for file id of the share holding tag, released through
// that share's handle, so a row can evict the second share's files.
func (f *Fixture) EvictOn(tag journal.ShareTag, id entity.FileID) error {
	xs, err := f.offloaded(id)
	if err != nil {
		return err
	}
	var extents []journal.Extent
	for _, x := range xs {
		extents = append(extents, journal.Extent{Off: x.Offset, Len: x.Length})
	}

	// Not Handle, which fails the test: Evict runs off the test goroutine.
	v, ok := f.handles.Load(tag)
	if !ok {
		return fmt.Errorf("fixture: the engine opened no handle on tag %d", tag)
	}
	h, ok := v.(interface {
		Release(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	})
	if !ok {
		return fmt.Errorf("fixture: the share's handle %T cannot release", v)
	}

	return h.Release(f.t.Context(), journal.NewFileID(id), extents)
}

// AcknowledgeUnread is the operator's acknowledgement, on the open journal,
// of every range it reports unread (RFC 28 §3.3).
func (f *Fixture) AcknowledgeUnread() (journal.AckResult, error) {
	in, err := f.inspector()
	if err != nil {
		return journal.AckResult{}, err
	}
	var ranges []journal.SegmentRange
	for _, s := range in.Segments() {
		ranges = append(ranges, s.UnreadRanges...)
	}
	w := (*f.opened.Load()).(*wrappedJournal)
	j, ok := w.Journal.(interface {
		Acknowledge(context.Context, []journal.SegmentRange) (journal.AckResult, error)
	})
	if !ok {
		return journal.AckResult{}, fmt.Errorf("fixture: the open journal %T cannot acknowledge", w.Journal)
	}
	return j.Acknowledge(f.t.Context(), ranges)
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

// FailNextFill makes the journal's next Fill, the install of a cold read's
// fetched bytes, fail with err; the channel closes once that Fill has failed.
// It refuses by name until the fixture composes remote reads and their fill.
func (f *Fixture) FailNextFill(err error) (fired <-chan struct{}) {
	f.t.Helper()
	f.t.Fatal(refuse("the fill's fault"))
	return nil
}

// HoldBetweenReadSteps holds the next read between its journal step and its
// metadata step (RFC 8 §7.1) until release is called; entered is closed once
// the read reaches the hold. It refuses by name until the fixture composes
// remote reads.
func (f *Fixture) HoldBetweenReadSteps() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold between a read's steps"))
	return nil, nil
}

// HoldAfterResolution holds the next read each time it has resolved its refs
// to blocks, its first resolution and every re-resolution after an absent
// object, before its get reaches the remote store. entered receives one value
// per held resolution; next lets the held one through and holds the read's
// next resolution, and release lets it through and holds no more. A row
// moves or removes what the read resolved while it is held, so the get meets
// what the move left (RFC 8 §7.7). The hold also ends when the read's context
// does. It refuses by name until the fixture composes remote reads.
func (f *Fixture) HoldAfterResolution() (entered <-chan struct{}, next, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold between a read's resolution and its get"))
	return nil, nil, nil
}

// HoldNextRelease holds the next clone's Release of its hold on the source,
// open state's CloneClose, once the clone calls it after its last batch,
// until release is called; entered is closed once it is called. It refuses by
// name until the fixture can hold the clone's CloneHold.
func (f *Fixture) HoldNextRelease() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold of a clone source's release"))
	return nil, nil
}

// Relocate moves every live chunk of the block holding the chunk-th chunk of
// file id's refs, in offset order, to a new block, repoints their chunk
// records there and sweeps the old block from the remote store, as garbage
// collection's relocation does, so no chunk the old block carried reads
// Lost, and returns its
// error; it never fails the test itself, and ends with ctx. It refuses by
// name until the fixture composes relocation.
func (f *Fixture) Relocate(ctx context.Context, id entity.FileID, chunk int) error {
	f.t.Helper()
	f.t.Fatal(refuse("the relocation of a chunk"))
	return nil
}

// ClosedReports is every close open state's table reported to its Sink since
// the engine running now started, oldest first, an orphan's included: a file
// whose last entry and last open are gone, the clone's hold on it among them.
// It needs WithCloseReports, and fails the test without it.
func (f *Fixture) ClosedReports() []Closed {
	f.t.Helper()
	if !f.closes {
		f.t.Fatal("fixture: ClosedReports needs the fixture built WithCloseReports()")
	}
	return f.sink.Load().ClosedCalls()
}

// WithCloseReports makes the open-state table's Sink one that records every
// close it reports, for ClosedReports; without it the Sink keeps nothing.
func WithCloseReports() Option { return func(f *Fixture) { f.closes = true } }

// ChunkAt is the block holding the chunk whose ref covers offset off of file
// id, and the chunk's position in that block, from the store's chunk record,
// so a row can Flip that chunk's bytes on Remote. It refuses by name until
// the fixture reads chunk records.
func (f *Fixture) ChunkAt(id entity.FileID, off int64) (block remote.Name, at int64) {
	f.t.Helper()
	f.t.Fatal(refuse("the chunk record's lookup"))
	return remote.Name{}, 0
}

// UnlinkThroughOpens unlinks name from the share's root with file id's
// durable opens taken from open state's table, as the service does, and
// tells the table whether the unlink took the file's last name, so it knows
// the file has no entry and can report it an orphan. It returns the first
// error and never fails the test itself.
func (f *Fixture) UnlinkThroughOpens(ctx context.Context, name string, id entity.FileID) error {
	key := openstate.FileKey{Share: f.Share.ID, Shard: f.Share.Shard, ID: id}
	recs, commit, err := f.Opens.Opens().Durable(ctx, key)
	if err != nil {
		return fmt.Errorf("fixture: the durable opens of %s: %w", name, err)
	}
	orphan, err := f.FS.Store.Namespace().Unlink(ctx, f.FS.Admin, f.FS.Root, []byte(name), nil, recs...)
	commit(err == nil && !orphan.File.IsZero())
	if err != nil {
		return fmt.Errorf("fixture: unlink %s: %w", name, err)
	}
	return nil
}
