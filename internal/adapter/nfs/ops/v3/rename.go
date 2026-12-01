package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// rename3Args is RENAME3args (RFC 1813 section 3.3.14).
type rename3Args struct {
	From diropargs3
	To   diropargs3
}

// rename3Res is RENAME3res past its status: both arms are the source and
// the target directory's wcc_data.
type rename3Res struct {
	FromdirWcc wccData
	TodirWcc   wccData
}

// rename answers RENAME: one Rename of the names, their bytes as sent,
// replacing what the target name holds, as RFC 1813 has it; each
// directory's wcc_data, its before dropped. The moved file's own change,
// RenameResult.Moved, has no NFSv3 field.
func (h *Handlers) rename(ctx context.Context, r *core.Request, a rename3Args) (rename3Res, error) {
	from, _ := a.From.Dir.handle()
	to, _ := a.To.Dir.handle()
	res, err := h.VFS.Rename(ctx, r.Call, vfs.Target{H: from}, a.From.Name, to, a.To.Name, false)
	if err != nil {
		return rename3Res{}, err
	}
	fd, err := h.wcc(ctx, res.From)
	if err != nil {
		return rename3Res{}, err
	}
	td, err := h.wcc(ctx, res.To)
	if err != nil {
		return rename3Res{}, err
	}
	return rename3Res{FromdirWcc: fd, TodirWcc: td}, nil
}
