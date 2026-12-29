package vfs

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// deletion is a disposition setting delete, with its two options.
func deletion(ignoreReadOnly, now bool) vfs.AttrChange {
	yes := true
	return vfs.AttrChange{DeleteOnClose: &yes, IgnoreReadOnly: ignoreReadOnly, DeleteNow: now}
}

// deleter is a filesystem whose directory dir, an admin's, lets alice, a
// share user with no privilege, remove what it holds until its mode changes.
type deleter struct {
	*names
	alice entity.User
	pc    vfs.Call // alice's
	dir   vfs.Handle
}

func newDeleter(t *testing.T) *deleter {
	t.Helper()
	return deleterOver(t, newNames(t))
}

func deleterOver(t *testing.T, n *names) *deleter {
	t.Helper()
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	dir, _ := n.fs.Create(t, n.fs.Admin, n.fs.Root, "d", metadata.Dir(0o777))
	return &deleter{names: n, alice: alice, pc: n.smbClient(t, "alice-pc", alice.Principal), dir: dir}
}

// set changes h's attributes as an admin, past open state.
func (d *deleter) set(t *testing.T, h vfs.Handle, a entity.Attrs) {
	t.Helper()
	_, err := d.fs.Store.Files().SetAttrs(t.Context(), d.fs.Admin, h, a, nil, nil, nil)
	d.must(t, err)
}

// opened is alice's open of dir's entry name, an admin's file.
func (d *deleter) opened(t *testing.T, name string, access vfs.Access) vfs.OpenRef {
	t.Helper()
	r, err := d.Open(t.Context(), d.pc, byName(d.dir, name, vfs.OpenExisting, access))
	d.must(t, err)
	return r.Ref
}

// named reports whether name is in dir.
func (d *deleter) named(t *testing.T, name string) bool {
	t.Helper()
	_, _, err := d.fs.Store.Namespace().Lookup(t.Context(), d.fs.Admin, d.dir, []byte(name))
	if err != nil && !errors.Is(storeErr(err), vfs.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// A disposition set through an open granted delete by its directory alone
// removes the name at the last close though the directory grants it no more,
// not even traverse, and though it was read back from the store after a
// restart. The grant on the share is not outlived: without it the unlink is
// refused, counted, and the name stays.
func TestAMarkIsRunByTheGrantOfItsOpen(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		restart, unshared, remain bool
	}{
		{name: "the directory's grant withdrawn"},
		{name: "the directory's grant withdrawn, then a restart", restart: true},
		{name: "the share's grant withdrawn", unshared: true, remain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeleter(t)
			ctx := t.Context()
			d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
			d.pc.Session = vfs.SessionRef{ID: 1}
			req := byName(d.dir, "f", vfs.OpenExisting, entity.ReadData|entity.Delete)
			req.Durability, req.Timeout, req.CreateID = entity.DurabilityPersistent, time.Hour, [16]byte{1}
			r, err := d.Open(ctx, d.pc, req)
			d.must(t, err)
			if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: r.Ref.Handle, Open: &r.Ref}, deletion(false, false)); err != nil {
				t.Fatalf("the disposition: %v", err)
			}
			d.set(t, d.dir, entity.Attrs{}.WithMode(0o700))
			if tc.unshared {
				d.must(t, errOf(d.cp.SetGrant(ctx, entity.ShareGrant{Share: d.share, Principal: d.alice.Principal, Access: entity.AccessNone}, grantVersion(t, d.cp, d.share, d.alice.Principal))))
			}
			fs := d.Filesystem
			if tc.restart {
				g := d.restart(t)
				g.reg.register(d.pc.Client, "", &vfstest.Callbacks{})
				d.must(t, g.Start(ctx))
				fs, d.pc.Session = g.Filesystem, vfs.SessionRef{ID: 2}
				who := openstate.Caller{Client: d.pc.Client, Principal: d.alice.Principal, Caps: vfs.SMBCaps, Sessioned: true}
				back, err := g.tab.Opens().Reconnect(ctx, who, r.Ref.Open, openstate.ReconnectMatch{Share: d.share, Create: req.CreateID}, d.pc.Session)
				d.must(t, err)
				r.Ref.State = back.Open.Ref
			}
			before := testutil.ToFloat64(fs.refusals)
			// Closed as open state closes it, for a caller the share now
			// refuses, and run as the service runs what a close left.
			who := openstate.Caller{Client: d.pc.Client, Principal: d.alice.Principal, Caps: vfs.SMBCaps, Sessioned: true}
			cr, err := fs.opens.Close(ctx, who, r.Ref, vfs.Seqs{})
			d.must(t, err)
			fs.closed(ctx, d.share, fileOf(r.Ref.Handle), cr)
			refused := testutil.ToFloat64(fs.refusals) - before
			if got := d.named(t, "f"); got != tc.remain || (refused == 1) != tc.remain {
				t.Errorf("after the last close: f there %v, %v refusals; want %v", got, refused, tc.remain)
			}
		})
	}
}

