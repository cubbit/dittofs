package journal

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The unread-file rows of RFC 28 section 4.2 A, at the consuming layer: a
// public Open over a planted, catalogued segment holds a header-only record
// whose header read fails (the catalogue's held-record half and the write path's), and the served journal's
// own calls answer the gate — the fail drive is kind-3 fault injection over a
// real filesystem, and the rows live at the open tier because they read the
// calls a served journal answers, which is what the rows assert on.

// unreadCrop is one planted workload an open meets an unread record over: a
// sealed, catalogued segment (named by an unsealed successor, so the open
// offers it its catalog) holding three records of one file — v1 of [0,16),
// then a truncate (header-only) whose header read will fail, then v2 written
// past the truncate's size at [4,20) — so the truncate is the record whose
// marker the open must not apply and whose bytes every read, Sync and Since
// of the file retries.
type unreadCrop struct {
	f        *assembledJournal
	file     FileID
	other    FileID
	name     string
	truncOff int64
}

func plantUnreadCrop(t *testing.T) *unreadCrop {
	t.Helper()
	return plantUnreadCropOf(t, fileOf(1), fileOf(1))
}

// plantUnreadCropOf is plantUnreadCrop with v1 written to v1File and v2 to
// v2File, so the crop's two unread records may belong to two files, and the
// truncate may be the one record of its own.
func plantUnreadCropOf(t *testing.T, v1File, v2File FileID) *unreadCrop {
	t.Helper()
	f := seededJournal(t)
	file := fileOf(1)
	b := raw.SegmentHeader{Identity: inspectIdentity, ID: 2}.Bytes()

	write := func(file FileID, seq, counter uint64, off, n int64, pattern byte) int64 {
		at := int64(len(b))
		p := make([]byte, n)
		for i := range p {
			p[i] = pattern
		}
		r := raw.Record{Kind: 1, FileID: file.Bytes(), Offset: uint64(off), Length: uint64(n),
			Seq: seq, Version: raw.Version{Counter: counter}, Tag: 1,
			Write: &raw.WriteBody{MTime: 1, Payload: p}}
		r.Identity, r.Segment, r.RecordOffset = inspectIdentity, 2, uint32(at)
		b = append(b, r.Bytes()...)
		return at
	}
	v1At := write(v1File, 100, 1, 0, 16, 0x11)

	truncAt := len(b)
	trunc := raw.Record{Kind: 4, FileID: file.Bytes(), Offset: 6, Length: 0, // truncate to 6
		Seq: 101, Version: raw.Version{Counter: 2}, Tag: 1}
	trunc.Identity, trunc.Segment, trunc.RecordOffset = inspectIdentity, 2, uint32(truncAt)
	b = append(b, trunc.Bytes()...)

	v2At := write(v2File, 102, 3, 4, 16, 0x22) // v2 over [4,20), past the truncate's size

	ents := [][raw.CatalogEntrySize]byte{
		raw.Entry{FileID: v1File.Bytes(), Offset: 0, RecordOffset: uint32(v1At), Length: 16,
			Seq: 100, Version: raw.Version{Counter: 1}, Kind: 1, Tag: 1}.Bytes(),
		raw.Entry{FileID: file.Bytes(), Offset: 6, RecordOffset: uint32(truncAt), Length: 0,
			Seq: 101, Version: raw.Version{Counter: 2}, Kind: 4, Tag: 1}.Bytes(),
		raw.Entry{FileID: v2File.Bytes(), Offset: 4, RecordOffset: uint32(v2At), Length: 16,
			Seq: 102, Version: raw.Version{Counter: 3}, Kind: 1, Tag: 1}.Bytes(),
	}
	markerOff := len(b)
	b = append(b, raw.SealMarker{Identity: inspectIdentity, Segment: 2, Offset: uint64(markerOff)}.Bytes()...)
	for _, e := range ents {
		b = append(b, e[:]...)
	}
	b = append(b, raw.Trailer(1, uint64(markerOff+raw.SealMarkerSize), ents...)...)

	name := format.SegmentName(2)
	wf, err := f.seam.Create(name)
	if err != nil {
		t.Fatalf("create the segment: %v", err)
	}
	if _, err := wf.WriteAt(b, 0); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := errors.Join(wf.Sync(), wf.Close(), f.seam.SyncDir()); err != nil {
		t.Fatalf("plant %s: %v", name, err)
	}

	// A successor names segment 2, so the open offers segment 2 its catalog —
	// the path whose per-entry header read the fixture's fault arms at. Its
	// one record is another file's, so nothing else of the file's is gated.
	other := fileOf(2)
	succ := raw.SegmentHeader{Identity: inspectIdentity, ID: 3, Predecessor: 2}.Bytes()
	r3 := raw.Record{Kind: 1, FileID: other.Bytes(), Offset: 0, Length: 8,
		Seq: 103, Version: raw.Version{Counter: 4}, Tag: 1,
		Write: &raw.WriteBody{MTime: 1, Payload: make([]byte, 8)}}
	r3.Identity, r3.Segment, r3.RecordOffset = inspectIdentity, 3, uint32(len(succ))
	succ = append(succ, r3.Bytes()...)
	name3 := format.SegmentName(3)
	wf3, err := f.seam.Create(name3)
	if err != nil {
		t.Fatalf("create the successor: %v", err)
	}
	if _, err := wf3.WriteAt(succ, 0); err != nil {
		t.Fatalf("write %s: %v", name3, err)
	}
	if err := errors.Join(wf3.Sync(), wf3.Close(), f.seam.SyncDir()); err != nil {
		t.Fatalf("plant %s: %v", name3, err)
	}
	return &unreadCrop{f: f, file: file, other: other, name: name, truncOff: int64(truncAt)}
}

