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
	// Installation is the installation's ID, which the server answers as its
	// GUID.
	Installation [16]byte
	VFS          vfs.Service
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
// handler, which reads and answers bytes its own codec lays out. An answer beside
// an error is sent with the error's status, one the header codec leaves its body.
type Row struct {
	Names  Names
	Output int
	Run    func(ctx context.Context, r *core.Request, c Call) ([]byte, error)
}

// Table is the control codes with a row, by number (MS-SMB2 2.2.31, MS-FSCC
// 2.3), the refused ones among them. IOCTL answers any other as Refused does.
func Table(h *Handlers) map[uint32]Row {
	t := map[uint32]Row{
		0x00140204: {Nothing, validateLen, h.validate}, // FSCTL_VALIDATE_NEGOTIATE_INFO
		0x000900A8: {File, reparseLen, h.getReparse},   // FSCTL_GET_REPARSE_POINT
	}
	maps.Copy(t, refused)
	return t
}
