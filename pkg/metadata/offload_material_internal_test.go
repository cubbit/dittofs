package metadata

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// The commit's reads of key records run over every backend contentBackends
// holds, since the conflict is the store's property (RFC 6 §5.4).
func forBackends(t *testing.T, run func(t *testing.T, open contentFixOpener)) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) { run(t, b.open) })
	}
}

// The straddling layout's offsets: block A's one chunk over [0, 1 MiB),
// block B's two over [0, straddle) and [straddle, 2 MiB).
const straddle = 768 << 10

// sealed is the transform ID underKey's census names; the store reads only
// its material, so any ID serves.
const sealed = 2

// underKey is the census of a block encrypted under data key id.
func underKey(id string) []entity.Encoding {
	return []entity.Encoding{{Transform: sealed, Version: 1, Applied: true, Material: []entity.MaterialRef{{Kind: "data-key", ID: id}}}}
}

// dropRecord deletes data key id's record, as no provider does, bypassing
// the key-record view's guard on purpose, so the store is left naming
// material it has no record of.
func (f *cfix) dropRecord(id string) {
	f.t.Helper()
	if err := f.s.kv.Update(context.Background(), func(tx kv.Txn) error {
		return tx.Delete(keyRecordKey(f.ns, keys.KeyData, []byte(id)))
	}); err != nil {
		f.t.Fatal(err)
	}
}

// hold makes the next Update run hook after its function and before its
// commit, so hook's own transaction commits after the held one's snapshot.
func hold(h *holdKV, hook func()) {
	h.mu.Lock()
	h.hook = hook
	h.mu.Unlock()
}

// markDestroyed marks data key id's record destroyed, as a destroy does.
func (f *cfix) markDestroyed(id string) {
	f.t.Helper()
	f.recordKeys(underKey(id), "destroyed")
}

// intend records name's put intent.
func (f *cfix) intend(name entity.BlockName) {
	f.t.Helper()
	if err := f.s.Content().Intend(context.Background(), f.ns, name, Intent{Domain: DomainShard}); err != nil {
		f.t.Fatal(err)
	}
}

// commitUnder commits block name under encs, its intent already recorded.
func (f *cfix) commitUnder(name entity.BlockName, file entity.FileID, encs []entity.Encoding, chunks []ChunkAt, refs ...entity.ChunkRef) (CommitResult, error) {
	return f.s.Content().Commit(context.Background(), BlockCommit{Namespace: f.ns, Name: name, Size: 4 * mib, Chunks: chunks,
		Files: []FileCommit{{Share: f.share, File: file, Refs: refs}}, Encodings: encs})
}

// refusedWhole checks a refused commit of block name wrote nothing: no block
// record, no chunk record for h, no ref of file, and its intent kept for the
// caller's abandon.
func (f *cfix) refusedWhole(name entity.BlockName, h entity.ChunkHash, file entity.FileID) {
	f.t.Helper()
	if _, ok := f.block(name); ok {
		f.t.Errorf("Block(%s) recorded by a refused commit", name)
	}
	if _, ok := f.chunkRec(h); ok {
		f.t.Errorf("chunk %s recorded by a refused commit", h)
	}
	if refs := f.refs(file); len(refs) != 0 {
		f.t.Errorf("refs %+v written by a refused commit", refs)
	}
	var kept bool
	_ = f.s.kv.View(context.Background(), func(r kv.Reader) error {
		_, kept, _ = get(r, intentKey(f.ns, name))
		return nil
	})
	if !kept {
		f.t.Errorf("intent of %s consumed by a refused commit, want it kept for the abandon", name)
	}
}

