package ops

import (
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	cmdLock = 0x000a

	shared, exclusive, unlock, failNow = 0x01, 0x02, 0x04, 0x10 // MS-SMB2 2.2.26.1
)

// element is one element of a LOCK.
type element struct {
	offset, length uint64
	flags          uint32
}

// lockOf is a LOCK of els under a lock sequence. One of none still holds an
// element, which its fixed part counts (MS-SMB2 2.2.26).
func lockOf(id wire.FileID, sequence uint32, els ...element) []byte {
	b := binary.LittleEndian.AppendUint16([]byte{48, 0}, uint16(len(els)))
	b = binary.LittleEndian.AppendUint32(b, sequence)
	b = binary.LittleEndian.AppendUint64(b, id.Persistent)
	b = binary.LittleEndian.AppendUint64(b, id.Volatile)
	for _, e := range els {
		b = binary.LittleEndian.AppendUint64(b, e.offset)
		b = binary.LittleEndian.AppendUint64(b, e.length)
		b = binary.LittleEndian.AppendUint32(b, e.flags)
		b = append(b, 0, 0, 0, 0) // Reserved
	}
	if len(els) == 0 {
		b = append(b, make([]byte, 24)...)
	}
	return command(cmdLock, b...)
}

// locks sends a LOCK of els on id, due the one call its first element names, and
// answers its status.
func (f *openFile) locks(t *testing.T, id wire.FileID, sequence uint32, els ...element) core.Status {
	t.Helper()
	due := vfs.OpLock
	if els[0].flags&unlock != 0 {
		due = vfs.OpUnlock
	}
	return f.sends(t, 0x0311, lockOf(id, sequence, els...), due).Status
}

// lockStep is a LOCK of a list of steps, and its answer.
type lockStep struct {
	name string
	id   wire.FileID
	els  []element
	want core.Status
}

func (f *openFile) steps(t *testing.T, steps ...lockStep) {
	t.Helper()
	for _, s := range steps {
		if got := f.locks(t, s.id, 0, s.els...); got != s.want {
			t.Errorf("%s: status %#x, want %#x", s.name, uint32(got), uint32(s.want))
		}
	}
}

func one(offset, length uint64, flags uint32) []element {
	return []element{{offset, length, flags}}
}

