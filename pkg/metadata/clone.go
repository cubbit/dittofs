package metadata

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// ErrCrossNamespace is a clone whose destination's share does not count
// content in every namespace the source's share does: its refs could not
// adopt their chunks, and the client copies the bytes itself.
var ErrCrossNamespace = errors.New("metadata: clone across namespaces")

// Clone applies phase 1 of a clone, after the destination's pending
// existence below it. In one transaction, O(1) keys whatever the source
// holds, it removes the destination extent as a deallocate does, so the
// content there older than the clone is masked, but writes no merged hole;
// records the whole extent as existing; grows the destination to cover it;
// writes the clone's removal record with its spec; and writes a durable open
// of the source, which keeps the source from release until the clone is
// done. Resume then adopts the source's carved refs, re-versioned at the
// clone's version, and writes its holes as the destination's. Every refusal —
// an overlapping clone within one file, a source extent past its size or
// under a clone of its own not done, a clone across namespaces — comes
// before anything changes. A clone at or below applied was applied before,
// and a replay changes nothing.
//
// pending is the destination's operations the journal holds and the store
// has not recorded, the copies aside, which Copied covers. Those below the
// clone are committed before it, as a commit would. Those above it, outside
// the extent, are committed after it in the same transaction, phase 1
// having left applied at the clone's version, and applied is then raised
// to Copied, so a later commit of one would be skipped as applied. A replay,
// the clone already applied, commits those of them above applied, as a
// commit would, and leaves applied otherwise as it is. One at the clone's
// version is refused, before anything changes.
//
// The transaction reads its own writes: the commit after phase 1 reads the
// File and the removal record phase 1 wrote.
//
// decision: a write outside the extent staged on the destination while the
// clone runs is recorded by phase 1 itself, after the clone, rather than the
// engine refusing such writes until phase 1, which would hold a whole file's
// writes behind a clone of one extent. Withdraw it if a clone ever leaves
// applied below its copies' newest version.
//
// ponytail: the operations above the clone are applied in phase 1's one
// transaction outside the key budget K, so many such writes during one clone
// grow it past K. Split them into commits after phase 1 if a clone's
// transaction is refused for size.
//
// Until the clone is done, a covering lookup over the destination extent
// answers ErrDelay rather than a half-copied extent, and the engine answers
// a write into it ErrDelay, so no destination write lands where a batch
// writes a hole.
//
// decision: phase 1 charges the whole extent and each batch gathers the
// bytes of the source holes it writes in the removal's charge, which the
// transaction that sets done takes off, so the destination's Charged and its
// usage read high, by the source's hole bytes in the extent, until the clone
// is done. Lowering them in phase 1 would read every source hole in one
// transaction, the O(holes) cost the batches exist to avoid. Revisit if a
// quota check against that transient excess refuses writes in practice.
func (e Existence) Clone(ctx context.Context, op CloneOp, pending []PendingOp) error {
	sp := op.Spec
	if sp.Len <= 0 || sp.SrcOff < 0 || sp.DstOff < 0 {
		return merrs.NewInvalidArgumentError("a clone of nothing")
	}

	if sp.Len > entity.EndOfFile-max(sp.SrcOff, sp.DstOff) {
		return merrs.NewInvalidArgumentError("a clone past the largest offset")
	}
	if sp.SrcShare == op.Share && sp.Src == op.File &&
		entity.ExtentOf(sp.SrcOff, sp.SrcOff+sp.Len).Overlaps(entity.ExtentOf(sp.DstOff, sp.DstOff+sp.Len)) {
		return merrs.NewInvalidArgumentError("a clone overlapping itself")
	}
	var below, above []PendingOp
	for _, p := range pending {
		if p.Version == op.Version {
			return merrs.NewInvalidArgumentError("an operation at the clone's version")
		}
		if p.Version.Less(op.Version) {
			below = append(below, p)
		} else {
			above = append(above, p)
		}
	}
	if len(below) > 0 {
		failed, err := e.Commit(ctx, []PendingExistence{{Share: op.Share, File: op.File, Epoch: op.Epoch, Ops: below}}, nil)
		if err != nil {
			return err
		}
		if err := failed[op.File]; err != nil {
			return err
		}
	}
	hold, err := e.s.NextID(ctx, IDOpen)
	if err != nil {
		return err
	}
	return e.s.kv.Update(ctx, func(tx kv.Txn) error {
		ran, err := clonePhase1(tx, op, e.s.k, entity.OpenID(hold))
		if err != nil {
			return err
		}
		if len(above) > 0 {
			p := PendingExistence{Share: op.Share, File: op.File, Epoch: op.Epoch, Ops: above}
			if _, _, err := commitExistence(tx, p, 0, math.MaxInt, true); err != nil {
				if ff, ok := err.(fileFailure); ok {
					return ff.err
				}
				return err
			}
		}
		if !ran {
			return nil // a replay: the copies were recorded with the clone
		}
		f, err := fileIn(tx, op.Share, op.File)
		if err != nil || !f.Applied.Less(op.Copied) {
			return err
		}
		// Phase 1 raised the Version past Copied already.
		f.Applied = op.Copied
		return putFile(tx, f.Version, f)
	})
}

