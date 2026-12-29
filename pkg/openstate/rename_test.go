package openstate

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
)

// storeRename is a rename of file's entry from in the share's root to to, in
// directory into or the root too, made as the service makes it: through Renamed,
// its transaction the store's rename.
// around, when set, runs in the transaction's place and is given it. While
// blind is set, each look for what became of it, counted in looks, fails, as a
// store that has stopped answering fails it.
type storeRename struct {
	f        *fixture
	file     FileKey
	from, to string
	into     entity.Handle
	around   func(commit func())
	blind    atomic.Bool
	looks    atomic.Int64
}

var errBlind = errors.New("the store does not answer")

func (r *storeRename) run(c context.Context) error {
	ns, root := r.f.fs.Store.Namespace(), r.f.fs.Root
	_, dir, err := root.Parse()
	if err != nil {
		return err
	}
	into, toDir := root, dir
	if r.into != nil {
		into = r.into
		if _, toDir, err = into.Parse(); err != nil {
			return err
		}
	}
	from, to := []byte(r.from), []byte(r.to)
	var stored error
	return r.f.Opens().Renamed(c, r.file, dir, from, toDir, to, r.f.fs.Share.Fold, &RenameTx{
		Write: func(c context.Context, recs []entity.OpenRecord) error {
			commit := func() { _, stored = ns.Rename(c, r.f.fs.Admin, root, from, into, to, nil, recs...) }
			if r.around != nil {
				r.around(commit)
			} else {
				commit()
			}
			return stored
		},
		Moved: func(c context.Context) (bool, error) {
			r.looks.Add(1)
			switch {
			case !errors.Is(stored, kv.ErrInDoubt):
				return false, nil
			case r.blind.Load():
				return false, errBlind
			case c.Err() != nil:
				return false, c.Err() // a store that waits for its answer ends with its context
			}
			return ns.RenameLanded(c, r.file.ID, root, from, into, to)
		},
	})
}

// bare is the transaction of a rename that moves no open with a record, of an
// entry in no store.
var bare = &RenameTx{Write: func(_ context.Context, recs []entity.OpenRecord) error {
	if len(recs) != 0 {
		return fmt.Errorf("%d records to write with the rename, want none", len(recs))
	}
	return nil
}}

// lostRename is file's entry doc renamed to moved, landed or not, over a store
// that lost the reply and has not answered since: whether it landed is unknown.
func lostRename(t *testing.T, f *fixture, st *failing, file FileKey, landed bool) *storeRename {
	t.Helper()
	r := &storeRename{f: f, file: file, from: "doc", to: "moved"}
	r.blind.Store(true)
	if landed {
		st.loseAt.Store(st.updates.Load() + 1)
	} else {
		st.doubtAt.Store(st.updates.Load() + 1)
	}
	if err := r.run(ctx); !errors.Is(err, errWrite) {
		t.Fatalf("a rename whose reply was lost: %v, want the store's error", err)
	}
	return r
}

// A rename's transaction writes the new name in the records of the persistent
// opens it moves: a store that takes no write after it, as at a crash, still
// holds each under the entry's name, and its client reconnects.
func TestARenameWritesTheRecordsWithTheEntry(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
	st.failFrom.Store(st.updates.Load() + 2)
	if err := (&storeRename{f: f, file: file, from: "doc", to: "moved"}).run(ctx); err != nil {
		t.Fatal(err)
	}
	f.Stop()
	st.failFrom.Store(0)
	g := reopen(t, fs, f.clock)
	back, err := g.reconnect(a, o, ReconnectMatch{Share: file.Share, Create: [16]byte{1}}, s2)
	if err != nil || string(back.Open.Name) != "moved" {
		t.Errorf("reconnected after a crash that followed the rename: %+v, %v; want its entry's new name", back.Open, err)
	}
}

