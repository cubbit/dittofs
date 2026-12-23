package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// replay is start step 3 (RFC 8 §2.5): for every file each served share's
// journal lists, it applies to existence the operations above the file's
// applied version, in version order, before any file is served. Files are
// processed one at a time, so memory holds the changes of one file, never of
// a share.
//
// decision: a file whose Since yields ErrUnreadable, the journal's answer for
// a file holding an unread record, is skipped, not failed: Start goes on, the
// file is recorded in the engine's unapplied set, serves no read, and takes
// writes, and a retry runs step 3 for it again every unreadable-retry
// interval until the record reads (RFC 8 §2.5 step 3 and step 8). It holds
// on all three paths that call Since, the replay of a file, the settling of a
// file the store no longer holds and the listing of clone sources, so one
// unread file never fails Start. Any other error from Since still fails
// Start, as any failing step does. Overturned by RFC 8 making an unread file
// fail the start, or by a journal that reports its unread files without
// failing Since.
//
// decision: a file whose step 3 a store call refuses because one of the
// file's own hole, overwrite or ref records does not decode is skipped and
// held the same way: the refusal names that file alone and repeats until the
// record is repaired, and while serving it wedges only that file, so it does
// not fail Start. This departs from RFC 8 §2.5 steps 3 and 8, which exempt
// only an unread file. What step 3 committed and settled before the refusal
// stays so, and the retry resumes from the applied version; nothing of the
// file is posted before the refusal. A removal record that does not decode
// still fails Start where Start lists the unfinished removals, and a file
// whose backlog holds a clone marker fails Start (replayFile), as does such a
// file that a clone rebuilt at start reads or writes (heldByClone).
// Overturned by RFC 8 keeping an undecodable record a start failure.
//
// ponytail: start time grows linearly with the files a journal holds, one
// file after another, each costing a read of its applied version and a walk of
// Since, and the batch of one file costs superseded's O(n²). No commit
// interval bounds either at a restart. Parallel files, or an index of the
// files with changes above applied, lifts it when a measured start needs it.
func (e *Engine) replay(ctx context.Context, o *opened) error {
	now := e.d.Clock.Now()

	// The version the journal draws next, before a live write can draw: a
	// skipped file's later step 3 applies the backlog below it, and the group
	// commit owns every version from it on.
	//
	// The zero ceiling of an open with no journal is safe: such an open holds only
	// removed bindings, which the loop below skips, so no file is skipped and no
	// zero ceiling is ever recorded.
	var ceiling journal.Version
	if o.journal != nil {
		ceiling = o.journal.j.NextVersion()
	}

	for _, b := range o.table {
		if b.removed {
			continue
		}

		for id := range b.h.Files() {
			err := e.replayFile(ctx, o, b, id, now, journal.Version{})
			if errors.Is(err, journal.ErrUnreadable) || (merrs.FileRecordUndecodable(err) && !errors.Is(err, errUndecodableClone)) {
				e.skipUnread(o, b, id, ceiling, err)

				continue
			}

			if err != nil {
				return err
			}
		}
	}

	return nil
}

// errUndecodableClone fails a start where a clone it rebuilds meets a store
// record that does not decode: in a backlog that holds the clone's marker, or
// on a file of the clone the start would otherwise hold.
var errUndecodableClone = errors.New("engine: start: a clone rebuilt at start meets a store record that does not decode")

// errCloneInBacklog is the re-run of a skipped file finding a clone marker in
// its backlog, which only a start applies.
var errCloneInBacklog = errors.New("a clone marker waits for the next start")

