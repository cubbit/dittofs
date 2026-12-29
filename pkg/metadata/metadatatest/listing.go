package metadatatest

import (
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

func names(t *testing.T, seq func(func(metadata.Listed, error) bool)) ([]string, []uint64) {
	t.Helper()
	var ns []string
	var cs []uint64
	for l, err := range seq {
		must(t, err)
		ns = append(ns, string(l.Entry.Name))
		cs = append(cs, l.Cookie)
	}
	return ns, cs
}

func testEntries(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	ns := f.s.Namespace()
	const n = 600 // more than two pages
	made := map[string]entity.FileID{}
	numbers := map[string]uint64{}
	var first entity.Handle
	for i := range n {
		name := fmt.Sprintf("File-%03d", i)
		h, file := f.create(f.admin, f.root, name, regular(0o644))
		made[name], numbers[name] = file.ID, file.Number
		if i == 0 {
			first = h
		}
	}
	got, cookies := names(t, ns.Entries(ctx, f.admin, f.root, 0))
	if len(got) != n {
		t.Fatalf("%d entries, want %d", len(got), n)
	}
	seen := map[string]bool{}
	for i, name := range got {
		if seen[name] || made[name] == (entity.FileID{}) {
			t.Fatalf("%q repeated or unknown", name)
		}
		seen[name] = true
		c := cookies[i]
		if c < 3 || c>>63 != 0 || (i > 0 && c < cookies[i-1]) {
			t.Fatalf("cookie %#x at %d", c, i)
		}
	}
	// Names come back as given, not folded.
	if !seen["File-000"] {
		t.Error("name not returned as given")
	}
	// Resuming after any cookie returns exactly the entries after it.
	rest, _ := names(t, ns.Entries(ctx, f.admin, f.root, cookies[299]))
	if len(rest) != n-300 || rest[0] != got[300] {
		t.Fatalf("resume: %d entries starting %q", len(rest), rest[0])
	}
	// No entry follows a cookie above every digest, the largest one included.
	for _, after := range []uint64{1 << 63, math.MaxUint64} {
		if rest, _ := names(t, ns.Entries(ctx, f.admin, f.root, after)); len(rest) != 0 {
			t.Fatalf("after %#x: %d entries, want none", after, len(rest))
		}
	}
	// EntriesPlus carries each child's record.
	for l, err := range ns.EntriesPlus(ctx, f.admin, f.root, cookies[n-3]) {
		must(t, err)
		if l.File.ID != l.Entry.Child || l.File.ID != made[string(l.Entry.Name)] {
			t.Errorf("%s: file %v", l.Entry.Name, l.File.ID)
		}
	}
	// Records reads the named records in order, with no access decided, and
	// answers a zero File for one not found.
	gone := entity.NewFileID()
	recs, err := f.s.Files().Records(ctx, f.share.ID, []entity.FileID{made["File-002"], gone, made["File-001"]})
	must(t, err)
	for i, want := range []entity.FileID{made["File-002"], {}, made["File-001"]} {
		if recs[i].ID != want {
			t.Errorf("Records[%d].ID = %v, want %v", i, recs[i].ID, want)
		}
	}
	// Every entry carries its file's Number, written with the entry by each
	// write: a create, a link and a rename.
	must(t, ns.Link(ctx, f.admin, f.root, []byte("linked"), first))
	_, err = ns.Rename(ctx, f.admin, f.root, []byte("File-001"), f.root, []byte("moved"), nil)
	must(t, err)
	numbers["linked"], numbers["moved"] = numbers["File-000"], numbers["File-001"]
	for l, err := range ns.Entries(ctx, f.admin, f.root, 0) {
		must(t, err)
		if want := numbers[string(l.Entry.Name)]; l.Entry.Number != want || want == 0 {
			t.Errorf("%s: entry number %d, want its file's %d", l.Entry.Name, l.Entry.Number, want)
		}
	}
	// Listing needs the read right on the directory.
	priv, _ := f.create(f.admin, f.root, "private", directory(0o700))
	stranger := f.member("stranger", entity.Principal{})
	for _, err := range ns.Entries(ctx, stranger, priv, 0) {
		if !isDenied(err) {
			t.Errorf("listing a 0700 directory: %v", err)
		}
	}
}

// LookupEntry answers the entry EntriesPlus yields for a name, whichever case
// it is asked in on a case-insensitive share and only its own on a
// case-sensitive one, reading no other entry; every name the listing does not
// yield is not found, and the right it needs is the listing's.
func testLookupEntry(t *testing.T, kvo Opener) {
	for _, c := range []struct {
		name  string
		fold  entity.FoldRule
		other bool // a name in another case finds the entry
	}{{"sensitive", entity.FoldIdentity, false}, {"insensitive", entity.FoldUpcase, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFS(t, kvo, c.fold)
			ns := f.s.Namespace()
			otherCase := map[string]string{"README": "ReadMe", "stra\u00dfe": "STRA\u00dfE", "\u00c5ngstr\u00f6m": "\u00e5NGSTR\u00d6M", "\u0394elta": "\u03b4elta"}
			for name := range otherCase {
				f.create(f.admin, f.root, name, regular(0o644))
			}
			for l, err := range ns.EntriesPlus(ctx, f.admin, f.root, 0) {
				must(t, err)
				stored := string(l.Entry.Name)
				f.c.Take()
				got, err := ns.LookupEntry(ctx, f.admin, f.root, l.Entry.Name)
				if err != nil || !reflect.DeepEqual(got, l) {
					t.Errorf("LookupEntry(%q) = %+v, %v; want the listing's %+v", stored, got, err, l)
				}
				// The directory, the share grant, the entry and the file.
				if n := f.c.Take(); n.Gets != 4 || n.Scanned != 0 {
					t.Errorf("LookupEntry(%q) read %+v, want 4 gets and no scan", stored, n)
				}
				got, err = ns.LookupEntry(ctx, f.admin, f.root, []byte(otherCase[stored]))
				if c.other && (err != nil || !reflect.DeepEqual(got, l)) {
					t.Errorf("LookupEntry(%q) = %+v, %v; want the listing's %+v", otherCase[stored], got, err, l)
				}
				if !c.other && !merrs.IsNotFoundError(err) {
					t.Errorf("LookupEntry(%q) on a case-sensitive share: %v, want not found", otherCase[stored], err)
				}
			}
			for _, name := range []string{"missing", ".", "..", "", "a/b", "CON", "dir.", "\xff", strings.Repeat("x", 256)} {
				if _, err := ns.LookupEntry(ctx, f.admin, f.root, []byte(name)); !merrs.IsNotFoundError(err) {
					t.Errorf("LookupEntry(%q): %v, want not found", name, err)
				}
			}
			bob := f.member("bob", entity.Principal{})
			search, _ := f.create(f.admin, f.root, "search", directory(0o711))
			list, _ := f.create(f.admin, f.root, "list", directory(0o744))
			file, _ := f.create(f.admin, search, "f", regular(0o644))
			f.create(f.admin, list, "f", regular(0o644))
			if _, err := ns.LookupEntry(ctx, bob, search, []byte("f")); !isDenied(err) {
				t.Errorf("LookupEntry with traverse and no list right: %v, want denied", err)
			}
			if _, err := ns.LookupEntry(ctx, bob, list, []byte("f")); err != nil {
				t.Errorf("LookupEntry with the list right and no traverse: %v", err)
			}
			if _, err := ns.LookupEntry(ctx, f.admin, file, []byte("f")); !isCode(err, merrs.ErrNotDirectory) {
				t.Errorf("LookupEntry in a regular file: %v, want not a directory", err)
			}
		})
	}
}

