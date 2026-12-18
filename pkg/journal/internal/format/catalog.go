package format

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

const (
	// CatalogEntrySize is the size of one footer entry.
	CatalogEntrySize = 72

	// TrailerSize is the size of the trailer that ends a segment carrying
	// a footer: the file's last 32 bytes.
	TrailerSize = 32

	// minCatalogLayoutVersion is the oldest catalog layout this package reads.
	minCatalogLayoutVersion uint16 = 1

	// catalogLayoutVersion is the catalog layout this package writes and
	// reads: independent of the format file's own version.
	catalogLayoutVersion uint16 = 3

	// suspendTimesCatalogLayout is the layout that carries the
	// suspended-times mask (format version 2); it precedes the record-layout
	// column (format version 3).
	suspendTimesCatalogLayout uint16 = 2

	// The catalog entry's suspended-times mask, record layout and the
	// reserved bytes after them.
	catalogEntrySuspendOff  = 61
	catalogEntryLayoutOff   = 62
	catalogEntryReservedOff = 63
	catalogEntryReservedEnd = 64
)

// CatalogLayout returns the catalog layout version a writer of journal format
// version writes: layout 2 (carrying the suspended-times mask) from format
// version 2, layout 3 (carrying the record layout) from format version 3,
// layout 1 before it.
func CatalogLayout(formatVersion uint16) uint16 {
	switch {
	case formatVersion < suspendTimesVersion:
		return minCatalogLayoutVersion
	case formatVersion < PieceChecksumsVersion:
		return suspendTimesCatalogLayout
	default:
		return catalogLayoutVersion
	}
}

// AppendCatalogEntryVersion appends e as a writer of format version writes
// it: the suspended-times mask is written only from format version 2 and the
// record layout only from format version 3.
func AppendCatalogEntryVersion(dst []byte, version uint16, e CatalogEntry) []byte {
	if version < suspendTimesVersion {
		e.Suspend = 0
	}
	if version < PieceChecksumsVersion {
		e.Layout = LayoutWholeBody
	}
	return AppendCatalogEntry(dst, e)
}

// AppendTrailerVersion appends the trailer of the catalog layout a writer of
// format version writes.
func AppendTrailerVersion(dst []byte, version uint16, footerOffset int64, footer []byte) []byte {
	return appendTrailer(dst, CatalogLayout(version), footerOffset, footer)
}

// CatalogEntry is one footer entry: where a record sits in the segment and
// what its header says. It carries no payload of its own — a record whose
// payload matters is read at its RecordOffset and verified like any record —
// and no checksum of its own: the trailer's footer checksum covers it.
type CatalogEntry struct {
	File core.FileID

	// Extent is the file offset and length, as the record's header has
	// them.
	Extent core.Extent

	// RecordOffset is the record's offset in the segment. On disk it is a
	// 32-bit column, so AppendCatalogEntry refuses a value above
	// MaxUint32.
	RecordOffset int64

	Seq     core.Seq     // the journal's global append order
	Version core.Version // the content version the record carries
	Kind    Kind         // which record this is
	Tag     core.ShareTag
	// Suspend is the times a truncate, deallocate, delete or clone target
	// record leaves alone; zero for every other kind.
	Suspend core.TimeMask
	// Layout is the record's checksum layout, in catalog layout 3; zero
	// (whole body) for every entry of an older layout.
	Layout RecordLayout
}

// Footer is a verified segment footer: where its entries start, and the
// entries, tiling the segment's records contiguously from the first record
// slot. The seal marker sits at Offset-32.
type Footer struct {
	Offset  int64
	Entries []CatalogEntry
}

