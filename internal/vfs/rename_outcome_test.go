package vfs

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errNoReply is what a store answers beside a commit whose reply is lost.
var errNoReply = errors.New("no reply from the store")

// lossyDeleter is newDeleter over a store that loses a commit's reply, or holds
// a commit back, when db is told to.
func lossyDeleter(t *testing.T) (d *deleter, db *kvtest.FaultKV) {
	t.Helper()
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db = kvtest.NewFaultKV(memKV(tb)); return db })
	return deleterOver(t, namesOver(t, startShares(t, newFixtureOver(t, Deps{}, fs), nil))), db
}

// silence has the store lose the reply of the next commit, and fail every
// transaction after it until db is given another fault.
func silence(t *testing.T, db *kvtest.FaultKV) {
	t.Helper()
	failing, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", From: 2, Action: sim.FaultAction{Err: errNoReply}})
	if err != nil {
		t.Fatal(err)
	}
	db.SetFault(failing)
	db.LoseReply(errNoReply)
}

// marked is alice's open of dir's entry name, which her last close deletes.
func (d *deleter) marked(t *testing.T, name string, dur entity.Durability) vfs.OpenRef {
	t.Helper()
	d.pc.Session = vfs.SessionRef{ID: 1}
	req := byName(d.dir, name, vfs.OpenExisting, entity.ReadData|entity.Delete)
	req.DeleteOnClose, req.Durability = true, dur
	if dur != entity.DurabilityNone {
		req.Timeout, req.CreateID = time.Hour, [16]byte{1}
	}
	r, err := d.Open(t.Context(), d.pc, req)
	d.must(t, err)
	return r.Ref
}

// renamed is alice's rename, through ref, of the file it opened to dir's entry
// to.
func (d *deleter) renamed(ctx context.Context, ref vfs.OpenRef, to string) error {
	_, err := d.Rename(ctx, d.pc, vfs.Target{H: ref.Handle, Open: &ref}, nil, d.dir, []byte(to), false)
	return err
}

// A rename whose commit is still on its way when the service finds the entry
// where it was never lands: that commit then aborts, the open's record keeps
// the old name, and its delete on close removes the file under it.
func TestARenameFoundNotMovedNeverLands(t *testing.T) {
	d, db := lossyDeleter(t)
	ctx := t.Context()
	_, f := d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityPersistent)
	release := db.HoldCommit(errNoReply)
	if err := d.renamed(ctx, ref, "moved"); !errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrDelay) {
		t.Errorf("a rename whose commit is still on its way: %v, want ErrUnavailable and nothing that has it run again", err)
	}
	if err := release(); !errors.Is(err, kv.ErrConflict) {
		t.Errorf("the commit, once it arrives: %v, want a conflict", err)
	}
	if !d.named(t, "doc") || d.named(t, "moved") {
		t.Errorf("after it: doc there %v, moved there %v; want doc alone", d.named(t, "doc"), d.named(t, "moved"))
	}
	if got, err := d.fs.Store.Opens().Of(ctx, d.share, f.ID); err != nil || len(got) != 1 || string(got[0].Name) != "doc" {
		t.Errorf("the open's record after it: %+v, %v; want doc", got, err)
	}
	if _, err := d.Close(ctx, d.pc, ref, vfs.Seqs{}); err != nil || d.named(t, "doc") {
		t.Errorf("the last close: %v, doc there %v; want it removed", err, d.named(t, "doc"))
	}
}

// The last close of a file marked delete on close, while it is unknown whether
// a rename of it landed, removes the file under the name it has once the store
// answers, with no call to ask for it.
func TestALastCloseDuringAnUnknownRenameStillDeletes(t *testing.T) {
	d, db := lossyDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityNone)
	silence(t, db)
	if err := d.renamed(ctx, ref, "moved"); !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("a rename whose reply is lost: %v, want ErrUnavailable", err)
	}
	if _, err := d.Close(ctx, d.pc, ref, vfs.Seqs{}); err != nil {
		t.Errorf("the last close: %v", err)
	}
	if !d.named(t, "moved") {
		t.Fatal("the file is gone before the store answered")
	}
	db.SetFault(nil)
	until(t, "the file removed under its new name", func() bool {
		d.clock.Advance(openstate.SweepEvery)
		return !d.named(t, "moved")
	})
}

