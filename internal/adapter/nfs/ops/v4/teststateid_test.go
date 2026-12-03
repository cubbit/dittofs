package v4

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The codes of FREE_STATEID and TEST_STATEID, from RFC 8881 section 18.
const (
	codeFreeStateid = 45
	codeTestStateid = 55
)

// freeDue is a FREE_STATEID due its one FreeState; a TEST_STATEID is due
// none, TestState changing nothing.
var freeDue = adaptertest.Expect{Call: vfs.OpFreeState}

// testStateidArgsOf is TEST_STATEID4args by hand: the count of stateids, then
// each.
func testStateidArgsOf(stateids ...[]byte) []byte {
	b := words(uint32(len(stateids)))
	for _, s := range stateids {
		b = append(b, s...)
	}
	return b
}

// statusesOf is TEST_STATEID's success by hand: NFS4_OK, then the count of
// statuses and each.
func statusesOf(statuses ...uint32) []byte {
	return append(opHead(codeTestStateid, statusOK), words(append([]uint32{uint32(len(statuses))}, statuses...)...)...)
}

// tested runs a TEST_STATEID of stateids over NFSv4.1 as c, with no current
// filehandle and no current stateid, and answers its result.
func tested(t *testing.T, rn *adaptertest.Runner, c vfs.Call, stateids ...[]byte) []byte {
	t.Helper()
	return member(t, rn, c, 1, nil, codeTestStateid, testStateidArgsOf(stateids...), adaptertest.Expect{})
}

// freed runs a FREE_STATEID of stateid over NFSv4.1 as c, with no current
// filehandle, and answers its result.
func freed(t *testing.T, rn *adaptertest.Runner, c vfs.Call, stateid []byte) []byte {
	t.Helper()
	return member(t, rn, c, 1, nil, codeFreeStateid, stateid, freeDue)
}

// openedAs41 opens h for read and write through the service, for c's owner
// of opens owner, and answers the open's reference.
func openedAs41(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle, owner string) vfs.OpenRef {
	t.Helper()
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{
		H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte(owner)},
	})
	if err != nil {
		t.Fatalf("Open as %s: %v", owner, err)
	}
	return r.Ref
}

// readGranted opens h for reading through the service, for c's owner of
// opens "od", asking a read delegation, and answers the delegation's
// reference at its seqid, 1.
func readGranted(t *testing.T, rn *adaptertest.Runner, c vfs.Call, h vfs.Handle) vfs.StateRef {
	t.Helper()
	r, err := rn.Mem.Open(t.Context(), c, vfs.OpenRequest{
		H: h, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: vfs.GrantRead,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("od")},
	})
	if err != nil || r.Grant == nil {
		t.Fatalf("an open asking a read delegation answered %+v, %v", r.Grant, err)
	}
	ref := vfs.Delegated(r.Grant.ID, h).State
	ref.Seq = 1
	return ref
}

// emptied takes a lock of r through ref, for c's lock owner name, then
// releases it, through the service, and answers the lock state, which holds
// no lock and is at its seqid 2.
func emptied(t *testing.T, rn *adaptertest.Runner, c vfs.Call, ref vfs.OpenRef, name string, r vfs.ByteRange) vfs.StateRef {
	t.Helper()
	ls := lockedAs(t, rn, c, ref, name, r)
	seq, err := rn.Mem.Unlock(t.Context(), c, vfs.OpenRef{Kind: vfs.RefLocked, State: ls, Handle: ref.Handle}, nil, []vfs.ByteRange{r}, vfs.Seqs{}, nil)
	if err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	ls.Seq = seq
	return ls
}

// at is ref at seqid seq.
func at(ref vfs.StateRef, seq uint32) vfs.StateRef {
	ref.Seq = seq
	return ref
}

