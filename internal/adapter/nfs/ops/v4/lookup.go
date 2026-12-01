package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// lookupArgs is LOOKUP4args (RFC 8881 section 18.13): a component4, the
// name's bytes, bounded at RFC 21 section 2.3's transfer size.
type lookupArgs struct {
	Name []byte `xdr:"max=1048576"`
}

// lookup is Lookup of the name in the current filehandle, whose handle,
// a share's or a pseudo directory's alike, becomes the current one; a
// refusal leaves the current filehandle as it was (RFC 21 Appendix D, RFC 20
// section 4.10).
func (h *Handlers) lookup(ctx context.Context, r *core.Request, a lookupArgs) (void, error) {
	if err := checkComponent(a.Name); err != nil {
		return void{}, err
	}
	fh, _, err := h.VFS.Lookup(ctx, r.Call, r.State.(*protocol.State).Cur.FH, a.Name)
	if err != nil {
		return void{}, err
	}
	protocol.SetFH(r, fh)
	return void{}, nil
}

// checkComponent refuses the names the wire spells no file by before any
// call: an empty one errEmptyName and "." or ".." errDotName. Every other
// name is passed through as the client sent it (RFC 21 section 7.3).
//
// decision: the service reads ".." as the parent, and SecInfo of an empty
// name as the directory itself, so a client's LOOKUP of ".." passed through
// would be answered as LOOKUPP, and its SECINFO of "" as SECINFO_NO_NAME's
// current filehandle. An empty name is NFS4ERR_INVAL, as RFC 8881 sections 18.13.3
// and 18.29.3 answer it; "." and "..", which section 18.13.4 gives no
// meaning, are names this server refuses as illegal, NFS4ERR_BADNAME
// (section 15.1.7.2), as knfsd does (from memory). "/" and NUL are passed
// through and refused by the service, since this is the wire's encoding of
// a component, not a name rule. Overturned if the service takes the parent
// and the current filehandle's style as arguments of their own rather than
// as names.
func checkComponent(name []byte) error {
	switch string(name) {
	case "":
		return errEmptyName
	case ".", "..":
		return errDotName
	}
	return nil
}
