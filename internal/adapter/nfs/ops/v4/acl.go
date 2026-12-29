package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The ACL attributes' numbers (RFC 8881 sections 5.6 and 5.7).
const (
	attrACL           = 12
	attrACLSupport    = 13
	attrDACL          = 58
	attrSACL          = 59
	attrModeSetMasked = 74
	attrModeUmask     = 81 // RFC 8275 section 3
)

// nfsace4 is nfsace4 (RFC 8881 section 6.2.1): one entry of an ACL, its who
// a slice of the receive buffer on a decode.
//
// decision: a who holds at most maxOwner bytes, the longest owner string a
// reply carries, so a list's largest encoding is known before the read: a
// local name and a domain of at most 255 bytes each, and a SID's string form
// at that domain, are all shorter. A longer who sent in a set does not
// decode, NFS4ERR_BADXDR, though no principal could hold it anyway. Raise it
// with maxOwner.
type nfsace4 struct {
	Type uint32 // acetype4
	Flag uint32 // aceflag4
	Mask uint32 // acemask4
	Who  []byte `xdr:"max=511"` // utf8str_mixed, at maxOwner
}

// nfsacl41 is nfsacl41 (RFC 8881 section 6.2.2): dacl's and sacl's value,
// the list's aclflag4 and its entries.
type nfsacl41 struct {
	Flag uint32    // aclflag4
	ACEs []nfsace4 `xdr:"max=65792"` // at aclDecodeMax
}

// modeMasked is mode_masked4 (RFC 8881 section 6.2.5): mode_set_masked's
// value, the mode to set and the bits of it that apply.
type modeMasked struct {
	Value uint32 // mm_value_to_set
	Mask  uint32 // mm_mask_bits
}

// modeUmask is mode_umask4 (RFC 8275 section 3): mode_umask's value, a
// create's mode and the umask to apply to it.
type modeUmask struct {
	Mode  uint32 // mu_mode
	Umask uint32 // mu_umask
}

// mode_umask's bounds (RFC 8275 section 5): the minor version that defines
// it, and the bits a mu_umask may set, the nine permission bits.
const (
	modeUmaskSince = 2
	umaskBits      = 0o777
)

// The sizes an ACL's encoding is bounded by, in bytes (RFC 4506 sections
// 4.2, 4.11 and 4.13). Each acetype4, aceflag4, acemask4, aclflag4 and
// length or count word takes one XDR unit.
const (
	// aceFixed is an nfsace4 with an empty who: its type, flag, mask and
	// the who's length.
	aceFixed = 3*wire.XDRUnit + wire.XDRUnit
	// aceMax is an nfsace4 whose who is maxOwner bytes, padded.
	aceMax = aceFixed + (maxOwner+wire.XDRUnit-1)&^(wire.XDRUnit-1)
	// aclListMax is the largest encoding of one stored list's entries: the
	// translation refuses a list past translate.ListLimit, and the service
	// never stores past it.
	aclListMax = translate.ListLimit * aceMax
	// aclMax is acl's largest encoding: its count and both lists.
	aclMax = wire.XDRUnit + 2*aclListMax
	// acl41Max is dacl's and sacl's: the flag, the count and one list.
	acl41Max = wire.XDRUnit + wire.XDRUnit + aclListMax
	// aclDecodeMax is the most entries a list sent may hold to decode: as
	// many empty-who entries as a record holds. A list past the stored
	// limit decodes and the translation refuses it by count, NFS4ERR_INVAL.
	aclDecodeMax = wire.MaxRecord / aceFixed
)

// aclsupport's bits (RFC 8881 section 6.2.1.1). aclSupportAll is the value
// served, all four kinds of entry (RFC 21 section 11.3).
const (
	aclSupportAllow = 0x1 // ACL4_SUPPORT_ALLOW_ACL
	aclSupportDeny  = 0x2 // ACL4_SUPPORT_DENY_ACL
	aclSupportAudit = 0x4 // ACL4_SUPPORT_AUDIT_ACL
	aclSupportAlarm = 0x8 // ACL4_SUPPORT_ALARM_ACL
	aclSupportAll   = aclSupportAllow | aclSupportDeny | aclSupportAudit | aclSupportAlarm
)

// The refusals of a SETATTR's ACL attributes that no service error stands
// for, each NFS4ERR_INVAL: acl with dacl or sacl, two values for one list
// (RFC 21 section 11.3), and mode with mode_set_masked (RFC 8881 section
// 6.2.5).
var (
	errACLTwice  = errors.New("nfs4: acl with dacl or sacl, two values for one list")
	errModeTwice = errors.New("nfs4: mode with mode_set_masked")
)

// The refusals of a create's mode_umask, each NFS4ERR_INVAL (RFC 8275
// section 5): beside mode, and a mu_umask past the permission bits.
var (
	errUmaskMode = errors.New("nfs4: mode_umask with mode")
	errUmaskBits = errors.New("nfs4: a mu_umask past the permission bits")
)

// aclParts is the parts of a file's ACL a reply holding mask reads, in one
// GetACL: for acl the access list, and the audit list where the caller holds
// the system-security right; for dacl the access list and its flags; for
// sacl the audit list and its flags, ErrAccess without that right (RFC 21
// section 11.3). Zero where mask names none.
func aclParts(mask [3]uint32) vfs.ACLParts {
	var p vfs.ACLParts
	if has(mask, attrACL) {
		p |= vfs.ACLAccess | vfs.ACLAuditIfHeld
	}
	if has(mask, attrDACL) {
		p |= vfs.ACLAccess | vfs.ACLListFlags
	}
	if has(mask, attrSACL) {
		p |= vfs.ACLAudit | vfs.ACLListFlags
	}
	return p
}

