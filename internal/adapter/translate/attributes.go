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
	attrSparse       uint32 = 0x0200
	attrReparsePoint uint32 = 0x0400
)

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

// fileAttributes is f's FILE_ATTRIBUTE bits: its type's and its markers', or
// NORMAL, which stands alone, where it has none.
func fileAttributes(f vfs.File) uint32 {
	var bits uint32
	switch f.Type {
	case vfs.TypeDirectory:
		bits = attrDirectory
	case vfs.TypeSymlink:
		bits = attrReparsePoint
	}
	for _, m := range [...]struct{ held, bit uint32 }{
		{uint32(f.Flags & vfs.FlagReadOnly), attrReadOnly},
		{uint32(f.Flags & vfs.FlagHidden), attrHidden},
		{uint32(f.Flags & vfs.FlagSystem), attrSystem},
		{uint32(f.Flags & vfs.FlagArchive), attrArchive},
		{uint32(f.Flags & vfs.FlagSparse), attrSparse},
	} {
		if m.held != 0 {
			bits |= m.bit
		}
	}
	if bits == 0 {
		return attrNormal
	}
	return bits
}
