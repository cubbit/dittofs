package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A reconnect under a lease names the file as its share stores and compares
// names; any other name, none included, is ErrInvalid and leaves the open to
// the right reconnect. Catches a name not handed to open state, one compared
// before it is spelled, and one compared under another share's rule.
func TestAReconnectNamesItsFileAsItsShareDoes(t *testing.T) {
	for what, c := range map[string]struct {
		fixture        func(*testing.T) *names
		stored         string // as the share stores what an NFS client named "Résumé." or "disk"
		made           string
		right, refused []string
	}{
		"case-insensitive, under the windows name rule": {
			newFoldNames, "Résumé\uf029", "Résumé.",
			[]string{"Résumé\uf029", "RÉSUMÉ\uf029"},
			[]string{"Résumé.", "Résumé", "Résumé ", "Résumé\uf028", "Resume\uf029", ""},
		},
		"case-sensitive": {newNames, "disk", "disk", []string{"disk"}, []string{"Disk", "disk ", ""}},
	} {
		t.Run(what, func(t *testing.T) {
			n := c.fixture(t)
			ctx := t.Context()
			n.create(t, n.admin, n.fs.Root, c.made, vfs.CreateRegular)
			pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, c.stored, vfs.OpenExisting, entity.ReadData), 1)
			req.Lease, req.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
			first, err := n.Open(ctx, pc, req)
			n.must(t, err)
			next := func() {
				t.Helper()
				_, err := n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{})
				n.must(t, err)
				pc.Session.ID++
			}
			back := func(name string) error {
				again := vfs.OpenRequest{Dir: n.fs.Root, Name: []byte(name), Reconnect: &first.Ref, CreateID: req.CreateID, Lease: req.Lease}
				if name == "" {
					again.Dir, again.Name, again.H = nil, nil, n.fs.Root
				}
				_, err := n.Open(ctx, pc, again)
				return err
			}
			next()
			for _, name := range c.refused {
				if err := back(name); !errors.Is(err, vfs.ErrInvalid) {
					t.Errorf("a reconnect naming %q: %v, want ErrInvalid", name, err)
				}
			}
			for _, name := range c.right {
				if err := back(name); err != nil {
					t.Errorf("a reconnect naming %q: %v, want the open", name, err)
				}
				next()
			}
		})
	}
}

// A reconnect by another user of the client is ErrAccess where nothing else
// refuses it, and leaves the open to its own user. Catches it answered as an
// open that is gone, which a client takes for its handle lost.
func TestAReconnectByAnotherUserIsDenied(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o666))
	alice, bob := n.user(t, "alice", "", n.share, entity.AccessReadWrite), n.user(t, "bob", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData), 1)
	req.Lease, req.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	first, err := n.Open(ctx, pc, req)
	n.must(t, err)
	_, err = n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{})
	n.must(t, err)

	pc.Session = vfs.SessionRef{ID: 2}
	his := smbCall(proven(bob.Principal, inLab))
	his.Client, his.Session = pc.Client, pc.Session
	again := vfs.OpenRequest{Dir: n.fs.Root, Name: []byte("f"), Reconnect: &first.Ref, CreateID: req.CreateID, Lease: req.Lease}
	if _, err := n.Open(ctx, his, again); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("bob's reconnect of alice's open: %v, want ErrAccess", err)
	}
	other := again
	other.CreateID = [16]byte{2}
	if _, err := n.Open(ctx, his, other); !errors.Is(err, &vfs.StateError{Kind: vfs.StateNoReclaim}) {
		t.Errorf("bob's reconnect under another create ID: %v, want ErrState NoReclaim", err)
	}
	if r, err := n.Open(ctx, pc, again); err != nil || r.Ref.Open != first.Ref.Open {
		t.Errorf("alice's reconnect after them: open %v, %v; want open %v", r.Ref.Open, err, first.Ref.Open)
	}
}

// A user who reconnects an oplock's open from another machine has it there, with
// the lock taken before, only where the request says that machine may receive it.
// Catches the request's word not reaching open state, and an open that moved
// answered as the machine it left holds it.
func TestAReconnectFromAnotherMachineTakesTheOpen(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o644))
	old, pc := n.smbClient(t, "old", n.fs.Admin.Principal), n.smbClient(t, "new", n.fs.Admin.Principal)
	old.Session, pc.Session = vfs.SessionRef{ID: 1}, vfs.SessionRef{ID: 2}
	req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData|entity.WriteData), 1)
	req.Want = openstate.GrantRead | openstate.GrantHandle | openstate.GrantWrite
	first, err := n.Open(ctx, old, req)
	n.must(t, err)
	if first.Durability != entity.DurabilityDurable {
		t.Fatalf("the open's durability is %v, want it durable under its oplock", first.Durability)
	}
	_, err = n.Disconnect(ctx, old, old.Client, old.Session, vfs.SessionEnd{})
	n.must(t, err)

	again := vfs.OpenRequest{Dir: n.fs.Root, Name: []byte("f"), Reconnect: &first.Ref, CreateID: req.CreateID}
	if _, err := n.Open(ctx, pc, again); !errors.Is(err, &vfs.StateError{Kind: vfs.StateNoReclaim}) {
		t.Errorf("a reconnect from a machine that may not receive it: %v, want ErrState NoReclaim", err)
	}
	again.Adopt = true
	r, err := n.Open(ctx, pc, again)
	if err != nil || r.Ref.Open != first.Ref.Open || r.Grant == nil || r.Grant.Client != pc.Client {
		t.Fatalf("a reconnect from a machine that may: %+v, %v; want the open with its oplock", r, err)
	}
	if _, err := n.Write(ctx, pc, r.Ref, 0, []byte("new"), vfs.Unstable); err != nil {
		t.Errorf("a write from the machine it moved to: %v", err)
	}
	if _, err := n.Write(ctx, old, first.Ref, 0, []byte("old"), vfs.Unstable); err == nil {
		t.Error("a write from the machine it left is taken")
	}
}

