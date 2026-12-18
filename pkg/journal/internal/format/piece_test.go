package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// independentPieceCRC is an independent account of a piece checksum:
// CRC32C of the journal identity, then the piece index as eight little-endian
// bytes, then the piece's body bytes.
func independentPieceCRC(identity core.JournalID, piece int, body []byte) uint32 {
	var idx [8]byte
	binary.LittleEndian.PutUint64(idx[:], uint64(piece))
	crc := crc32.Checksum(identity[:], castagnoli)
	crc = crc32.Update(crc, castagnoli, idx[:])
	return crc32.Update(crc, castagnoli, body)
}

func testPieceWriteHeader(length int64) RecordHeader {
	return RecordHeader{
		Kind:          KindWrite,
		Segment:       testSegment,
		File:          testRecordFile,
		Extent:        core.Extent{Off: testRecordFileOffset, Len: length},
		Seq:           testRecordSeq,
		Version:       testRecordVersion,
		Tag:           testRecordTag,
		SyncedThrough: testRecordSyncedThrough,
		Offset:        64,
	}
}

func TestPieceChecksumRecordRoundTripsAtBoundaries(t *testing.T) {
	for _, kind := range []Kind{KindWrite, KindFill} {
		for _, length := range []int64{0, 65535, 65536, 65537, 1 << 20} {
			h := testPieceWriteHeader(length)
			h.Kind = kind
			bodyBytes := make([]byte, length)
			for i := range bodyBytes {
				bodyBytes[i] = byte(i*31 + 7)
			}
			body := RecordBody{Payload: bodyBytes}
			if kind == KindWrite {
				body.MTime = testWriteMTime
			}
			rec := AppendRecordVersion(nil, testIdentity, 3, h, body)
			gotH, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
			if err != nil {
				t.Fatalf("%s len %d: DecodeRecordHeader = %v", kind, length, err)
			}
			if gotH.Layout != LayoutPieceChecksums {
				t.Fatalf("%s len %d: layout = %d, want piece checksums", kind, length, gotH.Layout)
			}
			if string(rec[:4]) != "DJR2" {
				t.Errorf("%s len %d: magic = %q, want DJR2", kind, length, rec[:4])
			}
			if int64(len(rec)) != gotH.Size() {
				t.Fatalf("%s len %d: encoded %d bytes, header size %d", kind, length, len(rec), gotH.Size())
			}
			wantPieces := int((length + PieceSize - 1) / PieceSize)
			if wantPieces < 1 && kind == KindWrite {
				wantPieces = 1
			}
			if got := gotH.PieceCount(); got != wantPieces {
				t.Fatalf("%s len %d: PieceCount = %d, want %d", kind, length, got, wantPieces)
			}
			if wantPieces > 1 && gotH.TableSize() != 4*int64(wantPieces) {
				t.Errorf("%s len %d: TableSize = %d, want %d", kind, length, gotH.TableSize(), 4*wantPieces)
			}
			if wantPieces <= 1 && gotH.TableSize() != 0 {
				t.Errorf("%s len %d: TableSize = %d, want 0", kind, length, gotH.TableSize())
			}
			data := rec[RecordHeaderSize : RecordHeaderSize+gotH.DataSize()]
			verified, err := VerifyRecordBody(data, testIdentity, gotH)
			if err != nil {
				t.Fatalf("%s len %d: VerifyRecordBody = %v", kind, length, err)
			}
			if !bytes.Equal(verified.Payload, bodyBytes) {
				t.Fatalf("%s len %d: verified payload differs", kind, length)
			}
			if kind == KindWrite && verified.MTime != testWriteMTime {
				t.Errorf("%s len %d: mtime = %d, want %d", kind, length, verified.MTime, testWriteMTime)
			}
		}
	}
}

func TestSinglePieceV3RecordKeepsLegacySize(t *testing.T) {
	for _, length := range []int64{4096, 65536} {
		h := testPieceWriteHeader(length)
		h.Layout = LayoutPieceChecksums
		want := h.Size()
		legacy := RecordHeader{Kind: KindWrite, Extent: core.Extent{Len: length}, Layout: LayoutWholeBody}.Size()
		if want != legacy {
			t.Errorf("write len %d: v3 size %d, want legacy %d (no table for one piece)", length, want, legacy)
		}
		if h.TableSize() != 0 {
			t.Errorf("write len %d: TableSize = %d, want 0", length, h.TableSize())
		}
		if h.PieceCount() != 1 {
			t.Errorf("write len %d: PieceCount = %d, want 1", length, h.PieceCount())
		}
	}
}

