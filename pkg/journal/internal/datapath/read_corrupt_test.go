package datapath

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// segmentBytes reads n bytes of seg at off through the seam.
func segmentBytes(t *testing.T, seam *kit.Seam, seg core.SegmentID, off int64, n int) []byte {
	t.Helper()
	f, err := seam.Open(format.SegmentName(seg))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, n)
	if _, err := f.ReadAt(b, off); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	return b
}

// overwrite writes b at off of seg through the seam, as damage on the device.
func overwrite(t *testing.T, seam *kit.Seam, seg core.SegmentID, off int64, b []byte) {
	t.Helper()
	f, err := seam.Open(format.SegmentName(seg))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
}

// flip flips every bit of the byte at off of seg.
func flip(t *testing.T, seam *kit.Seam, seg core.SegmentID, off int64) {
	t.Helper()
	b := segmentBytes(t, seam, seg, off, 1)
	b[0] ^= 0xff
	overwrite(t, seam, seg, off, b)
}

// recordOf returns the index's piece of f at off, failing when none is held.
func recordOf(t *testing.T, c *Core, f core.FileID, off int64) index.Placed {
	t.Helper()
	p, ok := c.Index().Lookup(f, off)
	if !ok {
		t.Fatalf("nothing is held at %d of %v", off, f)
	}
	return p
}

// payloadStart is the segment offset of the first payload byte of the write
// record at r: after its header and its modification time.
func payloadStart(r index.RecordAt) int64 {
	return int64(r.Offset) + format.RecordHeaderSize + 8
}

