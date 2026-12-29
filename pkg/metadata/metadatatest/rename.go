package metadatatest

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
)

func isCode(err error, code merrs.ErrorCode) bool {
	var se *merrs.StoreError
	return errors.As(err, &se) && se.Code == code
}

func testRename(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	ns, files := f.s.Namespace(), f.s.Files()
	a, _ := f.create(f.admin, f.root, "a", directory(0o755))
	b, bdir := f.create(f.admin, f.root, "b", directory(0o755))
	h, file := f.create(f.admin, a, "note", regular(0o644))

	// Across directories: the file is the same file, at its new name only.
	_, err := ns.Rename(ctx, f.admin, a, []byte("note"), b, []byte("Note.txt"), nil)
	must(t, err)
	if _, got, err := ns.Lookup(ctx, f.admin, b, []byte("note.TXT")); err != nil || got.ID != file.ID {
		t.Fatalf("lookup at the new name: %v, %v", got.ID, err)
	}
	if _, _, err := ns.Lookup(ctx, f.admin, a, []byte("note")); !merrs.IsNotFoundError(err) {
		t.Errorf("old name still resolves: %v", err)
	}
	if id, err := files.Resolve(ctx, f.share.ID, h); err != nil || id != file.ID {
		t.Errorf("the handle changed: %v, %v", id, err)
	}
	// A change of case only, on a case-insensitive share: one entry, the new
	// spelling.
	_, err = ns.Rename(ctx, f.admin, b, []byte("note.txt"), b, []byte("NOTE.txt"), nil)
	must(t, err)
	got, _ := names(t, ns.Entries(ctx, f.admin, b, 0))
	if len(got) != 1 || got[0] != "NOTE.txt" {
		t.Errorf("entries after a case change: %v", got)
	}
	// A directory moved to another parent: its parent follows it.
	_, err = ns.Rename(ctx, f.admin, f.root, []byte("a"), b, []byte("a"), nil)
	must(t, err)
	if moved, _ := files.Get(ctx, f.admin, a); moved.Parent != bdir.ID {
		t.Errorf("moved directory's parent %v, want %v", moved.Parent, bdir.ID)
	}
}

func testRenameOver(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	_, x := f.create(f.admin, f.root, "x", regular(0o644))
	_, y := f.create(f.admin, f.root, "y", regular(0o644))
	o, err := ns.Rename(ctx, f.admin, f.root, []byte("x"), f.root, []byte("y"), nil)
	if err != nil || o.File != y.ID {
		t.Fatalf("file over file: %v, %v; want %v orphaned", o, err, y.ID)
	}
	if _, got, _ := ns.Lookup(ctx, f.admin, f.root, []byte("y")); got.ID != x.ID {
		t.Errorf("y names %v", got.ID)
	}
	f.create(f.admin, f.root, "d1", directory(0o755))
	_, d2 := f.create(f.admin, f.root, "d2", directory(0o755))
	full, _ := f.create(f.admin, f.root, "full", directory(0o755))
	f.create(f.admin, full, "inside", regular(0o644))
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("d1"), f.root, []byte("full"), nil); !isNotEmpty(err) {
		t.Errorf("directory over a non-empty one: %v", err)
	}
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("d1"), f.root, []byte("y"), nil); !isCode(err, merrs.ErrNotDirectory) {
		t.Errorf("directory over a file: %v", err)
	}
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("y"), f.root, []byte("d2"), nil); !isCode(err, merrs.ErrIsDirectory) {
		t.Errorf("file over a directory: %v", err)
	}
	if o, err := ns.Rename(ctx, f.admin, f.root, []byte("d1"), f.root, []byte("d2"), nil); err != nil || o.File != d2.ID {
		t.Errorf("directory over an empty one: %v, %v", o, err)
	}
	// Onto another name of the same file: nothing changes.
	h, _ := f.create(f.admin, f.root, "p", regular(0o644))
	must(t, ns.Link(ctx, f.admin, f.root, []byte("q"), h))
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("p"), f.root, []byte("q"), nil); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"p", "q"} {
		if _, _, err := ns.Lookup(ctx, f.admin, f.root, []byte(n)); err != nil {
			t.Errorf("%s gone after a rename onto its own link: %v", n, err)
		}
	}
}

