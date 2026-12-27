package openstate

import (
	"bytes"
	"context"
	"slices"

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

// renaming is a rename of a file's entry, or its removal.
type renaming struct {
	from, to         entity.FileID
	fromName, toName []byte // a nil toName: the entry is removed
	fold             entity.FoldRule

	// moved asks what became of it, once its transaction answered an error,
	// and err is what moved last answered.
	moved func() (bool, error)
	err   error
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
	if _, err := t.running(); err != nil {
		return err
	}
	return t.step(f.ID, func(e *entry) error {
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
		if tx == nil {
			t.move(e, r)
			for _, o := range kept {
				t.save(ctx, e, o)
			}
			return nil
		}
		err := tx.Write(ctx, recs)
		if err == nil {
			t.move(e, r)
			for _, o := range kept {
				o.unsaved = false
			}
			return nil
		}
		ctx := context.WithoutCancel(ctx)
		r.moved = func() (bool, error) { return tx.Moved(ctx) }
		e.renaming = r
		e.states++ // it keeps the entry until the answer
		t.settle(e)
		if e.renaming != nil {
			t.idx.Lock()
			t.parked[e.file] = struct{}{}
			t.idx.Unlock()
		}
		return err
	})
}

// move gives the opens of e made through r's old entry its new one, and the
// delete pending that would remove it.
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
		e.pending = &moved
	}
}

// settle asks what became of the rename e waits on, if any, and moves the names
// if it was committed.
func (t *Table) settle(e *entry) {
	r := e.renaming
	if r == nil {
		return
	}
	moved, err := r.moved()
	if r.err = err; err != nil {
		return
	}
	e.dropRenaming()
	if moved {
		t.move(e, r)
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
	if sink := t.sink; sink != nil {
		t.later.Go(func() { sink.Closed(f, CloseResult{Unlink: unlink}) })
	}
}