// readUntouched reads len(p) bytes at off of f and checks that the read served
// nothing, reported want missing and left p as it was.
func readUntouched(t *testing.T, c *Core, s *Share, f core.FileID, off int64, size int, want []core.Extent) {
	t.Helper()
	p := sentinels(size)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, off, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != 0 || len(held) != 0 {
		t.Fatalf("the read served %d bytes, held %v, of a record that does not verify", n, held)
	}
	if !slices.Equal(missing, want) {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
	if !bytes.Equal(p, sentinels(size)) {
		t.Fatal("p was touched by a read of a record that does not verify")
	}
}

// lossOf waits for the one loss event naming f that the durability layer's
// worker publishes after a read's drop, and returns it.
func lossOf(t *testing.T, c *Core, f core.FileID) core.LossEvent {
	t.Helper()
	var evs []core.LossEvent
	eventually(t, "the loss event of the read's drop", func() bool {
		evs = evs[:0]
		for _, ev := range c.Durability().Stats().Losses {
			if ev.File == f {
				evs = append(evs, ev)
			}
		}
		return len(evs) > 0
	})
	if len(evs) != 1 {
		t.Fatalf("loss events naming %v: %+v, want one", f, evs)
	}
	return evs[0]
}

// lossOnDisk is one durable loss record: its header and its body.
type lossOnDisk struct {
	header format.RecordHeader
	body   format.Loss
}

// lossRecordsOnDisk returns the loss records that reached durable storage, in
// segment order. Each segment is scanned, so a record whose header was damaged
// in an earlier slot does not hide the ones after it.
func lossRecordsOnDisk(t *testing.T, seam *kit.Seam) []lossOnDisk {
	t.Helper()
	var out []lossOnDisk
	for id := core.SegmentID(1); id < 32; id++ {
		raw, err := seam.Durable(format.SegmentName(id))
		if err != nil {
			continue
		}
		sc, err := format.ScanSegment(bytes.NewReader(raw), int64(len(raw)), testIdentity, id)
		if err != nil {
			t.Fatalf("scanning segment %d: %v", id, err)
		}
		for _, r := range sc.Records {
			if r.Header.Kind == format.KindLoss {
				out = append(out, lossOnDisk{header: r.Header, body: r.Body.Loss})
			}
		}
	}
	return out
}

// assertDroppedSynced checks the read of [0,4096) of f dropped before, a
// synced dirty record of share 1 whose header named no trustworthy number:
// nothing is served and p is untouched, the extent is reported missing and
// leaves the index, so a second read reports it missing too, the generation
// rose once, the segment is counted damaged, the one loss record on
// disk names the sequence number the index entry carried, and the worker
// published the loss of the whole extent as synced and not offloaded.
func assertDroppedSynced(t *testing.T, c *Core, seam *kit.Seam, s *Share, f core.FileID, before index.Placed) {
	t.Helper()
	gen := c.Durability().Generation()
	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if _, ok := c.Index().Lookup(f, 0); ok {
		t.Fatal("the record that does not verify is still held: Corrupt did not drop it")
	}
	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if got := c.Durability().Generation(); got != gen+1 {
		t.Fatalf("generation %d, want %d: one raise for the dirty extent dropped", got, gen+1)
	}
	if st := c.Durability().Stats(); st.DamagedSegments != 1 {
		t.Fatalf("damaged segments %d, want 1", st.DamagedSegments)
	}
	ev := lossOf(t, c, f)
	var onDisk []lossOnDisk
	eventually(t, "the loss record on disk", func() bool {
		onDisk = lossRecordsOnDisk(t, seam)
		return len(onDisk) > 0
	})
	if len(onDisk) != 1 || onDisk[0].body.Dropped != before.Seq || onDisk[0].header.File != f {
		t.Fatalf("loss records on disk %+v, want one of file %v dropping seq %d", onDisk, f, before.Seq)
	}
	if ev.Share != 1 || ev.Extent != (core.Extent{Off: 0, Len: 4 << 10}) || ev.Version != before.Version ||
		ev.Reason != core.LossCorrupt || !ev.Synced || ev.Offloaded {
		t.Fatalf("loss = %+v, want share 1, [0,4096), version %v, corrupt, synced, dirty", ev, before.Version)
	}
}

// A byte flipped in a piece this read does not verify stays invisible to the
// read that serves another piece of the same record; a read that serves the
// damaged piece verifies it, fails it and drops the whole record through
// Corrupt. Under piece checksums a record is verified piece by piece as it is
// read, never whole before every read.
func TestReadOfADamagedPieceDropsTheRecord(t *testing.T) {
	c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
	// A tag of its own, so a loss that names no share shows.
	s := mustShare(t, c, 3)
	f := testFile(1)
	v, err := c.WriteAt(context.Background(), s, f, 0, pattern(1<<20, 5), 1)
	if err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	r := recordOf(t, c, f, 0).Record
	if last := recordOf(t, c, f, 1<<20-1).Record; last != r {
		t.Fatalf("the write landed in more than one record: %+v %+v", r, last)
	}
	// The last payload byte is in the record's last piece, far from the first
	// piece the read below verifies: that read succeeds and leaves the record
	// held.
	flip(t, seam, r.Segment, payloadStart(r)+1<<20-1)
	readUntouched(t, c, s, f, 0, 0, nil)
	p := sentinels(4 << 10)
	if n, missing, _, _, err := c.ReadAt(context.Background(), s, f, 0, p); err != nil || n != len(p) || len(missing) != 0 {
		t.Fatalf("read of an intact piece = %d, %v, %v; want it served", n, missing, err)
	}
	if _, ok := c.Index().Lookup(f, 0); !ok {
		t.Fatal("the record was dropped before the read that verifies its damaged piece")
	}

	// The read covering the damaged piece verifies it and hands the record to
	// Corrupt, which drops the whole record.
	const off = int64(1<<20 - 4<<10)
	readUntouched(t, c, s, f, off, 4<<10, []core.Extent{{Off: off, Len: 4 << 10}})
	if _, ok := c.Index().Lookup(f, 0); ok {
		t.Fatal("the record that does not verify is still held: Corrupt did not drop it")
	}
	// The ledger no longer holds the synced record, so the loss is named from
	// its header: the share, the version, the whole extent the record held.
	want := core.LossEvent{Share: 3, File: f, Extent: core.Extent{Off: 0, Len: 1 << 20}, Version: v, Reason: core.LossCorrupt, Synced: true}
	if ev := lossOf(t, c, f); ev.Share != want.Share || ev.Extent != want.Extent || ev.Version != want.Version || ev.Reason != want.Reason || !ev.Synced {
		t.Fatalf("loss = %+v, want %+v", ev, want)
	}
}

// TestReadDropOfUnsyncedRecordServesWhatItSuperseded drops a record the
// ledger still holds, so the Corruption is named from the ledger. The read
// that found it reports its extent missing; the older write it superseded is
// held again over the dropped record's extent, so the next read serves it;
// and the loss names the share, the extent and an unsynced record.
func TestReadDropOfUnsyncedRecordServesWhatItSuperseded(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 3)
	f := testFile(1)
	older, newer := pattern(4<<10, 18), pattern(4<<10, 19)
	v1, err := c.WriteAt(context.Background(), s, f, 0, older, 1)
	if err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	hold := seam.Hold(t, kit.OpSync, "*")
	v2, err := c.WriteAt(context.Background(), s, f, 0, newer, 1)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := recordOf(t, c, f, 0)
	if corrupted.Version != v2 {
		t.Fatalf("the index names %+v, want the newer write", corrupted)
	}
	if _, ok := c.Durability().Tracked(f, corrupted.Record); !ok {
		t.Fatal("the ledger does not hold the unsynced record")
	}
	flip(t, seam, corrupted.Record.Segment, payloadStart(corrupted.Record)+10)

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	want := []core.Held{{Extent: core.Extent{Off: 0, Len: 4 << 10}, Version: v1}}
	if n != 4<<10 || len(missing) != 0 || !slices.Equal(held, want) || !bytes.Equal(p, older) {
		t.Fatalf("n = %d missing %v held %v, older bytes %v: want the superseded write served", n, missing, held, bytes.Equal(p, older))
	}
	// The loss record is appended and synced on the worker, so the sync is let
	// go before its event is awaited.
	hold.Release()
	ev := lossOf(t, c, f)
	if ev.Share != 3 || ev.Extent != (core.Extent{Off: 0, Len: 4 << 10}) || ev.Version != v2 || ev.Reason != core.LossCorrupt || ev.Synced {
		t.Fatalf("loss = %+v, want share 3, extent [0,4096), version %v, corrupt, unsynced", ev, v2)
	}
}