// The read-only marker refuses a delete where it is asked, unless the change
// asks to ignore it through an open granted write attributes, and never at
// the close of a mark set before it.
func TestTheMarkerIsJudgedWhenADeleteIsAsked(t *testing.T) {
	const with = entity.Delete | entity.WriteAttributes
	for _, now := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			access         vfs.Access
			ignore, passes bool
		}{
			{"without the option", with, false, false},
			{"the option without write attributes", entity.Delete, true, false},
			{"the option with write attributes", with, true, true},
		} {
			d := newDeleter(t)
			ctx := t.Context()
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o666))
			_, err := d.fs.Store.Files().SetACL(ctx, d.fs.Admin, h, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: with, Who: entity.Everyone}}})
			d.must(t, err)
			ref := d.opened(t, "f", tc.access)
			d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly))
			_, err = d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(tc.ignore, now))
			if tc.passes && err != nil || !tc.passes && !errors.Is(err, &vfs.AccessError{Cause: vfs.AccessReadOnly}) {
				t.Errorf("%s, now %v: %v, want accepted %v", tc.name, now, err, tc.passes)
			}
			if _, err := d.Close(ctx, d.pc, ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
			if d.named(t, "f") == tc.passes {
				t.Errorf("%s, now %v: f there %v after the close", tc.name, now, !tc.passes)
			}
		}
	}

	d := newDeleter(t)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.Delete)
	d.must(t, errOf(d.SetAttr(t.Context(), d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, false))))
	d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly))
	if _, err := d.Close(t.Context(), d.pc, ref, vfs.Seqs{}); err != nil {
		t.Fatal(err)
	}
	if d.named(t, "f") {
		t.Error("a file marked for delete before it was read-only is there after its last close")
	}
}

// A delete at once removes the open's entry where a rename moved it, through
// the grant alone, and marks nothing: the name is free, the other open reads,
// and asking again leaves the file now under the name.
func TestADeleteAtOnceFreesTheName(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.ReadData|entity.Delete)
	other := d.opened(t, "f", entity.ReadData)
	if _, err := d.Rename(ctx, d.admin, vfs.Target{H: d.dir}, []byte("f"), d.dir, []byte("g"), false); err != nil {
		t.Fatal(err)
	}
	d.set(t, d.dir, entity.Attrs{}.WithMode(0o700))
	remove := func() {
		t.Helper()
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, true)); err != nil {
			t.Fatalf("a delete at once: %v", err)
		}
	}
	remove()
	if d.named(t, "g") {
		t.Error("the open's entry is there after a delete at once")
	}
	d.pendingIs(t, d.pc, h, false)
	if _, err := d.Read(ctx, d.pc, other, 0, make([]byte, 1)); err != nil {
		t.Errorf("a read through the other open: %v", err)
	}
	if _, err := d.Create(ctx, d.admin, d.dir, []byte("g"), vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
		t.Errorf("a create of the freed name: %v", err)
	}
	remove()
	if !d.named(t, "g") {
		t.Error("a second delete at once removed the new file under the old name")
	}
}

// A delete at once through an open whose name came to name another file,
// open state not told, changes nothing.
func TestADeleteAtOnceLeavesAnotherFileUnderItsName(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.Delete)
	ns := d.fs.Store.Namespace()
	d.must(t, errOf(ns.Rename(ctx, d.fs.Admin, d.dir, []byte("f"), d.dir, []byte("g"), nil)))
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, true)); err != nil || !d.named(t, "f") {
		t.Errorf("a delete at once: %v, f there %v; want no error and the other file kept", err, d.named(t, "f"))
	}
}