// No other write of a record a rename moves lands between the rename's reading
// it and its opens' move, before the rename's commit or after it: neither puts
// the old name back nor undoes the other.
func TestARenameKeepsOtherWritesOfItsRecordsOut(t *testing.T) {
	for _, when := range []string{"before its commit", "after its commit"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smbMachine("pc-a"))
			file, r := f.fileIn(t, "doc")
			r.Access, r.Channel = rd|wr, 5
			o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
			raised := make(chan error, 1)
			raise := func() {
				go func() {
					_, left, err := f.Opens().Channel(ctx, a, o.ID, 6, false)
					if err == nil {
						left()
					}
					raised <- err
				}()
				fs := &f.files[file.ID[0]]
				for deadline, waits := time.Now().Add(5*time.Second), false; !waits && len(raised) == 0; time.Sleep(time.Millisecond) {
					fs.mu.Lock()
					waits = fs.entries[file.ID].users == 2
					fs.mu.Unlock()
					if time.Now().After(deadline) {
						t.Error("the other request neither waited nor ran within 5 s")
						return
					}
				}
			}
			rename := &storeRename{f: f, file: file, from: "doc", to: "moved", around: func(commit func()) {
				if when == "before its commit" {
					raise()
					commit()
				} else {
					commit()
					raise()
				}
			}}
			if err := errors.Join(rename.run(ctx), <-raised); err != nil {
				t.Fatal(err)
			}
			g := f.restart(t)
			if got := g.stored(t, file); len(got) != 1 || string(got[0].Name) != "moved" || got[0].ChannelSeq != 6 {
				t.Errorf("stored after both: %+v, want the name moved and the channel sequence 6", got)
			}
		})
	}
}

// A rename the store refused moves no name, in the record or the open, and
// asks the store nothing more, so a store with no space left can still be
// asked to remove the file.
func TestARefusedRenameMovesNothing(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
	was := st.updates.Load()
	st.fail.Store(true)
	err := (&storeRename{f: f, file: file, from: "doc", to: "moved"}).run(ctx)
	st.fail.Store(false)
	if !errors.Is(err, errWrite) {
		t.Fatalf("a rename over a refusing store: %v, want its error", err)
	}
	if n := st.updates.Load() - was; n != 1 {
		t.Errorf("the refused rename asked the store for %d writes, want 1", n)
	}
	if _, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || string(name) != "doc" {
		t.Errorf("the open's entry after it: %q, %v; want doc", name, err)
	}
	if got := f.stored(t, file); len(got) != 1 || string(got[0].Name) != "doc" {
		t.Errorf("stored after it: %+v, want doc", got)
	}
	if err := f.Checks().CheckChange(ctx, a, file, nil, ChangeRemove); err != nil {
		t.Errorf("a removal after it: %v, want it admitted", err)
	}
}