// RFC 8 §10.4, R42: a block whose encodings name a material whose key record
// is marked destroyed is refused as ErrCommitUnderDestroyedMaterial naming
// it, and nothing of it is written. The destroyed material sits in the
// block's second encoding, so a commit reading only the first lands; after
// a material with no record, so a commit stopping at the first unreadable
// one is refused as inconsistent instead.
func TestCommitRefusesDestroyedMaterial(t *testing.T) {
	cases := []struct {
		name  string
		first entity.Encoding
	}{
		{"after an encoding naming none", entity.Encoding{Transform: 1, Version: 1}},
		{"after a material with no record", underKey("unknown")[0]},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forBackends(t, func(t *testing.T, open contentFixOpener) {
				f := open(t, nil)
				file, a, name := f.file(mib), chunk(1), f.name()
				f.markDestroyed("k1")
				f.intend(name)
				_, err := f.commitUnder(name, file, []entity.Encoding{c.first, underKey("k1")[0]}, carry(a), ref(0, mib, a, 1, 1))
				if !errors.Is(err, ErrCommitUnderDestroyedMaterial) || !strings.Contains(err.Error(), `"k1"`) {
					t.Fatalf("commit under destroyed k1: err %v, want ErrCommitUnderDestroyedMaterial naming k1", err)
				}
				f.refusedWhole(name, a, file)
			})
		})
	}
}

// RFC 6 §5.4, R42, R43: a destroy that commits after the commit's snapshot
// and before its commit aborts it on the tracked read, and its retry reads the
// mark and is refused. An untracked read lands the block.
func TestCommitAbortsOnADestroyAfterItsSnapshot(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		var h *holdKV
		f := open(t, func(db kv.KV) kv.KV { h = &holdKV{KV: db}; return h })
		file, a, name := f.file(mib), chunk(1), f.name()
		f.recordKeys(underKey("k1"), "current")
		f.intend(name)
		hold(h, func() { f.markDestroyed("k1") })
		_, err := f.commitUnder(name, file, underKey("k1"), carry(a), ref(0, mib, a, 1, 1))
		if !errors.Is(err, ErrCommitUnderDestroyedMaterial) {
			t.Fatalf("commit raced by a destroy: err %v, want ErrCommitUnderDestroyedMaterial on the retry", err)
		}
		f.refusedWhole(name, a, file)
	})
}

// R43's second half: a destroy ordered after the commit finds the block
// committed, and it stays live with its refs; clearing the extents' bits is
// the engine's.
func TestADestroyAfterTheCommitLeavesTheBlock(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		f := open(t, nil)
		file, a, name := f.file(mib), chunk(1), f.name()
		f.recordKeys(underKey("k1"), "current")
		f.intend(name)
		if _, err := f.commitUnder(name, file, underKey("k1"), carry(a), ref(0, mib, a, 1, 1)); err != nil {
			t.Fatalf("commit under current k1: %v", err)
		}
		f.markDestroyed("k1")
		if blk, ok := f.block(name); !ok || blk.State != entity.BlockLive {
			t.Errorf("Block(%s) after a later destroy: %+v, found %v; want it live", name, blk, ok)
		}
		if refs := f.refs(file); len(refs) != 1 || refs[0].Chunk != a {
			t.Errorf("refs after a later destroy %+v, want the one ref of %s", refs, a)
		}
		f.checkCounts()
	})
}

// R47 and RFC 8 §10.4's decision: a commit refuses only on a record marked
// destroyed. A key lost but not declared, its record in any other state,
// commits.
func TestCommitLandsUnderUndeclaredLoss(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		for _, state := range []string{"current", "retiring", "retired"} {
			f := open(t, nil)
			file, a, name := f.file(mib), chunk(1), f.name()
			f.recordKeys(underKey("lost"), state)
			f.intend(name)
			if _, err := f.commitUnder(name, file, underKey("lost"), carry(a), ref(0, mib, a, 1, 1)); err != nil {
				t.Errorf("commit under a %s record of a lost key: %v, want it to land", state, err)
			}
		}
	})
}

// D11's decision: a material the encodings name with no key record refuses
// the commit as ErrInconsistent, writing nothing.
func TestCommitRefusesMaterialWithNoRecord(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		f := open(t, nil)
		file, a, name := f.file(mib), chunk(1), f.name()
		f.intend(name)
		_, err := f.commitUnder(name, file, underKey("unknown"), carry(a), ref(0, mib, a, 1, 1))
		if !errors.Is(err, ErrInconsistent) || errors.Is(err, ErrCommitUnderDestroyedMaterial) || !strings.Contains(err.Error(), `"unknown"`) {
			t.Fatalf("commit naming a material with no record: err %v, want ErrInconsistent naming it", err)
		}
		f.refusedWhole(name, a, file)
	})
}

