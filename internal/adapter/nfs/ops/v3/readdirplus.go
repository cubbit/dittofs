package v3

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readdirplus3Args is READDIRPLUS3args (RFC 1813 section 3.3.17).
type readdirplus3Args struct {
	Dir        nfsFH3
	Cookie     uint64
	Cookieverf uint64 // cookieverf3: its 8 bytes are one big-endian hyper's
	Dircount   uint32
	Maxcount   uint32
}

// readdirplus3Res is READDIRPLUS3res past its status: the directory's
// post_op_attr, both arms', then READDIRPLUS3resok's own fields on a success.
type readdirplus3Res struct {
	DirAttributes *fattr3
	Ok            *readdirplus3ResOk `xdr:"arm"`
}

// readdirplus3ResOk is READDIRPLUS3resok past its post_op_attr: the
// verifier, then dirlistplus3, its entries a linked list bounded as a 1 MiB
// reply of the least entries holds, 32 bytes each.
type readdirplus3ResOk struct {
	Cookieverf uint64
	Entries    []entryplus3 `xdr:"list,max=32768"`
	EOF        bool
}

// entryplus3 is entryplus3, its nextentry the list's own link: an entry3's
// fields, then the entry's post_op_attr and post_op_fh3.
type entryplus3 struct {
	FileID         uint64
	Name           []byte `xdr:"max=4096"`
	Cookie         uint64
	NameAttributes *fattr3
	NameHandle     *nfsFH3
}

// entryplus3Max is the largest entryplus3 of an empty name: its attributes
// and a 64-byte handle present.
const entryplus3Max = entry3Min + 4 + 84 + 4 + 4 + 64

// entryplus3Size is e's entryplus3 with its link, its attributes and handle
// present where the listing filled them.
func entryplus3Size(e vfs.DirEntry) int {
	n := entry3Size(e) + 4 + 4
	if e.File != nil {
		n += 84
	}
	if e.Handle != nil {
		n += 4 + (len(e.Handle)+3)&^3
	}
	return n
}

// readdirplusBound is READDIRPLUS's Bound: maxcount, clamped as READDIR's
// count is, sizes the reply.
func readdirplusBound(_ *core.Request, a *readdirplus3Args, room int) (int, bool) {
	return countBound(&a.Maxcount, room)
}

// readdirplus answers READDIRPLUS: READDIR's listing, asking each entry's
// handle and File, sized by both limits, dircount for the names, cookies and
// file ids and maxcount for the whole reply, and fitted by translate.Fit to
// each, keeping the smaller count, which ends at a chain's end since both
// do. Owners and groups are spelled for the entries kept alone.
//
// A maxcount below the resok's fixed bytes is NFS3ERR_TOOSMALL before
// anything is read, as READDIR's count is.
//
// ponytail: the ask is the smaller of dircount over the smallest entry3 and
// maxcount over the largest entryplus3 of an empty name, so the longer the
// names the more entries are read and never sent: 1 MiB of each asks 5,698
// entries, of which 2,544 of 255-byte names fit. Size the ask from the names
// seen when a profile shows the extra reads.
func (h *Handlers) readdirplus(ctx context.Context, r *core.Request, a readdirplus3Args) (readdirplus3Res, error) {
	if int(a.Maxcount) < readdirFixed {
		return readdirplus3Res{}, errTooSmall
	}
	dir, _ := a.Dir.handle()
	ask := max(1, min(int(a.Dircount)/entry3Min, int(a.Maxcount)/entryplus3Max))
	l, err := h.listing(ctx, r.Call, dir, a.Cookie, a.Cookieverf, ask, vfs.EntryHandle|vfs.EntryFile)
	var res readdirplus3Res
	if res.DirAttributes, err = h.listed(ctx, l, err); err != nil {
		return res, err
	}
	n := min(translate.Fit(l.entries, int(a.Dircount), entry3Size),
		translate.Fit(l.entries, int(a.Maxcount)-readdirFixed, entryplus3Size))
	if n == 0 && len(l.entries) > 0 {
		return res, errTooSmall
	}
	ok := &readdirplus3ResOk{Cookieverf: l.verf, EOF: l.eof && n == len(l.entries), Entries: make([]entryplus3, n)}
	for i, e := range l.entries[:n] {
		ep := entryplus3{FileID: e.Number, Name: e.Name, Cookie: uint64(e.Cursor)}
		if e.File != nil {
			fa, err := h.fattr(ctx, *e.File)
			if err != nil {
				return res, err
			}
			ep.NameAttributes = &fa
		}
		if e.Handle != nil {
			ep.NameHandle = &nfsFH3{Data: e.Handle}
		}
		ok.Entries[i] = ep
	}
	res.Ok = ok
	return res, nil
}
