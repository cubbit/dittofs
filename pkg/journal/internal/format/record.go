package format

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// RecordHeaderSize is the size of a record header; the body and then the
// padding to the next multiple of 8 follow it.
const RecordHeaderSize = 96

// RecordHeader is a record's 96-byte header: what the record is, which file
// and extent of it, where in the journal it was written, and the two
// checksums that cover the whole record between them.
type RecordHeader struct {
	Kind    Kind
	Segment core.SegmentID // the segment the record was written into
	File    core.FileID    // the file the record belongs to
	Extent  core.Extent    // file offset and length, as the kind spells them
	Seq     core.Seq       // the journal's global append order
	Version core.Version   // the content version the record carries
	Tag     core.ShareTag  // the share whose limits the record counts against
	// Suspend is the times a truncate, deallocate, delete or clone target
	// record leaves alone; zero for every other kind.
	Suspend core.TimeMask

	// SyncedThrough is the offset in this segment up to which a sync had
	// completed when the record was written.
	SyncedThrough int64

	// Offset is the record's own offset in its segment, 0 or more and a
	// multiple of 8. On disk it is a 32-bit column, so AppendRecord refuses
	// a value above MaxUint32.
	Offset int64

	// PayloadCRC is the seeded checksum of the body. Set by
	// DecodeRecordHeader from the bytes; AppendRecord ignores it and
	// writes the checksum of the body it is given.
	PayloadCRC uint32
}

// BodySize returns the bytes the record's body takes: after the header,
// before the padding. It panics on an unknown kind: no length reaches a
// caller for a record it cannot name, so it can never be stepped over.
func (h RecordHeader) BodySize() int64 {
	return bodySize(h.Kind, h.Extent.Len)
}

// Size returns the bytes the record takes as a whole, the multiple of 8 its
// header, body and padding occupy. It panics on an unknown kind, as
// BodySize does.
func (h RecordHeader) Size() int64 {
	return RecordSize(h.Kind, h.Extent.Len)
}

// RecordSize answers a record's whole size from its kind and the length its
// header names: the same bytes Size spells for a whole header, for a reader
// that converted the header away but still owes the record's placement or
// accounting. It panics on an unknown kind, as BodySize does.
func RecordSize(k Kind, length int64) int64 {
	return (RecordHeaderSize + bodySize(k, length) + 7) &^ 7
}

// AppendRecordVersion appends h's record as a writer of format version
// version writes it: the suspended-times mask is written only from format
// version 2, so a version-1 writer writes byte 5 zero whatever h carries.
func AppendRecordVersion(dst []byte, identity core.JournalID, version uint16, h RecordHeader, body RecordBody) []byte {
	if version < suspendTimesVersion {
		h.Suspend = 0
	}
	return AppendRecord(dst, identity, h, body)
}

// AppendRecordPrefixVersion is AppendRecordVersion for AppendRecordPrefix: a
// version-1 writer writes the suspended-times mask zero, and a version-2
// writer writes h's.
func AppendRecordPrefixVersion(dst []byte, identity core.JournalID, version uint16, h RecordHeader, body RecordBody) (prefix, pad []byte) {
	if version < suspendTimesVersion {
		h.Suspend = 0
	}
	return AppendRecordPrefix(dst, identity, h, body)
}

