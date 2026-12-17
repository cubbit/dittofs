package v3

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setattr3Args is SETATTR3args (RFC 1813 section 3.3.2): the guard, when the
// client sets it, the ctime it last saw.
type setattr3Args struct {
	Object        nfsFH3
	NewAttributes sattr3
	Guard         *nfstime3
}

// setattr3Res is SETATTR3res past its status: SETATTR3resok and
// SETATTR3resfail are both the object's wcc_data, so one body serves both.
type setattr3Res struct {
	ObjWcc wccData
}

// setattr answers SETATTR: the sattr3 translated, its uid and gid as spellings, then
// one SetAttr of the handle with the guard as AttrChange.Guard, its WCC as
// wcc_data. A failed guard is ErrGuardFailed, NFS3ERR_NOT_SYNC; an owner or
// group change refused ErrAccess is ErrPerm, NFS3ERR_PERM. A failure
// carries no attributes: the service answers none beside its error.
func (h *Handlers) setattr(ctx context.Context, r *core.Request, a setattr3Args) (setattr3Res, error) {
	attrs, owners, err := attrChange(a.NewAttributes)
	if err != nil {
		return setattr3Res{}, err
	}
	ch := vfs.AttrChange{Attrs: attrs, Owners: owners}
	if g := a.Guard; g != nil {
		at, ok := translate.FromTime32(g.Seconds, g.Nseconds)
		if !ok {
			return setattr3Res{}, vfs.ErrInvalid
		}
		ch.Guard = &at
	}
	fh, _ := a.Object.handle()
	w, err := h.VFS.SetAttr(ctx, r.Call, vfs.Target{H: fh}, ch)
	if err != nil {
		// An owner or group change the caller may not make is NFS3ERR_PERM,
		// as chown(2) answers EPERM, whatever right the service's walk found
		// missing.
		if errors.Is(err, vfs.ErrAccess) && (attrs.Mask&(vfs.AttrOwner|vfs.AttrGroup) != 0 || owners != vfs.Owners{}) {
			err = vfs.ErrPerm
		}
		return setattr3Res{}, err
	}
	d, err := h.wcc(ctx, w)
	if err != nil {
		return setattr3Res{}, err
	}
	return setattr3Res{ObjWcc: d}, nil
}
