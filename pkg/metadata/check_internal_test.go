package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Check finds a durable open whose index entry is gone, which a new primary
// would never close, and an index entry whose open is gone.
func TestCheckDurableOpenIndex(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(0)
	op := entity.OpenRecord{ID: 7, File: file, Durability: entity.DurabilityPersistent}
	put := func() {
		if err := f.s.Opens().Put(ctx, f.share, op); err != nil {
			t.Fatal(err)
		}
	}
	put()
	if err := f.s.Check(ctx); err != nil {
		t.Fatalf("a consistent store: %v", err)
	}
	for name, key := range map[string][]byte{
		"index entry lost": durableOpenIndexKey(f.share, f.get(file).Shard, file, op.ID),
		"open lost":        openKey(f.share, file, op.ID),
	} {
		if err := f.s.kv.Update(ctx, func(tx kv.Txn) error { return tx.Delete(key) }); err != nil {
			t.Fatal(err)
		}
		if err := f.s.Check(ctx); err == nil {
			t.Errorf("%s: Check found nothing", name)
		}
		put()
	}
}

// Check reads each ref at the offset its key holds: a length that passes the
// largest offset only from there is found, and the error names the offset.
func TestCheckDamagedRef(t *testing.T) {
	for _, tc := range []struct {
		name        string
		off, length int64
		want        string
	}{
		{"end past the largest offset", 500, entity.EndOfFile, "ref extent [500, "},
		{"length zero", 500, 0, "ref at 500 "},
		{"key at the largest offset", entity.EndOfFile, 1, "ref key ending 7fffffffffffffff"},
	} {
		f := newContentFix(t, nil)
		file := f.file(mib)
		if err := f.s.Check(context.Background()); err != nil {
			t.Fatalf("%s: a consistent store: %v", tc.name, err)
		}
		// A zero ref, so its chunk's counts have no say.
		f.plant(file, entity.ChunkRef{Offset: tc.off, Length: tc.length})
		err := f.s.Check(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Check = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

// Check finds each way the namespace's entries and files can disagree, and
// passes a tree holding a hard link across directories, a named stream and a
// file unlinked while open.
func TestCheckNamespace(t *testing.T) {
	ctx := context.Background()
	type tree struct {
		f          *cfix
		root, dir  entity.FileID
		file, gone entity.FileID // file has a name in root and one in dir; gone is unlinked but open
		dirEntry   []byte        // dir's entry in root
		linkInDir  []byte        // file's entry in dir
	}
	build := func(t *testing.T) tree {
		f := newContentFix(t, nil)
		admin, id, root := adminRoot(t, f)
		ns := f.s.Namespace()
		dh, dir, err := ns.Create(ctx, id, root, []byte("d"), Dir(0o755))
		if err != nil {
			t.Fatal(err)
		}
		fh, file, err := ns.Create(ctx, id, root, []byte("a"), Regular(0o644))
		if err != nil {
			t.Fatal(err)
		}
		if err := ns.Link(ctx, id, dh, []byte("b"), fh); err != nil {
			t.Fatal(err)
		}
		_, gone, err := ns.Create(ctx, id, dh, []byte("o"), Regular(0o644))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ns.Unlink(ctx, id, dh, []byte("o"), nil, entity.OpenRecord{ID: 1, File: gone.ID, Client: 1, Principal: admin.Principal}); err != nil {
			t.Fatal(err)
		}
		// Streams have no public create yet, so the stream is written as raw rows.
		stream := entity.File{ID: entity.NewFileID(), Share: f.share, Type: entity.Stream, StreamOf: file.ID, Version: entity.VersionOf(1)}
		if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
			if err := putFile(tx, entity.JournalVersion{}, stream); err != nil {
				return err
			}
			if err := tx.Set(append(streamsPrefix(f.share, file.ID), stream.ID[:]...), encodeEmpty()); err != nil {
				return err
			}
			return chargeFile(tx, f.share, nil, &stream)
		}); err != nil {
			t.Fatal(err)
		}
		tr := tree{f: f, root: dir.Parent, dir: dir.ID, file: file.ID, gone: gone.ID}
		if err := f.s.kv.View(ctx, func(r kv.Reader) error {
			b, err := f.s.bound(r, f.share)
			if err != nil {
				return err
			}
			if tr.dirEntry, err = b.entryKeyFor(f.share, tr.root, []byte("d")); err != nil {
				return err
			}
			tr.linkInDir, err = b.entryKeyFor(f.share, tr.dir, []byte("b"))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return tr
	}

	if err := build(t).f.s.Check(ctx); err != nil {
		t.Fatalf("Check of a consistent tree = %v, want nil", err)
	}

	del := func(t *testing.T, tr tree, ks ...[]byte) {
		if err := tr.f.s.kv.Update(ctx, func(tx kv.Txn) error {
			for _, k := range ks {
				if err := tx.Delete(k); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		plant func(t *testing.T, tr tree)
		want  func(tr tree) string
	}{
		{"a file no entry names, open but with no pending release", func(t *testing.T, tr tree) {
			del(t, tr, releaseKey(tr.f.share, tr.gone), releaseIndexKey(tr.f.share, 0, tr.gone))
		}, func(tr tree) string { return "file " + tr.gone.String() + " has no entry and no pending release" }},
		{"an entry naming no file", func(t *testing.T, tr tree) {
			missing := entity.NewFileID()
			if err := tr.f.s.kv.Update(ctx, func(tx kv.Txn) error {
				return tx.Set(tr.linkInDir, encodeEntry(entity.Entry{Parent: tr.dir, Name: []byte("b"), Child: missing, Type: entity.Regular}))
			}); err != nil {
				t.Fatal(err)
			}
		}, func(tr tree) string { return "entries in [" + tr.dir.String() + "] name file " }},
		{"a hard link's entry lost", func(t *testing.T, tr tree) {
			del(t, tr, tr.linkInDir)
		}, func(tr tree) string { return "file " + tr.file.String() + " has Nlink 2, 1 entries name it" }},
		{"a directory's entry lost", func(t *testing.T, tr tree) {
			del(t, tr, tr.dirEntry)
		}, func(tr tree) string { return "file " + tr.dir.String() + " has Nlink 1, 0 entries name it" }},
		{"a directory whose Parent is not its entry's", func(t *testing.T, tr tree) {
			d := tr.f.get(tr.dir)
			d.Parent = tr.file
			rows(t, tr.f.s, fileKey(tr.f.share, tr.dir), encodeFile(d))
		}, func(tr tree) string {
			return "directory " + tr.dir.String() + " has Parent " + tr.file.String() + ", its entry is in " + tr.root.String()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := build(t)
			c.plant(t, tr)
			err := tr.f.s.Check(ctx)
			if want := c.want(tr); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Check = %v, want an error naming %q", err, want)
			}
		})
	}
}