// RFC 8 E11, R51, D15: block A is live under data key k1, now destroyed; a
// commit of block B under k2 carrying A's two chunks lands with both chunk
// records repointed to B, so the lookup of B's refs resolves B, A retires
// once both its counted chunks leave, and the result names only k2. k1's
// record missing is judged the same. With k1 live the chunks stay A's and
// the result names both. A commit reading only B's encodings adopts A's
// unreadable copies. Both blocks also carry a chunk no ref counts, which
// moves to B too but takes nothing from A's live count.
func TestCommitRepointsAChunkFromABlockUnderDestroyedMaterial(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		for _, k1 := range []string{"destroyed", "missing", "live"} {
			destroyed := k1 != "live"
			f := open(t, nil)
			fa, fb, c, c2, idle := f.file(mib), f.file(mib), chunk(1), chunk(2), chunk(4)
			refs := []entity.ChunkRef{ref(0, mib/2, c, 1, 1), ref(mib/2, mib/2, c2, 1, 1)}
			f.recordKeys(slices.Concat(underKey("k1"), underKey("k2")), "current")
			a, b := f.name(), f.name()
			f.intend(a)
			if _, err := f.commitUnder(a, fa, underKey("k1"), carry(c, c2, idle), refs...); err != nil {
				t.Fatalf("commit A: %v", err)
			}
			switch k1 {
			case "destroyed":
				f.markDestroyed("k1")
			case "missing":
				f.dropRecord("k1")
			}
			f.intend(b)
			res, err := f.commitUnder(b, fb, underKey("k2"), carry(c, c2, idle), refs...)
			if err != nil {
				t.Fatalf("commit B, k1 %s: %v", k1, err)
			}
			owner, wantMaterials := a, []string{"k1", "k2"}
			if destroyed {
				owner, wantMaterials = b, []string{"k2"}
			}
			for _, h := range []entity.ChunkHash{c, c2, idle} {
				if rec, _ := f.chunkRec(h); rec.Block != owner {
					t.Errorf("k1 %s: chunk %x's record names %s, want %s", k1, h[31], rec.Block, owner)
				}
			}
			s := f.spans(fb, 0, mib)
			if len(s) != len(refs) {
				t.Errorf("k1 %s: lookup of B's refs %+v, want %d spans", k1, s, len(refs))
			}
			for _, sp := range s {
				if sp.Loc.Block != owner {
					t.Errorf("k1 %s: lookup of B's refs %+v, want each resolving %s", k1, s, owner)
				}
			}
			var got []string
			for _, m := range res.Materials {
				got = append(got, m.ID)
			}
			if !slices.Equal(got, wantMaterials) {
				t.Errorf("k1 %s: CommitResult.Materials %v, want %v", k1, got, wantMaterials)
			}
			if blk, _ := f.block(a); destroyed != (blk.State == entity.BlockRetired) {
				t.Errorf("k1 %s: block A %v with live %d, want retired %v", k1, blk.State, blk.Live, destroyed)
			}
			f.checkCounts()
		}
	})
}

// straddled is the straddling layout of D17: block A under k1 with one chunk
// over [0, 1 MiB) at version 5, and block B under k2 at version 5 with two
// chunks over [0, 768 KiB) and [768 KiB, 2 MiB), neither A's. prepare runs
// between A's commit and B's, and arm just before B's commit.
type straddled struct {
	f    *cfix
	file entity.FileID
	a, b entity.BlockName
	c1   entity.ChunkHash
	res  CommitResult
	err  error
}

func straddleOver(t *testing.T, f *cfix, aRef entity.ChunkRef, newest uint64, prepare, arm func(*straddled)) *straddled {
	t.Helper()
	s := &straddled{f: f, file: f.file(2 * mib), a: f.name(), b: f.name(), c1: chunk(1)}
	f.recordKeys(slices.Concat(underKey("k1"), underKey("k2")), "current")
	f.intend(s.a)
	if _, err := f.commitUnder(s.a, s.file, underKey("k1"), carry(s.c1), aRef); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	if prepare != nil {
		prepare(s)
	}
	c2, c3 := chunk(2), chunk(3)
	chunks := []ChunkAt{{Hash: c2, Position: 0, Length: straddle}, {Hash: c3, Position: straddle, Length: 2*mib - straddle}}
	f.intend(s.b)
	if arm != nil {
		arm(s)
	}
	s.res, s.err = f.commitUnder(s.b, s.file, underKey("k2"), chunks,
		ref(0, straddle, c2, newest, newest), ref(straddle, 2*mib-straddle, c3, newest, newest))
	return s
}

