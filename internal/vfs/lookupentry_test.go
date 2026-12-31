package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// allFields is every combination of the fields a listing may ask for.
var allFields = []vfs.EntryFields{0, vfs.EntryHandle, vfs.EntryFile, vfs.EntryHandle | vfs.EntryFile}

// LookupEntry of a name answers the one entry a full ReadDir lists for it, to
// its spelling, cursor, handle and attributes, the bytes a file holds staged
// among them, and ErrNotFound where ReadDir lists none: over names SMB
// clients trouble with, each asked in several spellings, on shares of either
// case rule and either name rule, by a client that spells reserved names and
// by one that does not.
func TestLookupEntryAnswersWhatReadDirLists(t *testing.T) {
	troubled := []string{
		"README", "readme.txt", "File Name.TXT", "LONGFI~1.TXT", ".hidden", "two..dots", "...", // short names and dots
		"dir.", "trailing ", " leading", "a. .", // Windows drops these ends
		"a:b", "a?b", "a*b", `a\b`, `a"b`, "a<b>c", "a|b", "tab\there", // reserved characters
		"a\uf022b", "end\uf029", // their private-use spellings
		"CON", "con.txt", "COM1", "nul", "LPT\u00b9", // devices
		"stra\u00dfe", "\u00c5ngstr\u00f6m", "A\u030angstrom", "\u0130stanbul", "\u0131", "\u017f", "\u212aelvin", "\u03c2", // folds that differ by table
		"\U0001f600", "\U00010428", "\u65e5\u672c\u8a9e", // surrogate pairs and no case
		"not\xffutf-8", strings.Repeat("x", 255), strings.Repeat("\u65e5", 85), // the longest names
	}
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	for i, c := range []struct {
		fold  entity.FoldRule
		names entity.NameRule
	}{
		{entity.FoldIdentity, entity.NamesPOSIX},
		{entity.FoldIdentity, entity.NamesWindows},
		{entity.FoldUpcase, entity.NamesPOSIX},
		{entity.FoldUpcase, entity.NamesWindows},
	} {
		t.Run(fmt.Sprintf("%v/%v", c.fold, c.names), func(t *testing.T) {
			name := fmt.Sprintf("s%d", i)
			_, root := s.mountShare(t, entity.Share{Name: name, Path: "/" + name, Fold: c.fold, Names: c.names}, entity.ExportPolicy{})
			made := 0
			for _, name := range troubled {
				r, err := s.Create(ctx, admin, root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular})
				if errors.Is(err, vfs.ErrInvalid) || errors.Is(err, vfs.ErrExist) {
					continue // the share's rules refuse the name, or fold it onto another
				}
				s.must(t, err)
				made++
				_, err = s.Write(ctx, admin, vfs.Anonymous(r.Handle), 0, []byte(name), vfs.Unstable)
				s.must(t, err)
			}
			for who, call := range map[string]vfs.Call{"NFS": admin, "SMB": smbCall(admin)} {
				for _, want := range allFields {
					page, err := s.ReadDir(ctx, call, root, 0, 0, want)
					s.must(t, err)
					if len(page.Entries) != made {
						t.Fatalf("ReadDir lists %d entries, want the %d made", len(page.Entries), made)
					}
					listed := func(name []byte) *vfs.DirEntry {
						spelled := (&admitted{share: entity.Share{Names: c.names}}).spelled(call, name)
						for i, e := range page.Entries {
							if bytes.Equal(c.fold.Fold(e.Name), c.fold.Fold(spelled)) {
								return &page.Entries[i]
							}
						}
						return nil
					}
					check := func(name []byte, e *vfs.DirEntry) {
						t.Helper()
						got, err := s.LookupEntry(ctx, call, root, name, want)
						if e == nil {
							if !errors.Is(err, vfs.ErrNotFound) {
								t.Errorf("%s LookupEntry(%q, %v) = %+v, %v; want ErrNotFound", who, name, want, got, err)
							}
						} else if err != nil || !reflect.DeepEqual(got, *e) {
							t.Errorf("%s LookupEntry(%q, %v) = %+v, %v; want ReadDir's %+v", who, name, want, got, err, *e)
						}
					}
					for i := range page.Entries {
						check(page.Entries[i].Name, &page.Entries[i])
					}
					for _, name := range append(troubled, "missing", ".", "..", "", "a/b", "nul\x00", strings.Repeat("x", 256)) {
						for _, asked := range [][]byte{[]byte(name), bytes.ToUpper([]byte(name)), bytes.ToLower([]byte(name))} {
							check(asked, listed(asked))
						}
					}
				}
			}
		})
	}
}

