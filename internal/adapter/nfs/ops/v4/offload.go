package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// offload answers OFFLOAD_STATUS and OFFLOAD_CANCEL of any stateid on the
// current filehandle, which their rows need, with
// errBadStateid, mapped NFS4ERR_BAD_STATEID, and makes no call: every COPY is
// answered synchronously and no copy stateid is ever issued, so the stateid
// names nothing (RFC 7862 sections 15.8 and 15.9, RFC 21 section 9.4). It
// holds no service, so it can reach none.
func offload(context.Context, *core.Request, stateid4) (void, error) {
	return void{}, errBadStateid
}
