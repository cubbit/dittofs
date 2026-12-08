package v4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math"
	"net/netip"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The codes of LOCK, LOCKT, LOCKU and RELEASE_LOCKOWNER and the statuses
// their tests read beside the other files', from RFC 7530 sections 13 and 16.
const (
	codeLock             = 12
	codeLockT            = 13
	codeLockU            = 14
	codeReleaseLockOwner = 39
	statusDenied         = 10010
	statusLocksHeld      = 10037
)

// The nfs_lock_type4 values by hand (RFC 7530 section 16.10.2), and
// NFS4_UINT64_MAX, a length to the last byte.
const (
	typeRead   = 1
	typeWrite  = 2
	typeReadW  = 3
	typeWriteW = 4
	toEnd      = math.MaxUint64
)

// aLock is a lock state's stateid, quoted by hand, that no test's service
// holds.
var aLock = quote(vfs.StateRef{Type: vfs.StateLock, Token: 1, Seq: 1})

// recoverByNotice is open state's RecoverNotice, the recovery kind of an NLM
// host, which learns of a lost state by a restart notice.
const recoverByNotice vfs.RecoveryKind = 4

// lockDue, unlockDue and releaseDue are a LOCK, a LOCKU and a
// RELEASE_LOCKOWNER due their one Lock, Unlock and ReleaseLockOwner.
var (
	lockDue    = adaptertest.Expect{Call: vfs.OpLock}
	unlockDue  = adaptertest.Expect{Call: vfs.OpUnlock}
	releaseDue = adaptertest.Expect{Call: vfs.OpReleaseLockOwner}
)

// newOwnerArgsOf is LOCK4args by hand with open_to_lock_owner4: the lock
// type, reclaim false, offset and length, new_lock_owner true, the open
// owner's seqid, the open's stateid, the lock owner's first seqid and the
// lock_owner4 of client cl.
func newOwnerArgsOf(typ uint32, off, length uint64, openSeqid uint32, open []byte, lockSeqid uint32, cl vfs.ClientID, owner string) []byte {
	b := append(append(append(words(typ, 0), u64(off)...), u64(length)...), words(1, openSeqid)...)
	b = append(append(b, open...), words(lockSeqid)...)
	return append(append(b, u64(uint64(cl))...), opaque([]byte(owner))...)
}

// existArgsOf is LOCK4args by hand with exist_lock_owner4: the lock type,
// reclaim false, offset and length, new_lock_owner false, the lock stateid and
// the lock owner's seqid.
func existArgsOf(typ uint32, off, length uint64, lock []byte, lockSeqid uint32) []byte {
	b := append(append(append(words(typ, 0), u64(off)...), u64(length)...), words(0)...)
	return append(append(b, lock...), words(lockSeqid)...)
}

// The places of LOCK4args' lock type, its first word, reclaim, after the lock
// type, and new_lock_owner, after the type, reclaim, offset and length.
const (
	lockTypeAt = 0
	reclaimAt  = lockTypeAt + wire.XDRUnit                  // after nfs_lock_type4
	newOwnerAt = reclaimAt + wire.XDRUnit + 2*wire.XDRHyper // after reclaim, offset and length
)

// Where the captured NFSv4.0 calls hold their arguments, each past the RPC
// header with the client's AUTH_SYS credential, the COMPOUND head and the
// operation's code: LOCK's and LOCKU's also past PUTFH's arguments, under a
// credential with one group; RELEASE_LOCKOWNER's, under one with none, the
// call's only operation.
const (
	captureLockArgs    = 120
	captureReleaseArgs = 88
)

// with is b with the word at at set to v.
func with(b []byte, at int, v uint32) []byte {
	b = bytes.Clone(b)
	binary.BigEndian.PutUint32(b[at:], v)
	return b
}

// reclaiming is LOCK4args b with reclaim set.
func reclaiming(b []byte) []byte { return with(b, reclaimAt, 1) }

// locktArgsOf is LOCKT4args by hand: the lock type, offset and length, and
// the lock_owner4 of client cl.
func locktArgsOf(typ uint32, off, length uint64, cl vfs.ClientID, owner string) []byte {
	b := append(append(append(words(typ), u64(off)...), u64(length)...), u64(uint64(cl))...)
	return append(b, opaque([]byte(owner))...)
}

// lockuArgsOf is LOCKU4args by hand: the lock type, the lock owner's seqid,
// the lock stateid, offset and length.
func lockuArgsOf(typ, seqid uint32, lock []byte, off, length uint64) []byte {
	return append(append(append(words(typ, seqid), lock...), u64(off)...), u64(length)...)
}

// releaseArgsOf is RELEASE_LOCKOWNER4args by hand: the lock_owner4 of client
// cl.
func releaseArgsOf(cl vfs.ClientID, owner string) []byte {
	return append(u64(uint64(cl)), opaque([]byte(owner))...)
}

// deniedAs is code's NFS4ERR_DENIED by hand, then LOCK4denied: offset,
// length, the lock type, and the holder's lock_owner4 of client cl.
func deniedAs(code uint32, off, length uint64, typ uint32, cl vfs.ClientID, owner string) []byte {
	b := append(append(append(opHead(code, statusDenied), u64(off)...), u64(length)...), words(typ)...)
	return append(append(b, u64(uint64(cl))...), opaque([]byte(owner))...)
}

// lockedAs takes a lock of r, exclusive, under ref through the service, for
// c's lock owner name, introducing it, and answers the lock state.
func lockedAs(t *testing.T, rn *adaptertest.Runner, c vfs.Call, ref vfs.OpenRef, name string, r vfs.ByteRange) vfs.StateRef {
	t.Helper()
	st, err := rn.Mem.Lock(t.Context(), c, ref, vfs.LockReq{
		Owner:  vfs.LockOwner{Client: c.Client, Name: []byte(name)},
		Ranges: []vfs.LockRange{{ByteRange: r, Exclusive: true}},
	})
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	return st
}

// nlmLocked locks r of h, exclusive, through the service as an NLM host's
// lock manager does: a client of its own under NLM's profile, its owner
// named by the host, under the file's anonymous open, as a lock outside any
// open is taken (RFC 21 section 6.1).
func nlmLocked(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, r vfs.ByteRange) {
	t.Helper()
	c := rn.Mem.Admin()
	c.Caps = vfs.NLMCaps
	info := vfs.ClientInfo{Protocol: vfs.ProtocolNLM, Name: []byte("host"), Boot: [8]byte{1}, Recovery: recoverByNotice}
	cl, _, err := rn.Mem.Connect(t.Context(), c, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	c.Client = cl
	if _, err := rn.Mem.Lock(t.Context(), c, vfs.Anonymous(h), vfs.LockReq{
		Owner:  vfs.LockOwner{Client: cl, Name: []byte("svid 1, oh host")},
		Ranges: []vfs.LockRange{{ByteRange: r, Exclusive: true}},
	}); err != nil {
		t.Fatalf("an NLM host's Lock: %v", err)
	}
}

// smbLocked locks r of h, exclusive, through the service as an SMB client
// does: under its own open of h, for an owner whose locks stack (RFC 14
// section 2.3).
func smbLocked(t *testing.T, rn *adaptertest.Runner, h vfs.Handle, r vfs.ByteRange) {
	t.Helper()
	c := smbCall(t, rn, 9)
	o, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData})
	if err != nil {
		t.Fatalf("an SMB Open: %v", err)
	}
	if _, err := rn.Mem.Lock(t.Context(), c, o.Ref, vfs.LockReq{
		Owner:  vfs.LockOwner{Client: c.Client, Name: []byte("an SMB open's owner"), Stack: true},
		Ranges: []vfs.LockRange{{ByteRange: r, Exclusive: true}},
	}); err != nil {
		t.Fatalf("an SMB Lock: %v", err)
	}
}

// introduced40 opens h through the service as owner "oo" of NFSv4.0 client
// cl at seqids 1 and 2, then answers the lock stateid of the LOCK that
// introduces lock owner "lo" with a write lock of [0, 10), at the open owner's
// seqid 3 and the lock owner's first, 0.
func introduced40(t *testing.T, rn *adaptertest.Runner, cl vfs.ClientID, h vfs.Handle) (open, lock []byte) {
	t.Helper()
	open = quote(opened40(t, rn, cl, "oo", h).State)
	lock = stateidAs(t, "LOCK introducing lo", codeLock, member(t, rn, rn.Mem.Admin(), 0, h, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, cl, "lo"), lockDue))
	return open, lock
}

// leaseRunOut runs rn's client leases out on the service's clock, a second
// past their end, their state not ended: the sweep the end wakes finds each
// client lapsed and is refused its record's delete, so each stays known with
// its lease ended, as between a lease's end and the sweep that ends it. That
// sweep, judging no lease still to end, arms its next at SweepEvery.
func leaseRunOut(t *testing.T, rn *adaptertest.Runner) {
	t.Helper()
	clock, bound := rn.Mem.Clock, time.Now().Add(time.Minute)
	for clock.Pending() == 0 {
		if time.Now().After(bound) {
			t.Fatal("the service armed no sweep")
		}
		runtime.Gosched()
	}
	rn.Mem.FailClientDeletes(t)
	armed := clock.Armed(memory.SweepEvery)
	clock.Advance(leaseSeconds*time.Second + time.Second)
	select {
	case <-armed:
	case <-time.After(time.Minute):
		t.Fatalf("the sweep past the lease armed no next of %v", memory.SweepEvery)
	}
}

// current is the stateid quoted at seqid 0, which over NFSv4.1 names the
// state at its current seqid (RFC 8881 section 8.2.2).
func current(quoted []byte) []byte { return with(quoted, 0, 0) }

// next checks quoted is prev's stateid at the next seqid, the other kept, as
// a LOCK or LOCKU of a lock state answers it (RFC 21 section 5.2 rule 3).
func next(t *testing.T, name string, prev, quoted []byte) {
	t.Helper()
	if binary.BigEndian.Uint32(quoted) != binary.BigEndian.Uint32(prev)+1 || !bytes.Equal(quoted[wire.XDRUnit:], prev[wire.XDRUnit:]) {
		t.Errorf("%s answered the stateid %x, want %x at its next seqid", name, quoted, prev)
	}
}

