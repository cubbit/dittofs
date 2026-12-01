package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// putfhArgs is PUTFH4args (RFC 8881 section 18.19): a filehandle of at most
// NFS4_FHSIZE, 128 bytes (RFC 21 section 7.1).
type putfhArgs struct {
	Object []byte `xdr:"max=128"`
}

// putFH makes the filehandle the client sent the current one, unparsed, with
// no call to the service: the next operation's call admits it, and a stale or
// refused handle is reported there (RFC 20 section 4.10). The handle is a
// slice of the request's record, which core keeps for the request's life.
func putFH(_ context.Context, r *core.Request, a putfhArgs) (void, error) {
	protocol.SetFH(r, a.Object)
	return void{}, nil
}

// putFHHandle is the filehandle PUTFH's arguments name, which core hands the
// service to learn a draining request's move target.
func putFHHandle(a *putfhArgs) (vfs.Handle, bool) { return a.Object, true }