// truncHeaderOrdinal measures the truncate's own header read's one-based
// place among the reads of its segment's name, over a fresh, unfaulted open
// wrapped in the read recorder: the catalog reads each entry's header at its
// slot, and the fault that arms at this ordinal fails the truncate's slot
// and every read of the name after it.
func (c *unreadCrop) truncHeaderOrdinal(t *testing.T) int {
	t.Helper()
	measured := newEveryReadJournalFS(c.f.seam.FS())
	opts := c.f.opts(nil)
	opts = append(opts, WithStorage(measured))
	j, err := Open(context.Background(), c.f.dir, Version{}, c.f.id, nil, opts...)
	if err != nil {
		t.Fatalf("the measuring open: %v", err)
	}
	if err := j.Close(); err != nil && !errors.Is(err, ErrClosed) {
		t.Fatalf("close the measuring journal: %v", err)
	}
	// The fault counts only the calls the rule matches — reads of this
	// segment's name, from the first — so the ordinal is the place of that
	// read among the segment's own reads, 1-based.
	ordinal, seen := 0, 0
	for _, one := range measured.reads() {
		if one.name != c.name {
			continue
		}
		seen++
		if one.off == c.truncOff && one.n == format.RecordHeaderSize {
			ordinal = seen // the last read of the truncate's whole header
		}
	}
	if ordinal == 0 {
		t.Fatalf("the measuring open made no read of the truncate's slot, want the catalog's header read among the segment's reads")
	}
	return ordinal
}

// openUnread opens the crop with the truncate's own header read failing —
// the record held unread by the catalog; every read of the segment from that
// ordinal on fails, so the record's serving-time reads fail too, and the
// gate the open seeds stands until clear() lifts it.
func (c *unreadCrop) open(t *testing.T, set func(*Settings)) (*Journal, *Handle) {
	t.Helper()
	if err := c.f.seam.Schedule(kit.FailingFrom(kit.OpRead, c.name, c.truncHeaderOrdinal(t), 0, syscall.EIO)); err != nil {
		t.Fatalf("fail the truncate's reads: %v", err)
	}
	j := c.f.publicOpen(t, set)
	withLimit(t, j)
	if r := j.Stats().Recovery; r.CatalogSegments == 0 {
		t.Fatalf("the open read the crop by scan, want the catalog its successor offers: %+v", r)
	}
	return j, shareOf(t, j, 1)
}

// clear lifts the read fault, so the record's next read answers.
func (c *unreadCrop) clear() {
	c.f.seam.SetFault(nil)
}

