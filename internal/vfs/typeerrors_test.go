package vfs_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// At every site that refuses a call for the type of a file one of its
// handles names, or of the file an Open opens, by its handle or by its name,
// the refusal is a TypeError of the sentinel the site returns, Symlink set
// for a symbolic link alone, and still that sentinel under errors.Is: a
// handle that is no directory where a directory is needed is ErrNotDir, and
// a directory or a file that holds no content where content is needed, or
// anything but a regular file where an Open asks a regular file alone,
// ErrIsDir or ErrInvalid (RFC 17 §4.3).
func TestATypeRefusalNamesTheHandlesType(t *testing.T) {
	s := memory.New(t)
	ctx, admin, root := t.Context(), s.Admin(), s.Store.Root
	nameOf := map[string][]byte{} // each file's name in root, by its handle
	create := func(name string, a vfs.CreateArgs) vfs.Handle {
		t.Helper()
		r, err := s.Create(ctx, admin, root, []byte(name), a)
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		nameOf[string(r.Handle)] = []byte(name)
		return r.Handle
	}
	files := map[string]vfs.Handle{
		"a directory":       create("dir", vfs.CreateArgs{Kind: vfs.CreateDir}),
		"a symbolic link":   create("link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("dir")}),
		"a FIFO":            create("fifo", vfs.CreateArgs{Kind: vfs.CreateFifo}),
		"a regular file":    create("file", vfs.CreateArgs{Kind: vfs.CreateRegular}),
		"the copy's target": create("other", vfs.CreateArgs{Kind: vfs.CreateRegular}),
	}
	if _, err := s.Write(ctx, admin, vfs.Anonymous(files["the copy's target"]), 0, []byte("abc"), vfs.Unstable); err != nil {
		t.Fatalf("Write: %v", err)
	}
	other := files["the copy's target"]
	owner := vfs.LockOwner{Name: []byte("lo")}
	one := vfs.ByteRange{Length: 1}
	extent := []vfs.Extent{{Len: 1}}
	notDir := []string{"a symbolic link", "a FIFO", "a regular file"}
	noContent := []string{"a directory", "a symbolic link", "a FIFO"}
	for _, site := range []struct {
		name  string
		types []string
		call  func(h vfs.Handle) error
	}{
		{"Lookup", notDir, func(h vfs.Handle) error {
			_, _, err := s.Lookup(ctx, admin, h, []byte("x"))
			return err
		}},
		{`Lookup of ".."`, notDir, func(h vfs.Handle) error {
			_, _, err := s.Lookup(ctx, admin, h, []byte(".."))
			return err
		}},
		{`SecInfo of ".."`, notDir, func(h vfs.Handle) error {
			_, err := s.SecInfo(ctx, admin, h, []byte(".."))
			return err
		}},
		{"LookupEntry", notDir, func(h vfs.Handle) error {
			_, err := s.LookupEntry(ctx, admin, h, []byte("x"), vfs.EntryHandle|vfs.EntryFile)
			return err
		}},
		{"ReadDir", notDir, func(h vfs.Handle) error {
			_, err := s.ReadDir(ctx, admin, h, 0, 0, vfs.EntryHandle|vfs.EntryFile)
			return err
		}},
		{"Create", notDir, func(h vfs.Handle) error {
			_, err := s.Create(ctx, admin, h, []byte("x"), vfs.CreateArgs{Kind: vfs.CreateRegular})
			return err
		}},
		{"Link", notDir, func(h vfs.Handle) error {
			_, err := s.Link(ctx, admin, h, []byte("x"), other)
			return err
		}},
		{"Unlink", notDir, func(h vfs.Handle) error {
			_, err := s.Unlink(ctx, admin, vfs.Target{H: h}, []byte("x"))
			return err
		}},
		{"Rmdir", notDir, func(h vfs.Handle) error {
			_, err := s.Rmdir(ctx, admin, vfs.Target{H: h}, []byte("x"))
			return err
		}},
		{"Rename from it", notDir, func(h vfs.Handle) error {
			_, err := s.Rename(ctx, admin, vfs.Target{H: h}, []byte("x"), root, []byte("y"), false)
			return err
		}},
		{"Rename into it", notDir, func(h vfs.Handle) error {
			_, err := s.Rename(ctx, admin, vfs.Target{H: root}, []byte("other"), h, []byte("y"), false)
			return err
		}},
		{"Watch", notDir, func(h vfs.Handle) error {
			_, err := s.Watch(ctx, admin, vfs.WatchSpec{Dir: h, Filter: openstate.ChangeAddEntry})
			return err
		}},
		{"Open by name in it", notDir, func(h vfs.Handle) error {
			_, err := s.Open(ctx, admin, vfs.OpenRequest{Dir: h, Name: []byte("x"), Disposition: vfs.OpenOrCreate, Access: entity.ReadData})
			return err
		}},
		{"Link to it", []string{"a directory"}, func(h vfs.Handle) error {
			_, err := s.Link(ctx, admin, root, []byte("x"), h)
			return err
		}},
		{"Open to overwrite", noContent, func(h vfs.Handle) error {
			_, err := s.Open(ctx, admin, vfs.OpenRequest{H: h, Disposition: vfs.Overwrite, Access: entity.ReadData})
			return err
		}},
		{"Open by name to overwrite", noContent, func(h vfs.Handle) error {
			_, err := s.Open(ctx, admin, vfs.OpenRequest{Dir: root, Name: nameOf[string(h)], Disposition: vfs.Overwrite, Access: entity.ReadData})
			return err
		}},
		{"Open of a regular file alone", noContent, func(h vfs.Handle) error {
			_, err := s.Open(ctx, admin, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData, RegularOnly: true})
			return err
		}},
		{"Open by name of a regular file alone", noContent, func(h vfs.Handle) error {
			_, err := s.Open(ctx, admin, vfs.OpenRequest{Dir: root, Name: nameOf[string(h)], Disposition: vfs.OpenExisting, Access: entity.ReadData, RegularOnly: true})
			return err
		}},
		{"Read", noContent, func(h vfs.Handle) error {
			_, err := s.Read(ctx, admin, vfs.Anonymous(h), 0, make([]byte, 1))
			return err
		}},
		{"Write", noContent, func(h vfs.Handle) error {
			_, err := s.Write(ctx, admin, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
			return err
		}},
		{"Commit", noContent, func(h vfs.Handle) error {
			_, err := s.Commit(ctx, admin, vfs.Anonymous(h), 0, 0)
			return err
		}},
		{"Deallocate", noContent, func(h vfs.Handle) error {
			_, err := s.Deallocate(ctx, admin, vfs.Anonymous(h), 0, 1)
			return err
		}},
		{"Seek", noContent, func(h vfs.Handle) error {
			_, _, err := s.Seek(ctx, admin, vfs.Anonymous(h), 0, vfs.SeekData, 0)
			return err
		}},
		{"SetAttr of the size", noContent, func(h vfs.Handle) error {
			_, err := s.SetAttr(ctx, admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0)})
			return err
		}},
		{"Copy from it", noContent, func(h vfs.Handle) error {
			_, err := s.Copy(ctx, admin, vfs.CopyArgs{Src: vfs.Anonymous(h), Dst: vfs.Anonymous(other), Extents: extent})
			return err
		}},
		{"Copy to it", noContent, func(h vfs.Handle) error {
			_, err := s.Copy(ctx, admin, vfs.CopyArgs{Src: vfs.Anonymous(other), Dst: vfs.Anonymous(h), Extents: extent})
			return err
		}},
		{"Clone from it", noContent, func(h vfs.Handle) error {
			_, err := s.Clone(ctx, admin, vfs.CopyArgs{Src: vfs.Anonymous(h), Dst: vfs.Anonymous(other), Extents: extent})
			return err
		}},
		{"Clone to it", noContent, func(h vfs.Handle) error {
			_, err := s.Clone(ctx, admin, vfs.CopyArgs{Src: vfs.Anonymous(other), Dst: vfs.Anonymous(h), Extents: extent})
			return err
		}},
		{"Lock", noContent, func(h vfs.Handle) error {
			_, err := s.Lock(ctx, admin, vfs.Anonymous(h), vfs.LockReq{Owner: owner, Ranges: []vfs.LockRange{{ByteRange: one, Exclusive: true}}})
			return err
		}},
		{"TestLock", noContent, func(h vfs.Handle) error {
			_, err := s.TestLock(ctx, admin, vfs.Anonymous(h), owner, one, true)
			return err
		}},
	} {
		for _, kind := range site.types {
			// A directory is refused ErrIsDir wherever it is refused; any
			// other type ErrInvalid where content is needed, else ErrNotDir.
			sentinel := vfs.ErrNotDir
			switch {
			case kind == "a directory":
				sentinel = vfs.ErrIsDir
			case slices.Contains(site.types, "a directory"):
				sentinel = vfs.ErrInvalid
			}
			want := &vfs.TypeError{Err: sentinel, Symlink: kind == "a symbolic link"}
			err := site.call(files[kind])
			var got *vfs.TypeError
			if !errors.As(err, &got) || *got != *want || !errors.Is(err, sentinel) {
				t.Errorf("%s on %s: %v, want %v", site.name, kind, err, want)
			}
		}
	}
	pseudo, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	for what, req := range map[string]vfs.OpenRequest{
		"by its handle":            {H: pseudo},
		"of a share's mount in it": {Dir: pseudo, Name: []byte("data")},
	} {
		req.Disposition, req.Access = vfs.OpenExisting, entity.ReadData
		_, err = s.Open(ctx, admin, req)
		if want := (&vfs.TypeError{Err: vfs.ErrIsDir}); !errors.Is(err, want) {
			t.Errorf("Open of the pseudo-root %s: %v, want %v", what, err, want)
		}
	}
}

