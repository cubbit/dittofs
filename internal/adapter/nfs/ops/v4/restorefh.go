package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// restoreFH makes the saved filehandle and stateid the current ones, with no
// call to the service, and raises NeedsFH, as SetFH does for a filehandle
// put (RFC 8881 section 18.27, RFC 20 section 4.10). With nothing saved it
// refuses before it copies, errNoSavedFH, so the current filehandle is never
// made an empty one.
func restoreFH(_ context.Context, r *core.Request, _ void) (void, error) {
	st := r.State.(*protocol.State)
	if st.Saved.FH == nil {
		return void{}, errNoSavedFH
	}
	st.Cur = st.Saved
	r.Level |= core.NeedsFH
	return void{}, nil
}