// A rename to a new name is refused with no transaction to make it, and moves
// nothing. Catches names moved for an entry that stays where it is.
func TestARenameNeedsItsTransaction(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smb("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	o := f.mustOpen(t, a, file, r)
	if err := f.Opens().Renamed(ctx, file, r.Via, []byte("doc"), r.Via, []byte("moved"), f.fs.Share.Fold, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("a rename with no transaction: %v, want ErrInvalid", err)
	}
	if _, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || string(name) != "doc" {
		t.Errorf("the open's entry after it: %q, %v; want doc", name, err)
	}
}

// A rename that committed and answered an error all the same, its request over
// by then, moves its opens' names, so the next write of a record keeps the new
// one.
func TestARenameThatLandedBesideAnErrorIsFollowed(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd | wr
	o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
	c, end := context.WithCancel(ctx)
	st.loseAt.Store(st.updates.Load() + 1)
	rename := &storeRename{f: f, file: file, from: "doc", to: "moved", around: func(commit func()) { commit(); end() }}
	if err := rename.run(c); !errors.Is(err, errWrite) {
		t.Fatalf("a rename whose reply was lost: %v, want the store's error", err)
	}
	f.mustLock(t, a, file, LockReq{Owner: smbOwner(a, o), Open: byID(o), Ranges: []LockRange{x(0, 10)}})
	if err := f.Opens().Update(ctx, a, o.ID, OpenUpdate{Suspend: entity.TimeModify}); err != nil {
		t.Fatal(err)
	}
	g := f.restart(t)
	if got := g.stored(t, file); len(got) != 1 || string(got[0].Name) != "moved" || got[0].Suspended != entity.TimeModify {
		t.Errorf("stored after a later write: %+v, want the name moved and the times suspended", got)
	}
}

// While it is unknown whether a rename landed, each call that would write or
// delete a record of the file's opens, match a reconnect to one or change the
// file is refused, and changes nothing; once the store answers, each succeeds
// under the name the entry has.
func TestAnUnknownRenameHoldsTheFilesRecords(t *testing.T) {
	type held struct {
		*fixture
		a, b   Caller
		file   FileKey
		o, bys Open // a's persistent open, and b's volatile one, marked delete on close
	}
	calls := map[string]struct {
		parked bool // a's session has ended
		call   func(h *held) error
	}{
		"a lock": {call: func(h *held) error {
			_, err := h.lock(h.a, h.file, LockReq{Owner: smbOwner(h.a, h.o), Open: byID(h.o), Ranges: []LockRange{x(0, 10)}})
			return err
		}},
		"a change of the open": {call: func(h *held) error {
			return h.Opens().Update(ctx, h.a, h.o.ID, OpenUpdate{Suspend: entity.TimeModify})
		}},
		"a newer channel sequence": {call: func(h *held) error {
			_, left, err := h.Opens().Channel(ctx, h.a, h.o.ID, 6, false)
			if err == nil {
				left()
			}
			return err
		}},
		"another persistent open": {call: func(h *held) error {
			_, err := h.open(h.b, h.file, keep(OpenRequest{Access: rd}, entity.DurabilityPersistent, s2, time.Hour, 2))
			return err
		}},
		"a reconnect": {parked: true, call: func(h *held) error {
			_, err := h.reconnect(h.a, h.o, ReconnectMatch{Share: h.file.Share, Create: [16]byte{1}}, s3)
			return err
		}},
		"an unlink's check": {call: func(h *held) error {
			return h.Checks().CheckChange(ctx, h.a, h.file, nil, ChangeRemove)
		}},
		"an unlink's records": {call: func(h *held) error {
			_, commit, err := h.Opens().Durable(ctx, h.file)
			if err == nil {
				commit(false)
			}
			return err
		}},
		"a second rename": {call: func(h *held) error {
			return (&storeRename{f: h.fixture, file: h.file, from: "moved", to: "again"}).run(ctx)
		}},
		"the persistent open's close": {call: func(h *held) error {
			_, err := h.Opens().Close(ctx, h.a, refOf(h.o), Seqs{})
			return err
		}},
		"a close that marks the file": {call: func(h *held) error {
			_, err := h.Opens().Close(ctx, h.b, refOf(h.bys), Seqs{})
			return err
		}},
	}
	for name, c := range calls {
		t.Run(name, func(t *testing.T) {
			fs, st := failingFS(t)
			h := &held{fixture: reopen(t, fs, &fakeClock{})}
			h.a, h.b = h.caller(t, smbMachine("pc-a")), h.caller(t, smbMachine("pc-b"))
			file, r := h.fileIn(t, "doc")
			r.Access, r.Channel = rd|wr, 5
			h.file, h.o = file, h.mustOpen(t, h.a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
			r.Access, r.DeleteOnClose = rd|del, true
			h.bys = h.mustOpen(t, h.b, file, keep(r, entity.DurabilityNone, s2, 0, 0))
			if c.parked {
				h.disconnect(t, h.a, s1)
			}
			rename := lostRename(t, h.fixture, st, file, true)
			was, wrote := h.stored(t, file), st.updates.Load()
			if err := c.call(h); !errors.Is(err, errBlind) {
				t.Errorf("while it is unknown: %v, want the error the look answered", err)
			}
			if got := h.stored(t, file); !reflect.DeepEqual(got, was) || h.pendingStored(t, file) || len(h.storedLocks(t, file, h.o)) != 0 || st.updates.Load() != wrote {
				t.Errorf("stored after the refusal: %+v, want %+v and nothing written", got, was)
			}
			if _, held := h.entryOf(file.ID).opens[h.o.Ref.Token]; !held {
				t.Error("the persistent open is gone")
			}
			rename.blind.Store(false)
			h.clock.skip(settleAgain)
			if err := c.call(h); err != nil {
				t.Errorf("once it is known: %v", err)
			}
			for _, rec := range h.stored(t, file) {
				if rec.ID == h.o.ID && string(rec.Name) == "doc" {
					t.Errorf("stored after it: %+v, the entry's old name", rec)
				}
			}
		})
	}
}

// A disconnected persistent open whose Timeout runs out while it is unknown
// whether a rename landed stays until the timer learns it, and then closes.
func TestAnUnknownRenameHoldsATimeout(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Minute, 1))
	f.disconnect(t, a, s1)
	rename := lostRename(t, f, st, file, true)
	was := f.stored(t, file)
	f.idle(2 * time.Minute)
	if got := f.stored(t, file); len(got) != 1 || !reflect.DeepEqual(got, was) {
		t.Errorf("stored past the Timeout, the rename unknown: %+v, want %+v", got, was)
	}
	rename.blind.Store(false)
	f.idle(settleAgain)
	if got := f.stored(t, file); len(got) != 0 || f.entryOf(file.ID) != nil {
		t.Errorf("stored once it is known: %+v, want the open closed", got)
	}
}

