//go:build journal_conformance

package conformance

import (
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// The record kind numbers the raw encoders carry, named here because the
// conformance checks may not import the journal's internal packages.
const (
	rkWrite       uint8 = 1
	rkFill        uint8 = 2
	rkRelease     uint8 = 3
	rkTruncate    uint8 = 4
	rkDeallocate  uint8 = 5
	rkDelete      uint8 = 6
	rkCloneTarget uint8 = 7
	rkOffloaded   uint8 = 8
	rkUnmark      uint8 = 9
	rkLoss        uint8 = 10
	rkHold        uint8 = 11
	rkUnhold      uint8 = 12
	rkStamp       uint8 = 13
	rkForget      uint8 = 14
	rkReconcile   uint8 = 15
	rkReconciled  uint8 = 16
)

func rawWriteRec(file journal.FileID, seq, counter uint64, off int64, p []byte, tag journal.ShareTag) raw.Record {
	return raw.Record{
		Kind: rkWrite, FileID: file.Bytes(), Offset: uint64(off), Length: uint64(len(p)),
		Seq: seq, Version: raw.Version{Counter: counter}, Tag: uint32(tag),
		Write: &raw.WriteBody{MTime: 1, Payload: p},
	}
}

func rawRemovalRec(kind uint8, file journal.FileID, seq, counter uint64, off, length int64, tag journal.ShareTag) raw.Record {
	return raw.Record{
		Kind: kind, FileID: file.Bytes(), Offset: uint64(off), Length: uint64(length),
		Seq: seq, Version: raw.Version{Counter: counter}, Tag: uint32(tag),
	}
}

func rawCloneRec(file journal.FileID, seq, counter uint64, dstOff, length int64, srcShare [16]byte, srcFile journal.FileID, srcOff int64, asOf raw.Version, tag journal.ShareTag) raw.Record {
	return raw.Record{
		Kind: rkCloneTarget, FileID: file.Bytes(), Offset: uint64(dstOff), Length: uint64(length),
		Seq: seq, Version: raw.Version{Counter: counter}, Tag: uint32(tag),
		Clone: &raw.CloneBody{Share: srcShare, File: srcFile.Bytes(), Off: uint64(srcOff), AsOf: asOf},
	}
}

func rawCutRec(kind uint8, file journal.FileID, seq, counter, cut uint64, tag journal.ShareTag) raw.Record {
	r := raw.Record{
		Kind: kind, FileID: file.Bytes(), Seq: seq,
		Version: raw.Version{Counter: counter}, Tag: uint32(tag),
		Cut: &raw.CutBody{Cut: cut},
	}
	return r
}

func rawExtentRec(kind uint8, file journal.FileID, seq, counter uint64, off, length int64, tag journal.ShareTag) raw.Record {
	return rawRemovalRec(kind, file, seq, counter, off, length, tag)
}

func rawForgetRec(seq, counter uint64, tag journal.ShareTag) raw.Record {
	return raw.Record{Kind: rkForget, Seq: seq, Version: raw.Version{Counter: counter}, Tag: uint32(tag)}
}

func rawReconcileRec(seq uint64) raw.Record {
	return raw.Record{Kind: rkReconcile, Seq: seq}
}

func rawReconciledRec(seq uint64, body raw.ReconciledBody) raw.Record {
	return raw.Record{Kind: rkReconciled, Seq: seq, Reconciled: &body}
}

func rawLossRec(file journal.FileID, seq, counter uint64, off, length int64, dropped, flags uint64, tag journal.ShareTag) raw.Record {
	return raw.Record{
		Kind: rkLoss, FileID: file.Bytes(), Offset: uint64(off), Length: uint64(length),
		Seq: seq, Version: raw.Version{Counter: counter}, Tag: uint32(tag),
		Loss: &raw.LossBody{Dropped: dropped, Flags: flags},
	}
}

func plantSealedRaw(t *testing.T, f *journaltest.Fixture, id, predecessor journal.SegmentID, recs ...raw.Record) []int64 {
	t.Helper()
	identity := f.ID()
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id), Predecessor: uint64(predecessor)}.Bytes()
	offs := make([]int64, len(recs))
	var entries [][raw.CatalogEntrySize]byte
	for i, r := range recs {
		offs[i] = int64(len(b))
		r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(len(b))
		b = append(b, r.Bytes()...)
		entries = append(entries, raw.Entry{
			FileID: r.FileID, Offset: r.Offset, RecordOffset: r.RecordOffset,
			Length: r.Length, Seq: r.Seq, Version: r.Version, Kind: r.Kind,
			Suspend: r.Suspend, Tag: r.Tag,
		}.Bytes())
	}
	markerOff := len(b)
	b = append(b, raw.SealMarker{Identity: identity, Segment: uint64(id), Offset: uint64(markerOff)}.Bytes()...)
	for _, e := range entries {
		b = append(b, e[:]...)
	}
	b = append(b, raw.Trailer(1, uint64(markerOff+raw.SealMarkerSize), entries...)...)
	plant(t, f, segmentName(id), b)
	return offs
}