// Over NFSv4.0, a LOCK naming a new lock owner after an OPEN and its confirm
// is sequenced against the open owner, at its seqid 3, numbers the lock owner
// from the seqid it names, 7, and answers a lock stateid; the lock owner's
// next LOCK and its LOCKU, at its seqids 8 and 9, are served, each answering the lock stateid at its next seqid; and the open
// owner's CLOSE at its seqid 4 is served. Over NFSv4.1, whose server ignores
// every seqid, the same LOCK, LOCK and LOCKU are served, the LOCKU quoting
// the current stateid the LOCK before it in the compound set (RFC 21 section
// 4.2, RFC 7530 section 16.10, RFC 8881 sections 8.2.3 and 18.10).
func TestALockIntroducesItsOwnerThenRunsAtItsOwnSeqids(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	admin, c40 := rn.Mem.Admin(), nfs40(t, rn, "c40")
	open := quote(opened40(t, rn, c40, "oo", f).State)
	lock := stateidAs(t, "LOCK introducing lo at 7", codeLock, member(t, rn, admin, 0, f, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 3, open, 7, c40, "lo"), lockDue))
	if tag := lock[wire.XDRUnit] & otherTagMask; tag != byte(vfs.StateLock) {
		t.Errorf("LOCK answered %x, whose tag %d is not a lock state's", lock, tag)
	}
	again := stateidAs(t, "LOCK at lo's seqid 8", codeLock, member(t, rn, admin, 0, f, codeLock, existArgsOf(typeRead, 20, 10, lock, 8), lockDue))
	next(t, "LOCK at lo's seqid 8", lock, again)
	unlocked := stateidAs(t, "LOCKU at lo's seqid 9", codeLockU, member(t, rn, admin, 0, f, codeLockU, lockuArgsOf(typeRead, 9, again, 0, toEnd), unlockDue))
	next(t, "LOCKU at lo's seqid 9", again, unlocked)
	if got := member(t, rn, admin, 0, f, codeClose, closeArgsOf(4, open), closeDue); statusOf(got) != statusOK {
		t.Errorf("CLOSE at oo's seqid 4 answered %x, want NFS4_OK", got)
	}

	g := newFile(t, rn, "g", regularFile)
	c41 := onSession(t, rn, "c41", 1)
	cp := newCompound(t, rn, c41, 1)
	cp.state().Cur.FH = g
	run := func(code uint32, args []byte, e adaptertest.Expect) []byte {
		return nfsharness.Member(t, rn, cp.members, code, cp.r, args, e)
	}
	first := stateidAs(t, "NFSv4.1 LOCK", codeLock, run(codeLock, newOwnerArgsOf(typeWrite, 0, 10, 9, quote(opened(t, rn, c41, g).State), 9, 0, "lo"), lockDue))
	second := stateidAs(t, "NFSv4.1 LOCK of lo", codeLock, run(codeLock, existArgsOf(typeWrite, 20, 10, first, 9), lockDue))
	next(t, "NFSv4.1 LOCK of lo", first, second)
	// Another compound's LOCK of lo moves its lock state past the seqid the
	// current stateid holds, before this compound's LOCK and again before its
	// LOCKU; the current stateid names the state at its current seqid all the
	// same, its seqid zeroed.
	var s stateid4
	if _, err := s.DecodeWire(second, 0); err != nil {
		t.Fatal(err)
	}
	s.Seqid = 0 // the state at its current seqid, each time
	ref, err := stateRef(s, g, false)
	if err != nil {
		t.Fatal(err)
	}
	moveOn := func(at uint64) []byte {
		t.Helper()
		moved, err := rn.Mem.Lock(t.Context(), c41, ref, vfs.LockReq{StateOwner: true, Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: at, Length: 1}}}})
		if err != nil {
			t.Fatalf("another compound's Lock: %v", err)
		}
		return quote(moved)
	}
	moved := moveOn(40)
	third := stateidAs(t, "NFSv4.1 LOCK of the current stateid", codeLock, run(codeLock, existArgsOf(typeWrite, 50, 1, currentQuoted, 9), lockDue))
	next(t, "NFSv4.1 LOCK of the current stateid", moved, third)
	moved = moveOn(60)
	next(t, "NFSv4.1 LOCKU of the current stateid", moved, stateidAs(t, "NFSv4.1 LOCKU", codeLockU, run(codeLockU, lockuArgsOf(typeWrite, 9, currentQuoted, 0, toEnd), unlockDue)))
}

// A LOCK and a LOCKU presenting the anonymous or the bypass stateid, which
// name no open and no lock state, are NFS4ERR_BAD_STATEID with no call: a
// LOCK under the file's anonymous open would take a lock no NFSv4 owner's
// open holds (RFC 8881 sections 8.2.3 and 18.10.3).
func TestALockOfASpecialStateidIsBad(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	c41 := onSession(t, rn, "c41", 1)
	for name, special := range map[string]stateid4{"anonymous": anonymousStateid, "bypass": bypassStateid} {
		quoted := append(words(special.Seqid), special.Other[:]...)
		for _, op := range []struct {
			name string
			code uint32
			args []byte
		}{
			{"LOCK", codeLock, newOwnerArgsOf(typeWrite, 0, 1, 0, quoted, 0, 0, "lo")},
			{"LOCK of an owner", codeLock, existArgsOf(typeWrite, 0, 1, quoted, 0)},
			{"LOCKU", codeLockU, lockuArgsOf(typeWrite, 0, quoted, 0, 1)},
		} {
			if got := member(t, rn, c41, 1, f, op.code, op.args, adaptertest.Expect{}); !bytes.Equal(got, opHead(op.code, statusBadStateid)) {
				t.Errorf("%s of the %s stateid answered %x, want NFS4ERR_BAD_STATEID alone", op.name, name, got)
			}
		}
	}
}

// A LOCK and a LOCKT whose current filehandle is no regular file, made
// through the service, are answered from its TypeError and the minor
// version: a symbolic link NFS4ERR_INVAL at minor version 0 and
// NFS4ERR_SYMLINK from 1, a FIFO NFS4ERR_INVAL and NFS4ERR_WRONG_TYPE, and a
// directory NFS4ERR_ISDIR at both. RFC 8881 section 18.11.3: "If the current
// filehandle designates a symbolic link, NFS4ERR_SYMLINK is returned. In all
// other cases, NFS4ERR_WRONG_TYPE is returned"; RFC 7530 section 13.2 lists
// neither for them (RFC 21 section 11.5).
func TestALockOfAFileThatIsNoRegularOne(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	c41 := onSession(t, rn, "c41", 1)
	open41 := quote(opened(t, rn, c41, f).State)
	for i, c := range []struct {
		name string
		args vfs.CreateArgs
		want [2]uint32 // at minor versions 0 and 1
	}{
		{"a symbolic link", vfs.CreateArgs{Kind: vfs.CreateSymlink, Target: []byte("f")}, [2]uint32{statusInval, statusSymlink}},
		{"a FIFO", vfs.CreateArgs{Kind: vfs.CreateFifo}, [2]uint32{statusInval, statusWrongType}},
		{"a directory", vfs.CreateArgs{Kind: vfs.CreateDir}, [2]uint32{statusIsDir, statusIsDir}},
	} {
		h := newFile(t, rn, c.name, c.args)
		c40 := nfs40(t, rn, "c40 "+strconv.Itoa(i))
		open40 := quote(opened40(t, rn, c40, "oo", f).State)
		for minor, want := range c.want {
			call, lock, lockt := rn.Mem.Admin(), newOwnerArgsOf(typeWrite, 0, 1, 3, open40, 0, c40, "lo"), locktArgsOf(typeWrite, 0, 1, c40, "lo")
			if minor == 1 {
				call, lock, lockt = c41, newOwnerArgsOf(typeWrite, 0, 1, 0, open41, 0, 0, "lo"), locktArgsOf(typeWrite, 0, 1, 0, "lo")
			}
			if got := member(t, rn, call, core.Version(minor), h, codeLock, lock, lockDue); !bytes.Equal(got, opHead(codeLock, want)) {
				t.Errorf("minor %d: LOCK of %s answered %x, want status %d alone", minor, c.name, got, want)
			}
			if got := member(t, rn, call, core.Version(minor), h, codeLockT, lockt, adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLockT, want)) {
				t.Errorf("minor %d: LOCKT of %s answered %x, want status %d alone", minor, c.name, got, want)
			}
		}
	}
}

// A LOCK and a LOCKT ask the type their lock type names: another owner's read
// lock leaves a read LOCK served and a read LOCKT answered NFS4_OK, and
// refuses a write LOCKT, NFS4ERR_DENIED naming the read lock (RFC 8881
// section 18.10.3, RFC 7530 section 16.10.4).
func TestALockAsksTheTypeItNames(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	a, b := onSession(t, rn, "a", 1), onSession(t, rn, "b", 2)
	stateidAs(t, "a's read LOCK", codeLock, member(t, rn, a, 1, f, codeLock, newOwnerArgsOf(typeRead, 0, 10, 0, quote(opened(t, rn, a, f).State), 0, 0, "la"), lockDue))
	if got := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeRead, 0, 10, 0, "lb"), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLockT, statusOK)) {
		t.Errorf("b's read LOCKT answered %x, want NFS4_OK", got)
	}
	if got, want := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeWrite, 5, 1, 0, "lb"), adaptertest.Expect{}), deniedAs(codeLockT, 0, 10, typeRead, a.Client, "la"); !bytes.Equal(got, want) {
		t.Errorf("b's write LOCKT answered %x, want %x", got, want)
	}
	stateidAs(t, "b's read LOCK", codeLock, member(t, rn, b, 1, f, codeLock, newOwnerArgsOf(typeReadW, 0, 10, 0, quote(opened(t, rn, b, f).State), 0, 0, "lb"), lockDue))
}

