package ioctl

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
)

// objectIDResponse is MS-FSCC 2.1.3.1's FILE_OBJECTID_BUFFER.
type objectIDResponse struct {
	ObjectID      [16]byte `smb2:""`
	BirthVolumeID [16]byte
	BirthObjectID [16]byte
	_             [16]byte // DomainId, always zero
}

const objectIDLen = 64

// objectID answers FSCTL_GET_OBJECT_ID and FSCTL_CREATE_OR_GET_OBJECT_ID
// (MS-FSA 2.1.5.10.1): the file's 128-bit ID, which every file has from its
// birth, on the volume whose ID is the share's.
func (h *Handlers) objectID(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	if c.Room < objectIDLen {
		return nil, fmt.Errorf("%w: an object ID with room for %d bytes", core.ErrDecode, c.Room)
	}
	f, err := h.VFS.GetAttr(ctx, r.Call, c.Open.Ref.Handle)
	if err != nil {
		return nil, err
	}
	tree := r.State.(*protocol.State).Tree
	id := translate.FileID128(tree.FileIDHigh, f.Number)
	var out resources.Buf
	err = (&objectIDResponse{ObjectID: id, BirthVolumeID: tree.Share, BirthObjectID: id}).EncodeWire(r.Version, &out)
	return out.B, err
}
