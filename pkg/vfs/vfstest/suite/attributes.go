package suite

import (
	"errors"
	"slices"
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
			xs, err := f.Xattrs(t.Context(), f.Call, f.H)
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
}
