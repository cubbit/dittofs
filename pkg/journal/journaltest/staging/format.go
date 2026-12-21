package staging

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

const (
	// formatFileSize is the size of the format file this shape writes.
	formatFileSize = 56

	// sliceHeaderSize is the fixed header of one slice file: magic,
	// identity, file id, kind, flags, tag, sequence number, content
	// version, file offset and length, modification time, payload checksum
	// and header checksum.
	sliceHeaderSize = 104

	// headerEntrySize is the fixed size of one header-log entry.
	headerEntrySize = 160

	// bodySize is the fixed room for a header-only record's body: the 56-byte
	// clone target spec beside the smaller loss, cut and reconciled bodies.
	bodySize = 64

	// sliceHeaderMagic marks a slice file.
	sliceHeaderMagic = "SJSLICE1"

	// headerEntryMagic marks a header-log entry.
	headerEntryMagic = "SJHLOG01"
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

func crc32c(b []byte) uint32 { return crc32.Checksum(b, crcTable) }

// sliceHeader is the metadata a slice file carries before its payload.
type sliceHeader struct {
	Kind    format.Kind
	File    core.FileID
	Off     int64
	Len     int64
	Seq     core.Seq
	Version core.Version
	Tag     core.ShareTag
	Suspend uint8
	MTime   int64
	Payload uint32 // CRC32C of the payload
}

func encodeSliceHeader(dst []byte, identity core.JournalID, h sliceHeader) error {
	if len(dst) < sliceHeaderSize {
		return fmt.Errorf("staging: slice header buffer is %d bytes, want %d", len(dst), sliceHeaderSize)
	}
	if h.Kind != format.KindWrite && h.Kind != format.KindFill {
		return fmt.Errorf("staging: slice kind %d carries no payload", h.Kind)
	}
	if h.Off < 0 || h.Len < 0 {
		return core.ErrInvalidExtent
	}
	copy(dst[0:8], sliceHeaderMagic)
	copy(dst[8:24], identity[:])
	file := h.File.Bytes()
	copy(dst[24:40], file[:])
	dst[40] = byte(h.Kind)
	dst[41] = h.Suspend
	dst[42], dst[43] = 0, 0
	binary.LittleEndian.PutUint32(dst[44:48], uint32(h.Tag))
	binary.LittleEndian.PutUint64(dst[48:56], uint64(h.Seq))
	binary.LittleEndian.PutUint64(dst[56:64], h.Version.Epoch)
	binary.LittleEndian.PutUint64(dst[64:72], h.Version.Counter)
	binary.LittleEndian.PutUint64(dst[72:80], uint64(h.Off))
	binary.LittleEndian.PutUint64(dst[80:88], uint64(h.Len))
	binary.LittleEndian.PutUint64(dst[88:96], uint64(h.MTime)) //nolint:gosec // mtime keeps its 64 bits through the codec
	binary.LittleEndian.PutUint32(dst[96:100], h.Payload)
	binary.LittleEndian.PutUint32(dst[100:104], crc32c(dst[0:100]))
	return nil
}

func decodeSliceHeader(b []byte, identity core.JournalID) (sliceHeader, error) {
	var h sliceHeader
	if len(b) < sliceHeaderSize {
		return h, fmt.Errorf("%w: slice header is %d bytes, want %d", core.ErrCorrupt, len(b), sliceHeaderSize)
	}
	if string(b[0:8]) != sliceHeaderMagic {
		return h, fmt.Errorf("%w: slice magic %q, want %q", core.ErrCorrupt, b[0:8], sliceHeaderMagic)
	}
	if got, want := crc32c(b[0:100]), binary.LittleEndian.Uint32(b[100:104]); got != want {
		return h, fmt.Errorf("%w: slice header checksum 0x%08x, want 0x%08x", core.ErrCorrupt, got, want)
	}
	if core.JournalID(b[8:24]) != identity {
		return h, fmt.Errorf("%w: slice belongs to another journal", core.ErrCorrupt)
	}
	var file [16]byte
	copy(file[:], b[24:40])
	h.File = core.NewFileID(file)
	if b[42] != 0 || b[43] != 0 {
		return h, fmt.Errorf("%w: slice header reserved bytes are not zero", core.ErrCorrupt)
	}
	h.Kind = format.Kind(b[40])
	if h.Kind != format.KindWrite && h.Kind != format.KindFill {
		return h, fmt.Errorf("%w: slice kind %d carries no payload", core.ErrCorrupt, h.Kind)
	}
	h.Suspend = b[41]
	h.Tag = core.ShareTag(binary.LittleEndian.Uint32(b[44:48]))
	h.Seq = core.Seq(binary.LittleEndian.Uint64(b[48:56]))
	h.Version = core.Version{
		Epoch:   binary.LittleEndian.Uint64(b[56:64]),
		Counter: binary.LittleEndian.Uint64(b[64:72]),
	}
	if h.Version.Epoch != 0 {
		return h, fmt.Errorf("%w: slice version carries non-zero epoch %d", core.ErrUnknownFormat, h.Version.Epoch)
	}
	off := binary.LittleEndian.Uint64(b[72:80])
	length := binary.LittleEndian.Uint64(b[80:88])
	if off > math.MaxInt64 || length > math.MaxInt64 {
		return h, fmt.Errorf("%w: slice extent [%d,+%d) overflows", core.ErrCorrupt, off, length)
	}
	h.Off = int64(off)                                    //nolint:gosec // checked against MaxInt64 above
	h.Len = int64(length)                                 //nolint:gosec // checked against MaxInt64 above
	h.MTime = int64(binary.LittleEndian.Uint64(b[88:96])) //nolint:gosec // mtime keeps its 64 bits through the codec
	h.Payload = binary.LittleEndian.Uint32(b[96:100])
	return h, nil
}

// headerEntry is one fixed-size record in the header log. It carries the
// header-only kinds of RFC 28 §2.3, a journal-wide sequence number and a
// content version; Body holds the kind's fixed body (up to bodySize bytes).
type headerEntry struct {
	Kind    format.Kind
	Suspend uint8
	Tag     core.ShareTag
	Seq     core.Seq
	Version core.Version
	File    core.FileID
	Off     int64
	Len     int64
	Body    []byte
	// dead marks an entry live state no longer needs; compaction drops it.
	dead bool
}

func encodeHeaderEntry(dst []byte, identity core.JournalID, e headerEntry) error {
	if len(dst) < headerEntrySize {
		return fmt.Errorf("staging: header entry buffer is %d bytes, want %d", len(dst), headerEntrySize)
	}
	if e.Kind == format.KindWrite || e.Kind == format.KindFill || e.Kind == 0 || e.Kind > format.KindReconciled {
		return fmt.Errorf("staging: kind %d is not a header-log kind", uint8(e.Kind))
	}
	if len(e.Body) > bodySize {
		return fmt.Errorf("staging: header entry body is %d bytes, want at most %d", len(e.Body), bodySize)
	}
	if e.Off < 0 || e.Len < 0 {
		return core.ErrInvalidExtent
	}
	if e.Version.Epoch != 0 {
		return fmt.Errorf("%w: header entry version carries non-zero epoch %d", core.ErrUnknownFormat, e.Version.Epoch)
	}
	copy(dst[0:8], headerEntryMagic)
	copy(dst[8:24], identity[:])
	dst[24] = byte(e.Kind)
	dst[25] = e.Suspend
	dst[26] = byte(len(e.Body)) //nolint:gosec // the bodySize check above bounds the length
	dst[27] = 0
	binary.LittleEndian.PutUint32(dst[28:32], uint32(e.Tag))
	binary.LittleEndian.PutUint64(dst[32:40], uint64(e.Seq))
	binary.LittleEndian.PutUint64(dst[40:48], e.Version.Epoch)
	binary.LittleEndian.PutUint64(dst[48:56], e.Version.Counter)
	f := e.File.Bytes()
	copy(dst[56:72], f[:])
	binary.LittleEndian.PutUint64(dst[72:80], uint64(e.Off))
	binary.LittleEndian.PutUint64(dst[80:88], uint64(e.Len))
	copy(dst[88:88+bodySize], make([]byte, bodySize))
	copy(dst[88:88+len(e.Body)], e.Body)
	binary.LittleEndian.PutUint32(dst[152:156], crc32c(dst[0:152]))
	binary.LittleEndian.PutUint32(dst[156:160], 0)
	return nil
}

func decodeHeaderEntry(b []byte, identity core.JournalID) (headerEntry, error) {
	var e headerEntry
	if len(b) != headerEntrySize {
		return e, fmt.Errorf("%w: header entry is %d bytes, want %d", core.ErrCorrupt, len(b), headerEntrySize)
	}
	if string(b[0:8]) != headerEntryMagic {
		return e, fmt.Errorf("%w: header entry magic %q, want %q", core.ErrCorrupt, b[0:8], headerEntryMagic)
	}
	if got, want := crc32c(b[0:152]), binary.LittleEndian.Uint32(b[152:156]); got != want {
		return e, fmt.Errorf("%w: header entry checksum 0x%08x, want 0x%08x", core.ErrCorrupt, got, want)
	}
	if core.JournalID(b[8:24]) != identity {
		return e, fmt.Errorf("%w: header entry belongs to another journal", core.ErrCorrupt)
	}
	e.Kind = format.Kind(b[24])
	if e.Kind < format.KindRelease || e.Kind > format.KindReconciled {
		return e, fmt.Errorf("%w: header entry kind %d is not a header-only kind", core.ErrCorrupt, uint8(e.Kind))
	}
	e.Suspend = b[25]
	n := int(b[26])
	if n > bodySize || b[27] != 0 || binary.LittleEndian.Uint32(b[156:160]) != 0 {
		return e, fmt.Errorf("%w: header entry body length or reserved bytes are invalid", core.ErrCorrupt)
	}
	e.Tag = core.ShareTag(binary.LittleEndian.Uint32(b[28:32]))
	e.Seq = core.Seq(binary.LittleEndian.Uint64(b[32:40]))
	e.Version = core.Version{
		Epoch:   binary.LittleEndian.Uint64(b[40:48]),
		Counter: binary.LittleEndian.Uint64(b[48:56]),
	}
	if e.Version.Epoch != 0 {
		return e, fmt.Errorf("%w: header entry version carries non-zero epoch %d", core.ErrUnknownFormat, e.Version.Epoch)
	}
	var f [16]byte
	copy(f[:], b[56:72])
	e.File = core.NewFileID(f)
	off := binary.LittleEndian.Uint64(b[72:80])
	length := binary.LittleEndian.Uint64(b[80:88])
	if off > math.MaxInt64 || length > math.MaxInt64 {
		return e, fmt.Errorf("%w: header entry extent [%d,+%d) overflows", core.ErrCorrupt, off, length)
	}
	e.Off = int64(off)    //nolint:gosec // checked against MaxInt64 above
	e.Len = int64(length) //nolint:gosec // checked against MaxInt64 above
	if n > 0 {
		e.Body = append([]byte(nil), b[88:88+n]...)
	}
	return e, nil
}

// bodyCodecs for the kinds whose fixed body this shape carries.
func lossBody(dropped core.Seq, flags uint64) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], uint64(dropped))
	binary.LittleEndian.PutUint64(b[8:16], flags)
	return b
}