// clonePhase1 applies the clone's first phase, holding its source with a
// durable open under the ID hold, and leaves applied at the clone's version,
// the Version already past Copied. It reports whether it applied it: a clone
// at or below applied changes nothing.
func clonePhase1(tx kv.Txn, op CloneOp, k int, hold entity.OpenID) (bool, error) {
	sp, share, file := op.Spec, op.Share, op.File
	if err := rewriteFences(tx, share, file, op.Epoch); err != nil {
		return false, err
	}
	f, err := fileIn(tx, share, file)
	if err != nil {
		return false, err
	}
	if !f.Applied.Less(op.Version) {
		return false, nil // applied before, its source perhaps gone since
	}
	if err := destinationFree(tx, share, file); err != nil {
		return false, err
	}
	before := f
	// Tracked, so a removal marking the source's share conflicts with the
	// hold this writes on its file, in either commit order.
	if err := liveShare(tx, sp.SrcShare); err != nil {
		return false, err
	}
	src, err := fileIn(tx, sp.SrcShare, sp.Src)
	if err != nil {
		return false, err
	}
	if sp.SrcOff+sp.Len > src.Size {
		return false, merrs.NewInvalidArgumentError("a clone past the source's end of file")
	}
	if err := sameNamespaces(tx, sp.SrcShare, share); err != nil {
		return false, err
	}
	if err := noCloneOver(tx, sp.SrcShare, sp.Src, entity.ExtentOf(sp.SrcOff, sp.SrcOff+sp.Len)); err != nil {
		return false, err
	}
	ms, err := masksOf(tx, share, file)
	if err != nil {
		return false, err
	}
	ext := entity.ExtentOf(sp.DstOff, sp.DstOff+sp.Len)
	was := f.Version
	credit := false
	if live := ext.Intersect(entity.Extent{Length: f.Size}); !live.IsEmpty() {
		var charged int64
		if charged, credit, err = chargedIn(tx, share, file, f, ms, live, k, false); err != nil {
			return false, err
		}
		f.Charged -= charged
		back, err := narrowStraddlers(tx, share, file, f, ms, live, true)
		if err != nil {
			return false, err
		}
		f.Charged += back
	} else if ext.Offset > f.Size {
		if err := gapHole(tx, share, &f, ms, ext.Offset, op.Version); err != nil {
			return false, err
		}
	}
	// The destination exists over the whole extent; phase 2 writes the
	// source's holes there and gathers their bytes in the removal's charge.
	// No batch writes the File, so its hole span is raised to the longest
	// hole a batch can write inside the extent, now.
	f.Charged += ext.Length
	f.MaxSpan = max(f.MaxSpan, ext.Length)
	f.Size = max(f.Size, ext.End())
	noteRemoval(&f, ext.Offset, op.Version)
	f.Applied = op.Version
	if op.Suspend&entity.TimeModify == 0 {
		f.Modify = op.Time // its own time, as a write sets it (RFC 7 §9.5)
	}
	f.Change = later(f.Change, op.Time)
	f.Version = nextFileVersion(tx, entity.MaxVersion(f.Version, entity.MaxVersion(op.Version, op.Copied)))
	if err := putFile(tx, was, f); err != nil {
		return false, err
	}
	if err := chargeFile(tx, share, &before, &f); err != nil {
		return false, err
	}
	spec := sp
	m := entity.Removal{Version: op.Version, Extent: ext, Kind: entity.RemoveClone, Cursor: ext.Offset, OvSpan: f.MaxOverwrite, HoleCredit: credit, Shard: f.Shard, Clone: &spec}
	if err := putRemoval(tx, share, file, m); err != nil {
		return false, err
	}
	// The source's hold: a durable open of the clone-source kind, held by
	// no client, which no grace end closes and only the clone's last batch
	// does.
	return true, putOpen(tx, sp.SrcShare, src.Shard, entity.OpenRecord{ID: hold, File: sp.Src, Kind: entity.OpenCloneSource,
		CloneDst: file, CloneVersion: op.Version})
}

