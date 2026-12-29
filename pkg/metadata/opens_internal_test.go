package metadata

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// An open of a named stream keeps its base file alive.
// The unlink of the base's last name writes the stream's open durable under
// the stream, indexed in the stream's shard, and its close reports the base
// orphaned only once no open of the base or of any of its streams is left.
// Streams have no public create yet, so the stream is written as raw rows.
func TestStreamOpenKeepsBaseAlive(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	admin, id, root := adminRoot(t, f)
	_, base, err := f.s.Namespace().Create(ctx, id, root, []byte("a"), NewFile{Type: entity.Regular, Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	stream := entity.File{ID: entity.NewFileID(), Share: f.share, Shard: 7, Type: entity.Stream, StreamOf: base.ID, Version: entity.VersionOf(1)}
	rows(t, f.s, fileKey(f.share, stream.ID), encodeFile(stream), append(streamsPrefix(f.share, base.ID), stream.ID[:]...), encodeEmpty())

	onStream := entity.OpenRecord{ID: 1, File: stream.ID, Client: 1, Principal: admin.Principal}
	onBase := entity.OpenRecord{ID: 2, File: base.ID, Client: 1, Principal: admin.Principal}
	if _, err := f.s.Namespace().Unlink(ctx, id, root, []byte("a"), nil, onStream, onBase); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.Opens().Of(ctx, f.share, stream.ID); err != nil || len(got) != 1 || got[0].ID != onStream.ID {
		t.Fatalf("the stream's durable opens after the base's unlink: %+v, %v", got, err)
	}
	var indexed []DurableOpen
	for d, err := range f.s.Opens().Durable(ctx, f.share, stream.Shard) {
		if err != nil {
			t.Fatal(err)
		}
		indexed = append(indexed, d)
	}
	if len(indexed) != 1 || indexed[0] != (DurableOpen{File: stream.ID, Open: onStream.ID}) {
		t.Errorf("the stream's shard's index: %+v", indexed)
	}

	closeOpen := func(file entity.FileID, op entity.OpenRecord, want Orphaned) {
		t.Helper()
		if got, err := f.s.Opens().Delete(ctx, f.share, file, op.ID); err != nil || got != want {
			t.Fatalf("closing open %d: orphaned %v, %v; want %v", op.ID, got, err, want)
		}
	}
	closeOpen(stream.ID, onStream, Orphaned{}) // the base's open still holds it
	again := entity.OpenRecord{ID: 3, File: stream.ID, Client: 1, Principal: admin.Principal}
	if err := f.s.Opens().Put(ctx, f.share, again); err != nil {
		t.Fatal(err)
	}
	closeOpen(base.ID, onBase, Orphaned{}) // the stream's open still holds it
	closeOpen(stream.ID, again, Orphaned{File: base.ID})
}

// A rename writes the records of the moved file's streams with it, each under
// its own stream and in the stream's shard, and takes none of the opens of the
// file it replaces for one, which would free a file still open.
func TestARenameWritesItsStreamsOpens(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	admin, id, root := adminRoot(t, f)
	ns := f.s.Namespace()
	_, base, err := ns.Create(ctx, id, root, []byte("a"), NewFile{Type: entity.Regular, Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	_, replaced, err := ns.Create(ctx, id, root, []byte("b"), NewFile{Type: entity.Regular, Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	stream := entity.File{ID: entity.NewFileID(), Share: f.share, Shard: replaced.Shard ^ 1, Type: entity.Stream, StreamOf: base.ID, Version: entity.VersionOf(1)}
	rows(t, f.s, fileKey(f.share, stream.ID), encodeFile(stream), append(streamsPrefix(f.share, base.ID), stream.ID[:]...), encodeEmpty())
	op := entity.OpenRecord{ID: 1, File: stream.ID, Client: 1, Principal: admin.Principal, Name: []byte("b")}
	onReplaced := entity.OpenRecord{ID: 2, File: replaced.ID, Client: 1, Principal: admin.Principal}
	if out, err := ns.Rename(ctx, id, root, []byte("a"), root, []byte("b"), nil, op, onReplaced); err != nil || out != (Orphaned{File: replaced.ID}) {
		t.Fatalf("the rename: orphaned %v, %v; want the file it replaced", out, err)
	}
	if got, err := f.s.Opens().Of(ctx, f.share, stream.ID); err != nil || len(got) != 1 || string(got[0].Name) != "b" {
		t.Errorf("the stream's record after the rename: %+v, %v; want b", got, err)
	}
	var indexed []DurableOpen
	for d, err := range f.s.Opens().Durable(ctx, f.share, stream.Shard) {
		if err != nil {
			t.Fatal(err)
		}
		indexed = append(indexed, d)
	}
	if want := (DurableOpen{File: stream.ID, Open: op.ID}); len(indexed) != 1 || indexed[0] != want {
		t.Errorf("the stream's shard's index: %+v, want %+v alone", indexed, want)
	}
}

// The last close of a base file's open and the last close of its stream's
// open, committing concurrently: one of them names the base orphaned,
// though the two touch only their own file's keys.
func TestStreamAndBaseLastClosesRace(t *testing.T) {
	var h *holdKV
	f := newContentFix(t, func(db kv.KV) kv.KV { h = &holdKV{KV: db}; return h })
	ctx := context.Background()
	admin, id, root := adminRoot(t, f)
	_, base, err := f.s.Namespace().Create(ctx, id, root, []byte("a"), NewFile{Type: entity.Regular, Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	stream := entity.File{ID: entity.NewFileID(), Share: f.share, Shard: 7, Type: entity.Stream, StreamOf: base.ID, Version: entity.VersionOf(1)}
	rows(t, f.s, fileKey(f.share, stream.ID), encodeFile(stream), append(streamsPrefix(f.share, base.ID), stream.ID[:]...), encodeEmpty())
	onStream := entity.OpenRecord{ID: 1, File: stream.ID, Client: 1, Principal: admin.Principal, Durability: entity.DurabilityPersistent}
	onBase := entity.OpenRecord{ID: 2, File: base.ID, Client: 1, Principal: admin.Principal, Durability: entity.DurabilityPersistent}
	if _, err := f.s.Namespace().Unlink(ctx, id, root, []byte("a"), nil, onStream, onBase); err != nil {
		t.Fatal(err)
	}

	var fromStream, fromBase Orphaned
	var eb error
	h.mu.Lock()
	h.hook = func() { fromBase, eb = f.s.Opens().Delete(ctx, f.share, base.ID, onBase.ID) }
	h.mu.Unlock()
	fromStream, es := f.s.Opens().Delete(ctx, f.share, stream.ID, onStream.ID)
	if es != nil || eb != nil {
		t.Fatalf("the closes: %v, %v", es, eb)
	}
	if fromStream == (Orphaned{}) && fromBase == (Orphaned{}) {
		t.Fatal("neither last close named the base orphaned")
	}
}

// An unlink's opens are of the file or of its named streams: an open of any
// other file, existing or gone, is a caller's error, refused before the
// name goes.
func TestUnlinkRefusesAnUnrelatedOpen(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	admin, id, root := adminRoot(t, f)
	if _, _, err := f.s.Namespace().Create(ctx, id, root, []byte("a"), NewFile{Type: entity.Regular, Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	_, other, err := f.s.Namespace().Create(ctx, id, root, []byte("b"), NewFile{Type: entity.Regular, Mode: 0o644})
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]entity.FileID{"another file's": other.ID, "a missing file's": entity.NewFileID()} {
		op := entity.OpenRecord{ID: 1, File: file, Client: 1, Principal: admin.Principal}
		if _, err := f.s.Namespace().Unlink(ctx, id, root, []byte("a"), nil, op); !isInvalid(err) {
			t.Errorf("an unlink carrying %s open: %v", name, err)
		}
	}
	if _, _, err := f.s.Namespace().Lookup(ctx, id, root, []byte("a")); err != nil {
		t.Errorf("the name after the refused unlinks: %v", err)
	}
}

// adminRoot makes a privileged administrator of f's share and returns it,
// its identity and the share's root.
func adminRoot(t *testing.T, f *cfix) (entity.User, entity.Identity, entity.Handle) {
	t.Helper()
	ctx := context.Background()
	cp := f.s.ControlPlane()
	admin := entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: entity.NewPrincipalID()}, Name: "admin"}
	if _, err := cp.PutUser(ctx, admin, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetGrant(ctx, entity.ShareGrant{Share: f.share, Principal: admin.Principal, Access: entity.AccessAdmin}, 0); err != nil {
		t.Fatal(err)
	}
	id := entity.Identity{Principal: admin.Principal, Privileged: true}
	root, _, err := f.s.Files().Root(ctx, id, f.share)
	if err != nil {
		t.Fatal(err)
	}
	return admin, id, root
}
