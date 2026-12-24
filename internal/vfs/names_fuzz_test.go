package vfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity/identitymem"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// fuzzShare is a serving filesystem over one case-sensitive share of the
// name rule given, its shard served, an admin's call, stating NFSv4's
// profile, and the share's root, for a fuzz target to share across its
// inputs.
func fuzzShare(f *testing.F, names entity.NameRule) (*Filesystem, vfs.Call, vfs.Handle) {
	ctx := context.Background()
	db := memKV(f)
	if err := metadata.Init(ctx, db, uuid.New()); err != nil {
		f.Fatal(err)
	}
	st, err := metadata.Open(ctx, db)
	if err != nil {
		f.Fatal(err)
	}
	cp := st.ControlPlane()
	admin := entity.User{Principal: entity.NewUser(), Name: "admin", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "100"}, {Scheme: entity.SchemeSID, Value: "sid-100"}}}
	sh := entity.Share{ID: entity.NewShareID(), Name: "data", Path: "/data", Root: entity.NewFileID(), Fold: entity.FoldIdentity, Names: names}
	for _, err := range []error{
		errOf(cp.PutUser(ctx, admin, 0, entity.Alloc{})), errOf(metadatatest.CreateShare(ctx, cp, sh)),
		errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: admin.Principal, Access: entity.AccessAdmin}, 0)),
	} {
		if err != nil {
			f.Fatal(err)
		}
	}
	clock := sim.NewTestClock(time.Unix(0, 0))
	tab, err := openstate.New(openstate.Deps{Records: st, Clients: st.Clients(), Opens: st.Opens(), Entries: st.Namespace(), Node: entity.NodeID{15: 1}, Clock: clock, Rand: rand.Reader})
	if err != nil {
		f.Fatal(err)
	}
	s, err := New(Deps{Meta: st, Open: tab, Engine: contentOver(clock, st, sh.ID), Identity: identitymem.New(f, st)})
	if err != nil {
		f.Fatal(err)
	}
	for _, err := range []error{tab.Start(ctx, s, s.Admission), s.Start(ctx)} {
		if err != nil {
			f.Fatal(err)
		}
	}
	f.Cleanup(func() { _ = s.Drain(ctx); _ = s.Stop(); tab.Stop() })
	return s, proven(admin.Principal, inLab), entity.NewHandle(sh.ID, sh.Root)
}