func TestPieceTablePlacementAndChecksums(t *testing.T) {
	const length = int64(65537)
	h := testPieceWriteHeader(length)
	payload := make([]byte, length)
	for i := range payload {
		payload[i] = byte(i*13 + 1)
	}
	rec := AppendRecordVersion(nil, testIdentity, 3, h, RecordBody{Payload: payload, MTime: testWriteMTime})
	got, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
	if err != nil {
		t.Fatalf("DecodeRecordHeader = %v", err)
	}
	if got.PieceCount() != 2 {
		t.Fatalf("PieceCount = %d, want 2", got.PieceCount())
	}
	table := rec[RecordHeaderSize+got.BodySize() : RecordHeaderSize+got.DataSize()]
	if len(table) != 8 {
		t.Fatalf("table is %d bytes, want 8", len(table))
	}
	var mt [8]byte
	binary.LittleEndian.PutUint64(mt[:], uint64(testWriteMTime))
	piece0 := append(mt[:], payload[:PieceSize]...)
	piece1 := payload[PieceSize:]
	if gotCRC, wantCRC := binary.LittleEndian.Uint32(table[0:4]), independentPieceCRC(testIdentity, 0, piece0); gotCRC != wantCRC {
		t.Errorf("table piece 0 checksum = %#x, want %#x", gotCRC, wantCRC)
	}
	if gotCRC, wantCRC := binary.LittleEndian.Uint32(table[4:8]), independentPieceCRC(testIdentity, 1, piece1); gotCRC != wantCRC {
		t.Errorf("table piece 1 checksum = %#x, want %#x", gotCRC, wantCRC)
	}
	if gotCRC, wantCRC := got.PayloadCRC, crc32.Update(crc32.Checksum(testIdentity[:], castagnoli), castagnoli, table); gotCRC != wantCRC {
		t.Errorf("header payload checksum = %#x, want table CRC %#x", gotCRC, wantCRC)
	}
	// Header field covers the table, header CRC covers the header including
	// that field, so flipping the header payload slot breaks the header CRC.
	bad := bytes.Clone(rec[:RecordHeaderSize])
	bad[payloadCRCOff] ^= 1
	if _, err := DecodeRecordHeader(bad, testIdentity, testSegment, h.Offset); !errors.Is(err, ErrDamaged) {
		t.Errorf("flipped header payload checksum: DecodeRecordHeader = %v, want ErrDamaged", err)
	}
	// The padding after the table is zero and not covered.
	for i := RecordHeaderSize + int(got.DataSize()); i < len(rec); i++ {
		if rec[i] != 0 {
			t.Errorf("padding byte %d = %#x, want 0", i, rec[i])
		}
	}
}

func TestVerifyRecordBodyRefusesPieceAndTableCorruption(t *testing.T) {
	const length = int64(1 << 20)
	h := testPieceWriteHeader(length)
	payload := make([]byte, length)
	for i := range payload {
		payload[i] = byte(i)
	}
	rec := AppendRecordVersion(nil, testIdentity, 3, h, RecordBody{Payload: payload, MTime: testWriteMTime})
	got, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
	if err != nil {
		t.Fatalf("DecodeRecordHeader = %v", err)
	}
	data := rec[RecordHeaderSize : RecordHeaderSize+got.DataSize()]
	// Flip one byte in the first piece, one in a middle piece, one in the
	// last piece, and one in the table: each is refused as damage with no
	// body handed out.
	bodySize := int(got.BodySize())
	for _, c := range []struct {
		name string
		off  int
	}{
		{"first piece", 8 + 100},
		{"middle piece", 8 + PieceSize*3 + 17},
		{"last piece", bodySize - 1},
		{"table", bodySize + 5},
	} {
		bad := bytes.Clone(data)
		bad[c.off] ^= 0xff
		body, err := VerifyRecordBody(bad, testIdentity, got)
		if !errors.Is(err, ErrDamaged) {
			t.Errorf("%s corrupted: VerifyRecordBody = %v, want ErrDamaged", c.name, err)
		}
		if body.Payload != nil {
			t.Errorf("%s corrupted: returned a payload slice", c.name)
		}
	}
	for _, n := range []int{len(data) - 1, len(data) + 1} {
		bad := make([]byte, n)
		copy(bad, data)
		if _, err := VerifyRecordBody(bad, testIdentity, got); !errors.Is(err, ErrDamaged) {
			t.Errorf("data of %d bytes: VerifyRecordBody = %v, want ErrDamaged", n, err)
		}
	}
}