// TEST_STATEID and FREE_STATEID each have a row serving NFSv4.1 and NFSv4.2
// alone, so NFSv4.0, which does not define them, meets NFS4ERR_OP_ILLEGAL at
// the row's versions; each needs the session SEQUENCE opened and no
// filehandle, which neither reads; FREE_STATEID releases state while
// draining and TEST_STATEID is refused; and neither is cacheable (RFC 8881
// sections 18.38 and 18.48, RFC 21 section 11.5).
func TestTheStateidRowsColumns(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	for _, c := range []struct {
		code uint32
		name string
		role core.Role
	}{
		{codeTestStateid, "TEST_STATEID", core.RoleNone},
		{codeFreeStateid, "FREE_STATEID", core.RoleRelease},
	} {
		op := members.Ops[c.code]
		if op == nil || op.Name != c.name {
			t.Errorf("code %d's row is %+v, want %s", c.code, op, c.name)
			continue
		}
		if want := (core.Range{First: 1, Last: 2}); op.Versions != want || op.Needs != core.NeedsSession || op.Role != c.role || op.Cacheable {
			t.Errorf("%s serves %+v, needs %#x, role %d, cacheable %v; want %+v, the session alone, %d, false", c.name, op.Versions, op.Needs, op.Role, op.Cacheable, want, c.role)
		}
	}
}

// TEST_STATEID's stateids and statuses are each held to maxTestStateids by
// their xdr tag's max=, which a tag cannot spell as the constant, and that
// many stateids fit a record.
func TestTheTestStateidTagsAreItsMaximum(t *testing.T) {
	want := fmt.Sprintf("max=%d", maxTestStateids)
	for _, c := range []struct {
		typ   reflect.Type
		field string
	}{
		{reflect.TypeFor[testStateidArgs](), "Stateids"},
		{reflect.TypeFor[testStateidResOk](), "Codes"},
	} {
		f, ok := c.typ.FieldByName(c.field)
		if !ok || !slices.Contains(strings.Split(f.Tag.Get("xdr"), ","), want) {
			t.Errorf("%s.%s tag = %q, want %s", c.typ.Name(), c.field, f.Tag.Get("xdr"), want)
		}
	}
	if n := maxTestStateids * (wire.XDRUnit + len(stateid4{}.Other)); n > wire.MaxRecord {
		t.Errorf("%d stateids take %d bytes, past the record's %d", maxTestStateids, n, wire.MaxRecord)
	}
}

// TEST_STATEID's reply is bounded by the stateids it carries, a count and
// one status each, so under the reply budget a session left, far below the
// most a record of stateids could ask, a TEST_STATEID of three is run and
// debited what it may write (RFC 20 section 4.3).
func TestATestStateidIsBoundedByItsStateids(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members
	inv, _, err := members.Ops[codeTestStateid].Decode(testStateidArgsOf(anOpen, aLock, anonymous), 1)
	if err != nil {
		t.Fatal(err)
	}
	const budget = 64
	st := &protocol.State{MaxReply: budget, Budgeted: true}
	want := wire.XDRUnit + 3*wire.XDRUnit
	if n, err := inv.Bound(&core.Request{Version: 1, State: st}, wire.MaxRecord); err != nil || n != want {
		t.Fatalf("TEST_STATEID of three stateids under a budget of %d is bound %d, %v; want %d", budget, n, err, want)
	}
	if st.MaxReply != budget-wire.ResultHeadLen-want {
		t.Errorf("the budget left is %d, want %d less its result head and %d", st.MaxReply, budget, want)
	}
}

