package translate

import "github.com/cubbit/dittofs/pkg/vfs"

// The FILE_ATTRIBUTE bits a file is reported with (MS-FSCC 2.6). Every other
// is never reported (RFC 22 §16.3).
const (
	attrReadOnly     uint32 = 0x0001
	attrHidden       uint32 = 0x0002
	attrSystem       uint32 = 0x0004
	attrDirectory    uint32 = 0x0010
	attrArchive      uint32 = 0x0020
	attrNormal       uint32 = 0x0080
	attrTemporary    uint32 = 0x0100
	attrSparse       uint32 = 0x0200
	attrReparsePoint uint32 = 0x0400
)

// attrRefused is the bits a CREATE's FileAttributes may not hold, whatever its
// disposition (RFC 22 §16.3).
const attrRefused uint32 = 0xFFFF8048

// markers is each marker and the bit that names it.
var markers = [...]struct {
	flag vfs.FileFlags
	bit  uint32
}{
	{vfs.FlagReadOnly, attrReadOnly},
	{vfs.FlagHidden, attrHidden},
	{vfs.FlagSystem, attrSystem},
	{vfs.FlagArchive, attrArchive},
}

// allocationUnit is what an allocation size is a multiple of (RFC 22 §9.3).
const allocationUnit = 4096

// FileInfo is what SMB reports of a file wherever it reports one: in the
// replies to CREATE and CLOSE and in the information classes.
type FileInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime uint64 // each a FILETIME
	AllocationSize, EndOfFile                               uint64
	Attributes                                              uint32
}

// SMBFileInfo is f as SMB reports it.
func SMBFileInfo(f vfs.File) FileInfo {
	return FileInfo{
		CreationTime:   Filetime(f.Birth),
		LastAccessTime: Filetime(f.Access),
		LastWriteTime:  Filetime(f.Modify),
		ChangeTime:     Filetime(f.Change),
		AllocationSize: (uint64(max(f.Charged, 0)) + allocationUnit - 1) &^ (allocationUnit - 1),
		EndOfFile:      uint64(max(f.Size, 0)),
		Attributes:     fileAttributes(f),
	}
}

// TypeAttributes is the FILE_ATTRIBUTE bits a file has for its type, all that is
// told of one whose markers are not known: none for a file that is neither a
// directory nor a symlink, as NORMAL tells of one that has no marker.
func TypeAttributes(t vfs.FileType) uint32 {
	switch t {
	case vfs.TypeDirectory:
		return attrDirectory
	case vfs.TypeSymlink:
		return attrReparsePoint
	}
	return 0
}

// fileAttributes is f's FILE_ATTRIBUTE bits: its type's and its markers', or
// NORMAL, which stands alone, where it has none.
func fileAttributes(f vfs.File) uint32 {
	bits := TypeAttributes(f.Type)
	for _, m := range markers {
		if f.Flags&m.flag != 0 {
			bits |= m.bit
		}
	}
	if f.Flags&vfs.FlagSparse != 0 {
		bits |= attrSparse
	}
	if bits == 0 {
		return attrNormal
	}
	return bits
}

// CreateAttributes sets on r, which CreateOptions filled and which names its
// stream, the markers a CREATE's FileAttributes ask for a file it makes or
// overwrites: read-only, hidden, system and archive, archive always for one
// that is no directory. Any other bit is ignored, but one no create takes, and
// TEMPORARY where a directory may be made, are ErrFileAttributes and leave r
// unchanged. An open that only opens sets nothing.
func CreateAttributes(attributes uint32, r *vfs.OpenRequest) error {
	creates := r.Disposition != vfs.OpenExisting && r.Disposition != vfs.Overwrite
	directory := r.Create.Kind == vfs.CreateDir
	if attributes&attrRefused != 0 || attributes&attrTemporary != 0 && directory && creates {
		return ErrFileAttributes
	}
	if r.Disposition == vfs.OpenExisting {
		return nil
	}
	var flags vfs.FileFlags
	if !directory {
		flags = vfs.FlagArchive
	}
	for _, m := range markers {
		if attributes&m.bit != 0 {
			flags |= m.flag
		}
	}
	r.Create.Attrs = r.Create.Attrs.WithFlags(flags)
	switch r.Disposition {
	case vfs.Supersede, vfs.Overwrite, vfs.OverwriteOrCreate:
		r.OverwriteMarkers = len(r.Stream) == 0
	}
	return nil
}