// replayFile applies one file's changes above its applied version, settling
// the journal after each commit. A file whose Since yields ErrUnreadable
// answers an error matching it, with nothing applied. A non-zero below
// leaves out the changes at or above it: the re-run of a skipped file applies
// the backlog only.
func (e *Engine) replayFile(
	ctx context.Context,
	o *opened,
	b *binding,
	id journal.FileID,
	now time.Time,
	below journal.Version,
) error {
	f := entity.FileID(id.Bytes())

	applied, err := e.d.Existence.Applied(ctx, b.share.ID, f)
	if errors.Is(err, entity.ErrStale) {
		return e.settleGone(ctx, b, id)
	}

	if err != nil {
		return fmt.Errorf("engine: start: read the applied version of file %v: %w", f, err)
	}

	from := journal.VersionFromBytes(applied)

	changes, err := changesSince(ctx, b.h, id, from)
	if err != nil {
		return fmt.Errorf("engine: start: read the journal's changes of file %v: %w", f, err)
	}

	if below != (journal.Version{}) {
		changes = slices.DeleteFunc(changes, func(c journal.Change) bool {
			return c.Version.Compare(below) >= 0
		})
	}

	clone := slices.ContainsFunc(changes, func(c journal.Change) bool {
		return c.Kind == journal.ChangeCloneTarget
	})

	// decision: the re-run of a skipped file applies nothing of a backlog that
	// holds a clone marker: the rebuild of a clone is a start step, which
	// assumes nothing is served, no write is admitted and no clone is
	// registered, and it looks the clone's source up in the start's own share
	// table, which a re-run does not have; its copies are drawn at new versions
	// that would outrank every write the file took while held. The file stays
	// held, nothing applied, taking writes and serving no read, until the next
	// start, which rebuilds the clone before serving and applies the backlog.
	// Overturned by an in-process rebuild that has the start's table and keeps
	// the writes taken while held on top.
	if below != (journal.Version{}) && clone {
		return fmt.Errorf("engine: file %v holds a clone marker in its backlog, applied by the next start: %w", f, errCloneInBacklog)
	}

	if len(changes) == 0 {
		// Recovery rebuilds every marker and synced loss at or below applied,
		// since Settle is not persisted, so they are settled again here
		// (RFC 1 §3.6, §3.10).
		b.h.Settle(id, from)

		return nil
	}

	size, err := e.d.Existence.Size(ctx, b.share.ID, f)
	if err != nil {
		return fmt.Errorf("engine: start: read the size of file %v: %w", f, err)
	}

	r := &replayer{
		e:    e,
		o:    o,
		b:    b,
		id:   id,
		f:    f,
		size: size,
		now:  now,
	}

	err = r.run(ctx, stepsOf(changes))

	// decision: a file whose backlog holds a clone marker and whose step 3 a
	// store record of its own refuses fails Start rather than being held: the
	// clone is rebuilt only by the step, so a held file leaves its source
	// served with no registration, open to writes and removal, and the start
	// after the repair rebuilds the clone from the changed source, copying
	// other bytes into the destination with no error. Overturned by a start
	// that registers the source of every clone marker it reads before the
	// step can fail.
	if clone && merrs.FileRecordUndecodable(err) {
		return fmt.Errorf("%w: %w", errUndecodableClone, err)
	}

	return err
}

// settleGone settles the journal through the newest change of a file the
// store no longer holds: its release committed and the crash came before the
// settle, so there is nothing to apply and nothing lost (RFC 8 §2.5 step 3).
func (e *Engine) settleGone(ctx context.Context, b *binding, id journal.FileID) error {
	f := entity.FileID(id.Bytes())

	changes, err := changesSince(ctx, b.h, id, journal.Version{})
	if err != nil {
		return fmt.Errorf("engine: start: read the journal's changes of file %v: %w", f, err)
	}

	var newest journal.Version

	for _, c := range changes {
		newest = newer(newest, c.Version)
	}

	if newest != (journal.Version{}) {
		b.h.Settle(id, newest)
	}

	return nil
}

// changesSince is every change the handle yields for the file above from.
func changesSince(
	ctx context.Context,
	h Handle,
	id journal.FileID,
	from journal.Version,
) ([]journal.Change, error) {
	var out []journal.Change

	for c, err := range h.Since(ctx, id, from) {
		if err != nil {
			return nil, err
		}

		out = append(out, c)
	}

	return out, nil
}

// cloneMarkerFunc is called with the share, the file, the spec and the version
// of a clone marker the journal yields above a file's applied version.
type cloneMarkerFunc func(
	share entity.ShareID,
	file entity.FileID,
	spec journal.CloneSpec,
	v journal.Version,
)

