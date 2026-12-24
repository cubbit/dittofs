package wire

// The directory information classes of RFC 22 Appendix E.1, each MS-FSCC 2.4's
// layout field by field: what a QUERY_DIRECTORY reply's buffer holds, a list of
// entries each at a multiple of 8 and the last one unpadded.
//
// No entry has a FileIndex, which is 0 where an entry's place in its directory
// is not fixed, nor a short name, since none is generated (RFC 22 section 9.2):
// those bytes are written 0 and not read. EaSize is the reparse tag of an
// entry whose attributes hold FILE_ATTRIBUTE_REPARSE_POINT, but for
// FileIDExtdDirectoryInformation. A name is at most 255 code units.

// FileDirectoryInformation is class 1 (MS-FSCC 2.4.10).
type FileDirectoryInformation struct {
	Entries []DirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// DirectoryEntry is one entry of FileDirectoryInformation.
type DirectoryEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 // FileIndex
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	EndOfFile      uint64
	AllocationSize uint64
	FileAttributes uint32
	_              uint32 `smb2:"name=FileNameLength"`
	FileName       string `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileFullDirectoryInformation is class 2 (MS-FSCC 2.4.15).
type FileFullDirectoryInformation struct {
	Entries []FullDirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// FullDirectoryEntry is one entry of FileFullDirectoryInformation.
type FullDirectoryEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 // FileIndex
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	EndOfFile      uint64
	AllocationSize uint64
	FileAttributes uint32
	_              uint32 `smb2:"name=FileNameLength"`
	EaSize         uint32
	FileName       string `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileBothDirectoryInformation is class 3 (MS-FSCC 2.4.8).
type FileBothDirectoryInformation struct {
	Entries []BothDirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// BothDirectoryEntry is one entry of FileBothDirectoryInformation.
type BothDirectoryEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 // FileIndex
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	EndOfFile      uint64
	AllocationSize uint64
	FileAttributes uint32
	_              uint32 `smb2:"name=FileNameLength"`
	EaSize         uint32
	_              uint8    // ShortNameLength
	_              uint8    // Reserved1
	_              [24]byte // ShortName
	FileName       string   `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileNamesInformation is class 12 (MS-FSCC 2.4.33).
type FileNamesInformation struct {
	Entries []NamesEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// NamesEntry is one entry of FileNamesInformation.
type NamesEntry struct {
	_        uint32 `smb2:"name=NextEntryOffset"`
	_        uint32 // FileIndex
	_        uint32 `smb2:"name=FileNameLength"`
	FileName string `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileIDBothDirectoryInformation is class 37 (MS-FSCC 2.4.22).
type FileIDBothDirectoryInformation struct {
	Entries []IDBothDirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// IDBothDirectoryEntry is one entry of FileIDBothDirectoryInformation.
type IDBothDirectoryEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 // FileIndex
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	EndOfFile      uint64
	AllocationSize uint64
	FileAttributes uint32
	_              uint32 `smb2:"name=FileNameLength"`
	EaSize         uint32
	_              uint8    // ShortNameLength
	_              uint8    // Reserved1
	_              [24]byte // ShortName
	_              uint16   // Reserved2
	FileID         uint64
	FileName       string `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileIDFullDirectoryInformation is class 38 (MS-FSCC 2.4.24).
type FileIDFullDirectoryInformation struct {
	Entries []IDFullDirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// IDFullDirectoryEntry is one entry of FileIDFullDirectoryInformation.
type IDFullDirectoryEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 // FileIndex
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	EndOfFile      uint64
	AllocationSize uint64
	FileAttributes uint32
	_              uint32 `smb2:"name=FileNameLength"`
	EaSize         uint32
	_              uint32 // Reserved
	FileID         uint64
	FileName       string `smb2:"len=FileNameLength,max=510,utf16"`
}

// FileIDExtdDirectoryInformation is class 60 (MS-FSCC 2.4.23).
type FileIDExtdDirectoryInformation struct {
	Entries []IDExtdDirectoryEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// IDExtdDirectoryEntry is one entry of FileIDExtdDirectoryInformation.
// Its reparse tag has a field of its own, so EaSize is always the attributes'.
type IDExtdDirectoryEntry struct {
	_               uint32 `smb2:"name=NextEntryOffset"`
	_               uint32 // FileIndex
	CreationTime    uint64
	LastAccessTime  uint64
	LastWriteTime   uint64
	ChangeTime      uint64
	EndOfFile       uint64
	AllocationSize  uint64
	FileAttributes  uint32
	_               uint32 `smb2:"name=FileNameLength"`
	EaSize          uint32
	ReparsePointTag uint32
	FileID          [16]byte
	FileName        string `smb2:"len=FileNameLength,max=510,utf16"`
}
