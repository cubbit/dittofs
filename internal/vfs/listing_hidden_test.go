package vfs

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// flagSMB replaces the SMB flags of the share's export policy.
func (s *shares) flagSMB(t *testing.T, flags entity.SMBShareFlags) {
	t.Helper()
	p, err := s.cp.ExportPolicy(t.Context(), s.share)
	s.must(t, err)
	expect := p.Version
	p.SMB = flags
	s.must(t, errOf(s.cp.PutExportPolicy(t.Context(), p, expect)))
}

// A filtered listing of a directory longer than two of the store's batches,
// hidden runs opening it, closing it and filling the batch between, yields
// each entry left once, in the unfiltered order, whatever the page and
// wherever it resumes, a hidden entry's cursor included. A page is short only
// at the end, and the one holding the last entry shown says it is the end.
func TestAFilteredListingPages(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	bob := smbCall(proven(n.user(t, "bob", "", n.share, entity.AccessReadWrite).Principal, inLab))
	n.flagSMB(t, entity.SMBAccessBasedEnumeration)
	const files = 600 // the store reads 256 at a time
	for i := range files {
		n.fs.Create(t, n.fs.Admin, n.fs.Root, fmt.Sprintf("f%03d", i), metadata.Regular(0o644))
	}
	all, err := n.ReadDir(ctx, n.admin, n.fs.Root, 0, 0, vfs.EntryHandle)
	n.must(t, err)
	if len(all.Entries) != files {
		t.Fatalf("the directory lists %d entries, want %d", len(all.Entries), files)
	}
	shown := func(i int) bool { return i >= 3 && i < 200 && i%5 != 0 || i >= 520 && i < files-4 }
	for i, e := range all.Entries {
		if !shown(i) {
			n.must(t, errOf(n.fs.Store.Files().SetAttrs(ctx, n.fs.Admin, e.Handle, entity.Attrs{}.WithMode(0o600), nil, nil, nil)))
		}
	}
	after := func(from int) []string { // the names shown past the first from entries
		var out []string
		for i := from; i < files; i++ {
			if shown(i) {
				out = append(out, string(all.Entries[i].Name))
			}
		}
		return out
	}
	for _, size := range []int{1, 7, 256, files} {
		var got []string
		var from vfs.Cursor
		for want := after(0); ; {
			p, err := n.ReadDir(ctx, bob, n.fs.Root, from, size, 0)
			n.must(t, err)
			for _, e := range p.Entries {
				got = append(got, string(e.Name))
			}
			if end := len(got) >= len(want); p.EOF != end || !end && len(p.Entries) != size {
				t.Fatalf("pages of %d: %d entries and EOF %v with %d of %d read; want full pages and EOF with the last entry", size, len(p.Entries), p.EOF, len(got), len(want))
			}
			if p.EOF {
				if !slices.Equal(got, want) {
					t.Errorf("pages of %d list %q, want %q", size, got, want)
				}
				break
			}
			from = p.Next
		}
	}
	for i, e := range all.Entries {
		p, err := n.ReadDir(ctx, bob, n.fs.Root, e.Cursor, 2, 0)
		n.must(t, err)
		var got []string
		for _, e := range p.Entries {
			got = append(got, string(e.Name))
		}
		rest := after(i + 1)
		if want := rest[:min(2, len(rest))]; !slices.Equal(got, want) || p.EOF != (len(rest) <= 2) {
			t.Errorf("after entry %d, shown %v: %q, EOF %v; want %q, EOF %v", i, shown(i), got, p.EOF, want, len(rest) <= 2)
		}
	}
}