// A delete at once is refused as an unlink or a disposition is, and the name
// stays.
func TestADeleteAtOnceIsRefusedAsADispositionIs(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	full, _ := d.fs.Create(t, d.fs.Admin, d.dir, "full", metadata.Dir(0o777))
	d.fs.Create(t, d.fs.Admin, full, "child", metadata.Regular(0o644))
	fixed, _ := d.fs.Create(t, d.fs.Admin, d.dir, "fixed", metadata.Regular(0o644))
	if _, err := d.Open(ctx, d.pc, byName(full, "child", vfs.OpenExisting, entity.ReadData)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		h      vfs.Handle
		access vfs.Access
		flags  entity.FileFlags
		want   error
	}{
		{"f", h, entity.ReadData, 0, vfs.ErrAccess},
		{"full", full, entity.Delete, 0, vfs.ErrNotEmpty}, // though the child is open
		{"fixed", fixed, entity.Delete, entity.FlagImmutable, vfs.ErrPerm},
	} {
		ref := d.opened(t, tc.name, tc.access)
		d.set(t, tc.h, entity.Attrs{}.WithFlags(tc.flags))
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: tc.h, Open: &ref}, deletion(true, true)); !errors.Is(err, tc.want) {
			t.Errorf("a delete at once of %s: %v, want %v", tc.name, err, tc.want)
		}
		if !d.named(t, tc.name) {
			t.Errorf("%s is gone after its refused delete", tc.name)
		}
	}
}

// A file's own ACL grants an open delete in another's sticky directory, and
// nothing asked through that open removes the name: not a disposition, a delete
// at once nor an unlink. An open asking delete on close is refused itself, as
// its close could tell no client. The file's owner removes it.
func TestAStickyDirectoryKeepsAnothersFile(t *testing.T) {
	for _, own := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			ask  func(d *deleter, ref vfs.OpenRef) error // nil: a delete on close set at the open
		}{
			{"a disposition", func(d *deleter, ref vfs.OpenRef) error {
				return errOf(d.SetAttr(t.Context(), d.pc, vfs.Target{H: ref.Handle, Open: &ref}, deletion(false, false)))
			}},
			{"a delete at once", func(d *deleter, ref vfs.OpenRef) error {
				return errOf(d.SetAttr(t.Context(), d.pc, vfs.Target{H: ref.Handle, Open: &ref}, deletion(false, true)))
			}},
			{"an unlink", func(d *deleter, ref vfs.OpenRef) error {
				return errOf(d.Unlink(t.Context(), d.pc, vfs.Target{H: d.dir, Open: &ref}, []byte("f")))
			}},
			{"a delete on close", nil},
		} {
			d := newDeleter(t)
			ctx := t.Context()
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
			_, err := d.fs.Store.Files().SetACL(ctx, d.fs.Admin, h, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.Delete, Who: entity.Everyone}}})
			d.must(t, err)
			d.set(t, d.dir, entity.Attrs{}.WithMode(entity.ModeSticky|0o777))
			if own {
				d.set(t, h, entity.Attrs{}.WithOwner(d.alice.Principal))
			}
			req := byName(d.dir, "f", vfs.OpenExisting, entity.Delete)
			req.DeleteOnClose = tc.ask == nil
			r, err := d.Open(ctx, d.pc, req)
			if tc.ask == nil && !own {
				if !errors.Is(err, vfs.ErrAccess) || !d.named(t, "f") {
					t.Errorf("an open asking %s: %v, f there %v; want %v and f kept", tc.name, err, d.named(t, "f"), vfs.ErrAccess)
				}
				continue
			}
			d.must(t, err)
			if tc.ask != nil {
				if err := tc.ask(d, r.Ref); own && err != nil || !own && !errors.Is(err, vfs.ErrAccess) {
					t.Errorf("%s, the file's owner %v: %v", tc.name, own, err)
				}
			}
			if _, err := d.Close(ctx, d.pc, r.Ref, vfs.Seqs{}); err != nil {
				t.Fatal(err)
			}
			if d.named(t, "f") == own {
				t.Errorf("%s, the file's owner %v: f there %v after the close", tc.name, own, own)
			}
		}
	}
}

// A disposition through an open is decided on every call: once the share
// grants its caller no writes it is refused, not accepted for a close that
// would then keep the name.
func TestAMarkIsRefusedOnceTheShareGrantsNoWrites(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.Delete)
	d.must(t, errOf(d.cp.SetGrant(ctx, entity.ShareGrant{Share: d.share, Principal: d.alice.Principal, Access: entity.AccessRead}, grantVersion(t, d.cp, d.share, d.alice.Principal))))
	if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, false)); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a disposition by a caller the share lets only read: %v, want %v", err, vfs.ErrAccess)
	}
	d.pendingIs(t, d.admin, h, false)
}

