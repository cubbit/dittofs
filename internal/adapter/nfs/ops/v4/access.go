package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// accessArgs is ACCESS4args (RFC 8881 section 18.1): the bits asked.
type accessArgs struct {
	Access uint32
}

// accessRes is ACCESS4res past its status: ACCESS4resok on a success, its
// fail arm void.
type accessRes struct {
	Ok *accessResOk `xdr:"arm"`
}

// accessResOk is ACCESS4resok: the bits asked the server answers for, and of
// those the bits granted.
type accessResOk struct {
	Supported uint32
	Access    uint32
}

// The extended-attribute bits NFSv4.2 adds to ACCESS4 (RFC 8276 section
// 8.4.1), each granted from one right on a file and on a directory alike (RFC
// 21 section 8.1).
var xattrAccess = []struct {
	bit   uint32
	right vfs.Access
}{
	{0x40, vfs.ReadNamedAttrs},  // ACCESS4_XAREAD
	{0x80, vfs.WriteNamedAttrs}, // ACCESS4_XAWRITE
	{0x100, vfs.ReadNamedAttrs}, // ACCESS4_XALIST
}

// xattrMinor is the first minor version that defines the extended-attribute
// bits.
const xattrMinor = 2

// access answers ACCESS: the current filehandle's type from a GetAttr, then
// one Access of the rights the asked bits name for that type, the bits NFSv3
// shares through translate's table and the extended-attribute bits from
// NFSv4.2 on. Supported is every asked bit with a right on that type at the
// request's minor version, and Access those of them the granted rights grant,
// so no bit is reported that the service did not grant.
//
// decision: the GetAttr is there for the type alone, since a bit's rights
// depend on it and Access answers a mask with no type, as NFSv3's ACCESS
// does. Drop it if Access comes to answer the object's type.
func (h *Handlers) access(ctx context.Context, r *core.Request, a accessArgs) (accessRes, error) {
	fh := r.State.(*protocol.State).Cur.FH
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return accessRes{}, err
	}
	dir := f.IsDir()
	want := translate.AccessRights(a.Access, dir)
	if r.Version >= xattrMinor {
		for _, x := range xattrAccess {
			if a.Access&x.bit != 0 {
				want |= x.right
			}
		}
	}
	granted, err := h.VFS.Access(ctx, r.Call, fh, nil, want)
	if err != nil {
		return accessRes{}, err
	}
	ok := &accessResOk{
		Supported: translate.AccessBits(a.Access, ^vfs.Access(0), dir),
		Access:    translate.AccessBits(a.Access, granted, dir),
	}
	if r.Version >= xattrMinor {
		for _, x := range xattrAccess {
			if a.Access&x.bit != 0 {
				ok.Supported |= x.bit
				if granted&x.right != 0 {
					ok.Access |= x.bit
				}
			}
		}
	}
	return accessRes{Ok: ok}, nil
}
