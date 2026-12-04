package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// This file tests the scan over segments built by hand: records planted at
// known slots, their bytes edited with the checksum helpers so only the
// edited rule can refuse, and the outcomes asserted on the Scan's own
// fields. The scanner classifies by bytes, so the tests build the bytes the
// classification rules spell: zeros, junk, a record's own bytes, a marker's
// own — each holding exactly the evidence its rule names.
//
// plantedHeadersEqual compares a planted and an attached header: the
// planted one carries no Offset or PayloadCRC — AppendRecord fills them —
// so the comparison takes the attached one's own.
func plantedHeadersEqual(planted, attached RecordHeader) bool {
	want := planted
	want.Offset = attached.Offset
	want.PayloadCRC = attached.PayloadCRC
	return want == attached
}

// scanTestRecords returns one record of five kinds: a write and a fill with
// small payloads, a loss, a clone target, and the header-only unmark. Every
// field the decoder returns is patterned, as the golden tests' values are.
func scanTestRecords() []scanRecord {
	var recs []scanRecord
	for _, k := range []Kind{KindWrite, KindFill, KindLoss, KindCloneTarget, KindUnmark} {
		h, body := scanKindBody(k)
		recs = append(recs, scanRecord{h: h, body: body})
	}
	return recs
}

// scanKindBody is the planted header and body of one kind: every field the
// decoder hands back carries the golden tests' patterns, and the fields
// the kinds table gives as 0 are zero, as the table spells them.
func scanKindBody(kind Kind) (RecordHeader, RecordBody) {
	h := RecordHeader{
		Kind:          kind,
		Segment:       testSegment,
		File:          testRecordFile,
		Seq:           testRecordSeq,
		Version:       testRecordVersion,
		Tag:           testRecordTag,
		SyncedThrough: testRecordSyncedThrough,
		Extent:        core.Extent{Off: testRecordFileOffset, Len: testRecordLength},
	}
	var body RecordBody
	switch kind {
	case KindWrite:
		h.Extent = core.Extent{Off: testRecordFileOffset, Len: 13}
		body = RecordBody{MTime: testWriteMTime, Payload: scanPayload(13)}
	case KindFill:
		h.Extent = core.Extent{Off: testRecordFileOffset, Len: 21}
		body = RecordBody{Payload: scanPayload(21)}
	case KindLoss:
		body = RecordBody{Loss: Loss{Dropped: testLoss.Dropped, Synced: true, Reason: LossStale}}
	case KindCloneTarget:
		body = RecordBody{Clone: CloneSource{Share: testClone.Share, File: testClone.File, Off: testClone.Off, AsOf: testClone.AsOf}}
	case KindHold, KindStamp:
		h.Extent = core.Extent{}
		body = RecordBody{Cut: testCut}
	}
	return h, body
}

// TestScanAttachesEveryKindAndSeals is the clean walk: every kind's record at
// its known slot attaches with its full header — its own offset and its
// synced-through offset included — its body decoded with the payload
// dropped, no ranges, and a verifying seal marker past the last record ends
// the scan at its own offset, the bytes after it never read.
func TestScanAttachesEveryKindAndSeals(t *testing.T) {
	recs := scanTestRecords()
	seg, offs := scanSegment(t, testIdentity, recs...)
	seal := scanSeal(t, &seg, testIdentity, testSegment)
	seg = append(seg, make([]byte, 64)...) // footer bytes the scan must never read

	got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Records) != len(recs) {
		t.Fatalf("attached %d records, want %d", len(got.Records), len(recs))
	}
	for i, r := range got.Records {
		want := recs[i]
		if r.Header.Offset != offs[i] {
			t.Errorf("record %d attached at %d, want its planted slot %d", i, r.Header.Offset, offs[i])
			continue
		}
		if !plantedHeadersEqual(want.h, r.Header) {
			t.Errorf("record %d header = %+v, want the planted %+v", i, r.Header, want.h)
		}
		wantBody := want.body
		wantBody.Payload = nil
		if !recordBodiesEqual(r.Body, wantBody) {
			t.Errorf("record %d body = %+v, want %+v with the payload dropped", i, r.Body, wantBody)
		}
		if r.Body.Payload != nil {
			t.Errorf("record %d kept a %d-byte payload, want nil", i, len(r.Body.Payload))
		}
	}
	if len(got.Ranges) != 0 {
		t.Errorf("a clean segment gave ranges %+v, want none", got.Ranges)
	}
	if !got.Sealed || got.End != seal {
		t.Errorf("sealed %v at %d, want sealed at the marker's %d", got.Sealed, got.End, seal)
	}
	if got.Resynced {
		t.Errorf("a clean scan resynced, want it did not")
	}
}

// TestScanCorruptedLengthResynchronises is the resync rule whole: a
// record's length bytes edited — the checksums left stale, or redone so only
// the length's own rule can refuse — is passed over as bad bytes, the
// records around it attach, and the scan counts itself as one that
// resynchronised.
func TestScanCorruptedLengthResynchronises(t *testing.T) {
	for _, c := range []struct {
		name  string
		reset func(rec []byte)
	}{
		{"length corrupted, checksums stale", func(rec []byte) {
			binary.LittleEndian.PutUint64(rec[40:48], 4<<20)
		}},
		{"length corrupted, header rechecksummed", func(rec []byte) {
			binary.LittleEndian.PutUint64(rec[40:48], 4<<20)
			rechecksumRecord(rec, testIdentity)
		}},
	} {
		recs := scanTestRecords()
		seg, offs := scanSegment(t, testIdentity, recs...)
		size := int64(len(seg))
		seg = append(seg, make([]byte, 16)...) // a tail the planted records do not reach

		// The second record's whole bytes, at its own slot: the corruption
		// edits its length, whatever its checksums say about it.
		c.reset(seg[offs[1]:offs[2]])

		got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("%s: ScanSegment = %v, want no error: a record that does not verify is walked over, never returned", c.name, err)
		}
		if len(got.Records) != 4 {
			t.Fatalf("%s: attached %d records, want the 4 around the bad one", c.name, len(got.Records))
		}
		for i, idx := range []int{0, 2, 3, 4} {
			if got.Records[i].Header.Offset != offs[idx] {
				t.Errorf("%s: record %d attached at %d, want planted slot %d", c.name, i, got.Records[i].Header.Offset, offs[idx])
			}
		}
		want := ScanRange{Off: offs[1], End: offs[2], Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("%s: ranges = %+v, want the one RangeBad %+v", c.name, got.Ranges, want)
		}
		if !got.Resynced {
			t.Errorf("%s: want the scan to count itself resynchronised", c.name)
		}
		if got.End != size {
			t.Errorf("%s: end %d, want the segment's size %d", c.name, got.End, size)
		}
	}
}