// AppendCatalogEntry appends e's 72 bytes to dst and returns the result: the
// file, the extent, the record's offset in the segment, the sequence number,
// the version in its two halves, the kind, the suspended-times mask at byte
// 61 (zero unless the kind is a removal), the record layout at byte 62, the
// tag, and reserved bytes written zero.
//
// It panics — caller bugs, refused at the call and never encoded onto disk,
// as the record encoder's conventions have it: what a writer could write and
// no reader could take back never reaches the disk — on an unknown kind; a
// non-zero epoch; a negative file offset or length, or an offset that
// overflows with the length; a record offset below the first record slot,
// above MaxUint32, or off the multiple of 8 a record slot starts at; and a
// suspended-times mask naming an unknown time or carried by a kind that is
// not a removal.
func AppendCatalogEntry(dst []byte, e CatalogEntry) []byte {
	if !e.Kind.known() {
		panic(fmt.Sprintf("format: unknown kind %d", uint8(e.Kind)))
	}
	if e.Version.Epoch != 0 {
		panic(fmt.Sprintf("format: catalog entry version epoch %d, want 0", e.Version.Epoch))
	}
	if e.Extent.Off < 0 {
		panic(fmt.Sprintf("format: catalog entry file offset %d is below 0", e.Extent.Off))
	}
	if e.Extent.Len < 0 {
		panic(fmt.Sprintf("format: catalog entry length %d is below 0", e.Extent.Len))
	}
	// The bounds the reader refuses as no footer are panics here too: an
	// entry no reader of this format could take back never reaches the disk.
	if e.Extent.Off+e.Extent.Len < 0 {
		panic(fmt.Sprintf("format: catalog entry file offset %d plus the length %d overflows", e.Extent.Off, e.Extent.Len))
	}
	if e.RecordOffset < SegmentHeaderSize {
		panic(fmt.Sprintf("format: catalog entry record offset %d is below the first record slot %d", e.RecordOffset, SegmentHeaderSize))
	}
	if e.RecordOffset > math.MaxUint32 {
		panic(fmt.Sprintf("format: catalog entry record offset %d is above MaxUint32", e.RecordOffset))
	}
	if e.RecordOffset%8 != 0 {
		panic(fmt.Sprintf("format: catalog entry record offset %d is not a multiple of 8", e.RecordOffset))
	}
	if !e.Suspend.Known() {
		panic(fmt.Sprintf("format: catalog entry of kind %d carries a suspended-times mask %#x naming an unknown time", uint8(e.Kind), uint8(e.Suspend)))
	}
	if e.Suspend != 0 && !e.Kind.CarriesSuspend() {
		panic(fmt.Sprintf("format: catalog entry of kind %d carries a suspended-times mask %#x, want 0", uint8(e.Kind), uint8(e.Suspend)))
	}
	if !e.Layout.Known() {
		panic(fmt.Sprintf("format: catalog entry of kind %d carries an unknown record layout %d", uint8(e.Kind), uint8(e.Layout)))
	}

	file := e.File.Bytes()
	dst = append(dst, file[:]...)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(e.Extent.Off))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(e.RecordOffset))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(e.Extent.Len))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(e.Seq))
	dst = binary.LittleEndian.AppendUint64(dst, e.Version.Epoch)
	dst = binary.LittleEndian.AppendUint64(dst, e.Version.Counter)
	dst = append(dst, uint8(e.Kind))
	dst = append(dst, uint8(e.Suspend), uint8(e.Layout), 0) // suspend mask, record layout, reserved
	dst = binary.LittleEndian.AppendUint32(dst, uint32(e.Tag))
	return binary.LittleEndian.AppendUint32(dst, 0) // reserved
}

// AppendTrailer appends the trailer's 32 bytes to dst and returns the
// result: the magic, the catalog layout version, the flags (none defined),
// the footerOffset, the entry count, the plain CRC32C of the footer's entry
// bytes, and the plain CRC32C of the trailer's own first 28 bytes — over the
// bytes this call appends, never over a caller's prefix. footer holds the
// concatenated entries the trailer names.
//
// It panics — caller bugs, as AppendCatalogEntry's — on a footer that is not
// a whole number of entries or whose count tops the 32-bit entryCount
// column, and on a footerOffset below the first seal marker slot (80: a
// marker cannot precede the first record slot at 48) or off the multiple of
// 8 a slot starts at.
func AppendTrailer(dst []byte, footerOffset int64, footer []byte) []byte {
	return appendTrailer(dst, catalogLayoutVersion, footerOffset, footer)
}

