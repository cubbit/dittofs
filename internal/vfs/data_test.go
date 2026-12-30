package vfs

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"

	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// opener opens name in the share's root as c, asking access, and answers
// the open's reference.
func (s *attrs) opener(t *testing.T, c vfs.Call, name string, access vfs.Access) vfs.OpenRef {
	t.Helper()
	r, err := s.Open(t.Context(), c, byName(s.fs.Root, name, vfs.OpenExisting, access))
	s.must(t, err)
	return r.Ref
}

// smb is a call from a new SMB client named name, signed in as p.
func (s *attrs) smb(t *testing.T, name string, p entity.Principal) vfs.Call {
	t.Helper()
	return (&names{shares: s.shares}).smbClient(t, name, p)
}

// A write is read back, the read answering whether it reached the end, and
// a caller with no read right on the file is refused an anonymous read.
func TestAWriteIsReadBack(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	alice := proven(s.alice.Principal, inLab)
	w, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable)
	if err != nil || w.N != 5 || w.WCC.After.Size != 5 {
		t.Fatalf("Write: %+v, %v", w, err)
	}
	buf := make([]byte, 3)
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf); err != nil || rd.N != 3 || rd.EOF || string(buf) != "hel" {
		t.Errorf("Read of the start: %d %v %q, %v", rd.N, rd.EOF, buf[:rd.N], err)
	}
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 3, buf); err != nil || rd.N != 2 || !rd.EOF || string(buf[:rd.N]) != "lo" {
		t.Errorf("Read to the end: %d %v %q, %v", rd.N, rd.EOF, buf[:rd.N], err)
	}
	if _, err := s.Read(ctx, proven(s.bob.Principal, inLab), vfs.Anonymous(h), 0, buf); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("bob's anonymous read of alice's 0600 file: %v, want ErrAccess", err)
	}
}

// After an unstable write, Lookup answers the file GetAttr does, the staged
// size included, not the record last committed.
func TestLookupAnswersStagedWrites(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	alice := proven(s.alice.Principal, inLab)
	if _, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable); err != nil {
		t.Fatalf("Write: %v", err)
	}
	want, err := s.GetAttr(ctx, alice, h)
	s.must(t, err)
	_, got, err := s.Lookup(ctx, alice, s.fs.Root, []byte("f"))
	s.must(t, err)
	if got.Size != 5 || !reflect.DeepEqual(got, want) {
		t.Errorf("Lookup's File after a staged write: size %d, %+v; want GetAttr's, size %d, %+v", got.Size, got, want.Size, want)
	}
}

// V3: a write open state refuses, here while it recalls another client's
// lease, stages no byte and clears no setuid bit.
func TestAWriteRefusedByOpenStateChangesNothing(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o6777)
	pc := s.smb(t, "pc", s.alice.Principal)
	who := openstate.Caller{Client: pc.Client, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	r, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, h)), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData,
		Want: openstate.GrantRead | openstate.GrantWrite, Lease: openstate.LeaseKey{1}})
	s.must(t, err)
	if r.Grant == nil || r.Grant.Kind&openstate.GrantWrite == 0 {
		t.Fatalf("open state offered no write lease to recall: %+v", r.Grant)
	}
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a refused write was staged") })
	_, err = s.Write(ctx, proven(s.bob.Principal, inLab), vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
	var delay *vfs.Delay
	if !errors.As(err, &delay) || delay.Cause != vfs.DelayRecall {
		t.Errorf("a write under another client's lease: %v, want ErrDelay DelayRecall", err)
	}
	if m := s.record(t, h).Mode; m != 0o6777 {
		t.Errorf("the refused write left mode %o", m)
	}
}

// V22: bob's write of no byte into alice's setuid file returns once judged,
// beside another client's write lease: it recalls no lease, calls no engine
// Write, leaves the mode and mtime as they were, and answers the file's
// attributes as its WCC. A deallocate of no byte does the same. A read of no
// byte calls no engine Read and answers end of file as off >= size.
func TestAnEmptyWriteOrReadChangesNothingAndRecallsNothing(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o6777)
	admin := proven(s.fs.Admin.Principal, inLab)
	_, err := s.Write(ctx, admin, vfs.Anonymous(h), 0, []byte("data"), vfs.Unstable)
	s.must(t, err)
	pc := s.smb(t, "pc", s.alice.Principal)
	who := openstate.Caller{Client: pc.Client, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	r, err := s.tab.Opens().Open(ctx, who, keyOf(s.record(t, h)), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData,
		Want: openstate.GrantRead | openstate.GrantWrite, Lease: openstate.LeaseKey{1}})
	s.must(t, err)
	if r.Grant == nil || r.Grant.Kind&openstate.GrantWrite == 0 {
		t.Fatalf("open state offered no write lease: %+v", r.Grant)
	}
	before, err := s.GetAttr(ctx, admin, h)
	s.must(t, err)
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a write of no byte called the engine") })
	s.on(contenttest.OpRead, func(entity.FileID) { t.Error("a read of no byte called the engine") })
	s.on(contenttest.OpDeallocate, func(entity.FileID) { t.Error("a deallocate of no byte called the engine") })
	defer func() {
		s.on(contenttest.OpWrite, nil)
		s.on(contenttest.OpRead, nil)
		s.on(contenttest.OpDeallocate, nil)
	}()
	bob := proven(s.bob.Principal, inLab)
	wantWCC := func(what string, off int64, w vfs.WCC) {
		t.Helper()
		if w.Before == nil || w.Before.Mode != 0o6777 || w.Before.Size != 4 || w.After.Mode != 0o6777 || w.After.Size != 4 {
			t.Errorf("bob's %s of no byte at %d: WCC before set %v, after mode %o size %d; want mode 6777 size 4 before and after",
				what, off, w.Before != nil, w.After.Mode, w.After.Size)
		}
	}
	for _, off := range []int64{0, 4, 9} {
		wr, err := s.Write(ctx, bob, vfs.Anonymous(h), off, nil, vfs.Unstable)
		if err != nil {
			t.Errorf("bob's write of no byte at %d beside alice's lease: %v, want nil", off, err)
		}
		wantWCC("write", off, wr.WCC)
		w, err := s.Deallocate(ctx, bob, vfs.Anonymous(h), off, 0)
		if err != nil {
			t.Errorf("bob's deallocate of no byte at %d beside alice's lease: %v, want nil", off, err)
		}
		wantWCC("deallocate", off, w)
		if rd, err := s.Read(ctx, bob, vfs.Anonymous(h), off, nil); err != nil || rd.EOF != (off >= 4) {
			t.Errorf("bob's read of no byte at %d: eof %v, %v; want eof %v", off, rd.EOF, err, off >= 4)
		}
	}
	after, err := s.GetAttr(ctx, admin, h)
	s.must(t, err)
	if after.Mode != 0o6777 || !after.Modify.Equal(before.Modify) {
		t.Errorf("after writes of no byte: mode %o, mtime %v; want 6777, %v", after.Mode, after.Modify, before.Modify)
	}
}

