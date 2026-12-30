package ops

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readRequest is a READ's arguments: its message, and the Length it was sent
// with, which readBound leaves where it lowers the message's.
type readRequest struct {
	readMessage
	Sent uint32
}

// DecodeWire decodes the message and keeps its Length.
func (x *readRequest) DecodeWire(b []byte, v uint32) (int, error) {
	n, err := x.readMessage.DecodeWire(b, v)
	if err != nil {
		return n, err
	}
	x.Sent = x.Length
	return n, checkChannel(x.Channel, v)
}

// readMessage is MS-SMB2 2.2.19's READ request, whose Buffer a client sends one
// byte of with no channel information in it. Its Flags ask for an unbuffered or
// a compressed read, which a server may leave unanswered on a file.
type readMessage struct {
	_                uint16 `smb2:"size=49"`
	_                uint8  // Padding
	Flags            uint8
	Length           uint32
	Offset           uint64
	FileIDPersistent uint64
	FileIDVolatile   uint64
	MinimumCount     uint32
	Channel          uint32
	_                uint32 // RemainingBytes
	_                uint16 // ReadChannelInfoOffset
	_                uint16 // ReadChannelInfoLength
	_                uint8  // Buffer
}

// flagReadUnbuffered is SMB2_READFLAG_READ_UNBUFFERED, which 3.0.2 brought.
const flagReadUnbuffered = 0x01

// readResponse is MS-SMB2 2.2.20's READ response, its data lent to the reply.
type readResponse struct {
	_    uint16         `smb2:"size=17"`
	_    uint8          `smb2:"name=DataOffset"`
	_    uint8          // Reserved
	_    uint32         `smb2:"name=DataLength"`
	_    uint32         // DataRemaining
	_    uint32         // Flags
	Data *resources.Buf `smb2:"offset=DataOffset,len=DataLength,max=8388608"`
}

// Release drops the handler's reference to the data's buffer, which core calls
// once the request has its final answer.
func (x *readResponse) Release() {
	if x.Data != nil {
		x.Data.Release()
	}
}

// readFixed is the length of a readResponse before its data, of which it
// carries a byte at least.
const readFixed = 16

// errEndOfFile is a READ that ends at the file's end short of what its client
// takes for a success, or one whose MinimumCount is above its Length, which no
// read reaches wherever in the file it is.
var errEndOfFile = errors.New("smb: a read past the end of the file")

// checkChannel refuses a READ or a WRITE at dialect v whose data travels by
// RDMA, on a connection that has none (MS-SMB2 3.3.5.12, 3.3.5.13). Before 3.0
// its Channel is reserved.
func checkChannel(channel, v uint32) error {
	if v >= wire.Dialect300 && channel != 0 {
		return fmt.Errorf("smb: data on the RDMA channel %d", channel)
	}
	return nil
}

// fileOffset is the offset of a READ or a WRITE of n bytes as the service takes
// it, refused where the last byte is past the largest offset of a file.
func fileOffset(offset uint64, n uint32) (int64, error) {
	if offset > math.MaxInt64 || uint64(n) > math.MaxInt64-offset {
		return 0, fmt.Errorf("%w: %d bytes at offset %d, past the largest file", core.ErrDecode, n, offset)
	}
	return int64(offset), nil
}

// readBound is READ's Bound: it lowers the Length to what room holds beside the
// reply's other bytes, a byte at least, and answers the reply's size at it. For a
// session with no key a pipe's reply has the small buffer's room at most. A
// Length the handler refuses is left, and reserves a reply of no data.
func readBound(r *core.Request, a *readRequest, room int) (int, bool) {
	if a.Length > maxTransfer {
		return readFixed + 1, true
	}
	if s := r.State.(*protocol.State); s.Tree.Pipe && s.Session.Kind != protocol.SessionAuthenticated {
		room = min(room, protocol.KeylessReply)
	}
	n := min(int(a.Length), max(room-readFixed, 1))
	a.Length = uint32(n) //nolint:gosec // no more than it was
	return readFixed + max(n, 1), true
}

// readAnswer is a READ's reply: its response, or, for one that parked and ended
// without data, nothing beside the status it ended with.
type readAnswer struct {
	readResponse
}

// EncodeWire appends the response, unless x parked and ended with no answer: only
// then does it hold a buffer whose bytes are nil.
func (x *readAnswer) EncodeWire(v uint32, out *resources.Buf) error {
	if x == nil || x.Data != nil && x.Data.B == nil {
		return nil
	}
	return x.readResponse.EncodeWire(v, out)
}

// read answers READ: one Read of the open, into a buffer of the read pool which
// the reply lends its client (MS-SMB2 3.3.5.12).
func (h *Handlers) read(ctx context.Context, r *core.Request, a readRequest) (readAnswer, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	if a.Sent > maxTransfer || !s.Pays(uint64(a.Sent)) {
		return readAnswer{}, fmt.Errorf("%w: a READ of %d bytes, past MaxReadSize or its CreditCharge", core.ErrDecode, a.Sent)
	}
	if err != nil {
		return readAnswer{}, err
	}
	if o.Pipe != nil {
		return readPipe(r, o.Pipe, &a)
	}
	off, err := fileOffset(a.Offset, a.Sent)
	if err != nil {
		return readAnswer{}, err
	}
	buf := protocol.ReadBuffer(h.Reads, int(a.Length))
	rd, err := h.VFS.Read(ctx, r.Call, o.Ref, off, buf.B)
	if err = a.refused(off, rd, err); err != nil {
		buf.Release()
		return readAnswer{}, afterCall(s, o, err)
	}
	return readAnswer{readResponse{Data: protocol.Lend(buf, rd.N)}}, nil
}

// refused is why the READ of off that the service answered rd and failed is no
// success, nil where rd's bytes are its answer. Fewer bytes than MinimumCount
// are none, and neither is no byte where one was asked. A Read that failed
// after enough bytes is a short read of them.
//
// A successful Read falls short at the file's end, or because readBound lowered
// the Length: the client is told the end of the file where the whole of what it
// asked would have fallen short too, and otherwise that the server had no room.
func (a *readRequest) refused(off int64, rd vfs.ReadResult, failed error) error {
	short, err := translate.ShortRead(rd, failed)
	if err != nil {
		return err
	}
	asked, least := int64(a.Sent), int64(a.MinimumCount)
	switch {
	case int64(short.N) >= least && (short.N > 0 || asked == 0):
		return nil
	case failed != nil:
		return failed
	case rd.EOF, least > asked, least > rd.File.Size-off:
		return errEndOfFile
	}
	return &vfs.Delay{Cause: vfs.DelayResources}
}