// forgeHeader rewrites the header of the record at r as h, re-encoded with
// both checksums valid over body, and checks that the forged record decodes
// and verifies on its own at r's place.
func forgeHeader(t *testing.T, seam *kit.Seam, r index.RecordAt, h format.RecordHeader, body format.RecordBody) {
	t.Helper()
	h.Segment, h.Offset = r.Segment, int64(r.Offset)
	forged := format.AppendRecord(nil, testIdentity, h, body)
	overwrite(t, seam, r.Segment, int64(r.Offset), forged[:format.RecordHeaderSize])
	whole := segmentBytes(t, seam, r.Segment, int64(r.Offset), int(h.Size()))
	fh, err := format.DecodeRecordHeader(whole[:format.RecordHeaderSize], testIdentity, r.Segment, int64(r.Offset))
	if err != nil {
		t.Fatalf("the forged header does not decode: %v", err)
	}
	if _, err := format.VerifyRecordBody(whole[format.RecordHeaderSize:format.RecordHeaderSize+fh.DataSize()], testIdentity, fh); err != nil {
		t.Fatalf("the forged record does not verify: %v", err)
	}
}

// headerAt decodes the header of the record at r.
func headerAt(t *testing.T, seam *kit.Seam, r index.RecordAt) format.RecordHeader {
	t.Helper()
	raw := segmentBytes(t, seam, r.Segment, int64(r.Offset), format.RecordHeaderSize)
	h, err := format.DecodeRecordHeader(raw, testIdentity, r.Segment, int64(r.Offset))
	if err != nil {
		t.Fatalf("DecodeRecordHeader: %v", err)
	}
	return h
}

func TestReadHeaderForAnotherExtentIsCorruption(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(4<<10, 6)
	if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	r := recordOf(t, c, f, 0).Record

	// The header is rewritten to name another extent of the same file and
	// version, with both checksums valid: the record verifies on its own, and
	// only the index entry that sent the read there tells it is wrong. It is
	// still f's record, so its sequence number is trusted and Corrupt drops it.
	h := headerAt(t, seam, r)
	h.Extent.Off += 8 << 10
	forgeHeader(t, seam, r, h, format.RecordBody{Payload: data, MTime: 1})

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if _, ok := c.Index().Lookup(f, 0); ok {
		t.Fatal("the record whose header names another extent is still held")
	}
}

// TestReadHeaderOfAnotherFilesRecordIsDroppedNotRepointed forges, at f's
// record, g's header with f's version: it decodes and verifies at f's place,
// and names g's sequence number, under which g has a registered copy. The
// read hands Corrupt the number f's index entry carries, never the header's,
// so g's copy is neither served nor repointed to: f's record is dropped.
func TestReadHeaderOfAnotherFilesRecordIsDroppedNotRepointed(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f, g := testFile(1), testFile(2)
	gdata := pattern(4<<10, 12)
	// g's record has a registered copy, so a Corrupt handed g's sequence
	// number would find that copy and serve or repoint f's entries to it.
	gp, gcopy := writeWithCopy(t, c, seam, s, g, gdata)
	// f holds the same bytes, so g's header verifies over f's body too.
	if _, err := c.WriteAt(context.Background(), s, f, 0, gdata, 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)

	gh := headerAt(t, seam, gp.Record)
	if gh.Seq == before.Seq {
		t.Fatal("f's and g's records share a sequence number")
	}
	gh.Version = before.Version
	forgeHeader(t, seam, before.Record, gh, format.RecordBody{Payload: gdata, MTime: 1})

	assertDroppedSynced(t, c, seam, s, f, before)
	if c.Index().Names(f, index.RecordAt{Segment: gcopy.Segment, Offset: uint32(gcopy.Off)}) {
		t.Fatal("f's entries were repointed to g's copy")
	}
	if after := recordOf(t, c, g, 0); after != gp {
		t.Fatalf("g's entry changed: %+v, was %+v", after, gp)
	}
}

