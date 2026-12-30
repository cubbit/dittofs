package ops

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// flushRequest is MS-SMB2 2.2.17's FLUSH request.
type flushRequest struct {
	_                uint16 `smb2:"size=24"`
	_                uint16
	_                uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
}

// flushResponse is MS-SMB2 2.2.18's FLUSH response.
type flushResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// flush puts the whole of an open's file on stable storage (MS-SMB2
// 3.3.5.11). An open that can neither write nor append, or on a directory add
// a file or a directory, which are the same bits, may not.
//
// decision: a file the service refuses to sync for its type, a directory or a
// symbolic link, is answered success: it has no content, and each change of it
// was committed before its own reply. Overturned if either comes to hold
// content that is staged.
func (h *Handlers) flush(ctx context.Context, r *core.Request, a flushRequest) (flushResponse, error) {
	s := r.State.(*protocol.State)
	open, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	if err != nil {
		return flushResponse{}, err
	}
	if open.Pipe != nil {
		return flushResponse{}, nil // each write was handed on before its own reply
	}
	if open.Access&(vfs.WriteData|vfs.AppendData) == 0 {
		return flushResponse{}, vfs.ErrAccess
	}
	var noContent *vfs.TypeError
	if _, err := h.VFS.Commit(ctx, r.Call, open.Ref, 0, 0); err != nil && !errors.As(err, &noContent) {
		return flushResponse{}, afterCall(s, open, err)
	}
	return flushResponse{}, nil
}
