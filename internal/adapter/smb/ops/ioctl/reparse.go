package ioctl

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// reparseLen is the most bytes a symbolic link's reparse data takes.
const reparseLen = wire.SymlinkLen + wire.SymlinkCodeUnitLen*translate.MaxTarget

// getReparse answers FSCTL_GET_REPARSE_POINT (MS-FSCC 2.3.27, MS-FSA
// 2.1.5.10.14): a symbolic link's target, cut to the client's room. No other
// file is a reparse point. The request has no input, so any sent is ignored,
// and it asks no right of the open, as its control code says.
func (h *Handlers) getReparse(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	f, err := h.VFS.GetAttr(ctx, r.Call, c.Open.Ref.Handle)
	if err != nil {
		return nil, err
	}
	if f.Type != vfs.TypeSymlink {
		return nil, ErrNotReparsePoint
	}
	if c.Room < wire.ReparseHeaderLen {
		return nil, TooSmall(wire.ReparseHeaderLen)
	}
	var link wire.Symlink
	if link.Target, link.Relative, err = translate.TargetToSMB(f.Target, r.State.(*protocol.State).Tree.Names); err != nil {
		return nil, err
	}
	var out resources.Buf
	if err := link.EncodeWire(r.Version, &out); err != nil {
		return nil, err
	}
	if uint64(len(out.B)) > uint64(c.Room) {
		return out.B[:c.Room], ErrReparseCut
	}
	return out.B, nil
}
