package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// nverify answers NVERIFY: NFS4_OK where the attributes sent are not the
// file's, NFS4ERR_SAME where they are, compared as VERIFY compares them (RFC
// 8881 section 18.15).
func (h *Handlers) nverify(ctx context.Context, r *core.Request, a verifyArgs) (void, error) {
	same, err := h.same(ctx, r, &a.Attrs)
	if err == nil && same {
		err = errAttrsSame
	}
	return void{}, err
}