// TestScanTwoBadRecordsCountOneResync: two corrupted records in one segment
// each leave one RangeBad, and the scan's resync contribution stays one bool
// — the counter counts scans, not resyncs.
func TestScanTwoBadRecordsCountOneResync(t *testing.T) {
	recs := scanTestRecords()
	seg, offs := scanSegment(t, testIdentity, recs...)

	binary.LittleEndian.PutUint64(seg[offs[0]:offs[1]][40:48], 4<<20)
	binary.LittleEndian.PutUint64(seg[offs[2]:offs[3]][40:48], 4<<20)

	got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Records) != 3 {
		t.Fatalf("attached %d records, want the 3 around two bad slots", len(got.Records))
	}
	if len(got.Ranges) != 2 || got.Ranges[0] != (ScanRange{Off: offs[0], End: offs[1], Kind: RangeBad}) || got.Ranges[1] != (ScanRange{Off: offs[2], End: offs[3], Kind: RangeBad}) {
		t.Fatalf("ranges = %+v, want two RangeBad over the corrupted slots", got.Ranges)
	}
	if !got.Resynced {
		t.Errorf("want the scan to count itself resynchronised")
	}
	if got.End != int64(len(seg)) {
		t.Errorf("end %d, want the size %d", got.End, len(seg))
	}
}

// TestScanZeroedMiddleRecordStaysAZeroRange: a whole record zeroed in place
// is a zero slot — a write that failed and was never acknowledged — and the
// scan steps over it as zeros, attaches the records around it and never
// counts a resync: no bad bytes were passed to find a record.
func TestScanZeroedMiddleRecordStaysAZeroRange(t *testing.T) {
	recs := scanTestRecords()
	seg, offs := scanSegment(t, testIdentity, recs...)

	clear(seg[offs[1]:offs[2]])

	got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Records) != 4 {
		t.Fatalf("attached %d records, want the 4 around the zero slot", len(got.Records))
	}
	want := ScanRange{Off: offs[1], End: offs[2], Kind: RangeZero}
	if len(got.Ranges) != 1 || got.Ranges[0] != want {
		t.Fatalf("ranges = %+v, want the one zero range %+v", got.Ranges, want)
	}
	if got.Resynced {
		t.Errorf("a zero slot stepped over counts no resync")
	}
	if got.End != int64(len(seg)) {
		t.Errorf("end %d, want the size %d", got.End, len(seg))
	}
}

// TestScanBadLastRecordReachesTheSize: a bad record with nothing verifying
// after it leaves one bad range running to the segment's end: the search
// found no header anywhere past it, so the tail is the range and the scan
// ends at the cap.
func TestScanBadLastRecordReachesTheSize(t *testing.T) {
	recs := scanTestRecords()[:2]
	seg, offs := scanSegment(t, testIdentity, recs...)

	binary.LittleEndian.PutUint64(seg[offs[1]:][40:48], 4<<20)

	size := int64(len(seg))
	got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Records) != 1 {
		t.Fatalf("attached %d records, want the first alone", len(got.Records))
	}
	want := ScanRange{Off: offs[1], End: size, Kind: RangeBad}
	if len(got.Ranges) != 1 || got.Ranges[0] != want {
		t.Fatalf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
	}
	if got.Resynced || got.Sealed {
		t.Errorf("a bad tail to the cap resynced %v sealed %v, want neither", got.Resynced, got.Sealed)
	}
	if got.End != size {
		t.Errorf("end %d, want the size %d", got.End, size)
	}
}

// TestScanTrailingZerosAreAZeroRange: records then zeros to the cap — the
// plain unwritten tail — reads one zero range to the size and ends there,
// not sealed: there is no marker to seal it.
func TestScanTrailingZerosAreAZeroRange(t *testing.T) {
	recs := scanTestRecords()[:2]
	seg, _ := scanSegment(t, testIdentity, recs...)
	tail := int64(len(seg))
	seg = append(seg, make([]byte, 32)...)
	size := int64(len(seg))

	got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Records) != 2 {
		t.Fatalf("attached %d records, want 2", len(got.Records))
	}
	want := ScanRange{Off: tail, End: size, Kind: RangeZero}
	if len(got.Ranges) != 1 || got.Ranges[0] != want {
		t.Fatalf("ranges = %+v, want the one zero range %+v", got.Ranges, want)
	}
	if got.Sealed || got.Resynced {
		t.Errorf("sealed %v resynced %v, want neither", got.Sealed, got.Resynced)
	}
	if got.End != size {
		t.Errorf("end %d, want the size %d", got.End, size)
	}
}

// TestScanZeroSlotJunkThenRecordIsOneBadRange: a slot of zeros — the first
// four bytes zero, whatever its next bytes hold — followed by junk, then a
// verifying record, is one RangeBad and never a zero range: the range's
// kind is decided by its bytes, and the scan resynchronised past them.
func TestScanZeroSlotJunkThenRecordIsOneBadRange(t *testing.T) {
	recs := scanTestRecords()[:2]
	seg, _ := scanSegment(t, testIdentity, recs...)
	badStart := int64(len(seg))
	seg = append(seg, make([]byte, 8)...)                // the zero slot
	seg = append(seg, bytes.Repeat([]byte{0xa5}, 16)...) // the junk
	seg, later := scanAppend(t, seg, testIdentity, recs[1])
	got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	if len(got.Ranges) != 1 {
		t.Fatalf("ranges = %+v, want one", got.Ranges)
	}
	r := got.Ranges[0]
	if r.Off != badStart || r.End != later || r.Kind != RangeBad {
		t.Fatalf("range = %+v, want one bad range [%d, %d)", r, badStart, later)
	}
	if len(got.Records) != 3 || got.Records[2].Header.Offset != later {
		t.Fatalf("records = %d long, last at %+v, want the record past the junk at %d", len(got.Records), got.Records, later)
	}
	if !got.Resynced {
		t.Errorf("want the scan to count itself resynchronised past bad bytes")
	}
	if got.End != int64(len(seg)) {
		t.Errorf("end %d, want the size %d", got.End, len(seg))
	}
}

