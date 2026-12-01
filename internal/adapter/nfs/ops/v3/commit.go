package v3

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// commit3Args is COMMIT3args (RFC 1813 section 3.3.21): a count of 0 commits
// to the file's end.
type commit3Args struct {
	File   nfsFH3
	Offset uint64
	Count  uint32
}

// commit3Res is COMMIT3res past its status: the file's wcc_data, both arms',
// then the verifier on a success.
type commit3Res struct {
	FileWcc wccData
	Ok      *commit3ResOk `xdr:"arm"`
}

// commit3ResOk is COMMIT3resok past its wcc_data.
type commit3ResOk struct {
	Verf [8]byte
}

// commit answers COMMIT: one Commit of the range through the anonymous open,
// its verifier passed through. A loss of unstable writes reaches the client
// as a verifier other than their WRITEs', with success, so it resends them,
// never as an error (RFC 21 section 9.1). Its wcc_data is absent, since
// Commit answers no File.
//
// decision: an offset plus count past 2^63 - 1 is ErrInvalid, NFS3ERR_INVAL,
// refused here before any call, as GARBAGE_ARGS is, and never converted to a
// negative int64; a caller the share refuses therefore learns its range was
// malformed first. Judge it after admission if the service comes to take an
// unsigned offset.
func (h *Handlers) commit(ctx context.Context, r *core.Request, a commit3Args) (commit3Res, error) {
	if a.Offset > math.MaxInt64-uint64(a.Count) {
		return commit3Res{}, vfs.ErrInvalid
	}
	fh, _ := a.File.handle()
	v, err := h.VFS.Commit(ctx, r.Call, vfs.Anonymous(fh), int64(a.Offset), int64(a.Count))
	if err != nil {
		return commit3Res{}, err
	}
	return commit3Res{Ok: &commit3ResOk{Verf: v}}, nil
}