// appendTrailer is AppendTrailer under layout, for the fuzz invariant over
// footers read under an older layout.
func appendTrailer(dst []byte, layout uint16, footerOffset int64, footer []byte) []byte {
	if len(footer)%CatalogEntrySize != 0 {
		panic(fmt.Sprintf("format: trailer footer of %d bytes, want a whole number of %d-byte entries", len(footer), CatalogEntrySize))
	}
	// The count column is 32 bits wide, and a footer large enough to
	// overflow it is at least 72 * MaxUint32 bytes: refusing here keeps
	// the count honest for any footer that could ever be built.
	if int64(len(footer)/CatalogEntrySize) > math.MaxUint32 {
		panic(fmt.Sprintf("format: trailer footer of %d entries, above MaxUint32", len(footer)/CatalogEntrySize))
	}
	if footerOffset < SegmentHeaderSize+SealMarkerSize {
		panic(fmt.Sprintf("format: trailer footerOffset %d, below the first seal marker slot %d", footerOffset, SegmentHeaderSize+SealMarkerSize))
	}
	if footerOffset%8 != 0 {
		panic(fmt.Sprintf("format: trailer footerOffset %d is not a multiple of 8", footerOffset))
	}

	start := len(dst)

	dst = append(dst, 'D', 'J', 'T', '1')
	dst = binary.LittleEndian.AppendUint16(dst, layout)
	dst = append(dst, 0, 0) // flags; none defined
	dst = binary.LittleEndian.AppendUint64(dst, uint64(footerOffset))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(footer)/CatalogEntrySize))
	dst = binary.LittleEndian.AppendUint32(dst, crc32c(footer))
	dst = append(dst, 0, 0, 0, 0) // reserved
	return binary.LittleEndian.AppendUint32(dst, crc32c(dst[start:]))
}

// ReadFooter reads a segment's footer: the final TrailerSize bytes tell it
// where the entries start, past a seal marker that must verify for this
// journal at this segment and offset, and the entries follow their own
// checksum there. A footer that does not verify — or that this format
// version's layout does not name — yields an error wrapping ErrNoFooter,
// never one of its own: the footer is an accelerator, so a reader that
// cannot use it loses speed and nothing else, and the caller scans.
//
// Any check the trailer, the marker or an entry fails refuses the whole
// footer, with the zero Footer — never a partial entry list — and the
// refusal's own message, so the caller's log names which rule failed.
//
// decision: a read that fails is returned as itself, never as "no footer".
// A failed read says nothing about the bytes it was asked for, so it is
// neither evidence of damage nor evidence of absence — and unreadable never
// counts as empty, so a segment the device cannot read must fail its reader
// rather than fall back to a scan that reads it just as little. Overturned
// only if the format rules a failed read is damage.
func ReadFooter(r io.ReaderAt, size int64, identity core.JournalID, segment core.SegmentID) (Footer, error) {
	trailer, footerOffset, err := readTrailer(r, size)
	if err != nil {
		return Footer{}, err
	}

	entryCount := int64(binary.LittleEndian.Uint32(trailer[16:20]))
	footerLen := entryCount * CatalogEntrySize
	if footerLen > size-TrailerSize-int64(footerOffset) {
		return Footer{}, noFooter("entryCount %d does not fit between footerOffset %d and the trailer", entryCount, footerOffset)
	}

	// The seal marker the footer starts just past: it must verify for
	// this journal, for this segment, at that offset — so a recycled
	// segment's old trailer, whose marker names the segment's previous
	// life, is never read as this one's.
	marker := make([]byte, SealMarkerSize)
	markerOff := int64(footerOffset) - SealMarkerSize
	if err := readFull(r, marker, markerOff); err != nil {
		return Footer{}, fmt.Errorf("format: read seal marker at %d: %w", markerOff, err)
	}
	if _, err := DecodeSealMarker(marker, identity, segment, markerOff); err != nil {
		return Footer{}, noFooter("no seal marker verifies at %d: %v", markerOff, err)
	}

	// The entries, covered by their own checksum in the trailer.
	footer := make([]byte, int(footerLen))
	if err := readFull(r, footer, int64(footerOffset)); err != nil {
		return Footer{}, fmt.Errorf("format: read footer entries at %d: %w", footerOffset, err)
	}
	if got, want := binary.LittleEndian.Uint32(trailer[20:24]), crc32c(footer); got != want {
		return Footer{}, noFooter("footer checksum 0x%08x, want the CRC32C of %d entry bytes: 0x%08x", got, len(footer), want)
	}
	layout := binary.LittleEndian.Uint16(trailer[4:6])

	entries := make([]CatalogEntry, 0, entryCount)
	// Below a seal marker that verifies, a segment's records sit
	// contiguously from the first record slot with no gap and no overlap,
	// so the footer's entries must name exactly those records: each
	// entry's record begins where the one before it ends, the last ends
	// where the seal marker sits, and with no entry the records end at
	// the first record slot. A footer that skips a middle record is
	// caught here rather than answered with an index that silently loses
	// it — both of the footer's checksums recompute honestly over the
	// entries it does name, so the entries tiling the segment is the
	// only rule that can catch it.
	end := int64(SegmentHeaderSize)
	for i := range entryCount {
		e, derr := decodeCatalogEntry(footer[i*CatalogEntrySize:(i+1)*CatalogEntrySize], layout)
		if derr != nil {
			return Footer{}, derr
		}
		// decision: entries must tile the segment, so a footer written over
		// a counted range, which can name only the records that verify, is
		// always a demotion to a scan, never an error. The layout lets no
		// footer be written over a counted range today; when footer backfill
		// writes one, lift this for the footer that marks its range.
		if e.RecordOffset != end {
			return Footer{}, noFooter("recordOffset %d, want %d where the record before it ends: entries tile the segment's records", e.RecordOffset, end)
		}
		recEnd, rerr := entryRecordEnd(e)
		if rerr != nil {
			return Footer{}, rerr
		}
		end = recEnd
		entries = append(entries, e)
	}

	// The last record must end exactly where the seal marker sits. The
	// decision below is the layout's own, and the tiling the loop above
	// checked makes it airtight against a truncated tail as well as a
	// skipped middle.
	//
	// decision: the layout itself asks for this, beyond the reading
	// list's "identify the extent": the footerOffset row says a footer
	// starts "just past the seal marker", the marker "at a record slot
	// just past the last record", and a seal holds "a footer entry for
	// every record" — together, the last entry's record ends at
	// footerOffset-32. A footer ending short of the marker describes
	// fewer records than the segment holds, and one ending past it
	// describes a record the marker has already cut off — both are no
	// footer, and the scan then reads every record the segment does hold.
	// Overturned if the format's owner rules the layout places the seal
	// or the footer some other way.
	if end != markerOff {
		return Footer{}, noFooter("last record ends at %d, the seal marker is at %d", end, markerOff)
	}

	return Footer{Offset: int64(footerOffset), Entries: entries}, nil
}

