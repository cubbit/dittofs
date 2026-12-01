package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// getfhRes is GETFH4res past its status: GETFH4resok on a success, its fail
// arm void (RFC 8881 section 18.8).
type getfhRes struct {
	Ok *getfhResOk `xdr:"arm"`
}

// getfhResOk is GETFH4resok: the current filehandle, at most NFS4_FHSIZE.
type getfhResOk struct {
	Object []byte `xdr:"max=128"`
}

// getFH answers the current filehandle as it was set, with no call to the
// service (RFC 20 section 4.10). Its row needs a current filehandle, so core
// has refused the request where there is none.
func getFH(_ context.Context, r *core.Request, _ void) (getfhRes, error) {
	return getfhRes{Ok: &getfhResOk{Object: r.State.(*protocol.State).Cur.FH}}, nil
}
