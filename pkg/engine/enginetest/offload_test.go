package enginetest

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/openstate"
)

// Offloaded reports exactly the extents whose bit the real journal set, and
// Evict releases them: a file with no bit set reports none, one whose first
// and third of three adjacent entries are marked reports two extents, and
// with the second marked too reports one, and after Evict the journal holds
// no offloaded extent of it.
func TestOffloadedReadsTheJournalsBitsAndEvictReleasesThem(t *testing.T) {
	f := New(t)
	_, id := f.File("a")
	// Three writes, so the index holds three entries, each its own record.
	const writeSize, writes = 4096, 3
	for off := int64(0); off < writes*writeSize; off += writeSize {
		if _, err := f.E.Write(t.Context(), f.Share.ID, id, off, make([]byte, writeSize), engine.WriteOpts{Done: func() {}}); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	if got := f.Offloaded(id); got != nil {
		t.Fatalf("Offloaded before any mark = %v, want none", got)
	}

	in, err := f.inspector()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := in.File(journal.NewFileID(id))
	if err != nil || len(entries) != writes {
		t.Fatalf("inspect the written file: %v, %d entries, want %d", err, len(entries), writes)
	}
	mark := func(e journal.IndexEntry) { t.Helper(); markEntries(t, f, f.Share.Tag, id, e) }
	// The first and third entries, each under its own version: the gap
	// between them keeps two extents.
	mark(entries[0])
	mark(entries[2])
	want := []entity.Extent{{Length: writeSize}, {Offset: 2 * writeSize, Length: writeSize}}
	if got := f.Offloaded(id); !slices.Equal(got, want) {
		t.Fatalf("Offloaded after marking the first and third entries = %v, want two extents %v", got, want)
	}
	// The second closes the gap: one extent.
	mark(entries[1])
	want = []entity.Extent{{Length: writes * writeSize}}
	if got := f.Offloaded(id); !slices.Equal(got, want) {
		t.Fatalf("Offloaded after marking all three entries = %v, want them as one extent %v", got, want)
	}
	// An overwrite of the second supersedes its offloaded entry: the new
	// bytes are dirty, so only the first and third are reported.
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, writeSize, make([]byte, writeSize), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("overwrite the second entry: %v", err)
	}
	want = []entity.Extent{{Length: writeSize}, {Offset: 2 * writeSize, Length: writeSize}}
	if got := f.Offloaded(id); !slices.Equal(got, want) {
		t.Fatalf("Offloaded after overwriting the second entry = %v, want the first and third %v", got, want)
	}

	if err := f.Evict(id); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if got := f.Offloaded(id); got != nil {
		t.Errorf("Offloaded after Evict = %v, want none", got)
	}
}

// BlockRecords reads the store's own keys: a name with an intent and no
// block, once intended; no intent and a retired block, once abandoned; and
// neither for another name.
func TestBlockRecordsReadsTheIntentAndTheBlock(t *testing.T) {
	f := New(t)
	name, other := entity.BlockName{1}, entity.BlockName{2}
	blocks := f.FS.Store.Blocks(f.Share.Namespace)
	check := func(when string, n entity.BlockName, wantIntent, wantBlock bool) {
		t.Helper()
		if intent, block := f.BlockRecords(n); intent != wantIntent || block != wantBlock {
			t.Errorf("%s: BlockRecords(%v) = intent %v, block %v; want %v, %v", when, n, intent, block, wantIntent, wantBlock)
		}
	}

	check("before any record", name, false, false)
	if err := f.FS.Store.Content().Intend(t.Context(), f.Share.Namespace, name, metadata.Intent{}); err != nil {
		t.Fatalf("Intend: %v", err)
	}
	check("once intended", name, true, false)
	check("once another name is intended", other, false, false)
	if err := blocks.Abandon(t.Context(), []entity.BlockName{name}); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	check("once abandoned", name, false, true)
}

// ClosedReports is what the running engine's open-state table reported to
// the fixture's Sink under WithCloseReports: a report reaches it, and a
// restart, whose table has a Sink of its own, starts with none.
//
// ponytail: the report is delivered to the Sink directly, not raised by the
// table, so the table's wiring to it is checked only by the rows that read
// it. Raise a real orphan once the fixture can hold a clone after its hold
// on the source is taken (HoldBetweenBatches), or open and close through a
// client of the table.
func TestClosedReportsAreTheRunningTablesSink(t *testing.T) {
	f := New(t, WithCloseReports())
	_, id := f.File("a")
	s := f.sink.Load()
	if s == nil {
		t.Fatal("the fixture built WithCloseReports holds no Sink for the running table")
	}
	s.Closed(id, openstate.CloseResult{Orphan: true})
	if got, want := f.ClosedReports(), []Closed{{File: id, Result: openstate.CloseResult{Orphan: true}}}; !slices.Equal(got, want) {
		t.Fatalf("ClosedReports after one report = %v, want %v", got, want)
	}
	f.Restart()
	if got := f.ClosedReports(); len(got) != 0 {
		t.Errorf("ClosedReports after a restart = %v, want none: the new table reported nothing", got)
	}
}

