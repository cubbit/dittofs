package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// writeRequest is a WRITE's arguments. A row takes this type and never
// writeMessage, whose own DecodeWire accepts what this one refuses.
type writeRequest struct {
	writeMessage
}

// maxDataOffset is the furthest a WRITE's data may start from its header
// (MS-SMB2 3.3.5.13).
const maxDataOffset = 0x100

// DecodeWire decodes the message, whose data it leaves where the client's bytes
// lie.
func (x *writeRequest) DecodeWire(b []byte, v uint32) (int, error) {
	n, err := x.writeMessage.DecodeWire(b, v)
	if err != nil {
		return n, err
	}
	var p writePlace
	if _, err := p.DecodeWire(b, v); err != nil {
		return n, err
	}
	// The codec holds only data to its message, and an empty WRITE has none.
	if p.DataOffset > maxDataOffset || int(p.DataOffset) > wire.HeaderLen+len(b) {
		return n, errDataOffset
	}
	return n, checkChannel(x.Channel, v)
}

var errDataOffset = errors.New("smb: a WRITE whose data starts past 256 bytes or its message")

// writeMessage is MS-SMB2 2.2.21's WRITE request.
type writeMessage struct {
	_                uint16 `smb2:"size=49,empty"`
	_                uint16 `smb2:"name=DataOffset"`
	_                uint32 `smb2:"name=Length"`
	Offset           uint64
	FileIDPersistent uint64
	FileIDVolatile   uint64
	Channel          uint32
	_                uint32 // RemainingBytes
	_                uint16 // WriteChannelInfoOffset
	_                uint16 // WriteChannelInfoLength
	Flags            uint32
	Data             []byte `smb2:"offset=DataOffset,len=Length,max=8388608"`
}

// writePlace is the start of a writeMessage, for the DataOffset its own codec
// reads and does not keep.
type writePlace struct {
	_          uint16 // StructureSize
	DataOffset uint16 `smb2:""`
}

// writeResponse is MS-SMB2 2.2.22's WRITE response.
type writeResponse struct {
	_     uint16 `smb2:"size=17,empty"`
	_     uint16 // Reserved
	Count uint32
	_     uint32 // Remaining
	_     uint16 // WriteChannelInfoOffset
	_     uint16 // WriteChannelInfoLength
}

// flagWriteThrough is SMB2_WRITEFLAG_WRITE_THROUGH, a WRITE answered once its
// data is stable. A server may ignore the other flag, an unbuffered write.
const flagWriteThrough = 0x00000001

// writeRole is what a WRITE does to state the service waits on. One through an open
// whose lease or oplock is being broken is its client writing back what it cached,
// which the break waits for, so it runs in a drain (RFC 22 §16.5).
func writeRole(r *core.Request, a *writeRequest) core.Role {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	if err != nil || !s.Breaking(o) {
		return core.RoleNone
	}
	return core.RoleFlush
}

// write answers WRITE: one Write of the client's own bytes, never copied, stable
// before the reply where the request or its open asks it (MS-SMB2 3.3.5.13, RFC
// 22 §9.4). The service adds what the share or a persistent open asks.
func (h *Handlers) write(ctx context.Context, r *core.Request, a writeRequest) (writeResponse, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	n := uint32(len(a.Data)) //nolint:gosec // its tag's max is 8 MiB
	if !s.Pays(uint64(n)) {
		return writeResponse{}, fmt.Errorf("%w: a WRITE of %d bytes, past its CreditCharge", core.ErrDecode, n)
	}
	if err != nil {
		return writeResponse{}, err
	}
	off, err := fileOffset(a.Offset, n)
	if err != nil {
		return writeResponse{}, err
	}
	stability := vfs.Unstable
	if o.WriteThrough || a.Flags&flagWriteThrough != 0 {
		stability = vfs.FileSync
	}
	w, err := h.VFS.Write(ctx, r.Call, o.Ref, off, a.Data, stability)
	if err != nil {
		return writeResponse{}, afterCall(s, o, err)
	}
	return writeResponse{Count: uint32(w.N)}, nil //nolint:gosec // no more than were sent
}
