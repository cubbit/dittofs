package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// cloneArgs is CLONE4args (RFC 7862 section 15.13.1): the source's stateid,
// under the saved filehandle, the destination's, under the current one, the
// two offsets and the count.
type cloneArgs struct {
	SrcStateid stateid4
	DstStateid stateid4
	SrcOffset  uint64
	DstOffset  uint64
	Count      uint64
}

// clone answers CLONE, whose result is its status alone: one Clone of the
// saved filehandle's file into the current one's, its whole range one extent
// as copyCall builds it, answered only once Clone has returned, since a clone
// is atomic (RFC 21 section 9.3). A count of 0 from the source's size exactly
// is answered through Copy with no extent, which Clone has no form of.
func (h *Handlers) clone(ctx context.Context, r *core.Request, a cloneArgs) (void, error) {
	ca, err := h.copyCall(ctx, r, copySpan{a.SrcStateid, a.DstStateid, a.SrcOffset, a.DstOffset, a.Count})
	if err != nil {
		return void{}, err
	}
	if len(ca.Extents) == 0 {
		_, err = h.VFS.Copy(ctx, r.Call, ca)
		return void{}, err
	}
	_, err = h.VFS.Clone(ctx, r.Call, ca)
	return void{}, err
}
