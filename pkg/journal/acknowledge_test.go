package journal

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// segmentTwo names the whole of segment 2, the range an operator
// acknowledges in the rows below.
var segmentTwo = []SegmentRange{{Segment: 2, Off: 0, Len: 1 << 30}}

// ackParkEvents is room for the parks one acknowledgement reports, so a hook
// that records them never blocks the call.
const ackParkEvents = 8

// wantAcknowledgedLoss checks what an acknowledged unread W2 leaves in a
// journal: the extent reads missing and never W1 beneath it, Since yields its
// loss, no segment is suspect, and segment 2 is gone from the directory.
func wantAcknowledgedLoss(t *testing.T, fixture *assembledJournal, j *Journal, h *Handle) {
	t.Helper()
	file := fileOf(1)
	sentinel := bytes.Repeat([]byte{0xED}, 16)
	p := slices.Clone(sentinel)
	_, missing, _, _, err := h.ReadAt(t.Context(), file, 0, p)
	if err != nil {
		t.Fatalf("ReadAt of the acknowledged extent got err %v, want it read missing", err)
	}
	if !bytes.Equal(p, sentinel) {
		t.Fatalf("ReadAt of the acknowledged extent served %x, want nothing: never W1 under the lost W2", p)
	}
	if len(missing) != 1 || missing[0] != (Extent{Off: 0, Len: 16}) {
		t.Fatalf("ReadAt of the acknowledged extent reported missing %v, want the extent [0,16) whole", missing)
	}
	var lost bool
	for c, err := range h.Since(t.Context(), file, Version{}) {
		if err != nil {
			t.Fatalf("Since of the acknowledged file: %v", err)
		}
		if c.Kind == ChangeLoss && c.Extent == (Extent{Off: 0, Len: 16}) {
			lost = true
		}
	}
	if !lost {
		t.Fatalf("Since of the acknowledged file yields no loss over [0,16), want the acknowledged write's loss")
	}
	if s := j.Stats().SuspectSegments; s != 0 {
		t.Fatalf("SuspectSegments after the acknowledgement = %d, want 0", s)
	}
	wantRetired(t, fixture, 2)
}

// wantAckDropped checks that an acknowledgement's result lists exactly want as
// the files it dropped extents of, with those extents.
func wantAckDropped(t *testing.T, res AckResult, want ...AckDrop) {
	t.Helper()
	if !slices.EqualFunc(res.Dropped, want, func(a, b AckDrop) bool {
		return a.File == b.File && slices.Equal(a.Extents, b.Extents) && slices.Equal(a.Repairable, b.Repairable)
	}) {
		t.Fatalf("AckResult.Dropped = %+v, want %+v", res.Dropped, want)
	}
}

// An unread synced write the operator acknowledges on a serving journal reads
// as lost, never as the write it replaced, through a loss record of reason
// acknowledged that carries the synced flag, and its segment is retired
// before the call returns; a reopen finds nothing unread and still never
// serves the older write.
func TestAcknowledgeTurnsAnUnreadWriteIntoALoss(t *testing.T) {
	fixture := armUnreadSyncedWrite(t)
	j, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("open over the unread synced write: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	withLimit(t, j)
	h := shareOf(t, j, 1)
	gen := j.Stats().LossGeneration

	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if len(res.HoldFiles) != 0 || res.Unnamed {
		t.Fatalf("Acknowledge answered %+v, want no hold file and nothing unnamed", res)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: []Extent{{Off: 0, Len: 16}}})
	var ev *LossEvent
	for _, l := range j.Losses() {
		if l.File == fileOf(1) {
			ev = &l
		}
	}
	if ev == nil || ev.Reason != LossAcknowledged || !ev.Synced || ev.AtOpen {
		t.Fatalf("the acknowledged write's loss event = %+v, want reason acknowledged, synced, not the open's", ev)
	}
	if got := j.Stats().LossGeneration; got <= gen {
		t.Fatalf("the loss generation stayed at %d, want it raised past %d", got, gen)
	}
	wantAcknowledgedLoss(t, fixture, j, h)

	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	fixture.seam.SetFault(nil)
	j2, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("reopen after the acknowledgement: %v", err)
	}
	t.Cleanup(func() { _ = j2.Close() })
	withLimit(t, j2)
	wantAcknowledgedLoss(t, fixture, j2, shareOf(t, j2, 1))
}

// AcknowledgeUnreadable runs the same acknowledgement over a journal it opens
// and closes itself, its loss record drawn as the open's: a plain open
// afterwards finds nothing unread and never serves the older write.
func TestAcknowledgeUnreadableRetiresBeforeItReturns(t *testing.T) {
	fixture := armUnreadSyncedWrite(t)
	res, err := AcknowledgeUnreadable(t.Context(), fixture.dir, fixture.id, nil, segmentTwo, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable: %v", err)
	}
	if len(res.HoldFiles) != 0 || res.Unnamed {
		t.Fatalf("AcknowledgeUnreadable answered %+v, want no hold file and nothing unnamed", res)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: []Extent{{Off: 0, Len: 16}}})
	j, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("the plain open after the acknowledgement: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	withLimit(t, j)
	wantAcknowledgedLoss(t, fixture, j, shareOf(t, j, 1))
}

