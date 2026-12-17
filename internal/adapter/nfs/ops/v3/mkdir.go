package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// mkdir3Args is MKDIR3args (RFC 1813 section 3.3.9).
type mkdir3Args struct {
	Where      diropargs3
	Attributes sattr3
}

// mkdir answers MKDIR: the sattr3 translated, its uid and gid as spellings, then one
// Create of a directory, the name as sent.
func (h *Handlers) mkdir(ctx context.Context, r *core.Request, a mkdir3Args) (diropres3, error) {
	attrs, owners, err := attrChange(a.Attributes)
	if err != nil {
		return diropres3{}, err
	}
	dir, _ := a.Where.Dir.handle()
	res, err := h.VFS.Create(ctx, r.Call, dir, a.Where.Name, vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: attrs, Owners: owners})
	if err != nil {
		return diropres3{}, err
	}
	return h.made(ctx, res)
}
