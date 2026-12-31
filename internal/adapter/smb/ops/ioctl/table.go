// Package ioctl is SMB's file-system control codes, a file for each: what an
// IOCTL runs by its CtlCode (RFC 20 §2.5, RFC 22 §10).
package ioctl

import (
	"context"
	"maps"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what the control codes' handlers share.
type Handlers struct {
	VFS vfs.Service
	// Installation is the installation's ID, which the server answers as its
	// GUID.
	Installation [16]byte
	// Pipe reports whether IPC$ serves a pipe of that name.
	Pipe func(name string) bool
}

// Call is an IOCTL as its control code's handler reads it.
type Call struct {
	Open  protocol.Open // the open it names, zero for a code that names none
	Input []byte        // the code's own request, a slice of the record
	Room  uint32        // the most bytes of answer it may have, its MaxOutputResponse or what its session is held to: what a longer one is answered is the code's own rule
}

// Names is what the FileId of a control code's request has to name.
type Names uint8

const (
	// Nothing is a FileId of all ones: the code is about no open.
	Nothing Names = iota + 1
	// File is an open of a file or a directory, and never of a named pipe.
	File
	// Any is an open, a named pipe's too.
	Any
	// Pipe is an open of a named pipe, and never of a file.
	Pipe
)

// Row is one control code: what it names, the most bytes it answers, and its
// handler, which reads and answers bytes its own codec lays out. A handler that
// answers bytes beside an error has them sent under the error's status, in
// place of the error response.
type Row struct {
	Names  Names
	Output int
	Source bool // its input names a second open, so an open the service no longer has may be either
	Small  bool // a session with no key is answered no more than the small reply buffer holds
	Run    func(ctx context.Context, r *core.Request, c Call) ([]byte, error)
}

// Table is the control codes with a row, by number (MS-SMB2 2.2.31, MS-FSCC
// 2.3), the refused ones among them. IOCTL answers any other as Refused does.
func Table(h *Handlers) map[uint32]Row {
	t := map[uint32]Row{
		0x00140204: {Names: Nothing, Output: validateLen, Run: h.validate}, // FSCTL_VALIDATE_NEGOTIATE_INFO
		0x00140078: {Names: File, Output: resumeKeyLen, Run: h.resumeKey},  // FSCTL_SRV_REQUEST_RESUME_KEY
		0x000900A8: {Names: File, Output: reparseLen, Run: h.getReparse},   // FSCTL_GET_REPARSE_POINT
		// decision: a copy onto a named pipe is answered the limits and not
		// refused as a file's control code is, so these take one. MS-SMB2
		// 3.3.5.15.6 has it so. Overturned if a client keeps to them on files.
		0x001440F2: {Names: Any, Output: copyReplyLen, Source: true, Run: h.copyWith(vfs.ReadData)}, // FSCTL_SRV_COPYCHUNK
		0x001480F2: {Names: Any, Output: copyReplyLen, Source: true, Run: h.copyWith(0)},            // FSCTL_SRV_COPYCHUNK_WRITE
		0x00098344: {Names: File, Source: true, Run: h.clone},                                       // FSCTL_DUPLICATE_EXTENTS_TO_FILE
		0x000983E8: {Names: File, Source: true, Run: h.cloneEx},                                     // FSCTL_DUPLICATE_EXTENTS_TO_FILE_EX
		0x000980C8: {Names: File, Run: h.zeroData},                                                  // FSCTL_SET_ZERO_DATA
		0x000940CF: {Names: File, Output: maxRanges * allocatedRangeLen, Run: h.allocatedRanges},    // FSCTL_QUERY_ALLOCATED_RANGES
		0x000900C4: {Names: File, Run: h.setSparse},                                                 // FSCTL_SET_SPARSE
		0x0009009C: {Names: File, Output: objectIDLen, Run: h.objectID},                             // FSCTL_GET_OBJECT_ID
		0x000900C0: {Names: File, Output: objectIDLen, Run: h.objectID},                             // FSCTL_CREATE_OR_GET_OBJECT_ID
		0x00144064: {Names: File, Output: snapshotListLen, Run: h.snapshots},                        // FSCTL_SRV_ENUMERATE_SNAPSHOTS
		0x00110018: {Names: Nothing, Run: h.pipeWait},                                               // FSCTL_PIPE_WAIT
		0x0011C017: {Names: Pipe, Output: maxTransceive, Small: true, Run: transceive},              // FSCTL_PIPE_TRANSCEIVE
		0x0011400C: {Names: Pipe, Output: maxTransceive, Small: true, Run: peek},                    // FSCTL_PIPE_PEEK
	}
	maps.Copy(t, refused)
	return t
}