// A range holding no unread record changes nothing and answers nothing.
func TestAcknowledgeOfAReadableRangeDropsNothing(t *testing.T) {
	fixture := armUnreadSyncedWrite(t)
	fixture.seam.SetFault(nil)
	j, err := Open(context.Background(), fixture.dir, Version{}, fixture.id, nil, fixture.opts(nil)...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	withLimit(t, j)
	h := shareOf(t, j, 1)
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil || len(res.HoldFiles) != 0 || len(res.Dropped) != 0 {
		t.Fatalf("Acknowledge of a readable range = %+v, %v, want nothing", res, err)
	}
	p := make([]byte, 16)
	if _, missing, _, _, err := h.ReadAt(t.Context(), fileOf(1), 0, p); err != nil || len(missing) != 0 || !bytes.Equal(p, bytes.Repeat([]byte{0x22}, 16)) {
		t.Fatalf("ReadAt after acknowledging a readable range = %x, missing %v, %v, want W2's bytes", p, missing, err)
	}
	if slices.ContainsFunc(j.Losses(), func(l LossEvent) bool { return l.Reason == LossAcknowledged }) {
		t.Fatalf("acknowledging a readable range published an acknowledged loss")
	}
}

// unreadRangeFS fails every read of name that touches [off, end) with EIO
// while on is set, and passes every other call through to the wrapped
// storage: a fault over the real implementation that makes one record unread
// whatever order the journal reads in.
type unreadRangeFS struct {
	storage.FS
	r  *faultRange
	on *atomic.Bool
	// syncDir, while set, fails every directory sync with EIO.
	syncDir *atomic.Bool
	// writes, while set, fails the next write of a segment with EIO and
	// clears itself: one append the device refuses. A second refused segment
	// in a row would stop the stream and fail whatever runs after the fault.
	writes *atomic.Bool
	// pass, when set, lets that many reads touching the range through
	// before the fault fires: a header the scan reads whole whose later
	// read fails.
	pass *atomic.Int32
}

func (u unreadRangeFS) SyncDir() error {
	if u.syncDir != nil && u.syncDir.Load() {
		return syscall.EIO
	}
	return u.FS.SyncDir()
}

func (u unreadRangeFS) Open(name string) (storage.File, error) {
	f, err := u.FS.Open(name)
	if err != nil {
		return f, err
	}
	return unreadRangeFile{File: f, u: u, name: name}, nil
}

// Create wraps the files the journal creates too: a spare created under its
// temporary name serves the segment it becomes, under the same id.
func (u unreadRangeFS) Create(name string) (storage.File, error) {
	f, err := u.FS.Create(name)
	if err != nil {
		return f, err
	}
	return unreadRangeFile{File: f, u: u, name: name}, nil
}

type unreadRangeFile struct {
	storage.File
	u    unreadRangeFS
	name string
}

// faultRange is the range the fault fails, shared by every copy of the
// wrapper — the journal keeps its own — so a test can aim it once the
// journal runs.
type faultRange struct {
	mu       sync.Mutex
	name     string
	off, end int64
}

func (r *faultRange) set(name string, off, end int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.name, r.off, r.end = name, off, end
}

func (r *faultRange) get() (string, int64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.name, r.off, r.end
}

// sameID reports whether two of the journal's file names carry one id: the
// digits before the first dot.
func sameID(a, b string) bool {
	ia, ib := strings.IndexByte(a, '.'), strings.IndexByte(b, '.')
	return ia > 0 && ib > 0 && a[:ia] == b[:ib]
}

func (f unreadRangeFile) fails(p []byte, off int64) bool {
	if !f.u.on.Load() {
		return false
	}
	name, start, end := f.u.r.get()
	if !sameID(f.name, name) || off >= end || start >= off+int64(len(p)) {
		return false
	}
	return f.u.pass == nil || f.u.pass.Add(-1) < 0
}

func (f unreadRangeFile) ReadAt(p []byte, off int64) (int, error) {
	if f.fails(p, off) {
		return 0, syscall.EIO
	}
	return f.File.ReadAt(p, off)
}

func (f unreadRangeFile) WriteAt(p []byte, off int64) (int, error) {
	if f.u.writes != nil && strings.HasSuffix(f.name, ".seg") && f.u.writes.CompareAndSwap(true, false) {
		return 0, syscall.EIO
	}
	return f.File.WriteAt(p, off)
}

func (f unreadRangeFile) ReadAtDirect(p []byte, off int64) (int, error) {
	if f.fails(p, off) {
		return 0, syscall.EIO
	}
	return f.File.ReadAtDirect(p, off)
}

// ackPlant is a journal of segment 1, sealed and holding seg1 where any is
// given, segment 2 catalogued and sealed holding seg2, and segment 3 the
// newest holding seg3 and naming 2 its predecessor, whose record seg2[target]
// no read returns while fault is on.
type ackPlant struct {
	fixture *assembledJournal
	fault   atomic.Bool
	syncDir atomic.Bool
	writes  atomic.Bool
	fs      unreadRangeFS
}

func plantAck(t *testing.T, seg1, seg2 []raw.Record, target int, seg3 []raw.Record) *ackPlant {
	t.Helper()
	fixture := seededJournal(t)
	if len(seg1) > 0 {
		plantSealedAt(t, fixture.seam, inspectIdentity, 1, seg1...)
	}
	offs := plantSealedAt(t, fixture.seam, inspectIdentity, 2, seg2...)
	b3 := raw.SegmentHeader{Identity: inspectIdentity, ID: 3, Predecessor: 2}.Bytes()
	for _, r := range seg3 {
		r.Identity, r.Segment, r.RecordOffset = inspectIdentity, 3, uint32(len(b3))
		b3 = append(b3, r.Bytes()...)
	}
	f3, err := fixture.seam.Create(format.SegmentName(3))
	if err != nil {
		t.Fatalf("create the successor: %v", err)
	}
	if _, err := f3.WriteAt(b3, 0); err != nil {
		t.Fatalf("write the successor: %v", err)
	}
	if err := errors.Join(f3.Sync(), f3.Close(), fixture.seam.SyncDir()); err != nil {
		t.Fatalf("plant the successor: %v", err)
	}
	p := &ackPlant{fixture: fixture}
	p.fault.Store(true)
	p.fs = unreadRangeFS{FS: fixture.seam.FS(), r: &faultRange{}, on: &p.fault, syncDir: &p.syncDir, writes: &p.writes}
	p.fs.r.set(format.SegmentName(2), int64(offs[target]), int64(offs[target])+format.RecordHeaderSize)
	return p
}

// opts are the planted journal's options, its storage reached through the
// fault, set narrowing a setting.
func (p *ackPlant) opts(set func(*Settings)) []Option {
	return append(p.fixture.opts(set), WithStorage(p.fs))
}

// open opens the planted journal through the fault, its share 1 attached.
func (p *ackPlant) open(t *testing.T) (*Journal, *Handle) {
	t.Helper()
	return p.openWith(t)
}

// openWith is open with options appended to the planted journal's own.
func (p *ackPlant) openWith(t *testing.T, extra ...Option) (*Journal, *Handle) {
	t.Helper()
	opts := append(p.opts(nil), extra...)
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, opts...)
	if err != nil {
		t.Fatalf("open the planted journal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	withLimit(t, j)
	return j, shareOf(t, j, 1)
}

// openSettled opens the planted journal as open does, once the pool has made
// every spare, and returns settle: it waits for the pool to write nothing,
// so a fault set after it meets only the retirement's own sync. Call it again
// once an Acknowledge is parked, so a make that Acknowledge kicked, rolling a
// record onto a spare, lands before the fault.
func (p *ackPlant) openSettled(t *testing.T) (*Journal, func()) {
	t.Helper()
	var spares core.SparesWait
	opts := append(p.opts(nil), WithSparesReady(func(w core.SparesWait) { spares = w }))
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, opts...)
	if err != nil {
		t.Fatalf("open the planted journal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if spares == nil {
		t.Fatal("Open handed no spare-pool wait")
	}
	withLimit(t, j)
	shareOf(t, j, 1)
	wait := func(what string, f func(context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a backstop bound
		defer cancel()
		if err := f(ctx); err != nil {
			t.Fatalf("wait for the pool's %s: %v", what, err)
		}
	}
	wait("spares", spares.WaitSpares)
	return j, func() { wait("idle", spares.WaitIdle) }
}

// segmentTwoGone fails unless segment 2 has been retired.
func (p *ackPlant) segmentTwoGone(t *testing.T) {
	t.Helper()
	wantRetired(t, p.fixture, 2)
}

// wantRetired fails unless segment id has been retired: unlinked, or recycled
// as a spare whose header slot names no take.
func wantRetired(t *testing.T, fixture *assembledJournal, id core.SegmentID) {
	t.Helper()
	f, err := fixture.seam.FS().Open(format.SegmentName(id))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("open segment %d: %v", id, err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, format.SegmentHeaderSize)
	n, _ := f.ReadAt(b, 0)
	if !bytes.Equal(b[:n], make([]byte, n)) {
		t.Fatalf("segment %d still holds its header after the acknowledgement, want it retired before the call returned", id)
	}
}

// readBytes reads n bytes of id at off through h, failing on an error.
func readBytes(t *testing.T, h *Handle, id FileID, off int64, n int) ([]byte, []Extent) {
	t.Helper()
	p := bytes.Repeat([]byte{0xED}, n)
	_, missing, _, _, err := h.ReadAt(t.Context(), id, off, p)
	if err != nil {
		t.Fatalf("ReadAt(%v, %d, %d): %v", id, off, n, err)
	}
	return p, missing
}

func rawRemoval(kind uint8, seq, counter, off uint64) raw.Record {
	return raw.Record{Kind: kind, FileID: fileOf(1).Bytes(), Offset: off, Seq: seq, Version: raw.Version{Counter: counter}, Tag: 1}
}

// An acknowledged unread truncate drops every extent its file holds from a
// record of a lower version, each through its own acknowledged loss, and
// keeps a write of a higher version; the segment retires before the call
// returns and a reopen serves the same.
func TestAcknowledgeAnUnreadTruncateDropsOlderContent(t *testing.T) {
	old := rawRecordWrite(300, 3, 16, 0x11)
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	newer := rawRecordWrite(400, 7, 16, 0x77)
	newer.Offset = 32
	p := plantAck(t, nil, []raw.Record{old, truncate}, 1, []raw.Record{newer})
	j, h := p.open(t)

	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if len(res.HoldFiles) != 0 {
		t.Fatalf("Acknowledge named hold files %v, want none: no hold mark covers the file", res.HoldFiles)
	}
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: []Extent{{Off: 0, Len: 16}}})
	check := func(j *Journal, h *Handle) {
		t.Helper()
		if got, missing := readBytes(t, h, fileOf(1), 0, 8); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 8)) {
			t.Fatalf("the older write below the truncate read %x missing %v, want it dropped and read missing", got, missing)
		}
		if got, missing := readBytes(t, h, fileOf(1), 32, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x77}, 16)) {
			t.Fatalf("the newer write read %x missing %v, want its bytes kept", got, missing)
		}
		var lost bool
		for c, err := range h.Since(t.Context(), fileOf(1), Version{}) {
			if err != nil {
				t.Fatalf("Since: %v", err)
			}
			lost = lost || (c.Kind == ChangeLoss && c.Extent == (Extent{Off: 0, Len: 16}))
		}
		if !lost {
			t.Fatalf("Since yields no loss over the dropped [0,16), want the acknowledged drop's loss")
		}
	}
	check(j, h)
	p.segmentTwoGone(t)
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.fault.Store(false)
	j2, h2 := p.open(t)
	check(j2, h2)
}