// TestReadHeaderNamingAnotherFileOnly forges a header whose only change is
// the file it names: same extent, version and sequence number, checksums
// valid. Synced or not, the index entry names the record's number, so the
// record is dropped through Corrupt.
func TestReadHeaderNamingAnotherFileOnly(t *testing.T) {
	for _, synced := range []bool{true, false} {
		name := "unsynced"
		if synced {
			name = "synced"
		}
		t.Run(name, func(t *testing.T) {
			c, seam := newTestCore(t)
			s := mustShare(t, c, 1)
			f := testFile(1)
			if !synced {
				seam.Hold(t, kit.OpSync, "*")
			}
			data := pattern(4<<10, 17)
			if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
				t.Fatal(err)
			}
			if synced {
				syncFiles(t, c, f)
			}
			before := recordOf(t, c, f, 0)
			h := headerAt(t, seam, before.Record)
			h.File = testFile(2)
			forgeHeader(t, seam, before.Record, h, format.RecordBody{Payload: data, MTime: 1})

			p := sentinels(4 << 10)
			n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
			if n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
				t.Fatalf("the read served %d bytes, held %v, of a header naming another file", n, held)
			}
			if err != nil {
				t.Fatalf("ReadAt: %v", err)
			}
			if want := []core.Extent{{Off: 0, Len: 4 << 10}}; !slices.Equal(missing, want) {
				t.Fatalf("missing = %v, want %v", missing, want)
			}
			if _, ok := c.Index().Lookup(f, 0); ok {
				t.Fatal("the record whose header names another file is still held")
			}
		})
	}
}

// TestReadDamagedHeaderOfSyncedRecordIsDropped damages the header of a
// synced, completed record, which the ledger no longer holds: its sequence
// number comes from the index entry, and the record is dropped like one whose
// payload does not verify.
func TestReadDamagedHeaderOfSyncedRecordIsDropped(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 7), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)
	if _, ok := c.Durability().Tracked(f, before.Record); ok {
		t.Fatal("the ledger still holds the synced record")
	}
	flip(t, seam, before.Record.Segment, int64(before.Record.Offset)+50)

	assertDroppedSynced(t, c, seam, s, f, before)
}

// TestReadDamagedHeaderServedFromRegisteredCopy damages the header of a
// synced record that has a registered copy: the index entry names the
// record's number, so Corrupt finds the copy and the read serves it.
func TestReadDamagedHeaderServedFromRegisteredCopy(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(4<<10, 23)
	orig, _ := writeWithCopy(t, c, seam, s, f, data)
	flip(t, seam, orig.Record.Segment, int64(orig.Record.Offset)+50)

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != 4<<10 || len(missing) != 0 || !bytes.Equal(p, data) {
		t.Fatalf("n = %d missing %v, bytes equal %v: the copy was not served", n, missing, bytes.Equal(p, data))
	}
	if want := []core.Held{{Extent: core.Extent{Off: 0, Len: 4 << 10}, Version: orig.Version}}; !slices.Equal(held, want) {
		t.Fatalf("held = %v, want %v", held, want)
	}
}

// TestReadHeaderWithAnotherSeqIsCorruption forges a header that agrees with
// the index entry in kind, file, version and extent, and names another
// sequence number and another share's tag: it is not the record the entry
// names, so it is dropped, and the loss names the share of the file, not the
// header's tag.
func TestReadHeaderWithAnotherSeqIsCorruption(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(4<<10, 24)
	if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)
	h := headerAt(t, seam, before.Record)
	h.Seq += 1000
	h.Tag = 2
	forgeHeader(t, seam, before.Record, h, format.RecordBody{Payload: data, MTime: 1})

	assertDroppedSynced(t, c, seam, s, f, before)
}

func TestReadDamagedHeaderOfUnsyncedRecordIsDropped(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	// No sync completes, so the ledger still holds the record and names its
	// sequence number.
	seam.Hold(t, kit.OpSync, "*")
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 8), 1); err != nil {
		t.Fatal(err)
	}
	r := recordOf(t, c, f, 0).Record
	flip(t, seam, r.Segment, int64(r.Offset)+50)

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if _, ok := c.Index().Lookup(f, 0); ok {
		t.Fatal("the record whose header does not decode is still held")
	}
}