// One NFSv4.1 TEST_STATEID with no PUTFH before it answers each stateid its
// own status, in order: an open's at its seqid and at seqid 0, a lock
// state's and a delegation's NFS4_OK; the open's older seqid
// NFS4ERR_OLD_STATEID and its newer one NFS4ERR_BAD_STATEID; a revoked open's
// NFS4ERR_ADMIN_REVOKED; one never issued NFS4ERR_BAD_STATEID, under the
// shard's grace instance and under a previous one alike, no association with
// a previous instance considered; and the special stateids among them, the
// current stateid too though one is set, NFS4ERR_BAD_STATEID. It changes
// nothing: asked again with another file's
// handle current it answers the same, and the revoked open is still there for
// FREE_STATEID to free (RFC 8881 sections 8.2.3 and 18.48.3, RFC 21 section
// 5.2).
func TestATestStateidAnswersEachStateidItsOwnStatus(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f, g, d := newFile(t, rn, "f", regularFile), newFile(t, rn, "g", regularFile), newFile(t, rn, "d", regularFile)
	c := onSession(t, rn, "c41", 1)
	gone := opened(t, rn, c, f).State
	rn.Mem.Revoke(t, c.Client)
	opened(t, rn, c, g)
	live := opened(t, rn, c, g) // the owner's open of g again: its seqid 2
	lock := lockedAs(t, rn, c, live, "lo", vfs.ByteRange{Offset: 0, Length: 1})
	deleg := readGranted(t, rn, c, d)
	never := live.State
	never.Token ^= 1
	stale := never
	stale.Instance ^= 1
	stateids := [][]byte{
		quote(live.State), anonymous, quote(at(live.State, 0)), bypass, quote(lock), currentQuoted,
		quote(deleg), invalidQuoted, quote(at(live.State, 1)), quote(at(live.State, 3)), quote(gone),
		quote(never), quote(stale),
	}
	want := statusesOf(
		statusOK, statusBadStateid, statusOK, statusBadStateid, statusOK, statusBadStateid,
		statusOK, statusBadStateid, statusOldStateid, statusBadStateid, statusAdminRevoked,
		statusBadStateid, statusBadStateid,
	)
	cp := newCompound(t, rn, c, 1)
	setCurrent(t, cp.r, live.State)
	if got := cp.do(codeTestStateid, testStateidArgsOf(stateids...)); !bytes.Equal(got, want) {
		t.Errorf("TEST_STATEID with no current filehandle answered %x, want %x", got, want)
	}
	if got := member(t, rn, c, 2, f, codeTestStateid, testStateidArgsOf(stateids...), adaptertest.Expect{}); !bytes.Equal(got, want) {
		t.Errorf("NFSv4.2 TEST_STATEID again on another file answered %x, want %x", got, want)
	}
	if got := freed(t, rn, c, quote(gone)); !bytes.Equal(got, opHead(codeFreeStateid, statusOK)) {
		t.Errorf("FREE_STATEID of the revoked open after TEST_STATEID answered %x, want NFS4_OK", got)
	}
}

// A TEST_STATEID of no stateid answers NFS4_OK and no status, calling
// nothing (RFC 8881 section 18.48).
func TestATestStateidOfNoStateid(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	c := onSession(t, rn, "c41", 1)
	if got := tested(t, rn, c); !bytes.Equal(got, statusesOf()) {
		t.Errorf("TEST_STATEID of no stateid answered %x, want %x", got, statusesOf())
	}
}

// Each answer TestState gives whose status RFC 8881 section 18.48.3 lists is
// that stateid's status, as RFC 21 section 11.5's row answers it on
// TEST_STATEID, a stale one and one whose client is gone
// NFS4ERR_BAD_STATEID, for each stateid its one call carried, and a special
// stateid between them NFS4ERR_BAD_STATEID, the operation NFS4_OK. An answer
// whose status the section does not list, ErrDelay or LocksHeld, is the
// operation's status and nothing past it, under NFSv4.1 and NFSv4.2 (RFC
// 8881 sections 15.2 and 18.48.3, RFC 21 section 5.4).
func TestEachAnswerOfTestStateIsAStateidsStatus(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		err  error
		want uint32
	}{
		{"StaleState", &vfs.StateError{Kind: vfs.StateStaleState}, statusBadStateid},
		{"OldState", &vfs.StateError{Kind: vfs.StateOldState}, statusOldStateid},
		{"BadState", &vfs.StateError{Kind: vfs.StateBadState}, statusBadStateid},
		{"NotYours", &vfs.StateError{Kind: vfs.StateNotYours}, statusBadStateid},
		{"NotYours(sessioned)", &vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}, statusBadStateid},
		{"Revoked(admin)", &vfs.StateError{Kind: vfs.StateRevoked, Admin: true}, statusAdminRevoked},
		{"Revoked", &vfs.StateError{Kind: vfs.StateRevoked}, wire.NFS4ErrDelegRevoked},
		{"ErrStale", vfs.ErrStale, statusBadStateid},
		{"StaleClient", &vfs.StateError{Kind: vfs.StateStaleClient}, statusBadStateid},
	} {
		for minor := core.Version(1); minor <= lastMinor; minor++ {
			rn.Faults.Fail(vfs.OpTestState, c.err)
			want := statusesOf(c.want, statusBadStateid, c.want)
			if got := member(t, rn, rn.Mem.Admin(), minor, nil, codeTestStateid, testStateidArgsOf(aLock, anonymous, anOpen), adaptertest.Expect{}); !bytes.Equal(got, want) {
				t.Errorf("minor %d: TEST_STATEID meeting %s answered %x, want %x", minor, c.name, got, want)
			}
		}
	}
	for _, c := range []struct {
		name string
		err  error
		want uint32
	}{
		{"ErrDelay", vfs.ErrDelay, statusDelay},
		{"LocksHeld", &vfs.StateError{Kind: vfs.StateLocksHeld}, statusLocksHeld},
	} {
		for minor := core.Version(1); minor <= lastMinor; minor++ {
			rn.Faults.Fail(vfs.OpTestState, c.err)
			if got := member(t, rn, rn.Mem.Admin(), minor, nil, codeTestStateid, testStateidArgsOf(aLock, anonymous), adaptertest.Expect{}); !bytes.Equal(got, opHead(codeTestStateid, c.want)) {
				t.Errorf("minor %d: TEST_STATEID meeting %s answered %x, want status %d alone", minor, c.name, got, c.want)
			}
		}
	}
}

