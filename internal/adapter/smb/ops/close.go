package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// closePostQuery is SMB2_CLOSE_FLAG_POSTQUERY_ATTRIB: the client asks for the
// file's attributes, and the reply has them (MS-SMB2 2.2.15).
const closePostQuery = 0x0001

// closeRequest is MS-SMB2 2.2.15's CLOSE request.
type closeRequest struct {
	_                uint16 `smb2:"size=24"`
	Flags            uint16
	_                uint32
	FileIDPersistent uint64
	FileIDVolatile   uint64
}

// closeResponse is MS-SMB2 2.2.16's CLOSE response, whose attributes mean
// something only when its Flags carry the request's.
type closeResponse struct {
	_              uint16 `smb2:"size=60"`
	Flags          uint16
	_              uint32
	CreationTime   uint64
	LastAccessTime uint64
	LastWriteTime  uint64
	ChangeTime     uint64
	AllocationSize uint64
	EndOfFile      uint64
	FileAttributes uint32
}

// close closes an open and takes it out of the session's table (MS-SMB2
// 3.3.5.10). The attributes are read before the Close, which may delete the
// file, and ones that cannot be read are left out of the reply and stop
// nothing. An open whose Close failed keeps its entry, for the next CLOSE or
// the session's end, unless the service no longer has it. A named pipe has no
// attributes, and one a concurrent CLOSE closed first is gone.
func (h *Handlers) close(ctx context.Context, r *core.Request, a closeRequest) (closeResponse, error) {
	s := r.State.(*protocol.State)
	open, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	if err != nil {
		return closeResponse{}, err
	}
	if open.Pipe != nil {
		if !open.Pipe.Close() {
			return closeResponse{}, errFileClosed
		}
		s.Files.Remove(open.ID)
		return closeResponse{}, nil
	}
	var out closeResponse
	if a.Flags&closePostQuery != 0 {
		if file, err := h.VFS.GetAttr(ctx, r.Call, open.Ref.Handle); err == nil {
			f := translate.SMBFileInfo(file)
			out = closeResponse{
				Flags:        closePostQuery,
				CreationTime: f.CreationTime, LastAccessTime: f.LastAccessTime, LastWriteTime: f.LastWriteTime, ChangeTime: f.ChangeTime,
				AllocationSize: f.AllocationSize, EndOfFile: f.EndOfFile, FileAttributes: f.Attributes,
			}
		}
	}
	if _, err := h.VFS.Close(ctx, r.Call, open.Ref, vfs.Seqs{}); err != nil {
		return closeResponse{}, afterCall(s, open, err)
	}
	s.Files.Remove(open.ID)
	return out, nil
}
