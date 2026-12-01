package v3

import (
	"context"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// nfsFH3 is nfs_fh3 (RFC 1813 section 2.5): the service's handle, opaque and
// returned as the service minted it, at most NFS3_FHSIZE, 64 bytes.
type nfsFH3 struct {
	Data []byte `xdr:"max=64"`
}

// handle is the handle's bytes as the service minted them: never parsed here.
func (fh *nfsFH3) handle() (vfs.Handle, bool) { return vfs.Handle(fh.Data), true }

// fsroot3Args is FSSTAT3args, FSINFO3args and PATHCONF3args (RFC 1813
// sections 3.3.18 to 3.3.20): each one handle, which the service admits.
type fsroot3Args struct {
	Object nfsFH3
}

// diropargs3 is diropargs3 (RFC 1813 section 3.3.3): a directory's handle and
// a name in it, its bytes as the client sent them.
//
// decision: a filename3 is capped at 4096 bytes, the cap an nfspath3 also
// takes, so any name under it reaches the service, which refuses one past the
// share's limit NFS3ERR_NAMETOOLONG; only a name past 4096 bytes fails
// decoding, GARBAGE_ARGS. RFC 1813 sets no bound. Raise the cap if a share's
// name limit ever passes it.
type diropargs3 struct {
	Dir  nfsFH3
	Name []byte `xdr:"max=4096"`
}

// diropres3 is the result CREATE, MKDIR, SYMLINK and MKNOD share (RFC 1813
// sections 3.3.8 to 3.3.11): a success's new object and its attributes, then
// on either arm the directory's wcc_data.
type diropres3 struct {
	Ok     *diropres3Ok `xdr:"arm"`
	DirWcc wccData
}

// diropres3Ok is the resok's post_op_fh3 and post_op_attr, the handle always
// present, as the service answered it.
type diropres3Ok struct {
	Obj           *nfsFH3
	ObjAttributes *fattr3
}

// made is the reply to a create the service answered r: the handle as the
// service minted it, the new file's attributes, and the directory's
// wcc_data, its before dropped.
func (h *Handlers) made(ctx context.Context, r vfs.CreateResult) (diropres3, error) {
	attrs, err := h.postOpAttr(ctx, r.File)
	if err != nil {
		return diropres3{}, err
	}
	d, err := h.wcc(ctx, r.Dir)
	if err != nil {
		return diropres3{}, err
	}
	return diropres3{Ok: &diropres3Ok{Obj: &nfsFH3{Data: r.Handle}, ObjAttributes: attrs}, DirWcc: d}, nil
}