// AppendRecord appends h's header, body and padding to dst, seeded with the
// journal identity, and returns the result: a 96-byte header with its two
// checksum slots and reserved bytes written zero, its suspended-times mask
// byte at [5], the body laid out by the kind, and zero padding to the next
// multiple of 8. Both checksums are computed over slices of dst this call
// appends, never over a caller's prefix. It allocates nothing beyond the
// append when dst has capacity.
//
// The body is laid out by the kind: for a write the modification time then
// the payload; a fill its payload; a loss the dropped sequence number then
// the flag word of its synced bit, its offloaded bit and its reason; a clone
// target the source share, the source file, the source offset and AsOf; a
// hold, unhold or stamp the cut number; a reconciled the counted range's
// segment, then its start and end in it. The payload checksum at [84,88)
// covers the body alone and the header checksum at [92,96) every other
// header byte, the payload checksum included.
//
// It panics — caller bugs, refused at the call and never encoded onto disk —
// on: an unknown kind; a negative own offset, one above MaxUint32 or one not
// a multiple of 8; a negative file offset, length or synced-through offset; a
// file offset that overflows with the length, and a length that leaves the
// record no room for itself at its own offset; a write or fill whose payload
// is not the length in bytes; another kind carrying a payload; a non-zero
// epoch in the version or in the clone's AsOf; a clone source offset that
// overflows with the length; a loss reason outside 1–5; a header breaking the
// kinds table's zero-field rules, which the decoder refuses as damage, so
// what the writer hands over never comes back as a record it has to refuse.
// It does not police a body's fields against the
// wrong kind — a fill's modification time, a write's cut — which encode
// nothing: what the layout does not write cannot reach the disk.
func AppendRecord(dst []byte, identity core.JournalID, h RecordHeader, body RecordBody) []byte {
	checkRecord(h, body)

	start := len(dst)
	seed := identitySeed(identity)

	dst = appendHeaderFields(dst, h)

	bodyStart := len(dst)

	switch h.Kind {
	case KindWrite:
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.MTime))
		dst = append(dst, body.Payload...)
	case KindFill:
		dst = append(dst, body.Payload...)
	case KindLoss:
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.Loss.Dropped))
		flags := uint64(0)
		if body.Loss.Synced {
			flags |= 1 << 0
		}
		if body.Loss.Offloaded {
			flags |= 1 << 1
		}
		flags |= uint64(body.Loss.Reason) << 8
		dst = binary.LittleEndian.AppendUint64(dst, flags)
	case KindCloneTarget:
		dst = append(dst, body.Clone.Share[:]...)
		cloneFile := body.Clone.File.Bytes()
		dst = append(dst, cloneFile[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.Clone.Off))
		dst = binary.LittleEndian.AppendUint64(dst, body.Clone.AsOf.Epoch)
		dst = binary.LittleEndian.AppendUint64(dst, body.Clone.AsOf.Counter)
	case KindHold, KindUnhold, KindStamp:
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.Cut))
	case KindReconciled:
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.Reconciled.Segment))
		dst = binary.LittleEndian.AppendUint32(dst, body.Reconciled.Start)
		dst = binary.LittleEndian.AppendUint32(dst, body.Reconciled.End)
	}

	// The checksum slots redone, so the whole record is covered. Both are
	// over slices of dst from start, never over a caller's prefix, and
	// derived from the seed, never a slice of the identity.
	binary.LittleEndian.PutUint32(dst[start+payloadCRCOff:start+payloadCRCOff+4], crc32cSeeded(seed, dst[bodyStart:]))
	binary.LittleEndian.PutUint32(dst[start+headerCRCOff:start+RecordHeaderSize], crc32cSeeded(seed, dst[start:start+headerCRCOff]))

	// The padding lines the record up within its segment, not within dst:
	// the caller's prefix is never a part of it, so it is counted from
	// the record's own start.
	for (len(dst)-start)%RecordAlign != 0 {
		dst = append(dst, 0)
	}
	return dst
}

// The record header's suspended-times mask and reserved bytes, and the first
// format version that writes the mask.
const (
	recordSuspendOff    = 5
	recordReservedOff   = 6
	recordReservedEnd   = 8
	suspendTimesVersion = 2
)

// payloadCRCOff is where a record header keeps its seeded payload checksum, at
// [84,88).
const payloadCRCOff = 84

// headerCRCOff is where a record header keeps its seeded header checksum, at
// [92,96), the header's last four bytes: it covers the 92 before it.
const headerCRCOff = 92

// RecordAlign is the grid a record's padding lines it up to within its
// segment.
const RecordAlign = 8