// A lock is its open's: it keeps another open of the same session from the range,
// for a lock and for a READ, as its kind says, and only the open that took it
// gives it back.
func TestALockKeepsOtherOpensOut(t *testing.T) {
	f := newOpenFile(t, pattern(20))
	a, b := f.id, f.opens(t, false)
	f.steps(
		t,
		lockStep{"an exclusive lock", a, one(0, 10, exclusive|failNow), 0},
		lockStep{"a shared lock in it, by another open", b, one(5, 1, shared|failNow), statusLockNotGranted},
		lockStep{"one that may wait", b, one(5, 1, shared), statusLockNotGranted},
		lockStep{"the byte after it, by another open", b, one(10, 1, exclusive|failNow), 0},
		lockStep{"its unlock by another open", b, one(0, 10, unlock), statusRangeNotLocked},
	)
	for _, c := range []struct {
		name string
		id   wire.FileID
		want core.Status
	}{{"its open", a, 0}, {"another open", b, statusFileLockConflict}} {
		if got := f.sends(t, 0x0311, readOf(c.id, 0, 10, 0)).Status; got != c.want {
			t.Errorf("a READ of the locked range by %s: status %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
	}
	f.steps(
		t,
		lockStep{"its unlock", a, one(0, 10, unlock), 0},
		lockStep{"its unlock again", a, one(0, 10, unlock), statusRangeNotLocked},
		lockStep{"a shared lock", a, one(0, 10, shared|failNow), 0},
		lockStep{"a shared lock, by another open", b, one(0, 10, shared|failNow), 0},
		lockStep{"an exclusive lock over the two", b, one(0, 10, exclusive|failNow), statusLockNotGranted},
	)
}

// Two sessions of one client each number their opens from 1, and a lock is its
// open's: it keeps the other session's open of the same number from the range, which
// can't give it back either. The other lock is shared, since an exclusive one is kept out by
// its own open's locks too. Catches an owner named by the FileId's number.
func TestALockIsNotTheOtherSessions(t *testing.T) {
	f := newOpenFile(t, pattern(20))
	other := *f
	other.call.Session = vfs.SessionRef{ID: 2}
	other.s = f.state(protocol.SessionAuthenticated, sealed())
	tree, err := other.s.Session.Trees.Add(protocol.Tree{Share: f.Mem.Store.Share.ID, Root: f.Mem.Store.Root})
	if err != nil {
		t.Fatal(err)
	}
	other.s.Tree = tree
	id := other.opens(t, false)
	if id.Volatile != f.id.Volatile {
		t.Fatalf("the two sessions' first opens are numbered %d and %d, want one number", f.id.Volatile, id.Volatile)
	}
	f.steps(t, lockStep{"an exclusive lock", f.id, one(0, 10, exclusive|failNow), 0})
	other.steps(
		t,
		lockStep{"a shared lock in it, by the other session", id, one(0, 1, shared|failNow), statusLockNotGranted},
		lockStep{"its unlock by the other session", id, one(0, 10, unlock), statusRangeNotLocked},
	)
	f.steps(t, lockStep{"its unlock", f.id, one(0, 10, unlock), 0})
}

// A LOCK asks read data or write data of its open, an unlock too, before its elements
// are judged (RFC 22 §7). Catches a client that may do neither keeping others from the
// file's bytes, one of the two asked alone, and execute taken for read data, as a READ
// takes it.
func TestALockNeedsAccessToTheFilesData(t *testing.T) {
	f := newOpenFile(t, pattern(20))
	for _, access := range []vfs.Access{vfs.ReadData, vfs.WriteData} {
		id := f.grants(t, access)
		f.steps(
			t,
			lockStep{fmt.Sprintf("a lock through an open granted %#x", access), id, one(0, 1, exclusive|failNow), 0},
			lockStep{fmt.Sprintf("its unlock through an open granted %#x", access), id, one(0, 1, unlock), 0},
		)
	}
	if _, err := f.Mem.SetAttr(t.Context(), f.Mem.Admin(), vfs.Target{H: f.file}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatal(err)
	}
	neither := f.grants(t, vfs.ReadAttributes|vfs.AppendData|vfs.Execute)
	for name, els := range map[string][]element{"a lock": one(0, 1, shared|failNow), "an unlock": one(0, 1, unlock), "an element with no flag": one(0, 1, 0)} {
		if got := f.sends(t, 0x0311, lockOf(neither, 0, els...)).Status; got != statusAccessDenied {
			t.Errorf("%s through an open granted neither: status %#x, want %#x", name, uint32(got), uint32(statusAccessDenied))
		}
	}
}

// A list of locks is taken whole or not at all, and a list of unlocks stops at
// the first range not held, those before it given back (MS-SMB2 3.3.5.14).
func TestALockListIsOneStep(t *testing.T) {
	const lock = exclusive | failNow
	f := newOpenFile(t, nil)
	a, b := f.id, f.opens(t, false)
	f.steps(
		t,
		lockStep{"another open's lock", b, one(20, 1, lock), 0},
		lockStep{"three locks, the last on it", a, []element{{0, 1, lock}, {10, 1, lock}, {20, 1, lock}}, statusLockNotGranted},
		lockStep{"the first range, by the other open", b, one(0, 1, lock), 0},
		lockStep{"the second range, by the other open", b, one(10, 1, lock), 0},

		lockStep{"two locks", a, []element{{30, 1, lock}, {50, 1, lock}}, 0},
		lockStep{"three unlocks, the second of no lock", a, []element{{30, 1, unlock}, {40, 1, unlock}, {50, 1, unlock}}, statusRangeNotLocked},
		lockStep{"the range unlocked before it, by the other open", b, one(30, 1, lock), 0},
		lockStep{"the range after it, by the other open", b, one(50, 1, lock), statusLockNotGranted},
	)
}

// No call is made for a list with no element, nor for a list of locks with a bad
// one, whatever is before it, nor for a list of unlocks whose first is bad. A bad
// element is one of the other kind, of flags MS-SMB2 2.2.26.1 does not list, or one
// of several locks that may wait, all STATUS_INVALID_PARAMETER, or a range past the
// last byte, STATUS_INVALID_LOCK_RANGE.
func TestALockListRefusedBeforeItsCall(t *testing.T) {
	const last = math.MaxUint64
	f := newOpenFile(t, nil)
	for _, c := range []struct {
		name string
		els  []element
		want core.Status
	}{
		{"no element", nil, statusInvalidParameter},
		{"a lock, then an unlock", []element{{0, 1, shared | failNow}, {5, 1, unlock}}, statusInvalidParameter},
		{"a lock, then no flag", []element{{0, 1, shared | failNow}, {5, 1, 0}}, statusInvalidParameter},
		{"no flag", one(0, 1, 0), statusInvalidParameter},
		{"at once alone", one(0, 1, failNow), statusInvalidParameter},
		{"shared and exclusive", one(0, 1, shared|exclusive), statusInvalidParameter},
		{"an unlock at once", one(0, 1, unlock|failNow), statusInvalidParameter},
		{"an unlock of a shared lock", one(0, 1, unlock|shared), statusInvalidParameter},
		{"a flag of no meaning", one(0, 1, exclusive|0x100), statusInvalidParameter},
		{"two locks, the first may wait", []element{{0, 1, shared}, {5, 1, shared | failNow}}, statusInvalidParameter},
		{"two locks, the last may wait", []element{{0, 1, exclusive | failNow}, {5, 1, exclusive}}, statusInvalidParameter},
		{"a lock of the last byte and one more", one(last, 2, shared|failNow), statusInvalidLockRange},
		{"a lock of all ones", one(last, last, exclusive|failNow), statusInvalidLockRange},
		{"an unlock of the last byte and one more", one(last, 2, unlock), statusInvalidLockRange},
		{"a second lock past the last byte", []element{{0, 1, shared | failNow}, {last, 2, shared | failNow}}, statusInvalidLockRange},
		{"an unlock past the last byte, then one that is not", []element{{last, 2, unlock}, {0, 1, unlock}}, statusInvalidLockRange},
	} {
		if got := f.sends(t, 0x0311, lockOf(f.id, 0, c.els...)).Status; got != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(got), uint32(c.want))
		}
	}
}