// everyReadJournalFS wraps one storage the journal's own options accept and
// records every read each of its files served, whatever the answer — the
// same recording lineage as the recovery tests' everyReadFS, over the public
// package's seams.
type everyReadJournalFS struct {
	storage.FS

	mu    sync.Mutex
	calls []observedRead
}

func newEveryReadJournalFS(inner storage.FS) *everyReadJournalFS {
	return &everyReadJournalFS{FS: inner}
}

// Open returns the wrapped storage's own file wrapped to record every read
// of it, whatever the answer.
func (e *everyReadJournalFS) Open(name string) (storage.File, error) {
	f, err := e.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return everyReadJournalFile{File: f, name: name, of: e}, nil
}

// reads returns every recorded read, in the order the calls were made.
func (e *everyReadJournalFS) reads() []observedRead {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

func (e *everyReadJournalFS) note(name string, off int64, n int64) {
	e.mu.Lock()
	e.calls = append(e.calls, observedRead{name: name, off: off, n: n})
	e.mu.Unlock()
}

// everyReadJournalFile forwards every call to the file the wrapper's storage
// served and records each read, whatever the answer: the count a fault
// schedule keys on counts the attempt itself.
type everyReadJournalFile struct {
	storage.File
	name string
	of   *everyReadJournalFS
}

func (f everyReadJournalFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	f.of.note(f.name, off, int64(len(p)))
	return n, err
}

type observedRead struct {
	name string
	off  int64
	n    int64
}

// writeUnreadReady writes p at off through h, waiting out a refusal for want
// of a spare — writeAtReady's shape, local to this file's fixtures.
func writeUnreadReady(t *testing.T, h *Handle, id FileID, off int64, p []byte) Version {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // backstop only; the wait is the settle
	defer cancel()
	for {
		v, err := h.WriteAt(ctx, id, off, p, 1)
		var ns *NoSpaceError
		if errors.As(err, &ns) && ns.Limit == LimitSpare {
			if werr := h.j.core.WaitSpares(ctx); werr != nil {
				t.Fatalf("WaitSpares after a write refused at the spare limit: %v", werr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("WriteAt: %v", err)
		}
		return v
	}
}

// TestOpenUnreadFileAtStart is RFC 28 section 4.2 A's "an unread file at
// start": the open succeeds over the unread header-only record; every read
// of its file fails with ErrUnreadable; the file still takes writes; and
// once the record reads, its truncate re-applies on the spot with no
// restart, so the file serves what its records then say.
func TestOpenUnreadFileAtStart(t *testing.T) {
	c := plantUnreadCrop(t)
	j, h := c.open(t, nil)
	file := c.file

	// The gate's answer: the read fails and serves nothing.
	p := make([]byte, 16)
	_, _, _, _, err := h.ReadAt(t.Context(), file, 0, p)
	if !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt of the unread file got err %v, want ErrUnreadable", err)
	}
	if !slices.Equal(p, make([]byte, 16)) {
		t.Errorf("the refused read touched the buffer, want it untouched")
	}
	// The same for Sync and Since, which name the file's unread record too.
	if _, err := h.Sync(t.Context(), file); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Sync of the unread file got err %v, want ErrUnreadable", err)
	}
	for ch, err := range h.Since(t.Context(), file, Version{}) {
		if err == nil {
			t.Fatalf("Since of the unread file yielded %+v, want the ErrUnreadable error yield", ch)
		}
		if !errors.Is(err, ErrUnreadable) {
			t.Fatalf("Since of the unread file got err %v, want ErrUnreadable", err)
		}
		break
	}
	// The file still takes writes: nothing here refuses a write.
	before := j.Stats().Counters.WrittenBytes
	writeUnreadReady(t, h, file, 40, payload(16))
	if j.Stats().Counters.WrittenBytes == before {
		t.Errorf("the write to the unread file counted nothing, want it taken")
	}

	// The gate lifts on the record's own read, with no restart: the read
	// retries the record, re-applies the truncate once its bytes verify, and
	// serves what the file's records then say — the truncate's marker cuts
	// v1's [6,16) away while the newer write that landed over the truncated
	// file still serves, precedence keeping it.
	c.clear()
	p = make([]byte, 16)
	n, missing, _, _, err := h.ReadAt(t.Context(), file, 0, p)
	if err != nil {
		t.Fatalf("ReadAt once the record read got err %v, want nil", err)
	}
	if n != 16 || len(missing) != 0 {
		t.Errorf("ReadAt once the record read served %d bytes with missing %+v, want 16 and none", n, missing)
	}
	want := append(append([]byte(nil), bytes.Repeat([]byte{0x11}, 4)...), bytes.Repeat([]byte{0x22}, 12)...)
	if !slices.Equal(p, want) {
		t.Errorf("the served bytes = %x, want v1 over [0,4) and the post-truncate write over [4,16): %x", p, want)
	}
	// Sync passes again once the file serves.
	if _, err := h.Sync(t.Context(), file); err != nil {
		t.Errorf("Sync once the record read: %v", err)
	}
	if s := j.Stats(); s.SuspectSegments != 0 {
		t.Errorf("SuspectSegments once the record read = %d, want 0", s.SuspectSegments)
	}
}

// want is the bytes TestOpenUnreadFileKeepsItsOrder's last read expects:
// v1 over [0,4) and the post-truncate write over [4,16).
var want = append(append([]byte(nil), bytes.Repeat([]byte{0x11}, 4)...), bytes.Repeat([]byte{0x22}, 12)...)

// TestOpenUnreadFileKeepsItsOrder is RFC 28 section 4.2 A's "an unread file
// keeps its order": a write landed after the unread record still names a
// version above it, a Sync naming the file fails with ErrUnreadable while
// the gate stands — the file's `applied` never passes the unread record — and
// once the record reads and its truncate applies, the write reads back whole
// over the truncated file, with nothing the truncate removed returning.
func TestOpenUnreadFileKeepsItsOrder(t *testing.T) {
	c := plantUnreadCrop(t)
	_, h := c.open(t, nil)
	file := c.file

	// The write is taken (the file takes writes).
	v := writeUnreadReady(t, h, file, 40, payload(16))
	if v.Compare(Version{Counter: 2}) <= 0 {
		t.Errorf("the write past the unread record got version %v, want one above the record's", v)
	}
	// A Sync naming the file fails with ErrUnreadable while the gate stands:
	// nothing of the file is answered stable past the unread record.
	if _, err := h.Sync(t.Context(), file); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Sync naming the unread file got err %v, want ErrUnreadable", err)
	}

	// The record reads: the order holds. The truncate applies below the
	// write's version, and the write's extent then reads back whole.
	c.clear()
	p := make([]byte, 16)
	n, missing, _, _, err := h.ReadAt(t.Context(), file, 40, p)
	if err != nil {
		t.Fatalf("ReadAt once the record read got err %v, want nil", err)
	}
	if n != 16 || len(missing) != 0 {
		t.Errorf("ReadAt of the write past the gate served %d bytes with missing %+v, want 16 and none", n, missing)
	}
	if !slices.Equal(p, payload(16)) {
		t.Errorf("the write past the truncate reads %x, want its own bytes", p)
	}
	// And the truncate's cut holds: v1's bytes past the truncated size never
	// return, so the read over [0,16) serves v1 below 6 and the post-
	// truncate writes above, never v1's removed tail.
	p2 := make([]byte, 16)
	n2, missing2, _, _, err := h.ReadAt(t.Context(), file, 0, p2)
	if err != nil {
		t.Fatalf("ReadAt over the truncated span: %v", err)
	}
	if n2 != 16 || len(missing2) != 0 || !slices.Equal(p2, want) {
		t.Errorf("ReadAt over [0,16) served %d bytes %x with missing %+v, want v1 below the size and the post-truncate write above", n2, p2, missing2)
	}
}

