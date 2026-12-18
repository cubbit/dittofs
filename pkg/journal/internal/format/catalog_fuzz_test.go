package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// FuzzFooter drives the footer reader with any bytes read as any segment's.
// Whatever arrives, it either reads or matches ErrNoFooter, never a panic —
// a bytes.Reader within bounds never errors, so any other error fails here;
// and whatever reads holds exactly the bytes' fields: re-encoding the
// entries, the seal marker and the trailer it names reproduces the input's
// own bytes, the entries tile the segment's records contiguously from the
// first record slot, and the last record ends at the seal marker.
func FuzzFooter(f *testing.F) {
	golden := sealedSegment(f, []CatalogEntry{testEntryA, testEntryB}, 0)

	f.Add(golden, uint64(testSegment))
	f.Add(golden, uint64(testSegment)-1)

	// Then its foils, each a real footer's neighbour: a truncation and a
	// one-byte extension; a later layout version, non-zero flags, a
	// zero-entry footer and a full seal's gap.
	f.Add(slices.Clone(golden[:len(golden)-1]), uint64(testSegment))
	f.Add(append(slices.Clone(golden), 0x00), uint64(testSegment))

	future := slices.Clone(golden)
	binary.LittleEndian.PutUint16(future[len(future)-TrailerSize+4:len(future)-TrailerSize+6], catalogLayoutVersion+1)
	rechecksumFooter(future)
	f.Add(future, uint64(testSegment))

	layout1 := slices.Clone(golden)
	binary.LittleEndian.PutUint16(layout1[len(layout1)-TrailerSize+4:len(layout1)-TrailerSize+6], 1)
	rechecksumFooter(layout1)
	f.Add(layout1, uint64(testSegment))

	flags := slices.Clone(golden)
	binary.LittleEndian.PutUint16(flags[len(flags)-TrailerSize+6:len(flags)-TrailerSize+8], 1)
	rechecksumFooter(flags)
	f.Add(flags, uint64(testSegment))

	zeroEntry := sealedSegment(f, nil, 0)
	f.Add(zeroEntry, uint64(testSegment))

	fullSeal := sealedSegment(f, []CatalogEntry{testEntryA}, 4000)
	f.Add(fullSeal, uint64(testSegment))

	// A format-3 footer whose write entry carries the piece-checksum record
	// layout in byte 62: its tiling includes the checksum table past the
	// body.
	v3Entry := CatalogEntry{
		File:         testRecordFile,
		Extent:       core.Extent{Off: testRecordFileOffset, Len: PieceSize + 1},
		RecordOffset: SegmentHeaderSize,
		Seq:          testRecordSeq,
		Version:      testRecordVersion,
		Kind:         KindWrite,
		Tag:          testRecordTag,
		Layout:       LayoutPieceChecksums,
	}
	f.Add(sealedSegment(f, []CatalogEntry{v3Entry}, 0), uint64(testSegment))

	f.Add([]byte(nil), uint64(testSegment))
	f.Add(make([]byte, TrailerSize), uint64(testSegment))

	f.Fuzz(func(t *testing.T, in []byte, segment uint64) {
		footer, err := ReadFooter(bytes.NewReader(in), int64(len(in)), testIdentity, core.SegmentID(segment))

		if err != nil {
			if !errors.Is(err, ErrNoFooter) {
				t.Fatalf("ReadFooter = %v, want ErrNoFooter: a reader within bounds never errors", err)
			}
			if footer.Offset != 0 || len(footer.Entries) != 0 {
				t.Fatalf("ReadFooter = %v with the footer %+v, want the zero footer on refusal", err, footer)
			}
			return
		}

		// What reads was written by hand from this layout: re-encoding
		// the footer's parts reproduces the input's own bytes, and the
		// rules the reader holds are seen to hold one more time.
		marker := AppendSealMarker(nil, testIdentity, SealMarker{Segment: core.SegmentID(segment), Offset: footer.Offset - SealMarkerSize})
		if !slices.Equal(marker, in[footer.Offset-SealMarkerSize:footer.Offset]) {
			t.Fatalf("the input's seal marker by hand =\n% x\nwant the input's own\n% x", marker, in[footer.Offset-SealMarkerSize:footer.Offset])
		}

		// The tiling the reader holds, seen to hold: each entry's record
		// begins where the one before it ends, from the first record
		// slot, so the entries re-encode to the input's own bytes while
		// their records' ends run to the seal marker.
		entries := []byte{}
		end := int64(SegmentHeaderSize)
		for _, e := range footer.Entries {
			if e.RecordOffset != end {
				t.Fatalf("the entry at recordOffset %d does not begin where the record before it ends, %d", e.RecordOffset, end)
			}
			end = e.RecordOffset + RecordHeader{Kind: e.Kind, Extent: core.Extent{Len: e.Extent.Len}, Layout: e.Layout}.Size()
			entries = AppendCatalogEntry(entries, e)
		}
		if !slices.Equal(entries, in[footer.Offset:footer.Offset+int64(len(footer.Entries))*CatalogEntrySize]) {
			t.Fatalf("re-encoded entries =\n% x\nwant the input's own\n% x", entries, in[footer.Offset:footer.Offset+int64(len(footer.Entries))*CatalogEntrySize])
		}

		layout := binary.LittleEndian.Uint16(in[len(in)-TrailerSize+4 : len(in)-TrailerSize+6])
		trailer := appendTrailer(nil, layout, footer.Offset, entries)
		if !slices.Equal(trailer, in[len(in)-TrailerSize:]) {
			t.Fatalf("appendTrailer(layout %d) =\n% x\nwant the input's own trailer\n% x", layout, trailer, in[len(in)-TrailerSize:])
		}

		// The extent check the reader holds, seen to hold: the last
		// record ends exactly at the seal marker.
		if end != footer.Offset-SealMarkerSize {
			t.Fatalf("the records end at %d, want the seal marker's %d", end, footer.Offset-SealMarkerSize)
		}
	})
}