// FREE_STATEID of a lock state holding no locks frees it alone: its
// TEST_STATEID is then NFS4ERR_BAD_STATEID, while its owner's lock state on
// the same file through another open, holding none either, and on another
// file are still NFS4_OK. A lock state holding a lock, a live open and a
// held delegation are each NFS4ERR_LOCKS_HELD, a lock state quoted at an
// older seqid NFS4ERR_OLD_STATEID and a stateid never issued
// NFS4ERR_BAD_STATEID, each freeing nothing. The current stateid stands for
// the one the LOCKU before it returned, at seqid zero, so its lock state, its
// lock released, is freed though another call advanced it since (RFC 8881
// sections 8.2.2, 8.2.3 and 18.38, RFC 21 section 5.2, Appendix D).
func TestAFreeStateidFreesALockStateHoldingNoLocksAlone(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f, g, d := newFile(t, rn, "f", regularFile), newFile(t, rn, "g", regularFile), newFile(t, rn, "d", regularFile)
	c := onSession(t, rn, "c41", 1)
	openF := opened(t, rn, c, f)
	spent := emptied(t, rn, c, openF, "lo", vfs.ByteRange{Offset: 0, Length: 10})
	sibling := emptied(t, rn, c, openedAs41(t, rn, c, f, "o2"), "lo", vfs.ByteRange{Offset: 20, Length: 10})
	openG := opened(t, rn, c, g)
	elsewhere := lockedAs(t, rn, c, openG, "lo", vfs.ByteRange{Offset: 0, Length: 10})
	deleg := readGranted(t, rn, c, d)
	never := spent
	never.Token ^= 1
	for _, w := range []struct {
		name string
		s    vfs.StateRef
		want uint32
	}{
		{"a lock state holding a lock", elsewhere, statusLocksHeld},
		{"a live open", openF.State, statusLocksHeld},
		{"a held delegation", deleg, statusLocksHeld},
		{"a lock state at an older seqid", at(sibling, 1), statusOldStateid},
		{"a stateid never issued", never, statusBadStateid},
		{"a lock state holding no locks", spent, statusOK},
	} {
		if got := freed(t, rn, c, quote(w.s)); !bytes.Equal(got, opHead(codeFreeStateid, w.want)) {
			t.Errorf("FREE_STATEID of %s answered %x, want status %d alone", w.name, got, w.want)
		}
	}
	want := statusesOf(statusBadStateid, statusOK, statusOK, statusOK, statusOK, statusOK)
	if got := tested(t, rn, c, quote(spent), quote(sibling), quote(elsewhere), quote(openF.State), quote(openG.State), quote(deleg)); !bytes.Equal(got, want) {
		t.Errorf("TEST_STATEID of the freed lock state, its siblings, the opens and the delegation answered %x, want %x", got, want)
	}

	cp := newCompound(t, rn, c, 1)
	cp.state().Cur.FH = g
	run := func(code uint32, args []byte, e adaptertest.Expect) []byte {
		return nfsharness.Member(t, rn, cp.members, code, cp.r, args, e)
	}
	stateidAs(t, "LOCKU of the lock on g", codeLockU, run(codeLockU, lockuArgsOf(typeWrite, 0, quote(elsewhere), 0, 10), unlockDue))
	// The client's next compound advances the lock state past the seqid the
	// current stateid carries, which FREE_STATEID reads as zero, the latest.
	if _, err := rn.Mem.Unlock(t.Context(), c, vfs.OpenRef{Kind: vfs.RefLocked, State: at(elsewhere, 0), Handle: g}, nil, []vfs.ByteRange{{Offset: 0, Length: 10}}, vfs.Seqs{}, nil); err != nil {
		t.Fatalf("Unlock again: %v", err)
	}
	if got := run(codeFreeStateid, currentQuoted, freeDue); !bytes.Equal(got, opHead(codeFreeStateid, statusOK)) {
		t.Errorf("FREE_STATEID of the current stateid after LOCKU answered %x, want NFS4_OK", got)
	}
	want = statusesOf(statusBadStateid, statusOK)
	if got := tested(t, rn, c, quote(elsewhere), quote(sibling)); !bytes.Equal(got, want) {
		t.Errorf("TEST_STATEID of the lock state freed as current and of its sibling answered %x, want %x", got, want)
	}
}