// DecodeRecordHeader reads a record header, opened under journal's identity,
// at the given segment and offset. An error matching ErrDamaged means the
// bytes are not a record of this journal: a wrong length, magic or checksum
// against this identity's seed, reserved bytes that are not zero, a stored own
// offset that is not a multiple of 8, a field outside the bounds or breaking the
// kinds table's zero-field rules, a suspended-times mask on a kind that is not a
// removal, or a header of a kind with no body whose
// payload slot is not the checksum of no bytes — another journal's record
// lands here too, indistinguishable from damage, as with a seal marker, which
// is what the seed is for. An error matching ErrWrongPlace
// means the header verifies but was written somewhere else — at another
// segment or another offset — and it is never returned filled: its other
// fields are unvalidated and nothing it could report is needed by a scan, so
// the zero header comes back. An error matching ErrUnknownKind means the
// header verifies at its place but names a kind this format version does not
// define — 0 or 17 and above — and it too comes back zero, so no length
// reaches the caller and the record can never be stepped over by one. An
// error matching ErrNonZeroEpoch means the record verifies but a version in
// it carries a non-zero epoch half, which this format version forbids.
func DecodeRecordHeader(b []byte, identity core.JournalID, segment core.SegmentID, offset int64) (RecordHeader, error) {
	if len(b) != RecordHeaderSize {
		return RecordHeader{}, fmt.Errorf("%w: %d bytes, want %d", ErrDamaged, len(b), RecordHeaderSize)
	}
	if string(b[0:4]) != "DJR1" {
		return RecordHeader{}, fmt.Errorf("%w: magic %q, want %q", ErrDamaged, b[0:4], "DJR1")
	}
	// A header seeded with another journal's identity fails here and is
	// indistinguishable from damage — that is what the seed is for. Unlike
	// a segment header, whose checksum is unseeded so a foreign one can be
	// told apart, no foreign record is ever reported as anything but
	// damage.
	if got, want := binary.LittleEndian.Uint32(b[92:96]), crc32cSeeded(identitySeed(identity), b[0:92]); got != want {
		return RecordHeader{}, fmt.Errorf("%w: checksum 0x%08x, want the CRC32C of the identity then [0,92): 0x%08x", ErrDamaged, got, want)
	}

	storedSegment := core.SegmentID(binary.LittleEndian.Uint64(b[8:16]))
	storedOffset := int64(binary.LittleEndian.Uint32(b[88:92]))
	// A record starts at a multiple of 8 within its segment, so a stored own
	// offset that is not one can name no place this journal reads at or
	// writes to. The column is 32 bits wide, so it cannot top MaxUint32; it
	// is never negative either, so misalignment is the only case to refuse.
	if storedOffset%8 != 0 {
		return RecordHeader{}, fmt.Errorf("%w: own offset %d is not a multiple of 8", ErrDamaged, storedOffset)
	}
	if storedSegment != segment || storedOffset != offset {
		return RecordHeader{}, fmt.Errorf("%w: segment %d, own offset %d, want the segment %d and offset %d it was read at", ErrWrongPlace, storedSegment, storedOffset, segment, offset)
	}

	kind := Kind(b[4])
	if !kind.known() {
		return RecordHeader{}, fmt.Errorf("%w: kind %d, want one of 1-16", ErrUnknownKind, uint8(kind))
	}

	epoch := binary.LittleEndian.Uint64(b[56:64])
	if epoch != 0 {
		return RecordHeader{}, fmt.Errorf("%w: version epoch %d, want 0", ErrNonZeroEpoch, epoch)
	}

	// decision: non-zero reserved bytes are refused as damage, the
	// stricter reading — the table writes them as zero and says no more.
	// Accept them if the format's owner rules that a reader ignores them.
	if !zero(b[recordReservedOff:recordReservedEnd]) {
		return RecordHeader{}, fmt.Errorf("%w: reserved bytes are not zero", ErrDamaged)
	}

	h := RecordHeader{
		Kind:          kind,
		Segment:       storedSegment,
		File:          core.NewFileID([16]byte(b[16:32])),
		Extent:        core.Extent{Off: int64(binary.LittleEndian.Uint64(b[32:40])), Len: int64(binary.LittleEndian.Uint64(b[40:48]))},
		Seq:           core.Seq(binary.LittleEndian.Uint64(b[48:56])),
		Version:       core.Version{Epoch: epoch, Counter: binary.LittleEndian.Uint64(b[64:72])},
		Tag:           core.ShareTag(binary.LittleEndian.Uint32(b[72:76])),
		Suspend:       core.TimeMask(b[recordSuspendOff]),
		SyncedThrough: int64(binary.LittleEndian.Uint64(b[76:84])),
		PayloadCRC:    binary.LittleEndian.Uint32(b[payloadCRCOff : payloadCRCOff+4]),
		Offset:        storedOffset,
	}

	// decision: these bounds — what a stored offset, length, synced-through
	// offset or whole record's size a read's int64 must hold — are stricter
	// than the byte table, which bounds no field. They hold while a segment
	// cannot exceed MaxInt64 bytes: the day one could, an in-range extent a
	// core.Extent cannot hold exists and the refusal must go; until then no
	// record of this format can carry one.
	if h.Extent.Off < 0 {
		return RecordHeader{}, fmt.Errorf("%w: file offset %d is above MaxInt64", ErrDamaged, uint64(h.Extent.Off))
	}
	if h.Extent.Len < 0 {
		return RecordHeader{}, fmt.Errorf("%w: length %d is above MaxInt64", ErrDamaged, uint64(h.Extent.Len))
	}
	if h.SyncedThrough < 0 {
		return RecordHeader{}, fmt.Errorf("%w: synced-through offset %d is above MaxInt64", ErrDamaged, uint64(h.SyncedThrough))
	}
	if h.Extent.Off+h.Extent.Len < 0 {
		return RecordHeader{}, fmt.Errorf("%w: file offset %d plus length %d overflows", ErrDamaged, uint64(h.Extent.Off), uint64(h.Extent.Len))
	}
	if offset+h.Size() < 0 {
		return RecordHeader{}, fmt.Errorf("%w: own offset %d plus the record's size %d overflows", ErrDamaged, offset, h.Size())
	}

	// A kind with no body stores the seeded checksum of no bytes at
	// [84,88) — the checksum AppendRecord writes for its empty body — and
	// it is checked here, with the header's own fields, so a record is
	// never attached whose payload slot holds a value no writer of this
	// format produces. A body's checksum is matched against its bytes in
	// VerifyRecordBody, the one place every record's bytes pass through.
	if !hasBody(h.Kind) && h.PayloadCRC != crc32cSeeded(identitySeed(identity), nil) {
		return RecordHeader{}, fmt.Errorf("%w: %s has no body, payload checksum 0x%08x, want the CRC32C of no bytes: 0x%08x", ErrDamaged, h.Kind, h.PayloadCRC, crc32cSeeded(identitySeed(identity), nil))
	}

	if err := checkFields(h); err != nil {
		return RecordHeader{}, err
	}
	return h, nil
}