// A reconnect to a durable open, which is in no record, is refused too while it
// is unknown whether a rename landed, and finds the open under the entry's name
// once it is known.
func TestAnUnknownRenameHoldsADurableOpensReconnect(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smb("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access, r.Lease, r.Want = rd, LeaseKey{1}, rh
	o := f.mustOpen(t, a, file, keep(r, entity.DurabilityDurable, s1, time.Minute, 1))
	f.disconnect(t, a, s1)
	rename := lostRename(t, f, st, file, true)
	m := ReconnectMatch{Share: file.Share, Create: [16]byte{1}, Lease: LeaseKey{1}}
	if _, err := f.reconnect(a, o, m, s2); !errors.Is(err, errBlind) {
		t.Errorf("while it is unknown: %v, want the error the look answered", err)
	}
	rename.blind.Store(false)
	f.clock.skip(settleAgain)
	if back, err := f.reconnect(a, o, m, s2); err != nil || string(back.Open.Name) != "moved" {
		t.Errorf("once it is known: %+v, %v; want the open under moved", back.Open, err)
	}
}

// A store that did not say what became of a rename is asked nothing more for
// settleAgain, by the calls on that file, on another or by the timer, which are
// answered what it said last; then one of them asks. Catches each call waiting
// for the store in turn, which holds the last of many up for all their waits.
func TestAnUnknownRenameIsNotLookedForByEachCall(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	var files [2]FileKey
	var renames [2]*storeRename
	for i, name := range []string{"doc", "other"} {
		var r OpenRequest
		files[i], r = f.fileIn(t, name)
		r.Access = rd
		f.mustOpen(t, a, files[i], keep(r, entity.DurabilityPersistent, s1, time.Hour, byte(i+1)))
		renames[i] = &storeRename{f: f, file: files[i], from: name, to: name + " moved"}
		renames[i].blind.Store(true)
		st.loseAt.Store(st.updates.Load() + 1)
		if err := renames[i].run(ctx); !errors.Is(err, errWrite) {
			t.Fatalf("a rename whose reply was lost: %v, want the store's error", err)
		}
	}
	looks := func() int64 { return renames[0].looks.Load() + renames[1].looks.Load() }
	calls := func(want error) {
		t.Helper()
		for range 3 {
			for _, file := range files {
				if err := f.Checks().CheckChange(ctx, a, file, nil, ChangeRemove); !errors.Is(err, want) {
					t.Errorf("a removal: %v, want %v", err, want)
				}
			}
		}
	}
	if n := looks(); n != 2 {
		t.Fatalf("%d looks by the two renames, want one each", n)
	}
	calls(errBlind)
	f.idle(settleAgain - 1)
	if n := looks(); n != 2 {
		t.Errorf("%d looks within %v of the last, want no more than the renames' own 2", n, settleAgain)
	}
	f.clock.skip(1)
	calls(errBlind)
	if n := looks(); n != 3 {
		t.Errorf("%d looks once %v passed, want one more", n, settleAgain)
	}
	renames[0].blind.Store(false)
	renames[1].blind.Store(false)
	f.clock.skip(settleAgain)
	calls(nil)
}

// A file another client's close marks for deletion as a rename of it begins is
// deleted under its new name, after a crash too: the mark's record follows the
// rename, whether it was committed, was found out later by the timer, by a call,
// as the shard was served anew or as the share moved, or the record's write
// failed at first. Catches the old name kept there, under which the last close
// after a crash removes nothing.
func TestARenameMovesTheRecordOfAPendingDelete(t *testing.T) {
	const byTimer, byCall, refused = "found out by the timer", "found out by a call", "the record refused"
	const servedAnew, shareMoved = "the shard served anew", "the share moved"
	for _, when := range []string{"committed", byTimer, byCall, servedAnew, shareMoved, refused} {
		t.Run(when, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			a, b := f.caller(t, smbMachine("pc-a")), f.caller(t, smb("pc-b"))
			file, r := f.fileIn(t, "doc")
			r.Access = rd
			o := f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
			r.Access, r.DeleteOnClose = rd|del, true
			f.close(t, b, f.mustOpen(t, b, file, r))
			sub, dir := fs.Create(t, fs.Admin, fs.Root, "sub", metadata.NewFile{Type: entity.Directory, Mode: 0o755})
			rename := &storeRename{f: f, file: file, from: "doc", to: "moved", into: sub}
			var want error
			switch when {
			case byTimer, byCall, servedAnew, shareMoved:
				want = errWrite
				rename.blind.Store(true)
				st.loseAt.Store(st.updates.Load() + 1)
			case refused:
				st.updateAt.Store(st.updates.Load() + 2)
			}
			if err := rename.run(ctx); !errors.Is(err, want) {
				t.Fatalf("the rename: %v, want %v", err, want)
			}
			rename.blind.Store(false)
			switch when {
			case byTimer, refused:
				f.idle(settleAgain)
			case byCall:
				f.clock.skip(settleAgain) // the timer doesn't run
				if _, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || string(name) != "moved" {
					t.Fatalf("the open's name once the rename is known: %q, %v; want moved", name, err)
				}
			case servedAnew:
				f.clock.skip(settleAgain)
				if err := f.Recovery().ServeShard(ctx, file.Share, file.Shard, instances.Add(1)); err != nil {
					t.Fatal(err)
				}
			case shareMoved:
				f.clock.skip(settleAgain)
				if err := f.Recovery().DropShare(ctx, file.Share, ShareMoved, netip.Addr{}); err != nil {
					t.Fatal(err)
				}
			}
			if d, ok, err := fs.Store.Opens().DeletePending(ctx, file.Share, file.ID); err != nil || !ok || string(d.Name) != "moved" || d.Parent != dir.ID {
				t.Errorf("the mark's record: %+v, %v, %v; want moved in %v", d, ok, err, dir.ID)
			}
		})
	}
}

