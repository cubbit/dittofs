package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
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
	s.must(t, errOf(s.fs.Store.Files().SetAttrs(t.Context(), s.fs.Admin, h, entity.Attrs{}.WithFlags(flags), nil, nil, nil)))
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

// Every disposition that overwrites replaces the markers, by name or by handle.
func TestEveryOverwriteReplacesTheMarkers(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.marked(t, 0o644, 0)
	alice := s.smb(t, "alice-pc", s.alice.Principal)
	for _, d := range []vfs.Disposition{vfs.Overwrite, vfs.OverwriteOrCreate, vfs.Supersede} {
		for _, by := range []string{"name", "handle"} {
			s.must(t, errOf(s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)))
			req := overwriting(s.fs.Root, "f", markArchive, entity.ReadData)
			req.Disposition = d
			if by == "handle" {
				req.Dir, req.Name, req.H = nil, nil, h
			}
			if r, err := s.Open(ctx, alice, req); err != nil || r.File.Flags != markArchive {
				t.Errorf("an open of disposition %v by %s: flags %b, %v; want %b", d, by, r.File.Flags, err, markArchive)
			}
		}
	}
}

// An overwrite whose markers the store fails to set is refused and undone: at
// the first ones the content stands, at the read-only one the file is empty and
// may still be written.
func TestAnOverwriteWhoseMarkersFailIsUndone(t *testing.T) {
	for _, c := range []struct {
		name  string
		fails int // which OverwriteMarkers fails, from 1
		flags entity.FileFlags
		empty bool
	}{
		{name: "the first markers", fails: 1},
		{name: "the read-only marker", fails: 2, flags: markArchive, empty: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := &failKV{}
			sh := startShares(t, newFixtureOver(t, Deps{}, metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db.KV = memKV(tb); return db })), nil)
			sh.must(t, sh.tab.Recovery().ServeShard(t.Context(), sh.share, 0, 1))
			s := &attrs{shares: sh, alice: sh.user(t, "alice", "", sh.share, entity.AccessReadWrite)}
			ctx := t.Context()
			h := s.marked(t, 0o644, 0)
			alice := s.smb(t, "alice-pc", s.alice.Principal)
			sets := 0
			db.failing(func(update bool) error {
				if update && onStack("metadata.Files.OverwriteMarkers") {
					if sets++; sets == c.fails {
						return errors.New("disk gone")
					}
				}
				return nil
			})
			if _, err := s.Open(ctx, alice, overwriting(s.fs.Root, "f", markArchive|markReadOnly, entity.ReadData)); !errors.Is(err, vfs.ErrUnavailable) {
				t.Errorf("the overwrite: %v, want ErrUnavailable", err)
			}
			db.failing(nil)
			if f, err := s.GetAttr(ctx, proven(s.fs.Admin.Principal, inLab), h); err != nil || f.Flags != c.flags || (f.Size == 0) != c.empty {
				t.Errorf("the file after: flags %b, size %d, %v; want %b, empty %v", f.Flags, f.Size, err, c.flags, c.empty)
			}
			alone := byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
			alone.Deny = entity.ReadData
			if _, err := s.Open(ctx, alice, alone); err != nil {
				t.Errorf("an open denying read after the refused one: %v, want none held beside it", err)
			}
		})
	}
}

