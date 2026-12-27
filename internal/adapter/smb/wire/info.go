package wire

//go:generate go run ./gen -o codec_gen.go info.go dirinfo.go lock.go notify.go break.go tree.go

import "errors"

// The file and file system information classes of RFC 22 Appendix E.1 but the
// security, quota and FileFsControlInformation ones, each MS-FSCC 2.4's or
// 2.5's layout field by field: what a QUERY_INFO reply's buffer holds and what
// a SET_INFO request's does, a class both ways having one struct. Each lies at
// a multiple of 8 from its message's header, so a list's padding, counted from
// the buffer's first byte, is the header's too.
//
// A time is a FILETIME (MS-FSCC 2.1.1), a Boolean one byte, 0 or 1 (2.1.8),
// and a size or offset a signed 64-bit integer held in its unsigned bits: what
// a value means, a negative one's refusal included, is its handler's.
//
// A path may be 65534 bytes, 32767 code units, the longest Windows spells; a
// list 8 MiB, the largest reply or request a client may ask for (RFC 22
// section 3.3).

// FileBasicInformation is class 4, queried and set (MS-FSCC 2.4.7).
type FileBasicInformation struct {
	CreationTime   uint64 `smb2:""`
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	FileAttributes uint32
	_              uint32
}

// FileStandardInformation is class 5 (MS-FSCC 2.4.47).
type FileStandardInformation struct {
	AllocationSize uint64 `smb2:""`
	EndOfFile      uint64
	NumberOfLinks  uint32
	DeletePending  uint8
	Directory      uint8
	_              uint16
}

// FileInternalInformation is class 6, the 64-bit file id (MS-FSCC 2.4.27).
type FileInternalInformation struct {
	IndexNumber uint64 `smb2:""`
}

// FileEaInformation is class 7 (MS-FSCC 2.4.13).
type FileEaInformation struct {
	EaSize uint32 `smb2:""`
}

// FileAccessInformation is class 8 (MS-FSCC 2.4.1).
type FileAccessInformation struct {
	AccessFlags uint32 `smb2:""`
}

// FileRenameInformation is class 10, set, in SMB2's form (MS-FSCC 2.4.42.2).
//
// decision: the padding that takes the structure to 24 bytes, and any bytes
// past the name, are neither read nor written: a receiver ignores them, and
// only a client writes this structure.
type FileRenameInformation struct {
	ReplaceIfExists uint8
	_               [7]byte
	RootDirectory   uint64
	_               uint32 `smb2:"name=FileNameLength"`
	FileName        string `smb2:"len=FileNameLength,max=65534,utf16"`
}

// FileLinkInformation is class 11, set, in SMB2's form (MS-FSCC 2.4.28.2), its
// bytes past the name as FileRenameInformation's.
type FileLinkInformation struct {
	ReplaceIfExists uint8
	_               [7]byte
	RootDirectory   uint64
	_               uint32 `smb2:"name=FileNameLength"`
	FileName        string `smb2:"len=FileNameLength,max=65534,utf16"`
}

// FileDispositionInformation is class 13, set (MS-FSCC 2.4.11).
type FileDispositionInformation struct {
	DeletePending uint8 `smb2:""`
}

// FilePositionInformation is class 14, queried and set (MS-FSCC 2.4.40).
type FilePositionInformation struct {
	CurrentByteOffset uint64 `smb2:""`
}

// FileFullEaInformation is class 15, queried and set (MS-FSCC 2.4.16): the
// extended attributes, one entry each. MS-SMB2 2.2.13.2.1 gives a CREATE's
// ExtA context the same bytes.
type FileFullEaInformation struct {
	EAs []FullEa `smb2:"max=8388608,align=4,chain=NextEntryOffset"`
}

// ErrEaCount is a list of more extended attributes than its caller takes.
var ErrEaCount = errors.New("smb: more extended attributes than a list may hold")

