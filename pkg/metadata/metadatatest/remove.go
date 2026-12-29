package metadatatest

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

func isNotEmpty(err error) bool {
	var se *merrs.StoreError
	return errors.As(err, &se) && se.Code == merrs.ErrNotEmpty
}

func pending(t *testing.T, f *fs) []entity.FileID {
	t.Helper()
	var ids []entity.FileID
	root, err := f.s.Files().Get(ctx, f.admin, f.root)
	must(t, err)
	for id, err := range f.s.Namespace().PendingReleases(ctx, f.share.ID, root.Shard) {
		must(t, err)
		ids = append(ids, id)
	}
	return ids
}

func testUnlinkAndLink(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	h, file := f.create(f.admin, f.root, "a", regular(0o644))
	must(t, ns.Link(ctx, f.admin, f.root, []byte("b"), h))
	if got, _ := files.Get(ctx, f.admin, h); got.Nlink != 2 {
		t.Fatalf("Nlink after link = %d", got.Nlink)
	}
	if o, err := ns.Unlink(ctx, f.admin, f.root, []byte("a"), nil); err != nil || o.File != (entity.FileID{}) {
		t.Fatalf("unlink of one of two names: %v, %v", o, err)
	}
	if len(pending(t, f)) != 0 {
		t.Error("a file with a name left has a pending release")
	}
	o, err := ns.Unlink(ctx, f.admin, f.root, []byte("b"), nil)
	if err != nil || o.File != file.ID {
		t.Fatalf("unlink of the last name: %v, %v", o, err)
	}
	if got := pending(t, f); !slices.Equal(got, []entity.FileID{file.ID}) {
		t.Errorf("pending releases %v", got)
	}
	if _, _, err := ns.Lookup(ctx, f.admin, f.root, []byte("b")); !merrs.IsNotFoundError(err) {
		t.Errorf("lookup of an unlinked name: %v", err)
	}
	// A file with no entry left cannot be given one back.
	if err := ns.Link(ctx, f.admin, f.root, []byte("c"), h); !errors.Is(err, entity.ErrStale) {
		t.Errorf("link of an unlinked file: %v", err)
	}
	// The name is free again at once.
	f.create(f.admin, f.root, "b", regular(0o644))
	if _, err := ns.Unlink(ctx, f.admin, f.root, []byte("nope"), nil); !merrs.IsNotFoundError(err) {
		t.Errorf("unlink of a missing name: %v", err)
	}
	d, _ := f.create(f.admin, f.root, "d", directory(0o755))
	if err := ns.Link(ctx, f.admin, f.root, []byte("d2"), d); err == nil {
		t.Error("hard link to a directory")
	}
}

func testRemoveDirectory(t *testing.T, kvo Opener) {
	var faults *kvtest.FaultKV
	f := newFS(t, func(tb testing.TB) kv.KV {
		faults = kvtest.NewFaultKV(kvo(tb))
		return faults
	}, entity.FoldIdentity)
	ns := f.s.Namespace()
	d, made := f.create(f.admin, f.root, "d", directory(0o755))
	holds := func(when string, want bool) {
		t.Helper()
		if got, err := ns.HasEntries(ctx, made.Share, made.ID); err != nil || got != want {
			t.Errorf("HasEntries of the directory %s: %v, %v; want %v", when, got, err, want)
		}
	}
	holds("just made", false)
	f.create(f.admin, d, "x", regular(0o644))
	holds("holding a file", true)
	failed := errors.New("the scan failed")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpScan, Key: "F‖*‖e", Action: sim.FaultAction{Err: failed}})
	must(t, err)
	faults.SetFault(sched)
	if _, err := ns.HasEntries(ctx, made.Share, made.ID); !errors.Is(err, failed) {
		t.Errorf("HasEntries whose scan failed: %v, want %v", err, failed)
	}
	faults.SetFault(nil)
	if _, err := ns.Unlink(ctx, f.admin, f.root, []byte("d"), nil); !isNotEmpty(err) {
		t.Fatalf("removing a non-empty directory: %v", err)
	}
	_, err = ns.Unlink(ctx, f.admin, d, []byte("x"), nil)
	must(t, err)
	holds("emptied", false)
	o, err := ns.Unlink(ctx, f.admin, f.root, []byte("d"), nil)
	if err != nil || o.File != made.ID {
		t.Fatalf("removing the empty directory: %v, %v", o, err)
	}
	if _, _, err := ns.Create(ctx, f.admin, d, []byte("y"), regular(0o644)); !errors.Is(err, entity.ErrStale) {
		t.Errorf("create in a removed directory: %v", err)
	}
}

