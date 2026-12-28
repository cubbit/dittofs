package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// refusal is err as a table names it: the TypeError it is, whole, or err.
func refusal(err error) error {
	var te *vfs.TypeError
	if errors.As(err, &te) {
		return te
	}
	return err
}

// refusedAs reports whether err is refused as want has it: the same TypeError,
// Symlink included, or no TypeError and want under errors.Is.
func refusedAs(err, want error) bool {
	var got, wt *vfs.TypeError
	if errors.As(want, &wt) {
		return errors.As(err, &got) && *got == *wt
	}
	return !errors.As(err, &got) && errors.Is(err, want)
}

// An open that states the type it opens opens that type alone, by name and by
// handle: any other is refused a TypeError, and records nothing, so an open by
// another client is served beside the deny mode the refused one asked.
func TestAnOpenOpensTheTypeItStates(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	admin := n.fs.Admin.Principal
	pc, other := n.smbClient(t, "pc", admin), n.smbClient(t, "other-pc", admin)
	handles := map[string]vfs.Handle{}
	for name, f := range map[string]metadata.NewFile{
		"file": metadata.Regular(0o666), "dir": metadata.Dir(0o777), "link": metadata.Symlink("dir"),
		"fifo": metadata.Device(entity.FIFO, 0o666, entity.DeviceID{}),
	} {
		handles[name], _ = n.fs.Create(t, n.fs.Admin, n.fs.Root, name, f)
	}
	notDir, isDir := &vfs.TypeError{Err: vfs.ErrNotDir}, &vfs.TypeError{Err: vfs.ErrIsDir}
	for field, c := range map[string]struct {
		set     func(*vfs.OpenRequest)
		refused map[string]error
	}{
		"RegularOnly": {func(r *vfs.OpenRequest) { r.RegularOnly = true }, map[string]error{
			"dir": isDir, "link": &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}, "fifo": &vfs.TypeError{Err: vfs.ErrInvalid}}},
		"DirectoryOnly": {func(r *vfs.OpenRequest) { r.DirectoryOnly = true }, map[string]error{
			"file": notDir, "link": &vfs.TypeError{Err: vfs.ErrNotDir, Symlink: true}, "fifo": notDir}},
		"NonDirectory":  {func(r *vfs.OpenRequest) { r.NonDirectory = true }, map[string]error{"dir": isDir}},
		"RefuseSymlink": {func(r *vfs.OpenRequest) { r.RefuseSymlink = true }, map[string]error{"link": &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}}},
	} {
		for name, h := range handles {
			for by, req := range map[string]vfs.OpenRequest{
				"name":   byName(n.fs.Root, name, vfs.OpenExisting, entity.ReadData),
				"handle": {H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData},
			} {
				plain := req
				req.Deny = entity.ReadData
				c.set(&req)
				r, err := n.Open(ctx, pc, req)
				if want := c.refused[name]; want != nil {
					if !refusedAs(err, want) {
						t.Errorf("an open of %s by %s with %s: %v, want %v", name, by, field, refusal(err), want)
					}
					if beside, err := n.Open(ctx, other, plain); err != nil {
						t.Errorf("another client's open of %s beside the one %s refused: %v, want it served", name, field, err)
					} else {
						n.must(t, errOf(n.Close(ctx, other, beside.Ref, vfs.Seqs{})))
					}
					continue
				}
				if err != nil {
					t.Errorf("an open of %s by %s with %s: %v, want it open", name, by, field, err)
					continue
				}
				n.must(t, errOf(n.Close(ctx, pc, r.Ref, vfs.Seqs{})))
			}
		}
	}
}