func plantOpenRaw(t *testing.T, f *journaltest.Fixture, id, predecessor journal.SegmentID, recs ...raw.Record) []int64 {
	t.Helper()
	identity := f.ID()
	b := raw.SegmentHeader{Identity: identity, ID: uint64(id), Predecessor: uint64(predecessor)}.Bytes()
	offs := make([]int64, len(recs))
	for i, r := range recs {
		offs[i] = int64(len(b))
		r.Identity, r.Segment, r.RecordOffset = identity, uint64(id), uint32(len(b))
		b = append(b, r.Bytes()...)
	}
	plant(t, f, segmentName(id), b)
	return offs
}

// rowRecord is one verified record header found on disk, with the segment
// file and byte offset it lies at.
type rowRecord struct {
	name string
	off  int64
	raw.RecordHeader
}

// rowRecords returns every record header that verifies in the fixture's
// segment files.
func rowRecords(t *testing.T, f *journaltest.Fixture) []rowRecord {
	t.Helper()
	var out []rowRecord
	for _, name := range names(t, f) {
		b, ok := segmentImage(t, f, name, false)
		if !ok {
			continue
		}
		for off := int64(raw.SegmentHeaderSize); off+raw.RecordHeaderSize <= int64(len(b)); off += 8 {
			h, ok := raw.ParseRecordHeader(b[off:off+raw.RecordHeaderSize], f.ID())
			if !ok {
				continue
			}
			out = append(out, rowRecord{name: name, off: off, RecordHeader: h})
		}
	}
	return out
}

func rowRecordsOfKind(t *testing.T, f *journaltest.Fixture, kind uint8) []rowRecord {
	t.Helper()
	var out []rowRecord
	for _, r := range rowRecords(t, f) {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

// rowLossRecord is one loss record read from disk, with its decoded body.
type rowLossRecord struct {
	name      string
	off       int64
	header    raw.RecordHeader
	dropped   uint64
	synced    bool
	offloaded bool
	reason    uint8
}

func rowLossRecords(t *testing.T, f *journaltest.Fixture) []rowLossRecord {
	t.Helper()
	var out []rowLossRecord
	for _, r := range rowRecordsOfKind(t, f, rkLoss) {
		b, ok := segmentImage(t, f, r.name, false)
		if !ok || r.off+raw.RecordHeaderSize+16 > int64(len(b)) {
			continue
		}
		body := b[r.off+raw.RecordHeaderSize : r.off+raw.RecordHeaderSize+16]
		flags := binary.LittleEndian.Uint64(body[8:16])
		out = append(out, rowLossRecord{
			name: r.name, off: r.off, header: r.RecordHeader,
			dropped:   binary.LittleEndian.Uint64(body[0:8]),
			synced:    flags&1 != 0,
			offloaded: flags&2 != 0,
			reason:    uint8(flags >> 8),
		})
	}
	return out
}

// rowReconciledRecord is one reconciled record on disk with its decoded body.
type rowReconciledRecord struct {
	rowRecord
	Body raw.ReconciledBody
}

func rowReconciled(t *testing.T, f *journaltest.Fixture) []rowReconciledRecord {
	t.Helper()
	var out []rowReconciledRecord
	for _, r := range rowRecordsOfKind(t, f, rkReconciled) {
		b, ok := segmentImage(t, f, r.name, false)
		if !ok || r.off+raw.RecordHeaderSize+16 > int64(len(b)) {
			continue
		}
		body := b[r.off+raw.RecordHeaderSize : r.off+raw.RecordHeaderSize+16]
		out = append(out, rowReconciledRecord{
			rowRecord: r,
			Body: raw.ReconciledBody{
				Segment: binary.LittleEndian.Uint64(body[0:8]),
				Start:   binary.LittleEndian.Uint32(body[8:12]),
				End:     binary.LittleEndian.Uint32(body[12:16]),
			},
		})
	}
	return out
}

// rowReconciledBodies returns the bodies of every reconciled record on disk.
func rowReconciledBodies(t *testing.T, f *journaltest.Fixture) []raw.ReconciledBody {
	t.Helper()
	var out []raw.ReconciledBody
	for _, r := range rowReconciled(t, f) {
		out = append(out, r.Body)
	}
	return out
}

// rowSegmentOffset returns the offset the record with the given sequence
// number lies at in its segment file, and the segment id.
func rowSegmentOffset(t *testing.T, f *journaltest.Fixture, seq uint64) (journal.SegmentID, int64) {
	t.Helper()
	for _, r := range rowRecords(t, f) {
		if r.Seq == seq {
			return idOf(t, r.name), r.off
		}
	}
	t.Fatalf("no verified record of sequence %d on disk", seq)
	return 0, 0
}