// replayStep is what step 3 applies for one version of a file: the held
// pieces and the losses of one write, merged into one write, or one removal
// marker.
type replayStep struct {
	version journal.Version
	kind    journal.ChangeKind // ChangeWrite for a merged write, else the marker's kind
	extent  journal.Extent
	mtime   int64           // the write's modification time in nanoseconds, 0 when none is known
	suspend entity.TimeMask // the times a removal or clone marker leaves alone
	lost    []entity.Extent // the runs of the write the journal lost after its sync
	over    []entity.Extent // the runs where the held pieces superseded another write above applied
	clone   *journal.CloneSpec
}

// stepsOf merges the changes of one version into one step each, in version
// order.
//
// decision: the held pieces of one version, and a loss of that version, are
// one write over the range from the first piece's start to the last piece's
// end, with the lost runs inside it. The store commits operations in strictly
// increasing version, and a write overwritten in its middle, or lost in its
// middle, comes back from Since as several changes of one version (RFC 1
// §3.10). The range may cover bytes the journal no longer holds, and each such
// gap is covered by an operation of a higher version, a write, a removal
// marker or a loss, which Since also yields because it is above applied, and
// which is applied afterwards. Overturned if Since yields a version's pieces
// with the gaps between them named.
func stepsOf(changes []journal.Change) []replayStep {
	var steps []replayStep

	for _, c := range changes {
		switch c.Kind {
		case journal.ChangeWrite, journal.ChangeLoss:
			n := len(steps) - 1

			if n < 0 || steps[n].kind != journal.ChangeWrite || steps[n].version != c.Version {
				steps = append(steps, replayStep{
					version: c.Version,
					kind:    journal.ChangeWrite,
					extent:  c.Extent,
				})
			} else {
				steps[n].extent = hull(steps[n].extent, c.Extent)
			}

			s := &steps[len(steps)-1]

			if c.Kind == journal.ChangeLoss {
				s.lost = append(s.lost, entity.Extent{
					Offset: c.Extent.Off,
					Length: c.Extent.Len,
				})
			} else {
				if s.mtime == 0 {
					s.mtime = c.Mtime
				}

				for _, o := range c.Over {
					s.over = append(s.over, entity.Extent{
						Offset: o.Off,
						Length: o.Len,
					})
				}
			}
		default:
			steps = append(steps, replayStep{
				version: c.Version,
				kind:    c.Kind,
				extent:  c.Extent,
				suspend: entity.TimeMask(c.Suspend),
				clone:   c.Clone,
			})
		}
	}

	for i := range steps {
		steps[i].lost = entity.MergeExtents(steps[i].lost)
		steps[i].over = entity.MergeExtents(steps[i].over)
	}

	return steps
}

// hull is the smallest extent holding a and b.
func hull(a, b journal.Extent) journal.Extent {
	start := min(a.Off, b.Off)

	return journal.Extent{
		Off: start,
		Len: max(opEnd(a), opEnd(b)) - start,
	}
}

// replayer applies one file's steps. Its writes wait in batch until a
// removal, a clone marker or the end of the file commits them.
type replayer struct {
	e      *Engine
	o      *opened
	b      *binding
	id     journal.FileID
	f      entity.FileID
	size   int64 // the size the file has once everything applied so far is committed
	now    time.Time
	batch  []pendingOp
	mtimes []time.Time // the modification time each operation of batch sets, zero for none
}

// run applies steps in order and commits what is left. A clone marker
// commits what is below it and hands the clone, with the steps above it, to
// its rebuild: nothing above it is applied here.
func (r *replayer) run(ctx context.Context, steps []replayStep) error {
	for i, s := range steps {
		if s.kind == journal.ChangeCloneTarget {
			return r.clone(ctx, s, steps[i+1:])
		}

		if err := r.apply(ctx, s); err != nil {
			return err
		}
	}

	return r.commit(ctx)
}

// clone commits the batch below the clone marker s, then rebuilds its clone
// from its spec, never applying it as a removal, which would leave the
// destination reading zeros (RFC 8 §2.5 step 3).
func (r *replayer) clone(ctx context.Context, s replayStep, above []replayStep) error {
	if err := r.commit(ctx); err != nil {
		return err
	}

	if s.clone == nil {
		return fmt.Errorf("engine: start: the clone marker of file %v at %v carries no spec", r.f, s.version)
	}

	if hook := r.e.cloneMarker; hook != nil {
		hook(r.b.share.ID, r.f, *s.clone, s.version)

		return nil
	}

	return r.e.rebuildMarker(ctx, r.o, r.b, r.f, *s.clone, s.version, s.suspend, above)
}

