package vfs

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	markHidden   = entity.FlagHidden
	markSystem   = entity.FlagSystem
	markArchive  = entity.FlagArchive
	markReadOnly = entity.FlagReadOnly
	markSparse   = entity.FlagSparse

	writes = entity.WriteData | entity.AppendData
)

// overwriting is an open of name overwriting it as flags, asking access.
func overwriting(dir vfs.Handle, name string, flags entity.FileFlags, access vfs.Access) vfs.OpenRequest {
	req := byName(dir, name, vfs.Overwrite, access)
	req.OverwriteMarkers = true
	req.Create.Attrs = req.Create.Attrs.WithFlags(flags)
	return req
}

// A create stores the four markers it names. One made read-only is open for the
// writing its create asked, by name or as all it may have, while its maximal
// access, and any other open, holds no write.
func TestACreateStoresItsMarkers(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.smbClient(t, "alice-pc", n.user(t, "alice", "", n.share, entity.AccessReadWrite).Principal)
	const all = markHidden | markSystem | markArchive | markReadOnly
	for name, access := range map[string]vfs.Access{"asked": entity.ReadData | writes, "maximal": vfs.MaximumAllowed} {
		req := byName(n.fs.Root, name, vfs.CreateNew, access)
		req.Create.Attrs = req.Create.Attrs.WithFlags(all)
		r, err := n.Open(ctx, alice, req)
		if err != nil {
			t.Fatalf("%s: a create of a read-only file: %v, want it open", name, err)
		}
		if r.File.Flags != all {
			t.Errorf("%s: the new file's flags are %b, want %b", name, r.File.Flags, all)
		}
		if r.Granted&writes != writes || r.MaximalAccess&writes != 0 || r.MaximalAccess&entity.ReadData == 0 {
			t.Errorf("%s: granted %#x, maximal %#x; want write in the first alone", name, r.Granted, r.MaximalAccess)
		}
		if _, err := n.Write(ctx, alice, r.Ref, 0, []byte("x"), vfs.Unstable); err != nil {
			t.Errorf("%s: a write through the open that made the file: %v", name, err)
		}
		if _, err := n.Open(ctx, alice, byName(n.fs.Root, name, vfs.OpenExisting, entity.WriteData)); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s: a second open for write: %v, want ErrAccess", name, err)
		}
	}
	dir := byName(n.fs.Root, "dir", vfs.CreateNew, entity.ListDirectory)
	dir.Create.Kind, dir.Create.Attrs = vfs.CreateDir, dir.Create.Attrs.WithFlags(markReadOnly).WithMode(0o755)
	if r, err := n.Open(ctx, alice, dir); err != nil || !r.File.IsReadOnly() || r.MaximalAccess&entity.AddFile == 0 {
		t.Errorf("a create of a read-only directory: flags %b, maximal %#x, %v; want it marked, adding files allowed", r.File.Flags, r.MaximalAccess, err)
	}
}

// A create of a read-only file to be deleted on close is refused as the marker
// refuses a delete, and one naming a flag that is no marker is invalid; neither
// makes a file.
func TestARefusedMarkedCreateMakesNoFile(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
	n.writableRoot(t)
	doomed := byName(n.fs.Root, "new", vfs.OpenOrCreate, entity.Delete)
	doomed.Create.Attrs, doomed.DeleteOnClose = doomed.Create.Attrs.WithFlags(markReadOnly), true
	masked := doomed
	masked.Create.Attrs = masked.Create.Attrs.WithFlagsIn(markReadOnly, 0) // a create ignores the mask
	sparsed := byName(n.fs.Root, "new", vfs.OpenOrCreate, entity.ReadData)
	sparsed.Create.Attrs = sparsed.Create.Attrs.WithFlags(markSparse)
	for what, c := range map[string]struct {
		req  vfs.OpenRequest
		want error
	}{
		"read-only and deleted on close":                      {doomed, &vfs.AccessError{Cause: vfs.AccessReadOnly}},
		"read-only under an empty mask, and deleted on close": {masked, &vfs.AccessError{Cause: vfs.AccessReadOnly}},
		"sparse": {sparsed, vfs.ErrInvalid},
	} {
		if _, err := n.Open(ctx, pc, c.req); !errors.Is(err, c.want) {
			t.Errorf("a create of a file %s: %v, want %v", what, err, c.want)
		}
		if _, _, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("new")); !errors.Is(err, vfs.ErrNotFound) {
			t.Fatalf("the name after a refused create of a file %s: %v, want ErrNotFound", what, err)
		}
	}
}

