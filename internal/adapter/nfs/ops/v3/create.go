package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The createmode3 values (RFC 1813 section 3.3.8).
const (
	createUnchecked = 0
	createGuarded   = 1
	createExclusive = 2
)

// create3Args is CREATE3args (RFC 1813 section 3.3.8).
type create3Args struct {
	Where diropargs3
	How   createhow3
}

// createhow3 is createhow3: UNCHECKED and GUARDED each carry a sattr3, in an
// arm of its own, and EXCLUSIVE the client's createverf3. A createmode3 past
// EXCLUSIVE selects no arm, so it fails decoding, GARBAGE_ARGS.
type createhow3 struct {
	Mode      uint32  `xdr:"union"`
	Unchecked sattr3  `xdr:"case=0"`
	Guarded   sattr3  `xdr:"case=1"`
	Verf      [8]byte `xdr:"case=2"`
}

// create answers CREATE: one Create of a regular file, the name as sent.
// UNCHECKED is CreateArgs.Unchecked, so a name holding a regular file answers
// it, its size alone set; GUARDED a plain create, ErrExist on a name held;
// EXCLUSIVE the verifier as CreateArgs.Verifier, which the store keeps as the
// file's create verifier, never in a time, so a retry with it answers the
// file and another verifier NFS3ERR_EXIST. EXCLUSIVE carries no attributes:
// the client sets them with a SETATTR after.
//
// decision: UNCHECKED is CreateArgs.Unchecked, one call, rather than a
// Create then a Lookup of the name it found taken, which would be two calls
// and the adapter deciding.
func (h *Handlers) create(ctx context.Context, r *core.Request, a create3Args) (diropres3, error) {
	ca := vfs.CreateArgs{Kind: vfs.CreateRegular}
	switch a.How.Mode {
	case createUnchecked, createGuarded:
		s := a.How.Guarded
		if a.How.Mode == createUnchecked {
			s, ca.Unchecked = a.How.Unchecked, true
		}
		attrs, owners, err := attrChange(s)
		if err != nil {
			return diropres3{}, err
		}
		ca.Attrs, ca.Owners = attrs, owners
	case createExclusive:
		ca.Verifier = &a.How.Verf
	}
	dir, _ := a.Where.Dir.handle()
	res, err := h.VFS.Create(ctx, r.Call, dir, a.Where.Name, ca)
	if err != nil {
		return diropres3{}, err
	}
	return h.made(ctx, res)
}
