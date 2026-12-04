package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// The sizes LISTXATTRS4resok's encoding is counted in against lxa_maxcount
// (RFC 8276 section 8.4.4): its cookie, the names' count and eof, and one
// name's length word.
const (
	listxattrsFixed = wire.XDRHyper + wire.LengthLen + wire.XDRUnit // lxr_cookie, lxr_names' count, lxr_eof
	xattrKeyMin     = wire.LengthLen + wire.XDRUnit                 // a name of one byte, padded
	// maxListedNames is the most names one reply can carry: names of one
	// byte filling RFC 21 section 2.3's transfer size.
	maxListedNames = transferSize / xattrKeyMin
	// maxListedName is the longest name a reply carries: the store's bound
	// on an extended attribute's name, Linux's XATTR_NAME_MAX, past which
	// SetXattr refuses a name, so none is stored.
	maxListedName = 255
)

// listxattrsArgs is LISTXATTRS4args (RFC 8276 section 8.4.4): where to start,
// and the most bytes of LISTXATTRS4resok the client takes.
type listxattrsArgs struct {
	Cookie   uint64
	MaxCount uint32
}

// listxattrsRes is LISTXATTRS4res past its status: LISTXATTRS4resok on a
// success, its fail arm void.
type listxattrsRes struct {
	Ok *listxattrsResOk `xdr:"arm"`
}

// listxattrsResOk is LISTXATTRS4resok: the cookie to resume from, the names
// and whether they reach the list's end.
type listxattrsResOk struct {
	Cookie uint64
	Names  []listedName `xdr:"max=131072"` // maxListedNames
	EOF    bool
}

// listedName is one xattrkey4 a LISTXATTRS answers.
type listedName struct {
	Name []byte `xdr:"max=255"` // maxListedName
}

// listxattrs is one Xattrs of the current filehandle, answering the names
// from the cookie on that fit lxa_maxcount, in Xattrs' byte order, and the
// cookie of the name after them. The cookie is a name's index in that order,
// 0 the first; one at or past the list's end answers no name at its end, and
// a first name, or the result's fixed fields, that lxa_maxcount cannot hold
// is errTooSmallList, NFS4ERR_TOOSMALL (RFC 8276 section 8.4.4, RFC 21
// Appendix D).
//
// decision: a cookie past the list's end is an empty page at its end, never
// NFS4ERR_BAD_COOKIE, since a removal between two pages moves a valid cookie
// there and RFC 8276 asks the server not to fail a listing for it.
//
// ponytail: the cookie is an index, so a set or removal between two pages can
// repeat or skip one name, or end the listing early; the store holds at most
// 128 xattrs a file, so a listing rarely takes a second page. Make the cookie
// the last name's digest once a client is seen paging a list that changes.
func (h *Handlers) listxattrs(ctx context.Context, r *core.Request, a listxattrsArgs) (listxattrsRes, error) {
	room := int64(a.MaxCount) - listxattrsFixed
	if room < 0 {
		return listxattrsRes{}, errTooSmallList
	}
	xs, err := h.VFS.Xattrs(ctx, r.Call, r.State.(*protocol.State).Cur.FH)
	if err != nil {
		return listxattrsRes{}, err
	}
	ok := &listxattrsResOk{Cookie: a.Cookie, EOF: true}
	if a.Cookie >= uint64(len(xs)) {
		return listxattrsRes{Ok: ok}, nil
	}
	for _, x := range xs[a.Cookie:] {
		n := int64(wire.LengthLen + (len(x.Name)+wire.XDRUnit-1)&^(wire.XDRUnit-1))
		if n > room {
			if len(ok.Names) == 0 {
				return listxattrsRes{}, errTooSmallList
			}
			ok.EOF = false
			break
		}
		room -= n
		ok.Names = append(ok.Names, listedName{Name: x.Name})
	}
	ok.Cookie = a.Cookie + uint64(len(ok.Names))
	return listxattrsRes{Ok: ok}, nil
}

// listxattrsBound is LISTXATTRS's reply bound: lxa_maxcount as sent, the
// room ignored.
//
// decision: lxa_maxcount is not clamped to the room, as a READ's count is:
// its floor is one name, not one byte, and a name's size is not known before
// the listing is read, so a count too small for one would fail an operation
// whose own count fits, NFS4ERR_TOOSMALL. The ceiling: a COMPOUND whose
// LISTXATTRS, with the operations around it, would pass the record cap is
// refused whole. Clamp it here, as a client resumes from its cookie, once a
// client is seen sending one beside an operation whose bound passes the
// cap's header room.
func listxattrsBound(_ *core.Request, a *listxattrsArgs, _ int) (int, bool) {
	return int(a.MaxCount), true
}