// An acknowledged unread hold drops nothing and names its file in HoldFiles;
// an acknowledged unread stamp drops nothing and names nothing.
func TestAcknowledgeAnUnreadHoldOrStampDropsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     format.Kind
		wantHold bool
	}{
		{"hold", format.KindHold, true},
		{"stamp", format.KindStamp, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := rawRecordWrite(300, 1, 16, 0x22)
			rec := raw.Record{Kind: uint8(tc.kind), FileID: fileOf(1).Bytes(), Seq: 301, Version: raw.Version{Counter: 1}, Tag: 1, Cut: &raw.CutBody{Cut: 1}}
			p := plantAck(t, nil, []raw.Record{w, rec}, 1, []raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
			j, h := p.open(t)
			res, err := j.Acknowledge(t.Context(), segmentTwo)
			if err != nil {
				t.Fatalf("Acknowledge: %v", err)
			}
			if got := slices.Contains(res.HoldFiles, fileOf(1)); got != tc.wantHold || len(res.HoldFiles) > 1 {
				t.Fatalf("Acknowledge of an unread %s named hold files %v, want the file named %v", tc.name, res.HoldFiles, tc.wantHold)
			}
			if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x22}, 16)) {
				t.Fatalf("the file's write read %x missing %v after acknowledging its %s, want its bytes kept", got, missing, tc.name)
			}
			if slices.ContainsFunc(j.Losses(), func(l LossEvent) bool { return l.Reason == LossAcknowledged }) {
				t.Fatalf("acknowledging an unread %s published an acknowledged loss, want none", tc.name)
			}
			p.segmentTwoGone(t)
		})
	}
}

// Past the open reserve an acknowledgement before any share attaches defers
// each loss to the copy that retires the segment holding the dropped piece,
// and copies that segment before it retires the unread record's own: a plain
// open afterwards finds the loss on disk and never serves the dropped write.
func TestAcknowledgeUnreadableDefersPastTheOpenReserve(t *testing.T) {
	old := rawRecordWrite(200, 3, 16, 0x11)
	keep := rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{old, keep}, []raw.Record{truncate}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0xcd, fileOf(2))})
	// A headroom of one record keeps an open reserve of none: every loss of
	// the acknowledgement defers.
	narrow := func(s *Settings) { s.HeadroomRecords = 1 }
	res, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(narrow)...)
	if err != nil {
		t.Fatalf("AcknowledgeUnreadable: %v", err)
	}
	// A deferred loss is taken now and its record written by the retiring
	// copy: the extent is listed as dropped all the same.
	wantAckDropped(t, res, AckDrop{File: fileOf(1), Extents: []Extent{{Off: 0, Len: 16}}})
	for _, id := range []core.SegmentID{1, 2} {
		wantRetired(t, p.fixture, id)
	}
	p.fault.Store(false)
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 8)) {
		t.Fatalf("the older write below the truncate read %x missing %v after the reopen, want it dropped", got, missing)
	}
	if got, missing := readBytes(t, h, fileOf(2), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0xcd}, 8)) {
		t.Fatalf("the other file read %x missing %v, want its newest bytes kept", got, missing)
	}
	var lost bool
	for c, err := range h.Since(t.Context(), fileOf(1), Version{}) {
		if err != nil {
			t.Fatalf("Since: %v", err)
		}
		lost = lost || (c.Kind == ChangeLoss && c.Extent == (Extent{Off: 0, Len: 16}))
	}
	if !lost {
		t.Fatalf("Since after the reopen yields no loss over [0,16), want the deferred loss the copy wrote")
	}
}

// An acknowledged unread unmark drops nothing of its file, which serves again
// once the record is acknowledged.
func TestAcknowledgeAnUnreadUnmarkDropsNothing(t *testing.T) {
	w := rawRecordWrite(300, 1, 16, 0x22)
	unmark := rawRemoval(uint8(format.KindUnmark), 301, 1, 0)
	unmark.Length = 16
	p := plantAck(t, nil, []raw.Record{w, unmark}, 1, []raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
	j, h := p.open(t)
	if s := j.Stats().SuspectSegments; s != 1 {
		t.Fatalf("the open over the unread unmark counts %d suspect segments, want its one", s)
	}
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x22}, 16)) {
		t.Fatalf("the file's write read %x missing %v, want its bytes kept", got, missing)
	}
	p.segmentTwoGone(t)
}

// truncatePlant is the truncate row's journal: an older write and an unread
// truncate in segment 2, a newer write in segment 3. After the
// acknowledgement's drops segment 2 holds nothing, so its retirement is the
// direct one.
func truncatePlant(t *testing.T) *ackPlant {
	t.Helper()
	old := rawRecordWrite(300, 3, 16, 0x11)
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	newer := rawRecordWrite(400, 7, 16, 0x77)
	newer.Offset = 32
	return plantAck(t, nil, []raw.Record{old, truncate}, 1, []raw.Record{newer})
}

// claimRetirement takes segment 2's retirement claim before the
// acknowledgement runs — the claim the retirement worker takes in production
// over a segment it retires — so every retirement the acknowledgement tries
// meets it, and returns how to complete that retirement as the claim's holder
// would.
func claimRetirement(t *testing.T, j *Journal) (complete func()) {
	t.Helper()
	if _, _, err := j.core.Set().ClaimRetirement(2); err != nil {
		t.Fatalf("take the claim on segment 2: %v", err)
	}
	return func() {
		j.core.Set().Release(2)
		// The worker may take the released claim first; its own retirement
		// then answers the waiter, and this one answers ErrNotInSet.
		if _, err := retireUnclaimed(j); err != nil && !errors.Is(err, segment.ErrNotInSet) {
			t.Errorf("complete the claimed retirement: %v", err)
		}
	}
}

// retireUnclaimed retires segment 2, trying again while the worker holds the
// claim: its pass gives the claim back or retires the segment itself, and a
// segment the worker retired answers ErrNotInSet. It gives up with ErrClaimed
// after a minute, a backstop bound.
func retireUnclaimed(j *Journal) (segment.Retirement, error) {
	deadline := time.Now().Add(time.Minute)
	for {
		ret, err := j.core.Retire(2, segment.NotHeld)
		if !errors.Is(err, segment.ErrClaimed) || time.Now().After(deadline) {
			return ret, err
		}
		time.Sleep(time.Millisecond) // the poll's pause
	}
}