// armUnreadSyncedWrite plants the journal of the row that follows — W1
// then W2 of fileOf(1) over one extent in the catalogued, sealed segment 2,
// and the newest segment 3 holding a write of fileOf(2) and naming 2 its
// predecessor — and arms the fault that fails the catalog's read of W2's
// header and every read of segment 2 after it, so an open holds W2 unread.
func armUnreadSyncedWrite(t *testing.T) *assembledJournal {
	t.Helper()
	fixture := seededJournal(t)

	// Segment 2 — catalogued, sealed, successor-named below — holding W1
	// then W2 over the same extent, the newer superseding the older.
	w1 := rawRecordWrite(300, 1, 16, 0x11)
	w2 := rawRecordWrite(301, 2, 16, 0x22)
	offs := plantSealedAt(t, fixture.seam, inspectIdentity, 2, w1, w2)

	// Segment 3 — the successor, newest, unsealed — holding one record of
	// ANOTHER file (fileOf(2), not the gated one) and naming 2 as its
	// predecessor.
	o := rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))
	o.Identity = inspectIdentity
	o.Segment = 3
	o.RecordOffset = 48
	b3 := raw.SegmentHeader{Identity: inspectIdentity, ID: 3, Predecessor: 2}.Bytes()
	b3 = append(b3, o.Bytes()...)
	name3 := format.SegmentName(3)
	f3, err := fixture.seam.Create(name3)
	if err != nil {
		t.Fatalf("create the successor: %v", err)
	}
	if _, err := f3.WriteAt(b3, 0); err != nil {
		t.Fatalf("write the successor: %v", err)
	}
	if err := errors.Join(f3.Sync(), f3.Close(), fixture.seam.SyncDir()); err != nil {
		t.Fatalf("plant the successor: %v", err)
	}

	// The measuring open: find the catalog's own whole-header read of W2 —
	// at W2's slot offset, the second entry's slot — over an unfaulted
	// pass wrapped in the read recorder (the same rig every measured-arm
	// test in this file uses).
	name2 := format.SegmentName(2)
	w2off := int64(offs[1])
	measured := newEveryReadJournalFS(fixture.seam.FS())
	opts := fixture.opts(nil)
	opts = append(opts, WithStorage(measured))
	j, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, opts...)
	if err != nil {
		t.Fatalf("the measuring open: %v", err)
	}
	if err := j.Close(); err != nil && !errors.Is(err, ErrClosed) {
		t.Fatalf("close the measuring journal: %v", err)
	}
	place, seen := 0, 0
	for _, one := range measured.reads() {
		if one.name != name2 {
			continue
		}
		seen++
		if one.off == w2off && one.n == int64(96) {
			place = seen
		}
	}
	if place == 0 {
		t.Fatalf("the measuring open made no whole-header read of W2 at %d, want the catalog's", w2off)
	}

	// The fault, armed: the catalog's entry-header read of W2 fails — held
	// unread and fed on the entry's word — and every read of the name from
	// it serves nothing; the open succeeds over it.
	if err := fixture.seam.Schedule(kit.FailingFrom(kit.OpRead, name2, place, 0, syscall.EIO)); err != nil {
		t.Fatalf("arm the W2 fault: %v", err)
	}
	return fixture
}