// The names a rename gave are its own once it has answered, though what became of
// it is asked later: its caller may use their bytes for another request by then.
// Catches the entry looked for under those other bytes, taken for moved, and a
// delete on close that then removes nothing.
func TestAnUnknownRenameKeepsItsOwnNames(t *testing.T) {
	d, db := lossyDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityNone)
	fromDir, from, toDir, to := bytes.Clone(d.dir), []byte("doc"), bytes.Clone(d.dir), []byte("moved")
	silence(t, db)
	if _, err := d.Rename(ctx, d.pc, vfs.Target{H: fromDir}, from, toDir, to, false); !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("a rename whose reply is lost: %v, want ErrUnavailable", err)
	}
	for _, b := range [][]byte{fromDir, from, toDir, to} {
		clear(b)
	}
	db.SetFault(nil)
	d.clock.Advance(openstate.SweepEvery)
	if _, err := d.Close(ctx, d.pc, ref, vfs.Seqs{}); err != nil || d.named(t, "moved") {
		t.Errorf("the last close: %v, moved there %v; want it removed", err, d.named(t, "moved"))
	}
}

// A rename whose transaction failed before its commit moved nothing, so the store
// isn't asked what became of it and the file's next change is served at once.
// Catches that failure taken for an unknown outcome: with the store failing, the
// file's renames and closes are then held back for a rename that never was.
func TestARenameThatNeverCommittedHoldsNothingBack(t *testing.T) {
	d, db := lossyDeleter(t)
	ctx := t.Context()
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityNone)
	failing, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", Action: sim.FaultAction{Err: errNoReply}})
	d.must(t, err)
	db.SetFault(failing)
	if err := d.renamed(ctx, ref, "moved"); err == nil {
		t.Error("a rename on a failing store was answered as done")
	}
	db.SetFault(nil)
	if err := d.renamed(ctx, ref, "moved"); err != nil || !d.named(t, "moved") {
		t.Errorf("the next rename: %v, moved there %v; want it done", err, d.named(t, "moved"))
	}
}

// busy is a store whose every write transaction after its first conflicts.
type busy struct{ updates atomic.Int64 }

func (b *busy) At(op string, _ []byte) (time.Duration, int, error) {
	switch op {
	case kvtest.OpUpdate:
		b.updates.Add(1)
	case kvtest.OpGet:
		if b.updates.Load() > 1 {
			return 0, 0, kv.ErrConflict
		}
	}
	return 0, 0, nil
}

// Where the look for what became of a rename conflicts for as long as it lasts,
// the next call on the file is answered ErrUnavailable, as the rename was: its
// outcome is still unknown. Catches the conflict answered as a delay, which has the
// client run the call again.
func TestAnUnknownRenameIsNoDelay(t *testing.T) {
	d, db := lossyDeleter(t)
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityPersistent)
	db.SetFault(&busy{})
	db.LoseReply(errNoReply)
	err := d.renamed(t.Context(), ref, "moved")
	db.SetFault(nil)
	if !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("a rename whose reply is lost: %v, want ErrUnavailable", err)
	}
	if _, err := d.Close(t.Context(), d.pc, ref, vfs.Seqs{}); !errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrDelay) {
		t.Errorf("the open's close while it is unknown: %v, want ErrUnavailable and no delay", err)
	}
}

// overdue is a call's context whose deadline passes when a transaction of the
// store it is given to as a fault writes, so all that follows the commit runs
// past the call's deadline.
type overdue struct {
	context.Context
	end  context.CancelFunc
	past atomic.Bool
}

func (c *overdue) Deadline() (time.Time, bool) { return time.Unix(0, 0), c.past.Load() }

func (c *overdue) At(op string, _ []byte) (time.Duration, int, error) {
	if op == kvtest.OpSet {
		c.past.Store(true)
		c.end()
	}
	return 0, 0, nil
}

// A rename over a file that landed, its reply lost and its deadline past by then,
// answers the store's error, and still releases the content of the file it
// replaced and moves the names of the moved one's opens.
func TestARenameThatLandedBesideAnErrorIsFinished(t *testing.T) {
	d, db := lossyDeleter(t)
	call := &overdue{}
	call.Context, call.end = context.WithCancel(t.Context())
	defer call.end()
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	_, over := d.fs.Create(t, d.fs.Admin, d.dir, "moved", metadata.Regular(0o644))
	d.stored(t, over.ID)
	ref := d.marked(t, "doc", entity.DurabilityPersistent)
	d.marks = &cancelling{releaser: d.marks, cancel: call.end} // a release past the deadline fails
	db.SetFault(call)
	db.LoseReply(errNoReply)
	err := d.renamed(call, ref, "moved")
	db.SetFault(nil)
	if !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("a rename whose reply is lost: %v, want ErrUnavailable", err)
	}
	if d.held(t, over.ID) {
		t.Error("the replaced file's content is still held")
	}
	if _, err := d.Close(t.Context(), d.pc, ref, vfs.Seqs{}); err != nil || d.named(t, "moved") {
		t.Errorf("the last close: %v, moved there %v; want it removed", err, d.named(t, "moved"))
	}
}