// dropCloneHold deletes the durable open a clone holds on its source, found
// among the source's opens by the destination and the clone's version.
func dropCloneHold(tx kv.Txn, dst entity.FileID, m entity.Removal) error {
	sp := m.Clone
	src, err := fileIn(tx, sp.SrcShare, sp.Src)
	if err != nil {
		return err
	}
	opens, err := opensOf(tx, sp.SrcShare, sp.Src)
	if err != nil {
		return err
	}
	for _, op := range opens {
		if op.Kind == entity.OpenCloneSource && op.CloneDst == dst && op.CloneVersion == m.Version {
			return dropOpen(tx, sp.SrcShare, src.Shard, sp.Src, op.ID)
		}
	}
	return nil
}

// gapHole makes [size, at) a hole at version v, joined with a visible hole
// ending at size, as a write past the end of file does, giving back the
// bytes owed for a masked hole its key replaces.
func gapHole(tx kv.Txn, share entity.ShareID, f *entity.File, ms masks, at int64, v entity.JournalVersion) error {
	h := hole{Extent: entity.ExtentOf(f.Size, at), Version: v}
	joined := false
	if f.Size > 0 {
		prev, err := holesOver(tx, share, f.ID, entity.ExtentOf(f.Size-1, f.Size), ms.holeSpan(*f))
		if err != nil {
			return err
		}
		for _, p := range dataHoles(prev) {
			if p.End() == f.Size && !ms.masked(p.Version, p.Extent) {
				h.Extent = entity.ExtentOf(p.Offset, at)
				h.Version = entity.MaxVersion(v, p.Version)
				joined = true
			}
		}
	}
	if !joined {
		back, err := replacedHole(tx, share, f.ID, ms, h.Offset)
		if err != nil {
			return err
		}
		f.Charged += back
	}
	f.MaxSpan = max(f.MaxSpan, h.Length)
	return tx.Set(holeKey(share, f.ID, h.Offset), encodeHole(h))
}

// noCloneOver refuses a source extent that a clone of its own not done
// still writes: it is not served until that clone is done, so a clone of it
// waits too. It reads the source's removals, a handful.
func noCloneOver(r kv.Reader, share entity.ShareID, file entity.FileID, e entity.Extent) error {
	ms, err := masksOf(r, share, file)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.Kind == entity.RemoveClone && m.Extent.Overlaps(e) {
			return entity.ErrDelay
		}
	}
	return nil
}

// sameNamespaces refuses a clone unless the destination's share counts
// content in every namespace the source's share does.
func sameNamespaces(r kv.Reader, src, dst entity.ShareID) error {
	sn, err := shareNamespacesOf(r, src)
	if err != nil {
		return err
	}
	dn, err := shareNamespacesOf(r, dst)
	if err != nil {
		return err
	}
	for _, g := range sn.Namespaces {
		if !slices.ContainsFunc(dn.Namespaces, func(d entity.NamespaceGen) bool { return d.Namespace == g.Namespace }) {
			return ErrCrossNamespace
		}
	}
	return nil
}

