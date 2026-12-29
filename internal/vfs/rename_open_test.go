package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// into is an admin's directory beside dir that lets alice, and has reports
// whether it holds name.
func (d *deleter) into(t *testing.T) (into vfs.Handle, has func(name string) bool) {
	t.Helper()
	into, _ = d.fs.Create(t, d.fs.Admin, d.fs.Root, "into", metadata.Dir(0o777))
	return into, func(name string) bool {
		t.Helper()
		_, _, err := d.fs.Store.Namespace().Lookup(t.Context(), d.fs.Admin, into, []byte(name))
		if err != nil && !errors.Is(storeErr(err), vfs.ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
}

// A rename through an open is decided by the open's grant: it moves the file out
// of a directory that lets the caller no more, not even traverse, and is refused
// through an open without delete whatever the caller's own rights, one refusal
// in the audit. The directory it moves to is still the caller's to add to.
func TestARenameThroughAnOpenIsDecidedByItsGrant(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	into, has := d.into(t)
	reads, deletes := d.opened(t, "f", entity.ReadData), d.opened(t, "f", entity.Delete)
	rec := &recorder{}
	d.authz.Policy = func(vfs.ShareID) authz.Policy { return authz.AuditDenials }
	d.authz.Emit = rec.Access
	if err := d.renamed(ctx, reads, "g"); !errors.Is(err, vfs.ErrAccess) || !d.named(t, "f") {
		t.Errorf("a rename through an open without delete: %v, f there %v; want %v and f kept", err, d.named(t, "f"), vfs.ErrAccess)
	}
	if got := refusals(rec, vfs.OpRename); len(got) != 1 {
		t.Errorf("a rename through an open without delete: %d refusals audited, want 1", len(got))
	}

	d.set(t, d.dir, entity.Attrs{}.WithMode(0o700))
	move := func(from vfs.Target, name string) error {
		return errOf(d.Rename(ctx, d.pc, from, []byte(name), into, []byte("g"), false))
	}
	if err := move(vfs.Target{H: d.dir}, "f"); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a rename through no open, the directory closed: %v, want %v", err, vfs.ErrAccess)
	}
	d.set(t, into, entity.Attrs{}.WithMode(0o755))
	if err := move(vfs.Target{H: h, Open: &deletes}, ""); !errors.Is(err, vfs.ErrAccess) || has("g") {
		t.Errorf("a rename through an open into a directory closed to the caller: %v, g there %v; want %v and no g", err, has("g"), vfs.ErrAccess)
	}
	d.set(t, into, entity.Attrs{}.WithMode(0o777))
	if err := move(vfs.Target{H: h, Open: &deletes}, "f"); !errors.Is(err, vfs.ErrInvalid) || has("g") {
		t.Errorf("a rename through an open that also names an entry: %v, g there %v; want %v and no g", err, has("g"), vfs.ErrInvalid)
	}
	if err := move(vfs.Target{H: h, Open: &deletes}, ""); err != nil || !has("g") || d.named(t, "f") {
		t.Errorf("a rename through an open granted delete, the directory closed since: %v, g there %v, f there %v; want f moved", err, has("g"), d.named(t, "f"))
	}
}

// A rename through an open moves the entry the open was made through, as an
// earlier rename moved it, and no other name of its file. Catches the entry
// looked for under the name the open was made by.
func TestARenameThroughAnOpenMovesItsOwnEntry(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "old", metadata.Regular(0o644))
	ref := d.opened(t, "old", entity.Delete)
	d.must(t, errOf(d.Rename(ctx, d.admin, vfs.Target{H: d.dir}, []byte("old"), d.dir, []byte("new"), false)))
	d.must(t, d.fs.Store.Namespace().Link(ctx, d.fs.Admin, d.dir, []byte("old"), h))
	if err := d.renamed(ctx, ref, "moved"); err != nil || d.named(t, "new") || !d.named(t, "old") || !d.named(t, "moved") {
		t.Errorf("the rename: %v; new there %v, old there %v, moved there %v; want new moved and the link kept", err, d.named(t, "new"), d.named(t, "old"), d.named(t, "moved"))
	}
}