// marked makes f, a file of the root holding content and flags, alice's with
// mode.
func (s *attrs) marked(t *testing.T, mode uint32, flags entity.FileFlags) vfs.Handle {
	t.Helper()
	h := s.file(t, "f", s.alice.Principal, mode)
	s.fixture.stored(t, fileOf(h))
	s.must(t, errOf(s.fs.Store.Files().SetAttrs(t.Context(), s.fs.Admin, h, entity.Attrs{}.WithFlags(flags), nil, nil)))
	return h
}

// An overwrite replaces the markers only where it asks, by the overwrite's
// right and not the owner's, leaving sparse alone; it is refused on a file
// hidden or system it does not call so, and for a caller with no write
// attributes, content and markers then unchanged.
func TestAnOverwriteReplacesTheMarkersItIsAskedTo(t *testing.T) {
	unasked := overwriting(nil, "f", markArchive, entity.ReadData)
	unasked.OverwriteMarkers = false
	for _, c := range []struct {
		name  string
		was   entity.FileFlags
		req   vfs.OpenRequest
		noWA  bool // bob's ACL entry grants no write attributes
		want  error
		flags entity.FileFlags
	}{
		{name: "hidden, not said", was: markHidden, req: overwriting(nil, "f", markArchive, entity.ReadData), want: vfs.ErrAccess, flags: markHidden},
		{name: "system, not said", was: markSystem, req: overwriting(nil, "f", markHidden, entity.ReadData), want: vfs.ErrAccess, flags: markSystem},
		{name: "hidden, said", was: markHidden | markSparse, req: overwriting(nil, "f", markHidden|markArchive, entity.ReadData), flags: markHidden | markArchive | markSparse},
		{name: "archive cleared", was: markArchive, req: overwriting(nil, "f", 0, entity.ReadData)},
		{name: "made read-only", req: overwriting(nil, "f", markReadOnly, entity.ReadData), flags: markReadOnly},
		{name: "not asked", was: markHidden, req: unasked, flags: markHidden},
		{name: "no write attributes", req: overwriting(nil, "f", markArchive, entity.ReadData), noWA: true, want: vfs.ErrAccess},
		{name: "no write attributes, nothing to change", was: markArchive, req: overwriting(nil, "f", markArchive, entity.ReadData), noWA: true, want: vfs.ErrAccess, flags: markArchive},
		{name: "no write attributes, not asked", was: markHidden, req: unasked, noWA: true, flags: markHidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAttrs(t)
			ctx := t.Context()
			h := s.marked(t, 0o666, c.was)
			if c.noWA {
				acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | writes | entity.ReadAttributes, Who: entity.Everyone}}}
				s.must(t, errOf(s.fs.Store.Files().SetACL(ctx, s.fs.Admin, h, acl)))
			}
			c.req.Dir = s.fs.Root
			r, err := s.Open(ctx, s.smb(t, "bob-pc", s.bob.Principal), c.req)
			f, gerr := s.GetAttr(ctx, proven(s.fs.Admin.Principal, inLab), h)
			s.must(t, gerr)
			if f.Flags != c.flags || (f.Size == 0) != (c.want == nil) {
				t.Errorf("the file after: flags %b, size %d; want %b, truncated %v", f.Flags, f.Size, c.flags, c.want == nil)
			}
			if c.want != nil {
				if !errors.Is(err, c.want) {
					t.Errorf("the overwrite: %v, want %v", err, c.want)
				}
				return
			}
			if err != nil || r.File.Flags != c.flags || r.Granted != entity.ReadData {
				t.Errorf("the overwrite answered flags %b, granted %#x, %v; want %b and the read it asked", r.File.Flags, r.Granted, err, c.flags)
			}
		})
	}
}