// A LOCK and a LOCKT over a range another client's lock holds are
// NFS4ERR_DENIED with LOCK4denied, decoded from the reply's bytes: the held
// range and type, and as holder an NFSv4 lock owner's client ID and owner
// bytes, but client ID 0 and an empty owner for an NLM host's lock and an SMB
// open's, which name no NFSv4 owner (RFC 21 sections 5.5 and 13, "§5.5, §6.1
// conflict holder").
func TestAConflictNamesAnNFSv4HolderAndBlanksAnyOther(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	held := vfs.ByteRange{Offset: 100, Length: 50}
	b := onSession(t, rn, "b", 2)
	for _, c := range []struct {
		name  string
		hold  func(h vfs.Handle) (vfs.ClientID, string)
		owned bool
	}{
		{"an NFSv4 lock owner", func(h vfs.Handle) (vfs.ClientID, string) {
			a := onSession(t, rn, "a", 1)
			lockedAs(t, rn, a, opened(t, rn, a, h), "la", held)
			return a.Client, "la"
		}, true},
		{"an NLM host", func(h vfs.Handle) (vfs.ClientID, string) { nlmLocked(t, rn, h, held); return 0, "" }, false},
		{"an SMB open", func(h vfs.Handle) (vfs.ClientID, string) { smbLocked(t, rn, h, held); return 0, "" }, false},
	} {
		h := newFile(t, rn, c.name, vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
		cl, owner := c.hold(h)
		open := quote(opened(t, rn, b, h).State)
		if got, want := member(t, rn, b, 1, h, codeLock, newOwnerArgsOf(typeRead, 120, 1, 0, open, 0, 0, "lb"), lockDue), deniedAs(codeLock, 100, 50, typeWrite, cl, owner); !bytes.Equal(got, want) {
			t.Errorf("%s: LOCK answered %x, want %x", c.name, got, want)
		}
		if got, want := member(t, rn, b, 1, h, codeLockT, locktArgsOf(typeRead, 0, 101, 0, "lb"), adaptertest.Expect{}), deniedAs(codeLockT, 100, 50, typeWrite, cl, owner); !bytes.Equal(got, want) {
			t.Errorf("%s: LOCKT answered %x, want %x", c.name, got, want)
		}
	}
}

// A LOCKT against an NLM host's whole-file lock, from offset 0 to the last
// byte, answers LOCK4denied's length all ones, never 2^64, which a length
// worked out as the last byte less the offset plus one overflows to 0 (RFC
// 21 section 5.5).
func TestALockTAgainstAWholeFileNLMLockDeniesToTheLastByte(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	nlmLocked(t, rn, f, vfs.ByteRange{Offset: 0, Length: toEnd})
	c41 := onSession(t, rn, "c41", 1)
	if got, want := member(t, rn, c41, 1, f, codeLockT, locktArgsOf(typeWrite, 1<<40, 1, 0, "lo"), adaptertest.Expect{}), deniedAs(codeLockT, 0, toEnd, typeWrite, 0, ""); !bytes.Equal(got, want) {
		t.Errorf("LOCKT answered %x, want %x", got, want)
	}
}

// A LOCKU of a range its owner holds only part of releases that part and
// succeeds, and one of a range it holds none of succeeds too; the rest of
// its lock still refuses another owner, as LOCKT shows (RFC 21 section 5.5).
func TestALockUOfARangeHeldInPartReleasesThatPart(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	a := onSession(t, rn, "a", 1)
	lock := current(quote(lockedAs(t, rn, a, opened(t, rn, a, f), "la", vfs.ByteRange{Offset: 0, Length: 100})))
	for _, r := range [][2]uint64{{50, 100}, {200, 100}} {
		if got := member(t, rn, a, 1, f, codeLockU, lockuArgsOf(typeWrite, 0, lock, r[0], r[1]), unlockDue); statusOf(got) != statusOK {
			t.Errorf("LOCKU of [%d, %d) answered %x, want NFS4_OK", r[0], r[0]+r[1], got)
		}
	}
	b := onSession(t, rn, "b", 2)
	if got, want := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeWrite, 0, toEnd, 0, "lb"), adaptertest.Expect{}), deniedAs(codeLockT, 0, 50, typeWrite, a.Client, "la"); !bytes.Equal(got, want) {
		t.Errorf("LOCKT of the whole file answered %x, want %x", got, want)
	}
	if got := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeWrite, 50, 50, 0, "lb"), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLockT, statusOK)) {
		t.Errorf("LOCKT of the released part answered %x, want NFS4_OK", got)
	}
}

// A WRITEW_LT that conflicts is NFS4ERR_DENIED and leaves a waiter: once the
// holder unlocks, another owner's LOCK of the freed range is refused, the
// range held for the waiter, whose poll, the same LOCK again, is served (RFC
// 21 section 5.5, RFC 14 section 2.10).
func TestAWaitingLockIsPolledAndItsRangeReserved(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	a, b, c := onSession(t, rn, "a", 1), onSession(t, rn, "b", 2), onSession(t, rn, "c", 3)
	aOpen := opened(t, rn, a, f)
	held := lockedAs(t, rn, a, aOpen, "la", vfs.ByteRange{Offset: 0, Length: 10})
	poll := newOwnerArgsOf(typeWriteW, 0, 10, 0, quote(opened(t, rn, b, f).State), 0, 0, "lb")
	if got, want := member(t, rn, b, 1, f, codeLock, poll, lockDue), deniedAs(codeLock, 0, 10, typeWrite, a.Client, "la"); !bytes.Equal(got, want) {
		t.Fatalf("the WRITEW_LT answered %x, want %x", got, want)
	}
	if _, err := rn.Mem.Unlock(t.Context(), a, vfs.OpenRef{Kind: vfs.RefLocked, State: held, Handle: f}, nil, []vfs.ByteRange{{Offset: 0, Length: 10}}, vfs.Seqs{}, nil); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if got := member(t, rn, c, 1, f, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 0, quote(opened(t, rn, c, f).State), 0, 0, "lc"), lockDue); statusOf(got) != statusDenied {
		t.Errorf("another owner's LOCK of the freed range answered %x, want NFS4ERR_DENIED", got)
	}
	stateidAs(t, "the waiter's poll", codeLock, member(t, rn, b, 1, f, codeLock, poll, lockDue))
}

// krbLockShare is a share requiring Kerberos holding a file, an NFSv4.0
// client's open and lock on it taken before the share required it, and an
// AUTH_SYS call. Each of LOCK, LOCKT and LOCKU is its own top-level test, so
// each gate is pinned by name.
type krbLockShare struct {
	rn         *adaptertest.Runner
	f          vfs.Handle
	cl         vfs.ClientID
	open, lock []byte
	sys        vfs.Call
}

// newKrbLockShare builds a krbLockShare.
func newKrbLockShare(t *testing.T) krbLockShare {
	t.Helper()
	rn := adaptertest.NewRunner(t)
	krb, root := rn.Mem.AddShare(t, "krb", "/krb")
	made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), root, []byte("f"), regularFile)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	cl := nfs40(t, rn, "c40")
	open, lock := introduced40(t, rn, cl, made.Handle)
	rn.Mem.Admit(t, krb, memory.Policy{Flavors: []string{"kerberos"}, MinProof: "ticket"})
	return krbLockShare{rn: rn, f: made.Handle, cl: cl, open: open, lock: lock, sys: claiming(rn, 0)}
}

// wrongSec checks that op over AUTH_SYS is NFS4ERR_WRONGSEC and nothing past
// it, the share refusing the flavour at the operation's own call (RFC 21
// section 11.5, RFC 20 section 4.10).
func (k krbLockShare) wrongSec(t *testing.T, name string, code uint32, args []byte, e adaptertest.Expect) {
	t.Helper()
	if got := member(t, k.rn, k.sys, 0, k.f, code, args, e); !bytes.Equal(got, opHead(code, statusWrongSec)) {
		t.Errorf("%s over AUTH_SYS answered %x, want NFS4ERR_WRONGSEC alone", name, got)
	}
}

// Over AUTH_SYS on a share requiring Kerberos, LOCK is NFS4ERR_WRONGSEC.
func TestLOCKMeetsTheSharesFlavour(t *testing.T) {
	k := newKrbLockShare(t)
	k.wrongSec(t, "LOCK", codeLock, newOwnerArgsOf(typeWrite, 20, 1, 4, k.open, 0, k.cl, "l2"), lockDue)
}

// Over AUTH_SYS on a share requiring Kerberos, LOCKT is NFS4ERR_WRONGSEC.
func TestLOCKTMeetsTheSharesFlavour(t *testing.T) {
	k := newKrbLockShare(t)
	k.wrongSec(t, "LOCKT", codeLockT, locktArgsOf(typeWrite, 0, 1, k.cl, "l2"), adaptertest.Expect{})
}

// Over AUTH_SYS on a share requiring Kerberos, LOCKU is NFS4ERR_WRONGSEC.
func TestLOCKUMeetsTheSharesFlavour(t *testing.T) {
	k := newKrbLockShare(t)
	k.wrongSec(t, "LOCKU", codeLockU, lockuArgsOf(typeWrite, 1, k.lock, 0, 10), unlockDue)
}

