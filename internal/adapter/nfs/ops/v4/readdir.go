package v4

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// readdirArgs is READDIR4args (RFC 8881 section 18.23.1): the cookie the
// listing resumes after, the verifier the client holds, the two byte counts
// and the attribute request, a bitmap4 held in three words, as GETATTR's is.
// dircount is a hint (RFC 8881 section 18.23.3) and is not applied: maxcount
// bounds the page.
type readdirArgs struct {
	Cookie     uint64
	Cookieverf uint64 // verifier4: its 8 bytes are one big-endian hyper's
	Dircount   uint32
	Maxcount   uint32
	Request    [3]uint32 `xdr:"bitmap,max=32"`
}

// readdirRes is READDIR4res past its status: READDIR4resok on a success, its
// fail arm void.
type readdirRes struct {
	Ok *readdirResOk `xdr:"arm"`
}

// readdirResOk is READDIR4resok: the verifier, then dirlist4, its entries a
// linked list of at most maxEntries, and eof.
type readdirResOk struct {
	Cookieverf uint64
	Entries    []entry4 `xdr:"list,max=7780"`
	EOF        bool
}

// entry4 is entry4, its nextentry the list's own link, its name at most
// maxName bytes, and its attrs the fattr4 attrVals took from the attribute
// encoder: fattr4's attrmask, then attr_vals, the attrlist4 opaque (RFC 8881
// section 3.3.7), at most maxAttrVals. A tag cannot name a constant, so
// TestReaddirRow holds each tag's max to its constant.
//
// decision: an entry holds its attributes as the bytes fattr's generated
// encoder wrote, not as a fattr, since the generator refuses a list whose
// largest encoding passes 2^31 bytes and a fattr's is 840,961,872, its owner
// strings and fs_locations' lists at the maxima a value the client sends is
// decoded under: a list of three would pass it. Overturned when the
// generator bounds a list by its row's Bound rather than by a count, as its
// list kind's own decision names, and the entry then holds a fattr.
type entry4 struct {
	Cookie uint64
	Name   []byte    `xdr:"max=4096"`
	Mask   [3]uint32 `xdr:"bitmap,max=8"`
	Vals   []byte    `xdr:"max=271884"`
}

// The XDR sizes of READDIR4resok's and entry4's fields (RFC 8881 section
// 18.23.2), and the bounds built from them.
const (
	xdrFollows  = wire.XDRUnit  // the bool before each entry4, and the one closing the list
	xdrCookie   = wire.XDRHyper // nfs_cookie4
	xdrVerifier = wire.XDRHyper // verifier4
	xdrLen      = wire.XDRUnit  // the length or count word of component4, bitmap4 or attrlist4
	xdrWord     = wire.XDRUnit  // one word of a bitmap4
	xdrEOF      = wire.XDRUnit  // dirlist4's eof

	// maxMaskWords is the words of the fullest mask an entry4 carries.
	maxMaskWords = len(entry4{}.Mask)

	// maxName is the longest name an entry4 carries, as NFSv3's entry3 holds
	// one; the service's names are far shorter.
	maxName = 4096
	// maxAttrVals is the most attr_vals an entry carries: every attribute a
	// reply carries, each at its attrMax, the sizes GETATTR's bound adds.
	maxAttrVals = 271884
	// maxEntry is the most an entry4 takes with its link: a name of maxName
	// bytes, a full mask and maxAttrVals of attr_vals.
	maxEntry = xdrFollows + xdrCookie + xdrLen + maxName + xdrLen + maxMaskWords*xdrWord + xdrLen + maxAttrVals
	// maxEntries is the most entries a page holds: as many of maxEntry as
	// keep READDIR4resok's largest encoding within 2^31-1 bytes, the most a
	// generated codec bounds.
	//
	// decision: a page ends at maxEntries even where maxcount would hold more
	// entries of short names and few attributes, and the client reads on from
	// its cookie, so that attr_vals can be bounded by every attribute a reply
	// carries, the ACLs' full lists included. Overturned with entry4's
	// decision.
	maxEntries = (math.MaxInt32 - readdirFixed) / maxEntry

	// readdirFixed is READDIR4resok's bytes but its entries': the verifier,
	// the list's closing bool and eof. maxcount counts the whole of
	// READDIR4resok (RFC 8881 section 18.23.3).
	readdirFixed = xdrVerifier + xdrFollows + xdrEOF
	// askName is the name length a page's ask sizes an entry by.
	askName = 16
)