// Hidden, system and archive are set before the truncate, the read-only marker
// after it: a truncate to be retried leaves the file writable, so the same open
// is granted next, and an unprivileged owner's overwrite clears setuid. The open
// that made the file read-only may still write it, and its maximal access may
// not.
func TestAnOverwriteSetsReadOnlyLast(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.marked(t, 0o4755, 0)
	alice := s.smb(t, "alice-pc", s.alice.Principal)
	req := overwriting(s.fs.Root, "f", markArchive|markReadOnly, entity.ReadData|entity.WriteData)
	s.fail(contenttest.OpTruncate, &vfs.Delay{Cause: vfs.DelayCommit})
	if _, err := s.Open(ctx, alice, req); !errors.Is(err, vfs.ErrDelay) {
		t.Fatalf("an overwrite whose truncate is to be retried: %v, want ErrDelay", err)
	}
	if f := s.record(t, h); f.Flags != markArchive {
		t.Errorf("the flags once the truncate failed are %b, want %b", f.Flags, markArchive)
	}
	var during entity.FileFlags
	s.on(contenttest.OpTruncate, func(entity.FileID) { during = s.record(t, h).Flags })
	r, err := s.Open(ctx, alice, req)
	if err != nil {
		t.Fatalf("the same open again: %v, want it granted", err)
	}
	if during != markArchive {
		t.Errorf("the flags at the truncate are %b, want %b", during, markArchive)
	}
	if r.File.Size != 0 || r.File.Flags != markArchive|markReadOnly || r.File.Mode&entity.ModeSetuid != 0 {
		t.Errorf("the file overwritten: size %d, flags %b, mode %o; want empty, %b, no setuid", r.File.Size, r.File.Flags, r.File.Mode, markArchive|markReadOnly)
	}
	if r.Granted&entity.WriteData == 0 || r.MaximalAccess&writes != 0 {
		t.Errorf("granted %#x, maximal %#x; want write data in the first alone", r.Granted, r.MaximalAccess)
	}
}

// A watch hears the markers an overwrite set, one whose truncate then failed
// included.
func TestAnOverwriteReportsItsMarkers(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.marked(t, 0o644, 0)
	alice, cb := s.connected(t, signedIn(s.alice.Principal, 1), smb("alice-pc", 1))
	s.must(t, errOf(s.Watch(ctx, alice, vfs.WatchSpec{Dir: s.fs.Root, Filter: openstate.ChangeAttrs})))
	s.fail(contenttest.OpTruncate, vfs.ErrIO)
	if _, err := s.Open(ctx, alice, overwriting(s.fs.Root, "f", markArchive, entity.ReadData)); !errors.Is(err, vfs.ErrIO) {
		t.Fatalf("an overwrite whose truncate fails: %v, want ErrIO", err)
	}
	if what := heard(t, s, cb, "f")["f"]; what&openstate.ChangeAttrs == 0 || what&openstate.ChangeSize != 0 {
		t.Errorf("the failed overwrite was reported as %b, want ChangeAttrs and no size", what)
	}
}

// The store replaces markers for an overwrite alone: no other flag, no
// directory or link, and not for a caller without both write data and write
// attributes.
func TestTheStoreReplacesMarkersAlone(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	files := s.fs.Store.Files()
	h := s.marked(t, 0o644, 0)
	d, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "d", metadata.Dir(0o777))
	set := func(ctx context.Context, id entity.Identity, h vfs.Handle, x entity.FileFlags) error {
		return storeErr(errOf(files.OverwriteMarkers(ctx, id, h, x, x)))
	}
	if err := set(ctx, s.fs.Admin, h, entity.FlagImmutable); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("immutable set as a marker: %v, want ErrInvalid", err)
	}
	if err := set(ctx, s.fs.Admin, d, markHidden); !errors.Is(err, vfs.ErrIsDir) {
		t.Errorf("a directory's markers replaced: %v, want ErrIsDir", err)
	}
	link, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "link", metadata.Symlink("f"))
	if err := set(ctx, s.fs.Admin, link, markHidden); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a symbolic link's markers replaced: %v, want ErrInvalid", err)
	}
	for what, granted := range map[string]entity.AccessMask{"write data": entity.WriteData, "write attributes": entity.WriteAttributes} {
		acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | granted, Who: entity.Everyone}}}
		s.must(t, errOf(files.SetACL(ctx, s.fs.Admin, h, acl)))
		if err := set(ctx, entity.Identity{Principal: s.bob.Principal}, h, markHidden); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("markers replaced by a caller granted %s alone: %v, want ErrAccess", what, err)
		}
	}
	if f := s.record(t, h); f.Flags != 0 {
		t.Errorf("the flags after the refusals are %b, want none", f.Flags)
	}
}