// A rename through an open that waited while another moved its entry moves it
// from where it is by then, not another name of the file that took its place.
func TestARenameThroughAnOpenFollowsOneItWaitedOn(t *testing.T) {
	for _, c := range []struct {
		name string
		away bool // to another directory, under the same name
		to   string
	}{
		{name: "to another name", to: "new"},
		{name: "to another directory", away: true, to: "old"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newDeleter(t)
			ctx := t.Context()
			h, f := d.fs.Create(t, d.fs.Admin, d.dir, "old", metadata.Regular(0o644))
			into, has := d.into(t)
			to, there := d.dir, func(name string) bool { return d.named(t, name) }
			if c.away {
				to, there = into, has
			}
			ref := d.opened(t, "old", entity.Delete)
			set := lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(d.dir))}}
			unlock, err := d.locks.Take(ctx, set)
			d.must(t, err)
			done := make(chan error, 1)
			go func() { done <- d.renamed(ctx, ref, "moved") }()
			until(t, "the rename waiting for its directory", func() bool { return d.locks.Waiters(set) > 0 })
			ns := d.fs.Store.Namespace()
			d.moves(t, f, to, c.to)
			d.must(t, ns.Link(ctx, d.fs.Admin, d.dir, []byte("old"), h))
			unlock()
			if err := <-done; err != nil {
				t.Fatalf("the rename: %v", err)
			}
			if there(c.to) || !d.named(t, "old") || !d.named(t, "moved") {
				t.Errorf("after it: %s still there %v, old there %v, moved there %v; want the open's entry moved and the link kept", c.to, there(c.to), d.named(t, "old"), d.named(t, "moved"))
			}
		})
	}
}

// A rename through an open that has no entry is refused as MS-FSA 2.1.5.15.12
// refuses one through a deleted link: an open whose name was unlinked, though
// its file has another, and one of the share's root. Catches the file's other
// name moved in place of the one that is gone.
func TestARenameThroughAnOpenWithNoEntryIsRefused(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	d.must(t, d.fs.Store.Namespace().Link(ctx, d.fs.Admin, d.dir, []byte("link"), h))
	ref := d.opened(t, "f", entity.Delete)
	d.must(t, errOf(d.Unlink(ctx, d.admin, vfs.Target{H: d.dir}, []byte("f"))))
	if err := d.renamed(ctx, ref, "moved"); !errors.Is(err, vfs.ErrAccess) || !d.named(t, "link") || d.named(t, "moved") {
		t.Errorf("a rename through an open whose name is gone: %v, link there %v, moved there %v; want %v and link kept", err, d.named(t, "link"), d.named(t, "moved"), vfs.ErrAccess)
	}

	_, err := d.fs.Store.Files().SetACL(ctx, d.fs.Admin, d.fs.Root, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.EntryRights, Who: entity.Everyone}}})
	d.must(t, err)
	r, err := d.Open(ctx, d.pc, vfs.OpenRequest{H: d.fs.Root, Disposition: vfs.OpenExisting, Access: entity.Delete})
	d.must(t, err)
	if err := d.renamed(ctx, r.Ref, "moved"); !errors.Is(err, vfs.ErrAccess) || d.named(t, "moved") {
		t.Errorf("a rename of the share's root: %v, moved there %v; want %v", err, d.named(t, "moved"), vfs.ErrAccess)
	}
}

// A rename through a named stream's open is refused without delete and invalid
// with it, before the target is looked at, and its base keeps its name.
func TestARenameThroughAStreamsOpenIsInvalid(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, f := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	d.fs.Create(t, d.fs.Admin, d.dir, "taken", metadata.Regular(0o644))
	// Opened at open state, since the service opens no stream yet.
	who := openstate.Caller{Client: d.pc.Client, Principal: d.alice.Principal, Caps: d.pc.Caps}
	for _, c := range []struct {
		name   string
		access entity.AccessMask
		want   error
	}{
		{"without delete", entity.ReadData, vfs.ErrAccess},
		{"with delete", entity.Delete, vfs.ErrInvalid},
	} {
		r, err := d.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Stream: entity.NewFileID(), Via: fileOf(d.dir), Name: []byte("f"), Access: c.access})
		d.must(t, err)
		ref := vfs.OpenRef{Kind: openstate.RefOpened, Open: r.Open.ID, Handle: h}
		if _, err := d.Rename(ctx, d.pc, vfs.Target{H: h, Open: &ref}, nil, d.dir, []byte("taken"), true); !errors.Is(err, c.want) || !d.named(t, "f") {
			t.Errorf("a rename through a stream's open %s onto a name that is taken: %v, f there %v; want %v and f kept", c.name, err, d.named(t, "f"), c.want)
		}
	}
}
