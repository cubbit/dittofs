package journal

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// DropOlder drops the held content of e of file id whose version is strictly
// below below, the metadata reconcile's in-memory cut (RFC 1 §3.3): the
// engine calls it from its start reconcile, per file and extent, for the
// content metadata proves superseded. A piece a live snapshot hold covers
// with its offloaded bit unset is not dropped — it becomes
// reconcile-retained in memory, never yielded by a read, until the hold
// ends — and every other piece below below is dropped, each through a
// superseded loss record appended and made durable before the call returns,
// which outranks the dropped piece and every older one of the extent after a
// crash. Unlike other synced loss records, a superseded one is never yielded
// by Since and needs no Settle: it reports no write lost.
//
// Where the headroom cannot carry a piece's loss record the drop still
// happens in memory: the piece is kept unrecorded, Reconciled's first step
// owns its record, and the call returns ErrNoSpace naming the headroom. A
// read-only journal answers ErrJournalReadOnly, which takes precedence, the
// drop standing the same. A piece DropOlder drops is never held again by a
// later failed sync window, and neither is one it keeps reconcile-retained.
// Whether a kept piece is still superseded is decided against metadata
// again at every reconcile, by version, so no record on disk has to survive
// repack, the hold's end or a reopen to say so.
//
// It takes the file's append domain and appends on the file's stream.
func (h *Handle) DropOlder(ctx context.Context, id FileID, e Extent, below Version) error {
	return h.j.core.DropOlder(ctx, h.s, id, e, below)
}

// Reconciled runs the metadata reconcile's steps (RFC 1 §3.3) the journal
// owes, and is the journal's own call, not a handle's: the engine calls it
// once its start reconcile has covered its scope. It appends and syncs the
// loss records of every unrecorded piece, then one `reconciled` record per
// range this open found, marking those ranges counted, then — once no
// reconcile-retained piece is left — the settling `reconciled` record naming
// no range, which clears the debt every later open would read.
//
// A step the headroom refuses answers ErrNoSpace naming the headroom, the
// state kept: the next call — the engine's re-run, or the next open — takes
// the same steps again, and the journal retries as repack returns headroom.
// A read-only journal answers ErrJournalReadOnly at once. The call answers
// nil where every step landed, however much is still owed: the settle may
// be held back by a piece a snapshot hold keeps, and Stats.Recovery then
// says why the reconcile is owed, the debt riding the next open's re-run.
//
// decision: the in-call retry of a headroom-refused step is the next call's
// — the engine's re-run or the next open — rather than a wait inside this
// one, for the headroom is a ledger, not a signal, and a wait here would
// block the engine's start walk on a wedge nothing bounded can clear, the
// deadlock the RFC's own no-headroom row designs against. Overturned by a
// headroom-refill signal the journal can wait on.
func (j *Journal) Reconciled(ctx context.Context) error {
	if j.core == nil {
		return core.ErrNotImplemented
	}
	return j.core.Reconciled(ctx)
}