// V7: a write holds its file's admission lock from open state's check to
// the bytes staged, and a lock takes it too, so a mandatory lock is ordered
// wholly before the write, which it then refuses, or wholly after it: a lock
// asked while the write stages is granted only once the write has answered.
func TestALockIsOrderedWhollyBeforeOrAfterAWrite(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	lock := func(name string) error {
		_, err := s.Lock(ctx, pc, ref, vfs.LockReq{
			Owner:  vfs.LockOwner{Client: pc.Client, Name: []byte(name), Stack: true},
			Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: 10}, Exclusive: true}},
		})
		return err
	}
	bob := proven(s.bob.Principal, inLab)

	// After: a lock asked while the write stages its bytes waits for the
	// write to stage them, and is granted then.
	var locked chan error
	var staged atomic.Bool
	s.on(contenttest.OpWrite, func(entity.FileID) {
		locked = make(chan error, 1)
		go func() {
			err := lock("after")
			if !staged.Load() {
				err = errors.New("granted before the write staged")
			}
			locked <- err
		}()
		until(t, "the lock waiting for the write's admission lock", func() bool {
			return s.locks.Waiters(lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(h))}}) > 0
		})
		staged.Store(true)
	})
	_, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
	if err != nil {
		t.Fatalf("the write before the lock: %v", err)
	}
	s.on(contenttest.OpWrite, nil)
	if err := <-locked; err != nil {
		t.Fatalf("the lock asked during the write: %v", err)
	}

	// The lock holds the admission lock while open state grants it, so no
	// write can start between its check and its grant.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	s.lockState = probedLocks{Locks: s.lockState, probe: func() {
		if unlock, err := s.locks.Take(gone, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(h))}}); err == nil {
			unlock()
			t.Error("the admission lock was free while open state granted the lock")
		}
	}}
	if _, err := s.Lock(ctx, pc, ref, vfs.LockReq{Owner: vfs.LockOwner{Client: pc.Client, Name: []byte("probed"), Stack: true}, Ranges: span(20, 1, true)}); err != nil {
		t.Fatalf("the probed lock: %v", err)
	}

	// Before: the lock held, the write meets it and stages nothing.
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a write under a mandatory lock was staged") })
	if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("y"), vfs.Unstable); !errors.Is(err, vfs.ErrLocked) {
		t.Errorf("a write under another's exclusive lock: %v, want ErrLocked", err)
	}
}

// probedLocks is open state's locks running probe before each Lock.
type probedLocks struct {
	openstate.Locks
	probe func()
}

func (p probedLocks) Lock(ctx context.Context, who openstate.Caller, f openstate.FileKey, r openstate.LockReq) (openstate.LockResult, error) {
	p.probe()
	return p.Locks.Lock(ctx, who, f, r)
}

// A read and a deallocate hold the file's admission lock from open state's
// check to the engine's call, as a write does, so no lock, open or grant
// that conflicts lands between them: a take that may not wait finds it held.
func TestAReadAndADeallocateHoldTheAdmissionLock(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	id := fileOf(h)
	alice := proven(s.alice.Principal, inLab)
	_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable)
	s.must(t, err)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	probe := func(what string) func(entity.FileID) {
		return func(entity.FileID) {
			if unlock, err := s.locks.Take(gone, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(id)}}); err == nil {
				unlock()
				t.Errorf("the admission lock was free between the %s's check and the engine's call", what)
			}
		}
	}
	s.on(contenttest.OpRead, probe("read"))
	s.on(contenttest.OpDeallocate, probe("deallocate"))
	if _, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, make([]byte, 5)); err != nil {
		t.Errorf("Read: %v", err)
	}
	if _, err := s.Deallocate(ctx, alice, vfs.Anonymous(h), 0, 2); err != nil {
		t.Errorf("Deallocate: %v", err)
	}
}

// V16: a client's GetAttr after another's acknowledged write answers a
// greater Version, before anything commits, and so after every write.
func TestEveryWriteAdvancesTheVersion(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	seen, err := s.GetAttr(ctx, alice, h)
	s.must(t, err)
	for i := range 3 {
		_, err := s.Write(ctx, bob, vfs.Anonymous(h), int64(i), []byte("x"), vfs.Unstable)
		s.must(t, err)
		got, err := s.GetAttr(ctx, alice, h)
		s.must(t, err)
		if !seen.Version.Less(got.Version) {
			t.Errorf("write %d: Version %v after one acknowledged, was %v", i, got.Version, seen.Version)
		}
		seen = got
	}
}

// V18: bob presenting alice's open is NotYours, writing a file alice may
// write and he may not, then one both may, on alice's own NFSv4.0 client,
// where the opener is the whole check, and on his own client; alice's open
// still writes after.
func TestAnOpenWritesOnlyForItsOpener(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	alice := s.user(t, "alice40", "2000", s.share, entity.AccessReadWrite)
	s.user(t, "bob40", "2001", s.share, entity.AccessReadWrite)
	s.file(t, "hers", alice.Principal, 0o644)
	s.file(t, "both", alice.Principal, 0o666)
	a := s.nfs41(t, "a-host", 2000, 0) // no session: NFSv4.0
	b := s.nfs41(t, "b-host", 2001, 0)
	onHers := a
	onHers.Identity = s.as(t, 2001, inLab).Identity
	for _, name := range []string{"hers", "both"} {
		ref := s.opener(t, a, name, entity.ReadData|entity.WriteData)
		for how, bob := range map[string]vfs.Call{"on alice's client": onHers, "on his own": b} {
			s.on(contenttest.OpWrite, func(entity.FileID) { t.Errorf("%s: bob's write through alice's open was staged", name) })
			if _, err := s.Write(ctx, bob, ref, 0, []byte("bob"), vfs.Unstable); !notYours(err) {
				t.Errorf("%s: bob %s writing through alice's open: %v, want NotYours", name, how, err)
			}
		}
		s.on(contenttest.OpWrite, nil)
		if _, err := s.Write(ctx, a, ref, 0, []byte("alice"), vfs.Unstable); err != nil {
			t.Errorf("%s: alice's write through her open after bob's: %v", name, err)
		}
	}
}

// V19: a write through an open on a continuously available share is
// committed over its extent before it is answered, whatever it asked; an
// unstable write elsewhere, or with no open, is not, and a stable one
// always is.
func TestAWriteOnAContinuouslyAvailableShareIsStable(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	write := func(ref vfs.OpenRef, off int64, st vfs.Stability) []entity.Extent {
		t.Helper()
		commits := s.synced()
		_, err := s.Write(ctx, pc, ref, off, []byte("abc"), st)
		s.must(t, err)
		return *commits
	}
	if got := write(ref, 0, vfs.Unstable); len(got) != 0 {
		t.Errorf("an unstable write through an open: committed %v", got)
	}
	if got := write(vfs.Anonymous(h), 0, vfs.FileSync); len(got) != 1 || got[0] != (entity.Extent{Offset: 0, Length: 3}) {
		t.Errorf("a stable write: committed %v, want its extent", got)
	}
	p, err := s.cp.ExportPolicy(ctx, s.share)
	s.must(t, err)
	p.SMB |= entity.SMBContinuouslyAvailable
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, p, 0)))
	if got := write(ref, 7, vfs.Unstable); len(got) != 1 || got[0] != (entity.Extent{Offset: 7, Length: 3}) {
		t.Errorf("an unstable write through an open on a continuously available share: committed %v, want its extent", got)
	}
	if got := write(vfs.Anonymous(h), 0, vfs.Unstable); len(got) != 0 {
		t.Errorf("an unstable write with no open there: committed %v", got)
	}
}

// V20, V25: the journal's capacity refusal reaches the caller as ErrDelay
// DelayCapacity, a retry, from a write and from a commit, never ErrNoSpace.
func TestACapacityRefusalIsADelay(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	alice := proven(s.alice.Principal, inLab)
	full := &vfs.Delay{Cause: vfs.DelayCapacity}
	s.fail(contenttest.OpWrite, full)
	s.fail(contenttest.OpCommit, full)
	_, werr := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
	_, cerr := s.Commit(ctx, alice, vfs.Anonymous(h), 0, 0)
	for name, err := range map[string]error{"Write": werr, "Commit": cerr} {
		var delay *vfs.Delay
		if !errors.As(err, &delay) || delay.Cause != vfs.DelayCapacity || errors.Is(err, vfs.ErrNoSpace) {
			t.Errorf("%s with the journal full: %v, want ErrDelay DelayCapacity", name, err)
		}
	}
}

