package v3

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readdir3Args is READDIR3args (RFC 1813 section 3.3.16).
type readdir3Args struct {
	Dir        nfsFH3
	Cookie     uint64
	Cookieverf uint64 // cookieverf3: its 8 bytes are one big-endian hyper's
	Count      uint32
}

// readdir3Res is READDIR3res past its status: the directory's post_op_attr,
// both arms', then READDIR3resok's own fields on a success.
type readdir3Res struct {
	DirAttributes *fattr3
	Ok            *readdir3ResOk `xdr:"arm"`
}

// readdir3ResOk is READDIR3resok past its post_op_attr: the verifier, then
// dirlist3, its entries a linked list bounded as a 1 MiB reply of the least
// entries holds, 24 bytes each.
type readdir3ResOk struct {
	Cookieverf uint64
	Entries    []entry3 `xdr:"list,max=43690"`
	EOF        bool
}

// entry3 is entry3, its nextentry the list's own link.
type entry3 struct {
	FileID uint64
	Name   []byte `xdr:"max=4096"`
	Cookie uint64
}

// readdirFixed is a READDIR or READDIRPLUS resok's bytes but its entries':
// the directory's attributes, present, the verifier, the list's end and eof.
const readdirFixed = 4 + 84 + 8 + 4 + 4

// entry3Min is the smallest entry3 with its link: no name.
const entry3Min = 24

// errBadCookie refuses a cookie verifier other than the share's:
// NFS3ERR_BAD_COOKIE. errTooSmall refuses a count whose reply cannot hold
// its fixed bytes, or the first entry and the collision chain it is in:
// NFS3ERR_TOOSMALL.
var (
	errBadCookie = errors.New("nfs3: a cookie verifier of another share")
	errTooSmall  = errors.New("nfs3: a count too small for the first entries")
)

// readdirBound is READDIR's Bound: count, clamped to rtmax and to room, sizes
// the reply, which a failure's attributes alone never pass. A count past the
// record is clamped, not refused (RFC 21 section 2.3).
func readdirBound(_ *core.Request, a *readdir3Args, room int) (int, bool) {
	return countBound(&a.Count, room)
}

// countBound clamps count to rtmax and to room, a multiple of four, and
// answers the reply's bound at that count; a room that cannot hold a
// listing's fixed bytes is not ok.
func countBound(count *uint32, room int) (int, bool) {
	if room < readdirFixed {
		return readdirFixed, false
	}
	*count = min(*count, uint32(min(room, rtmax))&^3)
	return max(int(*count), readdirFixed), true
}

// entry3Size is e's entry3 with its link.
func entry3Size(e vfs.DirEntry) int { return entry3Min + (len(e.Name)+3)&^3 }

// readdir answers READDIR: the directory's GetAttr, for its attributes and
// the share's verifier, then its entries from the cookie, as listing reads
// them, fitted by translate.Fit to count at a chain's end. Each entry's
// fileid is its Number and its cookie its Cursor.
//
// A count below the resok's fixed bytes is NFS3ERR_TOOSMALL before anything
// is read: the count covers all of the reply's XDR (RFC 1813 section 3.3.16).
//
// ponytail: the ask is count over the smallest entry3, a name of no bytes,
// so the longer the names the more entries are read and never sent: a 1 MiB
// count asks 43,690 entries, of which 3,744 of 255-byte names fit. Size the
// ask from the names seen when a profile shows the extra reads.
func (h *Handlers) readdir(ctx context.Context, r *core.Request, a readdir3Args) (readdir3Res, error) {
	if int(a.Count) < readdirFixed {
		return readdir3Res{}, errTooSmall
	}
	dir, _ := a.Dir.handle()
	l, err := h.listing(ctx, r.Call, dir, a.Cookie, a.Cookieverf, max(1, int(a.Count)/entry3Min), 0)
	var res readdir3Res
	if res.DirAttributes, err = h.listed(ctx, l, err); err != nil {
		return res, err
	}
	n := translate.Fit(l.entries, int(a.Count)-readdirFixed, entry3Size)
	if n == 0 && len(l.entries) > 0 {
		return res, errTooSmall
	}
	ok := &readdir3ResOk{Cookieverf: l.verf, EOF: l.eof && n == len(l.entries), Entries: make([]entry3, n)}
	for i, e := range l.entries[:n] {
		ok.Entries[i] = entry3{FileID: e.Number, Name: e.Name, Cookie: uint64(e.Cursor)}
	}
	res.Ok = ok
	return res, nil
}
