package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// lock answers LOCK: the host connected under the request's NSM state, a new
// one ending its old client as a reboot does, then one Lock of the request's
// one range under the file's anonymous open, a reclaim where reclaim is set.
// A conflict is NLM4_DENIED; a blocking request waits for no callback until
// the waiting-request table exists, and is answered as one that does not
// block.
func (h *Handlers) lock(ctx context.Context, r *core.Request, a nlm4LockArgs) (void, error) {
	req, err := lockReq(&a, false)
	if err != nil {
		return void{}, err
	}
	return void{}, h.asHost(ctx, r, a.Lock.CallerName, &a.State, false, func(cl vfs.ClientID) error {
		req.Owner.Client = cl
		_, err := h.VFS.Lock(ctx, r.Call, vfs.Anonymous(a.Lock.FH), req)
		return err
	})
}