// V25: Write answers the verifier sampled before staging, a stable one too,
// and Commit the one sampled after its sync; a stable write whose Commit
// answers another verifier is ErrDelay (DelayCommit), as a loss may have
// taken it; an SMB flush through each of two opens of a file across a loss
// fails ErrLost once, then succeeds, and a commit through no open learns
// nothing of it.
func TestTheVerifierAndAFlushAcrossALoss(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	alice := proven(s.alice.Principal, inLab)
	share, f := s.fs.Share.ID, fileOf(h)
	lose := func(id entity.FileID) { s.content.Lose(share, id) }
	before, _, err := s.engine.Commit(ctx, share, f, 0, 0)
	s.must(t, err)
	w, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("x"), vfs.FileSync)
	if err != nil || w.Verifier != before {
		t.Errorf("a stable write's verifier: %v, %v; want %v, the one sampled before staging", w.Verifier, err, before)
	}
	// A loss during the write's own sync changes the verifier its Commit
	// answers.
	s.on(contenttest.OpCommit, lose)
	_, err = s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("x"), vfs.FileSync)
	if delay := (*vfs.Delay)(nil); !errors.As(err, &delay) || delay.Cause != vfs.DelayCommit {
		t.Errorf("a stable write whose Commit answered another verifier: %v, want ErrDelay DelayCommit", err)
	}
	v, err := s.Commit(ctx, alice, vfs.Anonymous(h), 0, 0)
	s.on(contenttest.OpCommit, nil)
	now, _, nerr := s.engine.Commit(ctx, share, f, 0, 0)
	s.must(t, nerr)
	if err != nil || v != now || v == before {
		t.Errorf("Commit's verifier: %v, %v; want %v, the one sampled after its sync", v, err, now)
	}
	pc, laptop := s.smb(t, "pc", s.alice.Principal), s.smb(t, "laptop", s.alice.Principal)
	refs := map[string]struct {
		c   vfs.Call
		ref vfs.OpenRef
	}{
		"pc":     {pc, s.opener(t, pc, "f", entity.ReadData|entity.WriteData)},
		"laptop": {laptop, s.opener(t, laptop, "f", entity.ReadData|entity.WriteData)},
	}
	// The loss happens during the first flush's own sync, so a flush that
	// read the loss sequence before syncing would miss it.
	var lost atomic.Bool
	s.on(contenttest.OpCommit, func(id entity.FileID) {
		if lost.CompareAndSwap(false, true) {
			lose(id)
		}
	})
	for name, o := range refs {
		if _, err := s.Commit(ctx, o.c, o.ref, 0, 0); !errors.Is(err, vfs.ErrLost) {
			t.Errorf("%s: the first flush across a loss: %v, want ErrLost", name, err)
		}
		if _, err := s.Commit(ctx, o.c, o.ref, 0, 0); err != nil {
			t.Errorf("%s: the second flush: %v", name, err)
		}
	}
	if _, err := s.Commit(ctx, alice, vfs.Anonymous(h), 0, 0); err != nil {
		t.Errorf("a commit through no open across the loss: %v", err)
	}
}

// A flush whose sync fails answers the engine's error and still records
// the loss it was across for its open, so the next flush answers no ErrLost
// for that loss again; one answered a retry, or cancelled, records
// nothing, so its retry answers ErrLost.
func TestAFailedFlushRecordsTheLoss(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	s.content.Lose(s.fs.Share.ID, fileOf(h))
	failed := errors.New("sync failed")
	s.fail(contenttest.OpCommit, failed)
	if _, err := s.Commit(ctx, pc, ref, 0, 0); err == nil || errors.Is(err, vfs.ErrLost) {
		t.Errorf("a flush whose sync fails: %v, want the sync's failure", err)
	}
	s.fail(contenttest.OpCommit, nil)
	if _, err := s.Commit(ctx, pc, ref, 0, 0); err != nil {
		t.Errorf("the flush after a failed one across the same loss: %v", err)
	}

	// A flush answered a retry is told nothing, so it records nothing: its
	// retry still answers ErrLost for the loss it was open across.
	other := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	s.content.Lose(s.fs.Share.ID, fileOf(h))
	s.fail(contenttest.OpCommit, entity.ErrDelay)
	if _, err := s.Commit(ctx, pc, other, 0, 0); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("a flush whose sync answers a retry: %v, want ErrDelay", err)
	}
	s.fail(contenttest.OpCommit, nil)
	if _, err := s.Commit(ctx, pc, other, 0, 0); !errors.Is(err, vfs.ErrLost) {
		t.Errorf("the retried flush across the loss: %v, want ErrLost", err)
	}

	// A flush cancelled during its sync records nothing either.
	third := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	s.content.Lose(s.fs.Share.ID, fileOf(h))
	cctx, cancel := context.WithCancel(ctx)
	s.engine.On(contenttest.OpCommit, func(context.Context, contenttest.Call) error {
		cancel()
		return context.Canceled
	})
	if _, err := s.Commit(cctx, pc, third, 0, 0); err == nil || errors.Is(err, vfs.ErrLost) {
		t.Errorf("a flush cancelled during its sync: %v, want the cancellation", err)
	}
	s.on(contenttest.OpCommit, nil)
	if _, err := s.Commit(ctx, pc, third, 0, 0); !errors.Is(err, vfs.ErrLost) {
		t.Errorf("the flush after a cancelled one across the loss: %v, want ErrLost", err)
	}
}

// V22: an unprivileged write or deallocate clears setuid and setgid, the
// owner's included, in a change committed before the engine stages it, so
// GetAttr shows them clear before anything commits, and so does the change's
// WCC.Before, read after the clear; a privileged one keeps them. An append to
// a setuid, append-only file clears them too, and a write below its size,
// or a deallocate from it, is refused and clears nothing.
func TestAWriteClearsSetIDBeforeItIsStaged(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	for _, c := range []struct {
		name string
		who  entity.Principal
		dea  bool
		want uint32
	}{
		{"bob", s.bob.Principal, false, 0o0777},
		{"alice", s.alice.Principal, false, 0o0777},
		{"admin", s.fs.Admin.Principal, false, 0o6777},
		{"bob's deallocate", s.bob.Principal, true, 0o0777},
	} {
		h := s.file(t, c.name, s.alice.Principal, 0o6777)
		staged := -1
		stage := func(entity.FileID) { staged = int(s.record(t, h).Mode) }
		s.on(contenttest.OpWrite, stage)
		var err error
		var w vfs.WCC
		if c.dea {
			s.on(contenttest.OpWrite, nil)
			_, err = s.engine.Write(ctx, h.Share(), fileOf(h), 0, []byte("data"), WriteOpts{})
			s.must(t, err)
			s.on(contenttest.OpDeallocate, stage)
			w, err = s.Deallocate(ctx, proven(c.who, inLab), vfs.Anonymous(h), 0, 2)
		} else {
			var wr vfs.WriteResult
			wr, err = s.Write(ctx, proven(c.who, inLab), vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
			w = wr.WCC
		}
		s.must(t, err)
		if w.Before == nil || w.Before.Mode != c.want {
			t.Errorf("%s: WCC.Before %+v, want mode %o", c.name, w.Before, c.want)
		}
		if staged != int(c.want) {
			t.Errorf("%s: the record's mode as the change was staged: %o, want %o", c.name, staged, c.want)
		}
		if got, err := s.GetAttr(ctx, proven(c.who, inLab), h); err != nil || got.Mode != c.want {
			t.Errorf("%s: GetAttr mode %o, %v; want %o", c.name, got.Mode, err, c.want)
		}
	}
	s.on(contenttest.OpWrite, nil)
	s.on(contenttest.OpDeallocate, nil)

	h := s.file(t, "log", s.alice.Principal, 0o666)
	_, err := s.Write(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Anonymous(h), 0, []byte("old"), vfs.Unstable)
	s.must(t, err)
	files := s.fs.Store.Files()
	_, err = files.SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0o4666), nil, nil, nil)
	s.must(t, err)
	// An open taken before the flag is set holds write data, so the flags
	// alone refuse its write below the size; one holding append data alone
	// is refused it by its grant first.
	bob := s.smb(t, "bob-pc", s.bob.Principal)
	rw := s.opener(t, bob, "log", entity.WriteData|entity.AppendData)
	ref := s.opener(t, bob, "log", entity.AppendData)
	_, err = files.SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(entity.FlagAppendOnly), nil, nil, nil)
	s.must(t, err)
	for _, c := range []struct {
		ref  vfs.OpenRef
		want error
	}{{vfs.Anonymous(h), vfs.ErrPerm}, {rw, vfs.ErrPerm}, {ref, vfs.ErrAccess}} {
		if _, err := s.Write(ctx, bob, c.ref, 0, []byte("new"), vfs.Unstable); !errors.Is(err, c.want) {
			t.Errorf("a write below an append-only file's size through %v: %v, want %v", c.ref.Kind, err, c.want)
		}
		if m := s.record(t, h).Mode; m != 0o4666 {
			t.Errorf("the refused write through %v left mode %o", c.ref.Kind, m)
		}
	}
	// A deallocate never appends, so one from the size is refused too.
	s.on(contenttest.OpDeallocate, func(entity.FileID) { t.Error("a deallocate of an append-only file was staged") })
	if _, err := s.Deallocate(ctx, bob, rw, 3, 100); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("a deallocate from an append-only file's size: %v, want ErrPerm", err)
	}
	s.on(contenttest.OpDeallocate, nil)
	if m := s.record(t, h).Mode; m != 0o4666 {
		t.Errorf("the refused deallocate left mode %o", m)
	}
	if _, err := s.Write(ctx, bob, ref, 3, []byte("new"), vfs.Unstable); err != nil {
		t.Errorf("an append to a setuid, append-only file: %v", err)
	}
	if m := s.record(t, h).Mode; m != 0o0666 {
		t.Errorf("the append left mode %o, want 666", m)
	}
}

