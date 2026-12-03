package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// removexattrArgs is REMOVEXATTR4args (RFC 8276 section 8.4.5): the name.
type removexattrArgs struct {
	Name []byte `xdr:"max=1048576"` // xattrkey4, a component4, at RFC 21 section 2.3's transfer size
}

// removexattrRes is REMOVEXATTR4res past its status: the file's change on a
// success, its fail arm void.
type removexattrRes struct {
	Ok *removexattrResOk `xdr:"arm"`
}

// removexattrResOk is REMOVEXATTR4res's NFS4_OK arm.
type removexattrResOk struct {
	Cinfo changeInfo
}

// removexattr is one RemoveXattr of the name, its bytes as sent, from the
// current filehandle's file, answering the file's own change; a name the file
// does not hold is ErrNotFound, NFS4ERR_NOXATTR in its row (RFC 8276 section
// 8.4.5, RFC 21 Appendix D and section 11.5).
func (h *Handlers) removexattr(ctx context.Context, r *core.Request, a removexattrArgs) (removexattrRes, error) {
	w, err := h.VFS.RemoveXattr(ctx, r.Call, vfs.Target{H: r.State.(*protocol.State).Cur.FH}, a.Name)
	if err != nil {
		return removexattrRes{}, err
	}
	return removexattrRes{Ok: &removexattrResOk{Cinfo: changeOf(w)}}, nil
}
