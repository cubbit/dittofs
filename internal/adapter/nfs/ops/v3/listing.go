package v3

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// page is one READDIR or READDIRPLUS page before it is fitted: the
// directory's File, the share's verifier, and the entries from the cookie
// on, with "." and ".." first where the cookie asks for them.
type page struct {
	dir     vfs.File
	verf    uint64
	entries []vfs.DirEntry
	eof     bool
}

// listed is the directory's post_op_attr beside a listing's error err: the
// attributes wherever its GetAttr answered, on a failure too.
func (h *Handlers) listed(ctx context.Context, l page, err error) (*fattr3, error) {
	attrs, aerr := h.postOpAttr(ctx, l.dir)
	if err != nil {
		return attrs, err
	}
	return attrs, aerr
}

// The cookies "." and ".." take, which RFC 7 reserves beside 0 (RFC 21
// section 7.2): a digest is never 0, 1 or 2.
const (
	cookieDot    = 1
	cookieDotDot = 2
)

// listing reads one page of dir from cookie: the directory's GetAttr, whose
// share folds to the verifier, a non-zero cookie with a verifier neither the
// share's nor zero refused errBadCookie; "." from cookie 0, the directory
// itself, and ".." from cookie 0 or 1, a Lookup of "..", both read-only;
// then ReadDir of up to max entries after the cookie, a cookie of 1 or 2
// starting the directory, asking want of each.
//
// decision: ".." is left out of a listing for a caller its Lookup refuses
// ErrAccess, one who may list the directory but not traverse it: its
// number is the parent's, which such a caller is not given. RFC 1813 asks
// no server to list "." and "..". Overturned if a client is seen to need
// ".." in such a listing.
func (h *Handlers) listing(ctx context.Context, c vfs.Call, dir vfs.Handle, cookie uint64, verf uint64, max int, want vfs.EntryFields) (page, error) {
	d, err := h.VFS.GetAttr(ctx, c, dir)
	if err != nil {
		return page{}, err
	}
	l := page{dir: d, verf: translate.Fold(d.Share)}
	// decision: a verifier is judged on a non-zero cookie alone. Cookie 0
	// starts a listing, which no verifier can make stale, and clients send
	// whatever verifier they hold, another share's or another directory's
	// listing's among them. Overturned if a verifier comes to name anything
	// a fresh listing could contradict.
	if cookie != 0 && verf != 0 && verf != l.verf {
		return l, errBadCookie
	}
	if cookie == 0 {
		l.entries = append(l.entries, entryOf(".", cookieDot, dir, d, want))
	}
	if cookie <= cookieDot {
		ph, pf, err := h.VFS.Lookup(ctx, c, dir, []byte(".."))
		switch {
		case err == nil:
			l.entries = append(l.entries, entryOf("..", cookieDotDot, ph, pf, want))
		case !errors.Is(err, vfs.ErrAccess):
			return l, err
		}
	}
	after := vfs.Cursor(cookie)
	if cookie <= cookieDotDot {
		after = 0
	}
	p, err := h.VFS.ReadDir(ctx, c, dir, after, max, want)
	if err != nil {
		return l, err
	}
	l.entries, l.eof = append(l.entries, p.Entries...), p.EOF
	return l, nil
}

// entryOf is "." or ".." as a listed entry: the file at h, its Number, and
// its handle and File as want asks.
func entryOf(name string, cookie vfs.Cursor, h vfs.Handle, f vfs.File, want vfs.EntryFields) vfs.DirEntry {
	e := vfs.DirEntry{Name: []byte(name), Cursor: cookie, Number: f.Number}
	if want&vfs.EntryHandle != 0 {
		e.Handle = h
	}
	if want&vfs.EntryFile != 0 {
		e.File = &f
	}
	return e
}