// V31: Write's and Deallocate's WCC are read in the one hold of the file's
// accept lock that stages the change: a write staged while the call waits
// for the lock is in its Before, the After is read with the lock still
// held, and one staged after it answers is in neither side.
func TestADataChangesWCCIsReadInOneHold(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	for name, change := range map[string]func(vfs.Handle) (vfs.WCC, error){
		"Write": func(h vfs.Handle) (vfs.WCC, error) {
			w, err := s.Write(ctx, admin, vfs.Anonymous(h), 17, []byte("x"), vfs.Unstable)
			return w.WCC, err
		},
		"Deallocate": func(h vfs.Handle) (vfs.WCC, error) {
			return s.Deallocate(ctx, admin, vfs.Anonymous(h), 0, 4)
		},
	} {
		h := s.file(t, name, s.alice.Principal, 0o644)
		id := fileOf(h)
		// Once anything is staged, every overlay read, the After's
		// included, finds the accept lock held.
		var staged atomic.Bool
		stage := func(entity.FileID) { staged.Store(true) }
		s.on(contenttest.OpWrite, stage)
		s.on(contenttest.OpDeallocate, stage)
		s.on(contenttest.OpOverlay, func(entity.FileID) {
			if !staged.Load() {
				return
			}
			if unlock, err := s.locks.Take(gone, lockorder.Set{Accept: []lockorder.Key{lockorder.Key(id)}}); err == nil {
				unlock()
				t.Errorf("%s: the accept lock was free as the WCC was read", name)
			}
		})
		unlock, err := s.locks.Take(ctx, lockorder.Set{Accept: []lockorder.Key{lockorder.Key(id)}})
		s.must(t, err)
		var w vfs.WCC
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			w, err = change(h)
		}()
		// Every overlay read the change makes before the lock is made once
		// it waits there, so none of them follows the staging below.
		until(t, name+" waiting for the accept lock", func() bool {
			return s.locks.Waiters(lockorder.Set{Accept: []lockorder.Key{lockorder.Key(id)}}) > 0
		})
		_, _ = s.engine.Write(ctx, h.Share(), id, 0, []byte("staged while held"), WriteOpts{})
		unlock()
		<-answered
		s.on(contenttest.OpWrite, nil)
		s.on(contenttest.OpDeallocate, nil)
		s.on(contenttest.OpOverlay, nil)
		s.must(t, err)
		if w.Before == nil || w.Before.Size != 17 || w.After.Size < 17 {
			t.Errorf("%s: WCC %+v, want a Before and an After both after the held write", name, w)
		}
		_, _ = s.engine.Write(ctx, h.Share(), id, 18, []byte("later"), WriteOpts{})
		if got, _ := s.GetAttr(ctx, admin, h); got.Size == w.After.Size {
			t.Errorf("%s: a later write did not move GetAttr past the WCC", name)
		}
	}
}

// V42: Seek finds data and holes from where it is asked, with eof clear; the
// file's size with eof set when it finds none before the end; with a limit
// ending before the size and none found before it, the limit's end with eof
// clear, and with one reaching past the size, the size with eof set; and
// ErrPastEnd from at or past the end, whatever the limit. A negative limit is
// ErrInvalid.
func TestSeekFindsDataAndHoles(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "sparse", s.alice.Principal, 0o644)
	alice := proven(s.alice.Principal, inLab)
	// Data at 0 and 8, a hole between, and a tail of hole past "ab".
	content := append(append([]byte("abc"), make([]byte, 5)...), "de"...)
	_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, content[:3], vfs.Unstable)
	s.must(t, err)
	_, err = s.Write(ctx, alice, vfs.Anonymous(h), 8, content[8:], vfs.Unstable)
	s.must(t, err)
	tail := s.file(t, "tail", s.alice.Principal, 0o644)
	_, err = s.Write(ctx, alice, vfs.Anonymous(tail), 0, []byte("ab"), vfs.Unstable)
	s.must(t, err)
	_, err = s.SetAttr(ctx, alice, vfs.Target{H: tail}, size(5))
	s.must(t, err)
	for _, c := range []struct {
		h     vfs.Handle
		off   int64
		what  vfs.SeekWhat
		limit int64
		want  int64
		eof   bool
		err   error
	}{
		{h, 0, vfs.SeekData, 0, 0, false, nil}, {h, 0, vfs.SeekHole, 0, 3, false, nil}, {h, 3, vfs.SeekData, 0, 8, false, nil},
		{h, 5, vfs.SeekHole, 0, 5, false, nil}, {h, 8, vfs.SeekHole, 0, 10, true, nil}, {tail, 2, vfs.SeekData, 0, 5, true, nil},
		{h, 3, vfs.SeekData, 2, 5, false, nil}, {h, 3, vfs.SeekData, 5, 8, false, nil}, {h, 0, vfs.SeekHole, 2, 2, false, nil},
		{h, 8, vfs.SeekHole, 1, 9, false, nil}, {h, 8, vfs.SeekHole, 2, 10, true, nil}, {tail, 2, vfs.SeekData, 9, 5, true, nil},
		{h, 10, vfs.SeekData, 0, 0, false, vfs.ErrPastEnd}, {h, 10, vfs.SeekHole, 0, 0, false, vfs.ErrPastEnd},
		{h, 40, vfs.SeekData, 0, 0, false, vfs.ErrPastEnd}, {h, 40, vfs.SeekHole, 4, 0, false, vfs.ErrPastEnd},
		{h, 0, vfs.SeekData, -1, 0, false, vfs.ErrInvalid},
	} {
		got, eof, err := s.Seek(ctx, alice, vfs.Anonymous(c.h), c.off, c.what, c.limit)
		if !errors.Is(err, c.err) || err == nil && (got != c.want || eof != c.eof) {
			t.Errorf("Seek(%d, %v, limit %d): %d eof %v, %v; want %d eof %v, %v", c.off, c.what, c.limit, got, eof, err, c.want, c.eof, c.err)
		}
	}
	buf := make([]byte, 16)
	rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf)
	n := rd.N
	if err != nil || !bytes.Equal(buf[:n], content) {
		t.Errorf("the sparse file read back %q, %v", buf[:n], err)
	}
}