// TestAUnreadSyncedWriteGatesTheFileUntilItReads is row 1977's F half at the
// open tier — the round's centerpiece, assembled from the pieces the earlier
// fences already proved workable: a SYNCED WRITE W2 in a CATALOGUED,
// non-newest segment (a successor names it, so the open offers its catalog,
// whose only read of the record is its entry-header slot), an older write
// W1 of the same file beneath it, and a measured OpRead fault armed at the
// entry-header read's own place — the plant select_dead_test.go proved
// stable. The open then holds the record unread and FEEDS it on its entry's
// word (the OpenFed Content ref, the only arm RFC 28 allows — never serving
// W1 under it). Over the served journal: ReadAt of the extent answers
// ErrUnreadable with the sentinel buffer untouched (W1's bytes never
// return); Sync naming the file fails ErrUnreadable; the OTHER file's read
// serves; the fault lifts and the very next ReadAt serves W2's bytes, no
// reopen.
func TestAUnreadSyncedWriteGatesTheFileUntilItReads(t *testing.T) {
	fixture := armUnreadSyncedWrite(t)
	file, other := fileOf(1), fileOf(2)
	j, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("the open over the unread synced write: %v", err)
	}
	t.Cleanup(func() {
		if err := j.Close(); err != nil && !errors.Is(err, ErrClosed) {
			t.Errorf("close the journal: %v", err)
		}
	})
	withLimit(t, j)
	h := shareOf(t, j, 1)

	// The gate over the SERVED journal: ReadAt of the superseded extent
	// answers ErrUnreadable, the sentinel bytes untouched (never W1
	// beneath it), and nothing was reported missing.
	p := bytes.Repeat([]byte{0xED}, 16)
	n, missing, _, _, err := h.ReadAt(t.Context(), file, 0, p)
	if !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt over the unread synced write got err %v (n %d, missing %v), want ErrUnreadable", err, n, missing)
	}
	if !bytes.Equal(p, bytes.Repeat([]byte{0xED}, 16)) {
		t.Errorf("the refused read touched the sentinel buffer: got %x, want it untouched (W1 must never serve under the gate)", p)
	}
	if len(missing) != 0 {
		t.Errorf("the refused read reported missing %v, want none: an unread extent is refused whole, never a hole", missing)
	}

	// Sync naming the gated file fails the same way.
	if _, err := h.Sync(t.Context(), file); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Sync naming the unread write's file got err %v, want ErrUnreadable", err)
	}

	// The other file serves through the same journal: the gate is F's
	// alone.
	p2 := make([]byte, 8)
	n2, missing2, _, _, err2 := h.ReadAt(t.Context(), other, 0, p2)
	if err2 != nil || n2 != 8 || len(missing2) != 0 || !bytes.Equal(p2, bytes.Repeat([]byte{0xcd}, 8)) {
		t.Fatalf("the other file's read got err %v n %d missing %v, want its own bytes whole", err2, n2, missing2)
	}

	// The fault lifts: the very next ReadAt retries the record, the device
	// answers, the ref clears, and W2 serves — never W1 — with no reopen.
	fixture.seam.SetFault(nil)
	p = bytes.Repeat([]byte{0xED}, 16)
	n, missing, _, _, err = h.ReadAt(t.Context(), file, 0, p)
	if err != nil || n != 16 || len(missing) != 0 {
		t.Fatalf("ReadAt once the device answered got err %v n %d missing %v, want W2's sixteen bytes", err, n, missing)
	}
	if !bytes.Equal(p, bytes.Repeat([]byte{0x22}, 16)) {
		t.Errorf("the served bytes = %x, want W2's 0x22 pattern, never W1's 0x11", p)
	}
	if s := j.Stats().SuspectSegments; s != 0 {
		t.Errorf("SuspectSegments once the read retried and cleared = %d, want 0", s)
	}
}