// An entry LookupEntry answers for a file holding a write not committed yet
// carries the size and version that write staged, as GetAttr does.
func TestLookupEntryAnswersAStagedWrite(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	h := n.create(t, n.admin, n.fs.Root, "f", vfs.CreateRegular).Handle
	staged := []byte("staged")
	_, err := n.Write(ctx, n.admin, vfs.Anonymous(h), 0, staged, vfs.Unstable)
	n.must(t, err)
	want, err := n.GetAttr(ctx, n.admin, h)
	n.must(t, err)
	e, err := n.LookupEntry(ctx, n.admin, n.fs.Root, []byte("f"), vfs.EntryFile)
	n.must(t, err)
	if e.File == nil || e.File.Size != int64(len(staged)) || e.File.Version != want.Version {
		t.Errorf("LookupEntry's File = %+v, want size %d at GetAttr's version %v", e.File, len(staged), want.Version)
	}
}

// LookupEntry needs the listing's right on the directory, not Lookup's: a
// caller with traverse alone is refused, and one with list alone gets the
// name, type and number alone, as ReadDir answers each.
func TestLookupEntryIsAuthorisedAsAListing(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	bob := proven(n.user(t, "bob", "", n.share, entity.AccessReadWrite).Principal, inLab)
	dir := func(name string, mode uint32) vfs.Handle {
		d, err := n.Create(ctx, n.admin, n.fs.Root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(mode)})
		n.must(t, err)
		n.create(t, n.admin, d.Handle, "f", vfs.CreateRegular)
		return d.Handle
	}
	search, list := dir("search", 0o711), dir("list", 0o744)
	if _, _, err := n.Lookup(ctx, bob, search, []byte("f")); err != nil {
		t.Fatalf("bob's Lookup in the 0711 directory: %v", err)
	}
	for _, name := range []string{"f", "missing", "."} {
		if e, err := n.LookupEntry(ctx, bob, search, []byte(name), 0); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("bob's LookupEntry(%q) in the 0711 directory = %+v, %v; want ErrAccess", name, e, err)
		}
	}
	for _, want := range allFields {
		p, err := n.ReadDir(ctx, bob, list, 0, 0, want)
		n.must(t, err)
		e, err := n.LookupEntry(ctx, bob, list, []byte("f"), want)
		n.must(t, err)
		if e.Handle != nil || e.File != nil || !reflect.DeepEqual(e, p.Entries[0]) {
			t.Errorf("bob's LookupEntry asking %v in the 0744 directory = %+v, want ReadDir's %+v, the name, type and number alone", want, e, p.Entries[0])
		}
	}
	out := proven(n.fs.Admin.Principal, outside)
	id, root := n.mountShare(t, entity.Share{Name: "lab", Path: "/lab"}, entity.ExportPolicy{
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}})
	if _, err := n.LookupEntry(ctx, out, root, []byte("f"), 0); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("LookupEntry on share %v from outside its client rule: %v, want ErrAccess", id, err)
	}
}

// In a pseudo directory LookupEntry answers what ReadDir lists there, a
// paused share's mount included, and ErrNotFound for a child ReadDir leaves
// out, though Lookup reaches it, and for ".." and a name of no child.
func TestLookupEntryInThePseudoFilesystem(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.mountShare(t, entity.Share{Name: "secret", Path: "/vault/secret"}, entity.ExportPolicy{
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}})
	admin, out := proven(s.fs.Admin.Principal, inLab), proven(s.fs.Admin.Principal, outside)
	eve := proven(s.user(t, "eve", "", s.share, entity.AccessNone).Principal, outside)
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	check := func(state string) {
		t.Helper()
		for _, c := range []struct {
			who    string
			call   vfs.Call
			listed int
		}{{"admin inside", admin, 2}, {"admin outside", out, 1}, {"eve outside", eve, 0}} {
			for _, want := range allFields {
				p, err := s.ReadDir(ctx, c.call, root, 0, 0, want)
				s.must(t, err)
				if len(p.Entries) != c.listed {
					t.Fatalf("%s, %s: ReadDir lists %+v, want %d entries", state, c.who, p.Entries, c.listed)
				}
				listed := map[string]vfs.DirEntry{}
				for _, e := range p.Entries {
					listed[string(e.Name)] = e
				}
				for _, name := range []string{"data", "vault", "DATA", "missing", ".", "..", "", strings.Repeat("x", 256)} {
					got, err := s.LookupEntry(ctx, c.call, root, []byte(name), want)
					if e, ok := listed[name]; ok {
						if err != nil || !reflect.DeepEqual(got, e) {
							t.Errorf("%s, %s: LookupEntry(%q, %v) = %+v, %v; want ReadDir's %+v", state, c.who, name, want, got, err, e)
						}
					} else if !errors.Is(err, vfs.ErrNotFound) {
						t.Errorf("%s, %s: LookupEntry(%q, %v) = %+v, %v; want ErrNotFound", state, c.who, name, want, got, err)
					}
				}
			}
		}
	}
	check("enabled")
	s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareEnabled, entity.ShareQuiesced))
	check("paused")
}
