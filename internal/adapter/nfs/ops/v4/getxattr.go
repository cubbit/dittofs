package v4

import (
	"bytes"
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxXattrValue is the largest value GETXATTR answers: RFC 13's bound on an
// extended attribute's value, 64 KiB.
const maxXattrValue = 64 << 10

// getxattrArgs is GETXATTR4args (RFC 8276 section 8.4.2): the name.
type getxattrArgs struct {
	Name []byte `xdr:"max=1048576"` // xattrkey4, a component4, at RFC 21 section 2.3's transfer size
}

// getxattrRes is GETXATTR4res past its status: the value on a success, its
// fail arm void.
type getxattrRes struct {
	Ok *getxattrResOk `xdr:"arm"`
}

// getxattrResOk is GETXATTR4res's NFS4_OK arm: the value, at most
// maxXattrValue bytes.
//
// decision: a share whose bound is raised past 64 KiB, RFC 13's value
// bound, answers a larger value NFS4ERR_XATTR2BIG rather than reserve more.
// Overturned by a bound read from the share's settings when RFC 13's bound is
// raised.
type getxattrResOk struct {
	Value []byte `xdr:"max=65536"` // xattrvalue4, maxXattrValue
}

// getxattrFixed is a GETXATTR reply's bytes but its value's: the codec's
// largest encoding less maxXattrValue's.
var getxattrFixed = new(getxattrRes).MaxWire(0) - maxXattrValue

// getxattrBound is GETXATTR's Bound: clampRead of maxXattrValue over
// GETXATTR's fixed bytes, as a READ's count is clamped, so the reply reserves
// the value bound or the room left, whichever is less, and the call learns
// the most value bytes it may answer. The value's size is not known until
// it is read; one past the room is refused then, NFS4ERR_REP_TOO_BIG, and
// any that fits is served in a session whose reply size is below the bound
// (RFC 8881 section 2.10.6.4, RFC 20 section 4.3). The result's failure arm
// is void, so the bound holds a refusal's body too.
func getxattrBound(r *core.Request, a *getxattrCall, room int) (int, bool) {
	n := uint32(maxXattrValue)
	size, ok := clampRead(r, &n, room, getxattrFixed)
	a.room = n
	return size, ok
}

// getxattr is one Xattrs of the current filehandle, answering the value of
// the name sent, its bytes compared as sent; a name xattrName refuses makes
// no call, a name the file does not hold is errNoXattr, NFS4ERR_NOXATTR, a
// value past maxXattrValue errXattr2Big, NFS4ERR_XATTR2BIG, and one past the
// room getxattrBound left core.ErrReplyTooBig, NFS4ERR_REP_TOO_BIG (RFC 8276
// sections 8.4.1 and 8.4.5, RFC 21 Appendix D and section 11.5).
//
// ponytail: Xattrs answers every name with its value, so one GETXATTR of a
// 4-byte value reads every value the file holds, up to 64 MiB at the store's
// bounds of 1024 values of 64 KiB, and LISTXATTRS and SETXATTR of Create or
// Replace pay the same. Read one value by name, and list names without
// values, once a profile of an xattr-heavy workload shows Xattrs' bytes, or
// the bounds become share settings a share raises.
func (h *Handlers) getxattr(ctx context.Context, r *core.Request, a getxattrCall) (getxattrRes, error) {
	if err := xattrName(a.Name); err != nil {
		return getxattrRes{}, err
	}
	xs, err := h.VFS.Xattrs(ctx, r.Call, r.State.(*protocol.State).Cur.FH)
	if err != nil {
		return getxattrRes{}, err
	}
	for _, x := range xs {
		if !bytes.Equal(x.Name, a.Name) {
			continue
		}
		switch {
		case len(x.Value) > maxXattrValue:
			return getxattrRes{}, errXattr2Big
		case len(x.Value) > int(a.room):
			return getxattrRes{}, core.ErrReplyTooBig
		}
		return getxattrRes{Ok: &getxattrResOk{Value: x.Value}}, nil
	}
	return getxattrRes{}, errNoXattr
}

// xattrName refuses a name SetXattr refuses, so GETXATTR answers it as
// SETXATTR does: empty or holding a NUL vfs.ErrInvalid, NFS4ERR_INVAL, and
// past maxListedName bytes vfs.ErrNameTooLong, NFS4ERR_NAMETOOLONG, both
// among GETXATTR's valid errors (RFC 8276 section 8.4.5).
//
// decision: this repeats the store's check of an xattr's name, which
// SetXattr applies through the service, because GETXATTR's one call, Xattrs,
// takes no name and the adapter cannot reach the store's check. A test holds
// GETXATTR's answer to SETXATTR's for each refused name, so the two cannot
// drift apart unseen. Overturned when the service reads one xattr by name,
// the upgrade getxattr's marker names, and judges the name there.
func xattrName(name []byte) error {
	switch {
	case len(name) == 0 || bytes.IndexByte(name, 0) >= 0:
		return vfs.ErrInvalid
	case len(name) > maxListedName:
		return vfs.ErrNameTooLong
	}
	return nil
}
