package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The nfs_ftype4 values CREATE makes, the discriminants of createtype4's
// arms (RFC 8881 section 18.4.1).
const (
	nf4Dir  = 2
	nf4Blk  = 3
	nf4Chr  = 4
	nf4Lnk  = 5
	nf4Sock = 6
	nf4Fifo = 7
)

// errBadType refuses a CREATE of a type it does not make: a regular file, made
// by OPEN, a named attribute's types and any value nfs_ftype4 does not define,
// NFS4ERR_BADTYPE (RFC 8881 sections 18.4.3 and 15.1.4.1).
//
// decision: the type is refused before any call, so a caller the share refuses
// learns its type was wrong before it learns it was refused; the type is the
// client's own argument, so it learns nothing of the share. Judge it after
// admission if the service comes to refuse the type itself.
var errBadType = errors.New("nfs4: CREATE of a type it does not make")

// createArgs is CREATE4args (RFC 8881 section 18.4): the type and what it
// carries, the new object's name and the attributes it is made with.
type createArgs struct {
	ObjType     createType
	ObjName     []byte `xdr:"max=1048576"` // component4, at RFC 21 section 2.3's transfer size
	CreateAttrs fattr
}

// createType is createtype4: a symbolic link's target, a device's numbers,
// and for every other type nothing, its default arm, which takes the types
// CREATE makes with no data and those it does not make alike, so the
// handler, not the decode, refuses the latter: a decode error would reach
// the client as NFS4ERR_BADXDR.
type createType struct {
	Type     uint32   `xdr:"union"`
	LinkData []byte   `xdr:"case=5,max=1048576"` // NF4LNK: linktext4
	Blk      specData `xdr:"case=3"`             // NF4BLK
	Chr      specData `xdr:"case=4"`             // NF4CHR
	_        struct{} `xdr:"default"`
}

// createRes is CREATE4res past its status: CREATE4resok on a success, its
// fail arm void.
type createRes struct {
	Ok *createResOk `xdr:"arm"`
}

// createResOk is CREATE4resok: the directory's change and the attributes set.
type createResOk struct {
	Cinfo   changeInfo
	Attrset [3]uint32 `xdr:"bitmap,max=8"`
}

// changeInfo is change_info4 (RFC 8881 section 3.3.8): a directory's change
// attribute before and after the operation, which CREATE, LINK, REMOVE and
// RENAME answer.
type changeInfo struct {
	Atomic bool
	Before uint64 // changeid4
	After  uint64 // changeid4
}

// changeOf is the change_info4 of a directory the service answered w for: its
// Version's counter just before and just after, as GETATTR's change reports
// it, and atomic false always, so the client reads the directory again
// rather than patching its cache (RFC 21 sections 9.2 and 11.3).
//
// decision: a before the service did not capture, where it cannot read the
// directory with the change or the caller may not read it, is written 0, and
// an after it could not read is its zero File's 0 likewise, so the client
// compares nothing it could trust and reads the directory again. Overturned
// if a client is seen trusting a 0 before.
func changeOf(w vfs.WCC) changeInfo {
	c := changeInfo{After: w.After.Version.Counter()}
	if w.Before != nil {
		c.Before = w.Before.Version.Counter()
	}
	return c
}

// args is the CreateArgs of the type t names: a directory, a symbolic link
// with its target, a device with its numbers, the major in the high 32 bits
// as the service splits them back into File.Device, a socket or a FIFO; any
// other type errBadType.
func (t *createType) args() (vfs.CreateArgs, error) {
	switch t.Type {
	case nf4Dir:
		return vfs.CreateArgs{Kind: vfs.CreateDir}, nil
	case nf4Lnk:
		return vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: t.LinkData}, nil
	case nf4Blk:
		return vfs.CreateArgs{Kind: vfs.CreateBlock, Dev: dev(t.Blk)}, nil
	case nf4Chr:
		return vfs.CreateArgs{Kind: vfs.CreateChar, Dev: dev(t.Chr)}, nil
	case nf4Sock:
		return vfs.CreateArgs{Kind: vfs.CreateSocket}, nil
	case nf4Fifo:
		return vfs.CreateArgs{Kind: vfs.CreateFifo}, nil
	}
	return vfs.CreateArgs{}, errBadType
}

// devMajorShift is where CreateArgs.Dev holds a device's major number.
const devMajorShift = 32

// dev is a device's specdata4 as CreateArgs.Dev holds it.
func dev(s specData) uint64 { return uint64(s.Specdata1)<<devMajorShift | uint64(s.Specdata2) }

// create is one Create of the name, its bytes as sent, in the current
// filehandle, the new object made the current filehandle: the name checked,
// the type read and the createattrs but size translated as SETATTR translates
// its attributes, their owner strings found, so a refusal of any of them makes
// no Create. The attributes translated are answered as set, the service
// applying each in the create's own transaction (RFC 8881 section 18.4, RFC
// 21 Appendix D).
func (h *Handlers) create(ctx context.Context, r *core.Request, a createArgs) (createRes, error) {
	if err := checkComponent(a.ObjName); err != nil {
		return createRes{}, err
	}
	ca, err := a.ObjType.args()
	if err != nil {
		return createRes{}, err
	}
	// decision: a size in createattrs is neither translated nor answered as
	// set. No type CREATE makes holds content, the service's create sets no
	// size, and attrset names only the attributes set (RFC 8881 section
	// 18.4.3), so leaving it out answers a client truthfully where refusing
	// it would fail a create that can succeed; nor can its value refuse the
	// CREATE, NFS4ERR_FBIG being none of CREATE's errors (RFC 8881 section
	// 15.2, RFC 7530 section 13.2). Overturned if the service comes to set a
	// size at create.
	size := maskOf(attrSize)
	for i := range a.CreateAttrs.Mask {
		a.CreateAttrs.Mask[i] &^= size[i]
	}
	attrs, err := a.CreateAttrs.attrs()
	if err != nil {
		return createRes{}, err
	}
	if ca.Attrs, err = h.attrChange(ctx, r.Call, &a.CreateAttrs, attrs); err != nil {
		return createRes{}, err
	}
	res, err := h.VFS.Create(ctx, r.Call, r.State.(*protocol.State).Cur.FH, a.ObjName, ca)
	if err != nil {
		return createRes{}, err
	}
	protocol.SetFH(r, res.Handle)
	return createRes{Ok: &createResOk{Cinfo: changeOf(res.Dir), Attrset: a.CreateAttrs.Mask}}, nil
}
