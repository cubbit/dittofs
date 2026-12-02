package nlm

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// unlock answers UNLOCK: one Unlock of the request's one range under the
// file's anonymous open. NLM's owner merges, so the service releases whatever
// of the range it holds, all, part or none, and the request is answered
// NLM4_GRANTED (RFC 21 section 5.5). A host with no record holds nothing
// here, so its UNLOCK is answered NLM4_GRANTED with no call.
func (h *Handlers) unlock(ctx context.Context, r *core.Request, a nlm4UnlockArgs) (void, error) {
	o, err := owner(a.Lock.Svid, a.Lock.OH)
	if err != nil {
		return void{}, err
	}
	rng, err := lockRange(a.Lock.Offset, a.Lock.Length)
	if err != nil {
		return void{}, err
	}
	return void{}, h.asHost(ctx, r, a.Lock.CallerName, nil, false, func(cl vfs.ClientID) error {
		if cl == 0 {
			return nil
		}
		o.Client = cl
		_, err := h.VFS.Unlock(ctx, r.Call, vfs.Anonymous(a.Lock.FH), &o, []vfs.ByteRange{rng}, vfs.Seqs{}, nil)
		return err
	})
}
