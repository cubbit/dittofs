package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/lsarpc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/srvsvc"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc/wkssvc"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// pipes is the named pipes IPC$ serves, by their names in lower case.
type pipes map[string]dcerpc.Interface

func newPipes(svc vfs.Service) pipes {
	ps := pipes{}
	for _, i := range []dcerpc.Interface{srvsvc.New(svc), wkssvc.New(svc), lsarpc.New(svc)} {
		ps[i.Pipe] = i
	}
	return ps
}

// known reports whether name, in any case, is a pipe's.
func (ps pipes) known(name string) bool {
	_, ok := ps[strings.ToLower(name)]
	return ok
}

// impersonationDelegate is the Delegate level, the last one MS-SMB2 2.2.13 has.
const impersonationDelegate = 0x00000003

// openPipe answers a CREATE on IPC$: it opens the pipe of that name.
//
// An impersonation level of Delegate or past it is refused (MS-SMB2 3.3.5.9), and so
// are the options a file's CREATE is refused for (2.2.13).
//
// decision: nothing else is judged but the name. The server ignores a pipe's
// disposition, sharing and attributes (MS-SMB2 2.2.13, 3.3.5.9). A pipe has one
// mode and no access list, so the access asked changes nothing, and what a caller
// may learn is each RPC call's to say. No context is answered. Overturned by a
// client that needs one of them refused.
func (h *Handlers) openPipe(r *core.Request, a *createRequest) (createAnswer, error) {
	if a.ImpersonationLevel >= impersonationDelegate {
		return createAnswer{}, translate.ErrImpersonation
	}
	// The disposition is one every option goes with.
	err := translate.CreateOptions(a.DesiredAccess, vfs.OpenExisting, a.CreateOptions, &vfs.OpenRequest{})
	if err != nil && !errors.Is(err, translate.ErrNoAccess) {
		return createAnswer{}, err
	}
	i, ok := h.pipes[strings.ToLower(a.Name)]
	if !ok {
		return createAnswer{}, fmt.Errorf("%w: a named pipe that is not served", vfs.ErrNotFound)
	}
	s := r.State.(*protocol.State)
	p, err := s.OpenPipe(r.Conn, i)
	if err != nil {
		return createAnswer{}, err
	}
	open := protocol.Open{Tree: s.Tree.ID, Pipe: p}
	if open.ID, err = s.Files.Add(open); err != nil {
		p.Close() // its tree was disconnected meanwhile, which did not see it
		return createAnswer{}, err
	}
	setCurrent(s, open)
	return createAnswer{createResponse: createResponse{
		CreateAction:     translate.CreateAction(false, vfs.OpenExisting),
		FileAttributes:   wire.FileAttributeNormal,
		FileIDPersistent: open.ID.Persistent,
		FileIDVolatile:   open.ID.Volatile,
	}}, nil
}

// readPipe answers a READ on a named pipe, whose Offset and MinimumCount mean
// nothing there: what fits of the unread replies, as a success however short, or,
// where there are none, a parked READ (RFC 22 §3.3). An unbuffered one is refused
// on the dialects that have it (MS-SMB2 2.2.19, 3.3.5.12).
func readPipe(r *core.Request, p *protocol.Pipe, a *readRequest) (readAnswer, error) {
	if r.Version >= wire.Dialect302 && a.Flags&flagReadUnbuffered != 0 {
		return readAnswer{}, fmt.Errorf("%w: an unbuffered READ of a named pipe", core.ErrDecode)
	}
	data, err := p.Read(r, int(a.Length))
	switch {
	case errors.Is(err, core.ErrParked):
		return readAnswer{readResponse{Data: data}}, err
	case err != nil:
		return readAnswer{}, err
	}
	return readAnswer{readResponse{Data: lent(data)}}, nil
}

// writePipe answers a WRITE to a named pipe.
//
// decision: an unbuffered or a write-through one is refused on the 3.x dialects
// and its flags ignored on 2.1. MS-SMB2 3.3.5.13 refuses it on a server that
// implements 3.x, whatever the connection's dialect, and two sentences on has the
// server ignore the unbuffered flag before 3.0.2. Overturned by a client of 2.1
// that counts on the refusal, or one of 3.0 that sends the unbuffered flag.
func writePipe(ctx context.Context, r *core.Request, p *protocol.Pipe, a *writeRequest) (writeResponse, error) {
	if r.Version >= wire.Dialect300 && a.Flags&(flagWriteThrough|flagWriteUnbuffered) != 0 {
		return writeResponse{}, fmt.Errorf("%w: an unbuffered or write-through WRITE to a named pipe", core.ErrDecode)
	}
	if err := p.Write(ctx, r.Call, a.Data); err != nil {
		return writeResponse{}, err
	}
	return writeResponse{Count: uint32(len(a.Data))}, nil //nolint:gosec // its tag's max is 8 MiB
}

// lent is data, or nil where it holds no byte.
func lent(data *resources.Buf) *resources.Buf {
	if len(data.B) == 0 {
		return nil
	}
	return data
}