// A rename over a store that stops answering ends by itself, and is answered
// the error, though its call has no deadline.
func TestARenameWaitsBrieflyForItsOutcome(t *testing.T) {
	d, db := lossyDeleter(t)
	d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	ref := d.marked(t, "doc", entity.DurabilityNone)
	hung, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", From: 2, Action: sim.FaultAction{Err: kvtest.ErrUnanswered}})
	d.must(t, err)
	db.SetFault(hung)
	db.LoseReply(errNoReply)
	answered := make(chan error, 1)
	go func() { answered <- d.renamed(t.Context(), ref, "moved") }()
	select {
	case err := <-answered:
		if !errors.Is(err, vfs.ErrUnavailable) {
			t.Errorf("a rename whose store stopped answering: %v, want ErrUnavailable", err)
		}
	case <-time.After(5 * renameWait):
		t.Fatalf("a rename still waits %v after its store stopped answering", 5*renameWait)
	}
	db.SetFault(nil)
}

// A rename over a file another client holds open writes both files' opens with
// it: the moved file's under its new name, and the replaced file's, whose
// content stays until its last close and goes with it.
func TestARenameWritesTheOpensOfBothFiles(t *testing.T) {
	d := newDeleter(t)
	ctx := t.Context()
	_, f := d.fs.Create(t, d.fs.Admin, d.dir, "doc", metadata.Regular(0o644))
	_, over := d.fs.Create(t, d.fs.Admin, d.dir, "moved", metadata.Regular(0o644))
	d.stored(t, over.ID)
	d.marked(t, "doc", entity.DurabilityPersistent)
	held := d.opened(t, "moved", entity.ReadData)
	var released atomic.Int32
	d.engine.On(contenttest.OpDelete, func(context.Context, contenttest.Call) error { released.Add(1); return nil })
	if _, err := d.Rename(ctx, d.admin, vfs.Target{H: d.dir}, []byte("doc"), d.dir, []byte("moved"), false); err != nil {
		t.Fatal(err)
	}
	if got, err := d.fs.Store.Opens().Of(ctx, d.share, f.ID); err != nil || len(got) != 1 || string(got[0].Name) != "moved" {
		t.Errorf("the moved file's open: %+v, %v; want it stored under moved", got, err)
	}
	if got, err := d.fs.Store.Opens().Of(ctx, d.share, over.ID); err != nil || len(got) != 1 {
		t.Errorf("the replaced file's open: %+v, %v; want it stored", got, err)
	}
	if !d.held(t, over.ID) || released.Load() != 0 {
		t.Errorf("the replaced file under its open: content held %v, %d releases tried; want it left to its last close", d.held(t, over.ID), released.Load())
	}
	if _, err := d.Close(ctx, d.pc, held, vfs.Seqs{}); err != nil || d.held(t, over.ID) {
		t.Errorf("its last close: %v, its content held %v; want it released", err, d.held(t, over.ID))
	}
}

// On a share that folds case, a removal that spells an entry another way than
// the open made through it did leaves that open no name.
func TestARemovalByAnotherSpellingIsFollowed(t *testing.T) {
	d := deleterOver(t, newFoldNames(t))
	ctx := t.Context()
	h, f := d.fs.Create(t, d.fs.Admin, d.dir, "Report.txt", metadata.Regular(0o644))
	d.must(t, d.fs.Store.Namespace().Link(ctx, d.fs.Admin, d.dir, []byte("other"), h))
	d.marked(t, "Report.txt", entity.DurabilityPersistent)
	if _, err := d.Unlink(ctx, d.admin, vfs.Target{H: d.dir}, []byte("REPORT.TXT")); err != nil {
		t.Fatal(err)
	}
	if got, err := d.fs.Store.Opens().Of(ctx, d.share, f.ID); err != nil || len(got) != 1 || len(got[0].Name) != 0 {
		t.Errorf("the open's record: %+v, %v; want it with no name", got, err)
	}
}

// On a share that folds case, an open made by one spelling of a name follows a
// rename that spells it another way, so its delete on close removes the file
// under the new name.
func TestADeleteOnCloseFollowsARenameByAnotherSpelling(t *testing.T) {
	d := deleterOver(t, newFoldNames(t))
	d.fs.Create(t, d.fs.Admin, d.dir, "Report.txt", metadata.Regular(0o644))
	ref := d.marked(t, "Report.txt", entity.DurabilityNone)
	d.must(t, errOf(d.Rename(t.Context(), d.pc, vfs.Target{H: d.dir}, []byte("REPORT.TXT"), d.dir, []byte("new.txt"), false)))
	if _, err := d.Close(t.Context(), d.pc, ref, vfs.Seqs{}); err != nil || d.named(t, "new.txt") {
		t.Errorf("the last close: %v, new.txt there %v; want it removed", err, d.named(t, "new.txt"))
	}
}
