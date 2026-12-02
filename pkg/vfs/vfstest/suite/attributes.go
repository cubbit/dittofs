package suite

import (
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
}