// Each delete refused for an open without delete is audited once.
func TestARefusedDeleteThroughAnOpenIsAudited(t *testing.T) {
	d := newDeleter(t)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.ReadData)
	rec := &recorder{}
	d.authz.Policy = func(vfs.ShareID) authz.Policy { return authz.AuditDenials }
	d.authz.Emit = rec.Access
	for i, now := range []bool{false, true} {
		if _, err := d.SetAttr(t.Context(), d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, now)); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a delete, now %v, through an open without delete: %v, want %v", now, err, vfs.ErrAccess)
		}
		if got := len(refusals(rec, vfs.OpSetAttr)); got != i+1 {
			t.Errorf("a delete, now %v: %d refusals audited in all, want %d", now, got, i+1)
		}
	}
}

// The two options are invalid without delete set, and a delete at once beside
// any other change or on no open; a delete through an open of another file
// marks neither. Nothing changes.
func TestADeletesOptionsStandWithDeleteAlone(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	g, _ := d.fs.Create(t, d.fs.Admin, d.dir, "g", metadata.Regular(0o644))
	ref, other := d.opened(t, "f", entity.Delete), d.opened(t, "g", entity.Delete)
	no := false
	timed, suspended, guarded := deletion(false, true), deletion(false, true), deletion(false, true)
	timed.Attrs = timed.WithModifyNow()
	suspended.Suspend = entity.TimeModify
	guarded.Guard = &time.Time{}
	for _, tc := range []struct {
		name string
		open *vfs.OpenRef
		ch   vfs.AttrChange
		want error
	}{
		{"ignore read-only alone", &ref, vfs.AttrChange{IgnoreReadOnly: true}, vfs.ErrInvalid},
		{"ignore read-only clearing the mark", &ref, vfs.AttrChange{IgnoreReadOnly: true, DeleteOnClose: &no}, vfs.ErrInvalid},
		{"delete now alone", &ref, vfs.AttrChange{DeleteNow: true}, vfs.ErrInvalid},
		{"delete now clearing the mark", &ref, vfs.AttrChange{DeleteNow: true, DeleteOnClose: &no}, vfs.ErrInvalid},
		{"delete now with a time", &ref, timed, vfs.ErrInvalid},
		{"delete now with a suspended time", &ref, suspended, vfs.ErrInvalid},
		{"delete now with a guard", &ref, guarded, vfs.ErrInvalid},
		{"delete now on no open", nil, deletion(false, true), vfs.ErrInvalid},
		{"delete now through another file's open", &vfs.OpenRef{Kind: openstate.RefOpened, Open: other.Open}, deletion(false, true), vfs.ErrState},
		{"a mark cleared through another file's open", &vfs.OpenRef{Kind: openstate.RefOpened, Open: other.Open}, vfs.AttrChange{DeleteOnClose: &no}, vfs.ErrState},
		{"a time suspended through another file's open", &vfs.OpenRef{Kind: openstate.RefOpened, Open: other.Open}, vfs.AttrChange{Suspend: entity.TimeModify}, vfs.ErrState},
		{"a mark through another file's open", &vfs.OpenRef{Kind: openstate.RefOpened, Open: other.Open}, deletion(false, false), vfs.ErrState},
	} {
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: tc.open}, tc.ch); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	d.pendingIs(t, d.pc, h, false)
	d.pendingIs(t, d.pc, g, false)
	if !d.named(t, "f") || !d.named(t, "g") {
		t.Error("a refused change removed a name")
	}
}

// moves renames f, old in the deleter's directory, to name in to, in the store
// and in open state as the service does, taking none of its locks.
func (d *deleter) moves(t *testing.T, f entity.File, to entity.Handle, name string) {
	t.Helper()
	d.must(t, d.tab.Opens().Renamed(t.Context(), keyOf(f), fileOf(d.dir), []byte("old"), fileOf(to), []byte(name), entity.FoldIdentity, &openstate.RenameTx{
		Write: func(ctx context.Context, recs []entity.OpenRecord) error {
			return errOf(d.fs.Store.Namespace().Rename(ctx, d.fs.Admin, d.dir, []byte("old"), to, []byte(name), nil, recs...))
		},
	}))
}