// A FullEa's fixed fields, their length, and what its step is a multiple of.
const (
	eaNextEntryOffset = 4
	eaFlags           = 1
	eaNameLength      = 1
	eaValueLength     = 2
	eaFixed           = eaNextEntryOffset + eaFlags + eaNameLength + eaValueLength
	eaAlign           = 4
)

// DecodeWithin is DecodeWire with the entries held to limit, refused with
// ErrEaCount before the list is made.
func (x *FileFullEaInformation) DecodeWithin(limit int, b []byte, v uint32) (int, error) {
	if Links(b, eaAlign, eaFixed) > limit {
		return 0, ErrEaCount
	}
	return x.DecodeWire(b, v)
}

// FullEa is MS-FSCC 2.4.16's FILE_FULL_EA_INFORMATION. Its name and value are
// the request's own bytes, copied by whatever keeps them.
type FullEa struct {
	_     uint32 `smb2:"name=NextEntryOffset"`
	Flags uint8
	_     uint8  `smb2:"name=EaNameLength"`
	_     uint16 `smb2:"name=EaValueLength"`
	Name  []byte `smb2:"len=EaNameLength,max=255,nul"`
	Value []byte `smb2:"len=EaValueLength,max=65535"`
}

// FileGetEaInformation is the names a FileFullEaInformation query asks for, in
// the request's input buffer (MS-FSCC 2.4.16.1).
type FileGetEaInformation struct {
	Names []GetEa `smb2:"max=8388608,align=4,chain=NextEntryOffset"`
}

// GetEa is MS-FSCC 2.4.16.1's FILE_GET_EA_INFORMATION, its name the request's
// own bytes.
type GetEa struct {
	_    uint32 `smb2:"name=NextEntryOffset"`
	_    uint8  `smb2:"name=EaNameLength"`
	Name []byte `smb2:"len=EaNameLength,max=255,nul"`
}

// FileModeInformation is class 16, queried and set (MS-FSCC 2.4.31).
type FileModeInformation struct {
	Mode uint32 `smb2:""`
}

// FileAlignmentInformation is class 17 (MS-FSCC 2.4.3).
type FileAlignmentInformation struct {
	AlignmentRequirement uint32 `smb2:""`
}

// FileAllInformation is class 18 (MS-FSCC 2.4.2): the fields of classes 4 to
// 8, 14, 16 and 17 and the file's name (2.4.32), in that order.
type FileAllInformation struct {
	CreationTime         uint64
	LastAccessTime       uint64
	LastWriteTime        uint64
	ChangeTime           uint64
	FileAttributes       uint32
	_                    uint32
	AllocationSize       uint64
	EndOfFile            uint64
	NumberOfLinks        uint32
	DeletePending        uint8
	Directory            uint8
	_                    uint16
	IndexNumber          uint64
	EaSize               uint32
	AccessFlags          uint32
	CurrentByteOffset    uint64
	Mode                 uint32
	AlignmentRequirement uint32
	_                    uint32 `smb2:"name=FileNameLength"`
	FileName             string `smb2:"len=FileNameLength,max=65534,utf16"`
}

// FileAllocationInformation is class 19, set (MS-FSCC 2.4.4).
type FileAllocationInformation struct {
	AllocationSize uint64 `smb2:""`
}

// FileEndOfFileInformation is class 20, set (MS-FSCC 2.4.14).
type FileEndOfFileInformation struct {
	EndOfFile uint64 `smb2:""`
}