// A type is judged before the caller's rights and before open state: a caller
// with no right on a file another client holds leased is told its type, and the
// lease is not recalled. A CreateNew of the name is ErrExist first.
func TestATypeIsJudgedBeforeRightsAndRecalls(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	h, f := n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o600))
	holder, cb := n.connected(t, signedIn(n.fs.Admin.Principal, 1), smb("holder", 1))
	leased(t, n.shares, holder.Client, n.fs.Admin.Principal, 1, f.ID, 1)
	pc := n.smbClient(t, "pc", n.user(t, "alice", "", n.share, entity.AccessReadWrite).Principal)
	for by, req := range map[string]vfs.OpenRequest{"name": byName(n.fs.Root, "f", vfs.OpenExisting, entity.WriteData), "handle": {H: h, Access: entity.WriteData}} {
		req.Disposition, req.Deny = vfs.OpenExisting, entity.ReadData
		if _, err := n.Open(ctx, pc, req); !errors.Is(err, vfs.ErrAccess) {
			t.Fatalf("alice's open by %s, stating no type: %v, want ErrAccess", by, err)
		}
		req.DirectoryOnly = true
		if _, err := n.Open(ctx, pc, req); !refusedAs(err, &vfs.TypeError{Err: vfs.ErrNotDir}) {
			t.Errorf("alice's open by %s of a directory alone: %v, want ErrNotDir", by, err)
		}
	}
	made := byName(n.fs.Root, "f", vfs.CreateNew, entity.ReadData)
	made.DirectoryOnly, made.Create.Kind = true, vfs.CreateDir
	if _, err := n.Open(ctx, pc, made); !refusedAs(err, vfs.ErrExist) {
		t.Errorf("a CreateNew of a directory alone over a file: %v, want ErrExist", err)
	}
	none(t, n.Filesystem, "the lease holder", cb)
}

// RefuseSymlink refuses a symbolic link before everything else the lookup
// decides, whatever the disposition and the type stated, a CreateNew's
// ErrExist included, and answers the link's file, its target among it, and no
// more; the link stays, unopened.
func TestRefuseSymlinkAnswersTheLink(t *testing.T) {
	n := newNames(t)
	n.writableRoot(t)
	ctx := t.Context()
	h, link := n.fs.Create(t, n.fs.Admin, n.fs.Root, "link", metadata.Symlink("a/b"))
	pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
	want := &vfs.TypeError{Err: vfs.ErrInvalid, Symlink: true}
	for _, d := range []vfs.Disposition{vfs.OpenExisting, vfs.CreateNew, vfs.OpenOrCreate, vfs.Overwrite, vfs.OverwriteOrCreate, vfs.Supersede} {
		for field, set := range map[string]func(*vfs.OpenRequest){
			"no type":       func(*vfs.OpenRequest) {},
			"RegularOnly":   func(r *vfs.OpenRequest) { r.RegularOnly = true },
			"DirectoryOnly": func(r *vfs.OpenRequest) { r.DirectoryOnly, r.Create.Kind = true, vfs.CreateDir },
			"NonDirectory":  func(r *vfs.OpenRequest) { r.NonDirectory = true },
		} {
			named, held := byName(n.fs.Root, "link", d, entity.ReadData), vfs.OpenRequest{H: h, Disposition: d, Access: entity.ReadData}
			for by, req := range map[string]vfs.OpenRequest{"name": named, "handle": held} {
				req.RefuseSymlink = true
				set(&req)
				r, err := n.Open(ctx, pc, req)
				if !refusedAs(err, want) {
					t.Errorf("an open by %s, disposition %v, stating %s: %v, want %v", by, d, field, refusal(err), want)
				}
				if r.File.ID != link.ID || string(r.File.Target) != "a/b" || r.Ref.Kind != 0 || r.Granted != 0 || r.Created {
					t.Errorf("an open by %s, disposition %v, stating %s answered %+v, want the link's file alone", by, d, field, r)
				}
			}
		}
	}
	exclusive := byName(n.fs.Root, "link", vfs.CreateNew, entity.ReadData)
	exclusive.RefuseSymlink, exclusive.Create.Verifier = true, &[8]byte{1}
	if r, err := n.Open(ctx, pc, exclusive); !refusedAs(err, want) || r.File.ID != link.ID {
		t.Errorf("an exclusive create over a link: file %v, %v; want the link's and %v", r.File.ID, refusal(err), want)
	}
	if _, f, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("link")); err != nil || f.ID != link.ID {
		t.Errorf("the link after the refused opens: %v, %v; want it unchanged", f.ID, err)
	}
	made := byName(n.fs.Root, "new", vfs.CreateNew, entity.ReadData)
	made.RefuseSymlink = true
	if r, err := n.Open(ctx, pc, made); err != nil || !r.Created {
		t.Errorf("a CreateNew of a free name with RefuseSymlink: created %v, %v; want it made", r.Created, err)
	}
}