func TestVerifyPayloadTableAndPiece(t *testing.T) {
	const length = int64(PieceSize*2 + 123)
	h := testPieceWriteHeader(length)
	payload := make([]byte, length)
	for i := range payload {
		payload[i] = byte(i*7 + 3)
	}
	rec := AppendRecordVersion(nil, testIdentity, 3, h, RecordBody{Payload: payload, MTime: testWriteMTime})
	got, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
	if err != nil {
		t.Fatalf("DecodeRecordHeader = %v", err)
	}
	body := rec[RecordHeaderSize : RecordHeaderSize+got.BodySize()]
	table := rec[RecordHeaderSize+got.BodySize() : RecordHeaderSize+got.DataSize()]
	if err := VerifyPayloadTable(table, testIdentity, got); err != nil {
		t.Fatalf("VerifyPayloadTable = %v", err)
	}
	for i := 0; i < got.PieceCount(); i++ {
		start, end := got.PieceBounds(i)
		if err := VerifyPayloadPiece(testIdentity, got, table, i, body[start:end]); err != nil {
			t.Errorf("piece %d: VerifyPayloadPiece = %v", i, err)
		}
		bad := bytes.Clone(body[start:end])
		bad[0] ^= 1
		if err := VerifyPayloadPiece(testIdentity, got, table, i, bad); !errors.Is(err, ErrDamaged) {
			t.Errorf("piece %d corrupted: VerifyPayloadPiece = %v, want ErrDamaged", i, err)
		}
	}
	badTable := bytes.Clone(table)
	badTable[0] ^= 1
	if err := VerifyPayloadTable(badTable, testIdentity, got); !errors.Is(err, ErrDamaged) {
		t.Errorf("corrupt table: VerifyPayloadTable = %v, want ErrDamaged", err)
	}
}

func TestPieceChecksumBindsThePieceIndex(t *testing.T) {
	seed := identitySeed(testIdentity)
	data := make([]byte, 64)
	copy(data, "same bytes")
	if pieceSeededCRC(seed, 0, data) == pieceSeededCRC(seed, 1, data) {
		t.Fatal("piece checksum is not bound to the piece index")
	}
}

func TestSwappedTableEntriesAreRefused(t *testing.T) {
	const length = int64(PieceSize + 123)
	h := testPieceWriteHeader(length)
	payload := make([]byte, length)
	for i := range payload {
		payload[i] = byte(i*11 + 5)
	}
	rec := AppendRecordVersion(nil, testIdentity, 3, h, RecordBody{Payload: payload, MTime: testWriteMTime})
	got, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
	if err != nil {
		t.Fatalf("DecodeRecordHeader = %v", err)
	}
	data := bytes.Clone(rec[RecordHeaderSize : RecordHeaderSize+got.DataSize()])
	table := data[got.BodySize():]
	table[0], table[4] = table[4], table[0]
	table[1], table[5] = table[5], table[1]
	table[2], table[6] = table[6], table[2]
	table[3], table[7] = table[7], table[3]
	if _, err := VerifyRecordBody(data, testIdentity, got); !errors.Is(err, ErrDamaged) {
		t.Errorf("swapped table entries: VerifyRecordBody = %v, want ErrDamaged", err)
	}
}

func TestPayloadFitMatchesRecordSize(t *testing.T) {
	for _, version := range []uint16{1, 2, 3} {
		for _, kind := range []Kind{KindWrite, KindFill} {
			rooms := []int64{0, 104, 112, 65536, 65536 + 104, 65536 + 104 + 8, 65536*2 + 200, 65536*16 + 500, 1 << 20}
			for _, room := range rooms {
				room &^= 7 // stream room is aligned to 8 bytes
				fit := PayloadFit(version, kind, room)
				if fit < 0 {
					if RecordSizeFor(version, kind, 0) <= room {
						t.Errorf("version %d %s room %d: PayloadFit = %d, but a zero-length record fits", version, kind, room, fit)
					}
					continue
				}
				if got := RecordSizeFor(version, kind, fit); got > room {
					t.Errorf("version %d %s room %d: PayloadFit = %d, record size %d exceeds room", version, kind, room, fit, got)
				}
				if next := fit + 1; RecordSizeFor(version, kind, next) <= room {
					t.Errorf("version %d %s room %d: PayloadFit = %d, but %d also fits (size %d)", version, kind, room, fit, next, RecordSizeFor(version, kind, next))
				}
			}
		}
	}
}

func TestLegacyVersionsKeepWholeBodyLayout(t *testing.T) {
	h := testPieceWriteHeader(4096)
	rec := AppendRecordVersion(nil, testIdentity, 2, h, RecordBody{Payload: make([]byte, 4096), MTime: 1})
	if string(rec[:4]) != "DJR1" {
		t.Errorf("version 2 magic = %q, want DJR1", rec[:4])
	}
	got, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, testSegment, h.Offset)
	if err != nil {
		t.Fatalf("DecodeRecordHeader = %v", err)
	}
	if got.Layout != LayoutWholeBody {
		t.Errorf("version 2 layout = %d, want whole body", got.Layout)
	}
	if want := (RecordHeader{Kind: KindWrite, Extent: core.Extent{Len: 4096}}).Size(); got.Size() != want {
		t.Errorf("version 2 size changed: %d, want %d", got.Size(), want)
	}
}