// A name the filter hides is answered as one the directory does not hold: the
// same error, to its text, and the same access events, which record the
// decision to list and nothing of the entry.
func TestAHiddenNameIsAnsweredAsAMissingOne(t *testing.T) {
	rec := &recorder{}
	n := namesOver(t, newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditAll }))
	ctx := t.Context()
	bob := smbCall(proven(n.user(t, "bob", "", n.share, entity.AccessReadWrite).Principal, inLab))
	n.flagSMB(t, entity.SMBAccessBasedEnumeration)
	ask := func() (string, []vfs.AccessEvent) {
		t.Helper()
		rec.mu.Lock()
		rec.got = nil
		rec.mu.Unlock()
		_, err := n.LookupEntry(ctx, bob, n.fs.Root, []byte("secret"), vfs.EntryHandle|vfs.EntryFile)
		if !errors.Is(err, vfs.ErrNotFound) {
			t.Fatalf("LookupEntry: %v, want ErrNotFound", err)
		}
		n.must(t, errOf(n.ReadDir(ctx, bob, n.fs.Root, 0, 0, vfs.EntryFile)))
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for i := range rec.got {
			rec.got[i].Time = time.Time{}
		}
		return err.Error(), rec.got
	}
	missing, missingEvents := ask()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "secret", metadata.Regular(0o600))
	hidden, hiddenEvents := ask()
	if hidden != missing {
		t.Errorf("a hidden name is refused %q, a missing one %q; want the same", hidden, missing)
	}
	if len(missingEvents) == 0 || !reflect.DeepEqual(hiddenEvents, missingEvents) {
		t.Errorf("listings beside a hidden name emit %+v, beside none %+v; want the same, not none", hiddenEvents, missingEvents)
	}
}

// Only a listing the filter applies to pays for it: on a share without the
// flag, for a call stating ListsEveryEntry and for a caller whose privilege
// counts, a listing names every entry and reads what it reads with no filter.
func TestOnlyAFilteredListingReadsItsEntries(t *testing.T) {
	db := &kv.Counting{}
	s := startShares(t, newFixtureOver(t, Deps{}, metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db.KV = memKV(tb); return db })), nil)
	ctx := t.Context()
	bob := proven(s.user(t, "bob", "", s.share, entity.AccessReadWrite).Principal, inLab)
	admin := proven(s.fs.Admin.Principal, inLab)
	admin.Caps = vfs.PrivilegeOnEveryCall
	const files = 20
	for i := range files {
		s.fs.Create(t, s.fs.Admin, s.fs.Root, fmt.Sprintf("f%d", i), metadata.Regular(0o600))
	}
	list := func(c vfs.Call) (reads kv.Counts, listed int) {
		t.Helper()
		s.must(t, errOf(s.ReadDir(ctx, c, s.fs.Root, 0, 0, 0))) // the caller and the share are cached from here on
		db.Take()
		p, err := s.ReadDir(ctx, c, s.fs.Root, 0, 0, 0)
		s.must(t, err)
		if _, err := s.LookupEntry(ctx, c, s.fs.Root, []byte("f0"), 0); (err == nil) != (len(p.Entries) > 0) {
			t.Errorf("LookupEntry: %v, beside %d entries listed", err, len(p.Entries))
		}
		return db.Take(), len(p.Entries)
	}
	plain, _ := list(smbCall(bob))
	plainAdmin, _ := list(admin)
	s.flagSMB(t, entity.SMBAccessBasedEnumeration)
	for _, c := range []struct {
		who    string
		call   vfs.Call
		want   kv.Counts
		listed int
	}{
		{"a call stating ListsEveryEntry", bob, plain, files},
		{"a privileged caller", admin, plainAdmin, files},
	} {
		if got, listed := list(c.call); got != c.want || listed != c.listed {
			t.Errorf("%s on a filtered share: %d entries reading %+v; want %d reading %+v, as on an unfiltered one", c.who, listed, got, c.listed, c.want)
		}
	}
	filtered := plain
	filtered.Gets += 2*files + 1 // each entry's file and ACL, and the one name's ACL
	if got, listed := list(smbCall(bob)); got != filtered || listed != 0 {
		t.Errorf("a filtered listing: %d entries reading %+v, want none reading %+v", listed, got, filtered)
	}
}