// A list of unlocks with a bad element has the ranges before it unlocked and none
// after it, and is answered that element's status, or the call's own where that
// failed (RFC 22 §7). Catches the whole list refused first, which leaves its client
// holding ranges that a Windows server has unlocked.
func TestABadUnlockAfterGoodOnes(t *testing.T) {
	const lock = exclusive | failNow
	f := newOpenFile(t, nil)
	a, b := f.id, f.opens(t, false)
	for _, c := range []struct {
		name string
		bad  element
		want core.Status
	}{
		{"a range past the last byte", element{math.MaxUint64, 2, unlock}, statusInvalidLockRange},
		{"a lock", element{5, 1, shared | failNow}, statusInvalidParameter},
		{"a lock that may wait", element{5, 1, shared}, statusInvalidParameter},
		{"no flag", element{5, 1, 0}, statusInvalidParameter},
	} {
		f.steps(
			t,
			lockStep{"three locks", a, []element{{0, 1, lock}, {10, 1, lock}, {20, 1, lock}}, 0},
			lockStep{"two unlocks, " + c.name + ", an unlock", a, []element{{0, 1, unlock}, {10, 1, unlock}, c.bad, {20, 1, unlock}}, c.want},
			lockStep{"the ranges before it, by the other open", b, []element{{0, 1, lock}, {10, 1, lock}}, 0},
			lockStep{"the range after it, by the other open", b, one(20, 1, lock), statusLockNotGranted},
			lockStep{"their unlock", b, []element{{0, 1, unlock}, {10, 1, unlock}}, 0},
			lockStep{"an unlock of no lock, then " + c.name, a, []element{{0, 1, unlock}, c.bad}, statusRangeNotLocked},
			lockStep{"the last unlock", a, one(20, 1, unlock), 0},
		)
	}
}