// A watch hears what an overwrite changed: the markers alone where its truncate
// failed after them, else the size and times too.
func TestAnOverwriteReportsItsMarkers(t *testing.T) {
	for name, c := range map[string]struct {
		marks entity.FileFlags
		sent  []vfs.Xattr
		fails error
		want  openstate.ChangeMask
	}{
		"a truncate that fails": {marks: markArchive, fails: vfs.ErrIO, want: openstate.ChangeAttrs},
		"a truncate that works": {marks: markArchive, want: openstate.ChangeAttrs | openstate.ChangeSize | openstate.ChangeTimes},
		"xattrs alone":          {sent: []vfs.Xattr{{Name: []byte("tag"), Value: []byte("v")}}, fails: vfs.ErrIO, want: openstate.ChangeAttrs},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAttrs(t)
			ctx := t.Context()
			s.marked(t, 0o644, 0)
			alice, cb := s.connected(t, signedIn(s.alice.Principal, 1), smb("alice-pc", 1))
			s.must(t, errOf(s.Watch(ctx, alice, vfs.WatchSpec{Dir: s.fs.Root, Filter: c.want})))
			s.fail(contenttest.OpTruncate, c.fails)
			req := overwriting(s.fs.Root, "f", c.marks, entity.ReadData)
			req.Create.Xattrs = c.sent
			if _, err := s.Open(ctx, alice, req); !errors.Is(err, c.fails) {
				t.Fatalf("the overwrite: %v, want %v", err, c.fails)
			}
			if what := heard(t, s, cb, "f")["f"]; what != c.want {
				t.Errorf("the overwrite was reported as %b, want %b", what, c.want)
			}
		})
	}
}

// An overwrite carrying xattrs asks the right to write them, and a list the
// store refuses is refused with the overwrite: either way the file keeps its
// content and its xattrs. The right is judged with the open's others, before
// the deny modes held. One carrying none asks no such right.
func TestAnOverwritesXattrsAreJudgedBeforeItsContent(t *testing.T) {
	tag := func(name, value string) vfs.Xattr { return vfs.Xattr{Name: []byte(name), Value: []byte(value)} }
	for _, c := range []struct {
		name string
		sent []vfs.Xattr
		noNA bool // bob's ACL entry grants no write of named attributes
		held bool // another open denies writing
		want error
		tag  string // the value "tag" has after
	}{
		{name: "granted", sent: []vfs.Xattr{tag("TAG", "sent")}, tag: "sent"},
		{name: "without the right", sent: []vfs.Xattr{tag("TAG", "sent")}, noNA: true, held: true, want: vfs.ErrAccess, tag: "kept"},
		{name: "without the right, none sent", noNA: true, tag: "kept"},
		{name: "a name refused", sent: []vfs.Xattr{tag("TAG", "sent"), tag("", "v")}, want: vfs.ErrInvalid, tag: "kept"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAttrs(t)
			ctx := t.Context()
			h := s.marked(t, 0o666, 0)
			s.must(t, s.fs.Store.Files().SetXattr(ctx, s.fs.Admin, h, tag("tag", "kept"), nil))
			if c.noNA {
				acl := entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.ReadData | writes | entity.ReadAttributes | entity.WriteAttributes, Who: entity.Everyone}}}
				s.must(t, errOf(s.fs.Store.Files().SetACL(ctx, s.fs.Admin, h, acl)))
			}
			if c.held {
				holding := byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
				holding.Deny = entity.WriteData
				s.must(t, errOf(s.Open(ctx, s.smb(t, "alice-pc", s.alice.Principal), holding)))
			}
			req := overwriting(s.fs.Root, "f", markArchive, entity.ReadData)
			req.Create.Xattrs = c.sent
			r, err := s.Open(ctx, s.smb(t, "bob-pc", s.bob.Principal), req)
			if !errors.Is(err, c.want) || r.Granted&entity.WriteNamedAttrs != 0 {
				t.Errorf("the overwrite: %v, granted %#x; want %v, and no right it did not ask", err, r.Granted, c.want)
			}
			admin := proven(s.fs.Admin.Principal, inLab)
			f, err := s.GetAttr(ctx, admin, h)
			s.must(t, err)
			if done := c.want == nil; (f.Size == 0) != done || (f.Flags == markArchive) != done {
				t.Errorf("the file after: size %d, flags %b; want it overwritten %t", f.Size, f.Flags, done)
			}
			xs, err := s.Xattrs(ctx, admin, h)
			s.must(t, err)
			if len(xs) != 1 || string(xs[0].Name) != "tag" || string(xs[0].Value) != c.tag {
				t.Errorf("the file's xattrs after: %q, want tag=%s alone", xs, c.tag)
			}
		})
	}
}