// entryRecordEnd returns the entry's record's end: its offset plus the whole
// size the entry implies, header, body, checksum table and padding, as
// RecordHeader.Size counts the entry's kind, length and layout. The tiling
// the reader holds the entries to needs every record's end, not only the
// footer's last, so the size checks are applied to each entry here.
//
// The record's own offset is added to it and the recordOffset column still
// tops at MaxUint32: the end sum is guarded where it is taken.
func entryRecordEnd(e CatalogEntry) (int64, error) {
	whole, ok := (RecordHeader{Kind: e.Kind, Extent: core.Extent{Len: e.Extent.Len}, Layout: e.Layout}).wholeSizeChecked()
	if !ok {
		if e.Kind == KindWrite || e.Kind == KindFill {
			return 0, noFooter("%s length %d leaves the record no room to end before MaxInt64", e.Kind, e.Extent.Len)
		}
		return 0, noFooter("%s record of {Off:%d Len:%d} leaves the record no room to end before MaxInt64", e.Kind, e.Extent.Off, e.Extent.Len)
	}
	if whole > math.MaxInt64-e.RecordOffset {
		return 0, noFooter("recordOffset %d plus the record's size %d leaves the record no room to end before MaxInt64", e.RecordOffset, whole)
	}
	return e.RecordOffset + whole, nil
}

// ReadTrailer reads and verifies only the trailer, the file's last 32 bytes,
// by the rules ReadFooter holds it to — length, checksum, magic, layout
// version, flags, reserved bytes and the bounds of footerOffset — and
// returns the footer offset it names. It reads no seal marker and no entry,
// so a trailer that verifies says only that a writer finished one. One that
// does not verify answers an error wrapping ErrNoFooter; a read that fails
// is returned as itself, never as "no footer", for the reason ReadFooter
// gives.
func ReadTrailer(r io.ReaderAt, size int64) (footerOffset int64, err error) {
	_, off, err := readTrailer(r, size)
	return int64(off), err
}

