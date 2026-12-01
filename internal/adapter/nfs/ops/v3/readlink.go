package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readlink3Args is READLINK3args (RFC 1813 section 3.3.5).
type readlink3Args struct {
	Symlink nfsFH3
}

// readlink3Res is READLINK3res past its status: both arms open with the
// symlink's attributes, and a success carries its target.
type readlink3Res struct {
	SymlinkAttributes *fattr3
	Ok                *readlink3ResOk `xdr:"arm"`
}

// readlink3ResOk is READLINK3resok's target, an nfspath3, as stored.
//
// decision: an nfspath3 is capped at 4096 bytes, as a filename3 is, so a
// stored target past it fails its encode, and the call gets no reply. RFC
// 1813 sets no bound and Linux's PATH_MAX is 4096. Raise the cap
// if the store comes to keep longer targets.
type readlink3ResOk struct {
	Data []byte `xdr:"max=4096"`
}

// readlink answers READLINK: one GetAttr of the handle, the stored target,
// File.Target, and the File as post_op_attr. An object other than a symlink
// is NFS3ERR_INVAL (RFC 1813 section 3.3.5).
func (h *Handlers) readlink(ctx context.Context, r *core.Request, a readlink3Args) (readlink3Res, error) {
	fh, _ := a.Symlink.handle()
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return readlink3Res{}, err
	}
	if f.Type != vfs.TypeSymlink {
		return readlink3Res{}, vfs.ErrInvalid
	}
	attrs, err := h.fattr(ctx, f)
	if err != nil {
		return readlink3Res{}, err
	}
	return readlink3Res{SymlinkAttributes: &attrs, Ok: &readlink3ResOk{Data: f.Target}}, nil
}