// An open holding append data without write data appends and overwrites
// nothing: bob, whom alice's setuid 0600 file's ACL allows read and append
// data, opens it for append, and his write and his deallocate from offset 0
// are ErrAccess and change no byte, while his write at its end appends,
// clearing setuid.
func TestAnAppendDataOpenOnlyAppends(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o600)
	alice := proven(s.alice.Principal, inLab)
	_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable)
	s.must(t, err)
	_, err = s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0o4600), nil, nil, nil)
	s.must(t, err)
	acl := entity.ACLFromMode(0o600, false)
	acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.AppendData, Who: s.bob.Principal})
	_, err = s.fs.Store.Files().SetACL(ctx, s.fs.Admin, h, acl)
	s.must(t, err)
	// The ACL's mode has bob's read in the group class (RFC 19 §4.2).
	if m := s.record(t, h).Mode; m != 0o4640 {
		t.Fatalf("the file's mode %o, want 4640", m)
	}
	pc := s.smb(t, "bob-pc", s.bob.Principal)
	ref := s.opener(t, pc, "f", entity.AppendData)
	if _, err := s.Write(ctx, pc, ref, 0, []byte("HELLO"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a write at 0 through an append-data open: %v, want ErrAccess", err)
	}
	if _, err := s.Deallocate(ctx, pc, ref, 0, 5); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a deallocate at 0 through an append-data open: %v, want ErrAccess", err)
	}
	if _, err := s.Write(ctx, pc, ref, 5, []byte("!"), vfs.Unstable); err != nil {
		t.Errorf("an append through an append-data open: %v", err)
	}
	if m := s.record(t, h).Mode; m != 0o640 {
		t.Errorf("the append left mode %o, want 640", m)
	}
	buf := make([]byte, 8)
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf); err != nil || string(buf[:rd.N]) != "hello!" {
		t.Errorf("the file read back %q, %v; want hello!", buf[:rd.N], err)
	}
}

// An anonymous write at or past a file's size is admitted by append data
// alone, one below it only by write data: bob, whom the ACL of alice's 0600
// file allows read and append data but not write data, appends to it, plain
// or append-only, and is refused a write below its size, staging nothing.
func TestAnAnonymousAppendAsksAppendData(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	files := s.fs.Store.Files()
	alice, bob := proven(s.alice.Principal, inLab), proven(s.bob.Principal, inLab)
	for _, c := range []struct {
		name  string
		flags entity.FileFlags
		below error
	}{{"plain", 0, vfs.ErrAccess}, {"append-only", entity.FlagAppendOnly, vfs.ErrPerm}} {
		h := s.file(t, c.name, s.alice.Principal, 0o600)
		_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable)
		s.must(t, err)
		acl := entity.ACLFromMode(0o600, false)
		acl.Entries = append(acl.Entries, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.AppendData, Who: s.bob.Principal})
		_, err = files.SetACL(ctx, s.fs.Admin, h, acl)
		s.must(t, err)
		_, err = files.SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(c.flags), nil, nil, nil)
		s.must(t, err)
		if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 5, []byte("!"), vfs.Unstable); err != nil {
			t.Errorf("%s: an anonymous append by a caller holding append data alone: %v", c.name, err)
		}
		s.on(contenttest.OpWrite, func(entity.FileID) { t.Errorf("%s: a refused write below the size was staged", c.name) })
		if _, err := s.Write(ctx, bob, vfs.Anonymous(h), 0, []byte("H"), vfs.Unstable); !errors.Is(err, c.below) {
			t.Errorf("%s: an anonymous write below the size by a caller holding append data alone: %v, want %v", c.name, err, c.below)
		}
		s.on(contenttest.OpWrite, nil)
	}
}

// A share turned read-only refuses a write and a deallocate through an open
// taken while it was not, ErrReadOnly, staging nothing, and not a flush, which
// makes durable what was written before.
func TestAReadOnlyShareRefusesWritesThroughAnOpen(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	p, err := s.cp.ExportPolicy(ctx, s.share)
	s.must(t, err)
	p.ReadOnly = true
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, p, 0)))
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a write on a read-only share was staged") })
	s.on(contenttest.OpDeallocate, func(entity.FileID) { t.Error("a deallocate on a read-only share was staged") })
	if _, err := s.Write(ctx, pc, ref, 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("a write through an open on a share turned read-only: %v, want ErrReadOnly", err)
	}
	if _, err := s.Deallocate(ctx, pc, ref, 0, 1); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("a deallocate through an open on a share turned read-only: %v, want ErrReadOnly", err)
	}
	if _, err := s.Commit(ctx, pc, ref, 0, 0); err != nil {
		t.Errorf("a flush through an open on a share turned read-only: %v, want the verifier", err)
	}
}

// A sync holds none of the file's locks: while a Commit, or a stable
// write's commit, waits on the engine, another open and close of the file
// run.
func TestASyncBlocksNoOpenOrClose(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	for name, sync := range map[string]func() error{
		"Commit": func() error { _, err := s.Commit(ctx, pc, ref, 0, 0); return err },
		"a stable Write": func() error {
			_, err := s.Write(ctx, pc, ref, 0, []byte("x"), vfs.FileSync)
			return err
		},
	} {
		entered, unblock := make(chan struct{}), make(chan struct{})
		s.on(contenttest.OpCommit, func(entity.FileID) {
			close(entered)
			<-unblock
		})
		done := make(chan error, 1)
		go func() { done <- sync() }()
		<-entered
		short, cancel := context.WithTimeout(ctx, 5*time.Second)
		r, err := s.Open(short, pc, byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData))
		if err == nil {
			_, err = s.Close(short, pc, r.Ref, vfs.Seqs{})
		}
		cancel()
		if err != nil {
			t.Errorf("an open and close while %s syncs: %v", name, err)
		}
		close(unblock)
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
		s.on(contenttest.OpCommit, nil)
	}
}

// A write through a delegation is decided against the caller's right on the
// file as it is now: alice's write delegation writes nothing once bob's file
// is made 0644.
func TestADelegatedWriteIsDecided(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.user(t, "alice41", "2000", s.share, entity.AccessReadWrite)
	bob := s.user(t, "bob41", "2001", s.share, entity.AccessReadWrite)
	h := s.file(t, "f", bob.Principal, 0o666)
	c := s.nfs41(t, "a-host", 2000, 1)
	q := byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData|entity.WriteData)
	q.Want = vfs.GrantRead | vfs.GrantWrite
	r, err := s.Open(ctx, c, q)
	if err != nil || r.Grant == nil {
		t.Fatalf("the delegated open answered %+v, %v", r.Grant, err)
	}
	ref := vfs.Delegated(r.Grant.ID, h)
	if _, err := s.Write(ctx, c, ref, 0, []byte("x"), vfs.Unstable); err != nil {
		t.Fatalf("a write through the delegation: %v", err)
	}
	_, err = s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithMode(0o644), nil, nil, nil)
	s.must(t, err)
	if _, err := s.Write(ctx, c, ref, 0, []byte("y"), vfs.Unstable); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a write through the delegation once the file is 0644: %v, want ErrAccess", err)
	}
}

// An immutable file takes no write through an open taken before it was made
// so, ErrPerm, though the open holds write data.
func TestAnImmutableFileRefusesAWriteThroughAnOpen(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	_, err := s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(entity.FlagImmutable), nil, nil, nil)
	s.must(t, err)
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a write to an immutable file was staged") })
	if _, err := s.Write(ctx, pc, ref, 0, []byte("x"), vfs.Unstable); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("a write through an open to an immutable file: %v, want ErrPerm", err)
	}
}