// LOCKT takes no open, so it is gated as a lock outside an open is, over
// AUTH_SYS: as bob on alice's 0600 file a read and a write test are refused,
// NFS4ERR_ACCESS; on her 0644 file both are answered; and as alice on her own
// 0200 file a write test is answered, by ownership, a write lock asking no
// more than a read lock (RFC 19 sections 3.8 and 9, "§3.8 locks outside an
// open").
func TestALockTIsGatedAsALockOutsideAnOpen(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	share := rn.Mem.Store.Share.ID
	alice, bob := rn.Mem.AddUser(t, "alice", 1000), rn.Mem.AddUser(t, "bob", 1001)
	rn.Mem.Grant(t, share, alice)
	rn.Mem.Grant(t, share, bob)
	asAlice, asBob := claiming(rn, 1000), claiming(rn, 1001)
	file := func(name string, mode uint32) vfs.Handle {
		h := newFile(t, rn, name, vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(mode)})
		setFile(t, rn, h, vfs.Attrs{}.WithOwner(alice))
		return h
	}
	private, public, writeOnly := file("private", 0o600), file("public", 0o644), file("write-only", 0o200)
	for _, c := range []struct {
		name string
		call vfs.Call
		h    vfs.Handle
		typ  uint32
		want uint32
	}{
		{"bob's read test on alice's 0600 file", asBob, private, typeRead, statusAccess},
		{"bob's write test on alice's 0600 file", asBob, private, typeWrite, statusAccess},
		{"bob's read test on alice's 0644 file", asBob, public, typeRead, statusOK},
		{"bob's write test on alice's 0644 file", asBob, public, typeWrite, statusOK},
		{"alice's write test on her 0200 file", asAlice, writeOnly, typeWrite, statusOK},
	} {
		if got := member(t, rn, c.call, 1, c.h, codeLockT, locktArgsOf(c.typ, 0, 1, 0, "lo"), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLockT, c.want)) {
			t.Errorf("%s answered %x, want status %d alone", c.name, got, c.want)
		}
	}
}

// The ranges LOCK, LOCKT and LOCKU name are RFC 8881 section 18.10.3's: a
// length of all ones from offset 0 and from an offset past 0, and offset
// 2^64-2 with length 1, are served; a length of 0, and offset 2^64-1 with
// length 1 and with length 2, whose sums pass 2^64-1, are NFS4ERR_INVAL with
// no call. A length of all ones reaches 2^64-1 from any offset: another
// owner's LOCKT of byte 2^64-2, the last a length other than all ones can
// name, meets the lock from offset 0 and the one from offset 5, each denied
// to the last byte (RFC 21 section 5.5).
func TestTheLockRangesTheRFCsAllowAndRefuse(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	a, b := onSession(t, rn, "a", 1), onSession(t, rn, "b", 2)
	for _, r := range []struct {
		name        string
		off, length uint64
		served      bool
	}{
		{"all ones from offset 0", 0, toEnd, true},
		{"all ones from offset 5", 5, toEnd, true},
		{"offset 2^64-2, length 1", math.MaxUint64 - 1, 1, true},
		{"length 0", 7, 0, false},
		{"offset 2^64-1, length 1", math.MaxUint64, 1, false},
		{"offset 2^64-1, length 2", math.MaxUint64, 2, false},
	} {
		f := newFile(t, rn, r.name, regularFile)
		cp := newCompound(t, rn, a, 1)
		cp.state().Cur.FH = f
		lock := current(stateidAs(t, r.name+": the LOCK it runs against", codeLock, nfsharness.Member(t, rn, cp.members, codeLock, cp.r, newOwnerArgsOf(typeRead, 1000, 1, 0, quote(opened(t, rn, a, f).State), 0, 0, "la"), lockDue)))
		want, e, ue := uint32(statusInval), adaptertest.Expect{}, adaptertest.Expect{}
		if r.served {
			want, e, ue = statusOK, lockDue, unlockDue
		}
		for _, op := range []struct {
			name string
			code uint32
			args []byte
			e    adaptertest.Expect
		}{
			{"LOCKT", codeLockT, locktArgsOf(typeWrite, r.off, r.length, 0, "la"), adaptertest.Expect{}},
			{"LOCK", codeLock, existArgsOf(typeWrite, r.off, r.length, lock, 0), e},
		} {
			if got := member(t, rn, a, 1, f, op.code, op.args, op.e); statusOf(got) != want {
				t.Errorf("%s: %s answered %x, want status %d", r.name, op.name, got, want)
			}
		}
		if r.served && r.length == toEnd {
			if got, want := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeRead, math.MaxUint64-1, 1, 0, "lb"), adaptertest.Expect{}), deniedAs(codeLockT, r.off, toEnd, typeWrite, a.Client, "la"); !bytes.Equal(got, want) {
				t.Errorf("%s: another owner's LOCKT of byte 2^64-2 answered %x, want %x", r.name, got, want)
			}
		}
		if got := member(t, rn, a, 1, f, codeLockU, lockuArgsOf(typeWrite, 0, lock, r.off, r.length), ue); statusOf(got) != want {
			t.Errorf("%s: LOCKU answered %x, want status %d", r.name, got, want)
		}
	}
}

// Over NFSv4.0 a range refusal advances the owner the request numbers, as the
// service's own refusal would: a zero-length LOCKU at the lock owner's seqid
// 1 is NFS4ERR_INVAL through one Refuse, and so is its zero-length LOCK at
// seqid 2, and its LOCK at seqid 3 is served;
// a LOCK past 2^64-1 introducing a lock owner, at the open owner's seqid 4,
// is NFS4ERR_INVAL through one Refuse, and the open owner's next LOCK at
// seqid 5 is served; while a refusal out of sequence is NFS4ERR_BAD_SEQID and
// advances nothing (RFC 21 section 4.2, RFC 7530 section 9.1.7).
func TestAnNFSv40RangeRefusalAdvancesItsOwner(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl := nfs40(t, rn, "c40")
	admin := rn.Mem.Admin()
	open, lock := introduced40(t, rn, cl, f)
	for _, w := range []struct {
		name  string
		seqid uint32
		want  uint32
	}{{"at lo's seqid 1", 1, statusInval}, {"at lo's seqid 9", 9, statusBadSeqid}} {
		if got := member(t, rn, admin, 0, f, codeLockU, lockuArgsOf(typeWrite, w.seqid, lock, 0, 0), refuseDue); !bytes.Equal(got, opHead(codeLockU, w.want)) {
			t.Errorf("a zero-length LOCKU %s answered %x, want status %d alone", w.name, got, w.want)
		}
	}
	if got := member(t, rn, admin, 0, f, codeLock, existArgsOf(typeWrite, 20, 0, lock, 2), refuseDue); !bytes.Equal(got, opHead(codeLock, statusInval)) {
		t.Errorf("a zero-length LOCK at lo's seqid 2 answered %x, want NFS4ERR_INVAL alone", got)
	}
	stateidAs(t, "LOCK at lo's seqid 3", codeLock, member(t, rn, admin, 0, f, codeLock, existArgsOf(typeWrite, 20, 1, lock, 3), lockDue))
	if got := member(t, rn, admin, 0, f, codeLock, newOwnerArgsOf(typeWrite, math.MaxUint64, 2, 4, open, 0, cl, "l2"), refuseDue); !bytes.Equal(got, opHead(codeLock, statusInval)) {
		t.Errorf("a LOCK past 2^64-1 at oo's seqid 4 answered %x, want NFS4ERR_INVAL alone", got)
	}
	stateidAs(t, "LOCK at oo's seqid 5", codeLock, member(t, rn, admin, 0, f, codeLock, newOwnerArgsOf(typeWrite, 40, 1, 5, open, 0, cl, "l2"), lockDue))
}