func decodeLossBody(b []byte) (dropped core.Seq, flags uint64, err error) {
	if len(b) != 16 {
		return 0, 0, fmt.Errorf("%w: loss body is %d bytes, want 16", core.ErrCorrupt, len(b))
	}
	return core.Seq(binary.LittleEndian.Uint64(b[0:8])), binary.LittleEndian.Uint64(b[8:16]), nil
}

func cutBody(cut core.SnapshotCut) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(cut))
	return b
}

func decodeCutBody(b []byte) (core.SnapshotCut, error) {
	if len(b) != 8 {
		return 0, fmt.Errorf("%w: cut body is %d bytes, want 8", core.ErrCorrupt, len(b))
	}
	return core.SnapshotCut(binary.LittleEndian.Uint64(b)), nil
}

// cloneBody carries the clone target's 56-byte body as the journal format
// lays it out: the source share and file, the source offset and the AsOf
// version; the destination offset and length ride the entry's extent.
func cloneBody(spec core.CloneSpec) []byte {
	b := make([]byte, 56)
	copy(b[0:16], spec.SrcShare[:])
	f := spec.Src.Bytes()
	copy(b[16:32], f[:])
	binary.LittleEndian.PutUint64(b[32:40], uint64(spec.SrcOff)) //nolint:gosec // CloneTarget refuses a negative source offset
	binary.LittleEndian.PutUint64(b[40:48], spec.AsOf.Epoch)
	binary.LittleEndian.PutUint64(b[48:56], spec.AsOf.Counter)
	return b
}

