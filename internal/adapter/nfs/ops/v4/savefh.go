package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// saveFH copies the current filehandle and stateid to the saved ones, with no
// call to the service (RFC 8881 section 18.28, RFC 20 section 4.10). Its row
// needs a current filehandle, so core has refused the request where there is
// none.
func saveFH(_ context.Context, r *core.Request, _ void) (void, error) {
	st := r.State.(*protocol.State)
	st.Saved = st.Cur
	return void{}, nil
}