// Each listing that hides the unreadable yields exactly what the plain one
// does, less the entries of files the caller cannot read: the File too, in
// EntriesPlus and LookupEntry and in Entries none.
func testHidingUnreadable(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	hiding := ns.HidingUnreadable()
	bob := f.member("bob", entity.Principal{})
	hidden := map[string]bool{"secret": true, "vault": true}
	f.create(f.admin, f.root, "open", regular(0o644))
	f.create(f.admin, f.root, "public", directory(0o755))
	f.create(f.admin, f.root, "secret", regular(0o600))
	f.create(f.admin, f.root, "vault", directory(0o700))
	listed := func(seq iter.Seq2[metadata.Listed, error]) (ls []metadata.Listed) {
		t.Helper()
		for l, err := range seq {
			must(t, err)
			ls = append(ls, l)
		}
		return ls
	}
	readable := func(ls []metadata.Listed) []metadata.Listed {
		return slices.DeleteFunc(ls, func(l metadata.Listed) bool { return hidden[string(l.Entry.Name)] })
	}
	if got, want := listed(hiding.Entries(ctx, bob, f.root, 0)), readable(listed(ns.Entries(ctx, bob, f.root, 0))); !reflect.DeepEqual(got, want) {
		t.Errorf("Entries hiding the unreadable = %+v, want %+v", got, want)
	}
	plus := listed(ns.EntriesPlus(ctx, bob, f.root, 0))
	for _, l := range plus {
		got, err := hiding.LookupEntry(ctx, bob, f.root, l.Entry.Name)
		if hidden[string(l.Entry.Name)] {
			if !merrs.IsNotFoundError(err) {
				t.Errorf("LookupEntry(%q) hiding the unreadable: %v, want not found", l.Entry.Name, err)
			}
		} else if err != nil || !reflect.DeepEqual(got, l) {
			t.Errorf("LookupEntry(%q) hiding the unreadable = %+v, %v; want %+v", l.Entry.Name, got, err, l)
		}
	}
	if got, want := listed(hiding.EntriesPlus(ctx, bob, f.root, 0)), readable(plus); !reflect.DeepEqual(got, want) {
		t.Errorf("EntriesPlus hiding the unreadable = %+v, want %+v", got, want)
	}
}