// A delete at once waiting for its directory while a rename moves the open's
// entry, and a link puts the file back under the old name, removes the entry
// the open moved to and leaves the link.
func TestADeleteAtOnceFollowsARenameItWaitedOn(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, f := d.fs.Create(t, d.fs.Admin, d.dir, "old", metadata.Regular(0o644))
	ref := d.opened(t, "old", entity.Delete)
	set := lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(d.dir))}}
	unlock, err := d.locks.Take(ctx, set)
	d.must(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, true))
		done <- err
	}()
	until(t, "the delete waiting for its directory", func() bool { return d.locks.Waiters(set) > 0 })
	ns := d.fs.Store.Namespace()
	d.moves(t, f, d.dir, "new")
	d.must(t, ns.Link(ctx, d.fs.Admin, d.dir, []byte("old"), h))
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("the delete: %v", err)
	}
	if d.named(t, "new") || !d.named(t, "old") {
		t.Errorf("after the delete: new there %v, old there %v; want the open's entry gone and the link kept", d.named(t, "new"), d.named(t, "old"))
	}
}

// An unlink through an open is decided by the open's grant: it removes the
// name once the directory no longer lets the caller, and is refused through
// an open without delete whatever the caller's own rights.
func TestAnUnlinkThroughAnOpenIsDecidedByItsGrant(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	reads, deletes := d.opened(t, "f", entity.ReadData), d.opened(t, "f", entity.Delete)
	if _, err := d.Unlink(ctx, d.pc, vfs.Target{H: d.dir, Open: &reads}, []byte("f")); !errors.Is(err, vfs.ErrAccess) || !d.named(t, "f") {
		t.Errorf("an unlink through an open without delete: %v, want ErrAccess and f kept", err)
	}
	d.set(t, d.dir, entity.Attrs{}.WithMode(0o755))
	if _, err := d.Unlink(ctx, d.pc, vfs.Target{H: d.dir, Open: &deletes}, []byte("f")); err != nil || d.named(t, "f") {
		t.Errorf("an unlink through an open granted delete, the directory closed since: %v, want f gone", err)
	}
}

// A delete asked through an open of the share's root, which holds an entry, is
// refused as one on any other directory is, marked or at once.
func TestADeleteOfARootHoldingAnEntryIsNotEmpty(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	_, err := d.fs.Store.Files().SetACL(ctx, d.fs.Admin, d.fs.Root, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.EntryRights, Who: entity.Everyone}}})
	d.must(t, err)
	r, err := d.Open(ctx, d.pc, vfs.OpenRequest{H: d.fs.Root, Disposition: vfs.OpenExisting, Access: entity.Delete})
	d.must(t, err)
	for _, now := range []bool{false, true} {
		if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: d.fs.Root, Open: &r.Ref}, deletion(false, now)); !errors.Is(err, vfs.ErrNotEmpty) {
			t.Errorf("a delete of the share's root holding an entry, now %v: %v, want %v", now, err, vfs.ErrNotEmpty)
		}
	}
}

// A delete at once through a named stream's open is invalid, and its base
// keeps its name.
func TestADeleteAtOnceThroughAStreamsOpenIsInvalid(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	h, f := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	// Opened at open state, since the service opens no stream yet.
	who := openstate.Caller{Client: d.pc.Client, Principal: d.alice.Principal, Caps: d.pc.Caps}
	r, err := d.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Stream: entity.NewFileID(), Via: fileOf(d.dir), Name: []byte("f"), Access: entity.Delete})
	d.must(t, err)
	ref := vfs.OpenRef{Kind: openstate.RefOpened, Open: r.Open.ID}
	if _, err := d.SetAttr(ctx, d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, true)); !errors.Is(err, vfs.ErrInvalid) || !d.named(t, "f") {
		t.Errorf("a delete at once through a stream's open: %v, f there %v; want %v and f kept", err, d.named(t, "f"), vfs.ErrInvalid)
	}
}

// An administrator's backup-intent open removes another's file from another's
// sticky directory at its last close, by the privilege recorded with the mark.
func TestABackupOpensDeleteOnCloseInAStickyDirectory(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	carol := d.user(t, "carol", "", d.share, entity.AccessAdmin)
	pc := d.smbClient(t, "carol-pc", carol.Principal)
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	d.set(t, d.dir, entity.Attrs{}.WithMode(entity.ModeSticky|0o777))
	req := byName(d.dir, "f", vfs.OpenExisting, entity.Delete)
	req.Backup, req.DeleteOnClose = true, true
	r, err := d.Open(ctx, pc, req)
	d.must(t, err)
	if _, err := d.Close(ctx, pc, r.Ref, vfs.Seqs{}); err != nil || d.named(t, "f") {
		t.Errorf("a backup open's delete on close in a sticky directory: %v, f there %v; want f gone", err, d.named(t, "f"))
	}
}