// apply applies step s.
func (r *replayer) apply(ctx context.Context, s replayStep) error {
	switch s.kind {
	case journal.ChangeWrite:
		r.stageWrite(s)

		return nil
	case journal.ChangeTruncate:
		// A truncate at or above the size the earlier operations leave masks
		// nothing, so it is a grow with no phase 1, as on the live path.
		if s.extent.Off >= r.size {
			r.stageGrow(s)

			return nil
		}

		r.size = s.extent.Off
		x := entity.ExtentOf(s.extent.Off, entity.EndOfFile)

		return r.remove(ctx, s, entity.RemoveTruncate, x)
	case journal.ChangeDeallocate:
		x := entity.Extent{
			Offset: s.extent.Off,
			Length: s.extent.Len,
		}

		return r.remove(ctx, s, entity.RemoveDeallocate, x)
	case journal.ChangeDelete:
		x := entity.ExtentOf(0, entity.EndOfFile)

		return r.remove(ctx, s, entity.RemoveRelease, x)
	}

	return fmt.Errorf("engine: start: change kind %d of file %v is not known", s.kind, r.f)
}

// stageWrite adds the write to the batch, with the change time of the
// restart and the modification time of the record.
//
// decision: a replayed operation's change time is the clock's time at the
// restart. A write lost whole, and a write whose record carries no
// modification time, leave the file's modification time as it was, since the
// journal records one time per write, zero when suspended (RFC 28 §2.3), and
// a loss keeps none of it. A truncate up sets the modification time to the
// restart's, as a replayed truncate down and the live path do. Overturned by
// RFC 28 recording the times a write and a loss set.
func (r *replayer) stageWrite(s replayStep) {
	r.batch = append(r.batch, pendingOp{
		version: s.version,
		kind:    opWrite,
		extent:  s.extent,
		at:      r.now,
		lost:    s.lost,
		over:    s.over,
	})

	var mtime time.Time

	if s.mtime != 0 {
		mtime = time.Unix(0, s.mtime)
	}

	r.mtimes = append(r.mtimes, mtime)
	r.size = max(r.size, opEnd(s.extent))
}

// stageGrow adds a truncate at or above the file's size, which masks nothing
// and commits as a write does, setting the modification time to the
// restart's unless the recorded mask suspended it.
func (r *replayer) stageGrow(s replayStep) {
	mtime := r.now
	if s.suspend&entity.TimeModify != 0 {
		mtime = time.Time{}
	}
	r.batch = append(r.batch, pendingOp{
		version: s.version,
		kind:    opTruncate,
		extent:  journal.Extent{Off: s.extent.Off},
		at:      r.now,
		grow:    true,
	})
	r.mtimes = append(r.mtimes, mtime)
	r.size = s.extent.Off
}

// commit syncs the file in the journal and commits the batch's existence in
// one call, which splits by the store's key budget itself, then settles the
// journal through the version of the batch's newest operation, never above it,
// and empties the batch (RFC 8 §2.5 step 3, E19).
//
// decision: a write's overwritten runs are the Over the journal's Since
// yields for its pieces, united with the runs the batch's earlier writes give,
// as the group commit computes them. A write that another write above applied
// superseded may have left the journal's index by the crash, and the batch
// would not see it (RFC 1 §3.10, RFC 8 §2.5 step 3); a loss carries no Over of
// its own, so what the lost bytes superseded comes from the batch. RFC 8 §5.1
// does not say whether the batch's runs are passed too; each is a true
// supersession of a pending write, so the union is never wrong. Overturned if
// the journal yields the runs of a loss.
func (r *replayer) commit(ctx context.Context) error {
	if len(r.batch) == 0 {
		return nil
	}

	ops := make([]entity.PendingOp, len(r.batch))

	var w earlier
	for i, op := range r.batch {
		ops[i] = storeOp(op, r.mtimes[i])
		over := w.over(op)

		if op.kind != opWrite {
			continue
		}

		ops[i].Over = over
	}

	if _, err := r.sync(ctx); err != nil {
		return err
	}

	pending := []entity.PendingExistence{
		{
			Share: r.b.share.ID,
			File:  r.f,
			Ops:   ops,
		},
	}

	failed, err := r.e.d.Existence.Commit(ctx, pending, nil)
	if err != nil {
		return fmt.Errorf("engine: start: commit the existence of file %v: %w", r.f, err)
	}

	if err := failed[r.f]; err != nil {
		return fmt.Errorf("engine: start: commit the existence of file %v: %w", r.f, err)
	}

	r.b.h.Settle(r.id, r.batch[len(r.batch)-1].version)

	r.batch = nil
	r.mtimes = nil

	return nil
}