// readTrailer is the trailer's rules, shared by ReadFooter and ReadTrailer:
// it returns the 32 trailer bytes and the footer offset they name, which
// is bounded to a multiple of 8 within [SegmentHeaderSize+SealMarkerSize,
// size-TrailerSize].
func readTrailer(r io.ReaderAt, size int64) (trailer []byte, footerOffset uint64, err error) {
	if size < TrailerSize {
		return nil, 0, noFooter("the file is %d bytes, shorter than the %d a trailer takes", size, TrailerSize)
	}

	// The trailer, the file's last 32 bytes.
	trailer = make([]byte, TrailerSize)
	if err := readFull(r, trailer, size-TrailerSize); err != nil {
		return nil, 0, fmt.Errorf("format: read trailer at %d: %w", size-TrailerSize, err)
	}
	if got, want := binary.LittleEndian.Uint32(trailer[28:32]), crc32c(trailer[0:28]); got != want {
		return nil, 0, noFooter("trailer checksum 0x%08x, want the CRC32C of [0,28): 0x%08x", got, want)
	}
	if string(trailer[0:4]) != "DJT1" {
		return nil, 0, noFooter("magic %q, want %q", trailer[0:4], "DJT1")
	}
	if version := binary.LittleEndian.Uint16(trailer[4:6]); version < minCatalogLayoutVersion || version > catalogLayoutVersion {
		return nil, 0, noFooter("unrecognised catalog layout version %d, want %d to %d", version, minCatalogLayoutVersion, catalogLayoutVersion)
	}
	if flags := binary.LittleEndian.Uint16(trailer[6:8]); flags != 0 {
		return nil, 0, noFooter("flags 0x%04x, read as an unrecognised version: none are defined", flags)
	}

	// decision: non-zero reserved bytes are refused as no footer, the
	// stricter reading — the table writes them as zero and says no more.
	// Accept them if the format's owner rules that a reader ignores them.
	if !zero(trailer[24:28]) {
		return nil, 0, noFooter("reserved bytes are not zero")
	}

	// The footerOffset checks, ordered so none reads a value it has not
	// bounded: the column is 64 bits, a read offset is an int64, and the
	// arithmetic below stays inside the one that has passed.
	footerOffset = binary.LittleEndian.Uint64(trailer[8:16])
	if footerOffset > math.MaxInt64 {
		return nil, 0, noFooter("footerOffset %d is above MaxInt64", footerOffset)
	}
	if footerOffset < SegmentHeaderSize+SealMarkerSize {
		return nil, 0, noFooter("footerOffset %d, below the seal marker a footer needs, %d", footerOffset, SegmentHeaderSize+SealMarkerSize)
	}
	if footerOffset%8 != 0 {
		return nil, 0, noFooter("footerOffset %d is not a multiple of 8", footerOffset)
	}
	if int64(footerOffset) > size-TrailerSize {
		return nil, 0, noFooter("footerOffset %d is past the trailer at %d", footerOffset, size-TrailerSize)
	}

	return trailer, footerOffset, nil
}