// A refusal for an entry met by name, which no handle of the call names and
// no Open opens, carries no TypeError: a rename of a directory over a
// symbolic link's entry and a removal of a symbolic link's entry by Rmdir
// are the bare ErrNotDir (RFC 17 §4.3).
func TestARefusalForAnEntryNamesNoType(t *testing.T) {
	s := memory.New(t)
	ctx, admin, root := t.Context(), s.Admin(), s.Store.Root
	for name, a := range map[string]vfs.CreateArgs{
		"dir":  {Kind: vfs.CreateDir},
		"link": {Kind: vfs.CreateSymlink, Target: []byte("dir")},
	} {
		if _, err := s.Create(ctx, admin, root, []byte(name), a); err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
	}
	_, renamed := s.Rename(ctx, admin, vfs.Target{H: root}, []byte("dir"), root, []byte("link"), false)
	_, removed := s.Rmdir(ctx, admin, vfs.Target{H: root}, []byte("link"))
	for _, c := range []struct {
		what string
		err  error
		want error
	}{
		{"a rename of a directory over a symbolic link", renamed, vfs.ErrNotDir},
		{"Rmdir of a symbolic link", removed, vfs.ErrNotDir},
	} {
		var te *vfs.TypeError
		if !errors.Is(c.err, c.want) || errors.As(c.err, &te) {
			t.Errorf("%s: %v, want the bare %v", c.what, c.err, c.want)
		}
	}
}