// An acknowledgement whose segment's retirement another path has claimed
// waits for that retirement rather than answering the segment standing, and
// answers once its directory sync has made the removal durable.
func TestAcknowledgeWaitsForARetirementAnotherPathClaimed(t *testing.T) {
	p := truncatePlant(t)
	j, _ := p.open(t)
	complete := claimRetirement(t, j)
	parked := make(chan struct{})
	var once sync.Once
	j.core.SetAckParked(func(core.SegmentID) { once.Do(func() { close(parked) }) })

	done := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(context.Background(), segmentTwo)
		done <- err
	}()
	select {
	case <-parked:
		complete()
	case err := <-done:
		t.Fatalf("Acknowledge answered %v while another path held segment 2's retirement, want it to wait for that retirement", err)
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge neither waited nor answered within a minute") // a backstop bound, no time the code waits on
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Acknowledge after the claimed retirement landed answered %v, want nil", err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge did not answer within a minute of the claimed retirement landing") // a backstop bound
	}
	p.segmentTwoGone(t)
}

// An acknowledgement parked on a claim is woken when the holder gives the
// claim up without retiring the segment: it looks again and retires the
// segment itself, instead of waiting for a retirement that is not coming.
func TestAcknowledgeWakesWhenAClaimIsReleasedWithoutRetirement(t *testing.T) {
	p := truncatePlant(t)
	j, _ := p.open(t)
	if _, _, err := j.core.Set().ClaimRetirement(2); err != nil {
		t.Fatalf("take the claim on segment 2: %v", err)
	}
	// Hold the worker off: this row is about the give-up alone.
	j.core.HoldRetirements()
	parked := make(chan struct{})
	var once sync.Once
	j.core.SetAckParked(func(core.SegmentID) { once.Do(func() { close(parked) }) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(ctx, segmentTwo)
		done <- err
	}()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("Acknowledge answered %v while another path held segment 2's claim, want it to wait", err)
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
	}

	// The holder gives the claim up without retiring the segment.
	j.core.Set().ReleaseAbandoned(2)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Acknowledge after the claim was released without a retirement answered %v, want nil", err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge did not answer within a minute of the claim being released without a retirement") // a backstop bound
	}
	p.segmentTwoGone(t)
}

// An acknowledgement waiting on another path's retirement is woken by the
// journal's close, even under a context that never ends.
func TestAcknowledgeWaitingOnAClaimIsWokenByClose(t *testing.T) {
	p := truncatePlant(t)
	j, _ := p.open(t)
	claimRetirement(t, j)
	parked := make(chan struct{})
	var once sync.Once
	j.core.SetAckParked(func(core.SegmentID) { once.Do(func() { close(parked) }) })

	done := make(chan error, 1)
	go func() {
		_, err := j.Acknowledge(context.Background(), segmentTwo)
		done <- err
	}()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("Acknowledge answered %v before waiting on the claimed retirement", err)
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
	}
	go func() { _ = j.Close() }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Acknowledge woken by the close answered %v, want ErrClosed", err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge waiting on a claim was not woken by the journal's close within a minute") // a backstop bound
	}
}