// RFC 7 §12.1's rmdir-against-create row, on every backend and in both
// commit orders: exactly one commits, and nothing is left under a removed
// directory.
func testRemoveDirectoryRacesCreate(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		for _, removalHeld := range []bool{true, false} {
			name := b.name + "/create commits first"
			if !removalHeld {
				name = b.name + "/removal commits first"
			}
			t.Run(name, func(t *testing.T) {
				f, h := newHeldFS(t, b, entity.FoldIdentity)
				ns := f.s.Namespace()
				d, _ := f.create(f.admin, f.root, "d", directory(0o755))
				remove := func() error { _, err := ns.Unlink(ctx, f.admin, f.root, []byte("d"), nil); return err }
				create := func() error { _, _, err := ns.Create(ctx, f.admin, d, []byte("x"), regular(0o644)); return err }
				var removeErr, createErr error
				if removalHeld {
					removeErr, createErr = race(h, remove, create)
				} else {
					createErr, removeErr = race(h, create, remove)
				}
				if removalHeld {
					if createErr != nil || !isNotEmpty(removeErr) {
						t.Fatalf("create %v, removal %v; want the create, and the removal refused as not empty", createErr, removeErr)
					}
				} else if removeErr != nil || !errors.Is(createErr, entity.ErrStale) {
					t.Fatalf("removal %v, create %v; want the removal, and the create refused as stale", removeErr, createErr)
				}
			})
		}
	}
}

// RFC 7 §12.1's removal rights, as far as the mode decides them.
func testRemovalRights(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	alice, bob := f.member("alice", entity.Principal{}), f.member("bob", entity.Principal{})
	// A 0777 directory gives everyone delete-a-child, so bob removes
	// alice's 0600 file he has no right on.
	open, _ := f.create(f.admin, f.root, "open", directory(0o777))
	f.create(alice, open, "a", regular(0o600))
	if _, err := ns.Unlink(ctx, bob, open, []byte("a"), nil); err != nil {
		t.Errorf("delete-a-child on the directory: %v", err)
	}
	// A 0755 directory of alice's: bob has no right to remove from it.
	mine, _ := f.create(alice, open, "mine", directory(0o755))
	f.create(alice, mine, "b", regular(0o666))
	if _, err := ns.Unlink(ctx, bob, mine, []byte("b"), nil); !isDenied(err) {
		t.Errorf("neither right: %v", err)
	}
	// A sticky 1777 directory of admin's: bob may not remove alice's file.
	tmp, _ := f.create(f.admin, f.root, "tmp", directory(0o1777))
	f.create(alice, tmp, "c", regular(0o666))
	if _, err := ns.Unlink(ctx, bob, tmp, []byte("c"), nil); !isDenied(err) {
		t.Errorf("another's file in another's sticky directory: %v", err)
	}
	if _, err := ns.Unlink(ctx, alice, tmp, []byte("c"), nil); err != nil {
		t.Errorf("the owner in a sticky directory: %v", err)
	}
}