// The open records a rename is given are written in its transaction: the moved
// file's whether or not it replaces another, and the replaced file's only when
// it loses its last entry. A rename refused writes none.
func testRenameWritesTheMovedOpens(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	ns := f.s.Namespace()
	stored := func(file entity.File) string {
		t.Helper()
		got, err := f.s.Opens().Of(ctx, f.share.ID, file.ID)
		must(t, err)
		if len(got) == 0 {
			return ""
		}
		return string(got[0].Name)
	}
	named := func(file entity.File, name string) entity.OpenRecord {
		o := f.newOpen(file.ID)
		o.Durability, o.Name = entity.DurabilityPersistent, []byte(name)
		return o
	}
	_, a := f.create(f.admin, f.root, "a", regular(0o644))
	held := named(a, "a")
	must(t, f.s.Opens().Put(ctx, f.share.ID, held))
	moved := func(name string) entity.OpenRecord {
		held.Name = []byte(name)
		return held
	}

	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("gone"), f.root, []byte("b"), nil, moved("b")); !merrs.IsNotFoundError(err) || stored(a) != "a" {
		t.Errorf("a refused rename: %v, its record stored under %q; want a", err, stored(a))
	}
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("a"), f.root, []byte("b"), nil, moved("b")); err != nil || stored(a) != "b" {
		t.Errorf("a rename onto a free name: %v, its record stored under %q; want b", err, stored(a))
	}
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("b"), f.root, []byte("B"), nil, moved("B")); err != nil || stored(a) != "B" {
		t.Errorf("a respelling: %v, its record stored under %q; want B", err, stored(a))
	}
	held.Name = []byte("b")
	must(t, f.s.Opens().Put(ctx, f.share.ID, held))
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("b"), f.root, []byte("B"), nil, moved("B")); err != nil || stored(a) != "B" {
		t.Errorf("a respelling the entry already has: %v, its record stored under %q; want B", err, stored(a))
	}

	linked, l := f.create(f.admin, f.root, "linked", regular(0o644))
	must(t, ns.Link(ctx, f.admin, f.root, []byte("link"), linked))
	if o, err := ns.Rename(ctx, f.admin, f.root, []byte("B"), f.root, []byte("linked"), nil, moved("linked"), named(l, "linked")); err != nil || !o.File.IsZero() || stored(a) != "linked" || stored(l) != "" {
		t.Errorf("a rename over one of two names: %v, %v, the records stored under %q and %q; want the moved file's alone", o, err, stored(a), stored(l))
	}
	if o, err := ns.Rename(ctx, f.admin, f.root, []byte("linked"), f.root, []byte("link"), nil, moved("link"), named(l, "link")); err != nil || o.File != l.ID || stored(a) != "link" || stored(l) != "link" {
		t.Errorf("a rename over a last name: %v, %v, the records stored under %q and %q; want both", o, err, stored(a), stored(l))
	}
}

// RenameLanded tells a rename that was committed from one that was not, by
// what its old entry names, whatever has taken the name since.
func testRenameLanded(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	ns := f.s.Namespace()
	d, _ := f.create(f.admin, f.root, "d", directory(0o755))
	h, file := f.create(f.admin, d, "a", regular(0o644))
	landed := func(what string, from entity.Handle, fromName string, to entity.Handle, toName string, want bool) {
		t.Helper()
		if got, err := ns.RenameLanded(ctx, file.ID, from, []byte(fromName), to, []byte(toName)); err != nil || got != want {
			t.Errorf("%s: landed %v, %v; want %v", what, got, err, want)
		}
	}
	landed("a rename not made", d, "a", f.root, "b", false)
	landed("a respelling not made", d, "a", d, "A", false)
	if _, got, err := ns.Lookup(ctx, f.admin, d, []byte("a")); err != nil || got.ID != file.ID {
		t.Fatalf("the entry after it was looked at: %v, %v", got.ID, err)
	}
	rename := func(from entity.Handle, fromName string, to entity.Handle, toName string) {
		t.Helper()
		_, err := ns.Rename(ctx, f.admin, from, []byte(fromName), to, []byte(toName), nil)
		must(t, err)
	}
	rename(d, "a", d, "A")
	landed("a respelling", d, "a", d, "A", true)
	rename(d, "A", f.root, "A")
	landed("a move that keeps the spelling", d, "A", f.root, "A", true)
	must(t, ns.Link(ctx, f.admin, d, []byte("A"), h))
	landed("a move whose old name is the file's again", d, "A", f.root, "A", false)
	if _, err := ns.Unlink(ctx, f.admin, d, []byte("A"), nil); err != nil {
		t.Fatal(err)
	}
	f.create(f.admin, d, "a", regular(0o644))
	landed("a move whose old name is another file's", d, "a", f.root, "A", true)
	if _, err := ns.Unlink(ctx, f.admin, d, []byte("a"), nil); err != nil {
		t.Fatal(err)
	}
	_, err := ns.Unlink(ctx, f.admin, f.root, []byte("d"), nil)
	must(t, err)
	landed("a move whose old directory is gone", d, "a", f.root, "A", true)
}