// resolves checks the lookup over [0, 1 MiB) is carved spans of block want
// alone, tiling the range.
func (s *straddled) resolves(t *testing.T, want entity.BlockName, what string) {
	t.Helper()
	var end int64
	for _, sp := range s.f.spans(s.file, 0, mib) {
		if sp.Class != entity.Carved || sp.Loc.Block != want || sp.Offset != end {
			t.Errorf("%s: span %+v over [0, 1 MiB) resolves %s from %d, want only %s from %d", what, sp.Extent, sp.Loc.Block, sp.Offset, want, end)
		}
		end = sp.End()
	}
	if end != mib {
		t.Errorf("%s: spans over [0, 1 MiB) end at %d, want %d", what, end, mib)
	}
}

// RFC 6 §4.4, R54, D17: a re-offer at A's own newest over A's ref, A under
// destroyed k1, replaces A's ref even where B carries none of A's chunk: B
// lands, the lookup over [0, 1 MiB) resolves only B, and A's chunk loses its
// count. With k1 live the same commit keeps A's ref over [0, 1 MiB). A kept
// ref's block never read keeps A's unreadable ref and reports it offloaded.
func TestCommitReplacesAKeptRefUnderDestroyedMaterial(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		for _, destroyed := range []bool{true, false} {
			f := open(t, nil)
			s := straddleOver(t, f, ref(0, mib, chunk(1), 5, 5), 5, func(s *straddled) {
				if destroyed {
					f.markDestroyed("k1")
				}
			}, nil)
			if s.err != nil {
				t.Fatalf("commit B, k1 destroyed %v: %v", destroyed, s.err)
			}
			if got := s.res.Files[s.file]; !slices.Equal(got, []entity.Extent{entity.ExtentOf(0, 2*mib)}) {
				t.Errorf("k1 destroyed %v: reported %v, want [0, 2 MiB)", destroyed, got)
			}
			rec, _ := f.chunkRec(s.c1)
			if destroyed {
				s.resolves(t, s.b, "k1 destroyed")
				if rec.Refcount != 0 {
					t.Errorf("A's chunk count %d after its ref was replaced, want 0", rec.Refcount)
				}
			} else {
				s.resolves(t, s.a, "k1 live")
				if rec.Refcount == 0 {
					t.Error("k1 live: A's chunk lost its count, want A's ref kept")
				}
			}
			f.checkCounts()
		}
	})
}

// RFC 6 §5.4, R54: k1 marked destroyed by another transaction after B's
// commit read its snapshot aborts B's commit on the tracked read of the kept
// ref's block's key record; its retry replaces A's ref.
func TestCommitAbortsOnADestroyOfAKeptRefsBlock(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		var h *holdKV
		f := open(t, func(db kv.KV) kv.KV { h = &holdKV{KV: db}; return h })
		s := straddleOver(t, f, ref(0, mib, chunk(1), 5, 5), 5, nil, func(s *straddled) {
			hold(h, func() { f.markDestroyed("k1") })
		})
		if s.err != nil {
			t.Fatalf("commit B raced by k1's destroy: %v", s.err)
		}
		s.resolves(t, s.b, "k1 destroyed after B's snapshot")
		f.checkCounts()
	})
}

// RFC 6 §4.4, M10, D17: A's ref over [0, 1 MiB) spans versions [3, 7] under
// destroyed k1; a stale pass at version 5 is refused as live over A's ref,
// which still covers the range, and reports nothing there. Replacing on any
// version inside the range serves version 5's bytes where 7's were.
func TestCommitRefusesAStalePassOverAKeptRefUnderDestroyedMaterial(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		f := open(t, nil)
		s := straddleOver(t, f, ref(0, mib, chunk(1), 3, 7), 5, func(s *straddled) { f.markDestroyed("k1") }, nil)
		if s.err != nil {
			t.Fatalf("commit B: %v", s.err)
		}
		s.resolves(t, s.a, "a stale pass")
		if got := s.res.Files[s.file]; !slices.Equal(got, []entity.Extent{entity.ExtentOf(mib, 2*mib)}) {
			t.Errorf("reported %v, want [1 MiB, 2 MiB) alone", got)
		}
		f.checkCounts()
	})
}

