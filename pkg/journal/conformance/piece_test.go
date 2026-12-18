//go:build journal_conformance

package conformance

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// TestRFC28C_PieceChecksumRecord checks an active format-3 journal end to
// end: its format file and segment header name version 3, a 1 MiB write is a
// DJR2 record with piece checksums, a 4 KiB read of it serves the right bytes
// across a crash, and damaging the last piece leaves a read of the first piece
// intact while the read covering the damaged piece drops the record.
func TestRFC28C_PieceChecksumRecord(t *testing.T) {
	const (
		segCap  = 4 << 20
		recLen  = 1 << 20
		small   = 4 << 10
		readOff = 512<<10 + 100
	)
	f := journaltest.NewWithSegmentCapOptions(t, segCap, nil, journal.WithFormatVersion(journal.FormatVersion))
	f.WaitSpares()
	id := journaltest.File(0)
	p := pattern("v3-piece", recLen)
	write(t, f.Share(0), id, 0, p)
	syncFiles(t, f.Share(0), id)

	ff, err := raw.ParseFormat(durable(t, f, "format"))
	if err != nil {
		t.Fatalf("parse the format file: %v", err)
	}
	if ff.Version != journal.FormatVersion {
		t.Fatalf("format file version = %d, want %d", ff.Version, journal.FormatVersion)
	}
	loc := entryAt(t, f, id, 0).Location
	name := segmentName(loc.Segment)
	b := durable(t, f, name)
	if got := binary.LittleEndian.Uint16(b[4:6]); got != journal.FormatVersion {
		t.Fatalf("segment header version = %d, want %d", got, journal.FormatVersion)
	}
	if got := string(b[loc.Offset : loc.Offset+4]); got != "DJR2" {
		t.Fatalf("record magic = %q, want DJR2", got)
	}

	readSmall := func() {
		t.Helper()
		got := make([]byte, small)
		if _, missing, _, _, err := f.Share(0).ReadAt(t.Context(), id, readOff, got); err != nil || len(missing) != 0 {
			t.Fatalf("small read at %d: missing %v, err %v", readOff, missing, err)
		}
		if !bytes.Equal(got, p[readOff:readOff+small]) {
			t.Fatal("small read served the wrong bytes")
		}
	}
	readSmall()
	f.Crash()
	readSmall()

	// Damage the last payload byte, in the record's last piece, after the
	// table: the read of the first piece verifies only its own piece and
	// still serves; the read covering the damaged piece fails and drops the
	// record.
	flipAt(t, f, name, loc.Offset+raw.RecordHeaderSize+8+int64(recLen)-1)
	readSmall()
	const lastOff = recLen - small
	got := make([]byte, small)
	if n, missing, _, _, err := f.Share(0).ReadAt(t.Context(), id, lastOff, got); err != nil || n != 0 || len(missing) == 0 {
		t.Fatalf("read of the damaged piece = %d bytes, missing %v, err %v; want the extent missing", n, missing, err)
	}
}

// TestRFC28C_CatalogLayoutV3 checks that an active format-3 journal seals a
// segment holding multi-piece records with a layout-3 catalog whose entries
// carry the piece-checksum record layout, and that the open rebuilds the index
// from that catalog and serves small reads from the records.
func TestRFC28C_CatalogLayoutV3(t *testing.T) {
	f := journaltest.NewWithOptions(t, nil, journal.WithFormatVersion(journal.FormatVersion))
	recs, seg := fillSegment(t, f, 0, 0, 128<<10)
	syncFiles(t, f.Share(0), journaltest.File(0))
	f.Reopen()
	if got := f.J.Stats().Recovery.CatalogSegments; got == 0 {
		t.Fatal("the reopened journal read no segment by its catalog")
	}

	ff, err := raw.ParseFormat(durable(t, f, "format"))
	if err != nil {
		t.Fatalf("parse the format file: %v", err)
	}
	if ff.Version != journal.FormatVersion {
		t.Fatalf("format file version = %d, want %d", ff.Version, journal.FormatVersion)
	}
	b := durable(t, f, segmentName(seg))
	trailer := b[len(b)-raw.TrailerSize:]
	if got := binary.LittleEndian.Uint16(trailer[4:6]); got != 3 {
		t.Fatalf("catalog layout version = %d, want 3", got)
	}
	_, entries := trailerOf(t, b)
	if len(entries) != len(recs) {
		t.Fatalf("catalog holds %d entries, want %d", len(entries), len(recs))
	}
	for i, e := range entries {
		if got := e[62]; got != 1 {
			t.Fatalf("entry %d record layout = %d, want 1 (piece checksums)", i, got)
		}
	}

	r := recs[0]
	const off, n = 64<<10 + 17, 4 << 10
	wantBytes(t, f.Share(0), r.id, off, r.p[off:off+n])
}

// TestRFC28C_DamagedChecksumTable checks the table checksum at the read
// path: damaging an entry for a piece the read does not serve still makes
// ReadAt refuse the record, because the table is verified before any piece.
func TestRFC28C_DamagedChecksumTable(t *testing.T) {
	const (
		segCap = 4 << 20
		recLen = 1 << 20
	)
	f := journaltest.NewWithSegmentCapOptions(t, segCap, nil, journal.WithFormatVersion(journal.FormatVersion))
	f.WaitSpares()
	id := journaltest.File(0)
	p := pattern("v3-table", recLen)
	write(t, f.Share(0), id, 0, p)
	syncFiles(t, f.Share(0), id)
	loc := entryAt(t, f, id, 0).Location
	tableStart := loc.Offset + raw.RecordHeaderSize + 8 + recLen
	flipAt(t, f, segmentName(loc.Segment), tableStart+4*15+1)
	wantExtentMissing(t, f.Share(0), id, journal.Extent{Off: 0, Len: 4 << 10})
}

// TestRFC28C_PieceDamageFoundAtReopen checks the whole-record half of the
// safety argument: after a read serves an intact piece of a record whose
// last piece is damaged, reopening scans and verifies the whole record and
// reports it corrupt instead of serving it.
func TestRFC28C_PieceDamageFoundAtReopen(t *testing.T) {
	const (
		segCap = 4 << 20
		recLen = 1 << 20
	)
	f := journaltest.NewWithSegmentCapOptions(t, segCap, nil, journal.WithFormatVersion(journal.FormatVersion))
	f.WaitSpares()
	id := journaltest.File(0)
	p := pattern("v3-reopen", recLen)
	write(t, f.Share(0), id, 0, p)
	if _, err := f.Sync(0, id); err != nil {
		t.Fatalf("sync the file: %v", err)
	}
	loc := entryAt(t, f, id, 0).Location
	flipAt(t, f, segmentName(loc.Segment), loc.Offset+raw.RecordHeaderSize+8+recLen-1)

	wantBytes(t, f.Share(0), id, 0, p[:4<<10])
	f.Crash()

	wantExtentMissing(t, f.Share(0), id, journal.Extent{Off: 0, Len: 4 << 10})
	var found bool
	for _, ev := range f.J.Stats().Losses {
		if ev.File == id && ev.Reason == journal.LossCorrupt {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("the reopen reported no corrupt loss for the damaged record: %+v", f.J.Stats().Losses)
	}
}