// An acknowledgement whose retirement's directory sync fails answers the
// failure, never success: the unlink is not durable, and a crash could bring
// the unread record's segment back. Both retirements the call can meet are
// held to it, each run once the pool has made every spare so the fault meets
// the retirement's sync alone: its own, and another path's it waited on.
func TestAcknowledgeAnswersARetirementWhoseSyncFailed(t *testing.T) {
	const want = "directory sync failed"
	t.Run("its own retirement", func(t *testing.T) {
		p := truncatePlant(t)
		j, settle := p.openSettled(t)
		settle()
		p.syncDir.Store(true)
		_, err := j.Acknowledge(t.Context(), segmentTwo)
		p.syncDir.Store(false)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Acknowledge over its own retirement whose directory sync failed answered %v, want %q", err, want)
		}
	})
	t.Run("another path's retirement it waited on", func(t *testing.T) {
		p := truncatePlant(t)
		j, settle := p.openSettled(t)
		complete := claimRetirement(t, j)
		parked := make(chan struct{})
		var once sync.Once
		j.core.SetAckParked(func(core.SegmentID) { once.Do(func() { close(parked) }) })
		done := make(chan error, 1)
		go func() {
			_, err := j.Acknowledge(context.Background(), segmentTwo)
			done <- err
		}()
		select {
		case <-parked:
		case err := <-done:
			t.Fatalf("Acknowledge answered %v before waiting on the claimed retirement", err)
		case <-time.After(time.Minute):
			t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
		}
		// The ack's own appends may have kicked a make: let it land first,
		// so the fault meets the retirement's sync alone.
		settle()
		// The fault stands until the call answers: whichever path's
		// retirement takes the released claim — this one's, or the worker's
		// — must meet it.
		p.syncDir.Store(true)
		complete()
		select {
		case err := <-done:
			p.syncDir.Store(false)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Acknowledge over the waited retirement whose directory sync failed answered %v, want %q", err, want)
			}
		case <-time.After(time.Minute):
			t.Fatalf("Acknowledge did not answer within a minute of the retirement landing") // a backstop bound
		}
	})
	t.Run("another path's retirement landing while the call waits for pending records", func(t *testing.T) {
		p := truncatePlant(t)
		j, settle := p.openSettled(t)
		h := shareOf(t, j, 1)
		// File 3 lands on the stream file 2 did not take: its unsynced record
		// is pending on a segment whose sync the hold parks, so the call's
		// wait for pending records blocks there.
		writeAtReady(t, h, fileOf(2), 0, []byte{0x22})
		writeAtReady(t, h, fileOf(3), 0, []byte{0x33})
		es, err := j.Inspect().File(fileOf(3))
		if err != nil || len(es) == 0 {
			t.Fatalf("inspect file 3 = %v, %v; want its entry", es, err)
		}
		hold := p.fixture.seam.Hold(t, kit.OpSync, format.SegmentName(es[0].Location.Segment))
		complete := claimRetirement(t, j)
		parked := make(chan struct{})
		var once sync.Once
		j.core.SetAckParked(func(core.SegmentID) { once.Do(func() { close(parked) }) })
		done := make(chan error, 1)
		go func() {
			_, err := j.Acknowledge(context.Background(), segmentTwo)
			done <- err
		}()
		select {
		case <-hold.Reached(): // the call waits for the pending record
		case <-parked: // the call waits on the claim
		case err := <-done:
			t.Fatalf("Acknowledge answered %v before waiting", err)
		case <-time.After(time.Minute):
			t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
		}
		settle()
		p.syncDir.Store(true)
		complete()
		hold.Release()
		select {
		case err := <-done:
			p.syncDir.Store(false)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Acknowledge over a retirement whose directory sync failed during its wait for pending records answered %v, want %q", err, want)
			}
		case <-time.After(time.Minute):
			t.Fatalf("Acknowledge did not answer within a minute of the retirement landing") // a backstop bound
		}
	})
	// A claim released during the settle wait wakes the call but is not the
	// retirement's answer: the retirement that follows still answers it,
	// failed directory sync or durable alike, and the call answers once.
	for _, tc := range []struct {
		name    string
		failDir bool
	}{
		{"a claim released during the settle wait, then a retirement whose directory sync failed", true},
		{"a claim released during the settle wait, then a durable retirement", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := truncatePlant(t)
			j, settle := p.openSettled(t)
			h := shareOf(t, j, 1)
			writeAtReady(t, h, fileOf(2), 0, []byte{0x22})
			writeAtReady(t, h, fileOf(3), 0, []byte{0x33})
			es, err := j.Inspect().File(fileOf(3))
			if err != nil || len(es) == 0 {
				t.Fatalf("inspect file 3 = %v, %v; want its entry", es, err)
			}
			hold := p.fixture.seam.Hold(t, kit.OpSync, format.SegmentName(es[0].Location.Segment))
			if _, _, err := j.core.Set().ClaimRetirement(2); err != nil {
				t.Fatalf("take the claim on segment 2: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := j.Acknowledge(context.Background(), segmentTwo)
				done <- err
			}()
			select {
			case <-hold.Reached(): // the call waits for the pending record
			case err := <-done:
				t.Fatalf("Acknowledge answered %v before waiting for the pending record", err)
			case <-time.After(time.Minute):
				t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
			}
			settle()
			// The release the worker's requeue reports, then the retirement.
			// The fault stands before the release: the worker may take the
			// released claim and retire the segment itself, and its
			// retirement must meet the same directory sync. Retire then
			// answers ErrNotInSet, and the call's answer is the check.
			p.syncDir.Store(tc.failDir)
			j.core.Set().ReleaseAbandoned(2)
			ret, rerr := retireUnclaimed(j)
			p.syncDir.Store(false)
			if !errors.Is(rerr, segment.ErrNotInSet) && (rerr != nil || ret.Durable == tc.failDir) {
				t.Fatalf("Retire(2) = %+v, %v; want it to land with Durable %v, or the worker's retirement to have taken it", ret, rerr, !tc.failDir)
			}
			hold.Release()
			var got error
			select {
			case got = <-done:
			case <-time.After(time.Minute):
				t.Fatalf("Acknowledge did not answer within a minute of the retirement") // a backstop bound
			}
			switch {
			case tc.failDir && (got == nil || !strings.Contains(got.Error(), want)):
				t.Fatalf("Acknowledge over a retirement whose directory sync failed after a claim release answered %v, want %q", got, want)
			case !tc.failDir && got != nil:
				t.Fatalf("Acknowledge over a durable retirement after a claim release answered %v, want nil", got)
			}
		})
	}
	t.Run("a retirement whose answer lands after the settle wait ends", func(t *testing.T) {
		p := truncatePlant(t)
		j, settle := p.openSettled(t)
		h := shareOf(t, j, 1)
		writeAtReady(t, h, fileOf(2), 0, []byte{0x22})
		writeAtReady(t, h, fileOf(3), 0, []byte{0x33})
		es, err := j.Inspect().File(fileOf(3))
		if err != nil || len(es) == 0 {
			t.Fatalf("inspect file 3 = %v, %v; want its entry", es, err)
		}
		hold := p.fixture.seam.Hold(t, kit.OpSync, format.SegmentName(es[0].Location.Segment))
		// The retirement of segment 2 pauses once the set has given the
		// segment up and before it reports its failed directory sync.
		unlinked := make(chan struct{})
		answer := make(chan struct{})
		var pause sync.Once
		j.core.Retirer().SetBeforeAnswer(func(id core.SegmentID) {
			if id == 2 {
				pause.Do(func() { close(unlinked); <-answer })
			}
		})
		freeAnswer := sync.OnceFunc(func() { close(answer) })
		t.Cleanup(freeAnswer)
		complete := claimRetirement(t, j)
		parked := make(chan struct{}, ackParkEvents)
		j.core.SetAckParked(func(core.SegmentID) {
			select {
			case parked <- struct{}{}:
			default:
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := j.Acknowledge(context.Background(), segmentTwo)
			done <- err
		}()
		viaPark := false
		select {
		case <-hold.Reached(): // the call waits for the pending record
		case <-parked: // the call waits on the claim
			viaPark = true
		case err := <-done:
			t.Fatalf("Acknowledge answered %v before waiting", err)
		case <-time.After(time.Minute):
			t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
		}
		settle()
		p.syncDir.Store(true)
		go complete()
		select {
		case <-unlinked:
		case <-time.After(time.Minute):
			t.Fatalf("the retirement of segment 2 never left the set within a minute") // a backstop bound
		}
		hold.Release()
		// The call ends its settle wait and looks at a segment already gone:
		// it answers at once, or parks for the retirement's answer.
		var got error
		answered := false
		if !viaPark {
			select {
			case got = <-done:
				answered = true
			case <-parked:
			case <-time.After(time.Minute):
				t.Fatalf("Acknowledge neither answered nor waited within a minute of the segment leaving the set") // a backstop bound
			}
		}
		freeAnswer()
		if !answered {
			select {
			case got = <-done:
			case <-time.After(time.Minute):
				t.Fatalf("Acknowledge did not answer within a minute of the retirement's answer") // a backstop bound
			}
		}
		p.syncDir.Store(false)
		if got == nil || !strings.Contains(got.Error(), want) {
			t.Fatalf("Acknowledge over a retirement whose failed directory sync was reported after the settle wait answered %v, want %q", got, want)
		}
	})
}

// ackBehindAClaim starts Acknowledge of segment two while another path holds
// its retirement claim, runs enter either as the wait starts (after false,
// inside the parked hook, before the call blocks) or once the call is
// parked, and returns the channel the call answers on.
func ackBehindAClaim(t *testing.T, enter func(*Journal), after bool) (*Journal, <-chan error) {
	t.Helper()
	p := truncatePlant(t)
	j, _ := p.open(t)
	claimRetirement(t, j)

	parked := make(chan struct{})

	var once sync.Once

	j.core.SetAckParked(func(core.SegmentID) {
		once.Do(func() {
			if !after {
				enter(j)
			}

			close(parked)
		})
	})

	done := make(chan error, 1)

	go func() {
		_, err := j.Acknowledge(context.Background(), segmentTwo)
		done <- err
	}()

	select {
	case <-parked:
	case err := <-done:
		select {
		case <-parked:
			// The call parked and answered before this select ran.
			done <- err
		default:
			t.Fatalf("Acknowledge answered %v before waiting on the claimed retirement", err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Acknowledge never waited within a minute") // a backstop bound
	}

	if after {
		enter(j)
	}

	return j, done
}

// An acknowledgement waiting on another path's retirement answers when the
// journal turns read-only, under a context that never ends and with no close:
// a read-only journal runs no retirement, so the wait would never end. It
// names the segment and wraps ErrJournalReadOnly and the cause.
func TestAcknowledgeWaitingOnAClaimAnswersReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after bool
	}{
		{name: "entered while parked", after: true},
		{name: "entered as the wait starts", after: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := errors.New("the device failed")
			enter := func(j *Journal) { j.core.Durability().Enter(cause) }

			j, done := ackBehindAClaim(t, enter, tc.after)
			select {
			case err := <-done:
				if !errors.Is(err, ErrJournalReadOnly) {
					t.Fatalf("Acknowledge = %v, want it to wrap ErrJournalReadOnly", err)
				}

				if !errors.Is(err, cause) {
					t.Fatalf("Acknowledge = %v, want it to wrap the cause %v", err, cause)
				}

				if !strings.Contains(err.Error(), "segment 2") {
					t.Fatalf("Acknowledge = %q, want it to name segment 2", err)
				}

				if _, err := j.core.Set().State(2); err != nil {
					t.Fatalf("segment 2 after the answer: %v, want it still in the set", err)
				}
			case <-time.After(time.Minute):
				// a backstop bound, no time the code waits on
				t.Fatalf("Acknowledge did not answer within a minute of the switch")
			}
		})
	}
}

// A file whose dropped extent lies at or below a live hold mark is named in
// HoldFiles: a readable hold of the file at a version at or above the older
// write the acknowledged truncate drops.
func TestAcknowledgeNamesTheFileADropUnderAHoldMarkTouches(t *testing.T) {
	old := rawRecordWrite(300, 3, 16, 0x11)
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	hold := raw.Record{Kind: uint8(format.KindHold), FileID: fileOf(1).Bytes(), Seq: 400, Version: raw.Version{Counter: 4}, Tag: 1, Cut: &raw.CutBody{Cut: 1}}
	p := plantAck(t, nil, []raw.Record{old, truncate}, 1, []raw.Record{hold})
	j, _ := p.open(t)
	if marks := j.core.Index().HoldMarks(fileOf(1)); len(marks) == 0 {
		t.Fatalf("the open rebuilt no hold mark of the file from its readable hold record")
	}
	res, err := j.Acknowledge(t.Context(), segmentTwo)
	if err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !slices.Equal(res.HoldFiles, []FileID{fileOf(1)}) {
		t.Fatalf("Acknowledge named hold files %v, want the file whose dropped extent lies under its live hold mark", res.HoldFiles)
	}
}