func TestReadIOErrorIsReturnedAndChangesNothing(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 9), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)
	if err := seam.Schedule(kit.Failing(kit.OpRead, format.SegmentName(before.Record.Segment), 0, syscall.EIO)); err != nil {
		t.Fatal(err)
	}

	p := sentinels(4 << 10)
	n, _, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want EIO", err)
	}
	if n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
		t.Fatalf("the failed read served %d bytes, held %v", n, held)
	}
	if after := recordOf(t, c, f, 0); after != before {
		t.Fatalf("the index changed on an I/O error: %+v, was %+v", after, before)
	}
}

// writeWithCopy writes data at 0 of f, appends a second copy of the same
// record and registers it as the record's copy, syncs both, and returns the
// index's piece and the copy's location.
func writeWithCopy(t *testing.T, c *Core, seam *kit.Seam, s *Share, f core.FileID, data []byte) (index.Placed, segment.Location) {
	t.Helper()
	return writeWithCopyAfter(t, c, seam, s, f, data, func() {})
}

// writeWithCopyAfter is writeWithCopy with between run after the record is
// written and before its copy is appended.
func writeWithCopyAfter(t *testing.T, c *Core, seam *kit.Seam, s *Share, f core.FileID, data []byte, between func()) (index.Placed, segment.Location) {
	t.Helper()
	if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
		t.Fatal(err)
	}
	orig := recordOf(t, c, f, 0)
	raw := segmentBytes(t, seam, orig.Record.Segment, int64(orig.Record.Offset), format.RecordHeaderSize)
	h, err := format.DecodeRecordHeader(raw, testIdentity, orig.Record.Segment, int64(orig.Record.Offset))
	if err != nil {
		t.Fatal(err)
	}
	between()
	unlock := c.domains.Lock(f)
	pl, err := c.Streams().For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: h.Extent, Seq: h.Seq, Version: h.Version, Tag: h.Tag,
	}, format.RecordBody{Payload: data, MTime: 1})
	unlock()
	if err != nil || pl.N != int64(len(data)) {
		t.Fatalf("Append of the copy: %+v %v", pl, err)
	}
	c.Durability().RegisterCopy(h.Seq, pl.Loc, h.PayloadCRC)
	syncFiles(t, c, f)
	return orig, pl.Loc
}

func TestReadContinuesFromAVerifiedCopy(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(4<<10, 10)
	orig, _ := writeWithCopy(t, c, seam, s, f, data)
	flip(t, seam, orig.Record.Segment, payloadStart(orig.Record)+100)

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != 4<<10 || len(missing) != 0 || !bytes.Equal(p, data) {
		t.Fatalf("n = %d missing %v, bytes equal %v: the copy was not served", n, missing, bytes.Equal(p, data))
	}
	if want := []core.Held{{Extent: core.Extent{Off: 0, Len: 4 << 10}, Version: orig.Version}}; !slices.Equal(held, want) {
		t.Fatalf("held = %v, want %v", held, want)
	}
}

func TestReadCopyThatFailsAfterCorruptIsMissing(t *testing.T) {
	var cp segment.Location
	var seam *kit.Seam
	var c *Core
	c, seam = newTestCore(t, func(o *coreOptions) {
		o.afterCorrupt = func() { flip(t, seam, cp.Segment, cp.Off+format.RecordHeaderSize+8+100) }
	})
	s := mustShare(t, c, 1)
	f := testFile(1)
	var orig index.Placed
	orig, cp = writeWithCopy(t, c, seam, s, f, pattern(4<<10, 11))
	flip(t, seam, orig.Record.Segment, payloadStart(orig.Record)+100)

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	// Corrupt answered with the copy, so it dropped nothing: the extent is
	// still held, though this read could not verify what it named.
	if _, ok := c.Index().Lookup(f, 0); !ok {
		t.Fatal("the extent was dropped: Corrupt did not answer with the copy")
	}
}

// corruptPayload flips a payload byte of the record holding off of f.
func corruptPayload(t *testing.T, c *Core, seam *kit.Seam, f core.FileID, off int64) {
	t.Helper()
	r := recordOf(t, c, f, off).Record
	flip(t, seam, r.Segment, payloadStart(r)+10)
}

func TestReadDroppedPiecesJoinNeighbouringGaps(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	for i, off := range []int64{100, 200} {
		if _, err := c.WriteAt(context.Background(), s, f, off, pattern(100, byte(i)), 1); err != nil {
			t.Fatal(err)
		}
	}
	syncFiles(t, c, f)
	if recordOf(t, c, f, 100).Record == recordOf(t, c, f, 200).Record {
		t.Fatal("the two writes share a record")
	}
	corruptPayload(t, c, seam, f, 100)
	corruptPayload(t, c, seam, f, 200)

	// A gap, two dropped records, a gap: one exact extent, no wider.
	readUntouched(t, c, s, f, 50, 300, []core.Extent{{Off: 50, Len: 300}})
}

