package v4

import (
	"context"
	"errors"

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
// arms, on a failure only those a change applied in part set.
type setattrRes struct {
	Attrsset [3]uint32 `xdr:"bitmap,max=8"`
}

// setattr is one SetAttr of the current filehandle carrying every attribute
// the client sent, answering them all as set, or, on a change applied in
// part, those it applied: the attributes translated first, then the stateid
// read as openRef reads it, a size counting as a change of data, then the
// owner strings found, then the ACL attributes translated, their whos found,
// into one ACL set, so a refusal of any of them makes no SetAttr. The open,
// lock state or delegation the stateid names is the change's open, which the
// service judges; an anonymous one is none. Over NFSv4.0 the call is judged
// as the holder of the state the stateid names (byHolder), and a revoke by an
// administrator is answered once (revoked40). An owner or group sent as
// 65534 where the file's own is written as 65534 names the file's own
// principal. The ACL set and mode_set_masked's mask ride the same
// SetAttr, which judges who may set each part and applies them with the
// other attributes, before a size (RFC 21 section 11.3).
func (h *Handlers) setattr(ctx context.Context, r *core.Request, a setattrArgs) (setattrRes, error) {
	attrs, err := a.Attrs.attrs()
	if err != nil {
		return setattrRes{}, err
	}
	fh := r.State.(*protocol.State).Cur.FH
	ref, err := openRef(r, a.Stateid, a.Attrs.has(attrSize))
	if err != nil {
		return setattrRes{}, err
	}
	t := vfs.Target{H: fh}
	if ref.Kind != vfs.RefAnonymous {
		t.Open = &ref
	}
	set := a.Attrs.Mask
	if attrs, err = h.keepNobody(ctx, r.Call, fh, &a.Attrs, attrs); err != nil {
		return setattrRes{}, err
	}
	own, err := owners(&a.Attrs)
	if err != nil {
		return setattrRes{}, err
	}
	acl, err := h.aclSet(ctx, r.Call, &a.Attrs)
	if err != nil {
		return setattrRes{}, err
	}
	if _, err := h.VFS.SetAttr(ctx, r.Call, t, vfs.AttrChange{Attrs: attrs, Owners: own, ModeMask: a.Attrs.modeMask(), ACL: acl}); err != nil {
		// An owner or group change the caller may not make is NFS4ERR_PERM
		// (RFC 8881 section 18.30.3), as chown(2) answers EPERM, whatever
		// right the service's walk found missing.
		if errors.Is(err, vfs.ErrAccess) && (attrs.Mask&(vfs.AttrOwner|vfs.AttrGroup) != 0 || own != vfs.Owners{}) {
			err = vfs.ErrPerm
		}
		// A change applied in part answers, with its error, the attributes
		// it set (RFC 8881 section 18.30.4); any other failure set none.
		var p *vfs.PartialError
		if !errors.As(err, &p) {
			return setattrRes{}, h.revoked40(ctx, r, ref, err)
		}
		for _, s := range setAttrs {
			if attrs.Mask&s.m != 0 && p.Applied&s.m == 0 {
				m := maskOf(s.n)
				for i := range set {
					set[i] &^= m[i]
				}
			}
		}
		return setattrRes{Attrsset: set}, err
	}
	return setattrRes{Attrsset: set}, nil
}

// setAttrs is each settable attribute with the part of an Attrs' mask it
// sets.
var setAttrs = []struct {
	n int
	m vfs.AttrMask
}{
	{attrSize, vfs.AttrSize},
	{attrMode, vfs.AttrMode},
	{attrOwner, vfs.AttrOwner},
	{attrOwnerGroup, vfs.AttrGroup},
	{attrTimeCreate, vfs.AttrBirth},
	{attrTimeAccessSet, vfs.AttrAccess},
	{attrTimeModifySet, vfs.AttrModify},
}

// keepNobody sets in a, and clears from f, the owner and the owner_group f
// sends as 65534 where GETATTR writes the file's own as 65534 too, a
// principal no scheme spells: the change names the file's own principal, so
// sending back what GETATTR gave leaves the owner and group as they are,
// while the service still judges the caller as for any change of them, and
// refuses a caller that may not make it. Find would read 65534 as the
// anonymous principal's uid and hand the file to it (RFC 18 section 4.5).
// Only a 65534 sent makes its one GetAttr, and Spell as GETATTR's encoder
// spells. Being a change of the owner or group, a resend is a chown, as
// POSIX has it: it commits, sets ctime, recalls a delegation, meets open
// state, and is refused on a read-only share or an immutable file.
//
// decision: the principal written back is the one the GetAttr read, with no
// ctime guard, so a resend can restore an owner a chown landing between the
// two replaced. The client sent 65534 from a GETATTR of its own, earlier
// still, so its read-modify-write already has that window; a guard would only
// fail a resend that races any write. Guard it once a client is shown
// resending owners while another changes them.
//
// decision: 65534 is the one owner string that names two principals, the
// anonymous one and any principal with no spelling, so it alone is checked;
// every other string Find reads back to the principal GETATTR spelled.
// Overturned if another spelling comes to stand for more than one principal.
func (h *Handlers) keepNobody(ctx context.Context, c vfs.Call, fh vfs.Handle, f *fattr, a vfs.Attrs) (vfs.Attrs, error) {
	var file *vfs.File
	for _, o := range []struct {
		n               int
		s               []byte
		named, numbered vfs.Scheme
		of              func(vfs.File) vfs.Principal
		with            func(vfs.Attrs, vfs.Principal) vfs.Attrs
	}{
		{attrOwner, f.Owner, vfs.SchemeOwner, vfs.SchemeUID, func(x vfs.File) vfs.Principal { return x.Owner }, vfs.Attrs.WithOwner},
		{attrOwnerGroup, f.OwnerGroup, vfs.SchemeOwnerGroup, vfs.SchemeGID, func(x vfs.File) vfs.Principal { return x.Group }, vfs.Attrs.WithGroup},
	} {
		if !f.has(o.n) || string(o.s) != nobody {
			continue
		}
		if file == nil {
			got, err := h.VFS.GetAttr(ctx, c, fh)
			if err != nil {
				return a, err
			}
			file = &got
		}
		s, err := h.owner(ctx, c, o.of(*file), o.named, o.numbered)
		if err != nil {
			return a, err
		}
		if string(s) == nobody {
			a = o.with(a, o.of(*file))
			m := maskOf(o.n)
			for i := range f.Mask {
				f.Mask[i] &^= m[i]
			}
		}
	}
	return a, nil
}
