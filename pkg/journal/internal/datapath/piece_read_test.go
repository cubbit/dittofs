package datapath

import (
	"bytes"
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// A 4 KiB read in a multi-piece record verifies the checksum table and only
// the 64 KiB piece it serves: it does not read or check the other pieces.
func TestPieceReadFetchesOnlyTheServedPiece(t *testing.T) {
	c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(1<<20, 7)
	if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
		t.Fatal(err)
	}
	const off, size = 512<<10 + 100, 4 << 10
	p := sentinels(size)
	reads, readBytes := seam.Calls(kit.OpRead), seam.ReadBytes()
	n, missing, held, _, err := c.ReadAt(context.Background(), s, f, off, p)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != size || len(missing) != 0 {
		t.Fatalf("ReadAt = %d, missing %v; want %d, none", n, missing, size)
	}
	if !bytes.Equal(p, data[off:off+size]) {
		t.Fatal("the bytes served are not the bytes written there")
	}
	if len(held) != 1 || held[0].Extent != (core.Extent{Off: off, Len: size}) {
		t.Fatalf("held = %v, want the one piece", held)
	}
	// One header read, one checksum-table read and one piece read; the rest
	// of the megabyte is never read.
	if got := seam.Calls(kit.OpRead) - reads; got != 3 {
		t.Fatalf("the read made %d storage reads, want 3: header, table and one piece", got)
	}
	wantBytes := int64(format.RecordHeaderSize) + int64(format.PieceSize) +
		format.PieceChecksumSize*int64(len(data)/format.PieceSize)
	if got := seam.ReadBytes() - readBytes; got > wantBytes {
		t.Fatalf("the read fetched %d storage bytes, want at most %d: header, table and one piece", got, wantBytes)
	}
}

// A read that crosses a 64 KiB piece boundary verifies both pieces, so a
// corrupt byte in either fails it.
func TestPieceReadAcrossABoundaryChecksBothPieces(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flip  int64
		drops bool
	}{
		{"clean", -1, false},
		{"first piece corrupt", 10, true},
		{"second piece corrupt", format.PieceSize + 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
			s := mustShare(t, c, 1)
			f := testFile(1)
			data := pattern(1<<20, 9)
			if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
				t.Fatal(err)
			}
			r := recordOf(t, c, f, 0).Record
			if tc.flip >= 0 {
				flip(t, seam, r.Segment, payloadStart(r)+tc.flip)
			}
			const off, size = int64(format.PieceSize) - 2048, 4 << 10
			p := sentinels(size)
			n, missing, _, _, err := c.ReadAt(context.Background(), s, f, off, p)
			if err != nil {
				t.Fatalf("ReadAt: %v", err)
			}
			if tc.drops {
				if n != 0 || !bytes.Equal(p, sentinels(size)) || len(missing) != 1 || missing[0] != (core.Extent{Off: off, Len: size}) {
					t.Fatalf("read across a corrupt piece served %d bytes, missing %v; want the extent missing", n, missing)
				}
				if _, ok := c.Index().Lookup(f, 0); ok {
					t.Fatal("the corrupt record is still held")
				}
				return
			}
			if n != size || len(missing) != 0 || !bytes.Equal(p, data[off:off+size]) {
				t.Fatalf("read = %d, missing %v, bytes equal %v; want %d bytes", n, missing, bytes.Equal(p, data[off:off+size]), size)
			}
		})
	}
}

// Since needs only a write's modification time. Under format 3 it verifies
// piece 0 alone, so a corrupt later piece does not fail Since or drop the
// record; a read of the damaged piece still does both.
func TestSinceOfLargeWriteVerifiesOnlyPieceZero(t *testing.T) {
	c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
	s := mustShare(t, c, 1)
	f := testFile(1)
	const size = 1 << 20
	if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(size, 11), 42); err != nil {
		t.Fatal(err)
	}
	r := recordOf(t, c, f, 0).Record
	flip(t, seam, r.Segment, payloadStart(r)+size-1)
	got := sinceAll(t, c, s, f, core.Version{})
	if len(got) != 1 || got[0].Kind != core.ChangeWrite || got[0].Mtime != 42 {
		t.Fatalf("Since over a write with a damaged last piece = %+v, want its write with mtime 42", got)
	}
	if _, ok := c.Index().Lookup(f, 0); !ok {
		t.Fatal("Since dropped the record for a piece it did not serve")
	}
}

