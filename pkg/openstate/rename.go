package openstate

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RenameTx is a rename's transaction, which Renamed runs. Write and Moved run
// under the renamed file's step, so neither may call the table or take an
// admission or accept lock.
type RenameTx struct {
	// Write commits the rename, and in the same transaction recs: the records
	// of the file's persistent opens made through the entry, under its new name.
	Write func(ctx context.Context, recs []entity.OpenRecord) error
	// Moved is asked after an error from Write whether the old entry no longer
	// names the file. It answers false only once no commit of Write still in
	// flight can land. Its ctx does not end with the rename's, so it bounds
	// itself.
	Moved func(ctx context.Context) (bool, error)
}

// settleAgain is how long the store is left alone after it did not say what became
// of a rename.
const settleAgain = time.Second

// settleWrite is how long the step that learns a rename was committed waits for
// the record of the delete pending it moved. The timer writes one that failed.
const settleWrite = 2 * time.Second

// renaming is a rename of a file's entry, or its removal.
type renaming struct {
	from, to         entity.FileID
	fromName, toName []byte // a nil toName: the entry is removed
	fold             entity.FoldRule

	// moved asks what became of it, once its transaction answered an error,
	// err is what moved last answered, and late is the rename's context without
	// its end, since the rename may have been answered by then.
	moved func() (bool, error)
	err   error
	late  context.Context
}

// of reports whether r renames the entry name in dir.
func (r *renaming) of(dir entity.FileID, name []byte) bool {
	return dir == r.from && bytes.Equal(r.fold.Fold(name), r.fold.Fold(r.fromName))
}

// decision: a rename's transaction runs within the step, and writes the records
// of the persistent opens it moves, so a crash leaves the entry and the records
// under one name and no other write of a record lands between the two. The step
// holds the file for as long as the store takes. Overturned if a slow store is
// seen holding up the file's other calls behind its renames.
//
// decision: names are compared under the share's fold rule, as the store
// compares them, since a client may open an entry by one spelling and rename it
// by another. Overturned if the service passes the store's own spelling of the
// entry instead.
//
// ponytail: a removed entry's name is cleared in the records once the unlink has
// committed, in a write of its own, so a crash between the two leaves a record
// naming an entry that is gone. A delete on close then removes nothing, as the
// entry no longer names the file. Write the cleared records in the unlink's
// transaction if a reconnect is seen refused for the old name.
func (v opens) Renamed(ctx context.Context, f FileKey, fromDir entity.FileID, fromName []byte, toDir entity.FileID, toName []byte, fold entity.FoldRule, tx *RenameTx) error {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return err
	}
	if tx == nil && toName != nil {
		return fmt.Errorf("%w: a rename to a new name with no transaction", ErrInvalid)
	}
	var out outbox
	err = t.step(f.ID, func(e *entry) error {
		if err := e.unsettled(); err != nil {
			return err
		}
		r := &renaming{from: fromDir, to: toDir, fromName: fromName, toName: toName, fold: fold}
		var kept []*open // the persistent opens r moves
		var recs []entity.OpenRecord
		for _, o := range e.opens {
			if !o.persistent() || !r.of(o.Via, o.Name) {
				continue
			}
			rec := t.recordOf(e, o)
			rec.Via, rec.Name = toDir, toName
			kept, recs = append(kept, o), append(recs, rec)
		}
		var err error
		if tx != nil {
			err = tx.Write(ctx, recs)
		}
		switch {
		case err != nil:
			r.late = context.WithoutCancel(ctx)
			r.moved = func() (bool, error) { return tx.Moved(r.late) }
			e.renaming = r
			e.states++ // it keeps the entry until the answer
			t.settle(e)
			if e.renaming != nil {
				t.d.Logger.Warn("openstate: not known whether a rename was committed; its file's opens wait for the store to say", "file", e.file, "err", r.err)
				t.idx.Lock()
				t.parked[e.file] = struct{}{}
				t.idx.Unlock()
			}
			return err
		case tx == nil:
			t.move(e, r)
			t.endWatches(e, &out)
			for _, o := range kept {
				t.save(ctx, e, o)
			}
		default:
			t.move(e, r)
			for _, o := range kept {
				o.unsaved = false
			}
		}
		if e.pendingUnsaved {
			t.savePending(ctx, e)
		}
		return nil
	})
	out.raise(t, sink)
	return err
}

