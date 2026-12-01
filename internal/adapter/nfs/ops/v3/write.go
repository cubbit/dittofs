package v3

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The stable_how values (RFC 1813 section 3.3.7).
const (
	unstable = 0
	dataSync = 1
	fileSync = 2
)

// stableHow is stable_how: a value past FILE_SYNC selects no arm, so it fails
// decoding, GARBAGE_ARGS, never a default.
type stableHow struct {
	How uint32   `xdr:"union"`
	_   struct{} `xdr:"case=0"` // UNSTABLE
	_   struct{} `xdr:"case=1"` // DATA_SYNC
	_   struct{} `xdr:"case=2"` // FILE_SYNC
}

// write3Args is WRITE3args (RFC 1813 section 3.3.7): its data a slice of the
// receive buffer, never a copy (RFC 20 section 5.3), at most wtmax, 1 MiB.
type write3Args struct {
	File   nfsFH3
	Offset uint64
	Count  uint32
	Stable stableHow
	Data   []byte `xdr:"max=1048576"`
}

// write3Res is WRITE3res past its status: the file's wcc_data, both arms',
// then WRITE3resok's own fields on a success.
type write3Res struct {
	FileWcc wccData
	Ok      *write3ResOk `xdr:"arm"`
}

// write3ResOk is WRITE3resok past its wcc_data.
type write3ResOk struct {
	Count     uint32
	Committed stableHow
	Verf      [8]byte
}

// stabilities is each stable_how as the service's Stability.
var stabilities = [...]vfs.Stability{unstable: vfs.Unstable, dataSync: vfs.DataSync, fileSync: vfs.FileSync}

// write answers WRITE: one Write of count bytes of the data through the
// anonymous open, at the stability asked, its WCC as wcc_data and its
// verifier passed through (RFC 21 section 9.1). An unstable write is
// answered UNSTABLE, and the client sends a COMMIT later; DATA_SYNC and
// FILE_SYNC are both a stable write, answered FILE_SYNC, since the service
// waits for the same sync for both. A stable write whose sync may have lost
// it is ErrDelay (DelayCommit), NFS3ERR_JUKEBOX, which the client resends,
// never success. Data shorter than its count is ErrInvalid, NFS3ERR_INVAL;
// bytes past the count are not written.
//
// decision: an offset plus count past the largest file, 2^63 - 1 bytes, is
// NFS3ERR_FBIG, and data shorter than its count NFS3ERR_INVAL, both refused
// here before any call, as GARBAGE_ARGS is, and never converted to a negative
// int64; a caller the share refuses therefore learns its write was malformed
// before it learns it was refused. Judge them after admission if the service
// comes to take an unsigned offset.
func (h *Handlers) write(ctx context.Context, r *core.Request, a write3Args) (write3Res, error) {
	if uint64(len(a.Data)) < uint64(a.Count) {
		return write3Res{}, vfs.ErrInvalid
	}
	if a.Offset > math.MaxInt64-uint64(a.Count) {
		return write3Res{}, errFBig
	}
	fh, _ := a.File.handle()
	st := stabilities[a.Stable.How]
	w, err := h.VFS.Write(ctx, r.Call, vfs.Anonymous(fh), int64(a.Offset), a.Data[:a.Count], st)
	if err != nil {
		return write3Res{}, err
	}
	d, err := h.wcc(ctx, w.WCC)
	if err != nil {
		return write3Res{}, err
	}
	committed := uint32(fileSync)
	if st == vfs.Unstable {
		committed = unstable
	}
	return write3Res{FileWcc: d, Ok: &write3ResOk{Count: uint32(w.N), Committed: stableHow{How: committed}, Verf: w.Verifier}}, nil
}
