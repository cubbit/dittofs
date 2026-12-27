package suite

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

func accessBasedEnumeration(t *testing.T, newListing func(t *testing.T) Listing) {
	// ReadDir and LookupEntry name only the entries the caller can read
	// something of, whatever the page and the fields asked, and a listing under
	// NFS's profile, which states ListsEveryEntry, names every one.
	t.Run("ListsWhatTheCallerCanRead", func(t *testing.T) {
		l := newListing(t)
		all := slices.Concat(l.Shown, l.Hidden)
		nfs := l.Call
		nfs.Caps = vfs.NFSv3Caps

		for _, c := range []struct {
			who  string
			call vfs.Call
			want []string
		}{{"SMB", l.Call, l.Shown}, {"NFS", nfs, all}} {
			for _, fields := range []vfs.EntryFields{0, vfs.EntryHandle, vfs.EntryFile, vfs.EntryHandle | vfs.EntryFile} {
				listed := map[string]vfs.DirEntry{}

				// Pages of one entry put every hidden one at a page's edge.
				for _, size := range []int{1, 2, 0} {
					entries := readAll(t, l, c.call, size, fields)
					if got := entryNames(entries); !slices.Equal(got, sorted(c.want)) {
						t.Errorf("%s ReadDir by pages of %d, fields %v: %q, want %q", c.who, size, fields, got, sorted(c.want))
					}

					for _, e := range entries {
						listed[string(e.Name)] = e
					}
				}

				for _, name := range all {
					got, err := l.LookupEntry(t.Context(), c.call, l.Dir, []byte(name), fields)
					if !slices.Contains(c.want, name) {
						if !errors.Is(err, vfs.ErrNotFound) {
							t.Errorf("%s LookupEntry(%q) of a hidden name: %+v, %v; want ErrNotFound", c.who, name, got, err)
						}
					} else if err != nil || !reflect.DeepEqual(got, listed[name]) {
						t.Errorf("%s LookupEntry(%q), fields %v: %+v, %v; want ReadDir's %+v", c.who, name, fields, got, err, listed[name])
					}
				}
			}
		}
	})
}

// readAll is every entry of l's directory, read by pages of size entries.
func readAll(t *testing.T, l Listing, c vfs.Call, size int, fields vfs.EntryFields) []vfs.DirEntry {
	t.Helper()

	var (
		out  []vfs.DirEntry
		from vfs.Cursor
	)

	// Each page adds an entry or ends the listing, so a listing that makes no
	// progress ends here rather than never.
	for range len(l.Shown) + len(l.Hidden) + 1 {
		p, err := l.ReadDir(t.Context(), c, l.Dir, from, size, fields)
		if err != nil {
			t.Fatalf("ReadDir after %#x: %v", from, err)
		}

		out = append(out, p.Entries...)

		if p.EOF {
			return out
		}

		from = p.Next
	}

	t.Fatalf("ReadDir by pages of %d reaches no end: %q so far", size, entryNames(out))

	return nil
}

func entryNames(entries []vfs.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, string(e.Name))
	}

	return sorted(names)
}

func sorted(names []string) []string { return slices.Sorted(slices.Values(names)) }