// RFC 7 §7.9 and the service's part of its §12.1 row: a file holding the
// read-only marker is refused, ErrAccess with no cause, an anonymous write,
// staging nothing, a truncate on no open, an open overwriting or replacing it
// and one asking append; a maximal open is granted neither right and keeps
// delete. A delete-on-close mark, asked at open or through an open, is
// refused ErrAccess with the cause ReadOnly, leaving no open held and the
// file not delete pending, as its unlink is; a rename over it is ErrAccess
// with no cause. A write through an open taken before the marker is decided
// by the open's grant and goes on.
func TestTheReadOnlyMarkerRefusesWritesAndDeletes(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	files := s.fs.Store.Files()
	alice := proven(s.alice.Principal, inLab)
	opened := s.file(t, "opened", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	ref := s.opener(t, pc, "opened", entity.ReadData|entity.WriteData)
	pub, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "pub", metadata.Dir(0o777))
	h, _ := s.fs.Create(t, s.fs.Admin, pub, "f", metadata.Regular(0o666))
	for _, m := range []vfs.Handle{opened, h} {
		_, err := files.SetAttrs(ctx, s.fs.Admin, m, entity.Attrs{}.WithFlags(entity.FlagReadOnly), nil, nil, nil)
		s.must(t, err)
	}
	if _, err := s.Write(ctx, pc, ref, 0, []byte("x"), vfs.Unstable); err != nil {
		t.Errorf("a write through an open taken before the marker: %v", err)
	}
	cause := &vfs.AccessError{Cause: vfs.AccessReadOnly}
	shut := func(ref vfs.OpenRef) {
		t.Helper()
		_, err := s.Close(ctx, pc, ref, vfs.Seqs{})
		s.must(t, err)
	}
	plain := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, vfs.ErrAccess) || errors.Is(err, cause) {
			t.Errorf("%s: %v, want ErrAccess with no cause", what, err)
		}
	}
	s.on(contenttest.OpWrite, func(entity.FileID) { t.Error("a write to a marked file on no open was staged") })
	_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("x"), vfs.Unstable)
	plain("an anonymous write to a marked file", err)
	_, err = s.SetAttr(ctx, alice, vfs.Target{H: h}, size(0))
	plain("a truncate of a marked file on no open", err)
	for name, req := range map[string]vfs.OpenRequest{
		"an overwriting open": byName(pub, "f", vfs.Overwrite, entity.ReadData),
		"a replacing open":    byName(pub, "f", vfs.Supersede, entity.ReadData),
		"an append open":      byName(pub, "f", vfs.OpenExisting, entity.AppendData),
	} {
		_, err := s.Open(ctx, pc, req)
		plain(name+" of a marked file", err)
	}
	r, err := s.Open(ctx, pc, byName(pub, "f", vfs.OpenExisting, vfs.MaximumAllowed))
	s.must(t, err)
	if m := r.MaximalAccess; m&(entity.WriteData|entity.AppendData) != 0 || m&entity.Delete == 0 {
		t.Errorf("maximal access %#x on a marked file, want delete in it and neither write data nor append", m)
	}
	shut(r.Ref)

	// reopen opens the file denying deny, and closes it again: granted only
	// while it is not delete pending and no open it denies is held.
	reopen := func(what string, deny vfs.Access) {
		t.Helper()
		r, err := s.Open(ctx, pc, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData, Deny: deny})
		if err != nil {
			t.Errorf("after %s, an open of the file denying %#x: %v", what, deny, err)
			return
		}
		shut(r.Ref)
	}
	doc := byName(pub, "f", vfs.OpenExisting, entity.ReadData|entity.Delete)
	doc.DeleteOnClose = true
	if _, err := s.Open(ctx, pc, doc); !errors.Is(err, cause) {
		t.Errorf("an open marking a marked file delete on close: %v, want %v", err, cause)
	}
	reopen("an open marking it delete on close", entity.ReadData|entity.WriteData|entity.Delete)
	r, err = s.Open(ctx, pc, byName(pub, "f", vfs.OpenExisting, entity.ReadData|entity.Delete))
	s.must(t, err)
	yes := true
	if _, err := s.SetAttr(ctx, pc, vfs.Target{H: h, Open: &r.Ref}, vfs.AttrChange{DeleteOnClose: &yes}); !errors.Is(err, cause) {
		t.Errorf("a delete-on-close mark through an open of a marked file: %v, want %v", err, cause)
	}
	reopen("a delete-on-close mark through an open", 0)
	shut(r.Ref)

	_, err = s.Create(ctx, alice, pub, []byte("g"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o644)})
	s.must(t, err)
	_, err = s.Rename(ctx, alice, vfs.Target{H: pub}, []byte("g"), pub, []byte("f"), false)
	plain("a rename over a marked file", err)
	if _, err := s.Unlink(ctx, alice, vfs.Target{H: pub}, []byte("f")); !errors.Is(err, cause) {
		t.Errorf("unlink of a marked file: %v, want %v", err, cause)
	}
}

// RFC 7 §7.9 with §9.6: a change of content through an open granted write data
// before the read-only marker was set goes on, and clears setuid and setgid as
// any other does, leaving the marker. The same change on no open is refused
// ErrAccess and clears nothing.
func TestAChangeThroughAnOpenBeforeTheMarkerClearsSetID(t *testing.T) {
	const old = "0123"
	s := newAttrs(t)
	ctx := t.Context()
	src := s.file(t, "src", s.alice.Principal, 0o644)
	_, err := s.Write(ctx, proven(s.alice.Principal, inLab), vfs.Anonymous(src), 0, []byte("ab"), vfs.Unstable)
	s.must(t, err)
	bob := s.smb(t, "bob-pc", s.bob.Principal)
	into := func(dst vfs.OpenRef) vfs.CopyArgs {
		return vfs.CopyArgs{Src: vfs.Anonymous(src), Dst: dst, Extents: []vfs.Extent{{Len: 2}}}
	}
	for _, c := range []struct {
		name   string
		change func(vfs.OpenRef) error
		want   string
	}{
		{"write", func(ref vfs.OpenRef) error {
			_, err := s.Write(ctx, bob, ref, 0, []byte("ab"), vfs.Unstable)
			return err
		}, "ab23"},
		{"append", func(ref vfs.OpenRef) error {
			_, err := s.Write(ctx, bob, ref, int64(len(old)), []byte("ab"), vfs.Unstable)
			return err
		}, "0123ab"},
		{"deallocate", func(ref vfs.OpenRef) error { _, err := s.Deallocate(ctx, bob, ref, 0, 2); return err }, "\x00\x0023"},
		{"copy", func(ref vfs.OpenRef) error { _, err := s.Copy(ctx, bob, into(ref)); return err }, "ab23"},
		{"clone", func(ref vfs.OpenRef) error { _, err := s.Clone(ctx, bob, into(ref)); return err }, "ab23"},
	} {
		h := s.file(t, c.name, s.alice.Principal, 0o6777)
		admin := proven(s.fs.Admin.Principal, inLab)
		_, err := s.Write(ctx, admin, vfs.Anonymous(h), 0, []byte(old), vfs.Unstable)
		s.must(t, err)
		ref := s.opener(t, bob, c.name, entity.WriteData)
		_, err = s.fs.Store.Files().SetAttrs(ctx, s.fs.Admin, h, entity.Attrs{}.WithFlags(entity.FlagReadOnly), nil, nil, nil)
		s.must(t, err)
		check := func(how, content string, mode uint32) {
			t.Helper()
			buf := make([]byte, len(old)+len("ab"))
			rd, err := s.Read(ctx, admin, vfs.Anonymous(h), 0, buf)
			s.must(t, err)
			if f := s.record(t, h); string(buf[:rd.N]) != content || f.Mode != mode || !f.IsReadOnly() {
				t.Errorf("after a %s %s the file reads %q, mode %o, read-only %t; want %q, mode %o, read-only", c.name, how, buf[:rd.N], f.Mode, f.IsReadOnly(), content, mode)
			}
		}
		if err := c.change(vfs.Anonymous(h)); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a %s on no open to a marked setuid file: %v, want ErrAccess", c.name, err)
		}
		check("on no open", old, 0o6777)
		if err := c.change(ref); err != nil {
			t.Errorf("a %s through an open taken before the marker on a setuid file: %v, want it done", c.name, err)
		}
		check("through the open", c.want, 0o0777)
	}
}

