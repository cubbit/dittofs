// Package ioctl is SMB's file-system control codes, a file for each: what an
// IOCTL runs by its CtlCode (RFC 20 §2.5, RFC 22 §10).
package ioctl

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Handlers is what the control codes' handlers share.
type Handlers struct {
	// Installation is the installation's ID, which the server answers as its
	// GUID.
	Installation [16]byte
}

// Call is an IOCTL as its control code's handler reads it.
type Call struct {
	File  wire.FileID // the open it names, all ones from a code that names none
	Input []byte      // the code's own request, a slice of the record
	Room  uint32      // the most bytes of answer the client takes, its MaxOutputResponse: what a longer one is answered is the code's own rule
}

// Row is one control code: its handler, which reads and answers bytes its own
// codec lays out, and the most bytes it answers.
type Row struct {
	Output int
	Run    func(ctx context.Context, r *core.Request, c Call) ([]byte, error)
}

// Table is the control codes served, by number (MS-SMB2 2.2.31). IOCTL answers
// any other STATUS_NOT_SUPPORTED.
func Table(h *Handlers) map[uint32]Row {
	return map[uint32]Row{
		0x00140204: {validateLen, h.validate}, // FSCTL_VALIDATE_NEGOTIATE_INFO
	}
}
