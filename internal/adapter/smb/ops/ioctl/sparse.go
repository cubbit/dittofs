package ioctl

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// setSparse answers FSCTL_SET_SPARSE (MS-FSA 2.1.5.10.38): it sets the file's
// sparse marker, or clears it where the first byte of the input, MS-FSCC's
// FILE_SET_SPARSE_BUFFER, is 0. No input sets it, and what follows the byte is
// not read.
//
// decision: a clear leaves the file's holes, where MS-FSA fills them, since any
// file may have holes here (RFC 22 §9.3). Overturned if a client is found that
// clears the marker to reserve space.
//
// decision: an open that may write data and not attributes, which MS-FSA lets
// set the marker, is judged by its caller's own rights on the file, so the
// file's owner may and another needs write attributes (RFC 7 §7.7). Overturned
// if a client is found that copies into another's file so.
func (h *Handlers) setSparse(ctx context.Context, r *core.Request, c Call) ([]byte, error) {
	flag := vfs.FlagSparse
	if len(c.Input) > 0 && c.Input[0] == 0 {
		flag = 0
	}
	t := vfs.Target{H: c.Open.Ref.Handle, Open: &c.Open.Ref}
	if c.Open.Access&vfs.WriteAttributes == 0 && c.Open.Access&(vfs.WriteData|vfs.AppendData) != 0 {
		t.Open = nil
	}
	_, err := h.VFS.SetAttr(ctx, r.Call, t,
		vfs.AttrChange{Attrs: vfs.Attrs{}.WithFlagsIn(flag, vfs.FlagSparse)})
	return nil, err
}
