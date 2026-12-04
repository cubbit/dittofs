package v4

import (
	"bytes"
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
)

// verifyArgs is VERIFY4args and NVERIFY4args (RFC 8881 sections 18.31 and
// 18.15): the attributes to compare with the current filehandle's. Both
// results are a status alone.
type verifyArgs struct {
	Attrs fattr
}

// The refusals VERIFY and NVERIFY answer that no service error stands for: a
// write-only attribute or rdattr_error to compare, NFS4ERR_INVAL (RFC 8881
// sections 18.31.4 and 18.15.4), and the comparison's outcome each refuses,
// attributes that differ for VERIFY, NFS4ERR_NOT_SAME, and attributes that
// match for NVERIFY, NFS4ERR_SAME.
var (
	errNotComparable = errors.New("nfs4: a write-only attribute or rdattr_error to compare")
	errAttrsNotSame  = errors.New("nfs4: attributes that differ from the file's")
	errAttrsSame     = errors.New("nfs4: attributes that match the file's")
)

// attrRdattrError is rdattr_error's number (RFC 8881 section 5.6).
const attrRdattrError = 11

// uncomparable is the attributes no comparison takes: the set-only times,
// mode_set_masked and mode_umask, which no reply carries, and rdattr_error, which reports a listing's failure
// to read an entry and is no attribute of the file.
var uncomparable = maskOf(attrRdattrError, attrTimeAccessSet, attrTimeModifySet, attrModeSetMasked, attrModeUmask)

// verify answers VERIFY: NFS4_OK where the attributes sent are the file's,
// NFS4ERR_NOT_SAME where they are not (RFC 8881 section 18.31).
func (h *Handlers) verify(ctx context.Context, r *core.Request, a verifyArgs) (void, error) {
	same, err := h.same(ctx, r, &a.Attrs)
	if err == nil && !same {
		err = errAttrsNotSame
	}
	return void{}, err
}

// same reports whether sent is the current filehandle's attributes as GETATTR
// writes them: an attribute not served at the request's minor version is
// errAttrNotSupp and an uncomparable one errNotComparable, both before any
// call; then one GetAttr, the attributes sent encoded from it by GETATTR's
// encoder, with its StatFS, Quota and Spell calls, and the two encodings
// compared byte for byte. An owner no scheme spells is written 65534, so a
// 65534 sent for it is the same.
//
// decision: the comparison is of encodings, as knfsd's is, so an attribute
// with two spellings of one value compares unequal: an owner sent as its
// decimal uid on a proven call, which GETATTR writes name@domain, is not the
// same, and a caller with no quota, whose quota attributes GETATTR leaves
// out, never matches one it sends. Padding the client sent is not compared,
// since the value it sent is decoded and encoded again. Overturned if a
// client is seen relying on VERIFY of owner or of a quota attribute.
func (h *Handlers) same(ctx context.Context, r *core.Request, sent *fattr) (bool, error) {
	if err := sent.unsupported(); err != nil {
		return false, err
	}
	if overlaps(sent.Mask, uncomparable) {
		return false, errNotComparable
	}
	fh := r.State.(*protocol.State).Cur.FH
	f, err := h.VFS.GetAttr(ctx, r.Call, fh)
	if err != nil {
		return false, err
	}
	ours, err := h.attrs(ctx, r, sent.Mask, fh, f)
	if err != nil {
		return false, err
	}
	var want, got resources.Buf
	if err := ours.EncodeWire(uint32(r.Version), &want); err != nil {
		return false, err
	}
	if err := sent.EncodeWire(uint32(r.Version), &got); err != nil {
		return false, err
	}
	return bytes.Equal(want.B, got.B), nil
}