// LOCK, LOCKT and LOCKU are judged at their own call by a share refused
// after the PUTFH that named its file, which answered NFS4_OK: quiesced
// through the service, each is NFS4ERR_DELAY; with client rules that leave
// the caller out, LOCK and LOCKT are NFS4ERR_ACCESS, while LOCKU, which only
// releases state, is served, as "step 3's refusal and the ceiling's do not
// apply to a call that only releases state" (RFC 20 section 4.10, RFC 17
// section 4.9, RFC 19 section 3.1).
func TestTheLockOperationsAreGatedAtTheirOwnCall(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	alice := adaptertest.OtherUser(t, rn.Mem)
	for i, c := range []struct {
		name     string
		refuse   func(share vfs.ShareID)
		want     uint32
		releases uint32 // what LOCKU, a release, is answered
	}{
		{"quiesced", func(share vfs.ShareID) { rn.Mem.Quiesce(t, share) }, statusDelay, statusDelay},
		{"outside its client rules", func(share vfs.ShareID) {
			rn.Mem.Admit(t, share, memory.Policy{Clients: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
		}, statusAccess, statusOK},
	} {
		share, root := rn.Mem.AddShare(t, strconv.Itoa(i), "/"+strconv.Itoa(i))
		rn.Mem.Grant(t, share, alice.Identity.Evidence.Principal)
		alice.Client, alice.Session = seed(t, rn, alice, c.name, [8]byte{1}, nil), vfs.SessionRef{ID: uint64(i + 1)}
		made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
		if err != nil {
			t.Fatalf("%s: Create: %v", c.name, err)
		}
		f := made.Handle
		ref := opened(t, rn, alice, f)
		lock := quote(lockedAs(t, rn, alice, ref, "la", vfs.ByteRange{Offset: 0, Length: 10}))
		ops := []struct {
			name string
			code uint32
			args []byte
			e    adaptertest.Expect
		}{
			{"LOCK", codeLock, existArgsOf(typeWrite, 20, 1, lock, 0), lockDue},
			{"LOCKT", codeLockT, locktArgsOf(typeWrite, 0, 1, 0, "lb"), adaptertest.Expect{}},
			{"LOCKU", codeLockU, lockuArgsOf(typeWrite, 0, lock, 0, 10), unlockDue},
		}
		cps := make([]*compound, len(ops))
		for i, op := range ops {
			cps[i] = newCompound(t, rn, alice, 1)
			cps[i].want(c.name+": PUTFH before "+op.name, codePutFH, opaque(f), statusOK)
		}
		c.refuse(share)
		for i, op := range ops {
			got := nfsharness.Member(t, rn, cps[i].members, op.code, cps[i].r, op.args, op.e)
			if op.code == codeLockU && c.releases == statusOK {
				next(t, c.name+": LOCKU after PUTFH", lock, stateidAs(t, c.name+": LOCKU after PUTFH", codeLockU, got))
				continue
			}
			want := c.want
			if op.code == codeLockU {
				want = c.releases
			}
			if !bytes.Equal(got, opHead(op.code, want)) {
				t.Errorf("%s: %s after PUTFH answered %x, want status %d alone", c.name, op.name, got, want)
			}
		}
	}
}

// lockRevoked40 checks that an NFSv4.0 request of code, due call and
// presenting a lock state an administrator revoked as args spell it, at the
// lock owner's seqid 1, answers NFS4ERR_ADMIN_REVOKED, freeing the lock
// state, then NFS4ERR_BAD_STATEID (RFC 21 section 5.1), and that the first
// answer advanced the lock owner, which locked again after the revoke: its
// LOCKU of its new lock state at seqid 2 is served (RFC 21 section 4.2, RFC
// 14 sections 2.8 and 5.3).
func lockRevoked40(t *testing.T, code uint32, call vfs.Op, args func(lock []byte) []byte) {
	t.Helper()
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl := nfs40(t, rn, "c40")
	_, lock := introduced40(t, rn, cl, f)
	rn.Mem.Revoke(t, cl)
	_, again := introduced40(t, rn, cl, f) // the owners start again: their sequences ended with the revoke
	revoked := args(lock)
	if got := member(t, rn, rn.Mem.Admin(), 0, f, code, revoked, adaptertest.Expect{Call: call, FreesRevoked: true}); !bytes.Equal(got, opHead(code, statusAdminRevoked)) {
		t.Errorf("the revoked lock state answered %x, want NFS4ERR_ADMIN_REVOKED", got)
	}
	if got := member(t, rn, rn.Mem.Admin(), 0, f, code, revoked, adaptertest.Expect{Call: call}); !bytes.Equal(got, opHead(code, statusBadStateid)) {
		t.Errorf("the freed lock state answered %x, want NFS4ERR_BAD_STATEID", got)
	}
	if got := member(t, rn, rn.Mem.Admin(), 0, f, codeLockU, lockuArgsOf(typeWrite, 2, again, 0, 10), unlockDue); statusOf(got) != statusOK {
		t.Errorf("the lock owner's LOCKU of its new lock state at seqid 2, after NFS4ERR_ADMIN_REVOKED at 1: answered %x, want NFS4_OK", got)
	}
}

// An NFSv4.0 LOCK and LOCKU of lock state an administrator revoked answer
// NFS4ERR_ADMIN_REVOKED once, the adapter freeing it on the client's behalf,
// NFSv4.0 having no FREE_STATEID, then NFS4ERR_BAD_STATEID, the first
// answer advancing the lock owner (RFC 21 sections 4.2 and 5.1).
func TestARevokedLockStateIsAnsweredOnceThenBad(t *testing.T) {
	t.Run("LOCK", func(t *testing.T) {
		lockRevoked40(t, codeLock, vfs.OpLock, func(lock []byte) []byte { return existArgsOf(typeWrite, 20, 1, lock, 1) })
	})
	t.Run("LOCKU", func(t *testing.T) {
		lockRevoked40(t, codeLockU, vfs.OpUnlock, func(lock []byte) []byte { return lockuArgsOf(typeWrite, 1, lock, 0, 10) })
	})
}

// An NFSv4.0 LOCK introducing a lock owner under an open an administrator
// revoked answers NFS4ERR_ADMIN_REVOKED once, the adapter freeing the open as
// the client the lock owner names, then NFS4ERR_BAD_STATEID (RFC 21 section
// 5.1); the first answer advances the open owner, which opened again after
// the revoke, so its CLOSE of its new open at the next seqid is served (RFC
// 21 section 4.2). The same LOCK from another client, naming a lock owner of
// its own, is NFS4ERR_BAD_STATEID and frees nothing, so the holder is still
// told of the revoke (RFC 21 section 5.2 rule 4).
func TestARevokedOpenIntroducingALockOwnerIsAnsweredOnceThenBad(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl, other := nfs40(t, rn, "c40"), nfs40(t, rn, "other")
	admin := rn.Mem.Admin()
	open := quote(opened40(t, rn, cl, "oo", f).State)
	rn.Mem.Revoke(t, cl)
	again := quote(opened40(t, rn, cl, "oo", f).State) // oo's seqids 1 and 2 again: its sequence ended with the revoke
	if got := member(t, rn, admin, 0, f, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, other, "lo"), lockDue); !bytes.Equal(got, opHead(codeLock, statusBadStateid)) {
		t.Errorf("another client's LOCK under the revoked open answered %x, want NFS4ERR_BAD_STATEID", got)
	}
	revoked := newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, cl, "lo")
	if got := member(t, rn, admin, 0, f, codeLock, revoked, adaptertest.Expect{Call: vfs.OpLock, FreesRevoked: true}); !bytes.Equal(got, opHead(codeLock, statusAdminRevoked)) {
		t.Errorf("the holder's LOCK under the revoked open answered %x, want NFS4ERR_ADMIN_REVOKED", got)
	}
	if got := member(t, rn, admin, 0, f, codeLock, revoked, lockDue); !bytes.Equal(got, opHead(codeLock, statusBadStateid)) {
		t.Errorf("the holder's LOCK under the freed open answered %x, want NFS4ERR_BAD_STATEID", got)
	}
	if got := member(t, rn, admin, 0, f, codeClose, closeArgsOf(4, again), closeDue); statusOf(got) != statusOK {
		t.Errorf("oo's CLOSE of its new open at seqid 4, after NFS4ERR_ADMIN_REVOKED at 3: answered %x, want NFS4_OK", got)
	}
}

// LOCK's open_to_lock_owner4 carries "the stateid of the open file" (RFC 8881
// section 18.10.3), so a lock or a delegation stateid there is
// NFS4ERR_BAD_STATEID with no call: "If the stateid type is not valid for the
// context in which the stateid appears, return NFS4ERR_BAD_STATEID" (RFC 8881
// section 8.2.4). Over NFSv4.0 the refusal is exempt from the owner's
// sequence (RFC 7530 section 9.1.7), at the lock owner's next seqid, 1, and
// at the open owner's, 4, so after it the lock owner's LOCK at 1 and the open
// owner's at 4 are served, the first answering the lock stateid at its next
// seqid.
func TestALockIntroducingAnOwnerTakesOnlyAnOpenStateid(t *testing.T) {
	// delegated is a read delegation c holds of a new file, and that file.
	delegated := func(t *testing.T, rn *adaptertest.Runner, c vfs.Call) ([]byte, vfs.Handle) {
		t.Helper()
		g := newFile(t, rn, "g", regularFile)
		r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{H: g, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: vfs.GrantRead,
			Owner: vfs.LockOwner{Client: c.Client, Name: []byte("od")}})
		if err != nil || r.Grant == nil {
			t.Fatalf("an open asking a read delegation answered %+v, %v", r.Grant, err)
		}
		d := vfs.Delegated(r.Grant.ID, g)
		d.State.Seq = 1
		return quote(d.State), g
	}
	type refused struct {
		name  string
		fh    vfs.Handle
		args  []byte
		minor core.Version
	}
	refuse := func(t *testing.T, rn *adaptertest.Runner, c vfs.Call, rs []refused) {
		t.Helper()
		for _, r := range rs {
			if got := member(t, rn, c, r.minor, r.fh, codeLock, r.args, adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLock, statusBadStateid)) {
				t.Errorf("a LOCK introducing an owner under %s answered %x, want NFS4ERR_BAD_STATEID alone", r.name, got)
			}
		}
	}
	t.Run("NFSv4.1", func(t *testing.T) {
		rn := adaptertest.NewRunner(t)
		f := newFile(t, rn, "f", regularFile)
		c := onSession(t, rn, "c41", 1)
		lock := stateidAs(t, "LOCK introducing lo", codeLock, member(t, rn, c, 1, f, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 0, quote(opened(t, rn, c, f).State), 0, 0, "lo"), lockDue))
		deleg, g := delegated(t, rn, c)
		refuse(t, rn, c, []refused{
			{"lo's lock stateid", f, newOwnerArgsOf(typeWrite, 20, 1, 0, lock, 0, 0, "lo"), 1},
			{"a delegation stateid", g, newOwnerArgsOf(typeRead, 0, 1, 0, deleg, 0, 0, "ld"), 1},
		})
	})
	t.Run("NFSv4.0", func(t *testing.T) {
		rn := adaptertest.NewRunner(t)
		f := newFile(t, rn, "f", regularFile)
		cl := nfs40(t, rn, "c40")
		admin := rn.Mem.Admin()
		open, lock := introduced40(t, rn, cl, f)
		holder := admin
		holder.Client = cl
		deleg, g := delegated(t, rn, holder)
		refuse(t, rn, admin, []refused{
			{"lo's lock stateid at lo's seqid", f, newOwnerArgsOf(typeWrite, 20, 1, 1, lock, 1, cl, "lo"), 0},
			{"lo's lock stateid at oo's seqid", f, newOwnerArgsOf(typeWrite, 20, 1, 4, lock, 0, cl, "l2"), 0},
			{"a delegation stateid", g, newOwnerArgsOf(typeRead, 0, 1, 1, deleg, 0, cl, "ld"), 0},
		})
		next(t, "LOCK at lo's seqid 1", lock, stateidAs(t, "LOCK at lo's seqid 1", codeLock, member(t, rn, admin, 0, f, codeLock, existArgsOf(typeWrite, 20, 1, lock, 1), lockDue)))
		stateidAs(t, "LOCK at oo's seqid 4", codeLock, member(t, rn, admin, 0, f, codeLock, newOwnerArgsOf(typeWrite, 40, 1, 4, open, 0, cl, "l2"), lockDue))
	})
}

