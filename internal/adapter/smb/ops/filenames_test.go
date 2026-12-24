package ops

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// A colon NFS gives in a name on a windows share is stored in its private-use
// spelling, which SMB shows as it is stored, with no mapping of its own on
// top, and the shown name finds the file.
func TestSMBShowsTheSpellingAWindowsShareStores(t *testing.T) {
	s := memory.NewCaseInsensitive(t) // the windows name rule goes with its fold
	nfs, smb := s.Admin(), s.Admin()
	smb.Caps = vfs.SMBCaps
	root := s.Store.Root
	made, err := s.Create(t.Context(), nfs, root, []byte("a:b"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.ReadDir(t.Context(), smb, root, 0, 10, vfs.EntryHandle)
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("the listing holds %d entries, %v; want the one created", len(page.Entries), err)
	}
	const want = "a\uf022b"
	shown, ok := translate.NameToSMB(page.Entries[0].Name, vfs.NamesWindows)
	if !ok || shown != want {
		t.Fatalf("a:b is shown as %q, %v; want %q", shown, ok, want)
	}
	name, err := translate.NameFromSMB(shown, vfs.NamesWindows, 255)
	if err != nil {
		t.Fatal(err)
	}
	if h, _, err := s.Lookup(t.Context(), smb, root, name); err != nil || !bytes.Equal(h, made.Handle) {
		t.Errorf("a lookup of the name shown, %q: %v, want the file created", name, err)
	}
}
