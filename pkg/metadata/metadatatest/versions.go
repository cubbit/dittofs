package metadatatest

import (
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// namespace is the share's first namespace, the one its blocks live in.
func (f *fs) namespace() entity.NamespaceID {
	f.t.Helper()
	for sh, err := range f.s.ControlPlane().Shares(ctx) {
		must(f.t, err)
		if sh.ID == f.share.ID {
			return sh.Namespaces[0].Namespace
		}
	}
	f.t.Fatalf("share %v not listed", f.share.ID)
	return entity.NamespaceID{}
}

// RFC 6 §10.1's Existence.Versions, one row per record that carries a
// version — a live ref's newest, an overwrite record, a committed hole, a
// removal not done, the removal floor — each laid down through the store's
// own calls, and the overwrite row with its record over a live ref, so the
// higher of two sources over one piece wins. A file released and pruned
// answers ErrStale.
func testExistenceVersions(t *testing.T, kvo Opener) {
	const mib = 1 << 20
	v := entity.VersionOf
	type setup struct {
		f    *fs
		file entity.FileID
	}
	exist := func(s setup, ops ...metadata.PendingOp) {
		s.f.t.Helper()
		failed, err := s.f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: s.f.share.ID, File: s.file, Ops: ops}}, nil)
		must(s.f.t, err)
		must(s.f.t, failed[s.file])
	}
	write := func(ver uint64, off, n int64) metadata.PendingOp {
		return metadata.PendingOp{Kind: metadata.OpWrite, Version: v(ver), Extent: entity.ExtentOf(off, off+n)}
	}
	var seq byte
	// commit offloads one 1 MiB chunk per ref, each ref's offset in MiB.
	commit := func(s setup, newest uint64, offs ...int64) {
		s.f.t.Helper()
		seq++
		ns, name := s.f.namespace(), entity.BlockName{0: 0xB1, 31: seq}
		must(s.f.t, s.f.s.Content().Intend(ctx, ns, name, metadata.Intent{Domain: metadata.DomainShard}))
		var chunks []metadata.ChunkAt
		var refs []entity.ChunkRef
		for i, off := range offs {
			h := entity.ChunkHash{0: seq, 31: byte(i)}
			chunks = append(chunks, metadata.ChunkAt{Hash: h, Position: int64(i) * mib, Length: mib})
			refs = append(refs, entity.ChunkRef{Offset: off * mib, Length: mib, Chunk: h, Oldest: v(newest), Newest: v(newest)})
		}
		_, err := s.f.s.Content().Commit(ctx, metadata.BlockCommit{Namespace: ns, Name: name, Size: int64(len(offs)) * mib,
			Chunks: chunks, Files: []metadata.FileCommit{{Share: s.f.share.ID, File: s.file, Refs: refs}}})
		must(s.f.t, err)
	}
	// release unlinks the file and runs a release's phase 1 at ver.
	release := func(s setup, ver uint64) {
		s.f.t.Helper()
		_, err := s.f.s.Namespace().Unlink(ctx, s.f.admin, s.f.root, []byte("data"))
		must(s.f.t, err)
		must(s.f.t, s.f.release(s.file, ver))
	}
	resume := func(s setup) {
		s.f.t.Helper()
		_, err := s.f.s.Content().Resume(ctx, s.f.share.ID, s.file)
		must(s.f.t, err)
	}

	for _, c := range []struct {
		name    string
		lay     func(setup)
		off, n  int64
		want    []metadata.VersionRun
		size    int64
		applied uint64
	}{
		{
			name: "live ref's newest",
			lay: func(s setup) {
				exist(s, write(3, 0, 2*mib))
				commit(s, 3, 0)
			},
			n: 2 * mib, size: 2 * mib, applied: 3,
			want: []metadata.VersionRun{{Length: mib, Version: v(3)}, {Offset: mib, Length: mib}},
		},
		{
			name: "overwrite record over a live ref",
			lay: func(s setup) {
				exist(s, write(1, 0, 2*mib))
				commit(s, 1, 0, 1)
				exist(s, write(4, 0, mib))
			},
			n: 2 * mib, size: 2 * mib, applied: 4,
			want: []metadata.VersionRun{{Length: mib, Version: v(4)}, {Offset: mib, Length: mib, Version: v(1)}},
		},
		{
			name: "committed hole",
			lay: func(s setup) {
				exist(s, metadata.PendingOp{Kind: metadata.OpGrow, Version: v(5), Size: 2 * mib})
			},
			n: 4 * mib, size: 2 * mib, applied: 5,
			want: []metadata.VersionRun{{Length: 2 * mib, Version: v(5)}},
		},
		{
			name: "removal not done",
			lay: func(s setup) {
				exist(s, write(1, 0, 2*mib))
				release(s, 6)
			},
			n:    4 * mib,
			want: []metadata.VersionRun{{Length: 4 * mib, Version: v(6)}},
		},
		{
			name: "removal floor",
			lay: func(s setup) {
				exist(s, write(1, 0, 2*mib))
				must(s.f.t, s.f.s.Existence().Remove(ctx, s.f.share.ID, s.file, 0,
					metadata.RemoveOp{Version: v(2), Kind: entity.RemoveTruncate, Extent: entity.Extent{Offset: mib}}, nil, nil))
				resume(s)
				exist(s, write(3, mib, mib))
			},
			n: 2 * mib, size: 2 * mib, applied: 3,
			want: []metadata.VersionRun{{Length: mib}, {Offset: mib, Length: mib, Version: v(2)}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFS(t, kvo, entity.FoldIdentity)
			_, file := f.create(f.admin, f.root, "data", regular(0o644))
			c.lay(setup{f, file.ID})
			runs, size, applied, err := f.s.Existence().Versions(ctx, f.share.ID, file.ID, c.off, c.n)
			must(t, err)
			if !slices.Equal(runs, c.want) {
				t.Errorf("runs %+v, want %+v", runs, c.want)
			}
			if size != c.size || applied != v(c.applied) {
				t.Errorf("size %d applied %d, want %d and %d", size, applied.Counter(), c.size, c.applied)
			}
		})
	}

	t.Run("released and pruned", func(t *testing.T) {
		f := newFS(t, kvo, entity.FoldIdentity)
		_, file := f.create(f.admin, f.root, "data", regular(0o644))
		s := setup{f, file.ID}
		exist(s, write(1, 0, mib))
		release(s, 2)
		resume(s)
		if _, _, _, err := f.s.Existence().Versions(ctx, f.share.ID, file.ID, 0, mib); !errors.Is(err, entity.ErrStale) {
			t.Errorf("Versions of a released file: %v, want ErrStale", err)
		}
	})
}
