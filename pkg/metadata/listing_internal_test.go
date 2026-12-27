package metadata

import (
	"context"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// A page never ends inside a collision chain: with pages of two, a chain of
// three digests comes back whole, and the next page starts after it.
func TestPageKeepsCollisionChains(t *testing.T) {
	old := entriesPage
	entriesPage = 2
	defer func() { entriesPage = old }()

	s := openStore(t)
	share := newShare(t, s)
	var root entity.FileID
	for sh, err := range s.ControlPlane().Shares(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		root = sh.Root
	}
	entry := func(digest uint64, name string) [][]byte {
		e := entity.Entry{Parent: root, Name: []byte(name), Child: entity.NewFileID(), Type: entity.Regular}
		return [][]byte{entryKey(share, root, digest, []byte(name)), encodeEntry(e)}
	}
	var kvs [][]byte
	for _, e := range [][][]byte{entry(5, "a"), entry(9, "b"), entry(9, "c"), entry(9, "d"), entry(12, "e")} {
		kvs = append(kvs, e...)
	}
	rows(t, s, kvs...)

	admin := entity.Identity{Principal: entity.NewUser(), Privileged: true}
	rows(t, s, grantRow(share, admin.Principal, entity.AccessAdmin)...)
	h := entity.NewHandle(share, root)
	var pages [][]string
	after := uint64(0)
	for {
		var page []Listed
		if err := s.kv.View(context.Background(), func(r kv.Reader) (err error) {
			page, err = listPage(r, admin, h, after, false, false)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var ns []string
		for _, l := range page {
			ns = append(ns, string(l.Entry.Name))
		}
		pages = append(pages, ns)
		if len(page) < entriesPage {
			break
		}
		after = page[len(page)-1].Cookie
	}
	want := [][]string{{"a", "b", "c", "d"}, {"e"}}
	if len(pages) != len(want) || len(pages[0]) != 4 || pages[1][0] != "e" {
		t.Fatalf("pages %v, want %v", pages, want)
	}
}

// A listing that hides the unreadable yields every shown entry once, from the
// start and after any cookie, whichever entries are hidden: with pages of two
// and chains across their edges, a chain hidden whole, in part or not at all,
// first, last or between.
func TestHiddenEntriesInCollisionChains(t *testing.T) {
	old := entriesPage
	entriesPage = 2
	defer func() { entriesPage = old }()

	ctx := context.Background()
	s := openStore(t)
	share := newShare(t, s)
	admin := entity.Identity{Principal: entity.NewUser(), Privileged: true}
	bob := entity.Identity{Principal: entity.NewUser()}
	rows(t, s, slices.Concat(grantRow(share, admin.Principal, entity.AccessAdmin), grantRow(share, bob.Principal, entity.AccessReadWrite))...)
	dir, root, err := s.Files().Root(ctx, admin, share)
	if err != nil {
		t.Fatal(err)
	}
	digests := []uint64{5, 9, 9, 9, 12, 12, 15}
	files := make([]entity.File, len(digests))
	for i, digest := range digests {
		name := []byte{'a' + byte(i)}
		files[i] = entity.File{Share: share, ID: entity.NewFileID(), Type: entity.Regular, Owner: admin.Principal, Nlink: 1}
		rows(t, s, entryKey(share, root.ID, digest, name),
			encodeEntry(entity.Entry{Parent: root.ID, Name: name, Child: files[i].ID, Type: entity.Regular}))
	}
	for hidden := range 1 << len(digests) { // bit i hides entry i
		var modes [][]byte
		for i, f := range files {
			if f.Mode = 0o644; hidden>>i&1 != 0 {
				f.Mode = 0o600
			}
			modes = append(modes, fileKey(share, f.ID), encodeFile(f))
		}
		rows(t, s, modes...)
		for _, after := range []uint64{0, 5, 9, 12, 15} {
			var want, got string
			for i, digest := range digests {
				if digest > after && hidden>>i&1 == 0 {
					want += string(rune('a' + i))
				}
			}
			for l, err := range s.Namespace().HidingUnreadable().Entries(ctx, bob, dir, after) {
				if err != nil {
					t.Fatal(err)
				}
				got += string(l.Entry.Name)
			}
			if got != want {
				t.Errorf("entries hidden %07b (entry a lowest), after %d: listed %q, want %q", hidden, after, got, want)
			}
		}
	}
}
