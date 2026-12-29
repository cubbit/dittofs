package vfs

import (
	"bytes"
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// ignoresReadOnly reports whether the delete ch asks through an open granted g
// passes the read-only marker: it asks to, and g holds write attributes.
func ignoresReadOnly(ch vfs.AttrChange, g entity.OpenGrant) bool {
	return ch.IgnoreReadOnly && authz.Holds(g, entity.WriteAttributes)
}

// deleteNow serves a SetAttr asking DeleteNow: it unlinks the entry the open t
// names was made through, as renames have moved it, by the unlink's own steps,
// and marks nothing. The open's grant decides it. An open whose entry is gone
// changes nothing.
func (fs *Filesystem) deleteNow(ctx context.Context, c vfs.Call, t vfs.Target, ch vfs.AttrChange) (vfs.WCC, error) {
	rest := ch
	rest.DeleteOnClose, rest.DeleteNow, rest.IgnoreReadOnly = nil, false, false
	if rest != (vfs.AttrChange{}) || !namedByID(t.Open) {
		return vfs.WCC{}, vfs.ErrInvalid
	}
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer done()
	a, release, err := fs.admitTarget(ctx, c, t)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer release()
	ref := openstate.OpenRef{Kind: openstate.RefOpened, Open: t.Open.Open, Handle: t.H}
	for {
		g, name, seen, err := fs.openEntry(ctx, a, vfs.OpSetAttr, t.H, ref)
		if err != nil {
			return vfs.WCC{}, err
		}
		if seen == nil {
			if g.Via == nil {
				held, err := fs.meta.Namespace().HasEntries(ctx, a.share.ID, g.File)
				if err != nil {
					return vfs.WCC{}, storeErr(err)
				}
				if held {
					return vfs.WCC{}, vfs.ErrNotEmpty // the share's root: a directory removed holds none
				}
			}
			break
		}
		grant := func() (*entity.OpenGrant, bool, error) {
			now, at, err := fs.opens.OpenGrant(ctx, a.who(), ref)
			if err != nil {
				return nil, false, openErr(err)
			}
			now.IgnoreReadOnly = ignoresReadOnly(ch, now)
			return &now, !bytes.Equal(now.Via, g.Via) || !bytes.Equal(at, name), nil
		}
		_, again, err := fs.unlinkLocked(ctx, a, c, vfs.Target{H: g.Via, Open: &ref}, name, *seen, vfs.OpSetAttr, grant)
		if again || errors.Is(err, vfs.ErrNotFound) {
			continue // the entry moved, or went, since it was looked up
		}
		if err != nil {
			return vfs.WCC{}, err
		}
		break
	}
	return vfs.WCC{After: fs.attrs(ctx, a, t.H)}, nil
}

// namedByID reports whether ref names an open by its ID, as SMB names one, so
// that the open's grant decides what is changed through it.
func namedByID(ref *vfs.OpenRef) bool { return ref != nil && ref.Open != 0 }

// openEntry is the grant of the open ref names on h's file, refused to op
// without delete, and the file its entry names, nil when the entry is gone or
// names another file, and for the share's root, which has none. The name comes
// from the open, not the caller, so it is looked up whatever rights the caller
// has left on the directory. It holds the file's admission lock, under which a
// rename moves both the entry and the open's name, so the two agree.
func (fs *Filesystem) openEntry(ctx context.Context, a *admitted, op vfs.Op, h vfs.Handle, ref openstate.OpenRef) (g entity.OpenGrant, name []byte, seen *vfs.File, err error) {
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(h))}})
	if err != nil {
		return g, nil, nil, errContended
	}
	defer unlock()
	if g, name, err = fs.opens.OpenGrant(ctx, a.who(), ref); err != nil {
		return g, nil, nil, openErr(err)
	}
	switch {
	case !authz.Holds(g, entity.Delete):
		return g, nil, nil, storeErr(fs.authz.DecideThrough(ctx, a.caller, op, g, h, g.Via, name))
	case g.File != fileOf(h):
		return g, nil, nil, vfs.ErrInvalid // a named stream's open: a stream has no entry
	case g.Via == nil:
		return g, nil, nil, nil
	}
	if seen, err = fs.named(ctx, g.Via, name); err != nil || seen == nil || seen.ID != g.File {
		return g, nil, nil, err
	}
	return g, name, seen, nil
}