// D17's decision: a kept ref's block whose key record is missing, deleted
// rather than marked, is judged as destroyed: B lands and replaces A's ref.
// Refusing it as the commit's own missing record is refused wedges every
// re-offer of the file.
func TestCommitReplacesAKeptRefWhoseKeyRecordIsMissing(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		f := open(t, nil)
		s := straddleOver(t, f, ref(0, mib, chunk(1), 5, 5), 5, func(*straddled) { f.dropRecord("k1") }, nil)
		if s.err != nil {
			t.Fatalf("commit B over A, A's record missing: %v", s.err)
		}
		s.resolves(t, s.b, "A's key record missing")
		f.checkCounts()
	})
}

// A ref of a chunk the block does not carry, whose record names block A
// under destroyed k1, is refused whole: B lands its own ref alone, reports
// only it, and the lookup over the refused ref's range finds no carved span.
// k1's record missing is judged the same. With k1 live the ref adopts A's
// copy and the result names k1.
func TestCommitRefusesARefOfAnUncarriedChunkUnderDestroyedMaterial(t *testing.T) {
	forBackends(t, func(t *testing.T, open contentFixOpener) {
		for _, k1 := range []string{"destroyed", "missing", "live"} {
			f := open(t, nil)
			fa, fb, c1, c2 := f.file(mib), f.file(2*mib), chunk(1), chunk(2)
			f.recordKeys(slices.Concat(underKey("k1"), underKey("k2")), "current")
			a, b := f.name(), f.name()
			f.intend(a)
			if _, err := f.commitUnder(a, fa, underKey("k1"), carry(c1), ref(0, mib, c1, 1, 1)); err != nil {
				t.Fatalf("commit A: %v", err)
			}
			switch k1 {
			case "destroyed":
				f.markDestroyed("k1")
			case "missing":
				f.dropRecord("k1")
			}
			f.intend(b)
			res, err := f.commitUnder(b, fb, underKey("k2"), carry(c2), ref(0, mib, c2, 1, 1), ref(mib, mib, c1, 1, 1))
			if err != nil {
				t.Fatalf("commit B, k1 %s: %v", k1, err)
			}
			wantFiles, wantMaterials, wantCarved := []entity.Extent{entity.ExtentOf(0, 2*mib)}, []string{"k1", "k2"}, true
			if k1 != "live" {
				wantFiles, wantMaterials, wantCarved = []entity.Extent{entity.ExtentOf(0, mib)}, []string{"k2"}, false
			}
			if got := res.Files[fb]; !slices.Equal(got, wantFiles) {
				t.Errorf("k1 %s: reported %v, want %v", k1, got, wantFiles)
			}
			var got []string
			for _, m := range res.Materials {
				got = append(got, m.ID)
			}
			if !slices.Equal(got, wantMaterials) {
				t.Errorf("k1 %s: CommitResult.Materials %v, want %v", k1, got, wantMaterials)
			}
			if s := f.spans(fb, 0, mib); len(s) != 1 || s[0].Class != entity.Carved || s[0].Loc.Block != b {
				t.Errorf("k1 %s: lookup of B's own ref %+v, want one carved span resolving %s", k1, s, b)
			}
			spans := f.spans(fb, mib, mib)
			if len(spans) == 0 {
				t.Errorf("k1 %s: lookup over [1 MiB, 2 MiB) yields no span", k1)
			}
			for _, sp := range spans {
				if carved := sp.Class == entity.Carved; carved != wantCarved || carved && sp.Loc.Block != a {
					t.Errorf("k1 %s: span %+v over [1 MiB, 2 MiB) class %v resolving %s, want carved %v from %s", k1, sp.Extent, sp.Class, sp.Loc.Block, wantCarved, a)
				}
			}
			f.checkCounts()
		}
	})
}