// A damaged table is refused before any piece check, even when the piece
// the read serves has an intact entry and intact body: VerifyPayloadTable
// runs on every partial read, so corrupting an unserved table entry drops
// the whole record.
func TestPieceReadRefusesDamagedChecksumTable(t *testing.T) {
	c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
	s := mustShare(t, c, 1)
	f := testFile(1)
	data := pattern(1<<20, 13)
	if _, err := c.WriteAt(context.Background(), s, f, 0, data, 1); err != nil {
		t.Fatal(err)
	}
	r := recordOf(t, c, f, 0).Record
	const tableEntry = format.PieceChecksumSize * (1<<20/format.PieceSize - 1) // last piece's entry
	tableStart := payloadStart(r) + 1<<20
	flip(t, seam, r.Segment, tableStart+tableEntry+1)

	readUntouched(t, c, s, f, 0, 4<<10, []core.Extent{{Off: 0, Len: 4 << 10}})
	if _, ok := c.Index().Lookup(f, 0); ok {
		t.Fatal("the record with a damaged checksum table is still held")
	}
}

// A read of whole pieces of one write is read straight into p, and
// serves the bytes written wherever in the record it starts and ends. The last
// two cases take the copying path, which must serve the same.
func TestLargeReadServesTheBytesWritten(t *testing.T) {
	const piece = format.PieceSize
	const size = 4*piece + 100 // the last piece is short
	for _, tc := range []struct {
		name   string
		off, n int64
	}{
		{"the whole record", 0, size},
		{"the first pieces", 0, 2 * piece},
		{"pieces inside", piece, 2 * piece},
		{"up to the short last piece", 2 * piece, size - 2*piece},
		{"starting inside a piece", 100, 2*piece - 100},
		{"ending inside a piece", 0, 2*piece + 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
			s, f, data := mustShare(t, c, 1), testFile(1), pattern(size, 13)
			v, err := c.WriteAt(context.Background(), s, f, 0, data, 1)
			if err != nil {
				t.Fatal(err)
			}
			p := sentinels(int(tc.n) + 1) // one byte past the read, which must stay
			n, missing, held, _, err := c.ReadAt(context.Background(), s, f, tc.off, p[:tc.n])
			if err != nil {
				t.Fatalf("ReadAt: %v", err)
			}
			if int64(n) != tc.n || len(missing) != 0 {
				t.Fatalf("ReadAt = %d, missing %v; want %d, none", n, missing, tc.n)
			}
			if !bytes.Equal(p[:tc.n], data[tc.off:tc.off+tc.n]) {
				t.Fatal("the bytes served are not the bytes written there")
			}
			if p[tc.n] != sentinel {
				t.Fatal("the read wrote past the buffer it was given")
			}
			if want := (core.Held{Extent: core.Extent{Off: tc.off, Len: tc.n}, Version: v}); len(held) != 1 || held[0] != want {
				t.Fatalf("held = %v, want only %v", held, want)
			}
		})
	}
}

// A large read of a damaged record serves none of it: the whole extent is
// missing and p holds zeros, neither the damaged bytes nor the good ones read
// with them. The damage is in the first piece, whose checksum also covers the
// modification time, in one in the middle, in the last, and in that time.
func TestLargeReadOfADamagedRecordLeavesNoBytes(t *testing.T) {
	const size = 1 << 20
	for _, tc := range []struct {
		name string
		at   int64 // from the payload's first byte
	}{
		{"modification time", -1},
		{"first piece", 5},
		{"middle piece", 8*format.PieceSize + 5},
		{"last piece", size - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seam := newTestCore(t, func(o *coreOptions) { o.segmentCap = 4 << 20 })
			s, f := mustShare(t, c, 1), testFile(1)
			if _, err := c.WriteAt(context.Background(), s, f, 0, pattern(size, 9), 1); err != nil {
				t.Fatal(err)
			}
			r := recordOf(t, c, f, 0).Record
			flip(t, seam, r.Segment, payloadStart(r)+tc.at)
			p := sentinels(size)
			n, missing, held, _, err := c.ReadAt(context.Background(), s, f, 0, p)
			if err != nil {
				t.Fatalf("ReadAt: %v", err)
			}
			if want := (core.Extent{Off: 0, Len: size}); n != 0 || len(held) != 0 || len(missing) != 1 || missing[0] != want {
				t.Fatalf("ReadAt = %d, missing %v, held %v; want nothing served and %v missing", n, missing, held, want)
			}
			if !bytes.Equal(p, make([]byte, size)) {
				t.Fatal("bytes of a record that did not verify are left in p, want zeros")
			}
		})
	}
}
