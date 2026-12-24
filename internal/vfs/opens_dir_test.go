package vfs

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// An open of a directory asking a lease, or an oplock, is granted none,
// whether the directory was there or the open made it, and records no key: a
// file is then leased under the key the directory's open named.
func TestADirectoryIsGrantedNoCachingGrant(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "d", metadata.Dir(0o777))
	n.fs.Create(t, n.fs.Admin, n.fs.Root, "f", metadata.Regular(0o666))
	made := byName(n.fs.Root, "made", vfs.CreateNew, entity.ListDirectory)
	made.Create.Kind, made.Lease = vfs.CreateDir, vfs.LeaseKey{1}
	there := byName(n.fs.Root, "d", vfs.OpenExisting, entity.ListDirectory)
	there.Lease = vfs.LeaseKey{1}
	for what, req := range map[string]vfs.OpenRequest{
		"a lease on a directory":         there,
		"a lease on a directory it made": made,
		"an oplock on a directory":       byName(n.fs.Root, "d", vfs.OpenExisting, entity.ListDirectory),
	} {
		req.Want = openstate.GrantRead | openstate.GrantHandle
		r, err := n.Open(ctx, pc, req)
		if err != nil || r.Grant != nil || !r.File.IsDir() {
			t.Errorf("an open asking %s: grant %+v, %v; want the directory open with none", what, r.Grant, err)
		}
	}
	file := byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
	file.Lease, file.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	if r, err := n.Open(ctx, pc, file); err != nil || r.Grant == nil {
		t.Errorf("a file opened under the key the directories' opens named: grant %+v, %v; want it leased", r.Grant, err)
	}
}

// A persistent open asked on a directory is granted, and is an ordinary one:
// its session's end closes it, with its deny mode, and its reconnect finds no
// open, whether or not it names the lease key.
func TestADirectorysOpenIsNotDurable(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc, other := n.smbClient(t, "pc", alice.Principal), n.smbClient(t, "other-pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	d, _ := n.fs.Create(t, n.fs.Admin, n.fs.Root, "d", metadata.Dir(0o777))
	req := durable(byName(n.fs.Root, "d", vfs.OpenExisting, entity.ListDirectory), 1)
	req.Durability, req.Deny = entity.DurabilityPersistent, entity.AddFile
	req.Lease, req.Want = vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	r, err := n.Open(ctx, pc, req)
	if err != nil {
		t.Fatalf("a persistent open asked on a directory: %v, want it granted", err)
	}
	adding := byName(n.fs.Root, "d", vfs.OpenExisting, entity.AddFile)
	if _, err := n.Open(ctx, other, adding); !errors.Is(err, vfs.ErrShareViolation) {
		t.Fatalf("an open adding files beside one denying it: %v, want ErrShareViolation", err)
	}
	if _, err := n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{}); err != nil {
		t.Fatal(err)
	}
	pc.Session = vfs.SessionRef{ID: 2}
	for what, key := range map[string]vfs.LeaseKey{"with its lease key": {1}, "with no key": {}} {
		back := vfs.OpenRequest{H: d, Reconnect: &r.Ref, CreateID: req.CreateID, Lease: key}
		if _, err := n.Open(ctx, pc, back); !errors.Is(err, &vfs.StateError{Kind: vfs.StateNoReclaim}) {
			t.Errorf("its reconnect %s: %v, want ErrState NoReclaim", what, err)
		}
	}
	if _, err := n.Open(ctx, other, adding); err != nil {
		t.Errorf("an open adding files once the session ended: %v, want the first open closed", err)
	}
}

// A replayed create of a directory naming a lease key answers the open its
// first run made, though that open was recorded under no key, and makes no
// second one.
func TestAReplayedDirectoryCreateAnswersItsOpen(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	req := durable(byName(n.fs.Root, "d", vfs.CreateNew, entity.ListDirectory), 1)
	req.Create.Kind, req.Lease, req.Want = vfs.CreateDir, vfs.LeaseKey{1}, openstate.GrantRead|openstate.GrantHandle
	first, err := n.Open(ctx, pc, req)
	n.must(t, err)
	req.Replay = true
	if again, err := n.Open(ctx, pc, req); err != nil || again.Ref.Open != first.Ref.Open {
		t.Errorf("the replayed create: open %v, %v; want open %v", again.Ref.Open, err, first.Ref.Open)
	}
}

// An open naming a stream is refused before anything is done, and is never
// answered with the file itself: it creates no file, truncates none, and a
// reconnect naming one leaves the file's persistent open to its own reconnect.
func TestAnOpenNamingAStreamIsRefused(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	h := n.create(t, pc, n.fs.Root, "f", vfs.CreateRegular).Handle
	req := durable(byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData|entity.WriteData), 1)
	req.Durability = entity.DurabilityPersistent // kept past its session with no grant
	r, err := n.Open(ctx, pc, req)
	n.must(t, err)
	_, err = n.Write(ctx, pc, r.Ref, 0, []byte("abc"), vfs.Unstable)
	n.must(t, err)
	for what, req := range map[string]vfs.OpenRequest{
		"an open by name":             byName(n.fs.Root, "f", vfs.OpenExisting, entity.ReadData),
		"an open by handle":           {H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData},
		"an overwrite":                byName(n.fs.Root, "f", vfs.Overwrite, entity.WriteData),
		"a create of a new file":      byName(n.fs.Root, "g", vfs.CreateNew, entity.WriteData),
		"an open-or-create of a file": byName(n.fs.Root, "g", vfs.OpenOrCreate, entity.WriteData),
	} {
		req.Stream = []byte("s")
		if _, err := n.Open(ctx, pc, req); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("%s naming a stream: %v, want ErrInvalid", what, err)
		}
	}
	if f, err := n.GetAttr(ctx, pc, h); err != nil || f.Size != 3 {
		t.Errorf("the file after the refused overwrite: size %d, %v; want 3", f.Size, err)
	}
	if _, _, err := n.Lookup(ctx, pc, n.fs.Root, []byte("g")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("the file the refused creates named: %v, want ErrNotFound", err)
	}

	if _, err := n.Disconnect(ctx, pc, pc.Client, pc.Session, vfs.SessionEnd{}); err != nil {
		t.Fatal(err)
	}
	pc.Session = vfs.SessionRef{ID: 2}
	back := vfs.OpenRequest{H: h, Reconnect: &r.Ref, CreateID: req.CreateID, Stream: []byte("s")}
	if _, err := n.Open(ctx, pc, back); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a reconnect naming a stream: %v, want ErrInvalid", err)
	}
	back.Stream = nil
	if got, err := n.Open(ctx, pc, back); err != nil || got.Ref.Open != r.Ref.Open {
		t.Errorf("the file's own reconnect after it: open %v, %v; want open %v", got.Ref.Open, err, r.Ref.Open)
	}
}
