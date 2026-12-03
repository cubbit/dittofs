package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNotSymlink is a READLINK of a file that is no symbolic link:
// NFS4ERR_WRONG_TYPE from NFSv4.1 (RFC 8881 section 18.24.4) and NFS4ERR_INVAL
// over NFSv4.0 (RFC 7530 section 16.25.5).
var errNotSymlink = errors.New("nfs4: READLINK of a file that is no symbolic link")

// readlinkRes is READLINK4res past its status: READLINK4resok on a success,
// its fail arm void.
type readlinkRes struct {
	Ok *readlinkResOk `xdr:"arm"`
}

// readlinkResOk is READLINK4resok: the link's target, a linktext4, as stored.
//
// decision: the target is bounded at RFC 21 section 2.3's transfer size, the
// reply's whole room, since the service stores no limit on a target. A
// stored target past it fails its encode. Lower it if the service comes to
// bound a target.
type readlinkResOk struct {
	Link []byte `xdr:"max=1048576"`
}

// readlink is one GetAttr of the current filehandle, answering its stored
// target, File.Target (RFC 21 Appendix D).
//
// decision: the handler reads the file's type to encode its reply, not to
// authorise it: a file of another type has no target to answer, which RFC
// 8881 and RFC 7530 answer by type, errNotSymlink. Overturned if the service
// gains a call that answers a link's target and refuses another type itself.
func (h *Handlers) readlink(ctx context.Context, r *core.Request, _ void) (readlinkRes, error) {
	f, err := h.VFS.GetAttr(ctx, r.Call, r.State.(*protocol.State).Cur.FH)
	if err != nil {
		return readlinkRes{}, err
	}
	if f.Type != vfs.TypeSymlink {
		return readlinkRes{}, errNotSymlink
	}
	return readlinkRes{Ok: &readlinkResOk{Link: f.Target}}, nil
}