// DecodeLossBody decodes the 16 checksum-verified body bytes of a loss
// record: the dropped sequence number, then the flag word the kinds' table
// layout writes as AppendRecord does — bit 0 the dropped record's synced bit,
// bit 1 its offloaded bit, bytes' worth 8-15 its reason, every other bit zero.
// It refuses what this format version does not define: a reason outside 1-5,
// a flag word holding any other bit — which a writer of this format never
// writes — or an input short of the body, each as damage, with the zero Loss.
func DecodeLossBody(b []byte) (Loss, error) {
	if len(b) < 16 {
		return Loss{}, fmt.Errorf("%w: body of %d bytes, want 16", ErrDamaged, len(b))
	}
	flags := binary.LittleEndian.Uint64(b[8:16])
	if flags & ^uint64(0x000000000000ff03) != 0 {
		return Loss{}, fmt.Errorf("%w: flag word %#x holds bits outside 0, 1 and 8-15", ErrDamaged, flags)
	}
	reason := LossReason(flags >> 8)
	if !reason.known() {
		return Loss{}, fmt.Errorf("%w: loss reason %d, want one of 1-5", ErrDamaged, uint8(reason))
	}
	return Loss{
		Dropped:   core.Seq(binary.LittleEndian.Uint64(b[0:8])),
		Synced:    flags&(1<<0) != 0,
		Offloaded: flags&(1<<1) != 0,
		Reason:    reason,
	}, nil
}

