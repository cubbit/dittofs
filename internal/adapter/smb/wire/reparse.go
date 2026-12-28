package wire

import (
	"math"

	"github.com/cubbit/dittofs/pkg/resources"
)

// The widths of a symbolic link's reparse data (MS-FSCC 2.1.2.4) and of the
// error response that carries it (MS-SMB2 2.2.2, 2.2.2.1, 2.2.2.2.1).
const (
	reparseTagLen  = 4 // ReparseTag
	reparseSizeLen = 2 // ReparseDataLength
	reparseGapLen  = 2 // Reserved, an error response's UnparsedPathLength
	linkNameLen    = 2 // a name's offset, or its length
	linkFlagsLen   = 4 // Flags
	errorHeadLen   = 8 // StructureSize, ErrorContextCount, Reserved, ByteCount
	errorCountLen  = 4 // ByteCount, ErrorDataLength or SymLinkLength
	errorIDLen     = 4 // ErrorId
	linkErrTagLen  = 4 // SymLinkErrorTag

	// ReparseHeaderLen is the length of what every reparse point's data
	// starts with, a REPARSE_DATA_BUFFER before its DataBuffer (MS-FSCC
	// 2.1.2.2).
	ReparseHeaderLen = reparseTagLen + reparseSizeLen + reparseGapLen
	// SymlinkLen is the length of a Symlink's EncodeWire before its names.
	SymlinkLen = ReparseHeaderLen + 4*linkNameLen + linkFlagsLen
	// SymlinkErrorLen is the length of a Symlink's EncodeError before its
	// names, on 3.1.1, where it is longest.
	SymlinkErrorLen = errorHeadLen + errorCountLen + errorIDLen + errorCountLen + linkErrTagLen + SymlinkLen
	// SymlinkCodeUnitLen is what each UTF-16 code unit of a target takes: two
	// bytes in the substitute name and two in the print name.
	SymlinkCodeUnitLen = 2 * 2
)

const (
	errorSize       = 9          // an ERROR response's StructureSize
	reparseSymlink  = 0xA000000C // IO_REPARSE_TAG_SYMLINK
	symlinkRelative = 0x00000001 // SYMLINK_FLAG_RELATIVE
	symlinkErrorTag = 0x4C4D5953 // SymLinkErrorTag
	errorIDDefault  = 0          // SMB2_ERROR_ID_DEFAULT
)

// Symlink is a symbolic link as SMB shows it. Its one target is both the
// substitute name, which a client follows, and the print name, which it shows.
type Symlink struct {
	Target   string
	Relative bool   // Target starts at the link's directory
	Unparsed string // the rest of a CREATE's path past the link, which an error response alone tells
}

// EncodeWire appends the link's Symbolic Link Reparse Data Buffer (MS-FSCC
// 2.1.2.4), the same on every dialect. A refused encode leaves out as it was.
func (x *Symlink) EncodeWire(_ uint32, out *resources.Buf) error {
	e := Encoder{B: out.B}
	x.reparse(&e, 0)
	if e.Err != nil {
		return e.Err
	}
	out.B = e.B
	return nil
}

// EncodeError appends the ERROR response's body of a CREATE the link stopped:
// the Symbolic Link Error Response (MS-SMB2 2.2.2.2.1), inside the one SMB2
// ERROR Context 3.1.1 has it in (2.2.2.1, 3.3.4.4). A refused encode leaves out
// as it was.
func (x *Symlink) EncodeError(v uint32, out *resources.Buf) error {
	var unparsed, link Encoder
	unparsed.UTF16(x.Unparsed)
	size := link.Hole(errorCountLen) // SymLinkLength
	at := link.Pos()
	link.Uint32(symlinkErrorTag)
	x.reparse(&link, len(unparsed.B))
	link.Len(size, errorCountLen, link.Pos()-at, math.MaxUint32)
	if unparsed.Err != nil {
		return unparsed.Err
	}
	if link.Err != nil {
		return link.Err
	}
	out.B = AppendErrorData(out.B, v, link.B)
	return nil
}

// reparse appends what the two forms share, from the ReparseTag on, unparsed
// being the field a reparse data buffer keeps 0.
func (x *Symlink) reparse(e *Encoder, unparsed int) {
	e.Uint32(reparseSymlink)
	size := e.Hole(reparseSizeLen)
	e.Len(e.Hole(reparseGapLen), reparseGapLen, unparsed, math.MaxUint16)
	data := e.Pos()
	e.Uint16(0) // SubstituteNameOffset
	substitute := e.Hole(linkNameLen)
	offset := e.Hole(linkNameLen)
	printed := e.Hole(linkNameLen)
	flags := uint32(0)
	if x.Relative {
		flags = symlinkRelative
	}
	e.Uint32(flags)
	at := e.Pos()
	e.UTF16(x.Target)
	n := e.Pos() - at
	e.UTF16(x.Target)
	e.Len(substitute, linkNameLen, n, math.MaxUint16)
	e.Len(offset, linkNameLen, n, math.MaxUint16)
	e.Len(printed, linkNameLen, n, math.MaxUint16)
	e.Len(size, reparseSizeLen, e.Pos()-data, math.MaxUint16)
}
