package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setattrArgs is SETATTR4args (RFC 8881 section 18.30): the stateid the
// change is made under and the attributes to set.
type setattrArgs struct {
	Stateid stateid4
	Attrs   fattr
}

// setattrRes is SETATTR4res past its status: the attributes set, in both
// arms, empty on a failure.
type setattrRes struct {
	Attrsset [3]uint32 `xdr:"bitmap,max=8"`
}

// setattr is one SetAttr of the current filehandle carrying every attribute
// the client sent, answering them all as set: the attributes translated
// first, then the stateid read as openRef reads it, a size counting as a
// change of data, then the owner strings found, so a refusal of any of them
// makes no SetAttr. An owner or group sent as 65534 that the file's own is
// written as is left out of the change, still answered as set.
func (h *Handlers) setattr(ctx context.Context, r *core.Request, a setattrArgs) (setattrRes, error) {
	attrs, err := a.Attrs.attrs()
	if err != nil {
		return setattrRes{}, err
	}
	fh := r.State.(*protocol.State).Cur.FH
	if _, err := openRef(a.Stateid, fh, a.Attrs.has(attrSize)); err != nil {
		return setattrRes{}, err
	}
	set := a.Attrs.Mask
	if err := h.keepNobody(ctx, r.Call, fh, &a.Attrs); err != nil {
		return setattrRes{}, err
	}
	if attrs, err = h.attrChange(ctx, r.Call, &a.Attrs, attrs); err != nil {
		return setattrRes{}, err
	}
	// decision: a failed SetAttr answers attrsset empty, though the service
	// may have applied every attribute but size before its truncate failed.
	// Overturned when SetAttr reports what it applied on a failure.
	if _, err := h.VFS.SetAttr(ctx, r.Call, vfs.Target{H: fh}, vfs.AttrChange{Attrs: attrs}); err != nil {
		return setattrRes{}, err
	}
	return setattrRes{Attrsset: set}, nil
}

// keepNobody clears from f the owner and the owner_group it sends as 65534
// where GETATTR writes the file's own as 65534 too, a principal no scheme
// spells, so sending back what GETATTR gave leaves the file's owner and group
// as they are; Find would read 65534 as the anonymous principal's uid and
// hand the file to it (RFC 18 section 4.5). Only a 65534 sent makes its one
// GetAttr, and Spell as GETATTR's encoder spells.
//
// decision: 65534 is the one owner string that names two principals, the
// anonymous one and any principal with no spelling, so it alone is checked;
// every other string Find reads back to the principal GETATTR spelled.
// Overturned if another spelling comes to stand for more than one principal.
func (h *Handlers) keepNobody(ctx context.Context, c vfs.Call, fh vfs.Handle, f *fattr) error {
	var file *vfs.File
	for _, o := range []struct {
		n               int
		s               []byte
		named, numbered vfs.Scheme
		of              func(vfs.File) vfs.Principal
	}{
		{attrOwner, f.Owner, vfs.SchemeOwner, vfs.SchemeUID, func(x vfs.File) vfs.Principal { return x.Owner }},
		{attrOwnerGroup, f.OwnerGroup, vfs.SchemeOwnerGroup, vfs.SchemeGID, func(x vfs.File) vfs.Principal { return x.Group }},
	} {
		if !f.has(o.n) || string(o.s) != nobody {
			continue
		}
		if file == nil {
			got, err := h.VFS.GetAttr(ctx, c, fh)
			if err != nil {
				return err
			}
			file = &got
		}
		s, err := h.owner(ctx, c, o.of(*file), o.named, o.numbered)
		if err != nil {
			return err
		}
		if string(s) == nobody {
			m := maskOf(o.n)
			for i := range f.Mask {
				f.Mask[i] &^= m[i]
			}
		}
	}
	return nil
}