// A range may end at the last byte, and a zero-length one is held as MS-FSA has
// it: against a lock on both sides of its offset, and no other.
func TestTheRangesAtTheEdges(t *testing.T) {
	const last, lock = math.MaxUint64, exclusive | failNow
	f := newOpenFile(t, nil)
	a, b := f.id, f.opens(t, false)
	f.steps(
		t,
		lockStep{"the last byte", a, one(last, 1, lock), 0},
		lockStep{"the last two, by another open", b, one(last-1, 2, lock), statusLockNotGranted},
		lockStep{"the one before it, by another open", b, one(last-1, 1, lock), 0},

		lockStep{"a zero-length lock", a, one(10, 0, lock), 0},
		lockStep{"both sides of it, by another open", b, one(9, 2, lock), statusLockNotGranted},
		lockStep{"from it on, by another open", b, one(10, 5, lock), 0},
		lockStep{"its unlock", a, one(10, 0, unlock), 0},
	)
}

// A LOCK names at most 64 ranges, which the service takes in one step.
func TestHowManyRangesALockNames(t *testing.T) {
	f := newOpenFile(t, nil)
	els := make([]element, 65)
	for i := range els {
		els[i] = element{uint64(i), 1, exclusive | failNow}
	}
	f.steps(
		t,
		lockStep{"65 ranges", f.id, els, statusInvalidParameter},
		lockStep{"64 ranges", f.id, els[:64], 0},
	)
}

// A directory has no byte-range locks (MS-FSA 2.1.5.8, 2.1.5.9).
func TestALockOnADirectory(t *testing.T) {
	f := newOpenFile(t, nil)
	res, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{H: f.Mem.Store.Root, Disposition: vfs.OpenExisting, Access: vfs.ReadData})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: res.Ref, Access: vfs.ReadData})
	if err != nil {
		t.Fatal(err)
	}
	f.steps(
		t,
		lockStep{"a lock", dir, one(0, 1, shared|failNow), statusInvalidParameter},
		lockStep{"an unlock", dir, one(0, 1, unlock), statusInvalidParameter},
	)
}

// sequence is a LOCK's sequence field: an index in the high 28 bits, a number in
// the low 4 (MS-SMB2 2.2.26).
func sequence(index, number uint32) uint32 { return index<<4 | number }

// held is how many locks of [0, 1) the open id holds, which it gives back.
func (f *openFile) held(t *testing.T, id wire.FileID) int {
	t.Helper()
	for n := range 10 {
		switch got := f.locks(t, id, 0, element{0, 1, unlock}); got {
		case 0:
		case statusRangeNotLocked:
			return n
		default:
			t.Fatalf("the unlock after %d: status %#x", n, uint32(got))
		}
	}
	t.Fatal("ten unlocks each gave a lock back")
	return 0
}

