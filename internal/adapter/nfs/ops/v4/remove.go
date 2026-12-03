package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// removeArgs is REMOVE4args (RFC 8881 section 18.25): the name to remove from
// the current filehandle.
type removeArgs struct {
	Target []byte `xdr:"max=1048576"` // component4, at RFC 21 section 2.3's transfer size
}

// removeRes is REMOVE4res past its status: REMOVE4resok on a success, its
// fail arm void.
type removeRes struct {
	Ok *removeResOk `xdr:"arm"`
}

// removeResOk is REMOVE4resok: the directory's change.
type removeResOk struct {
	Cinfo changeInfo
}

// remove is one Unlink of the name, its bytes as sent, in the current
// filehandle, which removes any entry, a directory only when empty, as REMOVE
// does; the current filehandle stays the directory. Whatever is open below a
// directory it removes is the service's to judge: the adapter adds no check
// (RFC 8881 section 18.25, RFC 21 section 7.3 and Appendix D).
func (h *Handlers) remove(ctx context.Context, r *core.Request, a removeArgs) (removeRes, error) {
	if err := checkComponent(a.Target); err != nil {
		return removeRes{}, err
	}
	res, err := h.VFS.Unlink(ctx, r.Call, vfs.Target{H: r.State.(*protocol.State).Cur.FH}, a.Target)
	if err != nil {
		return removeRes{}, err
	}
	return removeRes{Ok: &removeResOk{Cinfo: changeOf(res.Dir)}}, nil
}