// TestScanHandsBackTheRefusedHeaders covers the record whose header verifies
// but whose body does not: the scan refuses it, steps over it as bad bytes —
// range, resync count and all — and hands its header back, for recovery's
// loss record names the seq, file, extent and version the header holds, and
// a header re-decoded at the range's own start finds only the first record
// the range holds, never the second.
func TestScanHandsBackTheRefusedHeaders(t *testing.T) {
	// flipPayloadBody flips one payload byte of record i's planted body
	// without rechecksumming the header, so the header still verifies and
	// only the body's checksum refuses the record: the one edit a
	// header-verifying, body-refusing record is built by.
	flipPayloadBody := func(seg []byte, recs []scanRecord, offs []int64, i int) {
		r := recs[i]
		body := seg[offs[i]+RecordHeaderSize : offs[i+1]]
		body[len(r.body.Payload)/2] ^= 0x40
	}

	// refusedEquals tells whether the scan handed record i's header back:
	// its own offset, and its payload CRC — the field a planted header
	// does not carry, AppendRecord filled it — the returned one's own.
	refusedEquals := func(recs []scanRecord, i int, h RecordHeader, off int64) bool {
		want := recs[i].h
		want.Offset = off
		want.PayloadCRC = h.PayloadCRC
		return want == h
	}

	t.Run("two adjacent refused records", func(t *testing.T) {
		// Two body-refusing records side by side — the first two planted
		// slots — whose bytes fold into one bad range. Both headers come
		// back: the range holds both records' bytes and names neither.
		recs := scanTestRecords()[:3]
		seg, offs := scanSegment(t, testIdentity, recs...)

		flipPayloadBody(seg, recs, offs, 0)
		flipPayloadBody(seg, recs, offs, 1)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error: a record that does not verify is walked over, never returned", err)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[2] {
			t.Fatalf("records = %+v, want the one past the two refused slots attached at %d", got.Records, offs[2])
		}
		want := ScanRange{Off: offs[0], End: offs[2], Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the one bad range %+v the refused records fold into", got.Ranges, want)
		}
		if !got.Resynced {
			t.Errorf("want the scan to count itself resynchronised past the bad bytes")
		}
		if got.End != int64(len(seg)) {
			t.Errorf("end %d, want the size %d", got.End, len(seg))
		}
		if len(got.Refused) != 2 {
			t.Fatalf("refused = %+v, want both headers from inside the one bad range", got.Refused)
		}
		for i := range 2 {
			if !refusedEquals(recs, i, got.Refused[i], offs[i]) {
				t.Errorf("refused header %d = %+v, want record %d's own header at its slot %d", i, got.Refused[i], i, offs[i])
			}
		}
	})

	t.Run("a refused record found by the forward search", func(t *testing.T) {
		// A record whose length runs past the segment is refused on its
		// header alone, opening the search; the slot the search steps to
		// holds a record whose header verifies but whose body does not,
		// and past it a record that attaches. The search collects the
		// refused header exactly as the walk does, and the headers the
		// scan hands back stay ascending by their own offsets.
		recs := scanTestRecords()[:3]
		seg, offs := scanSegment(t, testIdentity, recs...)
		size := int64(len(seg))

		// The first record's length past the size: refused on the overrun
		// rule, so its own header does not come back — its length is a
		// lie, and nothing about the record can be read past it.
		binary.LittleEndian.PutUint64(seg[offs[0]:offs[1]][40:48], uint64(size+8<<20))

		flipPayloadBody(seg, recs, offs, 1)

		got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[2] {
			t.Fatalf("records = %+v, want the third record alone, attached by the search at %d", got.Records, offs[2])
		}
		want := ScanRange{Off: offs[0], End: offs[2], Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the one bad range %+v the search stepped over", got.Ranges, want)
		}
		if !got.Resynced {
			t.Error("want the scan to count itself resynchronised past the bad bytes")
		}
		if got.End != int64(len(seg)) {
			t.Errorf("end %d, want the size %d", got.End, len(seg))
		}
		if len(got.Refused) != 1 || !refusedEquals(recs, 1, got.Refused[0], offs[1]) {
			t.Fatalf("refused = %+v, want the second record's own header at its slot %d, which only the search examined", got.Refused, offs[1])
		}
	})

	t.Run("a clean scan refuses nothing", func(t *testing.T) {
		recs := scanTestRecords()
		seg, _ := scanSegment(t, testIdentity, recs...)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if len(got.Refused) != 0 {
			t.Errorf("refused = %+v, want none from records that verify", got.Refused)
		}
	})
}

// TestScanSealMarkerInPayloadDoesNotStopTheScan covers two ways a seal
// marker's bytes can appear where no marker is: a copy of this journal's
// own marker planted inside a write's payload — a client file holding a
// copy of a journal segment — and a marker written at a slot it does not
// name — its own offset wrong, for "a copy of one inside a payload never
// ends a scan" and a wrong-place one never either.
func TestScanSealMarkerInPayloadDoesNotStopTheScan(t *testing.T) {
	t.Run("a marker copied into a write's payload", func(t *testing.T) {
		// A write whose payload holds a copy of this journal's own marker
		// for a real slot: the marker's bytes name a place inside the
		// payload, so they hold the wrong place wherever they sit and the
		// write verifies whole with them in it.
		marker := AppendSealMarker(nil, testIdentity, SealMarker{Segment: testSegment, Offset: int64(testOffset%8*8) + 48})
		h, _ := scanKindBody(KindWrite)
		h.Extent = core.Extent{Off: testRecordFileOffset, Len: 96}
		body := RecordBody{MTime: testWriteMTime, Payload: slices.Concat(marker, scanPayload(64))}

		recs := scanTestRecords()[:2]
		seg, offs := scanSegment(t, testIdentity, recs...)
		seg, third := scanAppend(t, seg, testIdentity, scanRecord{h: h, body: body})
		seg, fourth := scanAppend(t, seg, testIdentity, scanTestRecords()[1])

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("the scan sealed at %d: a copy of a marker inside a payload never ends a scan", got.End)
		}
		wantOffs := []int64{offs[0], offs[1], third, fourth}
		if len(got.Records) != len(wantOffs) {
			t.Fatalf("attached %d records, want %d", len(got.Records), len(wantOffs))
		}
		for i, r := range got.Records {
			if r.Header.Offset != wantOffs[i] {
				t.Errorf("record %d attached at %d, want planted slot %d", i, r.Header.Offset, wantOffs[i])
			}
		}
		if len(got.Ranges) != 0 {
			t.Errorf("ranges = %+v, want none: every record verified", got.Ranges)
		}
		if got.End != int64(len(seg)) {
			t.Errorf("end %d, want the size %d", got.End, len(seg))
		}
	})

	t.Run("a marker for another offset at a slot", func(t *testing.T) {
		recs := scanTestRecords()[:2]
		seg, offs := scanSegment(t, testIdentity, recs...)
		size := int64(len(seg))

		// A marker that names the first record's slot, planted at the
		// second's: it verifies its checksum but holds the wrong place, so
		// the slot is bad bytes and the scan walks on.
		bad := AppendSealMarker(nil, testIdentity, SealMarker{Segment: testSegment, Offset: offs[0]})
		copy(seg[offs[1]:offs[1]+SealMarkerSize], bad)

		got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("the scan sealed at %d: a marker at the wrong place never ends a scan", got.End)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[0] {
			t.Fatalf("records = %+v, want the one before the marker alone", got.Records)
		}
		want := ScanRange{Off: offs[1], End: size, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
	})
}