func reconciledBody(seg core.SegmentID, start, end uint32) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], uint64(seg))
	binary.LittleEndian.PutUint32(b[8:12], start)
	binary.LittleEndian.PutUint32(b[12:16], end)
	return b
}

// writeFormat writes the shape's format file through a temporary name and a
// durable rename, as an Init leaves it. The format is the journal format's own
// file layout, so the two shapes name the same installation and journal.
func writeFormat(fs storage.FS, id core.JournalID, install core.InstallationID) error {
	b := format.AppendFormatFile(nil, format.FormatFile{
		Version:      format.MinFormatVersion,
		Identity:     id,
		Installation: install,
	})
	tmp, err := fs.Create("format.tmp")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteAt(b, 0); err != nil {
		_ = tmp.Close()
		_ = fs.Remove("format.tmp")
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = fs.Remove("format.tmp")
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = fs.Remove("format.tmp")
		return err
	}
	if err := fs.Rename("format.tmp", "format"); err != nil {
		_ = fs.Remove("format.tmp")
		return err
	}
	return fs.SyncDir()
}

func readFormat(fs storage.FS) (format.FormatFile, error) {
	f, err := fs.Open("format")
	if err != nil {
		return format.FormatFile{}, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, formatFileSize)
	n, rerr := f.ReadAt(b, 0)
	if rerr != nil && n != formatFileSize {
		return format.FormatFile{}, fmt.Errorf("%w: reading format file: %v", core.ErrCorrupt, rerr)
	}
	ff, derr := format.DecodeFormatFile(b[:n])
	if derr != nil {
		return format.FormatFile{}, fmt.Errorf("%w: %v", core.ErrCorrupt, derr)
	}
	return ff, nil
}