// A write through an open that is write-through is committed over its extent
// before it is answered, though the write asks nothing and the share is not
// continuously available: set by the create or by SetAttr, on a persistent open
// whatever either said, and after a reconnect as before it. Every answer says
// what the open is. Catches the mark not reaching the write, one lost with the
// connection, and the create's value restored by the reconnect.
func TestAWriteThroughOpensWritesAreStable(t *testing.T) {
	yes, no := true, false
	for what, c := range map[string]struct {
		durability vfs.Durability
		made       bool
		set        *bool
		want       bool
	}{
		"asked by neither":             {durability: entity.DurabilityDurable},
		"set by the create":            {durability: entity.DurabilityDurable, made: true, want: true},
		"set through SetAttr":          {durability: entity.DurabilityDurable, set: &yes, want: true},
		"cleared through SetAttr":      {durability: entity.DurabilityDurable, made: true, set: &no},
		"a persistent open":            {durability: entity.DurabilityPersistent, want: true},
		"a persistent one, once clear": {durability: entity.DurabilityPersistent, made: true, set: &no, want: true},
	} {
		t.Run(what, func(t *testing.T) {
			n := newNames(t)
			ctx := t.Context()
			n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o644))
			pc := n.smbClient(t, "pc", n.fs.Admin.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData|entity.WriteData), 1)
			req.Durability, req.WriteThrough = c.durability, c.made
			req.Lease, req.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
			first, err := n.Open(ctx, pc, req)
			n.must(t, err)
			persistent := c.durability == entity.DurabilityPersistent
			if first.WriteThrough != (c.made || persistent) {
				t.Errorf("the open is answered write-through %v, asked %v", first.WriteThrough, c.made)
			}
			if c.set != nil {
				_, err := n.SetAttr(ctx, pc, vfs.Target{H: first.Ref.Handle, Open: &first.Ref}, vfs.AttrChange{WriteThrough: c.set})
				n.must(t, err)
			}
			writes := func(when string) {
				t.Helper()
				commits := n.synced()
				_, err := n.Write(ctx, pc, first.Ref, 0, []byte("abc"), vfs.Unstable)
				n.must(t, err)
				if stable := len(*commits) == 1; stable != c.want {
					t.Errorf("an unstable write %s: committed %v, want it committed %v", when, *commits, c.want)
				}
			}
			writes("through the open")

			_, err = n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{})
			n.must(t, err)
			pc.Session = vfs.SessionRef{ID: 2}
			back, err := n.Open(ctx, pc, vfs.OpenRequest{
				Dir: n.fs.Root, Name: []byte("f"), Reconnect: &first.Ref, CreateID: req.CreateID, Lease: req.Lease, WriteThrough: !c.want,
			})
			if err != nil || back.WriteThrough != c.want {
				t.Fatalf("the reconnect is answered write-through %v, %v; want %v", back.WriteThrough, err, c.want)
			}
			writes("after a reconnect")
		})
	}
}

// Setting write-through changes no file: a caller who may write neither the
// file nor its attributes sets it through its own open, no other client's grant
// is recalled for it, and the file keeps its times. It is ErrInvalid through no
// open, and beside a delete made in the call. Catches it judged as a change of
// attributes.
func TestSettingWriteThroughChangesNoFile(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o444))
	alice, bob := n.user(t, "alice", "", n.share, entity.AccessReadWrite), n.user(t, "bob", "", n.share, entity.AccessReadWrite)
	pc, cb := n.connected(t, signedIn(alice.Principal, 1), smb("pc", 1))
	cb.SignIn(pc.Session, alice.Principal)
	cached := byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
	cached.Lease, cached.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	if r, err := n.Open(ctx, pc, cached); err != nil || r.Grant == nil || r.Grant.Kind != cached.Want {
		t.Fatalf("alice's open: grant %+v, %v; want reads and handles cached", r.Grant, err)
	}
	his := n.smbClient(t, "other-pc", bob.Principal)
	r, err := n.Open(ctx, his, byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData))
	n.must(t, err)

	yes := true
	target := vfs.Target{H: r.Ref.Handle, Open: &r.Ref}
	w, err := n.SetAttr(ctx, his, target, vfs.AttrChange{WriteThrough: &yes})
	if err != nil || !w.After.Change.Equal(r.File.Change) || !w.After.Modify.Equal(r.File.Modify) {
		t.Errorf("bob's change of his open: ctime %v, mtime %v, %v; want it made and %v, %v kept", w.After.Change, w.After.Modify, err, r.File.Change, r.File.Modify)
	}
	settled(t, n.Filesystem)
	if got := cb.Delivered(); len(got) != 0 {
		t.Errorf("alice's client was called for it: %+v", got)
	}
	for what, c := range map[string]struct {
		t  vfs.Target
		ch vfs.AttrChange
	}{
		"through no open":           {vfs.Target{H: r.Ref.Handle}, vfs.AttrChange{WriteThrough: &yes}},
		"beside a delete in a call": {target, vfs.AttrChange{WriteThrough: &yes, DeleteOnClose: &yes, DeleteNow: true}},
	} {
		if _, err := n.SetAttr(ctx, his, c.t, c.ch); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", what, err)
		}
	}
}
