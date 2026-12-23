package smbharness_test

//go:generate go run ../../smb/wire/gen -o codec_gen_test.go codec_types_test.go

// The structs the rows under test decode and answer, each MS-SMB2 2.2's
// layout field by field. A field no row reads or sets is blank.

// createRequest is MS-SMB2 2.2.13's CREATE request, its contexts not read:
// the captured ones carry none.
type createRequest struct {
	_             uint16 `smb2:"size=57"`
	_             uint8  // SecurityFlags
	_             uint8  // RequestedOplockLevel
	_             uint32 // ImpersonationLevel
	_             uint64 // SmbCreateFlags
	_             uint64 // Reserved
	DesiredAccess uint32
	_             uint32 // FileAttributes
	_             uint32 // ShareAccess
	_             uint32 // CreateDisposition
	_             uint32 // CreateOptions
	_             uint16 `smb2:"name=NameOffset"`
	_             uint16 `smb2:"name=NameLength"`
	_             uint32 // CreateContextsOffset
	_             uint32 // CreateContextsLength
	Name          string `smb2:"offset=NameOffset,len=NameLength,max=1024,utf16"`
}

// createResponse is MS-SMB2 2.2.14's CREATE response, with no context.
type createResponse struct {
	_              uint16 `smb2:"size=89,empty"`
	_              uint8  // OplockLevel
	_              uint8  // Flags
	CreateAction   uint32
	_              uint64 // CreationTime
	_              uint64 // LastAccessTime
	_              uint64 // LastWriteTime
	_              uint64 // ChangeTime
	_              uint64 // AllocationSize
	EndofFile      uint64
	FileAttributes uint32
	_              uint32 // Reserved2
	FileID         [16]byte
	_              uint32 // CreateContextsOffset
	_              uint32 // CreateContextsLength
}

// writeRequest is MS-SMB2 2.2.21's WRITE request.
type writeRequest struct {
	_      uint16 `smb2:"size=49,empty"`
	_      uint16 `smb2:"name=DataOffset"`
	_      uint32 `smb2:"name=Length"`
	Offset uint64
	_      [16]byte // FileId
	_      uint32   // Channel
	_      uint32   // RemainingBytes
	_      uint16   // WriteChannelInfoOffset
	_      uint16   // WriteChannelInfoLength
	_      uint32   // Flags
	Data   []byte   `smb2:"offset=DataOffset,len=Length,max=65536"`
}

// writeResponse is MS-SMB2 2.2.22's WRITE response.
type writeResponse struct {
	_     uint16 `smb2:"size=17,empty"`
	_     uint16 // Reserved
	Count uint32
	_     uint32 // Remaining
	_     uint16 // WriteChannelInfoOffset
	_     uint16 // WriteChannelInfoLength
}

// lockRequest is MS-SMB2 2.2.26's LOCK request of one element.
type lockRequest struct {
	_     uint16   `smb2:"size=48"`
	_     uint16   // LockCount
	_     uint32   // LockSequence
	_     [16]byte // FileId
	_     uint64   // Offset
	_     uint64   // Length
	Flags uint32
	_     uint32 // Reserved
}

// empty is the body that holds its size alone, TREE_DISCONNECT's request
// (MS-SMB2 2.2.11) and the LOCK response (2.2.27) among others.
type empty struct {
	_ uint16 `smb2:"size=4"`
	_ uint16 // Reserved
}