// windowsSpelling replaces each character a windows-rule share spells
// anywhere in a name, and windowsTail each one it spells at a name's end.
var (
	windowsSpelling = func() *strings.Replacer {
		pairs := []string{`"`, "\uf020", "*", "\uf021", ":", "\uf022", "<", "\uf023", ">", "\uf024", "?", "\uf025", `\`, "\uf026", "|", "\uf027"}
		for c := rune(0x01); c <= 0x1F; c++ {
			pairs = append(pairs, string(c), string(0xF000+c))
		}
		return strings.NewReplacer(pairs...)
	}()
	windowsTail = strings.NewReplacer(" ", "\uf028", ".", "\uf029")
)

// FuzzNames: an arbitrary name an NFS client gives to Create, Link or Rename
// is refused ErrNameTooLong or ErrInvalid with nothing changed, or accepted
// and then found once by Lookup and once by ReadDir: as given on a posix-rule
// share, and on a windows-rule one, which accepts only UTF-8, in its
// private-use spelling. Each input works in a directory of its own holding
// one file, "seed".
func FuzzNames(f *testing.F) {
	for _, seed := range []string{"a", ".", "..", "", "a/b", "nul\x00", "seed", "Seed", "\xff\xfe", string(bytes.Repeat([]byte("x"), 255)), string(bytes.Repeat([]byte("x"), 256)), "a:b", "a. .", "\xc3:", "CON."} {
		f.Add([]byte(seed))
	}
	posix, posixAdmin, posixRoot := fuzzShare(f, entity.NamesPOSIX)
	windows, windowsAdmin, windowsRoot := fuzzShare(f, entity.NamesWindows)
	f.Fuzz(func(t *testing.T, name []byte) {
		fuzzName(t, posix, posixAdmin, posixRoot, name, string(name))
		base := strings.TrimRight(string(name), " .")
		stored := windowsSpelling.Replace(base) + windowsTail.Replace(string(name[len(base):]))
		if fuzzName(t, windows, windowsAdmin, windowsRoot, name, stored) && !utf8.Valid(name) {
			t.Fatalf("a windows-rule share accepted %q, which is not UTF-8", name)
		}
	})
}

// fuzzDirs numbers the directories the inputs of FuzzNames work in.
var fuzzDirs atomic.Uint64

// fuzzName gives name to each operation of FuzzNames on s and checks that
// what it accepts is listed as stored; it reports whether any accepted it.
func fuzzName(t *testing.T, s *Filesystem, admin vfs.Call, root vfs.Handle, name []byte, stored string) (accepted bool) {
	ctx := context.Background()
	for _, op := range []string{"create", "link", "rename"} {
		d, err := s.Create(ctx, admin, root, fmt.Appendf(nil, "dir%d", fuzzDirs.Add(1)), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(0o755)})
		if err != nil {
			t.Fatal(err)
		}
		seed, err := s.Create(ctx, admin, d.Handle, []byte("seed"), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"seed"}
		var opErr error
		switch op {
		case "create":
			_, opErr = s.Create(ctx, admin, d.Handle, name, vfs.CreateArgs{Kind: vfs.CreateRegular})
		case "link":
			_, opErr = s.Link(ctx, admin, d.Handle, name, seed.Handle)
		case "rename":
			_, opErr = s.Rename(ctx, admin, vfs.Target{H: d.Handle}, []byte("seed"), d.Handle, name, false)
		}
		switch {
		case string(name) == "seed" && op != "rename":
			if !errors.Is(opErr, vfs.ErrExist) {
				t.Fatalf("%s of the name taken: %v", op, opErr)
			}
		case opErr != nil:
			if !errors.Is(opErr, vfs.ErrNameTooLong) && !errors.Is(opErr, vfs.ErrInvalid) {
				t.Fatalf("%s of %q answered %v", op, name, opErr)
			}
		case op == "rename":
			want = []string{stored}
		default:
			want = append(want, stored)
		}
		got, err := listAll(ctx, s, admin, d.Handle)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Fatalf("%s of %q (%v): listed %q, want %q", op, name, opErr, got, want)
		}
		if opErr == nil {
			accepted = true
			for _, given := range []string{string(name), stored} {
				if _, _, err := s.Lookup(ctx, admin, d.Handle, []byte(given)); err != nil {
					t.Fatalf("%s of %q accepted, then Lookup of %q: %v", op, name, given, err)
				}
				if e, err := s.LookupEntry(ctx, admin, d.Handle, []byte(given), 0); err != nil || string(e.Name) != stored {
					t.Fatalf("%s of %q accepted, then LookupEntry of %q: %q, %v; want %q", op, name, given, e.Name, err, stored)
				}
			}
		}
	}
	return accepted
}

// listAll is every name ReadDir lists in dir, a page of two at a time.
func listAll(ctx context.Context, s *Filesystem, c vfs.Call, dir vfs.Handle) ([]string, error) {
	var out []string
	var from vfs.Cursor
	for {
		p, err := s.ReadDir(ctx, c, dir, from, 2, vfs.EntryHandle)
		if err != nil {
			return nil, err
		}
		for _, e := range p.Entries {
			out = append(out, string(e.Name))
		}
		if p.EOF {
			return out, nil
		}
		from = p.Next
	}
}

// FuzzCursors: a ReadDir cursor of any value, one taken from another
// directory included, resumes inside the directory listed: every entry it
// yields is that directory's, none twice, and the entries before it and
// after it together are the directory's, each once.
func FuzzCursors(f *testing.F) {
	s, admin, root := fuzzShare(f, entity.NamesPOSIX)
	ctx := context.Background()
	mk := func(dir vfs.Handle, name string, k vfs.CreateKind) vfs.Handle {
		r, err := s.Create(ctx, admin, dir, []byte(name), vfs.CreateArgs{Kind: k, Attrs: entity.Attrs{}.WithMode(0o755)})
		if err != nil {
			f.Fatal(err)
		}
		return r.Handle
	}
	a, b := mk(root, "a", vfs.CreateDir), mk(root, "b", vfs.CreateDir)
	var all []string
	for i := range 40 {
		name := fmt.Sprintf("entry%02d", i)
		mk(a, name, vfs.CreateRegular)
		mk(b, name+"-b", vfs.CreateRegular)
		all = append(all, name)
	}
	// Seeds: zero, the end, and every cursor either directory hands out.
	f.Add(uint64(0))
	f.Add(^uint64(0))
	for _, dir := range []vfs.Handle{a, b} {
		p, err := s.ReadDir(ctx, admin, dir, 0, 0, 0)
		if err != nil {
			f.Fatal(err)
		}
		for _, e := range p.Entries {
			f.Add(uint64(e.Cursor))
		}
	}
	whole, err := s.ReadDir(ctx, admin, a, 0, 0, 0)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, cur uint64) {
		var after []string
		from := vfs.Cursor(cur)
		for {
			p, err := s.ReadDir(ctx, admin, a, from, 3, 0)
			if err != nil {
				t.Fatalf("ReadDir from %#x: %v", cur, err)
			}
			for _, e := range p.Entries {
				after = append(after, string(e.Name))
			}
			if p.EOF {
				break
			}
			from = p.Next
		}
		var before []string
		for _, e := range whole.Entries {
			if uint64(e.Cursor) <= cur {
				before = append(before, string(e.Name))
			}
		}
		got := slices.Sorted(slices.Values(append(before, after...)))
		if !slices.Equal(got, all) {
			t.Fatalf("from %#x: the entries before it and those listed after it are %q, want each of a's once", cur, got)
		}
	})
}
