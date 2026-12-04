package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The setxattr_option4 values (RFC 8276 section 8.3).
const (
	setxattrEither  = 0 // SETXATTR4_EITHER
	setxattrCreate  = 1 // SETXATTR4_CREATE
	setxattrReplace = 2 // SETXATTR4_REPLACE
)

// setxattrArgs is SETXATTR4args (RFC 8276 section 8.4.3): what the name must
// be, the name and the value. The value's tag is the transfer size, not the
// value bound, so a value past the bound decodes and the service refuses it
// NFS4ERR_XATTR2BIG, never NFS4ERR_BADXDR.
type setxattrArgs struct {
	Option uint32
	Key    []byte `xdr:"max=1048576"` // xattrkey4, a component4, at RFC 21 section 2.3's transfer size
	Value  []byte `xdr:"max=1048576"` // xattrvalue4, at the transfer size
}

// setxattrRes is SETXATTR4res past its status: the file's change on a
// success, its fail arm void.
type setxattrRes struct {
	Ok *setxattrResOk `xdr:"arm"`
}

// setxattrResOk is SETXATTR4res's NFS4_OK arm.
type setxattrResOk struct {
	Cinfo changeInfo
}

// xattrMode is the XattrMode a setxattr_option4 asks for; any other value is
// errBadOption, NFS4ERR_INVAL, never a default (RFC 21 section 12).
func xattrMode(option uint32) (vfs.XattrMode, error) {
	switch option {
	case setxattrEither:
		return vfs.XattrEither, nil
	case setxattrCreate:
		return vfs.XattrCreate, nil
	case setxattrReplace:
		return vfs.XattrReplace, nil
	}
	return 0, errBadOption
}

// setxattr is one SetXattr of the name and value, their bytes as sent, on the
// current filehandle's file, answering the file's own change; an option
// xattrMode refuses makes no call (RFC 8276 section 8.4.3, RFC 21 Appendix D).
//
// decision: an xattr's wire name is its stored name, compared byte for byte:
// RFC 8276 names carry no namespace prefix, nor do SMB's extended attributes,
// and RFC 8276 section 8.1 forbids the server to interpret an xattrkey4, so
// "foo" and "FOO" set over NFS are two records. The ceiling: a share both
// protocols write can hold two extended attributes a client that folds case
// treats as one, and a security-namespace label, were one ever stored, would
// be listed and writable over NFS like any other name. Overturned if SMB's
// case fold moves into the service for every caller.
func (h *Handlers) setxattr(ctx context.Context, r *core.Request, a setxattrArgs) (setxattrRes, error) {
	m, err := xattrMode(a.Option)
	if err != nil {
		return setxattrRes{}, err
	}
	w, err := h.VFS.SetXattr(ctx, r.Call, vfs.Target{H: r.State.(*protocol.State).Cur.FH}, vfs.Xattr{Name: a.Key, Value: a.Value}, m)
	if err != nil {
		return setxattrRes{}, err
	}
	return setxattrRes{Ok: &setxattrResOk{Cinfo: changeOf(w)}}, nil
}