// A share removed while it is unknown whether a rename of an open file landed
// leaves nothing of that file in the table, and does not ask the store. Catches
// a removal that waits, with every client's calls behind it, for an answer it has
// no use for.
func TestARemovedShareEndsAnUnknownRename(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	a := f.caller(t, smbMachine("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	f.mustOpen(t, a, file, keep(r, entity.DurabilityPersistent, s1, time.Hour, 1))
	rename := lostRename(t, f, st, file, true)
	looks := rename.looks.Load()
	f.clock.skip(settleAgain) // so that the next call would ask
	if err := f.Recovery().DropShare(ctx, f.fs.Share.ID, ShareRemoved, netip.Addr{}); err != nil {
		t.Fatal(err)
	}
	if n := rename.looks.Load() - looks; n != 0 {
		t.Errorf("the removal asked the store %d times, want none", n)
	}
	if f.entryOf(file.ID) != nil {
		t.Error("the removed share's file is still in the table")
	}
}

// The last close of a file marked delete on close, its open in no record,
// hands over no unlink while it is unknown whether a rename landed. The timer,
// asked by no call, learns it and hands the unlink over under the name the
// entry has.
func TestALastCloseWaitsForAnUnknownRename(t *testing.T) {
	for want, landed := range map[string]bool{"moved": true, "doc": false} {
		t.Run(want, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			a := f.caller(t, smb("pc-a"))
			file, r := f.fileIn(t, "doc")
			r.Access, r.DeleteOnClose = rd|del, true
			o := f.mustOpen(t, a, file, r)
			rename := lostRename(t, f, st, file, landed)
			if res := f.close(t, a, o); res.Unlink != nil {
				t.Errorf("the last close: %+v, want no unlink of a name not known", res.Unlink)
			}
			f.idle(settleAgain)
			f.later.Wait()
			if len(f.sink.closed) != 0 {
				t.Errorf("handed over while it is unknown: %+v", f.sink.closed)
			}
			rename.blind.Store(false)
			f.idle(settleAgain)
			f.later.Wait()
			got := f.sink.closed
			if len(got) != 1 || got[0].f != file.ID || got[0].r.Unlink == nil || string(got[0].r.Unlink.Name) != want || got[0].r.Unlink.Parent != r.Via {
				t.Fatalf("handed over once it is known: %+v, want one unlink of %s", got, want)
			}
			if f.entryOf(file.ID) != nil {
				t.Error("the file is still in the table")
			}
		})
	}
}

// An open made through an entry keeps its name when the file's entry of the
// same name in another directory is renamed.
func TestARenameFollowsItsOwnEntryAlone(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smb("pc-a"))
	file, r := f.fileIn(t, "doc")
	r.Access = rd
	o := f.mustOpen(t, a, file, r)
	other := entity.NewFileID()
	if err := f.Opens().Renamed(ctx, file, other, []byte("doc"), other, []byte("moved"), f.fs.Share.Fold, bare); err != nil {
		t.Fatal(err)
	}
	if dir, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || dir != r.Via || string(name) != "doc" {
		t.Errorf("the open's entry: %q in %v, %v; want doc in %v", name, dir, err, r.Via)
	}
}