// An acknowledged unread unmark clears the offloaded bit of every extent of
// its file: an extent a readable offloaded record marked reads dirty after.
func TestAcknowledgeAnUnreadUnmarkClearsTheOffloadedBits(t *testing.T) {
	// The readable offloaded record sets the bit, and the unread unmark's
	// effect waits for the acknowledgement: only its rule clears the bit.
	w := rawRecordWrite(300, 1, 16, 0x22)
	unmark := rawRemoval(uint8(format.KindUnmark), 301, 1, 0)
	unmark.Length = 16
	off := raw.Record{Kind: uint8(format.KindOffloaded), FileID: fileOf(1).Bytes(), Offset: 0, Length: 16, Seq: 302, Version: raw.Version{Counter: 1}, Tag: 1}
	p := plantAck(t, nil, []raw.Record{w, unmark, off}, 1, []raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
	j, _ := p.open(t)
	offloaded := func() bool {
		es, err := j.Inspect().File(fileOf(1))
		if err != nil {
			t.Fatalf("inspect the file: %v", err)
		}
		return slices.ContainsFunc(es, func(e IndexEntry) bool { return e.Offloaded })
	}
	if !offloaded() {
		t.Fatalf("the open rebuilt no offloaded bit from the readable offloaded record")
	}
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if offloaded() {
		t.Fatalf("an extent of the file still carries its offloaded bit after its unread unmark was acknowledged, want every bit cleared")
	}
	// The clearing survives a restart: the offloaded record that set the
	// bit is still on disk, so only a record the acknowledgement appended
	// can clear it again.
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.fault.Store(false)
	j, _ = p.open(t)
	if offloaded() {
		t.Fatalf("after a restart an extent of the file carries its offloaded bit again, want the acknowledged unread unmark's clearing to survive: nothing else clears what the offloaded record sets")
	}
}

// An acknowledgement's unread unmark clears a bit only once its record
// reached the disk: a fault that fails the recorded append leaves the bit
// stand, so the retry the fault freed collects it again and writes the
// record it failed to write, and a restart replays a clearing that reached
// the disk. A clear that ran before its record left the bit stand nowhere:
// the first, failed call cleared it in memory, the retry collected nothing
// and answered over a clearing nothing on disk backs, and the restart read
// the bit set again by the offloaded record nothing outranked.
func TestAcknowledgeClearsAnUnreadUnmarksBitsOnlyAfterItsRecordIsDurable(t *testing.T) {
	// The readable offloaded record sets the bit, and the unread unmark's
	// effect waits for the acknowledgement: only its record clears the bit
	// durably.
	w := rawRecordWrite(300, 1, 16, 0x22)
	unmark := rawRemoval(uint8(format.KindUnmark), 301, 1, 0)
	unmark.Length = 16
	off := raw.Record{Kind: uint8(format.KindOffloaded), FileID: fileOf(1).Bytes(), Offset: 0, Length: 16, Seq: 302, Version: raw.Version{Counter: 1}, Tag: 1}
	p := plantAck(t, nil, []raw.Record{w, unmark, off}, 1, []raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
	j, _ := p.open(t)
	offloaded := func() bool {
		es, err := j.Inspect().File(fileOf(1))
		if err != nil {
			t.Fatalf("inspect the file: %v", err)
		}
		return slices.ContainsFunc(es, func(e IndexEntry) bool { return e.Offloaded })
	}
	if !offloaded() {
		t.Fatalf("the open rebuilt no offloaded bit from the readable offloaded record")
	}
	p.writes.Store(true) // the next segment write fails: the next segment's header, so the unmark record is never appended
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err == nil {
		t.Fatalf("the faulted acknowledgement answered nil, want its unmark record's append refused")
	}
	p.writes.Store(false)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("the acknowledgement's retry: %v", err)
	}
	if offloaded() {
		t.Fatalf("an extent of the file still carries its offloaded bit after the retried acknowledgement")
	}
	// A restart replays the winning word: the offloaded record sets the bit
	// and the acknowledgement's record, appended and waited for before one
	// bit cleared, clears it again. The retry that answered over a clearing
	// nothing on disk backed read the bit set again here.
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	j, _ = p.open(t)
	if offloaded() {
		t.Fatalf("after a restart an extent of the file carries its offloaded bit again, want the clearing the retry recorded to outlive it: the record was durable before the bit cleared")
	}
}

// Before any share attaches, an acknowledgement's loss records draw on the
// open reserve the open left, appended at once rather than deferred while
// the reserve holds them.
func TestAcknowledgeBeforeAShareAttachesDrawsTheOpenReserve(t *testing.T) {
	p := truncatePlant(t)
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(nil)...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	withLimit(t, j)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	var ev *LossEvent
	for _, l := range j.Losses() {
		if l.File == fileOf(1) && l.Reason == LossAcknowledged {
			ev = &l
		}
	}
	if ev == nil || !ev.AtOpen || ev.Deferred {
		t.Fatalf("the acknowledged drop's loss event = %+v, want one drawn on the open reserve: at open, appended, not deferred", ev)
	}
}

// An acknowledgement that defers a loss to another segment's copy keeps the
// unread record's segment standing until that copy has carried the loss:
// the retirement worker, reaching the segment once its record no longer
// holds it, finds it held, so a crash before the holder's copy syncs finds
// the unread record again and the content it removed never serves.
func TestAcknowledgeKeepsTheUnreadSegmentUntilItsDeferredLossesCopy(t *testing.T) {
	old := rawRecordWrite(200, 3, 16, 0x11)
	keep := rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{old, keep}, []raw.Record{truncate}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0xcd, fileOf(2))})
	// A headroom of one record keeps an open reserve of none: the drop of
	// the older write in segment 1 defers to segment 1's copy.
	narrow := func(s *Settings) { s.HeadroomRecords = 1 }
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(narrow)...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	withLimit(t, j)
	// The retirement worker's own decision, made at the worst point: every
	// acknowledged segment nothing holds is retired at once, and the power
	// is lost before the holder's copy can sync.
	j.core.SetAckBeforeHolders(func(segs []core.SegmentID) {
		for _, s := range segs {
			if !j.core.Liveness().Held(s) {
				if _, err := j.core.Retire(s, segment.NotHeld); err != nil {
					t.Errorf("the worker's retirement of segment %d: %v", s, err)
				}
			}
		}
		if err := p.fixture.seam.Crash(); err != nil {
			t.Errorf("crash: %v", err)
		}
	})
	_, _ = j.Acknowledge(t.Context(), segmentTwo) // a call the crash took; what it answers means nothing
	_ = j.Close()

	// The crash closed every file the seam served: the reopen reaches the
	// directory through the seam's storage as it is now.
	p.fault.Store(false)
	p.fs.FS = p.fixture.seam.FS()
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 8, 8); len(missing) == 0 && bytes.Equal(got, bytes.Repeat([]byte{0x11}, 8)) {
		t.Fatalf("after a crash inside the acknowledgement, the bytes the unread truncate removed serve again: %x", got)
	}
}

// tailPlant is a journal whose newest segment 3 holds seg3, with its
// record seg3[target] read by the open's scan and failing the unproven
// tail's proof read after: a record of the tail held unread with the header
// the scan verified. The open reads that header slot four times before the
// proof's read, which the fault then fails: the plant checks the record was
// held so, and fails naming the count should the open's reads change.
func tailPlant(t *testing.T, seg2 []raw.Record, seg3 []raw.Record, target int) *ackPlant {
	t.Helper()
	p := plantAck(t, nil, seg2, 0, seg3)
	off := int64(format.SegmentHeaderSize)
	for _, r := range seg3[:target] {
		r.Identity, r.Segment, r.RecordOffset = inspectIdentity, 3, uint32(off)
		off += int64(len(r.Bytes()))
	}
	var pass atomic.Int32
	pass.Store(4)
	p.fs.r.set(format.SegmentName(3), off, off+format.RecordHeaderSize)
	p.fs.pass = &pass
	return p
}

