package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// link3Args is LINK3args (RFC 1813 section 3.3.15): the file, then the
// directory and name of its new link.
type link3Args struct {
	File nfsFH3
	Link diropargs3
}

// link3Res is LINK3res past its status: both arms are the file's
// post_op_attr and the directory's wcc_data.
type link3Res struct {
	FileAttributes *fattr3
	LinkdirWcc     wccData
}

// link answers LINK: one Link of the name, its bytes as sent, to the file;
// the file's attributes after, and the directory's wcc_data, its before
// as the service returned it.
func (h *Handlers) link(ctx context.Context, r *core.Request, a link3Args) (link3Res, error) {
	file, _ := a.File.handle()
	dir, _ := a.Link.Dir.handle()
	res, err := h.VFS.Link(ctx, r.Call, dir, a.Link.Name, file)
	if err != nil {
		return link3Res{}, err
	}
	attrs, err := h.postOpAttr(ctx, res.File)
	if err != nil {
		return link3Res{}, err
	}
	d, err := h.wcc(ctx, res.Dir)
	if err != nil {
		return link3Res{}, err
	}
	return link3Res{FileAttributes: attrs, LinkdirWcc: d}, nil
}