func TestAppendRecordPrefixTailDoesNotAliasAcrossCalls(t *testing.T) {
	single := testPieceWriteHeader(1)
	singleBody := RecordBody{Payload: []byte{1}, MTime: testWriteMTime}
	_, tail := AppendRecordPrefixVersion(nil, nil, testIdentity, 3, single, singleBody)
	if len(tail) == 0 {
		t.Fatal("a one-byte write has no padding tail")
	}

	multi := testPieceWriteHeader(PieceSize + 1)
	payload := make([]byte, PieceSize+1)
	_, _ = AppendRecordPrefixVersion(nil, tail[:0], testIdentity, 3, multi, RecordBody{Payload: payload, MTime: testWriteMTime})

	_, again := AppendRecordPrefixVersion(nil, nil, testIdentity, 3, single, singleBody)
	for i, b := range again {
		if b != 0 {
			t.Fatalf("padding byte %d = %#x after a multi-piece tail reused the slice; padding aliases another call's checksum table", i, b)
		}
	}
}

func TestVersion3RecordsRoundTripEveryKind(t *testing.T) {
	for name, want := range recordGoldens(t) {
		for _, version := range []uint16{1, 2, 3} {
			rec := AppendRecordVersion(nil, testIdentity, version, want.h, want.body)
			wantMagic := "DJR1"
			wantLayout := LayoutWholeBody
			if version == 3 {
				wantMagic, wantLayout = "DJR2", LayoutPieceChecksums
			}
			if got := string(rec[:4]); got != wantMagic {
				t.Fatalf("record_%s version %d magic = %q, want %s", name, version, got, wantMagic)
			}
			h, err := DecodeRecordHeader(rec[:RecordHeaderSize], testIdentity, want.h.Segment, want.h.Offset)
			if err != nil {
				t.Fatalf("record_%s version %d DecodeRecordHeader = %v", name, version, err)
			}
			if h.Layout != wantLayout {
				t.Fatalf("record_%s version %d layout = %d, want %d", name, version, h.Layout, wantLayout)
			}
			if int64(len(rec)) != h.Size() {
				t.Fatalf("record_%s version %d encoded %d bytes, header size %d", name, version, len(rec), h.Size())
			}
			if version == 3 {
				wantPieces := 0
				if h.Kind == KindWrite || h.Kind == KindFill {
					wantPieces = max(1, h.PieceCount())
				} else if h.BodySize() > 0 {
					wantPieces = 1
				}
				if h.PieceCount() != wantPieces {
					t.Fatalf("record_%s version 3 piece count = %d, want %d", name, h.PieceCount(), wantPieces)
				}
				if h.PieceCount() > 1 && h.TableSize() == 0 {
					t.Fatalf("record_%s version 3 multi-piece record has no table", name)
				}
			}
			body, err := VerifyRecordBody(rec[RecordHeaderSize:RecordHeaderSize+h.DataSize()], testIdentity, h)
			if err != nil {
				t.Fatalf("record_%s version %d VerifyRecordBody = %v", name, version, err)
			}
			if !recordBodiesEqual(body, want.body) {
				t.Fatalf("record_%s version %d body differs after round trip", name, version)
			}
		}
	}
}

func TestAppendRecordPrefixPaddingDoesNotAliasAcrossCalls(t *testing.T) {
	single := testPieceWriteHeader(1)
	singleBody := RecordBody{Payload: []byte{1}, MTime: testWriteMTime}
	_, firstTail := AppendRecordPrefixVersion(nil, nil, testIdentity, 3, single, singleBody)
	if len(firstTail) == 0 {
		t.Fatal("a one-byte write has no padding tail")
	}

	multi := testPieceWriteHeader(PieceSize + 1)
	payload := make([]byte, PieceSize+1)
	_, _ = AppendRecordPrefixVersion(nil, firstTail[:0], testIdentity, 3, multi, RecordBody{Payload: payload, MTime: testWriteMTime})

	_, secondTail := AppendRecordPrefixVersion(nil, nil, testIdentity, 3, single, singleBody)
	for i, b := range secondTail {
		if b != 0 {
			t.Fatalf("padding byte %d = %#x after a multi-piece tail reused the slice; padding aliases another call's checksum table", i, b)
		}
	}
}