// An open follows a rename, and a removal, that spells its entry another way
// the share folds to one name; on a share that tells the two apart, it does
// not.
func TestARenameFollowsTheSharesFold(t *testing.T) {
	for fold, want := range map[entity.FoldRule]string{entity.FoldUpcase: "new.txt", entity.FoldIdentity: "Report.txt"} {
		t.Run(fold.String(), func(t *testing.T) {
			f := reopen(t, metadatatest.NewFoldFS(t, memKV, fold), &fakeClock{})
			a := f.caller(t, smb("pc-a"))
			file, r := f.fileIn(t, "Report.txt")
			if fold == entity.FoldIdentity {
				if err := f.fs.Store.Namespace().Link(ctx, f.fs.Admin, f.fs.Root, []byte("REPORT.TXT"), entity.NewHandle(file.Share, file.ID)); err != nil {
					t.Fatal(err)
				}
			}
			r.Access = rd
			o := f.mustOpen(t, a, file, r)
			if err := (&storeRename{f: f, file: file, from: "REPORT.TXT", to: "new.txt"}).run(ctx); err != nil {
				t.Fatal(err)
			}
			if _, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || string(name) != want {
				t.Errorf("the open's entry after the rename: %q, %v; want %s", name, err, want)
			}
			if err := f.Opens().Renamed(ctx, file, r.Via, []byte("NEW.TXT"), entity.FileID{}, nil, fold, nil); err != nil {
				t.Fatal(err)
			}
			if _, name, err := f.Opens().Entry(ctx, a, file, refOf(o)); err != nil || (name == nil) != (fold == entity.FoldUpcase) {
				t.Errorf("the open's entry after the removal: %q, %v", name, err)
			}
		})
	}
}