// wantTailHeld fails unless the planted tail record is held unread with its
// kind.
func wantTailHeld(t *testing.T, j *Journal, kind format.Kind) {
	t.Helper()
	refs := j.core.Unread().Refs(3)
	if len(refs) != 1 || refs[0].Record != kind {
		t.Fatalf("the open holds unread %+v in segment 3, want the planted %v alone: the open's reads of the tail changed, so the plant's count of passing reads must follow them", refs, kind)
	}
}

// An acknowledged unread forget drops every extent of its tag, each through
// its own acknowledged loss: a forget carries no version, so a write of the
// tag above it goes too. Another tag's file keeps its bytes. The scan read
// the forget's header whole before its proof read failed, so the open
// applied it to what lay below it: the write of the tag above it is what
// the acknowledgement alone drops.
func TestAcknowledgeAnUnreadForgetDropsItsTag(t *testing.T) {
	other := rawRecordWriteOf(301, 2, 8, 0x33, fileOf(2))
	other.Tag = 2
	forget := raw.Record{Kind: uint8(format.KindForget), Seq: 400, Tag: 1}
	above := rawRecordWrite(401, 5, 16, 0x55)
	p := tailPlant(t, []raw.Record{other}, []raw.Record{forget, above}, 0)
	j, h := p.open(t)
	h2 := shareOf(t, j, 2)
	wantTailHeld(t, j, format.KindForget)
	// The unread forget gates its tag, so the write above it is seen in the
	// index, not through a read.
	if !slices.ContainsFunc(j.core.Index().FileEntries(fileOf(1)), func(e index.Entry) bool { return e.Kind == index.EntryHeld }) {
		t.Fatalf("before the acknowledgement the index holds no piece of the tag's write above the forget")
	}

	if _, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: 3, Off: 0, Len: format.SegmentHeaderSize + format.RecordHeaderSize}}); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 1 || !bytes.Equal(got, bytes.Repeat([]byte{0xED}, 16)) {
		t.Fatalf("the forgotten tag's write read %x missing %v, want it dropped", got, missing)
	}
	if !slices.ContainsFunc(j.Losses(), func(l LossEvent) bool {
		return l.File == fileOf(1) && l.Reason == LossAcknowledged && l.Synced
	}) {
		t.Fatalf("no acknowledged loss names the forgotten tag's write: %+v", j.Losses())
	}
	if got, missing := readBytes(t, h2, fileOf(2), 0, 8); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 8)) {
		t.Fatalf("the other tag's write read %x missing %v, want its bytes kept", got, missing)
	}
}

// An acknowledged unread reconcile record is appended again under its own
// sequence number, so the reconcile it kept owed stays owed once its
// segment has retired: a reopen with every read answering still owes it.
func TestAcknowledgeAnUnreadReconcileKeepsTheReconcileOwed(t *testing.T) {
	w := rawRecordWrite(300, 1, 16, 0x22)
	rec := raw.Record{Kind: uint8(format.KindReconcile), Seq: 400}
	p := tailPlant(t, []raw.Record{w}, []raw.Record{rec}, 0)
	j, h := p.open(t)
	wantTailHeld(t, j, format.KindReconcile)
	if _, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: 3, Off: 0, Len: 1 << 30}}); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x22}, 16)) {
		t.Fatalf("the file's write read %x missing %v, want its bytes kept: a reconcile record drops nothing", got, missing)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.fault.Store(false)
	j2, _ := p.open(t)
	if !j2.Stats().Recovery.Owed {
		t.Fatalf("the reopen after acknowledging the unread reconcile record owes no reconcile, want it still owed")
	}
}

// An unread record in the segment a stream still appends to is acknowledged
// like any other: the stream's open segment is sealed early so the
// retirement can take it.
func TestAcknowledgeSealsTheOpenSegmentOfAnUnreadRecord(t *testing.T) {
	p := truncatePlant(t)
	p.fault.Store(false)
	j, h := p.open(t)
	id := fileOf(3)
	writeUnreadReady(t, h, id, 0, bytes.Repeat([]byte{0x66}, 16))
	if _, err := h.Sync(t.Context(), id); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	es, err := j.Inspect().File(id)
	if err != nil || len(es) == 0 {
		t.Fatalf("inspect the write: %v %+v", err, es)
	}
	seg := es[0].Location.Segment
	open := false
	for i := range j.core.Streams().Len() {
		if s, ok := j.core.Streams().Stream(i).OpenSegment(); ok && s == seg {
			open = true
		}
	}
	if !open {
		t.Fatalf("the write's segment %d is no stream's open segment, want the row's shape", seg)
	}
	p.fs.r.set(format.SegmentName(seg), es[0].Location.Offset, es[0].Location.Offset+format.RecordHeaderSize)
	p.fault.Store(true)
	buf := make([]byte, 16)
	if _, _, _, _, err := h.ReadAt(t.Context(), id, 0, buf); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("ReadAt of the faulted write = %v, want ErrUnreadable", err)
	}
	if _, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: seg, Off: 0, Len: 1 << 30}}); err != nil {
		t.Fatalf("Acknowledge of an unread record in a stream's open segment: %v", err)
	}
	p.fault.Store(false)
	wantRetired(t, p.fixture, seg)
}

