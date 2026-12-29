package ioctl

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
)

// snapshotList is MS-SMB2 2.2.32.2's SRV_SNAPSHOT_ARRAY with no snapshot.
type snapshotList struct {
	Count     uint32 `smb2:""` // NumberOfSnapShots
	Returned  uint32 // NumberOfSnapShotsReturned
	ArraySize uint32 // SnapShotArraySize
	_         uint32 // the array's end, padded
}

const (
	snapshotListLen = 16
	// noSnapshots is the ArraySize of no snapshot: the null that ends the
	// array, as Windows and Samba count it (MS-SMB2 3.3.5.15.1).
	noSnapshots = 2
)

// snapshots answers FSCTL_SRV_ENUMERATE_SNAPSHOTS (MS-SMB2 3.3.5.15.1).
//
// ponytail: it lists none, whatever the service answers, since no share has a
// snapshot yet. Encode their tokens once the service returns one.
func (h *Handlers) snapshots(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	if c.Room < snapshotListLen {
		return nil, fmt.Errorf("%w: a snapshot list with room for %d bytes", core.ErrDecode, c.Room)
	}
	if _, err := h.VFS.Snapshots(ctx, r.Call, c.Open.Ref.Handle); err != nil {
		return nil, err
	}
	var out resources.Buf
	err := (&snapshotList{ArraySize: noSnapshots}).EncodeWire(r.Version, &out)
	return out.B, err
}