// RFC 7 §12.1's Nlink row: over random creates, links and unlinks, every
// file's Nlink equals the entries naming it after every transaction.
func testNlinkIsExactlyItsEntries(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	rng := rand.New(rand.NewPCG(1, 2))
	dirs := []entity.Handle{f.root}
	for i := range 3 {
		d, _ := f.create(f.admin, f.root, fmt.Sprintf("d%d", i), directory(0o755))
		dirs = append(dirs, d)
	}
	var handles []entity.Handle
	for step := range 400 {
		dir := dirs[rng.IntN(len(dirs))]
		name := []byte(fmt.Sprintf("n%d", rng.IntN(20)))
		switch rng.IntN(3) {
		case 0:
			if h, _, err := ns.Create(ctx, f.admin, dir, name, regular(0o644)); err == nil {
				handles = append(handles, h)
			}
		case 1:
			if len(handles) > 0 {
				_ = ns.Link(ctx, f.admin, dir, name, handles[rng.IntN(len(handles))])
			}
		case 2:
			_, _ = ns.Unlink(ctx, f.admin, dir, name, nil)
		}
		names := map[entity.FileID]uint32{}
		for _, d := range dirs {
			for l, err := range ns.Entries(ctx, f.admin, d, 0) {
				must(t, err)
				names[l.Entry.Child]++
			}
		}
		for _, h := range handles {
			got, err := files.Get(ctx, f.admin, h)
			must(t, err)
			if got.Nlink != names[got.ID] {
				t.Fatalf("step %d: %v has Nlink %d and %d entries", step, got.ID, got.Nlink, names[got.ID])
			}
		}
	}
}

// POSIX asks write and search on a directory to change its entries: with w
// and no x a caller adds, removes, renames and links nothing, as it already
// looks up nothing. A rename needs search on its source directory too.
func testWriteWithoutSearch(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	alice := f.member("alice", entity.Principal{})
	d, _ := f.create(f.admin, f.root, "d", directory(0o777))
	f.create(alice, d, "victim", regular(0o644))
	f.create(alice, d, "mv", regular(0o644))
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	other, _ := f.create(alice, pub, "other", regular(0o644))
	must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, d, entity.Attrs{}.WithMode(0o772), nil, nil, nil))) // others: w, no x

	if _, _, err := ns.Lookup(ctx, alice, d, []byte("victim")); !isDenied(err) {
		t.Fatalf("lookup without x: %v; scenario invalid", err)
	}
	if _, _, err := ns.Create(ctx, alice, d, []byte("new"), regular(0o644)); !isDenied(err) {
		t.Errorf("create in a directory with w but no x: %v", err)
	}
	if _, err := ns.Unlink(ctx, alice, d, []byte("victim"), nil); !isDenied(err) {
		t.Errorf("unlink in a directory with w but no x: %v", err)
	}
	if _, err := ns.Rename(ctx, alice, d, []byte("mv"), d, []byte("mv2"), nil); !isDenied(err) {
		t.Errorf("rename in a directory with w but no x: %v", err)
	}
	if _, err := ns.Rename(ctx, alice, d, []byte("mv"), pub, []byte("mv2"), nil); !isDenied(err) {
		t.Errorf("rename out of a directory with w but no x: %v", err)
	}
	if err := ns.Link(ctx, alice, d, []byte("lnk"), other); !isDenied(err) {
		t.Errorf("link into a directory with w but no x: %v", err)
	}
	if _, err := ns.Rename(ctx, alice, pub, []byte("other"), d, []byte("o2"), nil); !isDenied(err) {
		t.Errorf("rename into a directory with w but no x: %v", err)
	}
	// With x back, each goes through.
	must(t, errOf(f.s.Files().SetAttrs(ctx, f.admin, d, entity.Attrs{}.WithMode(0o773), nil, nil, nil)))
	if _, _, err := ns.Create(ctx, alice, d, []byte("new"), regular(0o644)); err != nil {
		t.Errorf("create with w and x: %v", err)
	}
	if _, err := ns.Unlink(ctx, alice, d, []byte("victim"), nil); err != nil {
		t.Errorf("unlink with w and x: %v", err)
	}
}

