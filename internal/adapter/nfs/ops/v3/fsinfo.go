package v3

import (
	"context"
	"math"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// procFsinfo is FSINFO's procedure number (RFC 1813 section 3.3).
const procFsinfo uint32 = 19

// FSINFO's sizes, fixed and not a setting (RFC 21 section 2.3): 1 MiB for a
// read or write, preferred and most, 64 KiB for a directory read, a multiple
// of 4 KiB, and files of at most 2^63 - 1 bytes.
const (
	transferSize = 1 << 20
	dirReadSize  = 64 << 10
	transferMult = 4 << 10
	maxFileSize  = math.MaxInt64
)

// FSINFO's properties bits (RFC 1813 section 3.3.19).
const (
	fsf3Link        = 0x0001
	fsf3Symlink     = 0x0002
	fsf3Homogeneous = 0x0008
	fsf3CanSetTime  = 0x0010
)

// fsinfo3Res is FSINFO3res past its status: post_op_attr in both arms, then
// FSINFO3resok's limits on a success.
type fsinfo3Res struct {
	ObjAttributes *fattr3
	Ok            *fsinfo3ResOk `xdr:"arm"`
}

// fsinfo3ResOk is FSINFO3resok past its post_op_attr (RFC 1813 section
// 3.3.19).
type fsinfo3ResOk struct {
	Rtmax, Rtpref, Rtmult uint32
	Wtmax, Wtpref, Wtmult uint32
	Dtpref                uint32
	Maxfilesize           uint64
	TimeDelta             nfstime3
	Properties            uint32
}

// fsinfo answers FSINFO: section 2.3's sizes, and the share's time
// granularity and hard links from one StatFS of the handle, so a stale
// handle is NFS3ERR_STALE.
//
// ponytail: the transfer sizes are constants, 1 MiB whatever the client's
// link or the node's buffers; RFC 21 section 2.3 fixes them. Derive them from
// the transfer class's capacity if that ever becomes a setting.
func (h *Handlers) fsinfo(ctx context.Context, r *core.Request, a fsroot3Args) (fsinfo3Res, error) {
	fh, _ := a.Object.handle()
	info, err := h.VFS.StatFS(ctx, r.Call, fh)
	if err != nil {
		return fsinfo3Res{}, err
	}
	return fsinfo3Res{Ok: newFsinfo3(info.Capabilities)}, nil
}

// newFsinfo3 is FSINFO3resok for a share that can carry c.
func newFsinfo3(c vfs.Capabilities) *fsinfo3ResOk {
	props := uint32(fsf3Symlink | fsf3Homogeneous | fsf3CanSetTime)
	if c.Links {
		props |= fsf3Link
	}
	return &fsinfo3ResOk{
		Rtmax: transferSize, Rtpref: transferSize, Rtmult: transferMult,
		Wtmax: transferSize, Wtpref: transferSize, Wtmult: transferMult,
		Dtpref:      dirReadSize,
		Maxfilesize: maxFileSize,
		TimeDelta:   nfstime3{Seconds: uint32(min(c.TimeGranularity/time.Second, math.MaxUint32)), Nseconds: uint32(c.TimeGranularity % time.Second)},
		Properties:  props,
	}
}