// entrySize is the bytes entry4 takes on the wire with its link: a name of
// name, a mask of mask and vals bytes of attr_vals.
func entrySize(name []byte, mask [3]uint32, vals int) int {
	return xdrFollows + xdrCookie + xdrLen + (len(name)+wire.XDRUnit-1)&^(wire.XDRUnit-1) +
		xdrLen + xdrWord*maskWords(mask) + xdrLen + (vals+wire.XDRUnit-1)&^(wire.XDRUnit-1)
}

// The cookies a client sends that the server never hands out: 1 and 2, which
// NFS reserves (RFC 8881 section 18.23.3), and any with the top bit set,
// which no cursor takes (RFC 21 section 7.2).
const (
	cookieDot    = 1
	cookieDotDot = 2
)

// readdirBound is READDIR's Bound: maxcount, whatever the room, at least the
// fixed bytes a reply holds.
//
// decision: maxcount is not clamped to the room, as a READ's count is. Its
// floor is one entry, not one byte, and an entry's size is not known before
// the listing is read: a count too small for one is NFS4ERR_TOOSMALL, which
// would fail an operation whose own count fits. The ceiling: a COMPOUND
// whose READDIR, with the operations around it, would pass the cap is
// refused; a kernel client's own directory-read compound carries no GETATTR,
// so the cap holds its READDIR whole. Clamp the count here too, since a
// client resumes from its cookie, once a client is seen sending one beside an
// operation whose bound passes the cap's header room.
func readdirBound(_ *core.Request, a *readdirArgs, _ int) (int, bool) {
	return max(int(a.Maxcount), readdirFixed), true
}