// RFC 7 §7.2, §7.7 and §7.9: an unlink through an open is decided by that
// open's grant, on the file and in the directory it names, in place of the
// caller's rights there; the caller's access to the share, the flags, and the
// read-only marker unless the grant ignores it, still refuse it.
func testRemovalThroughAnOpen(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	bob, stranger := f.member("bob", entity.Principal{}), entity.Identity{Principal: entity.NewUser()}
	narrowed := bob
	narrowed.ReadOnly = entity.NarrowedByShare
	raised := bob
	raised.Privileged = true
	dir, _ := f.create(f.admin, f.root, "d", directory(0o700))
	other, _ := f.create(f.admin, f.root, "other", directory(0o700))
	_, elsewhere := f.create(f.admin, dir, "elsewhere", regular(0o600))
	for _, c := range []struct {
		name    string
		who     entity.Identity
		flags   entity.FileFlags
		sticky  bool // the directory is
		grant   func(g *entity.OpenGrant)
		refused func(error) bool // nil: the name goes
	}{
		{name: "delete granted", who: bob},
		{name: "delete not granted, by a privileged caller", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) {
			g.Granted, g.Privileged = entity.EntryRights&^entity.Delete, true
		}},
		{name: "granted on another file", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) { g.File = elsewhere.ID }},
		{name: "resolved through another directory", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) { g.Via = other }},
		{name: "resolved through none", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) { g.Via = nil }},
		{name: "no access to the share", who: stranger, refused: isDenied},
		{name: "a read-only share", who: narrowed, refused: func(err error) bool { return isCode(err, merrs.ErrReadOnly) }},
		{name: "an immutable file", who: bob, flags: entity.FlagImmutable, refused: isPerm},
		{name: "another's file in another's sticky directory", who: bob, sticky: true, refused: isDenied},
		{name: "a sticky directory, the caller privileged and its open not", who: raised, sticky: true, refused: isDenied},
		{name: "a sticky directory, through a privileged open", who: bob, sticky: true, grant: func(g *entity.OpenGrant) { g.Privileged = true }},
		{name: "a marked file", who: bob, flags: entity.FlagReadOnly, refused: markerRefused},
		{name: "a marked file, the marker ignored", who: bob, flags: entity.FlagReadOnly, grant: func(g *entity.OpenGrant) { g.IgnoreReadOnly = true }},
	} {
		h, file := f.create(f.admin, dir, "x", regular(0o600))
		_, err := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(c.flags), nil, nil, nil)
		must(t, err)
		mode := uint32(0o700)
		if c.sticky {
			mode |= entity.ModeSticky
		}
		_, err = files.SetAttrs(ctx, f.admin, dir, entity.Attrs{}.WithMode(mode), nil, nil, nil)
		must(t, err)
		g := entity.OpenGrant{File: file.ID, Granted: entity.Delete, Via: dir}
		if c.grant != nil {
			c.grant(&g)
		}
		_, err = ns.Unlink(ctx, c.who, dir, []byte("x"), &g)
		_, _, gone := ns.Lookup(ctx, f.admin, dir, []byte("x"))
		if c.refused == nil {
			if err != nil || !merrs.IsNotFoundError(gone) {
				t.Errorf("%s: %v, then the lookup %v; want the name gone", c.name, err, gone)
			}
			continue
		}
		if !c.refused(err) || gone != nil {
			t.Errorf("%s: %v, then the lookup %v; want it refused and the name kept", c.name, err, gone)
		}
		_, err = files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)
		must(t, err)
		_, err = ns.Unlink(ctx, f.admin, dir, []byte("x"), nil)
		must(t, err)
	}
}