// I/O and a commit refuse a file that holds no content: ErrIsDir for a
// directory, ErrInvalid for a symbolic link.
func TestDataNeedsContent(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	d, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "d", metadata.Dir(0o777))
	ln, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "ln", metadata.Symlink("d"))
	for _, c := range []struct {
		h    vfs.Handle
		want error
	}{{d, vfs.ErrIsDir}, {ln, vfs.ErrInvalid}} {
		h, want := c.h, c.want
		if _, err := s.Read(ctx, admin, vfs.Anonymous(h), 0, make([]byte, 1)); !errors.Is(err, want) {
			t.Errorf("Read: %v, want %v", err, want)
		}
		if _, err := s.Commit(ctx, admin, vfs.Anonymous(h), 0, 0); !errors.Is(err, want) {
			t.Errorf("Commit: %v, want %v", err, want)
		}
	}
}

// A negative offset or length is ErrInvalid, and nothing is read, staged or
// synced.
func TestANegativeOffsetOrLengthIsInvalid(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	alice := proven(s.alice.Principal, inLab)
	read := func() error { _, err := s.Read(ctx, alice, vfs.Anonymous(h), -1, make([]byte, 1)); return err }
	write := func() error {
		_, err := s.Write(ctx, alice, vfs.Anonymous(h), -1, []byte("x"), vfs.Unstable)
		return err
	}
	commit := func(off, n int64) error { _, err := s.Commit(ctx, alice, vfs.Anonymous(h), off, n); return err }
	dealloc := func() error { _, err := s.Deallocate(ctx, alice, vfs.Anonymous(h), 0, -1); return err }
	commits := s.synced()
	for name, err := range map[string]error{
		"Read's offset": read(), "Write's offset": write(), "Commit's offset": commit(-1, 0),
		"Commit's length": commit(0, -1), "Deallocate's length": dealloc(),
	} {
		if !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("%s negative: %v, want ErrInvalid", name, err)
		}
	}
	if len(*commits) != 0 {
		t.Errorf("a negative commit synced %v", *commits)
	}
}

// A read the engine fails after some bytes answers those bytes and the
// error, and never the end of the file.
func TestAFailedReadAnswersItsBytesAndNoEnd(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	alice := proven(s.alice.Principal, inLab)
	_, err := s.Write(ctx, alice, vfs.Anonymous(h), 0, []byte("hello"), vfs.Unstable)
	s.must(t, err)
	s.fail(contenttest.OpRead, vfs.ErrLost)
	buf := make([]byte, 5)
	if rd, err := s.Read(ctx, alice, vfs.Anonymous(h), 0, buf); rd.N != 5 || rd.EOF || !errors.Is(err, vfs.ErrLost) {
		t.Errorf("a read failing after its bytes: %d %v %v; want 5, no end, ErrLost", rd.N, rd.EOF, err)
	}
}

// Only a commit through an open of a caller wanting OpenIDs is a flush that
// learns of a loss: one through an NFS open, whose caller does not, or
// through a lock state, answers the verifier.
// An unstable write through a lock state on a continuously available share
// is committed, as one through its open is.
func TestOnlyAnOpenIDCallersOpenFlushesAndALockStateWritesStable(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.user(t, "alice41", "2000", s.share, entity.AccessReadWrite)
	h := s.file(t, "f", s.alice.Principal, 0o666)
	nfs := s.nfs41(t, "a-host", 2000, 1)
	nref := s.opener(t, nfs, "f", entity.ReadData|entity.WriteData)
	pc := s.smb(t, "pc", s.alice.Principal)
	sref := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	who := openstate.Caller{Client: pc.Client, Principal: s.alice.Principal, Caps: vfs.SMBCaps}
	unlock := s.Admission(fileOf(h))
	res, err := s.tab.Locks().Lock(ctx, who, keyOf(s.record(t, h)), openstate.LockReq{
		Owner: openstate.LockOwner{Client: pc.Client, Name: []byte("lo"), Stack: true}, Open: sref,
		Ranges: []openstate.LockRange{{ByteRange: openstate.ByteRange{Offset: 100, Length: 10}, Exclusive: true}},
	})
	unlock()
	s.must(t, err)
	lref := vfs.OpenRef{Kind: openstate.RefLocked, State: res.Ref, Handle: h}

	s.content.Lose(s.fs.Share.ID, fileOf(h))
	for name, o := range map[string]struct {
		c   vfs.Call
		ref vfs.OpenRef
	}{"an NFS open": {nfs, nref}, "an SMB lock state": {pc, lref}} {
		if _, err := s.Commit(ctx, o.c, o.ref, 0, 0); err != nil {
			t.Errorf("a commit through %s across a loss: %v", name, err)
		}
	}

	p, err := s.cp.ExportPolicy(ctx, s.share)
	s.must(t, err)
	p.SMB |= entity.SMBContinuouslyAvailable
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, p, 0)))
	commits := s.synced()
	if _, err := s.Write(ctx, pc, lref, 0, []byte("abc"), vfs.Unstable); err != nil {
		t.Fatalf("a write through the lock state: %v", err)
	}
	if got := *commits; len(got) != 1 || got[0] != (entity.Extent{Offset: 0, Length: 3}) {
		t.Errorf("an unstable write through a lock state on a continuously available share: committed %v, want its extent", got)
	}
}

// badExtent refuses an extent no clone moves, an end past the largest offset
// included, however its offset and length sum.
func TestBadExtent(t *testing.T) {
	for _, c := range []struct {
		x       vfs.Extent
		oneFile bool
		want    bool
	}{
		{vfs.Extent{SrcOff: 0, DstOff: 0, Len: 4}, false, false},
		{vfs.Extent{SrcOff: 0, DstOff: 0, Len: 0}, false, true},
		{vfs.Extent{SrcOff: -1, DstOff: 0, Len: 4}, false, true},
		{vfs.Extent{SrcOff: 0, DstOff: -1, Len: 4}, false, true},
		{vfs.Extent{SrcOff: 1, DstOff: 0, Len: math.MaxInt64}, false, true},
		{vfs.Extent{SrcOff: 0, DstOff: 1, Len: math.MaxInt64}, false, true},
		{vfs.Extent{SrcOff: 0, DstOff: 4, Len: 4}, true, false},
		{vfs.Extent{SrcOff: 0, DstOff: 3, Len: 4}, true, true},
		{vfs.Extent{SrcOff: 3, DstOff: 0, Len: 4}, true, true},
	} {
		if got := badExtent(c.x, c.oneFile); got != c.want {
			t.Errorf("badExtent(%+v, oneFile %v) = %v, want %v", c.x, c.oneFile, got, c.want)
		}
	}
}

