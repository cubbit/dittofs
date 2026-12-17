package raw

import (
	"encoding/binary"
	"fmt"
)

// RecordHeaderSize is the size of a record header.
const RecordHeaderSize = 96

// RecordLengthOffset is the offset of the length field in a record header,
// for a check that damages that field alone.
const RecordLengthOffset = 40

// WriteMTimeOffset is the offset of a write record's modification time from
// the record's first byte: the 8 bytes just past the header, before the
// payload.
const WriteMTimeOffset = RecordHeaderSize

// WriteMTimeSize is the width of a write record's modification time.
const WriteMTimeSize = 8

// RecordAlign is the grid a record's padding lines it up to within its
// segment.
const RecordAlign = 8

// Record is one record: its 96-byte header, its body and the zero padding
// that brings it to a multiple of 8 bytes. Both checksums are seeded with
// Identity, which is not written. The body is whichever one of the six body
// fields is set, and it is written whatever Kind says, so a check can plant a
// record whose body does not match its kind.
type Record struct {
	Identity [16]byte
	Kind     uint8
	Segment  uint64 // the segment the record is written into
	FileID   [16]byte
	Offset   uint64 // file offset
	Length   uint64 // written as given, for every kind
	Seq      uint64 // sequence number
	Version  Version
	Tag      uint32 // share tag
	Suspend  uint8  // suspended-times mask at [5]

	// SyncedThrough is the offset in this segment a sync had completed
	// through when the record was written, at [76,84).
	SyncedThrough uint64

	// RecordOffset is the record's own offset in its segment, at [88,92). A
	// header verifies only at the segment and the offset it names, so a copy
	// of it anywhere else is not a record.
	RecordOffset uint32

	Write      *WriteBody
	Fill       *FillBody
	Loss       *LossBody
	Clone      *CloneBody
	Cut        *CutBody
	Reconciled *ReconciledBody
}

// WriteBody is a write record's body: the modification time, then the
// payload. The payload checksum covers both.
type WriteBody struct {
	MTime   int64 // nanoseconds since the Unix epoch, or 0 when suspended
	Payload []byte
}

// FillBody is a fill record's body: the payload alone, of Length bytes.
type FillBody struct{ Payload []byte }

// LossBody is a loss record's 16-byte body: the sequence number of the record
// it drops, then its flag word, both written as given so a check can plant a
// flag the reader must refuse.
type LossBody struct{ Dropped, Flags uint64 }

// CloneBody is a clone target record's 56-byte body: the source share, the
// source file, the source offset and the AsOf version.
type CloneBody struct {
	Share, File [16]byte
	Off         uint64
	AsOf        Version
}

// CutBody is the 8-byte body of a hold, unhold or stamp record: the cut
// number.
type CutBody struct{ Cut uint64 }

// ReconciledBody is a reconciled record's 16-byte body: the segment the range
// it marks counted lies in, then the range's start and end in it, 4 bytes
// each, all in one little-endian layout.
type ReconciledBody struct {
	Segment uint64
	Start   uint32
	End     uint32
}

// writeBody returns the record's body, of whichever kind it holds, or nil for
// none. More than one body set is a caller's bug.
func (r Record) writeBody() []byte {
	set := 0
	var b []byte
	if r.Write != nil {
		set++
		b = binary.LittleEndian.AppendUint64(b, uint64(r.Write.MTime))
		b = append(b, r.Write.Payload...)
	}
	if r.Fill != nil {
		set++
		b = r.Fill.Payload
	}
	if r.Loss != nil {
		set++
		b = binary.LittleEndian.AppendUint64(b, r.Loss.Dropped)
		b = binary.LittleEndian.AppendUint64(b, r.Loss.Flags)
	}
	if r.Clone != nil {
		set++
		b = append(b, r.Clone.Share[:]...)
		b = append(b, r.Clone.File[:]...)
		b = binary.LittleEndian.AppendUint64(b, r.Clone.Off)
		b = binary.LittleEndian.AppendUint64(b, r.Clone.AsOf.Epoch)
		b = binary.LittleEndian.AppendUint64(b, r.Clone.AsOf.Counter)
	}
	if r.Cut != nil {
		set++
		b = binary.LittleEndian.AppendUint64(b, r.Cut.Cut)
	}
	if r.Reconciled != nil {
		set++
		b = binary.LittleEndian.AppendUint64(b, r.Reconciled.Segment)
		b = binary.LittleEndian.AppendUint32(b, r.Reconciled.Start)
		b = binary.LittleEndian.AppendUint32(b, r.Reconciled.End)
	}
	if set > 1 {
		panic(fmt.Sprintf("raw: %d bodies set, want one at most", set))
	}
	return b
}