// adopt writes, over the destination batch extent batch, the source's
// carved refs there re-versioned at the clone's version and born at its
// cut, counting each chunk in the destination's generation of its
// namespace. A destination ref at or above the clone's version holds
// content written after it and is left alone. Each source hole run becomes a
// destination hole at the clone's version, joined with a hole an earlier
// batch wrote that it touches, never past the extent; its bytes, less any
// owed for a masked hole its key replaces, go into m's charge. A nil f is a
// released destination, which takes no holes. Uncarved source runs write nothing: a copied run reads from the
// destination's journal, and one not held reads Lost as the source's does.
// A ref whose chunk record is gone or names a deleted block is carried as
// Lost the same way, its destination extent appended to lost.
//
// ponytail: a source's lost run reaches adopt as an uncarved span, so the
// destination stays charged for it though it reads Lost and holds no
// content; Charged is high by those bytes, never low, and a removal or a
// write over the run treats them as charged. Have the covering lookup
// report lost runs to adopt, which writes each as a destination lost run
// and gathers its bytes as it does a hole's, when a clone of lost content is
// seen in practice.
func adopt(tx kv.Txn, share entity.ShareID, file entity.FileID, f *entity.File, m *entity.Removal, batch entity.Extent, ms masks, nss shareNamespaces, deltas map[uint32]counts, lost *[]entity.Extent) error {
	sp := m.Clone
	srcBatch := entity.Extent{Offset: batch.Offset - sp.DstOff + sp.SrcOff, Length: batch.Length}
	spans, err := covering(tx, sp.SrcShare, sp.Src, srcBatch, false)
	if err != nil {
		return err
	}
	srcNss, err := shareNamespacesOf(tx, sp.SrcShare)
	if err != nil {
		return err
	}
	for _, s := range spans {
		if s.Class == entity.Hole {
			if f == nil {
				continue
			}
			e := entity.Extent{Offset: s.Offset - sp.SrcOff + sp.DstOff, Length: s.Length}
			_, back, err := mergedHole(tx, share, file, *f, ms, e, m.Version, m.Cut, m.Extent)
			if err != nil {
				return err
			}
			m.Charge += back - e.Length
			continue
		}
		if s.Class != entity.Carved {
			continue
		}
		c := s.Ref
		c.File, c.Offset = file, s.Offset-sp.SrcOff+sp.DstOff
		c.Oldest, c.Newest, c.Born, c.Died = m.Version, m.Version, m.Cut, 0
		var ns entity.NamespaceID
		if !c.IsZeroRef() {
			if ns, err = srcNss.namespace(c.NSGen); err != nil {
				return err
			}
			if gone, err := chunkGone(tx, ns, c.Chunk); err != nil {
				return err
			} else if gone {
				*lost = append(*lost, c.Extent())
				continue
			}
			if c.NSGen, err = nss.generation(ns); err != nil {
				return err
			}
		}
		if deltas[c.NSGen] == nil {
			deltas[c.NSGen] = counts{}
		}
		if _, err := replaceRefs(tx, ns, share, c, deltas[c.NSGen], ms, nil); err != nil {
			return err
		}
	}
	return nil
}

// chunkGone reports a chunk with no record, or one naming a deleted block.
func chunkGone(r kv.Reader, ns entity.NamespaceID, h entity.ChunkHash) (bool, error) {
	b, ok, err := get(r, chunkKey(ns, h))
	if err != nil || !ok {
		return !ok, err
	}
	rec, err := decodeChunk(h, b)
	if err != nil {
		return false, err
	}
	bb, ok, err := get(r, blockKey(ns, rec.Block))
	if err != nil || !ok {
		return !ok, err
	}
	blk, err := decodeBlock(rec.Block, bb)
	return blk.State == entity.BlockDeleted, err
}

func (n shareNamespaces) generation(ns entity.NamespaceID) (uint32, error) {
	for _, g := range n.Namespaces {
		if g.Namespace == ns {
			return g.Generation, nil
		}
	}
	return 0, ErrCrossNamespace
}

// CloneOp is the metadata contract's.
type CloneOp = entity.CloneOp