// On an open that keeps lock replay, a LOCK sent again under the sequence it
// was answered for succeeds and is not applied again, a lock and an unlock
// alike, and under another FileId of the same open too (RFC 22 §6.5).
func TestAReplayedLock(t *testing.T) {
	f := newOpenFile(t, nil)
	keeps := func(ref vfs.OpenRef) wire.FileID {
		id, err := f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: ref, Access: vfs.ReadData | vfs.WriteData, LockReplay: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := keeps(f.ref)
	again := keeps(f.ref)
	lock, free := element{0, 1, shared | failNow}, element{0, 1, unlock}
	send := func(name string, id wire.FileID, seq uint32, e element, want core.Status) {
		t.Helper()
		if got := f.locks(t, id, seq, e); got != want {
			t.Errorf("%s: status %#x, want %#x", name, uint32(got), uint32(want))
		}
	}

	send("a lock", id, sequence(1, 1), lock, 0)
	send("its replay", id, sequence(1, 1), lock, 0)
	send("its replay under the other FileId", again, sequence(1, 1), lock, 0)
	if n := f.held(t, id); n != 1 {
		t.Errorf("a lock and two replays hold %d locks, want 1", n)
	}

	send("a lock at one index", id, sequence(1, 2), lock, 0)
	send("a lock at another, under the same number", id, sequence(2, 2), lock, 0)
	if n := f.held(t, id); n != 2 {
		t.Errorf("two locks at two indexes hold %d locks, want 2", n)
	}

	send("a lock at the highest index", id, sequence(64, 15), lock, 0)
	send("the next number there", id, sequence(64, 0), lock, 0)
	send("its replay", id, sequence(64, 0), lock, 0)
	if n := f.held(t, id); n != 2 {
		t.Errorf("two locks at one index, each under its number, hold %d locks, want 2", n)
	}

	send("a lock", id, 0, lock, 0)
	send("an unlock", id, sequence(2, 1), free, 0)
	send("its replay", id, sequence(2, 1), free, 0)

	// A list refused for a bad element is not one that was answered for.
	send("a lock", id, 0, lock, 0)
	send("another", id, 0, lock, 0)
	if got := f.locks(t, id, sequence(3, 1), free, element{0, 1, 0}); got != statusInvalidParameter {
		t.Errorf("an unlock, then no flag: status %#x, want %#x", uint32(got), uint32(statusInvalidParameter))
	}
	send("an unlock under its sequence", id, sequence(3, 1), free, 0)
	if n := f.held(t, id); n != 0 {
		t.Errorf("two locks and two unlocks, the first of a refused list, hold %d locks, want 0", n)
	}
}

// A sequence is no replay's where the open keeps none, or where its index is not
// 1 to 64, however it would read cut to a byte: each LOCK is applied.
func TestALockSequenceThatNamesNoPlace(t *testing.T) {
	f := newOpenFile(t, nil)
	keeps, err := f.s.Files.Add(protocol.Open{Tree: f.s.Tree.ID, Ref: f.ref, Access: vfs.ReadData | vfs.WriteData, LockReplay: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		id   wire.FileID
		seq  uint32
	}{
		{"on an open that keeps none", f.id, sequence(1, 1)},
		{"at index 0", keeps, sequence(0, 1)},
		{"at index 65", keeps, sequence(65, 1)},
		{"at index 257", keeps, sequence(257, 1)},
	} {
		for range 2 {
			if got := f.locks(t, c.id, c.seq, element{0, 1, shared | failNow}); got != 0 {
				t.Errorf("a lock %s: status %#x", c.name, uint32(got))
			}
		}
		if n := f.held(t, c.id); n != 2 {
			t.Errorf("two locks under one sequence %s hold %d locks, want 2", c.name, n)
		}
	}
}

// A LOCK that unlocks releases state, so a drain and an expired session let it
// run; one that locks does not (RFC 22 §4.1, §16.5).
func TestWhatALockDoesToState(t *testing.T) {
	f := newOpenFile(t, nil)
	for _, c := range []struct {
		name string
		els  []element
		want core.Role
	}{
		{"a lock", one(0, 1, shared|failNow), core.RoleNone},
		{"its unlock", one(0, 1, unlock), core.RoleRelease},
	} {
		due := []vfs.Op{vfs.OpLock}
		if c.want == core.RoleRelease {
			due = []vfs.Op{vfs.OpUnlock}
		}
		if rep := f.sends(t, 0x0311, lockOf(f.id, 0, c.els...), due...); rep.Status != 0 || rep.Role != c.want {
			t.Errorf("%s: status %#x, role %d; want role %d", c.name, uint32(rep.Status), rep.Role, c.want)
		}
	}
	if rep := f.sends(t, 0x0311, lockOf(f.id, 0)); rep.Role != core.RoleNone {
		t.Errorf("a LOCK with no element: role %d, want %d", rep.Role, core.RoleNone)
	}
}