func TestReadDroppedRecordBetweenHeldPieces(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	var vs []core.Version
	for i, off := range []int64{0, 100, 200} {
		v, err := c.WriteAt(context.Background(), s, f, off, pattern(100, byte(i)), 1)
		if err != nil {
			t.Fatal(err)
		}
		vs = append(vs, v)
	}
	syncFiles(t, c, f)
	corruptPayload(t, c, seam, f, 100)

	p := sentinels(300)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if want := []core.Extent{{Off: 100, Len: 100}}; !slices.Equal(missing, want) {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
	wantHeld := []core.Held{
		{Extent: core.Extent{Off: 0, Len: 100}, Version: vs[0]},
		{Extent: core.Extent{Off: 200, Len: 100}, Version: vs[2]},
	}
	if n != 200 || !slices.Equal(held, wantHeld) {
		t.Fatalf("n = %d held %v, want 200 and %v", n, held, wantHeld)
	}
	if !bytes.Equal(p[:100], pattern(100, 0)) || !bytes.Equal(p[200:], pattern(100, 2)) || !bytes.Equal(p[100:200], sentinels(100)) {
		t.Fatal("p does not hold the two held pieces around the untouched dropped one")
	}
}

// forgeHeaderOnly rewrites the header of the record at r as h, re-encoded with
// a valid header checksum over a body of the right size, and checks that the
// header decodes at r's place. The record's body on disk is left as it was.
func forgeHeaderOnly(t *testing.T, seam *kit.Seam, r index.RecordAt, h format.RecordHeader, body format.RecordBody) {
	t.Helper()
	h.Segment, h.Offset = r.Segment, int64(r.Offset)
	forged := format.AppendRecord(nil, testIdentity, h, body)
	overwrite(t, seam, r.Segment, int64(r.Offset), forged[:format.RecordHeaderSize])
	if _, err := format.DecodeRecordHeader(segmentBytes(t, seam, r.Segment, int64(r.Offset), format.RecordHeaderSize), testIdentity, r.Segment, int64(r.Offset)); err != nil {
		t.Fatalf("the forged header does not decode: %v", err)
	}
}

func TestReadHeaderOverrunningItsSegmentIsDamaged(t *testing.T) {
	for _, synced := range []bool{true, false} {
		name := "unsynced"
		if synced {
			name = "synced"
		}
		t.Run(name, func(t *testing.T) {
			c, seam := newTestCore(t)
			s := mustShare(t, c, 1)
			f := testFile(1)
			if !synced {
				// The ledger keeps the record, and names its extent.
				seam.Hold(t, kit.OpSync, "*")
			}
			if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 14), 1); err != nil {
				t.Fatal(err)
			}
			if synced {
				syncFiles(t, c, f)
			}
			before := recordOf(t, c, f, 0)

			// A header of this file and version, valid under its checksum, whose
			// length runs the record past the end of its segment.
			h := headerAt(t, seam, before.Record)
			h.Extent.Len = testSegmentCap
			forgeHeaderOnly(t, seam, before.Record, h, format.RecordBody{Payload: make([]byte, testSegmentCap), MTime: 1})

			p := sentinels(4 << 10)
			n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
			if n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
				t.Fatalf("the read served %d bytes, held %v, of a header that overruns its segment", n, held)
			}
			if err != nil {
				t.Fatalf("ReadAt: %v", err)
			}
			if want := []core.Extent{{Off: 0, Len: 4 << 10}}; !slices.Equal(missing, want) {
				t.Fatalf("missing = %v, want %v", missing, want)
			}
			if _, ok := c.Index().Lookup(f, 0); ok {
				t.Fatal("the record whose header overruns its segment is still held")
			}
		})
	}
}

func TestReadHeaderOfAnotherKindIsDropped(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 15), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)

	// A loss record's header of the same file and version at the write's
	// place: it is not the write the index named, and is dropped as one.
	h := headerAt(t, seam, before.Record)
	h.Kind = format.KindLoss
	forgeHeaderOnly(t, seam, before.Record, h, format.RecordBody{Loss: format.Loss{Dropped: h.Seq, Reason: format.LossCorrupt}})

	assertDroppedSynced(t, c, seam, s, f, before)
}