// RFC 14 §2.2, RFC 22 §9.3: a write through an open that suspended the
// modification time leaves it alone, the change time and Version still
// moving; a write through another open of the file moves it.
func TestAWriteLeavesAloneTheTimesItsOpenSuspends(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	h := s.file(t, "f", s.alice.Principal, 0o666)
	pc := s.smb(t, "pc", s.alice.Principal)
	frozen := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	other := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
	s.must(t, errOf(s.SetAttr(ctx, pc, vfs.Target{H: h, Open: &frozen}, vfs.AttrChange{Suspend: entity.TimeModify})))
	attr := func() vfs.File {
		t.Helper()
		f, err := s.GetAttr(ctx, pc, h)
		s.must(t, err)
		return f
	}
	before := attr()
	_, err := s.Write(ctx, pc, frozen, 0, []byte("a"), vfs.Unstable)
	s.must(t, err)
	if got := attr(); !got.Modify.Equal(before.Modify) || !before.Version.Less(got.Version) {
		t.Errorf("a write through the open suspending Modify: Modify %v Version %v, want Modify %v and a greater Version than %v", got.Modify, got.Version, before.Modify, before.Version)
	}
	_, err = s.Write(ctx, pc, other, 1, []byte("b"), vfs.Unstable)
	s.must(t, err)
	if got := attr(); !got.Modify.Equal(got.Change) {
		t.Errorf("a write through another open: Modify %v, want the write's change time %v", got.Modify, got.Change)
	}
}

// RFC 14 §2.2: a deallocate, a size change, a copy and a clone through an
// open that suspended the modification time leave it alone, as a write
// does; through another open of the file each moves it to its change time.
func TestAContentChangeLeavesAloneTheTimesItsOpenSuspends(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(s *attrs, pc vfs.Call, h, src vfs.Handle, through vfs.OpenRef, off int64) error
	}{
		{"deallocate", func(s *attrs, pc vfs.Call, _, _ vfs.Handle, o vfs.OpenRef, off int64) error {
			_, err := s.Deallocate(t.Context(), pc, o, off, 1)
			return err
		}},
		{"end of file", func(s *attrs, pc vfs.Call, h, _ vfs.Handle, o vfs.OpenRef, _ int64) error {
			_, err := s.SetAttr(t.Context(), pc, vfs.Target{H: h, Open: &o}, size(1))
			return err
		}},
		{"copy", func(s *attrs, pc vfs.Call, _, src vfs.Handle, o vfs.OpenRef, off int64) error {
			_, err := s.Copy(t.Context(), pc, vfs.CopyArgs{Src: vfs.Anonymous(src), Dst: o, Extents: []vfs.Extent{{DstOff: off, Len: 2}}})
			return err
		}},
		{"clone", func(s *attrs, pc vfs.Call, _, src vfs.Handle, o vfs.OpenRef, off int64) error {
			_, err := s.Clone(t.Context(), pc, vfs.CopyArgs{Src: vfs.Anonymous(src), Dst: o, Extents: []vfs.Extent{{DstOff: off, Len: 2}}})
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAttrs(t)
			ctx := t.Context()
			h := s.file(t, "f", s.alice.Principal, 0o666)
			src := s.file(t, "src", s.alice.Principal, 0o666)
			pc := s.smb(t, "pc", s.alice.Principal)
			_, err := s.Write(ctx, pc, vfs.Anonymous(src), 0, []byte("xy"), vfs.Unstable)
			s.must(t, err)
			frozen := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
			other := s.opener(t, pc, "f", entity.ReadData|entity.WriteData)
			_, err = s.Write(ctx, pc, other, 0, []byte("abcd"), vfs.Unstable)
			s.must(t, err)
			s.must(t, errOf(s.SetAttr(ctx, pc, vfs.Target{H: h, Open: &frozen}, vfs.AttrChange{Suspend: entity.TimeModify})))
			attr := func() vfs.File {
				t.Helper()
				f, err := s.GetAttr(ctx, pc, h)
				s.must(t, err)
				return f
			}
			before := attr()
			s.must(t, c.do(s, pc, h, src, frozen, 0))
			if got := attr(); !got.Modify.Equal(before.Modify) || !before.Change.Before(got.Change) {
				t.Errorf("a %s through the open suspending Modify: Modify %v Change %v, want Modify %v and a Change after %v", c.name, got.Modify, got.Change, before.Modify, before.Change)
			}
			// Another extent, so the engine does not answer a repeated clone
			// as the retry of a finished one, changing nothing.
			s.must(t, c.do(s, pc, h, src, other, 2))
			if got := attr(); !got.Modify.Equal(got.Change) || !got.Modify.After(before.Modify) {
				t.Errorf("a %s through another open: Modify %v, want the change time %v, after %v", c.name, got.Modify, got.Change, before.Modify)
			}
		})
	}
}

// A flush asks write data or append data of what its open was granted, either
// of the two, whatever its caller may do to the file; a commit that is no
// flush, through no open or an NFS one, asks nothing. Catches an open that only
// reads syncing its file, one of the two asked alone, an NFS COMMIT refused, and
// a flush through an open that is closed or another client's judged by its file.
func TestAFlushAsksForTheRightToWrite(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.user(t, "alice41", "2000", s.share, entity.AccessReadWrite)
	h := s.file(t, "f", s.alice.Principal, 0o777)
	pc, nfs := s.smb(t, "pc", s.alice.Principal), s.nfs41(t, "a-host", 2000, 1)
	gone := s.unnamed(t, nfs, s.file(t, "gone", s.alice.Principal, 0o777), "gone", entity.ReadData)
	s.mkdir(t, s.fs.Root, "dir", 0o777)
	closed, theirs := s.opener(t, pc, "dir", entity.WriteData), s.opener(t, s.smb(t, "laptop", s.alice.Principal), "dir", entity.WriteData)
	s.must(t, errOf(s.Close(ctx, pc, closed, vfs.Seqs{})))
	for name, c := range map[string]struct {
		call vfs.Call
		ref  vfs.OpenRef
		want error
	}{
		"write data":                           {pc, s.opener(t, pc, "f", entity.WriteData), nil},
		"append data":                          {pc, s.opener(t, pc, "f", entity.AppendData), nil},
		"neither":                              {pc, s.opener(t, pc, "f", entity.ReadData|entity.Execute|entity.WriteAttributes), vfs.ErrAccess},
		"no open":                              {pc, vfs.Anonymous(h), nil},
		"an NFS open to read":                  {nfs, gone, nil},
		"a directory's closed open":            {pc, closed, &vfs.StateError{Kind: vfs.StateBadState}},
		"another client's open of a directory": {pc, theirs, &vfs.StateError{Kind: vfs.StateNotYours}},
	} {
		if _, err := s.Commit(ctx, c.call, c.ref, 0, 0); !errors.Is(err, c.want) {
			t.Errorf("a commit through %s: %v, want %v", name, err, c.want)
		}
	}
}

// unnamed opens h over NFS once its name is gone, an open that has an OpenID.
func (s *attrs) unnamed(t *testing.T, c vfs.Call, h vfs.Handle, name string, access vfs.Access) vfs.OpenRef {
	t.Helper()
	s.opener(t, c, name, access) // keeps the file alive once its name goes
	_, err := s.Unlink(t.Context(), proven(s.fs.Admin.Principal, inLab), vfs.Target{H: s.fs.Root}, []byte(name))
	s.must(t, err)
	r, err := s.Open(t.Context(), c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: access})
	s.must(t, err)
	if r.Ref.Open == 0 {
		t.Fatalf("an NFS open of a file with no name has no OpenID; the case this guards needs one")
	}
	return r.Ref
}

// A commit through an open is a flush that learns of a loss only for a
// caller stating WantOpenID: an NFS open of a file with no name is issued an
// OpenID too, as open state must find it again, and a commit through it
// across a loss still answers the verifier.
func TestAnUnnamedNFSOpenWithAnOpenIDDoesNotFlush(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	s.user(t, "alice41", "2000", s.share, entity.AccessReadWrite)
	h := s.file(t, "f", s.alice.Principal, 0o666)
	nfs := s.nfs41(t, "a-host", 2000, 1)
	ref := s.unnamed(t, nfs, h, "f", entity.ReadData|entity.WriteData)
	s.content.Lose(s.fs.Share.ID, fileOf(h))
	if _, err := s.Commit(ctx, nfs, ref, 0, 0); err != nil {
		t.Errorf("a commit through an unnamed NFS open with an OpenID across a loss: %v, want the verifier", err)
	}
}
