package v3

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// procFsstat is FSSTAT's procedure number (RFC 1813 section 3.3).
const procFsstat uint32 = 18

// fsstat3Res is FSSTAT3res past its status: post_op_attr in both arms, then
// FSSTAT3resok's counts on a success.
type fsstat3Res struct {
	ObjAttributes *fattr3
	Ok            *fsstat3ResOk `xdr:"arm"`
}

// fsstat3ResOk is FSSTAT3resok past its post_op_attr (RFC 1813 section
// 3.3.18).
type fsstat3ResOk struct {
	Tbytes, Fbytes, Abytes uint64
	Tfiles, Ffiles, Afiles uint64
	Invarsec               uint32
}

// fsstat answers FSSTAT: one StatFS of the handle, its share-wide or project
// quota as the totals and what is left of them as the free counts, with no
// attributes, which StatFS does not answer.
//
// ponytail: a share with no quota answers 2^63 - 1 as its totals, since
// FilesystemInfo carries no capacity of the journal or the store; report
// their room when RFC 17's FilesystemInfo carries it.
func (h *Handlers) fsstat(ctx context.Context, r *core.Request, a fsroot3Args) (fsstat3Res, error) {
	fh, _ := a.Object.handle()
	info, err := h.VFS.StatFS(ctx, r.Call, fh)
	if err != nil {
		return fsstat3Res{}, err
	}
	tb, fb := room(info.Quota.Hard.Bytes, info.Usage.Bytes)
	tf, ff := room(info.Quota.Hard.Files, info.Usage.Files)
	return fsstat3Res{Ok: &fsstat3ResOk{Tbytes: tb, Fbytes: fb, Abytes: fb, Tfiles: tf, Ffiles: ff, Afiles: ff}}, nil
}

// room is a total and what is left of it: the limit and max(0, limit -
// usage), or 2^63 - 1 and that less usage where the limit is 0, none. Usage
// above a lowered limit leaves 0, never a wrapped count.
func room(limit, usage int64) (total, free uint64) {
	if limit <= 0 {
		limit = math.MaxInt64
	}
	return uint64(limit), uint64(max(limit-max(usage, 0), 0))
}