// Once an NFSv4.0 client's lease ran out, on the service's clock and before a
// sweep ends its state, a LOCKU and a LOCK naming its lock stateid are each
// NFS4ERR_BAD_STATEID, never NFS4ERR_STALE_CLIENTID, while a LOCK naming a new
// lock owner, a LOCKT and a RELEASE_LOCKOWNER, which name the client ID, are
// NFS4ERR_STALE_CLIENTID, the answer that starts the client's recovery (RFC
// 21 sections 5.1, 5.4 and 11.5). A zero-length LOCKT is NFS4ERR_INVAL all
// the same, its range refused before any call.
func TestTheLockOperationsOfAnEndedClient(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl := nfs40(t, rn, "c40")
	open, lock := introduced40(t, rn, cl, f)
	leaseRunOut(t, rn)
	for _, op := range []struct {
		name string
		code uint32
		args []byte
		e    adaptertest.Expect
		want uint32
	}{
		{"LOCKU", codeLockU, lockuArgsOf(typeWrite, 1, lock, 0, 10), unlockDue, statusBadStateid},
		{"LOCK of lo", codeLock, existArgsOf(typeWrite, 20, 1, lock, 1), lockDue, statusBadStateid},
		{"LOCK introducing l2", codeLock, newOwnerArgsOf(typeWrite, 20, 1, 4, open, 0, cl, "l2"), lockDue, statusStaleClient},
		{"LOCKT", codeLockT, locktArgsOf(typeWrite, 0, 1, cl, "lo"), adaptertest.Expect{}, statusStaleClient},
		{"a zero-length LOCKT", codeLockT, locktArgsOf(typeWrite, 0, 0, cl, "lo"), adaptertest.Expect{}, statusInval},
		{"RELEASE_LOCKOWNER", codeReleaseLockOwner, releaseArgsOf(cl, "lo"), adaptertest.Expect{}, statusStaleClient},
	} {
		if got := member(t, rn, rn.Mem.Admin(), 0, f, op.code, op.args, op.e); !bytes.Equal(got, opHead(op.code, op.want)) {
			t.Errorf("%s once the lease ran out answered %x, want status %d alone", op.name, got, op.want)
		}
	}
}

// A LOCK and a LOCKT met while a delegation of their file is recalled are
// NFS4ERR_DELAY and nothing past it, never NFS4ERR_DENIED though a lock
// refuses them both, and the LOCK, a WRITEW_LT the service polls, leaves no
// waiter: once the holder returned its delegation and unlocked, another
// owner's LOCK of the range is served, which a range held for the delayed
// LOCK would refuse (RFC 21 sections 5.3 and 12).
func TestALockMetByARecallIsDelayedAndLeavesNoWaiter(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	ctx := t.Context()
	f := newFile(t, rn, "f", regularFile)
	a, b, c := onSession(t, rn, "a", 1), onSession(t, rn, "b", 2), onSession(t, rn, "c", 3)
	readOpen := func(cl vfs.Call, want vfs.GrantKind) vfs.OpenResult {
		t.Helper()
		r, err := rn.Mem.Open(ctx, cl, vfs.OpenRequest{H: f, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: want,
			Owner: vfs.LockOwner{Client: cl.Client, Name: []byte("oo")}})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return r
	}
	delegated := readOpen(a, vfs.GrantRead)
	if delegated.Grant == nil {
		t.Fatal("a's open was granted no read delegation")
	}
	held, err := rn.Mem.Lock(ctx, a, delegated.Ref, vfs.LockReq{
		Owner:  vfs.LockOwner{Client: a.Client, Name: []byte("la")},
		Ranges: []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: 0, Length: 10}}},
	})
	if err != nil {
		t.Fatalf("a's Lock: %v", err)
	}
	if got := member(t, rn, b, 1, f, codeLock, newOwnerArgsOf(typeWriteW, 0, 10, 0, quote(readOpen(b, vfs.GrantNone).Ref.State), 0, 0, "lb"), lockDue); !bytes.Equal(got, opHead(codeLock, statusDelay)) {
		t.Errorf("a WRITEW_LT while the delegation is recalled answered %x, want NFS4ERR_DELAY alone", got)
	}
	if got := member(t, rn, b, 1, f, codeLockT, locktArgsOf(typeWrite, 0, 10, 0, "lb"), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeLockT, statusDelay)) {
		t.Errorf("a LOCKT while the delegation is recalled answered %x, want NFS4ERR_DELAY alone", got)
	}
	if err := rn.Mem.AckRecall(ctx, a, delegated.Grant.ID, vfs.GrantNone); err != nil {
		t.Fatalf("AckRecall: %v", err)
	}
	if _, err := rn.Mem.Unlock(ctx, a, vfs.OpenRef{Kind: vfs.RefLocked, State: held, Handle: f}, nil, []vfs.ByteRange{{Offset: 0, Length: 10}}, vfs.Seqs{}, nil); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	stateidAs(t, "another owner's LOCK of the freed range", codeLock, member(t, rn, c, 1, f, codeLock, newOwnerArgsOf(typeWrite, 0, 10, 0, quote(readOpen(c, vfs.GrantNone).Ref.State), 0, 0, "lc"), lockDue))
}

// An NFSv4.0 RELEASE_LOCKOWNER of an owner holding a lock is
// NFS4ERR_LOCKS_HELD and changes nothing, its lock stateid still serving a
// LOCKU; once the LOCKU released its lock it is served, and the owner's lock
// stateid is gone, NFS4ERR_BAD_STATEID. Naming a client NFSv4.1 confirmed, it
// and LOCKT are NFS4ERR_STALE_CLIENTID; under NFSv4.1, which must not serve
// it, it is NFS4ERR_NOTSUPP with no call (RFC 7530 section 16.37, RFC 8881
// section 8.8, RFC 21 section 5.2 rule 5).
func TestReleaseLockOwnerWhileItHoldsALock(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl := nfs40(t, rn, "c40")
	admin := rn.Mem.Admin()
	_, lock := introduced40(t, rn, cl, f)
	if got := member(t, rn, admin, 0, f, codeReleaseLockOwner, releaseArgsOf(cl, "lo"), releaseDue); !bytes.Equal(got, opHead(codeReleaseLockOwner, statusLocksHeld)) {
		t.Errorf("RELEASE_LOCKOWNER while lo holds a lock answered %x, want NFS4ERR_LOCKS_HELD", got)
	}
	unlocked := stateidAs(t, "LOCKU at lo's seqid 1", codeLockU, member(t, rn, admin, 0, f, codeLockU, lockuArgsOf(typeWrite, 1, lock, 0, 10), unlockDue))
	if got := member(t, rn, admin, 0, f, codeReleaseLockOwner, releaseArgsOf(cl, "lo"), releaseDue); !bytes.Equal(got, opHead(codeReleaseLockOwner, statusOK)) {
		t.Errorf("RELEASE_LOCKOWNER once lo holds none answered %x, want NFS4_OK", got)
	}
	if got := member(t, rn, admin, 0, f, codeLock, existArgsOf(typeWrite, 0, 1, unlocked, 2), lockDue); !bytes.Equal(got, opHead(codeLock, statusBadStateid)) {
		t.Errorf("LOCK of the released owner's stateid answered %x, want NFS4ERR_BAD_STATEID", got)
	}
	c41 := rn.Mem.Admin()
	c41.Client, c41.Session = seed(t, rn, c41, "c41", boot2Minor1, recBytes(t, 1, 0)), vfs.SessionRef{ID: 1}
	for _, op := range []struct {
		name string
		code uint32
		args []byte
	}{
		{"RELEASE_LOCKOWNER", codeReleaseLockOwner, releaseArgsOf(c41.Client, "lo")},
		{"LOCKT", codeLockT, locktArgsOf(typeWrite, 0, 1, c41.Client, "lo")},
	} {
		if got := member(t, rn, admin, 0, f, op.code, op.args, adaptertest.Expect{}); !bytes.Equal(got, opHead(op.code, statusStaleClient)) {
			t.Errorf("%s over NFSv4.0 naming an NFSv4.1 client answered %x, want NFS4ERR_STALE_CLIENTID", op.name, got)
		}
	}
	if got := member(t, rn, c41, 1, nil, codeReleaseLockOwner, releaseArgsOf(c41.Client, "lo"), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeReleaseLockOwner, statusNotSupp)) {
		t.Errorf("RELEASE_LOCKOWNER over NFSv4.1 answered %x, want NFS4ERR_NOTSUPP", got)
	}
}

// A LOCK reclaim is answered as grace stands: from a client that owes none,
// NFS4ERR_NO_GRACE; after the service restarted, in the grace that began, a
// reclaim under the open the client reclaimed is served, and a LOCK that
// reclaims nothing is NFS4ERR_GRACE (RFC 21 section 5.4).
func TestALockReclaimIsAnsweredByGrace(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f := newFile(t, rn, "f", regularFile)
	cl := nfs40(t, rn, "c40")
	open := quote(opened40(t, rn, cl, "oo", f).State)
	if got := member(t, rn, rn.Mem.Admin(), 0, f, codeLock, reclaiming(newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, cl, "lo")), lockDue); !bytes.Equal(got, opHead(codeLock, statusNoGrace)) {
		t.Errorf("a reclaim from a client owing none answered %x, want NFS4ERR_NO_GRACE", got)
	}
	mem := rn.Mem.Restart(t)
	faults := vfstest.Faults(mem)
	rn = &adaptertest.Runner{Mem: mem, Faults: faults, Rec: vfstest.RecordMutations(faults)}
	cl = nfs40(t, rn, "c40")
	reopened := openedAs(t, "the open's reclaim", member(t, rn, rn.Mem.Admin(), 0, f, codeOpen, openArgsOf(1, accessRead|accessWrite, denyNone, cl, "o2", claims["CLAIM_PREVIOUS"]("")), openDue), flagPOSIX)
	stateidAs(t, "the lock's reclaim", codeLock, member(t, rn, rn.Mem.Admin(), 0, f, codeLock, reclaiming(newOwnerArgsOf(typeWrite, 0, 10, 2, reopened, 0, cl, "lo")), lockDue))
	if got := member(t, rn, rn.Mem.Admin(), 0, f, codeLock, newOwnerArgsOf(typeWrite, 20, 10, 3, reopened, 0, cl, "l2"), lockDue); !bytes.Equal(got, opHead(codeLock, statusGrace)) {
		t.Errorf("a LOCK in grace that reclaims nothing answered %x, want NFS4ERR_GRACE", got)
	}
}