// FREE_STATEID of the anonymous, the bypass and the invalid stateid, and of
// the current stateid where none is set, is NFS4ERR_BAD_STATEID with no
// call: none names state to free (RFC 8881 sections 8.2.3 and 18.38.3).
func TestAFreeStateidOfASpecialStateidCallsNothing(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	c := onSession(t, rn, "c41", 1)
	for _, w := range []struct {
		name    string
		stateid []byte
	}{
		{"the anonymous stateid", anonymous},
		{"the bypass stateid", bypass},
		{"the invalid stateid", invalidQuoted},
		{"the current stateid, none set", currentQuoted},
	} {
		if got := member(t, rn, c, 1, nil, codeFreeStateid, w.stateid, adaptertest.Expect{}); !bytes.Equal(got, opHead(codeFreeStateid, statusBadStateid)) {
			t.Errorf("FREE_STATEID of %s answered %x, want NFS4ERR_BAD_STATEID", w.name, got)
		}
	}
}

// FREE_STATEID of a revoked open, lock state and delegation frees each from
// the client's revoked set, NFS4_OK, though the open was live and the lock
// state held a lock when revoked: each is then NFS4ERR_BAD_STATEID to
// TEST_STATEID and to FREE_STATEID again (RFC 8881 section 18.38.3, RFC 21
// sections 5.1 and 5.2).
func TestAFreeStateidFreesRevokedState(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f, d := newFile(t, rn, "f", regularFile), newFile(t, rn, "d", regularFile)
	c := onSession(t, rn, "c41", 1)
	open := opened(t, rn, c, f)
	lock := lockedAs(t, rn, c, open, "lo", vfs.ByteRange{Offset: 0, Length: 10})
	deleg := readGranted(t, rn, c, d)
	rn.Mem.Revoke(t, c.Client)
	revoked := [][]byte{quote(open.State), quote(lock), quote(deleg)}
	if got, want := tested(t, rn, c, revoked...), statusesOf(statusAdminRevoked, statusAdminRevoked, statusAdminRevoked); !bytes.Equal(got, want) {
		t.Fatalf("TEST_STATEID of the revoked state answered %x, want %x", got, want)
	}
	for i, s := range revoked {
		if got := freed(t, rn, c, s); !bytes.Equal(got, opHead(codeFreeStateid, statusOK)) {
			t.Errorf("FREE_STATEID of revoked stateid %d answered %x, want NFS4_OK", i, got)
		}
	}
	if got, want := tested(t, rn, c, revoked...), statusesOf(statusBadStateid, statusBadStateid, statusBadStateid); !bytes.Equal(got, want) {
		t.Errorf("TEST_STATEID of the freed state answered %x, want %x", got, want)
	}
	for i, s := range revoked {
		if got := freed(t, rn, c, s); !bytes.Equal(got, opHead(codeFreeStateid, statusBadStateid)) {
			t.Errorf("FREE_STATEID of freed stateid %d answered %x, want NFS4ERR_BAD_STATEID", i, got)
		}
	}
}

