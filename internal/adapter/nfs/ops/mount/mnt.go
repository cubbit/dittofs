package mount

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// mntArgs is MNT's and UMNT's argument, the dirpath to mount (RFC 1813
// Appendix I).
type mntArgs struct {
	// decision: a dirpath is capped at MNTPATHLEN, 1024 bytes (RFC 1813
	// Appendix I), so a longer one fails decoding as GARBAGE_ARGS and never
	// reaches Root. Overturned if a supported client sends a longer one.
	Path string `xdr:"max=1024"`
}

// mntRes is mountres3 past its status: the arm MNT3_OK selects, nil for any
// other status, whose arm is void.
type mntRes struct {
	OK *mntOK `xdr:"arm"`
}

// mntOK is mountres3_ok: the share's root handle and its flavours.
type mntOK struct {
	Handle []byte `xdr:"max=64"` // fhandle3, FHSIZE3
	// decision: auth_flavors has no bound in RFC 1813; 8 holds every flavour
	// a share admits with a number, five, and is knfsd's limit (from memory).
	// Overturned if a share can admit more.
	Flavors []uint32 `xdr:"max=8"`
}

// mnt answers MNT: Root with the path, the share's root handle and its
// flavours by their RPC numbers.
//
// decision: MNT and EXPORT skip the proof and protection minimums, because a
// Linux client sends MNT as AUTH_UNIX even for sec=krb5, and every NFSv3
// Kerberos mount of a Kerberos-only share would otherwise be refused before
// the client learns the share's flavours (RFC 21 section 6.3). The route
// states it, MountCaps carrying HostCall, and the service lowers the
// minimums; nothing here does. The ceiling is what an AUTH_SYS MNT learns:
// the share's flavours and its root handle, a bearer token over NFSv3, but
// every call made with it meets the share's minimums and is refused.
// Overturned if a supported client is shown to send MNT over RPCSEC_GSS, or
// a root handle is shown to reach anything without a later admitted call.
//
// decision: the path is passed to Root as the client sent it, and Root
// matches a share's path exactly, so "/data/", "//data" and "/data/." are
// MNT3ERR_NOENT where rpc.mountd cleans them first. Overturned by the answer
// to how MNT matches a path, recommended as the service cleaning an NFS path
// lexically before matching, so every adapter meets one rule.
//
// decision: the empty path is MNT3ERR_NOENT, never Root's zero ShareRef,
// which names the pseudo-root, a place NFSv3 has no use for and a host call
// would reach without the minimums. Overturned if the service refuses a host
// call's zero ShareRef itself.
func (h *Handlers) mnt(ctx context.Context, r *core.Request, a mntArgs) (mntRes, error) {
	if a.Path == "" {
		return mntRes{}, vfs.ErrNotFound
	}
	fh, info, err := h.VFS.Root(ctx, r.Call, vfs.ShareRef{Path: a.Path})
	if err != nil {
		return mntRes{}, err
	}

	return mntRes{OK: &mntOK{Handle: fh, Flavors: flavorNumbers(info.Flavors)}}, nil
}

// flavorNumbers is each flavour by its RPC number: AUTH_NONE 0, AUTH_SYS 1
// (RFC 5531 Appendix A), and the Kerberos V5 pseudo-flavours 390003 to
// 390005 by service (RFC 2623 section 2.2). FlavorNTLM has no RPC number and
// is left out, as is a flavour this table does not know.
func flavorNumbers(fs []vfs.AuthFlavor) []uint32 {
	out := make([]uint32, 0, len(fs))
	for _, f := range fs {
		if n, ok := rpcFlavor[f]; ok {
			out = append(out, n)
		}
	}

	return out
}

// rpcFlavor is each flavour with an RPC number, by it.
var rpcFlavor = map[vfs.AuthFlavor]uint32{
	vfs.FlavorNone:  wire.AuthNone,
	vfs.FlavorSys:   wire.AuthSys,
	vfs.FlavorKrb5:  wire.AuthKrb5,
	vfs.FlavorKrb5i: wire.AuthKrb5i,
	vfs.FlavorKrb5p: wire.AuthKrb5p,
}