// Bytes returns the record's header, body and padding. A record with no body
// is its header alone.
func (r Record) Bytes() []byte {
	body := r.writeBody()

	b := make([]byte, RecordHeaderSize)
	copy(b[0:4], "DJR1")

	b[4] = r.Kind
	b[5] = r.Suspend
	binary.LittleEndian.PutUint64(b[8:16], r.Segment)
	copy(b[16:32], r.FileID[:])

	binary.LittleEndian.PutUint64(b[32:40], r.Offset)
	binary.LittleEndian.PutUint64(b[40:48], r.Length)
	binary.LittleEndian.PutUint64(b[48:56], r.Seq)
	binary.LittleEndian.PutUint64(b[56:64], r.Version.Epoch)
	binary.LittleEndian.PutUint64(b[64:72], r.Version.Counter)
	binary.LittleEndian.PutUint32(b[72:76], r.Tag)
	binary.LittleEndian.PutUint64(b[76:84], r.SyncedThrough)
	binary.LittleEndian.PutUint32(b[84:88], seededCRC32C(r.Identity, body))
	binary.LittleEndian.PutUint32(b[88:92], r.RecordOffset)
	binary.LittleEndian.PutUint32(b[92:96], seededCRC32C(r.Identity, b[0:92]))

	b = append(b, body...)

	return append(b, make([]byte, (8-len(b)%8)%8)...)
}

// RecordHeader is the fields of a record header ParseRecordHeader reads: the
// ones a check needs to name a record it found in a segment's bytes.
type RecordHeader struct {
	Kind         uint8
	Segment      uint64
	FileID       [16]byte
	Offset       uint64 // file offset
	Length       uint64
	Seq          uint64
	Version      Version
	Tag          uint32
	Suspend      uint8
	RecordOffset uint32
}

// ParseRecordHeader reads the 96-byte header at the start of b, which must be
// exactly RecordHeaderSize bytes. It reports false for bytes that are not a
// header of the journal named by identity: another magic, or a checksum that
// is not the seeded CRC32C of the first 92 bytes. It checks nothing else, so a
// header that verifies but sits at the wrong place reads back as it is.
func ParseRecordHeader(b []byte, identity [16]byte) (RecordHeader, bool) {
	if len(b) != RecordHeaderSize || string(b[0:4]) != "DJR1" ||
		binary.LittleEndian.Uint32(b[92:96]) != seededCRC32C(identity, b[0:92]) {
		return RecordHeader{}, false
	}

	h := RecordHeader{
		Kind:         b[4],
		Segment:      binary.LittleEndian.Uint64(b[8:16]),
		Offset:       binary.LittleEndian.Uint64(b[32:40]),
		Length:       binary.LittleEndian.Uint64(b[40:48]),
		Seq:          binary.LittleEndian.Uint64(b[48:56]),
		Version:      Version{Epoch: binary.LittleEndian.Uint64(b[56:64]), Counter: binary.LittleEndian.Uint64(b[64:72])},
		Tag:          binary.LittleEndian.Uint32(b[72:76]),
		Suspend:      b[5],
		RecordOffset: binary.LittleEndian.Uint32(b[88:92]),
	}
	copy(h.FileID[:], b[16:32])

	return h, true
}
