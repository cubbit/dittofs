package metadata

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"math"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Listed is one entry of a listing and the cookie that resumes the listing
// after it. File is the child's record, in EntriesPlus and LookupEntry only.
type Listed struct {
	Entry  entity.Entry
	Cookie uint64
	File   entity.File

	hidden bool // the listing leaves it out, though it counts in its page
}

// entriesPage is how many entries one read transaction of a listing returns,
// before it finishes the collision chain it is in.
var entriesPage = 256

// Entries lists a directory in digest order, resuming after the cookie
// after; zero starts at the beginning. A cookie is the digest of the entry
// it follows, so it resolves without stored state, on any node, even when
// that entry is gone: an entry present throughout is returned exactly once.
func (n Namespace) Entries(ctx context.Context, id entity.Identity, dir entity.Handle, after uint64) iter.Seq2[Listed, error] {
	return n.list(ctx, id, dir, after, false)
}

// EntriesPlus is Entries with each child's File, as Get reads it.
func (n Namespace) EntriesPlus(ctx context.Context, id entity.Identity, dir entity.Handle, after uint64) iter.Seq2[Listed, error] {
	return n.list(ctx, id, dir, after, true)
}

// LookupEntry is the one entry EntriesPlus would yield for name, compared as
// Lookup compares it, under its stored spelling: one entry read and one file
// read, as Get reads it, after the caller's list right on dir is checked, not the traverse
// right Lookup asks. A name no entry of the share can have, "." and ".."
// among them, is not found, as any other name a listing does not yield.
func (n Namespace) LookupEntry(ctx context.Context, id entity.Identity, dir entity.Handle, name []byte) (l Listed, err error) {
	defer opError(&err, "lookup entry", dir, name)
	m := n.s.dirStates.mark()
	err = n.s.kv.View(ctx, func(r kv.Reader) error {
		share, d, err := dirIn(r, dir)
		if err != nil {
			return err
		}
		if err := authorize(r, id, d, entity.ListDirectory); err != nil {
			return err
		}
		b, err := n.s.bound(r, share)
		if err != nil {
			return err
		}
		e, f, found, err := b.entryIn(r, share, d.ID, name)
		if errors.Is(err, entity.ErrInvalidName) || errors.Is(err, entity.ErrNameTooLong) || err == nil && !found {
			return merrs.NewNotFoundError(string(name), "entry")
		}
		if err != nil {
			return err
		}
		if n.hides(id) {
			acl, _, err := get(r, aclKey(share, f.ID)) // nil when none is stored
			if err != nil {
				return err
			}
			if listed, err := listedTo(id, f, acl); err != nil {
				return err
			} else if !listed {
				return merrs.NewNotFoundError(string(name), "entry")
			}
		}
		if f, err = n.s.current(r, m, f); err != nil {
			return err
		}
		l = Listed{Entry: e, Cookie: b.digest.Digest(b.fold.Fold(e.Name)), File: f}
		return nil
	})
	if err != nil {
		return Listed{}, err
	}
	return l, nil
}

func (n Namespace) list(ctx context.Context, id entity.Identity, dir entity.Handle, after uint64, plus bool) iter.Seq2[Listed, error] {
	return func(yield func(Listed, error) bool) {
		for {
			var page []Listed
			m := n.s.dirStates.mark()
			err := n.s.kv.View(ctx, func(r kv.Reader) (err error) {
				if page, err = listPage(r, id, dir, after, plus, n.hides(id)); err != nil || !plus {
					return err
				}
				for i := range page {
					if page[i].hidden {
						continue
					}
					if page[i].File, err = n.s.current(r, m, page[i].File); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				yield(Listed{}, err)
				return
			}
			for _, l := range page {
				if l.hidden {
					continue
				}
				if !yield(l, nil) {
					return
				}
			}
			if len(page) < entriesPage {
				return
			}
			after = page[len(page)-1].Cookie
		}
	}
}

// listPage reads one page: entriesPage entries, then the rest of the
// collision chain the last one is in, so the page never ends inside a chain
// and the last digest alone says where to resume. A chain longer than a page
// comes back whole. EntriesPlus reads the page's children in one batch. With
// hide, the entries the caller cannot read are marked hidden and stay in the
// page, whose length and last cookie say where the listing goes on.
func listPage(r kv.Reader, id entity.Identity, dir entity.Handle, after uint64, plus, hide bool) ([]Listed, error) {
	share, d, err := dirIn(r, dir)
	if err != nil {
		return nil, err
	}
	if err := authorize(r, id, d, entity.ListDirectory); err != nil {
		return nil, err
	}
	// Every digest has its top bit clear, so no entry follows the largest
	// cookie, and its successor would wrap to the start of the directory.
	if after == math.MaxUint64 {
		return nil, nil
	}
	prefix := entriesPrefix(share, d.ID)
	var cursor []byte
	if after != 0 {
		cursor = entriesAfter(share, d.ID, after)
	}
	var page []Listed
	for row, err := range r.Scan(prefix, cursor) {
		if err != nil {
			return nil, err
		}
		digest, _, err := keys.ReadUint64(row.Key[len(prefix):])
		if err != nil {
			return nil, err
		}
		if len(page) >= entriesPage && digest != page[len(page)-1].Cookie {
			break
		}
		e, err := decodeEntry(d.ID, bytes.Clone(row.Value))
		if err != nil {
			return nil, err
		}
		page = append(page, Listed{Entry: e, Cookie: digest})
	}
	if (plus || hide) && len(page) > 0 {
		ks := make([][]byte, len(page))
		for i := range page {
			ks[i] = fileKey(share, page[i].Entry.Child)
		}
		vs, err := r.GetMany(ks)
		if err != nil {
			return nil, err
		}
		for i, v := range vs {
			if v == nil {
				return nil, entity.ErrStale
			}
			if page[i].File, err = decodeFile(share, page[i].Entry.Child, v); err != nil {
				return nil, err
			}
		}
	}
	if hide && len(page) > 0 {
		if err := hideUnreadable(r, id, share, page); err != nil {
			return nil, err
		}
		if !plus {
			for i := range page {
				page[i].File = entity.File{} // read for the decision alone
			}
		}
	}
	return page, nil
}

// hideUnreadable marks hidden each entry of page, its File read, that
// listedTo refuses the caller, reading the page's ACLs in one batch.
func hideUnreadable(r kv.Reader, id entity.Identity, share entity.ShareID, page []Listed) error {
	ks := make([][]byte, len(page))
	for i := range page {
		ks[i] = aclKey(share, page[i].Entry.Child)
	}
	acls, err := r.GetMany(ks)
	if err != nil {
		return err
	}
	for i, acl := range acls {
		listed, err := listedTo(id, page[i].File, acl)
		if err != nil {
			return err
		}
		page[i].hidden = !listed
	}
	return nil
}
