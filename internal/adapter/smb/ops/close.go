package ops

// closeRequest is MS-SMB2 2.2.15's CLOSE request.
type closeRequest struct {
	_                uint16 `smb2:"size=24"`
	Flags            uint16
	_                uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
}

// closeResponse is MS-SMB2 2.2.16's CLOSE response, whose attributes mean
// something only when its Flags carry the request's.
type closeResponse struct {
	_              uint16 `smb2:"size=60"`
	Flags          uint16
	_              uint32
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	AllocationSize uint64
	EndOfFile      uint64
	FileAttributes uint32
}