// A rename whose commit is still to come when RenameLanded answers that it has
// not landed never lands: the commit conflicts, and the entry and the file's
// record keep the old name.
func testRenameLandedStopsALateCommit(t *testing.T, kvo Opener) {
	var store *kvtest.FaultKV
	f := newFS(t, func(tb testing.TB) kv.KV { store = kvtest.NewFaultKV(kvo(tb)); return store }, entity.FoldIdentity)
	ns := f.s.Namespace()
	_, file := f.create(f.admin, f.root, "a", regular(0o644))
	o := f.newOpen(file.ID)
	o.Durability, o.Name = entity.DurabilityPersistent, []byte("a")
	must(t, f.s.Opens().Put(ctx, f.share.ID, o))
	o.Name = []byte("b")

	late := errors.New("no reply yet")
	release := store.HoldCommit(late)
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("a"), f.root, []byte("b"), nil, o); !errors.Is(err, late) || !errors.Is(err, kv.ErrInDoubt) {
		t.Errorf("a rename whose commit is still to come: %v, want it in doubt", err)
	}
	if landed, err := ns.RenameLanded(ctx, file.ID, f.root, []byte("a"), f.root, []byte("b")); landed || err != nil {
		t.Errorf("before its commit: landed %v, %v", landed, err)
	}
	if err := release(); !errors.Is(err, kv.ErrConflict) {
		t.Errorf("its commit after that answer: %v, want a conflict", err)
	}
	if _, got, err := ns.Lookup(ctx, f.admin, f.root, []byte("a")); err != nil || got.ID != file.ID {
		t.Errorf("the entry after it: %v, %v", got.ID, err)
	}
	if got, err := f.s.Opens().Of(ctx, f.share.ID, file.ID); err != nil || len(got) != 1 || string(got[0].Name) != "a" {
		t.Errorf("the record after it: %+v, %v; want a", got, err)
	}
}

