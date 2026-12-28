package ioctl

import "errors"

// The answers a control code returns beside its reply that MS-SMB2 3.3.4.4
// does not count as failures. IOCTL's rows name the command and not the code,
// so each is returned by its own codes alone, and a plain failure of the same
// status, as a copy that does not decode, is never one of them.
var (
	// ErrPipeCut is a named pipe's message cut to the client's buffer
	// (FSCTL_PIPE_TRANSCEIVE, FSCTL_PIPE_PEEK).
	ErrPipeCut = errors.New("smb: a pipe's message is cut to the client's buffer")
	// ErrReparseCut is a reparse point's data cut to it
	// (FSCTL_GET_REPARSE_POINT).
	ErrReparseCut = errors.New("smb: a reparse point's data is cut to the client's buffer")
	// ErrCopyLimits is a copy past the server's limits, which its answer
	// states (FSCTL_SRV_COPYCHUNK, FSCTL_SRV_COPYCHUNK_WRITE).
	ErrCopyLimits = errors.New("smb: a copy past the server's limits")
)