// rawRecordWrite builds one write record of the first test file: n bytes of
// `pattern` with mtime 1, its own sequence number and version, under tag 1
// (the share the open's handles attach).
func rawRecordWrite(seq, counter uint64, n int, pattern byte) raw.Record {
	return rawRecordWriteOf(seq, counter, n, pattern, fileOf(1))
}

// rawRecordWriteOf is rawRecordWrite for the file the caller names.
func rawRecordWriteOf(seq, counter uint64, n int, pattern byte, file FileID) raw.Record {
	payload := make([]byte, n)
	for i := range payload {
		payload[i] = pattern
	}
	// The row's records count as synced writes because their segment is
	// sealed (the seal's footer vouches for them whole): no tail proof
	// reads them at open, and the catalog pass is their only reader.
	r := raw.Record{Kind: 1, FileID: file.Bytes(), Offset: 0, Length: uint64(n),
		Seq: seq, Version: raw.Version{Counter: counter}, Tag: 1,
		Write: &raw.WriteBody{MTime: 1, Payload: payload}}
	return r
}

// TestVerifyBesideAnUnreadRecord pins the unread rule's half of the
// verification report (RFC 1 section 4.4 beside RFC 28 section 3.3): a
// journal holding a record no read could return — its segment suspect, its
// extents still claimed — answers Verify with neither an error nor a
// verdict, for the pass draws nothing over bytes the journal itself has
// already answered for; the whole journal's report stays empty (the journal
// is clean but for the unread record), and the suspect state the open
// seeded stands exactly as it stood, the pass having marked nothing.
func TestVerifyBesideAnUnreadRecord(t *testing.T) {
	c := plantUnreadCrop(t)
	j, _ := c.open(t, nil)

	if s := j.Stats(); s.SuspectSegments != 1 {
		t.Fatalf("precondition: the seeded journal holds %d suspect segments, want its one unread record's", s.SuspectSegments)
	}

	r, err := j.Inspect().Verify(t.Context())
	if err != nil {
		t.Fatalf("Verify beside an unread record: %v", err)
	}
	if len(r.Unsupported) != 0 || len(r.Unindexed) != 0 || r.FootprintMismatch != 0 || len(r.BadFooters) != 0 {
		t.Fatalf("a journal with an unread record reported a disagreement: unsupported=%d unindexed=%d mismatch=%d badfooters=%d",
			len(r.Unsupported), len(r.Unindexed), r.FootprintMismatch, len(r.BadFooters))
	}
	if s := j.Stats(); s.SuspectSegments != 1 {
		t.Fatalf("the suspect state changed under the pass: %d suspect segments, want the one it started with", s.SuspectSegments)
	}
	for _, seg := range j.Inspect().Segments() {
		if seg.Suspect && len(seg.UnreadRanges) == 0 {
			t.Fatalf("the suspect segment's unread ranges were cleared under the pass: %+v", seg)
		}
	}
}

