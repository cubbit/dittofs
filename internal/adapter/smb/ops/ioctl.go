package ops

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops/ioctl"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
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

// ioctls is IOCTL's row: the control codes it runs, by number.
type ioctls map[uint32]ioctl.Row

// run hands an IOCTL to its control code, once the checks MS-SMB2 3.3.5.15 has
// of every code pass, in its order: Flags, the FileId, the sizes, the credits.
// An input that does not lie in the message, or is past 8 MiB, never decodes.
// A control code's own checks come after them, one of which closes the
// connection (RFC 22 §10).
//
// decision: a file's control code on a named pipe is STATUS_NOT_SUPPORTED,
// refused here so that none reaches the service with a pipe's open, which has
// no file. Overturned for a code MS-SMB2 answers otherwise there, whose row
// says Any and whose handler looks.
func (t ioctls) run(ctx context.Context, r *core.Request, a ioctlRequest) (ioctlResponse, error) {
	if a.Flags != flagFSCTL {
		return ioctlResponse{}, fmt.Errorf("%w: an IOCTL of flags %#x", core.ErrNotSupported, a.Flags)
	}
	code, ok := t[a.CtlCode]
	if !ok {
		code = ioctl.Refused
	}
	s := r.State.(*protocol.State)
	open, err := openNamed(s, code.Names, wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if err != nil {
		return ioctlResponse{}, fmt.Errorf("control code %#x: %w", a.CtlCode, err)
	}
	if max(a.MaxInputResponse, a.MaxOutputResponse) > maxTransfer {
		return ioctlResponse{}, fmt.Errorf("%w: an IOCTL that asks more than MaxTransactSize", core.ErrDecode)
	}
	sent, asked := uint64(len(a.Input))+uint64(a.OutputCount), uint64(a.MaxInputResponse)+uint64(a.MaxOutputResponse)
	if !s.Pays(max(sent, asked)) {
		return ioctlResponse{}, fmt.Errorf("%w: an IOCTL whose CreditCharge does not cover it", core.ErrDecode)
	}
	if code.Names == ioctl.File && s.Tree.Pipe {
		return ioctlResponse{}, fmt.Errorf("%w: a file's control code %#x on a named pipe", core.ErrNotSupported, a.CtlCode)
	}
	out, err := code.Run(ctx, r, ioctl.Call{Open: open, Input: a.Input, Room: a.MaxOutputResponse})
	// decision: an error drops the output, since no control code answers one
	// beside its output yet. Overturned by the first to return
	// ioctl.ErrPipeCut, ErrReparseCut or ErrCopyLimits, whose answer carries it.
	if err != nil {
		return ioctlResponse{}, fmt.Errorf("control code %#x: %w", a.CtlCode, afterCall(s, open, err))
	}
	return ioctlResponse{
		CtlCode:     a.CtlCode,
		Persistent:  a.Persistent,
		Volatile:    a.Volatile,
		InputOffset: wire.HeaderLen + ioctlLen,
		Output:      out,
	}, nil
}

// openNamed is the open id names, as n has it: none, from an id of all ones alone,
// or one of the request's tree.
func openNamed(s *protocol.State, n ioctl.Names, id wire.FileID) (protocol.Open, error) {
	if n != ioctl.Nothing {
		return openOf(s, id)
	}
	if !id.AllOnes() {
		return protocol.Open{}, fmt.Errorf("%w: it is about no open and names one", core.ErrDecode)
	}
	return protocol.Open{}, nil
}

// bound is the most an IOCTL's reply takes: what its control code answers, up
// to what the client takes.
func (t ioctls) bound(_ *core.Request, a *ioctlRequest, _ int) (int, bool) {
	return ioctlLen + int(min(int64(t[a.CtlCode].Output), int64(a.MaxOutputResponse))), true
}