// TestScanGenuineMarkerInAPayloadIsNoSeal: a write whose payload begins with
// a genuine seal marker — this journal's, this segment's, naming the very
// offset it lies at, so it verifies there — is payload, never a seal, when
// the scan reaches it. Inside a record whose header verified and whose body
// did not, the span the header gives covers it; reached by the forward
// search past a header that did not verify, a record header that verifies
// past it proves it was no seal. A marker the search finds with nothing
// verifying past it still seals: junk past it is the footer's.
func TestScanGenuineMarkerInAPayloadIsNoSeal(t *testing.T) {
	const (
		writeMTimeSize = 8          // a write body's modification time, before its payload
		lengthOff      = 40         // a record header's length field
		lengthSize     = 8          // its width
		damagedLength  = 4 << 20    // a length no record in these segments has
		payloadTail    = 64         // the payload's bytes after the marker
		flipInTail     = 40         // a payload byte past the marker, flipped to fail the body
		junkTail       = 64         // the junk bytes planted past a marker that seals
		junkByte       = byte(0xa5) // what they hold
	)

	// carrier builds the segment: two records, then the write carrying the
	// marker at its payload's first byte, then, when after is set, one more
	// record. It returns the segment, the carrier's slot, the marker's
	// offset, and the next record's slot (or the size).
	carrier := func(after bool) ([]byte, int64, int64, int64) {
		seg, _ := scanSegment(t, testIdentity, scanTestRecords()[:2]...)
		at := int64(len(seg))
		markerOff := at + RecordHeaderSize + writeMTimeSize
		marker := AppendSealMarker(nil, testIdentity, SealMarker{Segment: testSegment, Offset: markerOff})
		if _, err := DecodeSealMarker(marker, testIdentity, testSegment, markerOff); err != nil {
			t.Fatalf("the planted marker does not verify at %d, where it lies: %v; this check proves nothing", markerOff, err)
		}
		h, _ := scanKindBody(KindWrite)
		h.Extent = core.Extent{Off: testRecordFileOffset, Len: SealMarkerSize + payloadTail}
		body := RecordBody{MTime: testWriteMTime, Payload: slices.Concat(marker, scanPayload(payloadTail))}
		seg, _ = scanAppend(t, seg, testIdentity, scanRecord{h: h, body: body})
		next := int64(len(seg))
		if after {
			seg, _ = scanAppend(t, seg, testIdentity, scanTestRecords()[1])
		}
		return seg, at, markerOff, next
	}

	t.Run("the carrier's header damaged, a record past it", func(t *testing.T) {
		seg, at, markerOff, next := carrier(true)
		binary.LittleEndian.PutUint64(seg[at+lengthOff:at+lengthOff+lengthSize], damagedLength)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("sealed at %d, want not sealed: the marker at %d lies in a payload and a record verifies past it", got.End, markerOff)
		}
		if n := len(got.Records); n != 3 || got.Records[2].Header.Offset != next {
			t.Fatalf("attached %d records %+v, want 3, the last at %d past the marker", n, got.Records, next)
		}
		want := ScanRange{Off: at, End: next, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
		if !got.Resynced || got.End != int64(len(seg)) {
			t.Errorf("resynced %v end %d, want resynced and the size %d", got.Resynced, got.End, len(seg))
		}
	})

	t.Run("the carrier's body damaged, nothing past it", func(t *testing.T) {
		seg, at, markerOff, _ := carrier(false)
		seg[markerOff+SealMarkerSize+flipInTail] ^= junkByte

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("sealed at %d, want not sealed: the marker at %d lies inside the refused record at %d", got.End, markerOff, at)
		}
		if len(got.Refused) != 1 || got.Refused[0].Offset != at {
			t.Fatalf("refused %+v, want the carrier at %d", got.Refused, at)
		}
		want := ScanRange{Off: at, End: int64(len(seg)), Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
		if got.End != int64(len(seg)) {
			t.Errorf("end %d, want the size %d", got.End, len(seg))
		}
	})

	t.Run("a marker found by search with junk past it", func(t *testing.T) {
		seg, _ := scanSegment(t, testIdentity, scanTestRecords()[:2]...)
		damaged := int64(len(seg))
		seg = append(seg, bytes.Repeat([]byte{junkByte}, junkTail)...)
		seal := scanSeal(t, &seg, testIdentity, testSegment)
		seg = append(seg, bytes.Repeat([]byte{junkByte}, junkTail)...)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if !got.Sealed || got.End != seal {
			t.Fatalf("sealed %v end %d, want sealed at the marker's %d: nothing verifies past it", got.Sealed, got.End, seal)
		}
		want := ScanRange{Off: damaged, End: seal, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
	})

	// The header-only walk refuses no header and so never widens the
	// span a refused record covers: where the carrier's header verifies
	// it attaches the carrier and steps over the marker by its length,
	// and where the header does not, a record attached past the marker
	// refutes it as in the verifying walk.
	t.Run("through ScanSegmentHeaders", func(t *testing.T) {
		headers := func(seg []byte) Scan {
			t.Helper()
			got, err := ScanSegmentHeaders(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
			if err != nil {
				t.Fatalf("ScanSegmentHeaders = %v, want no error", err)
			}
			return got
		}

		seg, at, markerOff, next := carrier(true)
		binary.LittleEndian.PutUint64(seg[at+lengthOff:at+lengthOff+lengthSize], damagedLength)
		got := headers(seg)
		if got.Sealed || len(got.Records) != 3 || got.Records[2].Header.Offset != next {
			t.Errorf("the carrier's header damaged: sealed %v at %d with records %+v, want not sealed and 3 records, the last at %d past the marker at %d",
				got.Sealed, got.End, got.Records, next, markerOff)
		}
		if want := (ScanRange{Off: at, End: next, Kind: RangeBad}); len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("the carrier's header damaged: ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}

		seg, at, markerOff, _ = carrier(false)
		seg[markerOff+SealMarkerSize+flipInTail] ^= junkByte
		got = headers(seg)
		if got.Sealed || len(got.Records) != 3 || got.Records[2].Header.Offset != at || len(got.Ranges) != 0 {
			t.Errorf("the carrier's body damaged: sealed %v at %d with records %+v and ranges %+v, want not sealed, the carrier attached at %d by its header and no range: the marker at %d is stepped over by its length",
				got.Sealed, got.End, got.Records, got.Ranges, at, markerOff)
		}
		if len(got.Refused) != 0 || got.End != int64(len(seg)) {
			t.Errorf("the carrier's body damaged: refused %+v end %d, want none refused and the size %d", got.Refused, got.End, len(seg))
		}

		seg, _ = scanSegment(t, testIdentity, scanTestRecords()[:2]...)
		damaged := int64(len(seg))
		seg = append(seg, bytes.Repeat([]byte{junkByte}, junkTail)...)
		seal := scanSeal(t, &seg, testIdentity, testSegment)
		seg = append(seg, bytes.Repeat([]byte{junkByte}, junkTail)...)
		got = headers(seg)
		if !got.Sealed || got.End != seal {
			t.Errorf("a marker found by search: sealed %v end %d, want sealed at the marker's %d", got.Sealed, got.End, seal)
		}
		if want := (ScanRange{Off: damaged, End: seal, Kind: RangeBad}); len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("a marker found by search: ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
	})
}

// TestScanGenuineMarkerPastARangeHoldsAgainstDebris: a genuine seal marker
// the forward search finds past a range, followed by a torn write's debris —
// a record whose header verifies and whose body does not — still seals at
// the marker in both walks, and nothing past it attaches or comes back
// refused: bytes after a seal marker belong to the footer, never to
// records. Only a record attached past a candidate refutes it, so the
// header-only walk reads the debris's body to agree with the verifying one.
func TestScanGenuineMarkerPastARangeHoldsAgainstDebris(t *testing.T) {
	const (
		junkTail       = 64         // the bad bytes the range holds before the marker
		junkByte       = byte(0xa5) // what they hold
		writeMTimeSize = 8          // a write body's modification time, before its payload
	)
	seg, _ := scanSegment(t, testIdentity, scanTestRecords()[:2]...)
	damaged := int64(len(seg))
	seg = append(seg, bytes.Repeat([]byte{junkByte}, junkTail)...)
	seal := scanSeal(t, &seg, testIdentity, testSegment)
	seg, debris := scanAppend(t, seg, testIdentity, scanTestRecords()[0])
	seg[debris+RecordHeaderSize+writeMTimeSize] ^= junkByte // the debris's payload, so its body fails
	if _, err := DecodeRecordHeader(seg[debris:debris+RecordHeaderSize], testIdentity, testSegment, debris); err != nil {
		t.Fatalf("the debris's header does not verify at %d: %v; this check proves nothing", debris, err)
	}

	for _, walk := range []struct {
		name string
		scan func(io.ReaderAt, int64, core.JournalID, core.SegmentID) (Scan, error)
	}{
		{"ScanSegment", ScanSegment},
		{"ScanSegmentHeaders", ScanSegmentHeaders},
	} {
		t.Run(walk.name, func(t *testing.T) {
			got, err := walk.scan(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
			if err != nil {
				t.Fatalf("%s = %v, want no error", walk.name, err)
			}
			if !got.Sealed || got.End != seal {
				t.Fatalf("sealed %v end %d, want sealed at the marker's %d: the debris at %d past it is the footer's", got.Sealed, got.End, seal, debris)
			}
			if n := len(got.Records); n != 2 || got.Records[n-1].Header.Offset >= seal {
				t.Errorf("attached %d records %+v, want the 2 before the marker and none past it", n, got.Records)
			}
			if len(got.Refused) != 0 {
				t.Errorf("refused %+v, want none: a header past the marker is the footer's, never a record's", got.Refused)
			}
			want := ScanRange{Off: damaged, End: seal, Kind: RangeBad}
			if len(got.Ranges) != 1 || got.Ranges[0] != want {
				t.Errorf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
			}
		})
	}
}

// TestScanJournalBytesInAPayloadAttachNothing: a write whose payload holds a
// copy of a segment of this journal — records at slots of its copy, a seal
// marker included — attaches none of the copy's interior, whether the write
// itself verifies (the walked record's own boundaries span the whole copy)
// or its header is damaged so the forward search reads through the copy.
// Every record inside names the offset it carried in the old segment, so
// none verifies at the place the copy holds it.
func TestScanJournalBytesInAPayloadAttachNothing(t *testing.T) {
	// The copy: two records and a seal marker, planted at the slots of
	// their own copy — its first record at 48 — and the outer write's
	// payload shifts them deeper into this segment, so none of their
	// stored own offsets names the place this segment holds them at.
	copySeg, _ := scanSegment(t, testIdentity, scanTestRecords()[:2]...)
	copySeal := scanSeal(t, &copySeg, testIdentity, testSegment)

	build := func() ([]byte, []int64, int64, int64) {
		h, _ := scanKindBody(KindWrite)
		h.Extent = core.Extent{Off: testRecordFileOffset, Len: int64(len(copySeg))}
		body := RecordBody{MTime: testWriteMTime, Payload: copySeg}

		recs := scanTestRecords()[:1]
		seg, offs := scanSegment(t, testIdentity, recs...)
		seg, writeOff := scanAppend(t, seg, testIdentity, scanRecord{h: h, body: body})
		seg, after := scanAppend(t, seg, testIdentity, scanTestRecords()[1])
		return seg, offs, writeOff, after
	}

	t.Run("the write intact", func(t *testing.T) {
		seg, offs, writeOff, after := build()
		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if len(got.Records) != 3 {
			t.Fatalf("attached %d records, want the 3 around the copy: %+v", len(got.Records), got.Records)
		}
		for i, want := range []int64{offs[0], writeOff, after} {
			if got.Records[i].Header.Offset != want {
				t.Errorf("record %d attached at %d, want planted slot %d", i, got.Records[i].Header.Offset, want)
			}
		}
		if len(got.Ranges) != 0 {
			t.Errorf("ranges = %+v, want none", got.Ranges)
		}
	})

	t.Run("the write's header damaged so the search runs through the copy", func(t *testing.T) {
		seg, offs, writeOff, after := build()
		// The write's length bytes corrupted, checksums stale: the walk
		// refuses the record and the forward search runs through the copy
		// looking for a header that verifies at its own place.
		binary.LittleEndian.PutUint64(seg[writeOff : writeOff+96][40:48], 4<<20)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("the scan sealed at %d: the copy's marker names its own copy's slot %d, never this segment's", got.End, copySeal)
		}
		for _, r := range got.Records {
			if r.Header.Offset == writeOff {
				t.Errorf("attached the damaged write at its own slot %d", writeOff)
			}
		}
		want := []int64{offs[0], after}
		if len(got.Records) != len(want) {
			t.Fatalf("attached %d records, want the %d around the copy: %+v", len(got.Records), len(want), got.Records)
		}
		for i, w := range want {
			if got.Records[i].Header.Offset != w {
				t.Errorf("record %d attached at %d, want planted slot %d", i, got.Records[i].Header.Offset, w)
			}
		}
		one := ScanRange{Off: writeOff, End: after, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != one {
			t.Errorf("ranges = %+v, want the one bad range %+v", got.Ranges, one)
		}
		if !got.Resynced {
			t.Errorf("want the scan to count itself resynchronised")
		}
	})
}

// TestScanRecycledSegmentKeepsOnlyTheNewLife: a segment's earlier life,
// written under another segment id, lies under the new life's records —
// none of its records or its seal marker verifies here, so none is attached
// and none ends the scan; the old bytes past the new life's last record
// stay one bad range to the cap, which a scan over a fresh segment's zeros
// would read as the tail instead.
func TestScanRecycledSegmentKeepsOnlyTheNewLife(t *testing.T) {
	// The old life: two header-only records under the previous segment id,
	// a seal marker under it, planted from the first record slot as the
	// old segment itself was. Only the first record's slot at 48 and the
	// second's at 144 are used below; the marker's sits at 240.
	below := func(segment core.SegmentID) []scanRecord {
		var recs []scanRecord
		for range 2 {
			h, body := scanKindBody(KindUnmark)
			h.Segment = segment
			recs = append(recs, scanRecord{h: h, body: body})
		}
		return recs
	}
	oldSeg, _ := scanSegment(t, testIdentity, below(testSegment-1)...)
	oldSeal := scanSeal(t, &oldSeg, testIdentity, testSegment-1)

	// The new life's record, of the same header-only kind so its slot is
	// the same 96 bytes wide as the old life's first: overwriting the
	// start leaves the old second record and marker on the device.
	newLife := func(offset int64) scanRecord {
		h, body := scanKindBody(KindUnmark)
		h.Segment = testSegment
		h.Offset = offset
		return scanRecord{h: h, body: body}
	}

	t.Run("old bytes past the new record are one bad range", func(t *testing.T) {
		seg := slices.Concat(oldSeg[:48], AppendRecord(nil, testIdentity, newLife(48).h, RecordBody{}), oldSeg[144:])
		size := int64(len(seg))

		got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Fatalf("the scan sealed at %d: the old life's marker at %d names the old id and never ends a new life's scan", got.End, oldSeal)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != 48 {
			t.Fatalf("records = %+v, want the new life's first alone", got.Records)
		}
		want := ScanRange{Off: 144, End: size, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the old bytes past the new record one bad range %+v", got.Ranges, want)
		}
		if got.Resynced {
			t.Errorf("a range that found no record counts no resync")
		}
	})

	t.Run("a new record past old bytes is found and attached", func(t *testing.T) {
		// The new life's A at 48, the second record's slot keeping the old
		// life's second record — whose header names the old id — and the
		// new life's C at 240, over the old marker's slot. The forward
		// search reads the old bytes over and finds C.
		var seg []byte
		seg = append(seg, oldSeg[:48]...)
		a := newLife(48)
		seg = AppendRecord(seg, testIdentity, a.h, a.body)
		if int64(len(seg)) != 144 {
			t.Fatalf("record A ends at %d, want 144: the old second record's own slot", len(seg))
		}
		seg = append(seg, oldSeg[144:240]...)
		c := newLife(240)
		seg = AppendRecord(seg, testIdentity, c.h, c.body)
		size := int64(len(seg))

		got, err := ScanSegment(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if len(got.Records) != 2 || got.Records[0].Header.Offset != 48 || got.Records[1].Header.Offset != 240 {
			t.Fatalf("records = %+v, want the new life's at 48 and 240", got.Records)
		}
		want := ScanRange{Off: 144, End: 240, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the old second record one bad range %+v", got.Ranges, want)
		}
		if !got.Resynced {
			t.Errorf("want the scan to count itself resynchronised past the old bytes")
		}
		if got.End != size {
			t.Errorf("end %d, want the size %d", got.End, size)
		}
	})
}

// TestScanStopsAtAKindOrEpochItCannotRead: the walk and the forward search
// both stop at a header this format version cannot read over — an unknown
// kind, or a non-zero version epoch — returning the records attached before
// it, the error the decode made, and End at the slot itself, never stepping
// the record over by any length. A clone target's AsOf epoch stops the scan
// the same way, in VerifyRecordBody where the body's own bytes are read.
func TestScanStopsAtAKindOrEpochItCannotRead(t *testing.T) {
	cases := func() ([]byte, []int64) {
		return scanSegment(t, testIdentity, scanTestRecords()...)
	}

	t.Run("unknown kind on the walk", func(t *testing.T) {
		seg, offs := cases()
		for _, kind := range []byte{17, 128} {
			s := slices.Clone(seg) // a fresh copy each pass, the offsets unchanged
			s[offs[1]+4] = kind
			rechecksumRecord(s[offs[1]:offs[1]+96], testIdentity)

			got, err := ScanSegment(bytes.NewReader(s), int64(len(s)), testIdentity, testSegment)
			if !errors.Is(err, ErrUnknownKind) {
				t.Fatalf("kind %d: ScanSegment = %v, want ErrUnknownKind", kind, err)
			}
			if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[0] {
				t.Errorf("kind %d: records = %+v, want the first alone before the stop", kind, got.Records)
			}
			if got.End != offs[1] {
				t.Errorf("kind %d: end %d, want the stopping slot %d itself", kind, got.End, offs[1])
			}
			if got.Sealed || got.Resynced {
				t.Errorf("kind %d: sealed %v resynced %v, want neither", kind, got.Sealed, got.Resynced)
			}
		}
	})

	t.Run("unknown kind reached by the forward search", func(t *testing.T) {
		seg, offs := cases()
		// The first record's length damaged so the search runs from it,
		// the second made an unknown kind: the search reads the bad slot
		// at the first record's own offset, then the unknown kind's, and
		// stops there — with the bad range before it reported.
		binary.LittleEndian.PutUint64(seg[offs[0] : offs[0]+96][40:48], 4<<20)
		seg[offs[1]+4] = 17
		rechecksumRecord(seg[offs[1]:offs[1]+96], testIdentity)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if !errors.Is(err, ErrUnknownKind) {
			t.Fatalf("ScanSegment = %v, want ErrUnknownKind", err)
		}
		if got.End != offs[1] {
			t.Fatalf("end %d, want the stopping slot %d itself", got.End, offs[1])
		}
		want := ScanRange{Off: offs[0], End: offs[1], Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the one before the stop, %+v", got.Ranges, want)
		}
		if len(got.Records) != 0 {
			t.Errorf("records = %+v, want none attached", got.Records)
		}
		if got.Resynced {
			t.Error("resynced, want none: nothing was attached after the range")
		}
	})

	t.Run("a non-zero version epoch in a header", func(t *testing.T) {
		seg, offs := cases()
		binary.LittleEndian.PutUint64(seg[offs[1] : offs[1]+96][56:64], 1)
		rechecksumRecord(seg[offs[1]:offs[1]+96], testIdentity)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if !errors.Is(err, ErrNonZeroEpoch) {
			t.Fatalf("ScanSegment = %v, want ErrNonZeroEpoch", err)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[0] {
			t.Errorf("records = %+v, want the first alone before the stop", got.Records)
		}
		if got.End != offs[1] {
			t.Errorf("end %d, want the stopping slot %d itself", got.End, offs[1])
		}
	})

	t.Run("a non-zero AsOf epoch in a clone target's body", func(t *testing.T) {
		// The clone target is appended with the epoch this format
		// requires of it, zero — a record holding a non-zero one cannot
		// be built — and its body's AsOf epoch bytes are then set, with
		// both checksums redone: VerifyRecordBody is the only place left
		// to refuse it, and the stop it makes is the record's own slot.
		h, body := scanKindBody(KindCloneTarget)
		seg, _ := scanSegment(t, testIdentity, scanTestRecords()[:2]...)
		seg, at := scanAppend(t, seg, testIdentity, scanRecord{h: h, body: body})
		atBody := seg[at+96 : at+96+56]
		binary.LittleEndian.PutUint64(atBody[40:48], 1)
		rechecksumRecordBody(seg[at:at+96+56], testIdentity, 56)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if !errors.Is(err, ErrNonZeroEpoch) {
			t.Fatalf("ScanSegment = %v, want ErrNonZeroEpoch: the AsOf epoch is read in VerifyRecordBody", err)
		}
		if got.End != at {
			t.Errorf("end %d, want the clone target's own slot %d", got.End, at)
		}
		for _, r := range got.Records {
			if r.Header.Offset >= at {
				t.Errorf("attached a record at %d, past the stop at %d", r.Header.Offset, at)
			}
		}
		if len(got.Ranges) != 0 || got.Resynced {
			t.Errorf("ranges = %+v resynced %v, want a clean walk before the stop", got.Ranges, got.Resynced)
		}
	})
}

// TestScanFindsASealMarkerBySearchAfterBadBytes: the forward search resumes
// past a zero slot and past a bad one at a verifying seal marker, because the
// marker proves everything before it synced — the range it reports ends at
// the marker's own offset, the scan seals there, and neither recovery counts
// a resync, for nothing was attached past the damage.
func TestScanFindsASealMarkerBySearchAfterBadBytes(t *testing.T) {
	for _, name := range []string{"zero", "bad"} {
		t.Run("after a "+name+" slot", func(t *testing.T) {
			recs := scanTestRecords()[:2]
			seg, _ := scanSegment(t, testIdentity, recs...)
			damaged := int64(len(seg))
			if name == "zero" {
				seg = append(seg, make([]byte, 16)...)
			} else {
				junk := make([]byte, 16)
				for i := range junk {
					junk[i] = 0xa5
				}
				seg = append(seg, junk...)
			}
			seal := scanSeal(t, &seg, testIdentity, testSegment)

			got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
			if err != nil {
				t.Fatalf("ScanSegment = %v, want no error", err)
			}
			kind := RangeZero
			if name == "bad" {
				kind = RangeBad
			}
			want := ScanRange{Off: damaged, End: seal, Kind: kind}
			if len(got.Ranges) != 1 || got.Ranges[0] != want {
				t.Fatalf("ranges = %+v, want one, %+v", got.Ranges, want)
			}
			if !got.Sealed || got.End != seal {
				t.Errorf("sealed %v end %d, want sealed at the marker's own offset %d", got.Sealed, got.End, seal)
			}
			if got.Resynced {
				t.Error("resynced, want none: nothing attached past the damage")
			}
			if len(got.Records) != 2 {
				t.Errorf("records = %d, want the two before the damage", len(got.Records))
			}
		})
	}
}

// TestScanRefusesASegmentTooShortForASlot: a size below the first record
// slot cannot hold one record, so the scan refuses it — wrapped in
// ErrDamaged, as a segment too short for anything its rules speak of — and
// returns an empty Scan, for nothing was read at all. At exactly the
// header's own size the walk has nothing to walk: an empty scan ends there.
func TestScanRefusesASegmentTooShortForASlot(t *testing.T) {
	for _, size := range []int64{0, 1, 47} {
		got, err := ScanSegment(bytes.NewReader(nil), size, testIdentity, testSegment)
		if !errors.Is(err, ErrDamaged) {
			t.Errorf("size %d: ScanSegment = %v, want ErrDamaged", size, err)
		}
		if len(got.Records) != 0 || len(got.Ranges) != 0 || got.Sealed || got.Resynced || got.End != 0 {
			t.Errorf("size %d: scan = %+v, want the zero Scan: nothing was read", size, got)
		}
	}

	seg := AppendSegmentHeader(nil, testSegmentHeader)
	got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
	if err != nil {
		t.Fatalf("ScanSegment = %v, want no error", err)
	}
	want := Scan{End: SegmentHeaderSize}
	if len(got.Records) != 0 || len(got.Ranges) != 0 || got.Sealed || got.Resynced || got.End != want.End {
		t.Errorf("scan = %+v, want the empty one ending at the first slot, %+v", got, want)
	}
}

// TestScanEdges: a record slot cut short by the segment's end — a header
// fewer than 96 bytes, a marker fewer than 32 — is bad, walked into the
// range the forward search reports, never read as the record or the marker
// it promised; and a size not a multiple of 8 ends the walk on a slot fewer
// than 8 bytes long, whose bytes join the range they end in.
func TestScanEdges(t *testing.T) {
	t.Run("a header the segment ends short of", func(t *testing.T) {
		// A whole unmark record then a DJR1 prefix with only 40 bytes
		// left: the truncated header is bad, the search finds nothing
		// after it, and the one range runs to the size — bad by its
		// bytes, the truncated header among them.
		recs := scanTestRecords()[:1]
		seg, offs := scanSegment(t, testIdentity, recs...)
		cut := int64(len(seg))
		seg = append(seg, seg[offs[0]:offs[0]+40]...) // a header's prefix, its slice cut short
		copy(seg[cut:cut+4], "DJR1")
		rechecksumRecord(seg[cut:cut+40], testIdentity)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error: a short header is bad, not a stop", err)
		}
		want := ScanRange{Off: cut, End: int64(len(seg)), Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the short header reported bad to the size, %+v", got.Ranges, want)
		}
		if len(got.Records) != 1 || got.Records[0].Header.Offset != offs[0] {
			t.Errorf("records = %+v, want the whole record before the cut alone", got.Records)
		}
	})

	t.Run("a marker the segment ends short of", func(t *testing.T) {
		// A whole record then a DJS1 prefix with 8 bytes left: the
		// truncated marker is bad too, so the segment is not sealed and
		// the tail range runs to the size.
		recs := scanTestRecords()[:1]
		seg, offs := scanSegment(t, testIdentity, recs...)
		cut := int64(len(seg))
		seg = append(seg, make([]byte, 8)...)
		copy(seg[cut:cut+4], "DJS1")

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		if got.Sealed {
			t.Error("sealed, want not: a marker cut short of its 32 bytes is not a marker")
		}
		want := ScanRange{Off: cut, End: int64(len(seg)), Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the short marker reported bad to the size, %+v", got.Ranges, want)
		}
		_ = offs
	})

	t.Run("a residue under the telling four bytes", func(t *testing.T) {
		// One, two and three bytes past the header: fewer than the
		// four a slot is told by, so the slot holds neither a prefix
		// to read nor a record, and its bytes end in the range the
		// search reports to the size — zero bytes a zero range, a
		// byte not zero a bad one.
		for _, residue := range []int{1, 2, 3} {
			for _, byte_ := range []struct {
				name string
				b    byte
				kind ScanRangeKind
			}{{"zero", 0, RangeZero}, {"junk", 0xa5, RangeBad}} {
				seg := AppendSegmentHeader(nil, testSegmentHeader)
				seg = append(seg, bytes.Repeat([]byte{byte_.b}, residue)...)

				got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
				if err != nil {
					t.Fatalf("residue %d: ScanSegment = %v, want no error", residue, err)
				}
				want := ScanRange{Off: SegmentHeaderSize, End: int64(len(seg)), Kind: byte_.kind}
				if len(got.Ranges) != 1 || got.Ranges[0] != want {
					t.Errorf("residue %d, %s: ranges = %+v, want the residue in one range %+v", residue, byte_.name, got.Ranges, want)
				}
				if got.End != int64(len(seg)) {
					t.Errorf("residue %d, %s: end %d, want the size %d", residue, byte_.name, got.End, len(seg))
				}
				if len(got.Records) != 0 || got.Sealed || got.Resynced {
					t.Errorf("residue %d, %s: records %d sealed %v resynced %v, want nothing but the range", residue, byte_.name, len(got.Records), got.Sealed, got.Resynced)
				}
			}
		}
	})

	t.Run("a size not a multiple of 8", func(t *testing.T) {
		// Four bytes past a whole record's end: the walk's last slot
		// holds fewer bytes than the grid it walks on, so it holds
		// neither a prefix nor a record; its bytes end in the range
		// the search reports to the size.
		recs := scanTestRecords()[:1]
		seg, _ := scanSegment(t, testIdentity, recs...)
		tail := int64(len(seg))
		seg = append(seg, 0xa5, 0xa5, 0xa5, 0xa5)

		got, err := ScanSegment(bytes.NewReader(seg), int64(len(seg)), testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegment = %v, want no error", err)
		}
		want := ScanRange{Off: tail, End: int64(len(seg)), Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Errorf("ranges = %+v, want the residue reported bad to the size, %+v", got.Ranges, want)
		}
		if got.End != int64(len(seg)) {
			t.Errorf("end %d, want the size %d", got.End, len(seg))
		}
	})
}

// TestScanSearchConsumesAnAllZeroWindowAsOne is the empty-tail fast path: the
// forward search over bytes an unsealed preallocated segment holds past its
// last record — megabytes the journal never wrote, all zero — crosses them a
// few examinations per window it fills, not one every eight bytes, for no
// record header and no marker verifies in bytes the window holds all zero.
// The scan it hands back is the same either way: both records, one zero range
// to the size, no seal, no resync, the end at the size. The second row is the
// zero run that ends inside a window instead of at the segment's end — one
// junk byte amid the zeros, the shape a torn or failed large write leaves —
// which the search must also cross a few examinations per window, never
// rescanning the zeros once per slot: a per-slot rescan of a run of H zero
// bytes is O(H squared over sixteen), seconds over one window.
func TestScanSearchConsumesAnAllZeroWindowAsOne(t *testing.T) {
	t.Run("an all-zero tail", func(t *testing.T) {
		recs := scanTestRecords()[:2]
		seg, _ := scanSegment(t, testIdentity, recs...)
		tail := int64(len(seg))
		seg = append(seg, make([]byte, 3*scanWindow+4096)...)
		size := int64(len(seg))

		got, err := ScanSegmentHeaders(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegmentHeaders = %v, want no error", err)
		}
		if len(got.Records) != 2 {
			t.Fatalf("attached %d records, want 2", len(got.Records))
		}
		want := ScanRange{Off: tail, End: size, Kind: RangeZero}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the one zero range %+v", got.Ranges, want)
		}
		if got.Sealed || got.Resynced {
			t.Errorf("sealed %v resynced %v, want neither", got.Sealed, got.Resynced)
		}
		if got.End != size {
			t.Errorf("end %d, want the size %d", got.End, size)
		}

		sc := scanner{
			r:          bytes.NewReader(seg),
			size:       size,
			identity:   testIdentity,
			segment:    testSegment,
			window:     make([]byte, min(scanWindow, size)),
			headerOnly: true,
		}
		end, found, zeroRun, err := sc.search(tail, tail)
		if err != nil {
			t.Fatalf("the search over the zero tail = %v, want no error", err)
		}
		if found.outcome != slotNothing || end != size || !zeroRun {
			t.Fatalf(
				"the search over the zero tail: found %v, end %d, zeroRun %v, want nothing found at the size %d all zero",
				found.outcome, end, zeroRun, size,
			)
		}
		// The bound: the search enters each window it crosses with one
		// examination, and the walk's records are examined before it; a search
		// that steps one slot at a time over the zeros exceeds it by orders of
		// the tail's own size.
		bound := 2*((size-tail)/scanWindow+1) + 8
		if n := sc.examinedSlots; int64(n) > bound {
			t.Fatalf(
				"the zero search examined %d slots, want at most %d, a few per window it crosses, not one every eight bytes",
				n, bound,
			)
		}
	})

	t.Run("a non-zero byte inside a window", func(t *testing.T) {
		recs := scanTestRecords()[:2]
		seg, _ := scanSegment(t, testIdentity, recs...)
		tail := int64(len(seg))
		seg = append(seg, make([]byte, scanWindow+scanWindow/2)...)
		seg[len(seg)-1] = 0xFF // the junk byte, mid-window of the second window
		seg = append(seg, make([]byte, scanWindow)...)
		size := int64(len(seg))

		got, err := ScanSegmentHeaders(bytes.NewReader(seg), size, testIdentity, testSegment)
		if err != nil {
			t.Fatalf("ScanSegmentHeaders = %v, want no error", err)
		}
		if len(got.Records) != 2 {
			t.Fatalf("attached %d records, want 2", len(got.Records))
		}
		// One bad range, for the run holds a byte that is not zero; no record
		// verifies past it, so nothing resyncs.
		want := ScanRange{Off: tail, End: size, Kind: RangeBad}
		if len(got.Ranges) != 1 || got.Ranges[0] != want {
			t.Fatalf("ranges = %+v, want the one bad range %+v", got.Ranges, want)
		}
		if got.Sealed || got.Resynced {
			t.Errorf("sealed %v resynced %v, want neither", got.Sealed, got.Resynced)
		}
		if got.End != size {
			t.Errorf("end %d, want the size %d", got.End, size)
		}

		sc := scanner{
			r:          bytes.NewReader(seg),
			size:       size,
			identity:   testIdentity,
			segment:    testSegment,
			window:     make([]byte, min(scanWindow, size)),
			headerOnly: true,
		}
		end, found, zeroRun, err := sc.search(tail, tail)
		if err != nil {
			t.Fatalf("the search over the junked zeros = %v, want no error", err)
		}
		if found.outcome != slotNothing || end != size || zeroRun {
			t.Fatalf(
				"the search over the junked zeros: found %v, end %d, zeroRun %v, want nothing found at the size %d with the run not zero",
				found.outcome, end, zeroRun, size,
			)
		}
		bound := 2*((size-tail)/scanWindow+1) + 16
		if n := sc.examinedSlots; int64(n) > bound {
			t.Fatalf(
				"the junked search examined %d slots, want at most %d, a few per window it crosses and a few around the junk byte, not a rescan of the zeros per slot",
				n, bound,
			)
		}
	})
}

// firstNonZero finds the first byte that is not zero wherever it sits: at the
// first and last byte of a block, either side of a block's edge, at the end of
// a length that is no whole number of blocks, ahead of a later non-zero byte,
// and nowhere at all.
func TestFirstNonZeroFindsTheFirstByteThatIsNotZero(t *testing.T) {
	block := zeroBlock
	for _, n := range []int{0, 1, 7, block - 1, block, block + 1, 3*block + 5} {
		b := make([]byte, n)
		if got := firstNonZero(b); got != -1 {
			t.Errorf("firstNonZero of %d zero bytes = %d, want -1", n, got)
		}
		for _, at := range []int{0, 1, block - 1, block, block + 1, 2*block + 3, n - 1} {
			if at < 0 || at >= n {
				continue
			}
			b := make([]byte, n)
			b[at] = 0x5a
			if at+1 < n {
				b[n-1] = 1 // a later byte that is not zero must not win
			}
			if got := firstNonZero(b); got != at {
				t.Errorf("firstNonZero of %d bytes with the first non-zero byte at %d = %d, want %d", n, at, got, at)
			}
		}
	}
}

// BenchmarkScanSegmentHeadersOverZeros walks the shape a reopened journal's
// newest segment has: a few records, then zeros to the segment's cap, which
// the forward search reads to the end.
func BenchmarkScanSegmentHeadersOverZeros(b *testing.B) {
	seg, _ := scanSegment(b, testIdentity, scanTestRecords()...)
	seg = append(seg, make([]byte, 64<<20-len(seg))...)
	r := bytes.NewReader(seg)
	b.SetBytes(int64(len(seg)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ScanSegmentHeaders(r, int64(len(seg)), testIdentity, testSegment); err != nil {
			b.Fatal(err)
		}
	}
}