// readdir answers READDIR: the directory's GetAttr, for the share's
// verifier, a non-zero cookie with a verifier neither the share's nor zero
// refused; then one ReadDir after the cookie, asking each entry's handle and
// File when the request asks for any attribute; then the page cut by
// translate.Fit to maxcount at a collision chain's end, each entry's cookie
// its Cursor and its attributes the request's, masked as GETATTR's are. A
// cookie the server never hands out is NFS4ERR_BAD_COOKIE, and a maxcount
// below the fixed bytes NFS4ERR_TOOSMALL, before any call (RFC 21 section 7.2
// and Appendix D, RFC 8881 section 18.23).
//
// ponytail: the ask is maxcount over an entry of a 16-byte name and the
// attributes asked at their sizes, a handle and an owner string at their
// length word alone, so longer names and strings leave entries read and not
// sent, and a page the service fills short is answered short. Upgrade to a
// ReadDir bounded by bytes, an RFC 17 change, when BenchmarkReadDir shows the
// waste.
func (h *Handlers) readdir(ctx context.Context, r *core.Request, a readdirArgs) (readdirRes, error) {
	if a.Cookie == cookieDot || a.Cookie == cookieDotDot || a.Cookie>>63 != 0 {
		return readdirRes{}, errBadCookie
	}
	mask, err := readable(a.Request, r.Version)
	if err != nil {
		return readdirRes{}, err
	}
	if a.Maxcount < readdirFixed {
		return readdirRes{}, errListTooSmall
	}
	dir := r.State.(*protocol.State).Cur.FH
	// ponytail: the verifier is read from a GetAttr of the directory on
	// every page, one read beside the listing, since no entry's File is the
	// directory's: in a pseudo directory each is another share's root.
	// Upgrade to the directory's File on vfs.Page, an RFC 17 change, when
	// BenchmarkReadDir shows the extra call.
	d, err := h.VFS.GetAttr(ctx, r.Call, dir)
	if err != nil {
		return readdirRes{}, err
	}
	// decision: the verifier is the share's ID folded to 64 bits, a constant
	// of the share, and is judged on a non-zero cookie alone: cookie 0 starts
	// a listing, and a zero verifier is what common clients resume with.
	// Overturned if a share's ID can change while its listings persist, or
	// two shares' IDs fold to one verifier a client compares across them.
	verf := translate.Fold(d.Share)
	if a.Cookie != 0 && a.Cookieverf != 0 && a.Cookieverf != verf {
		return readdirRes{}, errCookieVerf
	}
	var want vfs.EntryFields
	if mask != ([3]uint32{}) {
		want = vfs.EntryHandle | vfs.EntryFile
	}
	budget := int(a.Maxcount) - readdirFixed
	p, err := h.VFS.ReadDir(ctx, r.Call, dir, vfs.Cursor(a.Cookie), readdirAsk(budget, mask, r.Version), want)
	if err != nil {
		return readdirRes{}, err
	}
	// Fit sizes the entries in order, each once, up to the first past the
	// budget, which a failure is made: each is encoded as it is sized, so no
	// entry past it is, and one whose name alone passes the budget has no
	// attribute read, so no call of its own fails the page. Each entry's
	// attr_vals are appended to vals, ending where ends says.
	var (
		fs      = map[vfs.ShareID]vfs.FilesystemInfo{}
		entries []entry4
		vals    []byte
		ends    []int
		used    int
	)
	n := translate.Fit(p.Entries, budget, func(e vfs.DirEntry) int {
		if used+entrySize(e.Name, [3]uint32{}, 0) > budget {
			return budget + 1
		}
		var attrs fattr
		if attrs, err = h.entryAttrs(ctx, r, mask, dir, d.Share, fs, e); err != nil {
			return budget + 1
		}
		at := len(vals)
		if vals, err = attrVals(vals, &attrs, r.Version); err != nil {
			return budget + 1
		}
		if len(vals)-at > maxAttrVals {
			err = errAttrsPastBound
			return budget + 1
		}
		entries = append(entries, entry4{Cookie: uint64(e.Cursor), Name: e.Name, Mask: attrs.Mask})
		ends = append(ends, len(vals))
		size := entrySize(e.Name, attrs.Mask, len(vals)-at)
		used += size
		return size
	})
	if err != nil {
		return readdirRes{}, err
	}
	if n == 0 && len(p.Entries) > 0 {
		return readdirRes{}, errListTooSmall
	}
	ok := &readdirResOk{Cookieverf: verf, Entries: entries[:n], EOF: p.EOF && n == len(p.Entries)}
	start := 0
	for i := range ok.Entries {
		ok.Entries[i].Vals, start = vals[start:ends[i]], ends[i]
	}
	return readdirRes{Ok: ok}, nil
}

// entryAttrs is the fattr4 of the entry e, listed in dir of share, holding
// the attributes of mask: through the attribute encoder where the listing
// gave its File, the filesystem's from the StatFS of its share, made once
// per share and kept in fs (RFC 21 Appendix D); else as unlisted answers
// them.
//
// ponytail: one StatFS per share a pseudo directory lists, kept for the
// request, and an entry of the directory's own share answered from the
// directory's, so a subdirectory with a project quota of its own reports
// its parent's figures. Carry the pseudo-filesystem's answers on its
// DirEntry when a pseudo directory of many shares shows in a profile.
func (h *Handlers) entryAttrs(ctx context.Context, r *core.Request, mask [3]uint32, dir vfs.Handle, share vfs.ShareID,
	fs map[vfs.ShareID]vfs.FilesystemInfo, e vfs.DirEntry) (fattr, error) {
	if e.File == nil {
		return unlisted(mask, e)
	}
	f := *e.File
	info, read := fs[f.Share]
	if !read && statFSFor(mask, f) {
		fh := e.Handle
		if f.Share == share {
			fh = dir
		}
		var err error
		if info, err = h.VFS.StatFS(ctx, r.Call, fh); err != nil {
			return fattr{}, err
		}
		fs[f.Share] = info
	}
	return h.attrsIn(ctx, r, mask, e.Handle, f, info)
}

