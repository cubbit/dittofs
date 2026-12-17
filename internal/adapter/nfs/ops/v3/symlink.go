package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// symlink3Args is SYMLINK3args (RFC 1813 section 3.3.10).
type symlink3Args struct {
	Where   diropargs3
	Symlink symlinkdata3
}

// symlinkdata3 is symlinkdata3: the link's attributes and its target, an
// nfspath3 capped as READLINK's is.
type symlinkdata3 struct {
	SymlinkAttributes sattr3
	SymlinkData       []byte `xdr:"max=4096"`
}

// symlink answers SYMLINK: the sattr3 translated, its uid and gid as spellings, then
// one Create of a symlink holding the target byte for byte, the name as sent.
func (h *Handlers) symlink(ctx context.Context, r *core.Request, a symlink3Args) (diropres3, error) {
	attrs, owners, err := attrChange(a.Symlink.SymlinkAttributes)
	if err != nil {
		return diropres3{}, err
	}
	dir, _ := a.Where.Dir.handle()
	ca := vfs.CreateArgs{Kind: vfs.CreateSymlink, Attrs: attrs, Owners: owners, Target: a.Symlink.SymlinkData}
	res, err := h.VFS.Create(ctx, r.Call, dir, a.Where.Name, ca)
	if err != nil {
		return diropres3{}, err
	}
	return h.made(ctx, res)
}