// TestReadRecordAnotherReadDroppedIsMissing drops a damaged record through
// another reader's Corrupt after this read resolved it and before it reads
// it: this read's own Corrupt finds the index no longer names it, drops
// nothing more, and reports the extent missing, and the loss is reported once.
func TestReadRecordAnotherReadDroppedIsMissing(t *testing.T) {
	var c *Core
	var seam *kit.Seam
	var drop durability.Corruption
	c, seam = newTestCore(t, func(o *coreOptions) {
		o.beforeRead = func() {
			// Another reader that knew the record's number drops it after this
			// read resolved it and before this read reads it.
			if drop.Seq == 0 {
				return
			}
			if _, err := c.Durability().Corrupt(context.Background(), drop); err != nil {
				t.Errorf("Corrupt: %v", err)
			}
			drop.Seq = 0
		}
	})
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 16), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	pc := recordOf(t, c, f, 0)
	h := headerAt(t, seam, pc.Record)
	drop = durability.Corruption{Share: h.Tag, File: f, Record: pc.Record, Seq: h.Seq, Version: h.Version, Extent: h.Extent}
	flip(t, seam, pc.Record.Segment, int64(pc.Record.Offset)+50)

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if ev := lossOf(t, c, f); ev.Extent != (core.Extent{Off: 0, Len: 4 << 10}) {
		t.Fatalf("loss = %+v, want [0,4096)", ev)
	}
}

// releaseProbe runs probe after each release of id's append domain once armed
// is set, on the goroutine that released it.
type releaseProbe struct {
	durability.Domains
	id    core.FileID
	armed *atomic.Bool
	probe func()
}

func (d releaseProbe) Lock(id core.FileID) func() {
	unlock := d.Domains.Lock(id)
	return func() {
		unlock()
		if id == d.id && d.armed.Load() {
			d.probe()
		}
	}
}

// TestTrackedIsFalseOnceTheSyncCompletedTheRecord checks that the ledger
// stops naming a record once its sync completed it, before it is compacted
// away. A Sync of the file can return as soon as the record is completed,
// while the worker still holds the file's domain and has not compacted, so a
// read that then finds the record damaged names it from its index entry and
// header, whether or not the compaction has run.
func TestTrackedIsFalseOnceTheSyncCompletedTheRecord(t *testing.T) {
	f := testFile(1)
	var armed atomic.Bool
	var c *Core
	var rec index.RecordAt
	tracked := make(chan bool, 1)
	c, _ = newTestCore(t, func(o *coreOptions) {
		o.wrapDomains = func(d durability.Domains) durability.Domains {
			return releaseProbe{Domains: d, id: f, armed: &armed, probe: func() {
				// The worker releases the file's domain once it marked the
				// record completed, and compacts the ledger only after.
				if armed.CompareAndSwap(true, false) {
					_, ok := c.Durability().Tracked(f, rec)
					tracked <- ok
				}
			}}
		}
	})
	s := mustShare(t, c, 1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 7), 1); err != nil {
		t.Fatal(err)
	}
	rec = recordOf(t, c, f, 0).Record
	armed.Store(true)
	syncFiles(t, c, f)
	if _, ok := c.Durability().Tracked(f, rec); ok {
		t.Fatal("the ledger still names the record after Sync returned")
	}
	if within(t, tracked, "the worker's release of the file's domain after completing the record") {
		t.Fatal("the ledger still names the record its sync completed, before compacting it")
	}
}

// TestReadShortRecordIsAnIOErrorThatDropsNothing truncates a segment under a
// record: the body reads short. A short read shows nothing about the record,
// so it is returned as an error wrapping io.ErrUnexpectedEOF, not handed to
// Corrupt: nothing is served, nothing dropped, no loss queued.
func TestReadShortRecordIsAnIOErrorThatDropsNothing(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 22), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	before := recordOf(t, c, f, 0)
	file, err := seam.Open(format.SegmentName(before.Record.Segment))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(int64(before.Record.Offset) + format.RecordHeaderSize + 100); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, core.ErrCorrupt) {
		t.Fatalf("err = %v, want an error wrapping io.ErrUnexpectedEOF and not core.ErrCorrupt", err)
	}
	if n != 0 || len(held) != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
		t.Fatalf("the short read reports %d bytes, held %v, missing %v", n, held, missing)
	}
	if after := recordOf(t, c, f, 0); after != before {
		t.Fatalf("the index changed on a short read: %+v, was %+v", after, before)
	}
	for _, ev := range c.Durability().Stats().Losses {
		if ev.File == f {
			t.Fatalf("a short read queued a loss: %+v", ev)
		}
	}
}

