package vfs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// openChanges is each change of a file that the open it comes through decides,
// in an order that lets each follow the ones before it.
var openChanges = []struct {
	name string
	do   func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error)
}{
	{"a size", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.SetAttr(ctx, d.pc, to, size(1))
	}},
	{"a time", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.SetAttr(ctx, d.pc, to, vfs.AttrChange{Attrs: entity.Attrs{}.WithModify(time.Unix(1, 0))})
	}},
	{"the server's time", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.SetAttr(ctx, d.pc, to, vfs.AttrChange{Attrs: entity.Attrs{}.WithModifyNow()})
	}},
	{"a list of xattrs", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.ChangeXattrs(ctx, d.pc, to, []vfs.Xattr{{Name: []byte("k"), Value: []byte("v")}})
	}},
	{"one xattr", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.SetXattr(ctx, d.pc, to, vfs.Xattr{Name: []byte("k"), Value: []byte("w")}, vfs.XattrEither)
	}},
	{"an xattr's removal", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.RemoveXattr(ctx, d.pc, to, []byte("k"))
	}},
	{"an ACL", func(ctx context.Context, d *deleter, to vfs.Target) (vfs.WCC, error) {
		return d.SetACL(ctx, d.pc, to, allowing(d.fs.Admin.Principal, entity.EntryRights))
	}},
}

// changing is what openChanges ask of an open.
const changing = entity.WriteData | entity.WriteAttributes | entity.WriteNamedAttrs | entity.WriteACL

// RFC 17 §4.6: an open keeps the rights over its file it was granted, once the
// entry that gave them is gone: its holder changes the size, the times, the
// xattrs and the ACL through it, and none of them on no open. Catches a change
// decided afresh against the file, or by the caller's rights in the store.
func TestAnOpenKeepsItsRightsOverItsFile(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, d.alice.Principal, changing)
	ref := d.opened(t, "f", changing)
	d.allow(t, h, d.fs.Admin.Principal, entity.EntryRights)
	for _, c := range openChanges {
		if _, err := c.do(ctx, d, vfs.Target{H: h}); !errors.Is(err, vfs.ErrAccess) && !errors.Is(err, vfs.ErrPerm) {
			t.Errorf("%s on no open: %v, want it refused", c.name, err)
		}
		if _, err := c.do(ctx, d, vfs.Target{H: h, Open: &ref}); err != nil {
			t.Errorf("%s through the open: %v", c.name, err)
		}
	}
}

// An open changes no more of its file than it was granted, its file's owner
// holding it included, who makes each change on no open. Catches the file's ACL
// or its owner's rights widening an open's grant.
func TestAnOpenChangesNoMoreThanItWasGranted(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.set(t, h, entity.Attrs{}.WithOwner(d.alice.Principal))
	d.allow(t, h, entity.Owner, entity.EntryRights)
	ref := d.opened(t, "f", entity.ReadData)
	for _, c := range openChanges {
		if _, err := c.do(ctx, d, vfs.Target{H: h, Open: &ref}); !errors.Is(err, vfs.ErrAccess) && !stateKind(err, vfs.StateOpenMode) {
			t.Errorf("%s through an open granted read data: %v, want it refused", c.name, err)
		}
		if _, err := c.do(ctx, d, vfs.Target{H: h}); err != nil {
			t.Errorf("%s by the owner on no open: %v", c.name, err)
		}
	}
}

// The owner's mode set with the server's time through an open asks write the ACL
// for the one and write data for the other, as another's does. Catches write
// attributes asked for the time because the open's holder owns the file.
func TestTheOwnersModeWithTheServersTimeThroughAnOpen(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.set(t, h, entity.Attrs{}.WithOwner(d.alice.Principal))
	ch := vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o640).WithModifyNow()}
	for held, want := range map[vfs.Access]error{
		entity.WriteACL:                    vfs.ErrAccess,
		entity.WriteData:                   vfs.ErrAccess,
		entity.WriteACL | entity.WriteData: nil,
	} {
		ref := d.opened(t, "f", held)
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, ch); !errors.Is(err, want) {
			t.Errorf("through an open granted %#x: %v, want %v", held, err, want)
		}
		d.must(t, errOf(d.Close(ctx, d.pc, ref, vfs.Seqs{})))
	}
}