// VerifyRecordBody checks a record's whole body, of the length the header
// names, against the header's payload checksum, and decodes it. It is the
// only verify function: every path that hands a record's bytes to anyone
// goes through it and hands out no part of a record that does not verify. On
// any failure it returns the zero body — no payload slice, never part of
// one — and an error matching ErrDamaged, or ErrNonZeroEpoch for a clone
// target whose AsOf carries a non-zero epoch half. It panics, through
// BodySize, when handed a header of an unknown kind.
//
// ponytail: a read of 4 KiB from a 1 MiB record reads and checks the whole
// megabyte, because the one checksum covers the whole payload and nothing
// may be handed out that was not checked whole. Upgrade to a payload checksum
// per 64 KiB of payload, each covering its own piece, when warm small-read
// rates over large records miss their target.
func VerifyRecordBody(body []byte, identity core.JournalID, h RecordHeader) (RecordBody, error) {
	if int64(len(body)) != h.BodySize() {
		return RecordBody{}, fmt.Errorf("%w: body of %d bytes, want the %d the header names", ErrDamaged, len(body), h.BodySize())
	}
	// A header of a kind with no body passes an empty body here, whose
	// checksum is the identity seed continued over no bytes — the checksum
	// its header carries.
	if got, want := crc32cSeeded(identitySeed(identity), body), h.PayloadCRC; got != want {
		return RecordBody{}, fmt.Errorf("%w: payload checksum 0x%08x, want the CRC32C of the identity then the body: 0x%08x", ErrDamaged, got, want)
	}

	var out RecordBody
	switch h.Kind {
	case KindWrite:
		out.MTime = int64(binary.LittleEndian.Uint64(body[0:8]))
		out.Payload = body[8:] // aliases the input, as a slice of the caller's buffer may
	case KindFill:
		out.Payload = body
	case KindLoss:
		loss, err := DecodeLossBody(body)
		if err != nil {
			return RecordBody{}, err
		}
		out.Loss = loss
	case KindCloneTarget:
		if epoch := binary.LittleEndian.Uint64(body[40:48]); epoch != 0 {
			return RecordBody{}, fmt.Errorf("%w: AsOf epoch %d, want 0", ErrNonZeroEpoch, epoch)
		}
		off := int64(binary.LittleEndian.Uint64(body[32:40]))
		if off < 0 {
			return RecordBody{}, fmt.Errorf("%w: source offset %d is above MaxInt64", ErrDamaged, uint64(off))
		}
		if off+h.Extent.Len < 0 {
			return RecordBody{}, fmt.Errorf("%w: source offset %d plus length %d overflows", ErrDamaged, uint64(off), uint64(h.Extent.Len))
		}
		out.Clone = CloneSource{
			Share: core.ShareID(body[0:16]),
			File:  core.NewFileID([16]byte(body[16:32])),
			Off:   off,
			AsOf:  core.Version{Counter: binary.LittleEndian.Uint64(body[48:56])},
		}
	case KindHold, KindUnhold, KindStamp:
		out.Cut = core.SnapshotCut(binary.LittleEndian.Uint64(body[0:8]))
	case KindReconciled:
		out.Reconciled = Reconciled{
			Segment: core.SegmentID(binary.LittleEndian.Uint64(body[0:8])),
			Start:   binary.LittleEndian.Uint32(body[8:12]),
			End:     binary.LittleEndian.Uint32(body[12:16]),
		}
	}
	return out, nil
}

// RecordPayloadCRC returns the payload checksum an encoded record carries in
// its header, the same column DecodeRecordHeader reads. It panics on a slice
// shorter than a header.
func RecordPayloadCRC(rec []byte) uint32 {
	if len(rec) < RecordHeaderSize {
		panic("format: a record is shorter than its header")
	}
	return binary.LittleEndian.Uint32(rec[payloadCRCOff : payloadCRCOff+4])
}

// checkRecord panics on every record AppendRecord refuses to encode.
func checkRecord(h RecordHeader, body RecordBody) {
	if !h.Kind.known() {
		panic(fmt.Sprintf("format: unknown kind %d", uint8(h.Kind)))
	}
	if h.Offset < 0 {
		panic(fmt.Sprintf("format: record offset %d is below 0", h.Offset))
	}
	if h.Offset > math.MaxUint32 {
		panic(fmt.Sprintf("format: record offset %d is above MaxUint32", h.Offset))
	}
	if h.Offset%8 != 0 {
		panic(fmt.Sprintf("format: record offset %d is not a multiple of 8", h.Offset))
	}
	if h.Extent.Off < 0 {
		panic(fmt.Sprintf("format: file offset %d is below 0", h.Extent.Off))
	}
	if h.Extent.Len < 0 {
		panic(fmt.Sprintf("format: length %d is below 0", h.Extent.Len))
	}
	if h.SyncedThrough < 0 {
		panic(fmt.Sprintf("format: synced-through offset %d is below 0", h.SyncedThrough))
	}
	// The bounds the decoder refuses as damage are panics here too: a header
	// no reader of this format could take back never reaches the disk.
	if h.Extent.Off+h.Extent.Len < 0 {
		panic(fmt.Sprintf("format: file offset %d plus the length %d overflows", h.Extent.Off, h.Extent.Len))
	}
	if h.Offset+h.Size() < 0 {
		panic(fmt.Sprintf("format: the record's size %d leaves no room for itself at %d", h.Size(), h.Offset))
	}
	if h.Version.Epoch != 0 {
		panic(fmt.Sprintf("format: version epoch %d is above 0", h.Version.Epoch))
	}

	// Only a write and a fill carry content, so every other kind refuses a
	// payload before the switch: no kind's body may also carry one.
	if h.Kind != KindWrite && h.Kind != KindFill && len(body.Payload) != 0 {
		panic(fmt.Sprintf("format: kind %d carries a payload, want none", uint8(h.Kind)))
	}

	switch h.Kind {
	case KindWrite, KindFill:
		if int64(len(body.Payload)) != h.Extent.Len {
			panic(fmt.Sprintf("format: payload of %d bytes, want the length %d", len(body.Payload), h.Extent.Len))
		}
	case KindLoss:
		if !body.Loss.Reason.known() {
			panic(fmt.Sprintf("format: loss reason %d is outside 1-5", uint8(body.Loss.Reason)))
		}
	case KindCloneTarget:
		if body.Clone.AsOf.Epoch != 0 {
			panic(fmt.Sprintf("format: clone AsOf epoch %d is above 0", body.Clone.AsOf.Epoch))
		}
		if body.Clone.Off < 0 {
			panic(fmt.Sprintf("format: clone source offset %d is below 0", body.Clone.Off))
		}
		if body.Clone.Off+h.Extent.Len < 0 {
			panic(fmt.Sprintf("format: clone source offset %d plus the length %d overflows", body.Clone.Off, h.Extent.Len))
		}
	}

	// The kinds table's zero-field rules, which the decoder refuses as damage:
	// a reader of this format could never take such a record back.
	if err := checkFields(h); err != nil {
		panic(err)
	}
}