// TestReadDamagedHeaderConcurrentReadersDropOnce has several readers race on
// one synced record whose header does not decode: every one reports the
// extent missing with p untouched and no error, and the record is dropped and
// its loss reported once.
func TestReadDamagedHeaderConcurrentReadersDropOnce(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(4<<10, 25), 1); err != nil {
		t.Fatal(err)
	}
	syncFiles(t, c, f)
	r := recordOf(t, c, f, 0).Record
	flip(t, seam, r.Segment, int64(r.Offset)+50)
	gen := c.Durability().Generation()

	const readers = 8
	var wg sync.WaitGroup
	errs := make(chan string, readers)
	for range readers {
		wg.Go(func() {
			p := sentinels(4 << 10)
			n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
			if err != nil || n != 0 || len(held) != 0 || !bytes.Equal(p, sentinels(4<<10)) ||
				!slices.Equal(missing, []core.Extent{{Off: 0, Len: 4 << 10}}) {
				errs <- fmt.Sprintf("n = %d missing %v held %v err %v, p untouched %v", n, missing, held, err, bytes.Equal(p, sentinels(4<<10)))
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	lossOf(t, c, f)
	if got := c.Durability().Generation(); got != gen+1 {
		t.Fatalf("generation %d, want %d: one raise for one dropped record", got, gen+1)
	}
}

// holdRecordUnderSeqs appends a verifying 4 KiB write record of f with its
// real sequence number, and holds it in len(seqs) equal pieces, piece i under
// seqs[i], whatever the record carries: the entries a rebuild or an index bug
// that lost a number would leave.
func holdRecordUnderSeqs(t *testing.T, c *Core, f core.FileID, seqs ...core.Seq) {
	t.Helper()
	unlock := c.domains.Lock(f)
	defer unlock()
	v, err := c.counters.Draw()
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
	seq, err := c.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	whole := core.Extent{Off: 0, Len: 4 << 10}
	p, err := c.Streams().For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: whole, Seq: seq, Version: v, Tag: 1,
	}, format.RecordBody{Payload: pattern(4<<10, 7), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	n := whole.Len / int64(len(seqs))
	for i, s := range seqs {
		placed := index.Placed{
			Extent:  core.Extent{Off: int64(i) * n, Len: n},
			Record:  index.RecordAt{Segment: p.Loc.Segment, Offset: uint32(p.Loc.Off)},
			Skip:    uint32(int64(i) * n),
			Version: v,
		}
		hd, err := c.Index().WriteRetain(1, f, placed, s)
		if err != nil {
			t.Fatalf("WriteRetain: %v", err)
		}
		c.Account(hd)
	}
}

// assertReadRefusedNoSeq checks the read of [0,4096) of f returns an error
// that is not a corruption, serves nothing, leaves p as it was, drops
// nothing and queues no loss, so a missing number is never recorded as one.
func assertReadRefusedNoSeq(t *testing.T, c *Core, s *Share, f core.FileID) {
	t.Helper()
	gen := c.Durability().Generation()
	p := sentinels(4 << 10)
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
	if err == nil || errors.Is(err, core.ErrCorrupt) {
		t.Fatalf("ReadAt err = %v, want an internal error that is not a corruption", err)
	}
	if n != 0 || len(held) != 0 || len(missing) != 0 || !bytes.Equal(p, sentinels(4<<10)) {
		t.Fatalf("the read served %d bytes, held %v, missing %v, or touched p", n, held, missing)
	}
	if _, ok := c.Index().Lookup(f, 0); !ok {
		t.Fatal("the entry was dropped")
	}
	if got := c.Durability().Generation(); got != gen {
		t.Fatalf("generation %d, want %d", got, gen)
	}
	if st := c.Durability().Stats(); st.DamagedSegments != 0 || len(st.Losses) != 0 {
		t.Fatalf("stats = %+v, want no damaged segment and no loss", st)
	}
}

// TestReadEntryWithNoSeqIsAnInternalError makes an index entry with sequence
// number 0, which the journal never issues, over a record that verifies: the
// read returns an error that is not a corruption, serves nothing, leaves p as
// it was, drops nothing and queues no loss, so a missing number is never
// recorded as a loss.
func TestReadEntryWithNoSeqIsAnInternalError(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	holdRecordUnderSeqs(t, c, f, 0)
	if got := recordOf(t, c, f, 0); got.Seq != 0 {
		t.Fatalf("the entry carries seq %d, want 0", got.Seq)
	}
	assertReadRefusedNoSeq(t, c, s, f)
}

// TestReadLaterPieceWithNoSeqIsAnInternalError holds one record in two
// pieces, the first under a real number and the second under 0: the read is
// refused like one of a record whose only piece has none, not dropped as a
// synced loss because the second piece fails the header check.
func TestReadLaterPieceWithNoSeqIsAnInternalError(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	holdRecordUnderSeqs(t, c, f, 1, 0)
	if first, second := recordOf(t, c, f, 0), recordOf(t, c, f, 4<<10-1); first.Record != second.Record || first.Seq == 0 || second.Seq != 0 {
		t.Fatalf("pieces %+v and %+v, want one record, the first with a seq and the second with none", first, second)
	}
	assertReadRefusedNoSeq(t, c, s, f)
}