// An open's grant outlives neither an immutable flag set on its file after it
// nor a cut of its caller's share grant to read. Catches the grant taken for
// the whole decision, with the share and the flags left out.
func TestTheShareAndTheFlagsStillRefuseAChangeThroughAnOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, d *deleter, h vfs.Handle)
		want  error
	}{
		{"an immutable file", func(t *testing.T, d *deleter, h vfs.Handle) {
			d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagImmutable))
		}, vfs.ErrPerm},
		{"a share grant of read", func(t *testing.T, d *deleter, _ vfs.Handle) {
			g := entity.ShareGrant{Share: d.share, Principal: d.alice.Principal, Access: entity.AccessRead}
			d.must(t, errOf(d.cp.SetGrant(t.Context(), g, grantVersion(t, d.cp, d.share, g.Principal))))
		}, vfs.ErrAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeleter(t)
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
			d.allow(t, h, d.alice.Principal, changing)
			ref := d.opened(t, "f", changing)
			tc.after(t, d, h)
			for _, c := range openChanges {
				if _, err := c.do(t.Context(), d, vfs.Target{H: h, Open: &ref}); !errors.Is(err, tc.want) {
					t.Errorf("%s through the open: %v, want %v", c.name, err, tc.want)
				}
			}
		})
	}
}

// RFC 7 §7.9: the read-only marker leaves an open granted writing before it its
// writes and its truncates, one sent with an ACL included, and the clear of
// setuid each brings, while it refuses each on no open. Catches the marker asked
// again through an open, as `attrib +r` on a file an application has open would
// then fail its next save.
func TestTheReadOnlyMarkerLeavesAnOpenItsWriting(t *testing.T) {
	beside := setting(allowing(entity.Everyone, entity.ReadData))
	beside.Attrs = size(0).Attrs
	for _, tc := range []struct {
		name string
		do   func(ctx context.Context, d *deleter, ref vfs.OpenRef, to vfs.Target) error
	}{
		{"a write", func(ctx context.Context, d *deleter, ref vfs.OpenRef, _ vfs.Target) error {
			return errOf(d.Write(ctx, d.pc, ref, 0, []byte("x"), vfs.Unstable))
		}},
		{"a size", func(ctx context.Context, d *deleter, _ vfs.OpenRef, to vfs.Target) error {
			return errOf(d.SetAttr(ctx, d.pc, to, size(0)))
		}},
		{"a size beside an ACL", func(ctx context.Context, d *deleter, _ vfs.OpenRef, to vfs.Target) error {
			return errOf(d.SetAttr(ctx, d.pc, to, beside))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeleter(t)
			ctx := t.Context()
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
			d.set(t, h, entity.Attrs{}.WithMode(0o4600))
			d.allow(t, h, d.alice.Principal, changing)
			ref := d.opened(t, "f", changing)
			d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly))
			setuid := func() bool {
				f, err := d.fs.Store.Files().Get(ctx, d.fs.Admin, h)
				d.must(t, err)
				return f.Mode&entity.ModeSetuid != 0
			}
			if err := tc.do(ctx, d, vfs.Anonymous(h), vfs.Target{H: h}); !errors.Is(err, vfs.ErrAccess) || !setuid() {
				t.Errorf("on no open: %v, setuid %v; want ErrAccess and the bit kept", err, setuid())
			}
			if err := tc.do(ctx, d, ref, vfs.Target{H: h, Open: &ref}); err != nil || setuid() {
				t.Errorf("through the open: %v, setuid %v; want it made and the bit cleared", err, setuid())
			}
		})
	}
}

// An open granted write attributes sets a flag and a time of a file its caller does
// not own, whether the file's ACL granted it, as for a client that hides a file
// still open before it deletes it, or backup intent did, as for a restore. Catches
// the file's owner rule asked of either.
func TestAnOpenSetsTheAttributesOfAnothersFile(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
	pc := d.smbClient(t, "carol-pc", carol.Principal)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.set(t, h, entity.Attrs{}.WithOwner(d.alice.Principal))
	past := time.Unix(1, 0)
	for _, tc := range []struct {
		name   string
		who    entity.Principal // the file's one entry
		backup bool
	}{
		{"granted by the file's ACL", carol.Principal, false},
		{"granted with backup intent", d.alice.Principal, true},
	} {
		d.allow(t, h, tc.who, entity.WriteAttributes)
		d.set(t, h, entity.Attrs{}.WithFlags(0).WithModifyNow())
		req := byName(d.dir, "f", vfs.OpenExisting, entity.WriteAttributes)
		req.Backup = tc.backup
		r, err := d.Open(ctx, pc, req)
		d.must(t, err)
		change := vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(entity.FlagHidden).WithModify(past)}
		if _, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: &r.Ref}, change); err != nil {
			t.Errorf("a flag and a time through an open %s: %v", tc.name, err)
		}
		if f, err := d.fs.Store.Files().Get(ctx, d.fs.Admin, h); err != nil || f.Flags != entity.FlagHidden || !f.Modify.Equal(past) {
			t.Errorf("through an open %s: flags %v and a time of %v stored, %v; want hidden and %v", tc.name, f.Flags, f.Modify, err, past)
		}
	}
}
