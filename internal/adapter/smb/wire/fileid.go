package wire

// FileID is an SMB2 FileId: its persistent half, which names the service's
// open, and its volatile half, which keys the session's table of opens
// (MS-SMB2 2.2.14.1, RFC 20 §2.2). A command's struct carries the two halves
// as two fields, since the codec takes a struct field only as a union's arm,
// and its handler joins them here.
type FileID struct {
	Persistent uint64
	Volatile   uint64
}

// AllOnes reports whether id is the FileId of a request that names no open of
// its own (MS-SMB2 3.2.4.1.4, 3.3.5.15).
func (id FileID) AllOnes() bool {
	return id == FileID{Persistent: 1<<64 - 1, Volatile: 1<<64 - 1}
}