// Once RenameLanded answers that a rename landed, its two directories show the
// times and versions it gave them, though both were read while its commit was
// still to come. Catches a directory kept as having no time to fold in.
func testRenameLandedAfterItsDirectoriesWereRead(t *testing.T, kvo Opener) {
	var store *kvtest.FaultKV
	f := newFS(t, func(tb testing.TB) kv.KV { store = kvtest.NewFaultKV(kvo(tb)); return store }, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	from, _ := f.create(f.admin, f.root, "from", directory(0o755))
	to, _ := f.create(f.admin, f.root, "to", directory(0o755))
	_, file := f.create(f.admin, from, "a", regular(0o644))
	// A change of its own attributes folds in the time the create left it.
	_, err := files.SetAttrs(ctx, f.admin, from, entity.Attrs{}.WithMode(0o700), nil, nil, nil)
	must(t, err)

	release := store.HoldCommit(errors.New("no reply yet"))
	if _, err := ns.Rename(ctx, f.admin, from, []byte("a"), to, []byte("b"), nil); !errors.Is(err, kv.ErrInDoubt) {
		t.Fatalf("a rename whose commit is still to come: %v, want it in doubt", err)
	}
	dirs := map[string]entity.Handle{"old": from, "new": to}
	was := map[string]entity.File{}
	for name, h := range dirs {
		was[name], err = files.Get(ctx, f.admin, h)
		must(t, err)
	}
	must(t, release())
	if landed, err := ns.RenameLanded(ctx, file.ID, from, []byte("a"), to, []byte("b")); !landed || err != nil {
		t.Fatalf("after its commit: landed %v, %v", landed, err)
	}
	for name, h := range dirs {
		if got, err := files.Get(ctx, f.admin, h); err != nil || got.Version.Counter() <= was[name].Version.Counter() || got.Modify.Before(was[name].Modify) {
			t.Errorf("the %s directory: version %d, modified %v, %v; want past version %d and %v", name, got.Version.Counter(), got.Modify, err, was[name].Version.Counter(), was[name].Modify)
		}
	}
}

// fullStore is a store that, once full, refuses every write not marked as freeing
// space, as one below its free-space floor does.
type fullStore struct {
	kv.KV
	full atomic.Bool
}

func (s *fullStore) Update(ctx context.Context, fn func(kv.Txn) error) error {
	return s.KV.Update(ctx, func(tx kv.Txn) error {
		m := &markedTxn{Txn: tx}
		if err := fn(m); err != nil || m.freeing || !s.full.Load() {
			return err
		}
		return syscall.ENOSPC
	})
}

// markedTxn is a transaction that knows whether it is marked.
type markedTxn struct {
	kv.Txn
	freeing bool
}

func (t *markedTxn) Freeing() { t.freeing = true; t.Txn.Freeing() }

// A full store still says that a rename has not landed, since the file can't be
// removed, and so free its space, before it does.
func testRenameLandedOnAFullStore(t *testing.T, kvo Opener) {
	var store *fullStore
	f := newFS(t, func(tb testing.TB) kv.KV { store = &fullStore{KV: kvo(tb)}; return store }, entity.FoldIdentity)
	ns := f.s.Namespace()
	_, file := f.create(f.admin, f.root, "a", regular(0o644))
	store.full.Store(true)
	if _, err := ns.Rename(ctx, f.admin, f.root, []byte("a"), f.root, []byte("b"), nil); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("a rename on a full store: %v, want it refused", err)
	}
	if landed, err := ns.RenameLanded(ctx, file.ID, f.root, []byte("a"), f.root, []byte("b")); landed || err != nil {
		t.Errorf("what became of it: landed %v, %v; want that it has not, and no error", landed, err)
	}
}

// RFC 7 §12.1's sequential loop row: the one check that fails a build with
// no loop check, whatever the backend.
func testRenameUnderItself(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	a, _ := f.create(f.admin, f.root, "a", directory(0o755))
	b, _ := f.create(f.admin, a, "b", directory(0o755))
	c, _ := f.create(f.admin, b, "c", directory(0o755))
	for name, dst := range map[string]entity.Handle{"its child": b, "its grandchild": c, "itself": a} {
		if _, err := ns.Rename(ctx, f.admin, f.root, []byte("a"), dst, []byte("a"), nil); !isCode(err, merrs.ErrInvalidArgument) {
			t.Errorf("under %s: %v", name, err)
		}
	}
}

// RFC 7 §12.1's concurrent loop row: A under B and B under A, in both
// commit orders: one is refused and no unreachable cycle is left.
func testRenameLoopRace(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		for _, aHeld := range []bool{true, false} {
			name := b.name + "/A under B held"
			if !aHeld {
				name = b.name + "/B under A held"
			}
			t.Run(name, func(t *testing.T) {
				f, h := newHeldFS(t, b, entity.FoldIdentity)
				ns := f.s.Namespace()
				ah, _ := f.create(f.admin, f.root, "A", directory(0o755))
				bh, _ := f.create(f.admin, f.root, "B", directory(0o755))
				aUnderB := func() error { _, err := ns.Rename(ctx, f.admin, f.root, []byte("A"), bh, []byte("A"), nil); return err }
				bUnderA := func() error { _, err := ns.Rename(ctx, f.admin, f.root, []byte("B"), ah, []byte("B"), nil); return err }
				first, second := aUnderB, bUnderA
				if !aHeld {
					first, second = bUnderA, aUnderB
				}
				outer, inner := race(h, first, second)
				if inner != nil || outer == nil {
					t.Fatalf("committed first: %v; committed second: %v; want only the first to succeed", inner, outer)
				}
				// Both directories still reach the root.
				for _, d := range []entity.Handle{ah, bh} {
					cur, err := f.s.Files().Get(ctx, f.admin, d)
					must(t, err)
					for steps := 0; !cur.IsRoot(); steps++ {
						if steps > 3 {
							t.Fatal("a directory no longer reaches the root")
						}
						cur, err = f.s.Files().Get(ctx, f.admin, entity.NewHandle(f.share.ID, cur.Parent))
						must(t, err)
					}
				}
			})
		}
	}
}

