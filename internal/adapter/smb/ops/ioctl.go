package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// ioctlRequest is MS-SMB2 2.2.31's IOCTL request. Its FileId is Persistent and
// Volatile. OutputOffset and OutputCount place no bytes of a request, and only
// the count is read, for the credits it costs.
type ioctlRequest struct {
	_                 uint16 `smb2:"size=57,empty"`
	_                 uint16
	CtlCode           uint32
	Persistent        uint64
	Volatile          uint64
	_                 uint32 `smb2:"name=InputOffset"`
	_                 uint32 `smb2:"name=InputCount"`
	MaxInputResponse  uint32
	OutputOffset      uint32
	OutputCount       uint32
	MaxOutputResponse uint32
	Flags             uint32
	_                 uint32
	Input             []byte `smb2:"offset=InputOffset,len=InputCount,max=8388608,align=8"`
}

// ioctlResponse is MS-SMB2 2.2.32's IOCTL response. No control code sends its
// input back, so InputCount is always 0, and InputOffset is where the input
// would be.
//
// ponytail: it has no field for an input returned, as a pass-through control
// code's answer carries. Give it one, laid out before Output, with the first
// code that returns it.
type ioctlResponse struct {
	_           uint16 `smb2:"size=49,empty"`
	_           uint16
	CtlCode     uint32
	Persistent  uint64
	Volatile    uint64
	InputOffset uint32
	_           uint32 // InputCount
	_           uint32 `smb2:"name=OutputOffset"`
	_           uint32 `smb2:"name=OutputCount"`
	_           uint32 // Flags
	_           uint32
	Output      []byte `smb2:"offset=OutputOffset,len=OutputCount,max=8388608,align=8"`
}

// ioctlLen is the length of an ioctlResponse before its output, which
// therefore begins at a multiple of 8 from the header.
const ioctlLen = 48

// flagFSCTL is SMB2_0_IOCTL_IS_FSCTL, the one Flags an IOCTL is served with.
const flagFSCTL = 0x00000001

// ioctlAnswer is what an IOCTL is answered: its response, or how much room the
// one the client gave is short of, which its status goes out with.
type ioctlAnswer struct {
	ioctlResponse
	Need wire.TooSmall
}

// EncodeWire appends the one x holds.
func (x *ioctlAnswer) EncodeWire(v uint32, out *resources.Buf) error {
	switch {
	case x == nil:
		return nil
	case x.Need != 0:
		x.Need.EncodeError(v, out)
		return nil
	}
	return x.ioctlResponse.EncodeWire(v, out)
}

// IsZero reports whether x holds neither.
func (x *ioctlAnswer) IsZero() bool { return x.Need == 0 && x.ioctlResponse.IsZero() }

// ioctls is IOCTL's row: the control codes it runs, by number.
type ioctls map[uint32]ioctl.Row

// run hands an IOCTL to its control code, once the checks MS-SMB2 3.3.5.15 has
// of every code pass, in its order: Flags, the FileId, the sizes, the credits. The
// FileId is looked up before Flags is judged, for the chain's file alone (openOf).
// An input that does not lie in the message, or is past 8 MiB, never decodes.
// A control code's own checks come after them, one of which closes the
// connection (RFC 22 §10).
//
// decision: a file's control code on a named pipe is STATUS_NOT_SUPPORTED,
// refused here so that none reaches the service with a pipe's open, which has
// no file, and so is a pipe's on a file. Overturned for a code MS-SMB2 answers
// otherwise there, whose row says Any and whose handler looks.
func (t ioctls) run(ctx context.Context, r *core.Request, a ioctlRequest) (ioctlAnswer, error) {
	code, ok := t[a.CtlCode]
	if !ok {
		code = ioctl.Refused
	}
	s := r.State.(*protocol.State)
	open, err := openNamed(s, code.Names, wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if a.Flags != flagFSCTL {
		return ioctlAnswer{}, fmt.Errorf("%w: an IOCTL of flags %#x", core.ErrNotSupported, a.Flags)
	}
	if err != nil {
		return ioctlAnswer{}, fmt.Errorf("control code %#x: %w", a.CtlCode, err)
	}
	if max(a.MaxInputResponse, a.MaxOutputResponse) > maxTransfer {
		return ioctlAnswer{}, fmt.Errorf("%w: an IOCTL that asks more than MaxTransactSize", core.ErrDecode)
	}
	sent, asked := uint64(len(a.Input))+uint64(a.OutputCount), uint64(a.MaxInputResponse)+uint64(a.MaxOutputResponse)
	if !s.Pays(max(sent, asked)) {
		return ioctlAnswer{}, fmt.Errorf("%w: an IOCTL whose CreditCharge does not cover it", core.ErrDecode)
	}
	if code.Names == ioctl.File && s.Tree.Pipe || code.Names == ioctl.Pipe && open.Pipe == nil {
		return ioctlAnswer{}, fmt.Errorf("%w: control code %#x on an open of another kind", core.ErrNotSupported, a.CtlCode)
	}
	out, err := code.Run(ctx, r, ioctl.Call{Open: open, Input: a.Input, Room: t.room(s, &a)})
	if err != nil {
		if !code.Source {
			err = afterCall(s, open, err)
		}
		err = fmt.Errorf("control code %#x: %w", a.CtlCode, err)
		small, short := errors.AsType[ioctl.TooSmall](err)
		if s.OwnBody = short || out != nil; out == nil {
			return ioctlAnswer{Need: wire.TooSmall(small)}, err
		}
	}
	return ioctlAnswer{ioctlResponse: ioctlResponse{
		CtlCode:     a.CtlCode,
		Persistent:  a.Persistent,
		Volatile:    a.Volatile,
		InputOffset: wire.HeaderLen + ioctlLen,
		Output:      out,
	}}, err
}

// openNamed is the open id names, as n has it: none, from an id of all ones alone,
// or one of the request's tree.
func openNamed(s *protocol.State, n ioctl.Names, id wire.FileID) (protocol.Open, error) {
	if n != ioctl.Nothing {
		return openOf(s, id)
	}
	if !id.AllOnes() {
		_, _ = openOf(s, id) // the chain's file all the same
		return protocol.Open{}, fmt.Errorf("%w: it is about no open and names one", core.ErrDecode)
	}
	return protocol.Open{}, nil
}

// bound is the most an IOCTL's reply takes: what its control code answers, up
// to the room it has.
func (t ioctls) bound(r *core.Request, a *ioctlRequest, _ int) (int, bool) {
	return ioctlLen + int(min(int64(t[a.CtlCode].Output), int64(t.room(r.State.(*protocol.State), a)))), true
}

// room is the most bytes a's control code may answer the session of s: what the
// client takes, and to a session with no key, where the code is Small, no more
// than the small reply buffer holds.
//
// decision: a transceive or a peek of a null or guest session is answered in parts,
// as its READ is, however much its client takes. Overturned by a client that does
// not read the rest after STATUS_BUFFER_OVERFLOW.
func (t ioctls) room(s *protocol.State, a *ioctlRequest) uint32 {
	if !t[a.CtlCode].Small || s.Session.Kind == protocol.SessionAuthenticated {
		return a.MaxOutputResponse
	}
	return min(a.MaxOutputResponse, protocol.KeylessReply-ioctlLen)
}