// Types that cannot be met together, or by the file the open would create, are
// refused ErrInvalid from the request alone, though its name is a symbolic link
// or names nothing, and nothing is made.
func TestTypesThatDisagreeAreInvalid(t *testing.T) {
	n := newNames(t)
	n.writableRoot(t)
	ctx := t.Context()
	link, _ := n.fs.Create(t, n.fs.Admin, n.fs.Root, "link", metadata.Symlink("a"))
	pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
	for what, req := range map[string]vfs.OpenRequest{
		"a directory alone, and none":              {DirectoryOnly: true, NonDirectory: true, Disposition: vfs.OpenExisting},
		"a directory and a regular file alone":     {DirectoryOnly: true, RegularOnly: true, Disposition: vfs.OpenExisting},
		"a directory alone, creating a file":       {DirectoryOnly: true, Disposition: vfs.OpenOrCreate, Create: vfs.CreateArgs{Kind: vfs.CreateRegular}},
		"anything but one, creating a directory":   {NonDirectory: true, Disposition: vfs.CreateNew, Create: vfs.CreateArgs{Kind: vfs.CreateDir}},
		"a regular file alone, making a directory": {RegularOnly: true, Disposition: vfs.OpenOrCreate, Create: vfs.CreateArgs{Kind: vfs.CreateDir}},
		"no link, making one":                      {Disposition: vfs.CreateNew, Create: vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("a")}},
		"a directory alone, superseding by a file": {DirectoryOnly: true, Disposition: vfs.Supersede, Create: vfs.CreateArgs{Kind: vfs.CreateRegular}},
	} {
		for _, name := range []string{"new", "link"} {
			req.Dir, req.Name, req.Access, req.RefuseSymlink = n.fs.Root, []byte(name), entity.ReadData, true
			if r, err := n.Open(ctx, pc, req); !refusedAs(err, vfs.ErrInvalid) || !r.File.ID.IsZero() {
				t.Errorf("an open of %s stating %s: file %v, %v; want the bare ErrInvalid and no file", name, what, r.File.ID, err)
			}
		}
	}
	if _, _, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("new")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("the name the refused opens gave: %v, want ErrNotFound", err)
	}
	root, _, err := n.Root(ctx, n.admin, vfs.ShareRef{})
	n.must(t, err)
	if _, err := n.Open(ctx, pc, vfs.OpenRequest{H: root, DirectoryOnly: true, NonDirectory: true, Disposition: vfs.OpenExisting}); !refusedAs(err, vfs.ErrInvalid) {
		t.Errorf("an open of the pseudo-root stating a directory alone, and none: %v, want ErrInvalid", err)
	}
	// A lookup in the link would be ErrNotDir.
	early := byName(link, "x", vfs.OpenExisting, entity.ReadData)
	early.DirectoryOnly, early.NonDirectory = true, true
	if _, err := n.Open(ctx, pc, early); !refusedAs(err, vfs.ErrInvalid) {
		t.Errorf("types that disagree, in a directory that is a link: %v, want the bare ErrInvalid", refusal(err))
	}
	// A disposition that creates nothing says nothing by its Create.Kind.
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o666))
	over := byName(n.fs.Root, "f", vfs.Overwrite, entity.ReadData)
	over.DirectoryOnly = true
	if _, err := n.Open(ctx, pc, over); !refusedAs(err, &vfs.TypeError{Err: vfs.ErrNotDir}) {
		t.Errorf("an overwrite of a directory alone over a file: %v, want ErrNotDir", refusal(err))
	}
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "dir", metadata.Dir(0o777))
	dir := byName(n.fs.Root, "dir", vfs.OpenExisting, entity.ListDirectory)
	dir.DirectoryOnly = true
	if _, err := n.Open(ctx, pc, dir); err != nil {
		t.Errorf("an open of an existing directory alone, its Create.Kind a file: %v, want it open", err)
	}
	made := byName(n.fs.Root, "made", vfs.OpenOrCreate, entity.ListDirectory)
	made.DirectoryOnly, made.Create.Kind = true, vfs.CreateDir
	if r, err := n.Open(ctx, pc, made); err != nil || !r.Created || !r.File.IsDir() {
		t.Errorf("an open creating a directory alone: created %v, %v; want the directory", r.Created, err)
	}
}
