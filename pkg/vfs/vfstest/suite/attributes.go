package suite

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

func attributes(t *testing.T, newFile func(t *testing.T) File) {
	// Xattrs answers names in byte order, whatever order they were set in:
	// no case fold and no collation, so an adapter can page a listing by
	// position.
	t.Run("XattrsInByteOrder", func(t *testing.T) {
		f := newFile(t)
		for _, name := range []string{"b", "\xc3\xa9", "B", "ab", "z", "a"} {
			x := vfs.Xattr{Name: []byte(name), Value: []byte("v")}
			if _, err := f.SetXattr(t.Context(), f.Call, vfs.Target{H: f.H}, x, vfs.XattrCreate); err != nil {
				t.Fatalf("SetXattr(%q): %v", name, err)
			}
		}
		xs, err := f.Xattrs(t.Context(), f.Call, f.H)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, x := range xs {
			got = append(got, string(x.Name))
		}
		if want := []string{"B", "a", "ab", "b", "z", "\xc3\xa9"}; !slices.Equal(got, want) {
			t.Errorf("Xattrs answered %q, want %q", got, want)
		}
	})

	// ChangeXattrs matches names without case and applies its list whole or
	// not at all, through the call an adapter makes.
	t.Run("ChangeXattrsIsAllOrNone", func(t *testing.T) {
		f := newFile(t)
		change := func(xs ...vfs.Xattr) error {
			_, err := f.ChangeXattrs(t.Context(), f.Call, vfs.Target{H: f.H}, xs)
			return err
		}
		holds := func(after string, want ...string) {
			t.Helper()
			holdsXattrs(t, f, f.H, after, want...)
		}
		if err := change(vfs.Xattr{Name: []byte("Tag"), Value: []byte("1")}, vfs.Xattr{Name: []byte("other"), Value: []byte("o")}, vfs.Xattr{Name: []byte("TAG"), Value: []byte("2")}); err != nil {
			t.Fatalf("ChangeXattrs: %v", err)
		}
		holds("two sets of one name", "Tag=2", "other=o")
		if err := change(vfs.Xattr{Name: []byte("tag")}, vfs.Xattr{}); !errors.Is(err, &vfs.InvalidError{Cause: vfs.BadName}) {
			t.Errorf("a list ending in an empty name: %v, want ErrInvalid with cause BadName", err)
		}
		holds("a refused list", "Tag=2", "other=o")
		if err := change(vfs.Xattr{Name: []byte("tag")}, vfs.Xattr{Name: []byte("absent")}); err != nil {
			t.Errorf("removing a held name and an absent one: %v", err)
		}
		holds("the removal", "other=o")
	})

	// A create, and an open that creates, apply their xattrs to the new file
	// as ChangeXattrs would, and make no file where it refuses the list.
	t.Run("ACreateSetsItsXattrs", func(t *testing.T) {
		f := newFile(t)
		c, id := connected(t, f, vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("creator"), Boot: [8]byte{1}, Recovery: vfs.RecoverStatus})
		half := strings.Repeat("v", xattrValueMax/2)
		past := make([]vfs.Xattr, 0, xattrsPerFile+1)
		for i := range cap(past) {
			past = append(past, xattr(fmt.Sprintf("k%04d", i), "v"))
		}
		for how, create := range map[string]func(name string, ca vfs.CreateArgs) (vfs.Handle, error){
			"Create": func(name string, ca vfs.CreateArgs) (vfs.Handle, error) {
				r, err := f.Create(t.Context(), f.Call, f.Dir, []byte(name), ca)
				return r.Handle, err
			},
			"Open": func(name string, ca vfs.CreateArgs) (vfs.Handle, error) {
				r, err := f.Open(t.Context(), c, vfs.OpenRequest{
					Dir: f.Dir, Name: []byte(name), Disposition: vfs.OpenOrCreate, Create: ca, Access: vfs.ReadData,
					Owner: vfs.LockOwner{Client: id, Name: []byte(name)},
				})
				return r.Ref.Handle, err
			},
		} {
			for _, row := range []struct {
				name string
				xs   []vfs.Xattr
				want []string
				err  error // where set, the refusal, and no file made
			}{
				{"two spellings of one name", []vfs.Xattr{xattr("Foo", "1"), xattr("foo", "2")}, []string{"Foo=2"}, nil},
				{"a set, then an empty value", []vfs.Xattr{xattr("Bar", "1"), xattr("bar", "")}, nil, nil},
				{"an empty name last", []vfs.Xattr{xattr("a", "1"), xattr("", "v")}, nil, &vfs.InvalidError{Cause: vfs.BadName}},
				{"a name past the bound", []vfs.Xattr{xattr("a", "1"), xattr(strings.Repeat("n", xattrNameMax+1), "v")}, nil, vfs.ErrNameTooLong},
				{"names past the count", past, nil, vfs.ErrNoSpace},
				{"values past the bound together", []vfs.Xattr{xattr("a", half), xattr("b", half), xattr("c", "v")}, nil, &vfs.InvalidError{Cause: vfs.TooBig}},
				{"values past the bound together, one name repeated", []vfs.Xattr{xattr("a", half), xattr("A", half), xattr("a", "v")}, nil, &vfs.InvalidError{Cause: vfs.TooBig}},
			} {
				name := how + " " + row.name
				h, err := create(name, vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644), Xattrs: row.xs})
				if !errors.Is(err, row.err) {
					t.Errorf("%s: %v, want %v", name, err, row.err)
					continue
				}
				if row.err == nil {
					holdsXattrs(t, f, h, name, row.want...)
				} else if _, _, err := f.Lookup(t.Context(), f.Call, f.Dir, []byte(name)); !errors.Is(err, vfs.ErrNotFound) {
					t.Errorf("%s left its name: Lookup answered %v, want ErrNotFound", name, err)
				}
			}
		}
	})

	// A call that finds the file writes none of the xattrs it carries, unless
	// it overwrites the file: an open, an unchecked create, and an exclusive
	// create's retry, even once the file's xattrs have changed. An open that
	// overwrites the file applies them over the file's own, and with none
	// leaves those as they are.
	t.Run("AFoundFilesXattrs", func(t *testing.T) {
		f := newFile(t)
		c, id := connected(t, f, vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("finder"), Boot: [8]byte{1}, Recovery: vfs.RecoverStatus})
		exclusive := vfs.CreateArgs{Kind: vfs.CreateRegular, Verifier: &[8]byte{1}, Xattrs: []vfs.Xattr{xattr("tag", "created")}}
		made, err := f.Create(t.Context(), f.Call, f.Dir, []byte("kept"), exclusive)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := f.SetXattr(t.Context(), f.Call, vfs.Target{H: made.Handle}, xattr("tag", "kept"), vfs.XattrReplace); err != nil {
			t.Fatalf("SetXattr: %v", err)
		}
		if r, err := f.Create(t.Context(), f.Call, f.Dir, []byte("kept"), exclusive); err != nil || r.File.ID != made.File.ID {
			t.Errorf("an exclusive create's retry answered file %v, %v; want %v", r.File.ID, err, made.File.ID)
		}
		holdsXattrs(t, f, made.Handle, "an exclusive create's retry", "tag=kept")

		sent := vfs.CreateArgs{Kind: vfs.CreateRegular, Xattrs: []vfs.Xattr{xattr("TAG", "sent"), xattr("new", "sent")}}
		unchecked := sent
		unchecked.Unchecked = true
		if _, err := f.Create(t.Context(), f.Call, f.Dir, []byte("kept"), unchecked); err != nil {
			t.Errorf("an unchecked create: %v", err)
		}
		holdsXattrs(t, f, made.Handle, "an unchecked create", "tag=kept")
		for _, row := range []struct {
			name string
			d    vfs.Disposition
			xs   []vfs.Xattr
			want []string
		}{
			{"OpenExisting", vfs.OpenExisting, sent.Xattrs, []string{"tag=kept"}},
			{"OpenOrCreate", vfs.OpenOrCreate, sent.Xattrs, []string{"tag=kept"}},
			{"Overwrite with none", vfs.Overwrite, nil, []string{"tag=kept"}},
			{"OverwriteOrCreate with none", vfs.OverwriteOrCreate, nil, []string{"tag=kept"}},
			{"Supersede with none", vfs.Supersede, nil, []string{"tag=kept"}},
			{"Overwrite", vfs.Overwrite, sent.Xattrs, []string{"new=sent", "tag=sent"}},
			{"OverwriteOrCreate", vfs.OverwriteOrCreate, []vfs.Xattr{xattr("NEW", "")}, []string{"tag=sent"}},
			{"Supersede", vfs.Supersede, []vfs.Xattr{xattr("tag", "last"), xattr("more", "m")}, []string{"more=m", "tag=last"}},
		} {
			create := sent
			create.Xattrs = row.xs
			if _, err := f.Open(t.Context(), c, vfs.OpenRequest{
				Dir: f.Dir, Name: []byte("kept"), Disposition: row.d, Create: create, Access: vfs.WriteData,
				Owner: vfs.LockOwner{Client: id, Name: []byte(row.name)},
			}); err != nil {
				t.Errorf("an open, %s: %v", row.name, err)
			}
			holdsXattrs(t, f, made.Handle, "an open, "+row.name, row.want...)
		}
	})
}

// A file's xattr bounds: a value's bytes, which a list's values share, a
// name's bytes, and how many a file holds.
const (
	xattrValueMax = 64 << 10
	xattrNameMax  = 255
	xattrsPerFile = 1024
)

// xattr is one xattr of a list; an empty value removes.
func xattr(name, value string) vfs.Xattr { return vfs.Xattr{Name: []byte(name), Value: []byte(value)} }

// holdsXattrs checks that h's xattrs, as name=value, are want.
func holdsXattrs(t *testing.T, f File, h vfs.Handle, after string, want ...string) {
	t.Helper()
	xs, err := f.Xattrs(t.Context(), f.Call, h)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range xs {
		got = append(got, string(x.Name)+"="+string(x.Value))
	}
	if !slices.Equal(got, want) {
		t.Errorf("after %s the file holds %q, want %q", after, got, want)
	}
}