// TEST_STATEID and FREE_STATEID of another client's open, of its lock state
// holding no locks and of its revoked open are each NFS4ERR_BAD_STATEID, and
// nothing is freed: the holders' own TEST_STATEID still answers NFS4_OK for
// the first two and NFS4ERR_ADMIN_REVOKED for the third (RFC 8881 section
// 18.48.3, RFC 21 section 5.2 rule 4).
func TestAnotherClientsStateidIsBadAndNothingIsFreed(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	f, g := newFile(t, rn, "f", regularFile), newFile(t, rn, "g", regularFile)
	a, b, r := onSession(t, rn, "a", 1), onSession(t, rn, "b", 2), onSession(t, rn, "r", 3)
	open := opened(t, rn, a, f)
	empty := emptied(t, rn, a, open, "lo", vfs.ByteRange{Offset: 0, Length: 10})
	gone := opened(t, rn, r, g).State
	rn.Mem.Revoke(t, r.Client)
	theirs := [][]byte{quote(open.State), quote(empty), quote(gone)}
	if got, want := tested(t, rn, b, theirs...), statusesOf(statusBadStateid, statusBadStateid, statusBadStateid); !bytes.Equal(got, want) {
		t.Errorf("another client's TEST_STATEID answered %x, want %x", got, want)
	}
	for i, s := range theirs {
		if got := freed(t, rn, b, s); !bytes.Equal(got, opHead(codeFreeStateid, statusBadStateid)) {
			t.Errorf("another client's FREE_STATEID of stateid %d answered %x, want NFS4ERR_BAD_STATEID", i, got)
		}
	}
	if got, want := tested(t, rn, a, theirs[:2]...), statusesOf(statusOK, statusOK); !bytes.Equal(got, want) {
		t.Errorf("the holder's TEST_STATEID of its open and lock state answered %x, want %x", got, want)
	}
	if got, want := tested(t, rn, r, theirs[2]), statusesOf(statusAdminRevoked); !bytes.Equal(got, want) {
		t.Errorf("the holder's TEST_STATEID of its revoked open answered %x, want %x", got, want)
	}
}

// Once a share is removed through the service, TEST_STATEID and FREE_STATEID
// of the opens, lock state and delegation a client held in it are each
// NFS4ERR_BAD_STATEID, never flagged revoked, while its stateid in another
// share still answers NFS4_OK (RFC 21 sections 5.2 and 11.5).
func TestARemovedSharesStateidsAreBad(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	share, root := rn.Mem.AddShare(t, "gone", "/gone")
	made, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), root, []byte("f"), regularFile)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	made2, err := rn.Mem.Create(t.Context(), rn.Mem.Admin(), root, []byte("d"), regularFile)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	c := onSession(t, rn, "c41", 1)
	open := opened(t, rn, c, made.Handle)
	lock := lockedAs(t, rn, c, open, "lo", vfs.ByteRange{Offset: 0, Length: 10})
	deleg := readGranted(t, rn, c, made2.Handle)
	kept := opened(t, rn, c, newFile(t, rn, "kept", regularFile)).State
	rn.Mem.RemoveShare(t, share)
	removed := [][]byte{quote(open.State), quote(lock), quote(deleg)}
	if got, want := tested(t, rn, c, append(removed, quote(kept))...), statusesOf(statusBadStateid, statusBadStateid, statusBadStateid, statusOK); !bytes.Equal(got, want) {
		t.Errorf("TEST_STATEID of the removed share's stateids and another share's answered %x, want %x", got, want)
	}
	for i, s := range removed {
		if got := freed(t, rn, c, s); !bytes.Equal(got, opHead(codeFreeStateid, statusBadStateid)) {
			t.Errorf("FREE_STATEID of the removed share's stateid %d answered %x, want NFS4ERR_BAD_STATEID", i, got)
		}
	}
}
