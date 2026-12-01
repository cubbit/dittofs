package v3

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// procPathconf is PATHCONF's procedure number (RFC 1813 section 3.3).
const procPathconf uint32 = 20

// pathconf3Res is PATHCONF3res past its status: post_op_attr in both arms,
// then PATHCONF3resok's limits on a success.
type pathconf3Res struct {
	ObjAttributes *fattr3
	Ok            *pathconf3ResOk `xdr:"arm"`
}

// pathconf3ResOk is PATHCONF3resok past its post_op_attr (RFC 1813 section
// 3.3.20).
type pathconf3ResOk struct {
	Linkmax         uint32
	NameMax         uint32
	NoTrunc         bool
	ChownRestricted bool
	CaseInsensitive bool
	CasePreserving  bool
}

// pathconf answers PATHCONF: the share's name rules from one StatFS of the
// handle, a name past name_max refused rather than cut and chown_restricted
// set.
func (h *Handlers) pathconf(ctx context.Context, r *core.Request, a fsroot3Args) (pathconf3Res, error) {
	fh, _ := a.Object.handle()
	info, err := h.VFS.StatFS(ctx, r.Call, fh)
	if err != nil {
		return pathconf3Res{}, err
	}
	return pathconf3Res{Ok: newPathconf3(info.Capabilities)}, nil
}

// newPathconf3 is PATHCONF3resok for a share that can carry c.
func newPathconf3(c vfs.Capabilities) *pathconf3ResOk {
	return &pathconf3ResOk{
		Linkmax:         math.MaxUint32,
		NameMax:         uint32(max(c.MaxNameBytes, 0)),
		NoTrunc:         true,
		ChownRestricted: true,
		CaseInsensitive: !c.CaseSensitive,
		CasePreserving:  c.CasePreserving,
	}
}