// FileStreamInformation is class 22 (MS-FSCC 2.4.49): the file's data streams,
// none and so no bytes for a directory with no named one.
type FileStreamInformation struct {
	Streams []FileStream `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// FileStream is one stream of FileStreamInformation. Its name is
// ":name:$DATA": at most 262 code units, a stream name's 255 and the seven
// around it.
type FileStream struct {
	_                    uint32 `smb2:"name=NextEntryOffset"`
	_                    uint32 `smb2:"name=StreamNameLength"`
	StreamSize           uint64
	StreamAllocationSize uint64
	StreamName           string `smb2:"len=StreamNameLength,max=524,utf16"`
}

// FileCompressionInformation is class 28 (MS-FSCC 2.4.9).
type FileCompressionInformation struct {
	CompressedFileSize   uint64 `smb2:""`
	CompressionFormat    uint16
	CompressionUnitShift uint8
	ChunkShift           uint8
	ClusterShift         uint8
	_                    [3]byte
}

// FileNetworkOpenInformation is class 34 (MS-FSCC 2.4.34).
type FileNetworkOpenInformation struct {
	CreationTime   uint64 `smb2:""`
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	AllocationSize uint64
	EndOfFile      uint64
	FileAttributes uint32
	_              uint32
}

// FileAttributeTagInformation is class 35 (MS-FSCC 2.4.6).
type FileAttributeTagInformation struct {
	FileAttributes uint32 `smb2:""`
	ReparseTag     uint32
}

// FileNormalizedNameInformation is class 48 (MS-FSCC 2.4.35).
type FileNormalizedNameInformation struct {
	_        uint32 `smb2:"name=FileNameLength"`
	FileName string `smb2:"len=FileNameLength,max=65534,utf16"`
}

// FileIDInformation is class 59 (MS-FSCC 2.4.26).
type FileIDInformation struct {
	VolumeSerialNumber uint64 `smb2:""`
	FileID             [16]byte
}

// FileDispositionInformationEx is class 64, set (MS-FSCC 2.4.12).
type FileDispositionInformationEx struct {
	Flags uint32 `smb2:""`
}

// FileFsVolumeInformation is file system class 1 (MS-FSCC 2.5.9). Its label,
// the share's name, is held to a file name's 255 code units.
type FileFsVolumeInformation struct {
	VolumeCreationTime uint64
	VolumeSerialNumber uint32
	_                  uint32 `smb2:"name=VolumeLabelLength"`
	SupportsObjects    uint8
	_                  uint8
	VolumeLabel        string `smb2:"len=VolumeLabelLength,max=510,utf16"`
}

// FileFsSizeInformation is file system class 3 (MS-FSCC 2.5.8).
type FileFsSizeInformation struct {
	TotalAllocationUnits     uint64 `smb2:""`
	AvailableAllocationUnits uint64
	SectorsPerAllocationUnit uint32
	BytesPerSector           uint32
}

// FileFsDeviceInformation is file system class 4 (MS-FSCC 2.5.10).
type FileFsDeviceInformation struct {
	DeviceType      uint32 `smb2:""`
	Characteristics uint32
}

// FileFsAttributeInformation is file system class 5 (MS-FSCC 2.5.1).
type FileFsAttributeInformation struct {
	FileSystemAttributes       uint32
	MaximumComponentNameLength uint32
	_                          uint32 `smb2:"name=FileSystemNameLength"`
	FileSystemName             string `smb2:"len=FileSystemNameLength,max=510,utf16"`
}

// FileFsFullSizeInformation is file system class 7 (MS-FSCC 2.5.4).
type FileFsFullSizeInformation struct {
	TotalAllocationUnits           uint64 `smb2:""`
	CallerAvailableAllocationUnits uint64
	ActualAvailableAllocationUnits uint64
	SectorsPerAllocationUnit       uint32
	BytesPerSector                 uint32
}

// FileFsObjectIDInformation is file system class 8 (MS-FSCC 2.5.6), whose
// ExtendedInfo is 48 zero bytes where none was written, as here none can be.
type FileFsObjectIDInformation struct {
	ObjectID [16]byte `smb2:""`
	_        [48]byte
}

// FileFsSectorSizeInformation is file system class 11 (MS-FSCC 2.5.7).
type FileFsSectorSizeInformation struct {
	LogicalBytesPerSector                                 uint32 `smb2:""`
	PhysicalBytesPerSectorForAtomicity                    uint32
	PhysicalBytesPerSectorForPerformance                  uint32
	FileSystemEffectivePhysicalBytesPerSectorForAtomicity uint32
	Flags                                                 uint32
	ByteOffsetForSectorAlignment                          uint32
	ByteOffsetForPartitionAlignment                       uint32
}