// ShareOpens counts each process's open of a tag: one when New starts the
// engine with the share bound, and one more after a restart.
func TestShareOpensCountsEveryProcess(t *testing.T) {
	f := New(t)
	if got := f.ShareOpens(f.Share.Tag); got != 1 {
		t.Fatalf("ShareOpens of the share's tag after New = %d, want 1", got)
	}
	f.Restart()
	if got := f.ShareOpens(f.Share.Tag); got != 2 {
		t.Errorf("ShareOpens of the share's tag after a restart = %d, want 2", got)
	}
	if got := f.ShareOpens(f.Second.Tag); got != 0 {
		t.Errorf("ShareOpens of the unbound second share's tag = %d, want 0", got)
	}
}

// CrashAfter runs its change once, between the old engine's stop and the new
// one's start, with a stalled store's commits still owed, and the engine
// after it serves.
func TestCrashAfterRunsTheChangeWithTheProcessStopped(t *testing.T) {
	f := New(t)
	_, id := f.File("a")
	f.Stall()
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, []byte("owed"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write with the store stalled: %v", err)
	}
	old, runs := f.E, 0
	f.CrashAfter(func() {
		runs++
		f.Unstall()
		if f.E != nil {
			t.Error("the change ran with an engine running, want none between the stop and the start")
		}
	})
	if runs != 1 {
		t.Fatalf("the change ran %d times, want once", runs)
	}
	if f.E == nil || f.E == old {
		t.Fatal("no new engine started after the change")
	}
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, []byte("after"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write after the crash: %v", err)
	}
}

// RestartAnsweringStart answers a Start that fails, here on the engine's
// start transaction, the write of the share's version limit, as its error
// rather than failing the test, and a later Restart serves again.
func TestRestartAnsweringStartAnswersStartsError(t *testing.T) {
	f := New(t)
	ran := false
	err := f.RestartAnsweringStart(func() {
		ran = true
		limit := append(keys.ID([]byte{keys.KindS}, f.Share.ID[:]), keys.SVl)
		f.FailUpdatesSetting(func(key []byte) bool { return bytes.Equal(key, limit) })
	})
	if !ran {
		t.Fatal("the change did not run")
	}
	if !errors.Is(err, ErrMatchedUpdate) {
		t.Fatalf("RestartAnsweringStart with the share's version-limit write failing = %v, want the injected %v", err, ErrMatchedUpdate)
	}
	if f.E != nil {
		t.Error("an engine runs after the failed Start")
	}
	f.FailUpdatesSetting(nil)
	f.Restart()
	_, id := f.File("a")
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, []byte("x"), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a write after the restart that followed the failed Start: %v", err)
	}
}

// EvictOn releases through the handle of the tag it is given: a file of the
// second share, marked offloaded on the second share's handle, is released
// by EvictOn on that tag, and a tag no handle was opened on is refused.
func TestEvictOnReleasesThroughTheTagsHandle(t *testing.T) {
	f := New(t)
	if err := f.E.Bind(t.Context(), f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	_, file := f.FS.Create(t, f.FS.Admin, f.SecondRoot, "b", metadata.Regular(0o644))
	if _, err := f.E.Write(t.Context(), f.Second.ID, file.ID, 0, make([]byte, 4096), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write to the second share: %v", err)
	}
	in, err := f.inspector()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := in.File(journal.NewFileID(file.ID))
	if err != nil || len(entries) == 0 {
		t.Fatalf("inspect the written file: %v, %d entries", err, len(entries))
	}
	markEntries(t, f, f.Second.Tag, file.ID, entries...)
	if len(f.Offloaded(file.ID)) == 0 {
		t.Fatal("the marked file reports no offloaded extent")
	}
	if err := f.EvictOn(journal.ShareTag(1<<30), file.ID); err == nil {
		t.Error("EvictOn a tag no handle was opened on succeeded, want its error")
	}
	if err := f.EvictOn(f.Second.Tag, file.ID); err != nil {
		t.Fatalf("EvictOn the second share's tag: %v", err)
	}
	if got := f.Offloaded(file.ID); len(got) != 0 {
		t.Errorf("Offloaded after EvictOn = %v, want the extents released", got)
	}
}

// markEntries marks each of entries of file id offloaded through the handle
// the running engine opened on tag, each under its own version.
func markEntries(t *testing.T, f *Fixture, tag journal.ShareTag, id entity.FileID, entries ...journal.IndexEntry) {
	t.Helper()
	h, ok := f.HandleOf(tag).(interface {
		MarkOffloaded(ctx context.Context, id journal.FileID, extents []journal.Extent, oldest, newest journal.Version) error
	})
	if !ok {
		t.Fatalf("the handle of tag %d cannot mark", tag)
	}
	for _, e := range entries {
		if err := h.MarkOffloaded(t.Context(), journal.NewFileID(id), []journal.Extent{e.Extent}, e.Version, e.Version); err != nil {
			t.Fatalf("MarkOffloaded %+v: %v", e.Extent, err)
		}
	}
}

// WithJournalMax runs the journal at its maximum over a small segment cap: a
// page is accepted, and the journal reports the maximum it was given.
func TestWithJournalMaxTakesAPage(t *testing.T) {
	const segmentCap = 1 << 20
	const maxBytes = 64 * segmentCap // the journal's own fixture maximum at this cap
	f := New(t, WithJournalMax(maxBytes, segmentCap))
	if got := f.E.Stats().Journals[f.Dir].Stats.MaxBytes; got != maxBytes {
		t.Errorf("the journal's maximum = %d, want %d", got, maxBytes)
	}
	_, id := f.File("a")
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, 0, make([]byte, 4096), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Errorf("a page under WithJournalMax: %v", err)
	}
}
