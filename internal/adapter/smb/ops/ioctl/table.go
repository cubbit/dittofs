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
}

// Call is an IOCTL as its control code's handler reads it.
type Call struct {
	Open  protocol.Open // the open it names, zero for a code that names none
	Input []byte        // the code's own request, a slice of the record
	Room  uint32        // the most bytes of answer the client takes, its MaxOutputResponse: what a longer one is answered is the code's own rule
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
)

// Row is one control code: what it names, the most bytes it answers, and its
// handler, which reads and answers bytes its own codec lays out. A handler that
// answers bytes beside an error has them sent under the error's status, in
// place of the error response.
type Row struct {
	Names  Names
	Output int
	Source bool // its input names a second open, so an open the service no longer has may be either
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
	}
	maps.Copy(t, refused)
	return t
}