// listedAttrs are the attributes a listing holds for every entry the caller
// may list, its File read or not: rdattr_error, and fileid and
// mounted_on_fileid, each the entry's Number, which RFC 17 fills for every
// entry the caller may list, the mount node's for a share's mount.
var listedAttrs = maskOf(attrRdattrError, attrFileid, attrMountedOnFileid)

// unlisted is the fattr4 of an entry listed without its File, a caller
// listing a directory it may not traverse: the attributes of mask the
// listing holds, and where mask asks for any other, rdattr_error
// NFS4ERR_ACCESS beside them, or errUnread where mask does not ask for
// rdattr_error, which fails the READDIR (RFC 8881 sections 5.8.1.12 and
// 18.23.4). Such an entry is never encoded with its other attributes empty.
//
// decision: an entry whose File was not read carries, beside rdattr_error,
// the fileid and mounted_on_fileid its listing holds, where knfsd's carries
// rdattr_error alone, as its captured replies to such a caller show, so a
// client reads each entry's own number, as NFSv3's READDIR and POSIX readdir
// give it to a caller without search permission. Overturned if a client is
// seen reading those two as the File's when rdattr_error is set.
func unlisted(mask [3]uint32, e vfs.DirEntry) (fattr, error) {
	a := fattr{Fileid: e.Number, MountedOnFileid: e.Number}
	for i := range mask {
		a.Mask[i] = mask[i] & listedAttrs[i]
	}
	if a.Mask != mask {
		if !has(mask, attrRdattrError) {
			return fattr{}, errUnread
		}
		a.RdattrError = wire.NFS4ErrAccess
	}
	return a, nil
}

// attrVals appends to b the attr_vals of the fattr4 a encodes to at minor
// version v, written by fattr's own encoder: the bytes past its attrmask and
// attrlist4's length (RFC 8881 section 3.3.7).
func attrVals(b []byte, a *fattr, v uint32) ([]byte, error) {
	at := len(b)
	out := resources.Buf{B: b}
	if err := a.EncodeWire(v, &out); err != nil {
		return b, err
	}
	return append(out.B[:at], out.B[at+xdrLen+xdrWord*maskWords(a.Mask)+xdrLen:]...), nil
}

// maskWords is the words a bitmap4 holding m takes on the wire: up to the
// highest set, as the encoder writes it.
func maskWords(m [3]uint32) int {
	n := len(m)
	for n > 0 && m[n-1] == 0 {
		n--
	}
	return n
}

// readdirAsk is how many entries a page asks ReadDir for, at least one and
// at most maxEntries: budget bytes over an entry of its link, cookie and a
// name of askName bytes, and the fattr4 of the attributes of mask served at
// minor version v, each at its attrMax but those whose length is unknown
// before they are read, at their fixed words alone: the filehandle's and the
// owner strings' length, acl's count, and dacl's and sacl's flag and count.
func readdirAsk(budget int, mask [3]uint32, v uint32) int {
	n := xdrFollows + xdrCookie + xdrLen + askName + replyBound(mask, v)
	served, _ := readable(mask, v)
	for _, u := range [...]struct{ attr, fixed int }{
		{attrFilehandle, xdrLen}, {attrOwner, xdrLen}, {attrOwnerGroup, xdrLen},
		{attrACL, xdrLen}, {attrDACL, 2 * xdrLen}, {attrSACL, 2 * xdrLen},
	} {
		if has(served, u.attr) {
			n -= attrMax[u.attr] - u.fixed
		}
	}
	return min(maxEntries, max(1, budget/n))
}