// appendHeaderFields appends a record header's 96 bytes, both checksum slots
// zero.
func appendHeaderFields(dst []byte, h RecordHeader) []byte {
	dst = append(dst, 'D', 'J', 'R', '1')
	dst = append(dst, uint8(h.Kind))
	dst = append(dst, uint8(h.Suspend), 0, 0) // suspended-times mask, reserved
	dst = binary.LittleEndian.AppendUint64(dst, uint64(h.Segment))
	file := h.File.Bytes()
	dst = append(dst, file[:]...)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(h.Extent.Off))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(h.Extent.Len))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(h.Seq))
	dst = binary.LittleEndian.AppendUint64(dst, h.Version.Epoch)
	dst = binary.LittleEndian.AppendUint64(dst, h.Version.Counter)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(h.Tag))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(h.SyncedThrough))

	// The payload checksum's slot at [84,88) is written zero first, then
	// redone from the body once appended, so the header checksum covers
	// what the finished header names.
	dst = binary.LittleEndian.AppendUint32(dst, 0)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(h.Offset))
	dst = binary.LittleEndian.AppendUint32(dst, 0) // the header checksum's slot
	return dst
}

// recordPad is the zeros a record's padding is written from. Nothing writes
// to it, so every record's padding slices the same zeros.
var recordPad [RecordAlign]byte

// AppendRecordPrefix encodes a write or a fill as AppendRecord would, split
// so its payload is never copied: it appends the header and, for a write, the
// modification time, with both checksums computed over the payload where it
// lies, and returns them with the padding the record ends with. prefix,
// body.Payload and pad, written in order, are AppendRecord's bytes for the
// same arguments. It panics on what AppendRecord panics on, and on a kind
// that carries no payload.
func AppendRecordPrefix(dst []byte, identity core.JournalID, h RecordHeader, body RecordBody) (prefix, pad []byte) {
	if h.Kind != KindWrite && h.Kind != KindFill {
		panic(fmt.Sprintf("format: kind %d carries no payload to split off", uint8(h.Kind)))
	}
	checkRecord(h, body)
	start := len(dst)
	seed := identitySeed(identity)
	dst = appendHeaderFields(dst, h)
	bodyStart := len(dst)
	if h.Kind == KindWrite {
		dst = binary.LittleEndian.AppendUint64(dst, uint64(body.MTime))
	}
	// The seeded checksum chains: over the modification time, then on over
	// the payload, as AppendRecord's one pass over the body would run.
	crc := crc32cSeeded(crc32cSeeded(seed, dst[bodyStart:]), body.Payload)
	binary.LittleEndian.PutUint32(dst[start+payloadCRCOff:start+payloadCRCOff+4], crc)
	binary.LittleEndian.PutUint32(dst[start+headerCRCOff:start+RecordHeaderSize], crc32cSeeded(seed, dst[start:start+headerCRCOff]))
	n := len(dst) - start + len(body.Payload)
	return dst, recordPad[:(RecordAlign-n%RecordAlign)%RecordAlign]
}