// move gives the opens of e made through r's old entry its new one, and the
// delete pending that would remove it, which a close may have left after the
// service found none. Its record then has the old name, so it is marked unsaved.
func (t *Table) move(e *entry, r *renaming) {
	for _, o := range e.opens {
		if !r.of(o.Via, o.Name) {
			continue
		}
		o.Name = slices.Clone(r.toName)
		if o.Via == r.to {
			continue
		}
		t.idx.Lock()
		if t.via[o.Via]--; t.via[o.Via] <= 0 {
			delete(t.via, o.Via)
		}
		if !r.to.IsZero() {
			t.via[r.to]++
		}
		t.idx.Unlock()
		o.Via = r.to
	}
	if p := e.pending; p != nil && r.toName != nil && r.of(p.Parent, p.Name) {
		moved := *p
		moved.Parent, moved.Name = r.to, slices.Clone(r.toName)
		e.pending, e.pendingUnsaved = &moved, true
	}
}

// settle asks what became of the rename e waits on, if any, and moves the names
// if it was committed, writing the record of a delete pending it moved, so that
// a crash later keeps the delete whichever call learnt the answer. An ask may
// wait for a store that does not answer, with the file's other calls and the
// timer behind it, so for settleAgain after one that failed the last answer
// stands, for the rename of any file asked about before.
//
// ponytail: one deadline serves every file, so a file whose ask keeps failing for a
// reason of its own holds back one whose ask would succeed, for as long as it is
// the first to ask each time. Give each rename a deadline of its own once a store is
// seen to fail for one file alone.
func (t *Table) settle(e *entry) {
	r := e.renaming
	if r == nil || (r.err != nil && t.d.Clock.Elapsed() < time.Duration(t.settleFrom.Load())) {
		return
	}
	moved, err := r.moved()
	if err != nil {
		r.err = err
		t.settleFrom.Store(int64(t.d.Clock.Elapsed() + settleAgain))
		return
	}
	if r.err != nil { // so the wait was logged when it began
		t.d.Logger.Info("openstate: known now whether a rename was committed", "file", e.file, "committed", moved)
	}
	e.dropRenaming()
	if moved {
		t.move(e, r)
	}
	if e.pendingUnsaved {
		ctx, cancel := context.WithTimeout(r.late, settleWrite)
		defer cancel()
		t.savePending(ctx, e)
	}
}

// dropRenaming ends e's wait on a rename.
func (e *entry) dropRenaming() {
	if e.renaming != nil {
		e.renaming = nil
		e.states--
	}
}

// unsettled is why it is not known whether a rename of e's entry was committed,
// nil once it is. Meanwhile no record of e's opens may be written or deleted,
// since the name it would hold may be the wrong one.
func (e *entry) unsettled() error {
	if e.renaming == nil {
		return nil
	}
	return e.renaming.err
}

// unlinkDue takes the delete pending the last close of e's file hands over: nil
// while a client's open holds the file, or while the name to remove is not
// known. A clone's hold is no client's, and defers no delete.
func (e *entry) unlinkDue() *entity.DeleteRecord {
	if e.renaming != nil {
		return nil
	}
	for _, o := range e.opens {
		if o.Clone == nil {
			return nil
		}
	}
	p := e.pending
	e.pending = nil
	return p
}

// closedLater raises Closed for f, whose pending unlink a rename held back past
// its last close, on a goroutine Stop joins, as the step that learnt the name may
// run under the client step.
func (t *Table) closedLater(f entity.FileID, unlink *entity.DeleteRecord) {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	sink := t.sink.Load()
	if sink == nil {
		t.d.Logger.Warn("openstate: delete on close dropped: the table stopped before a rename of the file was settled", "file", f)
		return
	}
	t.later.Go(func() { (*sink).Closed(f, CloseResult{Unlink: unlink}) })
}
