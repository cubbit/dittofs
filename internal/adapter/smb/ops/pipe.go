package ops

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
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
	for _, i := range []dcerpc.Interface{srvsvc.New(svc), wkssvc.New(svc)} {
		ps[i.Pipe] = i
	}
	return ps
}

// known reports whether name, in any case, is a pipe's.
func (ps pipes) known(name string) bool {
	_, ok := ps[strings.ToLower(name)]
	return ok
}

// openPipe answers a CREATE on IPC$: it opens the pipe of that name.
//
// decision: the name alone is judged. A pipe has one mode and no access list, so
// the access asked, the disposition, the sharing and the contexts, none of which
// is answered, change nothing, and what a caller may learn is each RPC call's to
// say. Overturned by a client that needs one of them refused.
func (h *Handlers) openPipe(r *core.Request, name string) (createAnswer, error) {
	i, ok := h.pipes[strings.ToLower(name)]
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

// readPipe answers a READ of n bytes on a named pipe, whose Offset and
// MinimumCount mean nothing there: what fits of the unread replies, as a success
// however short, or, where there are none, a parked READ (RFC 22 §3.3).
func readPipe(r *core.Request, p *protocol.Pipe, n int) (readAnswer, error) {
	data, err := p.Read(r, n)
	switch {
	case errors.Is(err, core.ErrParked):
		return readAnswer{readResponse{Data: data}}, err
	case err != nil:
		return readAnswer{}, err
	}
	return readAnswer{readResponse{Data: lent(data)}}, nil
}

// lent is data, or nil where it holds no byte.
func lent(data *resources.Buf) *resources.Buf {
	if len(data.B) == 0 {
		return nil
	}
	return data
}