// denied names an NFSv4 holder alone, a lock owner whose locks merge, held
// under an open, its owner within NFS4_OPAQUE_LIMIT, and gives every other
// client ID 0 and an empty owner: an NLM host's lock, under no open, an SMB
// open's, which stacks, and an owner no NFSv4 client could have sent; its
// length is all ones for a lock to the last byte, spelled all ones or by a
// length that reaches it, an SMB zero-length lock's 0, and the held length
// otherwise; its type WRITE_LT for an exclusive lock, READ_LT for a shared one
// (RFC 21 section 5.5, RFC 14 section 2.3).
func TestDeniedNamesOnlyAnNFSv4Holder(t *testing.T) {
	long := bytes.Repeat([]byte{'o'}, wire.MaxClientName+1)
	owner := func(name []byte) stateOwner { return stateOwner{ClientID: 7, Owner: name} }
	for _, c := range []struct {
		name string
		l    vfs.Lock
		want lockDenied
	}{
		{"an NFSv4 owner's shared lock", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: []byte("lo")}, Open: 3, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Offset: 10, Length: 5}}},
			lockDenied{Offset: 10, Length: 5, Type: lockType{Type: typeRead}, Owner: owner([]byte("lo"))}},
		{"an NFSv4 owner's lock of 1,024 bytes' name", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: long[:wire.MaxClientName]}, Open: 3, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Length: 1}, Exclusive: true}},
			lockDenied{Length: 1, Type: lockType{Type: typeWrite}, Owner: owner(long[:wire.MaxClientName])}},
		{"an NLM host's whole-file lock", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: []byte("svid")}, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Length: toEnd}, Exclusive: true}},
			lockDenied{Length: toEnd, Type: lockType{Type: typeWrite}}},
		{"an SMB open's lock to the last byte", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: []byte("smb"), Stack: true}, Open: 3, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Offset: 5, Length: math.MaxUint64 - 4}}},
			lockDenied{Offset: 5, Length: toEnd, Type: lockType{Type: typeRead}}},
		{"an SMB open's zero-length lock", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: []byte("smb"), Stack: true}, Open: 3, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Offset: 100}, Exclusive: true}},
			lockDenied{Offset: 100, Type: lockType{Type: typeWrite}}},
		{"an owner past NFS4_OPAQUE_LIMIT", vfs.Lock{Owner: vfs.LockOwner{Client: 7, Name: long}, Open: 3, Range: vfs.LockRange{ByteRange: vfs.ByteRange{Offset: 1, Length: math.MaxUint64 - 1}}},
			lockDenied{Offset: 1, Length: math.MaxUint64 - 1, Type: lockType{Type: typeRead}}},
	} {
		if got := denied(c.l); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: denied %+v, want %+v", c.name, got, c.want)
		}
	}
}

// LOCK, LOCKT and LOCKU have a row at every minor version, needing the
// current filehandle, and RELEASE_LOCKOWNER one needing none, refusing from
// NFSv4.1 in its handler; none is cacheable, LOCK's and LOCKU's duplicate
// being answered from the owner's last reply, never from E3's cache beside
// it; LOCKU alone releases state while draining, LOCK, carrying an open or a
// lock stateid alone, never a flush (RFC 21 sections 4.2 and 11.5, RFC 7530
// section 9.1.7).
func TestTheLockRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code  uint32
		name  string
		needs core.Needs
		role  core.Role
	}{
		{codeLock, "LOCK", core.NeedsFH, core.RoleNone},
		{codeLockT, "LOCKT", core.NeedsFH, core.RoleNone},
		{codeLockU, "LOCKU", core.NeedsFH, core.RoleRelease},
		{codeReleaseLockOwner, "RELEASE_LOCKOWNER", core.NeedsNothing, core.RoleNone},
	} {
		op := members.Ops[c.code]
		if op == nil || op.Name != c.name {
			t.Errorf("code %d's row is %+v, want %s", c.code, op, c.name)
			continue
		}
		if want := (core.Range{First: 0, Last: 2}); op.Versions != want || op.Needs != c.needs || op.Role != c.role || op.Cacheable {
			t.Errorf("%s serves %+v, needs %#x, role %d, cacheable %v; want %+v, %#x, %d, false", c.name, op.Versions, op.Needs, op.Role, op.Cacheable, want, c.needs, c.role)
		}
	}
}

// The captured LOCK, LOCKU and RELEASE_LOCKOWNER decode to the arguments
// written here by hand from RFC 7530 sections 16.10.2, 16.12.2 and 16.37.2,
// and LOCK's and LOCKU's results encode byte for byte.
func TestTheLockCodecsReadCaptures(t *testing.T) {
	// The results in the replies: past the accepted RPC reply and COMPOUND4res'
	// head with an empty tag, and the result's own code and status; LOCK's and
	// LOCKU's also past PUTFH's result, its code and status alone.
	resultsAt := wire.AcceptedLen + wire.CompoundStatusLen(0)
	lockResult, releaseResult := resultsAt+wire.ResultHeadLen+wire.ResultHeadLen, resultsAt+wire.ResultHeadLen
	other := func(last byte) [len(stateid4{}.Other)]byte {
		return [len(stateid4{}.Other)]byte{0xe1, 0xff, 0x06, 0x6b, 0x3f, 0xe7, 0x07, 0x01, last}
	}
	owner := stateOwner{ClientID: 0xe1ff066b3fe70701, Owner: append([]byte("lock id:"), 0, 0, 0, 0x5a, 0, 0, 0, 0, 0, 0, 0, 2)}
	for _, c := range []struct {
		capture string
		code    uint32
		at      int // the arguments in the call, which end it
		args    any // what they decode to, a pointer
		result  int // the result in the reply past its head, which ends it
		res     interface {
			EncodeWire(uint32, *resources.Buf) error
		}
	}{
		{"knfsd-nfs4-nfs40-lock", codeLock, captureLockArgs, &lockArgs{Type: lockType{Type: typeWriteW}, Length: toEnd, Locker: locker{New: 1, Open: openToLockOwner{
			OpenSeqid: 4, OpenStateid: stateid4{Seqid: 1, Other: other(2)}, LockOwner: owner,
		}}}, lockResult, &lockRes{Ok: &stateid4{Seqid: 1, Other: other(3)}}},
		{"knfsd-nfs4-nfs40-locku", codeLockU, captureLockArgs, &lockuArgs{Type: lockType{Type: typeWrite}, Seqid: 1, Stateid: stateid4{Seqid: 1, Other: other(3)}, Length: toEnd},
			lockResult, &stateidRes{Ok: &stateid4{Seqid: 2, Other: other(3)}}},
		{"knfsd-nfs4-nfs40-releaselockowner", codeReleaseLockOwner, captureReleaseArgs, &releaseLockOwnerArgs{Owner: owner}, releaseResult, &void{}},
	} {
		call, reply := golden(t, c.capture+"-call"), golden(t, c.capture+"-reply")
		if op := binary.BigEndian.Uint32(call[c.at-wire.XDRUnit:]); op != c.code {
			t.Fatalf("%s: the code before the arguments reads %d, want %d", c.capture, op, c.code)
		}
		got := reflect.New(reflect.TypeOf(c.args).Elem()).Interface().(interface {
			DecodeWire([]byte, uint32) (int, error)
		})
		if n, err := got.DecodeWire(call[c.at:], 0); err != nil || n != len(call)-c.at || !reflect.DeepEqual(got, c.args) {
			t.Errorf("%s: read %d bytes of %d, %v: %+v, want %+v", c.capture, n, len(call)-c.at, err, got, c.args)
		}
		if head := reply[c.result-wire.ResultHeadLen : c.result]; !bytes.Equal(head, opHead(c.code, statusOK)) {
			t.Fatalf("%s: the result's head reads %x, want code %d and NFS4_OK", c.capture, head, c.code)
		}
		var out resources.Buf
		if err := c.res.EncodeWire(0, &out); err != nil || !bytes.Equal(out.B, reply[c.result:]) {
			t.Errorf("%s: the result encodes as %x, %v; the capture %x", c.capture, out.B, err, reply[c.result:])
		}
	}
}

// A lock type past WRITEW_LT, and a new_lock_owner other than 0 or 1, fail
// decoding, NFS4ERR_BADXDR, as an enum and a bool outside their values do;
// so does a lock owner past NFS4_OPAQUE_LIMIT (RFC 7530 section 16.10.2).
func TestALockOutsideItsTypesFailsDecoding(t *testing.T) {
	open := stateid(1, 0xa5)
	for _, c := range []struct {
		name string
		b    []byte
		args interface {
			DecodeWire([]byte, uint32) (int, error)
		}
	}{
		{"LOCK of type 0", newOwnerArgsOf(0, 0, 1, 1, open, 0, 1, "lo"), &lockArgs{}},
		{"LOCK of type 5", newOwnerArgsOf(5, 0, 1, 1, open, 0, 1, "lo"), &lockArgs{}},
		{"LOCK whose new_lock_owner is 2", with(existArgsOf(typeWrite, 0, 1, open, 0), newOwnerAt, 2), &lockArgs{}},
		{"LOCK whose reclaim is 2", with(newOwnerArgsOf(typeWrite, 0, 1, 1, open, 0, 1, "lo"), reclaimAt, 2), &lockArgs{}},
		{"LOCKT of type 5", locktArgsOf(5, 0, 1, 1, "lo"), &locktArgs{}},
		{"LOCKT of an owner of 1,025 bytes", locktArgsOf(typeWrite, 0, 1, 1, string(bytes.Repeat([]byte{'o'}, wire.MaxClientName+1))), &locktArgs{}},
		{"LOCKU of type 5", lockuArgsOf(5, 1, open, 0, 1), &lockuArgs{}},
	} {
		if _, err := c.args.DecodeWire(c.b, 0); err == nil {
			t.Errorf("%s decoded to %+v, want a failure", c.name, c.args)
		}
	}
}

// sessionClient is the session's client of an NFSv4.1 or NFSv4.2 line of
// testdata/locks.golden.
const sessionClient vfs.ClientID = 0x41

