package ioctl

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// pipeWaitRequest is MS-FSCC 2.3.49's FSCTL_PIPE_WAIT request.
type pipeWaitRequest struct {
	Timeout          uint64
	_                uint32 `smb2:"name=NameLength"`
	TimeoutSpecified uint8
	_                uint8
	Name             string `smb2:"len=NameLength,max=65534,utf16"`
}

// peekHead is MS-FSCC 2.3.46's FSCTL_PIPE_PEEK reply before its data.
type peekHead struct {
	State     uint32 `smb2:""` // NamedPipeState
	Available uint32 // ReadDataAvailable
	Messages  uint32 // NumberOfMessages
	Length    uint32 // MessageLength
}

const (
	peekHeadLen = 16
	// pipeConnected is FILE_PIPE_CONNECTED_STATE.
	pipeConnected = 0x00000003
	// maxTransceive is the most a transceive or a peek answers, which is the most
	// a pipe holds unread and a peek's head.
	maxTransceive = 1<<20 + peekHeadLen
)

// pipeWait answers FSCTL_PIPE_WAIT (MS-SMB2 3.3.5.15.10): every pipe served is
// always free to be opened, so it never waits, and any other name, a malformed
// one included, is not found. On a share of files it is ErrNotPipes, as Samba
// answers it, where MS-SMB2 says nothing.
func (h *Handlers) pipeWait(_ context.Context, r *core.Request, c Call) ([]byte, error) {
	if !r.State.(*protocol.State).Tree.Pipe {
		return nil, ErrNotPipes
	}
	var a pipeWaitRequest
	if _, err := a.DecodeWire(c.Input, r.Version); err != nil {
		return nil, fmt.Errorf("%w: a pipe wait's name: %v", vfs.ErrNotFound, err)
	}
	if !h.Pipe(a.Name) {
		return nil, fmt.Errorf("%w: a wait for a named pipe that is not served", vfs.ErrNotFound)
	}
	return nil, nil
}

// transceive answers FSCTL_PIPE_TRANSCEIVE (MS-SMB2 3.3.5.15.3): it writes its
// input to the pipe and answers what it has of the reply, cut to the client's
// room, the rest staying for the next READ.
func transceive(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	out, left, err := c.Open.Pipe.Transceive(ctx, r.Call, c.Input, int(min(c.Room, maxTransceive)))
	if err == nil && left > 0 {
		err = ErrPipeCut
	}
	return out, err
}

// peek answers FSCTL_PIPE_PEEK (MS-SMB2 3.3.5.15.4): how many bytes the pipe
// holds, and as many of them as the client has room for, which stay. It counts no
// message, since the pipe is a stream of bytes.
//
// decision: a client with no room at all is answered a success with no byte, not
// even the head, whatever the pipe holds: MS-SMB2 3.3.5.15.4 allows it, as a read
// of no byte that succeeds. MS-FSCC 2.3.46 has every reply start with the head,
// so room for a part of it is refused. Overturned by a client that reads the
// status of the first as whether bytes wait.
func peek(_ context.Context, r *core.Request, c Call) ([]byte, error) {
	if c.Room == 0 {
		_, _, err := c.Open.Pipe.Peek(nil)
		return nil, err
	}
	if c.Room < peekHeadLen {
		return nil, TooSmall(peekHeadLen)
	}
	_, held, err := c.Open.Pipe.Peek(nil)
	if err != nil {
		return nil, err
	}
	data := make([]byte, min(int(c.Room)-peekHeadLen, held))
	n, left, err := c.Open.Pipe.Peek(data)
	if err != nil {
		return nil, err
	}
	var out resources.Buf
	if err := (&peekHead{State: pipeConnected, Available: uint32(n + left)}).EncodeWire(r.Version, &out); err != nil { //nolint:gosec // at most a pipe's bound
		return nil, err
	}
	if left > 0 {
		err = ErrPipeCut
	}
	return append(out.B, data[:n]...), err
}