// sync makes the file's records durable before an existence commit and
// answers the marks that prove it, for the removal that records them with its
// own commit.
//
// decision: the replay calls the handle's Sync itself, not the engine's sync
// that drains the journal's loss ring after it, which needs the journal's
// group commit, and that is not built before step 3 ends. A SyncError at
// start fails Start, which a later Start tries again, where the engine's sync
// syncs again. Skipping the drain before the commit is a conclusion from three
// passages, none of which says it: a loss record still on disk is put back in
// the ring at open (RFC 1 §3.8); Since also yields a synced loss record above
// applied, and its existence is committed from it (RFC 8 §2.5 step 3); and
// the first Commit drains the ring past the last event the engine applied
// (RFC 8 §5.1). Overturned if the journal stops yielding a synced loss through
// Since, or if RFC 8 states what a replay does with the ring.
func (r *replayer) sync(ctx context.Context) ([]entity.SyncMark, error) {
	marks, err := r.b.h.Sync(ctx, r.id)
	if err != nil {
		return nil, fmt.Errorf("engine: start: sync file %v: %w", r.f, err)
	}

	return marks, nil
}

// marksWrite is marks as the write of the open that read them, for the store
// to record with a replay's commit: a removal's record is header-only, so a
// mark is the only proof it was synced once its header rots.
func (r *replayer) marksWrite(marks []entity.SyncMark) *entity.MarksWrite {
	if r.o.journal == nil {
		return nil
	}

	return &entity.MarksWrite{
		Journal: r.o.journal.open.journal,
		Gen:     r.o.journal.open.gen,
		Marks:   marks,
	}
}

// remove runs the first transaction of a removal the journal left a marker
// for, after the writes below it commit. A release a holder refuses, and a
// removal the store refuses as invalid, end unapplied: the marker is settled
// without the removal and the loss is reported naming the file (RFC 8 §2.5
// step 3). A file found gone ends it quietly.
//
// The loss sequence of the file is not raised: the aborted release happened
// before the restart, and no RFC 8 rule for the sequence names it.
func (r *replayer) remove(
	ctx context.Context,
	s replayStep,
	kind entity.RemovalKind,
	x entity.Extent,
) error {
	if err := r.commit(ctx); err != nil {
		return err
	}

	marks, err := r.sync(ctx)
	if err != nil {
		return err
	}

	op := entity.RemoveOp{
		Version: entity.JournalVersion(s.version.Bytes()),
		Kind:    kind,
		Extent:  x,
		Time:    r.now,
		Suspend: s.suspend,
	}

	err = r.e.d.Existence.Remove(ctx, r.b.share.ID, r.f, 0, op, nil, r.marksWrite(marks))

	// decision: a store answer that the file is gone is settled quietly, as a
	// file found gone is (RFC 8 §2.5 step 3), but it is not expected here: the
	// applied version was just read for this file, and no call reaches a file
	// until step 3 has run for it (RFC 8 §2.5 step 8). No RFC text says it
	// cannot happen, so it is kept as a defense. Overturned by a store that
	// answers it for a file it still holds.
	switch {
	case err == nil, errors.Is(err, entity.ErrStale):
	case kind == entity.RemoveRelease && errors.Is(err, entity.ErrFileHeld):
		r.e.d.Logger.Error(
			"a release aborted by a holder before the restart: content not offloaded reads lost",
			"file", r.f,
		)
	case merrs.IsInvalidArgumentError(err):
		r.e.d.Logger.Error(
			"removal ended unapplied, its journal marker settled",
			"file", r.f,
			"kind", kind.String(),
			"err", err,
		)
	default:
		return fmt.Errorf("engine: start: apply the %s of file %v: %w", kind.String(), r.f, err)
	}

	r.b.h.Settle(r.id, s.version)

	return nil
}