// lockLine is one line of testdata/locks.golden: a LOCK's wire fields, and
// the LockReq it is translated to, or inval or badxdr.
type lockLine struct {
	text          string
	minor         core.Version
	typ, reclaim  uint32
	off, length   uint64
	newOwner      bool
	openSeqid     uint32
	lockSeqid     uint32
	clientID      uint64
	owner         []byte
	inval, badXDR bool
	want          vfs.LockReq
}

// args is l's LOCK4args by hand, its open or lock stateid one no service
// holds.
func (l lockLine) args() []byte {
	b := existArgsOf(l.typ, l.off, l.length, aLock, l.lockSeqid)
	if l.newOwner {
		b = newOwnerArgsOf(l.typ, l.off, l.length, l.openSeqid, anOpen, l.lockSeqid, vfs.ClientID(l.clientID), string(l.owner))
	}
	return with(b, reclaimAt, l.reclaim)
}

// lockLines reads testdata/locks.golden.
func lockLines(t testing.TB) []lockLine {
	t.Helper()
	data, err := os.ReadFile("testdata/locks.golden")
	if err != nil {
		t.Fatal(err)
	}
	num := func(s string, base, bits int) uint64 {
		n, err := strconv.ParseUint(s, base, bits)
		if err != nil {
			t.Fatalf("locks.golden: %q: %v", s, err)
		}
		return n
	}
	bytesOf := func(s string) []byte {
		if s == "-" {
			return []byte{}
		}
		if b, n, ok := strings.Cut(s, "*"); ok {
			return bytes.Repeat([]byte{byte(num(b, 16, 8))}, int(num(n, 10, 16)))
		}
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatalf("locks.golden: %q: %v", s, err)
		}
		return b
	}
	var lines []lockLine
	for line := range strings.SplitSeq(string(data), "\n") {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 7 && len(f) != 12 || len(f) == 7 && f[6] != "inval" && f[6] != "badxdr" {
			t.Fatalf("locks.golden: %q is neither a translation, inval nor badxdr", line)
		}
		l := lockLine{text: line, minor: core.Version(num(f[0], 10, 8)), typ: uint32(num(f[1], 10, 32)), reclaim: uint32(num(f[2], 10, 32)),
			off: num(f[3], 16, 64), length: num(f[4], 16, 64), inval: f[6] == "inval", badXDR: f[6] == "badxdr"}
		locker := strings.Split(f[5], "/")
		switch {
		case locker[0] == "new" && len(locker) == 5:
			l.newOwner, l.openSeqid, l.lockSeqid = true, uint32(num(locker[1], 16, 32)), uint32(num(locker[2], 16, 32))
			l.clientID, l.owner = num(locker[3], 16, 64), bytesOf(locker[4])
		case locker[0] == "exist" && len(locker) == 2:
			l.lockSeqid = uint32(num(locker[1], 16, 32))
		default:
			t.Fatalf("locks.golden: %q names no locker", f[5])
		}
		if len(f) == 12 {
			off, length, _ := strings.Cut(f[9], "+")
			l.want = vfs.LockReq{
				Ranges:  []vfs.LockRange{{ByteRange: vfs.ByteRange{Offset: num(off, 16, 64), Length: num(length, 16, 64)}, Exclusive: f[6] == "exclusive"}},
				Reclaim: f[8] == "1",
			}
			if f[7] == "poll" {
				l.want.Wait = vfs.WaitPoll
			}
			if cl, name, ok := strings.Cut(f[10], "/"); ok {
				l.want.Owner = vfs.LockOwner{Client: vfs.ClientID(num(cl, 16, 64)), Name: bytesOf(name)}
			} else {
				l.want.StateOwner = f[10] == "state"
			}
			if owner, newOwner, ok := strings.Cut(f[11], "/"); ok {
				o := uint32(num(owner, 16, 32))
				l.want.Seqs = vfs.Seqs{Owner: &o, NewOwner: uint32(num(newOwner, 16, 32))}
			} else if f[11] != "-" {
				o := uint32(num(f[11], 16, 32))
				l.want.Seqs = vfs.Seqs{Owner: &o}
			}
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		t.Fatal("locks.golden holds no line")
	}
	return lines
}

// translated decodes b as LOCK4args at minor version v, resolves the call's
// client as LOCK's Resolve does, the session's being sessionClient from
// NFSv4.1, and answers the LockReq it is translated to; decoded is false for
// bytes that do not decode.
func translated(b []byte, v core.Version) (a lockArgs, req vfs.LockReq, decoded bool, err error) {
	if _, err := a.DecodeWire(b, uint32(v)); err != nil {
		return a, req, false, err
	}
	r := &core.Request{Version: v}
	if v >= 1 {
		r.Call.Client = sessionClient
	}
	if err := lockResolve(r, &a); err != nil {
		return a, req, true, err
	}
	req, err = lockReq(v, r.Call.Client, &a)
	return a, req, true, err
}

// spelledBack is the lock type, reclaim, offset, length and lock owner bytes
// req spells back to, through an inverse written here apart from the code
// under test: READ_LT or WRITE_LT, READW_LT or WRITEW_LT where it polls.
func spelledBack(req vfs.LockReq) (typ uint32, reclaim bool, off, length uint64, owner []byte) {
	r := req.Ranges[0]
	typ = typeRead
	if r.Exclusive {
		typ = typeWrite
	}
	if req.Wait == vfs.WaitPoll {
		typ += typeReadW - typeRead
	}
	return typ, req.Reclaim, r.Offset, r.Length, req.Owner.Name
}

// Each LOCK of the golden file translates as it gives: one range, exclusive
// for a write lock, a poll for a type that waits, reclaim kept; a new lock
// owner its owner bytes under the call's client, the clientid over NFSv4.0
// and the session's from NFSv4.1, numbered over NFSv4.0 by the open owner's
// seqid beside its own first; an existing one marked for the lock state's
// owner, numbered by its own seqid; NFS4ERR_INVAL for a range RFC 8881
// section 18.10.3 refuses, a type or a bool outside its values, and an owner
// past NFS4_OPAQUE_LIMIT, failing decoding; and each accepted LOCK spells
// back to the same type, range and owner (RFC 21 sections 4.2, 5.5 and 11.6).
func TestEachLockTranslatesAsTheGoldenFile(t *testing.T) {
	for _, l := range lockLines(t) {
		_, req, decoded, err := translated(l.args(), l.minor)
		switch {
		case l.badXDR:
			if decoded {
				t.Errorf("%s: decoded, want a failure", l.text)
			}
		case l.inval:
			if !decoded || err != errLockRange {
				t.Errorf("%s: translated to %+v, %v; want errLockRange", l.text, req, err)
			}
		case !decoded || err != nil || !reflect.DeepEqual(req, l.want):
			t.Errorf("%s: translated to %+v, %v; want %+v", l.text, req, err, l.want)
		default:
			typ, reclaim, off, length, owner := spelledBack(req)
			if typ != l.typ || reclaim != (l.reclaim == 1) || off != l.off || length != l.length || l.newOwner && !bytes.Equal(owner, l.owner) {
				t.Errorf("%s: spells back as type %d, reclaim %v, %#x+%#x, owner %x", l.text, typ, reclaim, off, length, owner)
			}
		}
	}
}

// Over NFSv4.0 a LOCK introducing a lock owner, the owner's next LOCK, one
// the service refuses NFS4ERR_DENIED, and its LOCKU, each sent twice at one
// seqid, are answered twice alike, the second from the owners' table with no
// call, a success leaving the lock stateid current on the file as the first
// did; the denied LOCK advanced its owner, whose LOCKU at the next seqid is
// served (RFC 7530 sections 9.1.7 and 9.1.9, RFC 21 section 4.2).
func TestTheLockOperationsSentTwiceAreAnsweredTwiceAlike(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	k := newKeeping(t, rn, resources.NewBudget("connection", keptBytes), keptBytes)
	f := newFile(t, rn, "f", regularFile)
	a := onSession(t, rn, "a", 1)
	lockedAs(t, rn, a, opened(t, rn, a, f), "la", vfs.ByteRange{Offset: 100, Length: 10})
	cl := nfs40(t, rn, "c40")
	open := quote(opened40(t, rn, cl, "oo", f).State)
	twice := func(name string, code uint32, args []byte, e adaptertest.Expect) []byte {
		t.Helper()
		first := k.do(rn.Mem.Admin(), 0, f, code, args, e)
		again, st := k.send(rn.Mem.Admin(), 0, f, code, args, adaptertest.Expect{})
		if !bytes.Equal(again, first) {
			t.Errorf("%s retransmitted answered %x, want %x as the first", name, again, first)
		}
		if statusOf(first) == statusOK {
			if cur := st.Cur; !bytes.Equal(cur.FH, f) || !cur.HasStateid || !bytes.Equal(quoteCur(cur.Stateid), first[wire.ResultHeadLen:]) {
				t.Errorf("%s retransmitted left %+v current, want %v with the stateid answered", name, cur, f)
			}
		}
		return first
	}
	lock := stateidAs(t, "LOCK introducing lo", codeLock, twice("LOCK introducing lo", codeLock, newOwnerArgsOf(typeWrite, 0, 10, 3, open, 0, cl, "lo"), lockDue))
	again := stateidAs(t, "LOCK at lo's seqid 1", codeLock, twice("LOCK at lo's seqid 1", codeLock, existArgsOf(typeWrite, 20, 10, lock, 1), lockDue))
	if got, want := twice("LOCK over a's lock at lo's seqid 2", codeLock, existArgsOf(typeWrite, 100, 1, again, 2), lockDue), deniedAs(codeLock, 100, 10, typeWrite, a.Client, "la"); !bytes.Equal(got, want) {
		t.Errorf("LOCK over a's lock answered %x, want %x", got, want)
	}
	stateidAs(t, "LOCKU at lo's seqid 3", codeLockU, twice("LOCKU at lo's seqid 3", codeLockU, lockuArgsOf(typeWrite, 3, again, 0, 10), unlockDue))
}
