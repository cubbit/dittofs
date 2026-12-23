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
