package engine

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Overlay is the size, times and version file f of share s has as its
// uncommitted operations leave them, read from its entry alone: no metadata
// read, and no lock but the file's own. pending false: none is held, the zero
// Overlay answers, and the File record answers alone.
func (e *Engine) Overlay(ctx context.Context, s entity.ShareID, f entity.FileID) (o Overlay, pending bool, err error) {
	b, err := e.enter(s)
	if err != nil {
		return Overlay{}, false, err
	}
	defer b.gate.leave()
	fe := e.files.lockOf(f)
	if fe == nil {
		return Overlay{}, false, nil
	}
	o, pending = fe.overlayView()
	e.files.unlock(f, fe)
	return o, pending, nil
}

// replay is the overlay ops leave, replayed in their order, which is version
// order: a truncate sets Size and SizeSet, each later write or clone raises Size
// to its end, each write adds to Written what a truncate, a deallocate or a
// clone's journal step then cuts, Version is the last operation's, and
// Versions holds every op's, dropped ones too.
// pending false: ops is empty.
//
// decision: the journal records one time per write, its mtime, zero when
// suspended, so the overlay's times are the entry's clock times: Ctime the
// newest operation's, Mtime the newest of an operation that set it, zero when
// none did. A suspended write's change time is therefore memory only, and a
// restart cannot rebuild it. Overturned once the journal records a change
// time beside the modification time.
func replay(ops []pendingOp) (o Overlay, pending bool) {
	live := 0
	for _, op := range ops {
		o.Versions = append(o.Versions, entity.JournalVersion(op.version.Bytes()))
		if op.dropped {
			continue
		}
		live++
		x := entity.ExtentOf(op.extent.Off, opEnd(op.extent))
		switch op.kind {
		case opTruncate:
			o.Size, o.SizeSet = op.extent.Off, true
			o.Cut(entity.ExtentOf(op.extent.Off, entity.EndOfFile))
		case opWrite:
			o.Size = max(o.Size, x.End())
			o.Write(x)
			for _, l := range op.lost {
				o.Cut(l) // lost runs commit charging nothing
			}
		case opClone:
			o.Size = max(o.Size, x.End())
			o.Cut(x)
		case opDeallocate:
			o.Cut(x)
		}
		o.Ctime = op.at
		if op.setsMtime {
			o.Mtime = op.at
		}
		o.Version = entity.JournalVersion(op.version.Bytes())
	}
	return o, live > 0
}

// overlayView is replay over the entry's pending operations, cached until an
// operation is inserted, dropped or removed. Every op enters through insert,
// which invalidates the cache; every other assignment to ops only removes,
// so the length and the drop count cover the rest. The caller holds fe.mu.
//
// decision: the cached Overlay is returned by value, but any slice it holds
// is shared with the cache, so a caller must treat it as read-only. Clone
// those slices here if a caller ever needs to mutate one.
func (fe *fileEntry) overlayView() (Overlay, bool) {
	if !fe.overlayValid || fe.overlayLen != len(fe.ops) || fe.overlayDrops != fe.drops {
		fe.overlay, fe.overlayPending = replay(fe.ops)
		fe.overlayValid = true
		fe.overlayLen = len(fe.ops)
		fe.overlayDrops = fe.drops
	}
	return fe.overlay, fe.overlayPending
}