// acls sets a's acl, dacl and sacl, those a's mask names, from one GetACL of
// fh naming the parts they read, each spelled through translate's
// NFSv4FromACL with the call's Names (RFC 21 section 11.3).
func (h *Handlers) acls(ctx context.Context, c vfs.Call, fh vfs.Handle, a *fattr) error {
	view, err := h.VFS.GetACL(ctx, c, vfs.Target{H: fh}, aclParts(a.Mask))
	if err != nil {
		return err
	}
	n := newNames(h.VFS, c)
	spell := func(attr translate.Attr) ([]nfsace4, uint32, error) {
		v, flags, _, err := translate.NFSv4FromACL(ctx, view.ACL, attr, n)
		if err != nil {
			return nil, 0, err
		}
		out := make([]nfsace4, len(v))
		for i, e := range v {
			out[i] = nfsace4{Type: e.Type, Flag: e.Flags, Mask: e.Mask, Who: []byte(e.Who)}
		}
		return out, flags, nil
	}
	if a.has(attrACL) {
		if a.ACL, _, err = spell(translate.AttrACL); err != nil {
			return err
		}
	}
	if a.has(attrDACL) {
		if a.DACL.ACEs, a.DACL.Flag, err = spell(translate.AttrDACL); err != nil {
			return err
		}
	}
	if a.has(attrSACL) {
		if a.SACL.ACEs, a.SACL.Flag, err = spell(translate.AttrSACL); err != nil {
			return err
		}
	}
	return nil
}

// aclSet is the ACL set f's acl, dacl and sacl make, through translate's
// ACLFromNFSv4 with the call's Names, each who found by Find: nil where f
// names none, and dacl's and sacl's sets made one, each naming its own
// list. A refusal is the translation's: ErrInvalid for an entry the model
// cannot hold, ErrUnknownPrincipal for a who no principal holds, and any
// other lookup error as it is. attrs has already refused acl beside dacl or
// sacl.
func (h *Handlers) aclSet(ctx context.Context, c vfs.Call, f *fattr) (*vfs.ACLSet, error) {
	n := newNames(h.VFS, c)
	read := func(v []nfsace4, flags uint32, attr translate.Attr) (vfs.ACLSet, error) {
		in := make([]translate.NFSv4ACE, len(v))
		for i, e := range v {
			in[i] = translate.NFSv4ACE{Type: e.Type, Flags: e.Flag, Mask: e.Mask, Who: string(e.Who)}
		}
		s, _, err := translate.ACLFromNFSv4(ctx, in, flags, attr, n)
		return s, err
	}
	var set *vfs.ACLSet
	for _, l := range []struct {
		n     int
		v     []nfsace4
		flags uint32
		attr  translate.Attr
	}{
		{attrACL, f.ACL, 0, translate.AttrACL},
		{attrDACL, f.DACL.ACEs, f.DACL.Flag, translate.AttrDACL},
		{attrSACL, f.SACL.ACEs, f.SACL.Flag, translate.AttrSACL},
	} {
		if !f.has(l.n) {
			continue
		}
		s, err := read(l.v, l.flags, l.attr)
		if err != nil {
			return nil, err
		}
		if set == nil {
			set = &s
			continue
		}
		// dacl's set, then sacl's: each names only its own list.
		set.Parts |= s.Parts
		set.ACL.Audit, set.ACL.AuditFlags = s.ACL.Audit, s.ACL.AuditFlags
	}
	return set, nil
}

// createAttrs sets ca's Attrs, Umask and ACL from f, the attributes a create
// carries, CREATE's createattrs and OPEN's createattrs alike: those SETATTR
// sets translated as attrs and attrChange translate them, mode_umask's mu_mode
// as the mode and its mu_umask as Umask, and acl, dacl and sacl as aclSet
// makes their set, so the create applies all of them in its own transaction
// and judges who may set each part. A refusal of any of them is made before
// the create: mode_umask beside mode errUmaskMode, a mu_umask past the
// permission bits errUmaskBits, mode_set_masked errNotSettable, since it is
// a SETATTR's alone (RFC 8881 section 6.2.5) and a new file has no mode for
// its mask to keep bits of, and every refusal of attrs, owners and
// aclSet. A size is the caller's to clear first where its create sets none.
func (h *Handlers) createAttrs(ctx context.Context, c vfs.Call, f *fattr, ca *vfs.CreateArgs) error {
	// rest is f without mode_umask, which attrs, serving SETATTR, refuses.
	rest := *f
	if f.has(attrModeUmask) {
		if f.has(attrMode) {
			return errUmaskMode
		}
		if f.ModeUmask.Umask&^umaskBits != 0 {
			return errUmaskBits
		}
		um := maskOf(attrModeUmask)
		for i := range rest.Mask {
			rest.Mask[i] &^= um[i]
		}
	}
	attrs, err := rest.attrs()
	if err != nil {
		return err
	}
	if f.has(attrModeSetMasked) {
		return errNotSettable
	}
	if f.has(attrModeUmask) {
		attrs, ca.Umask = attrs.WithMode(f.ModeUmask.Mode), f.ModeUmask.Umask
	}
	ca.Attrs = attrs
	if ca.Owners, err = owners(f); err != nil {
		return err
	}
	ca.ACL, err = h.aclSet(ctx, c, f)
	return err
}