// An acknowledged unread reconciled record leaves the reconcile owed: what
// it settled or counted cannot be read back, so the acknowledgement appends
// a reconcile record of its own, and a reopen with every read answering
// owes the reconcile where nothing owed it before.
func TestAcknowledgeAnUnreadReconciledReowesTheReconcile(t *testing.T) {
	w := rawRecordWrite(300, 1, 16, 0x22)
	rec := raw.Record{Kind: uint8(format.KindReconciled), Seq: 400, Reconciled: &raw.ReconciledBody{}}
	p := tailPlant(t, []raw.Record{w}, []raw.Record{rec}, 0)
	j, h := p.open(t)
	wantTailHeld(t, j, format.KindReconciled)
	if j.Stats().Recovery.Owed {
		t.Fatalf("the open over a lone unread reconciled record owes the reconcile, want nothing owed before the acknowledgement")
	}
	if _, err := j.Acknowledge(t.Context(), []SegmentRange{{Segment: 3, Off: 0, Len: 1 << 30}}); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !j.Stats().Recovery.Owed {
		t.Fatalf("the acknowledgement of an unread reconciled record left nothing owed, want the reconcile owed again")
	}
	if got, missing := readBytes(t, h, fileOf(1), 0, 16); len(missing) != 0 || !bytes.Equal(got, bytes.Repeat([]byte{0x22}, 16)) {
		t.Fatalf("the file's write read %x missing %v, want its bytes kept: a reconciled record drops nothing", got, missing)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.fault.Store(false)
	j2, _ := p.open(t)
	if !j2.Stats().Recovery.Owed {
		t.Fatalf("the reopen after acknowledging the unread reconciled record owes no reconcile, want the appended reconcile record to keep it owed")
	}
}

// lossRecordsOnDisk counts the loss records naming file id that the
// directory's segments hold, read from the files as they are: a record a
// reopen in this process would mask with its own failed list is counted only
// where it is on disk.
func lossRecordsOnDisk(t *testing.T, fixture *assembledJournal, id FileID) int {
	t.Helper()
	names, err := fixture.seam.FS().List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	n := 0
	for _, name := range names {
		kind, seg := format.ClassifyName(name)
		if kind != format.NameSegment {
			continue
		}
		f, err := fixture.seam.FS().Open(name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		off := int64(format.SegmentHeaderSize)
		for {
			b := make([]byte, format.RecordHeaderSize)
			if k, _ := f.ReadAt(b, off); k < format.RecordHeaderSize {
				break
			}
			h, err := format.DecodeRecordHeader(b, fixture.id, seg, off)
			if err != nil {
				break
			}
			if h.Kind == format.KindLoss && h.File == id {
				n++
			}
			off += h.Size()
		}
		_ = f.Close()
	}
	return n
}

// An acknowledgement whose loss record the device refuses leaves the record
// to drop where a second call finds it: the second call appends the loss
// record, which is on disk once the call returns.
func TestAcknowledgeRetriedAfterARefusedLossRecordsIt(t *testing.T) {
	w1 := rawRecordWrite(300, 1, 16, 0x11)
	w2 := rawRecordWrite(301, 2, 16, 0x22)
	p := plantAck(t, []raw.Record{w1}, []raw.Record{w2}, 0, []raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
	j, _ := p.open(t)

	p.writes.Store(true)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err == nil {
		t.Fatalf("Acknowledge whose loss record the device refused answered nil, want the refusal")
	}
	p.writes.Store(false)
	if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
		t.Fatalf("the retried Acknowledge: %v", err)
	}
	// The journal shut first: its retirement worker unlinks segments in the
	// background, and the read below lists the directory and then opens each
	// segment it named.
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := lossRecordsOnDisk(t, p.fixture, fileOf(1)); got == 0 {
		t.Fatalf("after the retried acknowledgement no loss record of the file is on disk, want the one the retry appends: a new process would serve the older write")
	}
}

// A deferred loss the journal that raised it never carried — the process
// crashed between the drop and the holder's copy — stays in the directory's
// registry, and the reopen counts it against its segment. The second
// acknowledgement drops the same piece again: counted a second time, the
// segment would answer held once its one entry was carried, and its
// retirement would refuse for good. Counted once, both the holder and the
// unread record's segment retire and the dropped write never serves.
func TestAcknowledgeAfterACrashCountsAnInheritedDeferralOnce(t *testing.T) {
	old := rawRecordWrite(200, 3, 16, 0x11)
	keep := rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))
	truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
	p := plantAck(t, []raw.Record{old, keep}, []raw.Record{truncate}, 0,
		[]raw.Record{rawRecordWriteOf(400, 7, 8, 0xcd, fileOf(2))})
	// A headroom of one record keeps an open reserve of none: the drop of
	// the older write in segment 1 defers to segment 1's copy.
	narrow := func(s *Settings) { s.HeadroomRecords = 1 }
	j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(narrow)...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	withLimit(t, j)
	j.core.SetAckBeforeHolders(func([]core.SegmentID) {
		if err := p.fixture.seam.Crash(); err != nil {
			t.Errorf("crash: %v", err)
		}
	})
	_, _ = j.Acknowledge(t.Context(), segmentTwo) // a call the crash took; what it answers means nothing
	_ = j.Close()

	p.fs.FS = p.fixture.seam.FS()
	if _, err := AcknowledgeUnreadable(t.Context(), p.fixture.dir, p.fixture.id, nil, segmentTwo, p.opts(narrow)...); err != nil {
		t.Fatalf("the acknowledgement after the crash: %v, want both segments retired", err)
	}
	for _, id := range []core.SegmentID{1, 2} {
		wantRetired(t, p.fixture, id)
	}
	p.fault.Store(false)
	_, h := p.open(t)
	if got, missing := readBytes(t, h, fileOf(1), 0, 8); len(missing) != 1 || bytes.Contains(got, []byte{0x11}) {
		t.Fatalf("the older write below the truncate read %x missing %v, want it dropped", got, missing)
	}
}

// An acknowledgement counts each piece it drops once, when the piece's cut
// lands, on every path to that cut: a loss record refused and the call
// retried, a loss record placed but unsynced and the call retried (the retry
// finds the piece named and appends nothing), and a loss deferred past the
// open reserve to the holder's copy (no record appends in the call).
func TestAcknowledgeCountsEachDroppedPieceOnce(t *testing.T) {
	// unreadWrite is a journal whose unread W2 in segment 2 is the one piece
	// the acknowledgement drops.
	unreadWrite := func(t *testing.T) *ackPlant {
		return plantAck(t, []raw.Record{rawRecordWrite(300, 1, 16, 0x11)}, []raw.Record{rawRecordWrite(301, 2, 16, 0x22)}, 0,
			[]raw.Record{rawRecordWriteOf(400, 3, 8, 0xcd, fileOf(2))})
	}
	// counted fails unless the acknowledged data-loss counter moved by one
	// from before and the repairable one stayed.
	counted := func(t *testing.T, j *Journal, before Counters) {
		t.Helper()
		after := j.Stats().Counters
		if got, want := after.AcknowledgedExtentsDataLoss, before.AcknowledgedExtentsDataLoss+1; got != want {
			t.Errorf("Counters.AcknowledgedExtentsDataLoss = %d after the acknowledgement dropped one dirty piece, want %d", got, want)
		}
		if got, want := after.AcknowledgedExtentsRepairable, before.AcknowledgedExtentsRepairable; got != want {
			t.Errorf("Counters.AcknowledgedExtentsRepairable = %d after the acknowledgement dropped one dirty piece, want %d", got, want)
		}
	}

	t.Run("refused, then retried", func(t *testing.T) {
		p := unreadWrite(t)
		j, _ := p.open(t)
		before := j.Stats().Counters
		p.writes.Store(true)
		if _, err := j.Acknowledge(t.Context(), segmentTwo); err == nil {
			t.Fatal("Acknowledge whose loss record the device refused answered nil, want the refusal")
		}
		p.writes.Store(false)
		if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
			t.Fatalf("the retried Acknowledge: %v", err)
		}
		counted(t, j, before)
	})

	t.Run("placed but unsynced, then retried", func(t *testing.T) {
		p := unreadWrite(t)
		j, settle := p.openSettled(t)
		settle()
		before := j.Stats().Counters
		if err := p.fixture.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, syscall.EIO)); err != nil {
			t.Fatalf("Schedule: %v", err)
		}
		if _, err := j.Acknowledge(t.Context(), segmentTwo); !errors.Is(err, syscall.EIO) {
			t.Fatalf("Acknowledge whose loss record's sync failed answered %v, want the sync's EIO", err)
		}
		if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
			t.Fatalf("the retried Acknowledge: %v", err)
		}
		counted(t, j, before)
	})

	t.Run("deferred", func(t *testing.T) {
		old := rawRecordWrite(200, 3, 16, 0x11)
		keep := rawRecordWriteOf(201, 4, 8, 0x44, fileOf(2))
		truncate := rawRemoval(uint8(format.KindTruncate), 301, 5, 8)
		p := plantAck(t, []raw.Record{old, keep}, []raw.Record{truncate}, 0,
			[]raw.Record{rawRecordWriteOf(400, 7, 8, 0xcd, fileOf(2))})
		// A headroom of one record keeps an open reserve of none, and no
		// share attaches: the drop of the older write defers to segment 1's
		// copy.
		narrow := func(s *Settings) { s.HeadroomRecords = 1 }
		j, err := Open(context.Background(), p.fixture.dir, Version{}, p.fixture.id, nil, p.opts(narrow)...)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = j.Close() })
		withLimit(t, j)
		before := j.Stats().Counters
		if _, err := j.Acknowledge(t.Context(), segmentTwo); err != nil {
			t.Fatalf("Acknowledge: %v", err)
		}
		if !slices.ContainsFunc(j.Losses(), func(l LossEvent) bool {
			return l.File == fileOf(1) && l.Reason == LossAcknowledged && l.Deferred
		}) {
			t.Fatalf("the losses %+v hold no deferred acknowledged drop of file 1, want the drop deferred past the open reserve", j.Losses())
		}
		counted(t, j, before)
	})
}