// RFC 7 §7.7 and §7.9: a rename through an open is decided by that open's grant
// for the entry it moves, as an unlink through one is, but for the read-only
// marker, which refuses no rename of its file. What it adds to, what it replaces
// and the ".." of a directory it moves elsewhere are the caller's own to change.
func testRenameThroughAnOpen(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	bob := f.member("bob", entity.Principal{})
	narrowed := bob
	narrowed.ReadOnly = entity.NarrowedByShare
	dir, _ := f.create(f.admin, f.root, "d", directory(0o700))
	into, _ := f.create(f.admin, f.root, "into", directory(0o777))
	other, _ := f.create(f.admin, f.root, "other", directory(0o700))
	_, elsewhere := f.create(f.admin, dir, "elsewhere", regular(0o600))
	for _, c := range []struct {
		name    string
		who     entity.Identity
		sub     bool   // a directory is moved, not a file
		mode    uint32 // the moved one's, 0 for 0600
		flags   entity.FileFlags
		sticky  bool   // the directory moved from is
		to      uint32 // the mode of the directory moved to, 0 for 0777
		over    bool   // a file of an admin's is replaced
		grant   func(g *entity.OpenGrant)
		refused func(error) bool // nil: the entry moves
	}{
		{name: "delete granted", who: bob},
		{name: "a marked file", who: bob, flags: entity.FlagReadOnly},
		{name: "over a file the caller may remove", who: bob, over: true},
		{name: "a directory the caller may write", who: bob, sub: true, mode: 0o777},
		{name: "delete not granted, by a privileged caller", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) {
			g.Granted, g.Privileged = entity.EntryRights&^entity.Delete, true
		}},
		{name: "granted on another file", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) { g.File = elsewhere.ID }},
		{name: "resolved through another directory", who: f.admin, refused: isDenied, grant: func(g *entity.OpenGrant) { g.Via = other }},
		{name: "a read-only share", who: narrowed, refused: func(err error) bool { return isCode(err, merrs.ErrReadOnly) }},
		{name: "an immutable file", who: bob, flags: entity.FlagImmutable, refused: isPerm},
		{name: "another's file in another's sticky directory", who: bob, sticky: true, refused: isDenied},
		{name: "into a directory closed to the caller", who: bob, to: 0o755, refused: isDenied},
		{name: "over a file the caller may not remove", who: bob, to: entity.ModeSticky | 0o777, over: true, refused: isDenied},
		{name: "a directory the caller may not write", who: bob, sub: true, mode: 0o755, refused: isDenied},
	} {
		if c.mode == 0 {
			c.mode = 0o600
		}
		nf := regular(c.mode)
		if c.sub {
			nf = directory(c.mode)
		}
		h, file := f.create(f.admin, dir, "x", nf)
		_, err := files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(c.flags), nil, nil, nil)
		must(t, err)
		from, to := uint32(0o700), c.to
		if c.sticky {
			from |= entity.ModeSticky
		}
		if to == 0 {
			to = 0o777
		}
		_, err = files.SetAttrs(ctx, f.admin, dir, entity.Attrs{}.WithMode(from), nil, nil, nil)
		must(t, err)
		_, err = files.SetAttrs(ctx, f.admin, into, entity.Attrs{}.WithMode(to), nil, nil, nil)
		must(t, err)
		if c.over {
			f.create(f.admin, into, "y", regular(0o600))
		}
		g := entity.OpenGrant{File: file.ID, Granted: entity.Delete, Via: dir}
		if c.grant != nil {
			c.grant(&g)
		}
		_, err = ns.Rename(ctx, c.who, dir, []byte("x"), into, []byte("y"), &g)
		left, at := dir, []byte("x")
		if c.refused == nil {
			left, at = into, []byte("y")
		}
		_, found, lerr := ns.Lookup(ctx, f.admin, left, at)
		must(t, lerr)
		if c.refused == nil && err != nil || c.refused != nil && !c.refused(err) || found.ID != file.ID {
			t.Errorf("%s: %v, %s then names the moved one %v; want refused %v", c.name, err, at, found.ID == file.ID, c.refused != nil)
		}
		_, err = files.SetAttrs(ctx, f.admin, h, entity.Attrs{}.WithFlags(0), nil, nil, nil)
		must(t, err)
		_, err = ns.Unlink(ctx, f.admin, left, at, nil)
		must(t, err)
		if c.over && c.refused != nil {
			_, err = ns.Unlink(ctx, f.admin, into, []byte("y"), nil)
			must(t, err)
		}
	}
}