// decodeCatalogEntry reads one 72-byte entry of layout, refusing everything
// the trailer's reading rules do not spell but this reader holds a footer
// to: reserved bytes, an unknown kind, bounds the entry's int64 columns
// cannot hold. Layout 1 has no suspended-times mask and keeps its byte at
// [61] zero; layout 2 carries the mask there. An error wraps ErrNoFooter,
// naming its own rule.
func decodeCatalogEntry(b []byte, layout uint16) (CatalogEntry, error) {
	e := CatalogEntry{
		File:         core.NewFileID([16]byte(b[0:16])),
		Extent:       core.Extent{Off: int64(binary.LittleEndian.Uint64(b[16:24])), Len: int64(binary.LittleEndian.Uint64(b[28:36]))},
		RecordOffset: int64(binary.LittleEndian.Uint32(b[24:28])),
		Seq:          core.Seq(binary.LittleEndian.Uint64(b[36:44])),
		Version:      core.Version{Epoch: binary.LittleEndian.Uint64(b[44:52]), Counter: binary.LittleEndian.Uint64(b[52:60])},
		Kind:         Kind(b[60]),
		Tag:          core.ShareTag(binary.LittleEndian.Uint32(b[64:68])),
	}
	if layout >= suspendTimesCatalogLayout {
		e.Suspend = core.TimeMask(b[catalogEntrySuspendOff])
	}
	if layout >= catalogLayoutVersion {
		e.Layout = RecordLayout(b[catalogEntryLayoutOff])
		if !e.Layout.Known() {
			return CatalogEntry{}, noFooter("entry of unknown record layout %d, want 0 or 1", uint8(e.Layout))
		}
	}

	// The trailer's reserved-bytes decision — recorded at its own check in
	// ReadFooter — holds for an entry's reserved ranges too: non-zero bytes
	// are refused as no footer rather than ignored.
	if !zero(b[catalogEntryReservedOff:catalogEntryReservedEnd]) || !zero(b[68:72]) ||
		(layout < suspendTimesCatalogLayout && b[catalogEntrySuspendOff] != 0) ||
		(layout < catalogLayoutVersion && b[catalogEntryLayoutOff] != 0) {
		return CatalogEntry{}, noFooter("reserved bytes are not zero")
	}

	// decision: the kinds table's zero-field rules — the fields a kind
	// spells as 0, which the record decoder refuses as damage — are not
	// applied to entries, here or at the writer, the suspended-times mask
	// excepted: a non-zero mask on a kind that does not carry one in layout
	// 2 is not a header any writer of this format could have produced. An
	// entry is a summary a writer derives from a record's header, and the
	// record's own decode polices its shape where the rule costs a record;
	// nothing in the footer's reading list reaches past the entry's own
	// columns. Any reader wanting the kinds' shapes in the entries takes
	// back a header-only summary and loses what the record's decode already
	// holds. Overturned if the format's owner rules the footer must refuse
	// an entry that breaks the kinds table's spellings.
	//
	// The kind itself must still be one this format version defines:
	if !e.Kind.known() {
		return CatalogEntry{}, noFooter("entry of unknown kind %d, want one of 1-16", uint8(e.Kind))
	}
	if !e.Suspend.Known() {
		return CatalogEntry{}, noFooter("entry of kind %s carries a suspended-times mask %#x naming an unknown time", e.Kind, uint8(e.Suspend))
	}
	if e.Suspend != 0 && !e.Kind.CarriesSuspend() {
		return CatalogEntry{}, noFooter("entry of kind %s carries a suspended-times mask %#x, want 0", e.Kind, uint8(e.Suspend))
	}

	// decision: a non-zero epoch in an entry is read as no footer, not an
	// error of its own or a failed open. The footer is never authoritative
	// — the segments always win — so the scan reads the record the entry
	// names and refuses its epoch there, where the rule costs a record and
	// not the open. Overturned if the format's owner rules otherwise.
	if e.Version.Epoch != 0 {
		return CatalogEntry{}, noFooter("version epoch %d, want 0", e.Version.Epoch)
	}

	// decision: these bounds — the entry's file offset and length against
	// the int64 a core.Extent holds — are stricter than the byte table,
	// which bounds no field. They hold while a file cannot exceed MaxInt64
	// bytes: the day one could, an in-range extent a core.Extent cannot
	// hold exists and the refusal must go; until then no entry of this
	// format can carry one.
	if e.Extent.Off < 0 {
		return CatalogEntry{}, noFooter("file offset %d is above MaxInt64", uint64(e.Extent.Off))
	}
	if e.Extent.Len < 0 {
		return CatalogEntry{}, noFooter("length %d is above MaxInt64", uint64(e.Extent.Len))
	}
	if e.Extent.Off+e.Extent.Len < 0 {
		return CatalogEntry{}, noFooter("file offset %d plus length %d overflows", uint64(e.Extent.Off), uint64(e.Extent.Len))
	}

	if e.RecordOffset < SegmentHeaderSize {
		return CatalogEntry{}, noFooter("recordOffset %d is below the first record slot %d", e.RecordOffset, SegmentHeaderSize)
	}
	if e.RecordOffset%8 != 0 {
		return CatalogEntry{}, noFooter("recordOffset %d is not a multiple of 8", e.RecordOffset)
	}
	return e, nil
}

// readFull reads len(p) bytes at off, whole or not at all: a read that
// returns fewer bytes, quietly or reporting io.EOF — the end of the reader's
// bytes, which a caller reading a named-out extent must be told apart from a
// clean end — is io.ErrUnexpectedEOF, as io.ReadAtLeast reads the case, and
// any other error is returned as itself.
func readFull(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		// io.ReaderAt may return io.EOF with the full read, at the end
		// of its bytes; the whole buffer reached the caller either way.
		return nil
	}
	if err == nil || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// noFooter builds one refusal: ErrNoFooter wrapped in a message naming the
// rule that failed it, so a log names which check refused.
func noFooter(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrNoFooter}, args...)...)
}