// TestSegmentsNameTheFileOfAnUnreadRange holds the per-segment report's file
// half: for the suspect segment an open met two unread records of two files
// in — the truncate, whose header read failed but whose catalog entry names
// its file, and a write of another file after it — the report gives one file
// per unread range, each range carrying its own record's file in range order.
func TestSegmentsNameTheFileOfAnUnreadRange(t *testing.T) {
	second := fileOf(3)
	c := plantUnreadCropOf(t, fileOf(1), second)
	j, _ := c.open(t, nil)

	var found bool
	for _, seg := range j.Inspect().Segments() {
		if !seg.Suspect {
			continue
		}
		if len(seg.UnreadFiles) != len(seg.UnreadRanges) {
			t.Fatalf("segment %d reports %d unread files for %d unread ranges, want one per range", seg.ID, len(seg.UnreadFiles), len(seg.UnreadRanges))
		}
		found = true
		want := []FileID{c.file, second}
		if len(seg.UnreadRanges) != len(want) || seg.UnreadRanges[0].Off != c.truncOff {
			t.Fatalf("segment %d reports unread %+v, want the truncate's range at %d and the write after it", seg.ID, seg.UnreadRanges, c.truncOff)
		}
		for i, r := range seg.UnreadRanges {
			if got := seg.UnreadFiles[i]; got != want[i] {
				t.Errorf("unread range %+v of segment %d names file %x, want its record's file %x", r, seg.ID, got.Bytes(), want[i].Bytes())
			}
		}
	}
	if !found {
		t.Fatal("no segment reports unread ranges, want the crop's")
	}
}

// Files lists a file with an unread truncate, once, whether that record is all
// the journal has of it or the file holds a write too, and to its own share
// alone. It still does once the record reads, for the marker the truncate then
// leaves, so whoever walks Files after an open meets the file either way.
func TestFilesListsAFileWithAnUnreadTruncate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after FileID // the files of the writes around the truncate
	}{
		{"the truncate alone", fileOf(5), fileOf(6)},
		{"a write before it", fileOf(1), fileOf(6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := plantUnreadCropOf(t, tc.before, tc.after)
			j, h := c.open(t, nil)
			listed := func(h *Handle) (n int) {
				for id := range h.Files() {
					if id == c.file {
						n++
					}
				}
				return n
			}

			if n := listed(h); n != 1 {
				t.Errorf("Files lists the file %d times while its truncate is unread, want 1", n)
			}
			if n := listed(shareOf(t, j, 2)); n != 0 {
				t.Errorf("Files of another share lists the file %d times, want 0", n)
			}

			c.clear()
			for _, err := range h.Since(t.Context(), c.file, Version{}) {
				if err != nil {
					t.Fatalf("Since once the truncate reads: %v", err)
				}
			}
			if n := listed(h); n != 1 {
				t.Errorf("Files lists the file %d times once its truncate read, want 1", n)
			}
		})
	}
}