// RFC 7 §12.1's rename-over row: a create racing into the directory a
// rename replaces, in both commit orders.
func testRenameOverRacesCreate(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		for _, renameHeld := range []bool{true, false} {
			name := b.name + "/create commits first"
			if !renameHeld {
				name = b.name + "/rename commits first"
			}
			t.Run(name, func(t *testing.T) {
				f, h := newHeldFS(t, b, entity.FoldIdentity)
				ns := f.s.Namespace()
				f.create(f.admin, f.root, "src", directory(0o755))
				target, _ := f.create(f.admin, f.root, "target", directory(0o755))
				rename := func() error {
					_, err := ns.Rename(ctx, f.admin, f.root, []byte("src"), f.root, []byte("target"), nil)
					return err
				}
				create := func() error { _, _, err := ns.Create(ctx, f.admin, target, []byte("x"), regular(0o644)); return err }
				var renameErr, createErr error
				if renameHeld {
					renameErr, createErr = race(h, rename, create)
					if createErr != nil || !isNotEmpty(renameErr) {
						t.Fatalf("create %v, rename %v", createErr, renameErr)
					}
				} else {
					createErr, renameErr = race(h, create, rename)
					if renameErr != nil || !errors.Is(createErr, entity.ErrStale) {
						t.Fatalf("rename %v, create %v", renameErr, createErr)
					}
				}
			})
		}
	}
}

// RFC 7 §4.1 and §12.1's link count row: a directory's link count is 2 plus
// its subdirectories, the root's included, through a create, a move, a
// rename over an empty directory and a remove, before and after a fold; and
// RFC 16 §6.1's invariant, Subdirs with its deltas equals the entries that
// name a directory.
func testSubdirs(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns, files := f.s.Namespace(), f.s.Files()
	links := func(h entity.Handle) uint64 {
		t.Helper()
		got, err := files.Get(ctx, f.admin, h)
		must(t, err)
		var dirs int64
		for l, err := range ns.Entries(ctx, f.admin, h, 0) {
			must(t, err)
			if l.Entry.Type == entity.Directory {
				dirs++
			}
		}
		if got.Subdirs != dirs {
			t.Errorf("Subdirs %d, entries naming a directory %d", got.Subdirs, dirs)
		}
		return got.LinkCount()
	}
	want := func(step string, h entity.Handle, n uint64) {
		t.Helper()
		if got := links(h); got != n {
			t.Errorf("%s: link count %d, want %d", step, got, n)
		}
	}
	a, _ := f.create(f.admin, f.root, "a", directory(0o755))
	b, _ := f.create(f.admin, f.root, "b", directory(0o755))
	f.create(f.admin, f.root, "x", regular(0o644))
	want("two subdirectories and a file", f.root, 4)
	f.create(f.admin, a, "c", directory(0o755))
	want("a subdirectory created", a, 3)
	_, err := ns.Rename(ctx, f.admin, a, []byte("c"), b, []byte("c"), nil)
	must(t, err)
	want("moved out", a, 2)
	want("moved in", b, 3)
	f.create(f.admin, b, "e", directory(0o755))
	want("another created", b, 4)
	_, err = ns.Rename(ctx, f.admin, b, []byte("e"), b, []byte("d"), nil)
	must(t, err)
	want("renamed in place", b, 4)
	_, err = ns.Rename(ctx, f.admin, b, []byte("c"), b, []byte("d"), nil)
	must(t, err)
	want("renamed over an empty directory", b, 3)
	_, err = ns.Unlink(ctx, f.admin, b, []byte("d"), nil)
	must(t, err)
	want("removed", b, 2)
	for _, h := range []entity.Handle{f.root, a, b} {
		_, id, err := h.Parse()
		must(t, err)
		for more := true; more; {
			var recount bool
			more, recount, err = ns.FoldDirectory(ctx, f.share.ID, id)
			must(t, err)
			if recount {
				t.Error("a consistent directory asked for a recount")
			}
		}
	}
	want("root, folded", f.root, 4)
	want("b, folded", b, 2)
}
