package ioctl

import (
	"errors"
	"fmt"
)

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

// The failures a control code answers of its own.
var (
	// ErrRangesCut is a query of allocated ranges with more of them than its
	// answer holds. It is a failure for all its answer carries the ranges that
	// fit (RFC 22 §16.5).
	ErrRangesCut = errors.New("smb: more allocated ranges than the answer holds")
	// ErrNotReparsePoint is a reparse point asked of a file that is none.
	ErrNotReparsePoint = errors.New("smb: the file is no reparse point")
	// ErrNoSource is a clone whose source FileId names no open of the session.
	ErrNoSource = errors.New("smb: a source FileId that names no open")
	// ErrNotPipes is a pipe wait on a share that has no named pipes.
	ErrNotPipes = errors.New("smb: a control code of IPC$ on another share")
	// ErrBufferTooSmall is every TooSmall.
	ErrBufferTooSmall = errors.New("smb: the client's buffer is too small for the answer's fixed part")
)

// TooSmall is an answer whose fixed part, of that many bytes, the client has no
// room for, which it is told (MS-SMB2 2.2.2.2).
type TooSmall uint32

func (n TooSmall) Error() string { return fmt.Sprintf("%v, %d bytes", ErrBufferTooSmall, uint32(n)) }

// Is reports whether target is ErrBufferTooSmall.
func (TooSmall) Is(target error) bool { return target == ErrBufferTooSmall }
