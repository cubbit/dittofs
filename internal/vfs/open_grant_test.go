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

// byAdmin is who's open of dir's entry f, with backup intent where backup is set,
// which makes an admin's open privileged.
func (d *deleter) byAdmin(t *testing.T, who vfs.Call, access vfs.Access, backup bool) vfs.OpenRef {
	t.Helper()
	req := byName(d.dir, "f", vfs.OpenExisting, access)
	req.Backup = backup
	r, err := d.Open(t.Context(), who, req)
	d.must(t, err)
	return r.Ref
}

// demote leaves p, an admin of the share, read and write access to it.
func (d *deleter) demote(t *testing.T, p entity.Principal) {
	t.Helper()
	g := entity.ShareGrant{Share: d.share, Principal: p, Access: entity.AccessReadWrite}
	d.must(t, errOf(d.cp.SetGrant(t.Context(), g, grantVersion(t, d.cp, d.share, g.Principal))))
}

// RFC 7 §7.8, RFC 19 §3.5: an admin's open with backup intent sets and clears its
// file's immutable and append-only flags, which clearing alone an immutable file
// accepts, and goes on once its holder is an admin no longer; one without backup
// intent does neither. Catches the flag refusing the change that clears it through
// an open, and the caller's privilege asked in place of the open's.
func TestAPrivilegedOpenTurnsTheLockFlags(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, carol.Principal, entity.WriteAttributes)
	pc := d.smbClient(t, "carol-pc", carol.Principal)
	plain, privileged := d.byAdmin(t, pc, entity.WriteAttributes, false), d.byAdmin(t, pc, entity.WriteAttributes, true)
	turn := func(ref vfs.OpenRef, flags entity.FileFlags) (entity.FileFlags, error) {
		_, err := d.SetAttr(ctx, pc, vfs.Target{H: h, Open: &ref}, vfs.AttrChange{Attrs: entity.Attrs{}.WithFlags(flags)})
		f, e := d.fs.Store.Files().Get(ctx, d.fs.Admin, h)
		d.must(t, e)
		return f.Flags, err
	}
	for _, holder := range []string{"an admin", "no admin since"} {
		for _, flags := range []entity.FileFlags{entity.FlagImmutable, 0, entity.FlagAppendOnly, 0} {
			if _, err := turn(plain, flags); !errors.Is(err, vfs.ErrPerm) {
				t.Errorf("%s turning the flags to %#x through a plain open: %v, want ErrPerm", holder, flags, err)
			}
			if got, err := turn(privileged, flags); err != nil || got != flags {
				t.Errorf("%s turning the flags to %#x through a privileged open: %v, flags %#x", holder, flags, err, got)
			}
		}
		d.demote(t, carol.Principal)
	}
}

// RFC 7 §9.6, RFC 19 §3.5: a write and a truncate, one under a mode mask
// included, through a privileged open leave setuid, its holder an admin of the
// share no longer. Catches the caller's own privilege asked alone, which clears
// the bit under a restore that goes on.
func TestAPrivilegedOpensWritesLeaveSetuid(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.set(t, h, entity.Attrs{}.WithMode(0o4600))
	pc := d.smbClient(t, "carol-pc", carol.Principal)
	ref := d.byAdmin(t, pc, entity.WriteData|entity.WriteACL, true)
	d.demote(t, carol.Principal)
	masked, mask := size(0), uint32(entity.ModeRWX)
	masked.Attrs, masked.ModeMask = masked.WithMode(0o640), &mask
	for name, do := range map[string]func() error{
		"a write":                         func() error { return errOf(d.Write(ctx, pc, ref, 0, []byte("x"), vfs.Unstable)) },
		"a truncate":                      func() error { return errOf(d.SetAttr(ctx, pc, vfs.Target{H: h, Open: &ref}, size(0))) },
		"a truncate under a mask of bits": func() error { return errOf(d.SetAttr(ctx, pc, vfs.Target{H: h, Open: &ref}, masked)) },
	} {
		if err := do(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if f, err := d.fs.Store.Files().Get(ctx, d.fs.Admin, h); err != nil || f.Mode&entity.ModeSetuid == 0 {
			t.Errorf("%s left mode %o, %v; want setuid kept", name, f.Mode, err)
		}
	}
}

// RFC 14 §2.2: write data admits an append, so an open granted it alone goes on
// appending to a setuid file made append-only since, which clears the bit (RFC 7
// §9.6), and writes nothing below its size. Catches the append failing on its own
// clear for want of append data in the grant.
func TestAnOpenGrantedWriteDataAppendsToAnAppendOnlyFile(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o600))
	d.allow(t, h, d.alice.Principal, entity.WriteData)
	ref := d.opened(t, "f", entity.WriteData)
	d.must(t, errOf(d.Write(ctx, d.pc, ref, 0, []byte("old"), vfs.Unstable)))
	d.set(t, h, entity.Attrs{}.WithMode(0o4600).WithFlags(entity.FlagAppendOnly))
	for _, c := range []struct {
		off    int64
		want   error
		setuid bool
	}{{0, vfs.ErrPerm, true}, {3, nil, false}} {
		if _, err := d.Write(ctx, d.pc, ref, c.off, []byte("new"), vfs.Unstable); !errors.Is(err, c.want) {
			t.Errorf("a write at %d of 3 bytes: %v, want %v", c.off, err, c.want)
		}
		if f, err := d.fs.Store.Files().Get(ctx, d.fs.Admin, h); err != nil || (f.Mode&entity.ModeSetuid != 0) != c.setuid {
			t.Errorf("a write at %d left mode %o, %v; want setuid %v", c.off, f.Mode, err, c.setuid)
		}
	}
}
