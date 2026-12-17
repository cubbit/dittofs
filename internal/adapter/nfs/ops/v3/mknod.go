package v3

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The ftype3 values MKNOD makes (RFC 1813 section 2.6).
const (
	nf3Blk  = 3
	nf3Chr  = 4
	nf3Sock = 6
	nf3Fifo = 7
)

// errBadType refuses a MKNOD of a type it does not make, a regular file, a
// directory or a symlink among them: NFS3ERR_BADTYPE (RFC 1813 section
// 3.3.11).
//
// decision: the type is refused before any call, as GARBAGE_ARGS is, so a
// caller the share refuses learns its type was wrong before it learns it was
// refused; the type is the client's own argument, so it learns nothing of the
// share. Judge it after admission if the service comes to make these types
// through MKNOD's call.
var errBadType = errors.New("nfs3: MKNOD of a type it does not make")

// mknod3Args is MKNOD3args (RFC 1813 section 3.3.11).
type mknod3Args struct {
	Where diropargs3
	What  mknoddata3
}

// mknoddata3 is mknoddata3: a character or block device's attributes and
// numbers, a socket's or a FIFO's attributes, each in an arm of its own, and
// every other ftype3 a void arm, which the handler refuses NFS3ERR_BADTYPE.
type mknoddata3 struct {
	Type uint32      `xdr:"union"`
	Chr  devicedata3 `xdr:"case=4"`
	Blk  devicedata3 `xdr:"case=3"`
	Sock sattr3      `xdr:"case=6"`
	Fifo sattr3      `xdr:"case=7"`
	_    struct{}    `xdr:"default"`
}

// devicedata3 is devicedata3: the device's attributes and its numbers.
type devicedata3 struct {
	DevAttributes sattr3
	Spec          specdata3
}

// mknod answers MKNOD: the sattr3 translated, its uid and gid as spellings, then one
// Create of the type, a device's specdata3 as CreateArgs.Dev, the major in
// its high 32 bits as the service splits it back into File.Device.
func (h *Handlers) mknod(ctx context.Context, r *core.Request, a mknod3Args) (diropres3, error) {
	var ca vfs.CreateArgs
	var s sattr3
	switch w := a.What; w.Type {
	case nf3Chr, nf3Blk:
		d := w.Chr
		ca.Kind = vfs.CreateChar
		if w.Type == nf3Blk {
			d, ca.Kind = w.Blk, vfs.CreateBlock
		}
		s, ca.Dev = d.DevAttributes, uint64(d.Spec.Specdata1)<<32|uint64(d.Spec.Specdata2)
	case nf3Sock:
		s, ca.Kind = w.Sock, vfs.CreateSocket
	case nf3Fifo:
		s, ca.Kind = w.Fifo, vfs.CreateFifo
	default:
		return diropres3{}, errBadType
	}
	attrs, owners, err := attrChange(s)
	if err != nil {
		return diropres3{}, err
	}
	ca.Attrs, ca.Owners = attrs, owners
	dir, _ := a.Where.Dir.handle()
	res, err := h.VFS.Create(ctx, r.Call, dir, a.Where.Name, ca)
	if err != nil {
		return diropres3{}, err
	}
	return h.made(ctx, res)
}