// An open asking delete on close in another's sticky directory is refused for
// the reason that comes first, a file's read-only marker, a directory that
// holds an entry included, which may hold none by its close. It is one decision
// in the audit.
func TestAnOpenAskingDeleteOnCloseIsOneDecision(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dir, readOnly bool
		entry         bool // the directory opened holds one
		want          error
	}{
		{name: "a file", want: vfs.ErrAccess},
		{name: "a read-only file", readOnly: true, want: vfs.ErrAccess},
		{name: "an empty directory", dir: true, want: vfs.ErrAccess},
		{name: "a directory that holds an entry", dir: true, entry: true, want: vfs.ErrAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			n := namesOver(t, newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditAll }))
			d := deleterOver(t, n)
			ctx := t.Context()
			nf := metadata.Regular(0o644)
			if tc.dir {
				nf = metadata.Dir(0o755)
			}
			h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", nf)
			if tc.entry {
				d.fs.Create(t, d.fs.Admin, h, "in", metadata.Regular(0o644))
			}
			_, err := d.fs.Store.Files().SetACL(ctx, d.fs.Admin, h, entity.ACL{Entries: []entity.ACE{{Type: entity.ACEAllow, Mask: entity.Delete, Who: entity.Everyone}}})
			d.must(t, err)
			if tc.readOnly {
				d.set(t, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly))
			}
			d.set(t, d.dir, entity.Attrs{}.WithMode(entity.ModeSticky|0o777))
			req := byName(d.dir, "f", vfs.OpenExisting, entity.Delete)
			req.DeleteOnClose = true
			_, err = d.Open(ctx, d.pc, req)
			var cause *vfs.AccessError
			if marker := errors.As(err, &cause) && cause.Cause == vfs.AccessReadOnly; !errors.Is(err, tc.want) || marker != tc.readOnly {
				t.Errorf("the open: %v, for the read-only marker %v; want %v and %v", err, marker, tc.want, tc.readOnly)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			var events []bool
			for _, e := range rec.got {
				if e.Op == vfs.OpOpen {
					events = append(events, e.Allowed)
				}
			}
			// The marker's refusal is no access decision: the one before it allowed.
			if want := tc.readOnly; !slices.Equal(events, []bool{want}) {
				t.Errorf("the open's events, allowed or not: %v, want one %v", events, want)
			}
		})
	}
}

// A mark accepted before its directory turned sticky is refused at the close,
// and the file opens again.
func TestAMarkMeetsAStickyBitSetSince(t *testing.T) {
	d := newDeleter(t)
	h, _ := d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	ref := d.opened(t, "f", entity.Delete)
	d.must(t, errOf(d.SetAttr(t.Context(), d.pc, vfs.Target{H: h, Open: &ref}, deletion(false, false))))
	d.set(t, d.dir, entity.Attrs{}.WithMode(entity.ModeSticky|0o777))
	d.must(t, errOf(d.Close(t.Context(), d.pc, ref, vfs.Seqs{})))
	d.pendingIs(t, d.admin, h, false)
	d.opened(t, "f", entity.ReadData)
}

// An unlink through no open whose directory is removed while it waits for its
// locks finds its handle stale, not the name missing.
func TestAnUnlinkFindsItsDirectoryGone(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "f", metadata.Regular(0o644))
	set := lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(d.dir))}}
	unlock, err := d.locks.Take(ctx, set)
	d.must(t, err)
	done := make(chan error, 1)
	go func() { done <- errOf(d.Unlink(ctx, d.pc, vfs.Target{H: d.dir}, []byte("f"))) }()
	until(t, "the unlink waiting for its directory", func() bool { return d.locks.Waiters(set) > 0 })
	ns := d.fs.Store.Namespace()
	d.must(t, errOf(ns.Unlink(ctx, d.fs.Admin, d.dir, []byte("f"), nil)))
	d.must(t, errOf(ns.Unlink(ctx, d.fs.Admin, d.fs.Root, []byte("d"), nil)))
	unlock()
	if err := <-done; !errors.Is(err, vfs.ErrStale) {
		t.Errorf("the unlink: %v, want %v", err, vfs.ErrStale)
	}
}
