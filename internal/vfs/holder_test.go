package vfs

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// seqAt is an owner's request numbered n.
func seqAt(n uint32) vfs.Seqs { return vfs.Seqs{Owner: &n} }

// byHolder is c on no session naming no client, marked to be judged by the
// holder of the state it presents, as an NFSv4.0 row sets it for an
// operation naming only a stateid.
func byHolder(c vfs.Call) vfs.Call {
	c.Client, c.Session, c.ByHolder = 0, vfs.SessionRef{}, true
	return c
}

// confirmed opens h for c's owner of opens "oo", numbered 1, and confirms
// it, numbered 2, answering the open's reference at its current sequence.
func (s *shares) confirmed(t *testing.T, c vfs.Call, h vfs.Handle, access vfs.Access) vfs.OpenRef {
	t.Helper()
	r, err := s.Open(t.Context(), c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: access,
		Owner: vfs.LockOwner{Client: c.Client, Name: []byte("oo")}, Seqs: seqAt(1)})
	s.must(t, err)
	_, err = s.ConfirmOpen(t.Context(), c, r.Ref, seqAt(2))
	s.must(t, err)
	r.Ref.State.Seq = 0
	return r.Ref
}

// newHolders is a serving filesystem holding alice (1000) and bob (1001),
// each granted read and write, and the file "f" any of them may write.
func newHolders(t *testing.T) (*shares, vfs.Handle) {
	t.Helper()
	s := newShares(t, nil, nil)
	s.user(t, "alice", "1000", s.share, entity.AccessReadWrite)
	s.user(t, "bob", "1001", s.share, entity.AccessReadWrite)
	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o666))
	return s, h
}

// A marked write naming no client is judged as the holder of the open it
// presents: served for the opener, NotYours for another principal, the file
// unchanged; unmarked, or naming another client, it is NotYours, and through
// an open made on a session NotYours, Sessioned. A call with a session still
// checks the client it names, marked or not.
func TestAMarkedCallIsJudgedByTheHolder(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0) // on no session, as NFSv4.0
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	alice, bob := byHolder(s.as(t, 1000, inLab)), byHolder(s.as(t, 1001, inLab))

	if _, err := s.Write(ctx, alice, ref, 0, []byte("a"), vfs.Unstable); err != nil {
		t.Errorf("the opener's marked write: %v, want served", err)
	}
	plain := &vfs.StateError{Kind: vfs.StateNotYours}
	unmarked := alice
	unmarked.ByHolder = false
	other := s.nfs41(t, "other40", 1000, 0)
	other.ByHolder = true
	for name, c := range map[string]vfs.Call{"another principal's marked": bob, "the opener's unmarked": unmarked, "another client's marked": other} {
		if _, err := s.Write(ctx, c, ref, 0, []byte("b"), vfs.Unstable); !errors.Is(err, plain) {
			t.Errorf("%s write: %v, want NotYours", name, err)
		}
	}
	buf := make([]byte, 1)
	if _, _, err := s.Read(ctx, alice, ref, 0, buf); err != nil || buf[0] != 'a' {
		t.Errorf("the file after the refused writes: %q, %v; want %q", buf, err, "a")
	}

	v41 := s.nfs41(t, "v41", 1000, 1)
	r, err := s.Open(ctx, v41, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData | entity.WriteData})
	s.must(t, err)
	if _, err := s.Write(ctx, alice, r.Ref, 0, []byte("c"), vfs.Unstable); !errors.Is(err, &vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}) {
		t.Errorf("a marked write through an open made on a session: %v, want NotYours, Sessioned", err)
	}
	w41 := s.nfs41(t, "w41", 1000, 2)
	w41.ByHolder = true
	if _, err := s.Write(ctx, w41, r.Ref, 0, []byte("c"), vfs.Unstable); !errors.Is(err, plain) {
		t.Errorf("another session's marked write: %v, want NotYours", err)
	}
}

// A marked lock and a nil-owner unlock through a lock state's reference act
// for its owner, each raising the lock state's sequence; through the open's
// reference either is BadState, the owner's sequence unmoved. A lock naming
// a zero owner unmarked, and an unlock naming another owner, through the
// lock state's reference, are BadState.
func TestAMarkedLockActsForItsLockStatesOwner(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	opened := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	lo := vfs.LockOwner{Client: v40.Client, Name: []byte("lo")}
	first := uint32(1)
	locked, err := s.Lock(ctx, v40, opened, vfs.LockReq{Owner: lo, Ranges: span(0, 10, true), Seqs: vfs.Seqs{Owner: new(uint32(3)), NewOwner: first}})
	s.must(t, err)
	byLock := vfs.OpenRef{Kind: openstate.RefLocked, State: locked, Handle: h}
	byLock.State.Seq = 0
	alice := byHolder(s.as(t, 1000, inLab))

	got, err := s.Lock(ctx, alice, byLock, vfs.LockReq{StateOwner: true, Ranges: span(20, 10, true), Seqs: seqAt(2)})
	if err != nil || got.Token != locked.Token || got.Seq != locked.Seq+1 {
		t.Errorf("a marked lock through the lock state: %+v, %v; want the lock state at seq %d", got, err, locked.Seq+1)
	}
	if seq, err := s.Unlock(ctx, alice, byLock, nil, []vfs.ByteRange{{Offset: 0, Length: 10}}, seqAt(3), nil); err != nil || seq != locked.Seq+2 {
		t.Errorf("a nil-owner unlock through the lock state: seq %d, %v; want %d", seq, err, locked.Seq+2)
	}
	if _, err := s.Lock(ctx, alice, byLock, vfs.LockReq{StateOwner: true, Ranges: span(40, 10, true), Seqs: seqAt(3)}); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadSeqID}) {
		t.Errorf("a marked lock at 3, the number the nil-owner unlock took from the lock owner: %v, want BadSeqID", err)
	}
	other := s.nfs41(t, "other40", 1001, 0)
	theirs := s.confirmed(t, other, h, entity.ReadData|entity.WriteData)
	if _, err := s.Lock(ctx, other, theirs, vfs.LockReq{Owner: vfs.LockOwner{Client: other.Client, Name: []byte("lo")}, Ranges: span(0, 10, true), Seqs: vfs.Seqs{Owner: new(uint32(3)), NewOwner: first}}); err != nil {
		t.Errorf("another client's lock of the range the unlock released: %v, want granted", err)
	}

	bad := &vfs.StateError{Kind: vfs.StateBadState}
	if _, err := s.Lock(ctx, alice, opened, vfs.LockReq{StateOwner: true, Ranges: span(40, 10, true), Seqs: seqAt(4)}); !errors.Is(err, bad) {
		t.Errorf("a marked lock through the open: %v, want BadState", err)
	}
	if _, err := s.Unlock(ctx, alice, opened, nil, []vfs.ByteRange{{Offset: 20, Length: 10}}, seqAt(4), nil); !errors.Is(err, bad) {
		t.Errorf("a nil-owner unlock through the open: %v, want BadState", err)
	}
	if _, err := s.Lock(ctx, alice, byLock, vfs.LockReq{Ranges: span(40, 10, true), Seqs: seqAt(4)}); !errors.Is(err, bad) {
		t.Errorf("an unmarked lock through the lock state with a zero owner: %v, want BadState", err)
	}
	stranger := vfs.LockOwner{Client: v40.Client, Name: []byte("another")}
	if _, err := s.Unlock(ctx, v40, byLock, &stranger, []vfs.ByteRange{{Offset: 20, Length: 10}}, seqAt(4), nil); !errors.Is(err, bad) {
		t.Errorf("an unlock through the lock state naming another owner: %v, want BadState", err)
	}
	if _, err := s.Unlock(ctx, alice, byLock, nil, []vfs.ByteRange{{Offset: 20, Length: 10}}, seqAt(4), nil); err != nil {
		t.Errorf("the lock owner's next unlock at its unmoved number: %v, want served", err)
	}
}

// A call with no session renews the lease of the client it is judged by, or
// names: a marked write and an open naming its client each keep a client
// live past the lease it held before them. A marked write refused NotYours
// keeps none live.
func TestASessionlessCallRenewsItsClientsLease(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	written, opened, refused := s.nfs41(t, "written", 1000, 0), s.nfs41(t, "opened", 1000, 0), s.nfs41(t, "refused", 1000, 0)
	ref := s.confirmed(t, written, h, entity.ReadData|entity.WriteData)
	theirs := s.confirmed(t, refused, h, entity.ReadData|entity.WriteData)

	s.clock.Advance(80 * time.Second)
	if _, err := s.Write(ctx, byHolder(s.as(t, 1000, inLab)), ref, 0, []byte("a"), vfs.Unstable); err != nil {
		t.Fatalf("the opener's marked write: %v", err)
	}
	if _, err := s.Open(ctx, opened, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData,
		Owner: vfs.LockOwner{Client: opened.Client, Name: []byte("oo")}, Seqs: seqAt(1)}); err != nil {
		t.Fatalf("the open naming its client: %v", err)
	}
	if _, err := s.Write(ctx, byHolder(s.as(t, 1001, inLab)), theirs, 0, []byte("b"), vfs.Unstable); !notYours(err) {
		t.Fatalf("another principal's marked write: %v, want NotYours", err)
	}
	s.clock.Advance(20 * time.Second)
	for name, c := range map[string]vfs.Call{"the written client": written, "the opened client": opened} {
		if _, err := s.Renew(ctx, c, c.Client); err != nil {
			t.Errorf("%s a lease after its renewing call: %v, want live", name, err)
		}
	}
	if _, err := s.Renew(ctx, refused, refused.Client); !errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
		t.Errorf("the client whose open was refused another principal's write, a lease later: %v, want StaleClient", err)
	}
}

// A marked FreeState with no client frees a revoked open for its holder, the
// opener, and refuses it NotYours to another principal.
func TestAMarkedFreeStateFreesForTheHolder(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	ref := s.confirmed(t, v40, h, entity.ReadData)
	if err := s.tab.Clients().Revoke(ctx, v40.Client); err != nil {
		t.Fatal(err)
	}
	if err := s.FreeState(ctx, byHolder(s.as(t, 1001, inLab)), 0, ref.State); !notYours(err) {
		t.Errorf("another principal's marked FreeState of the revoked open: %v, want NotYours", err)
	}
	if err := s.FreeState(ctx, byHolder(s.as(t, 1000, inLab)), 0, ref.State); err != nil {
		t.Errorf("the opener's marked FreeState of its revoked open: %v, want freed", err)
	}
	if _, _, err := s.Read(ctx, byHolder(s.as(t, 1000, inLab)), ref, 0, make([]byte, 1)); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState}) {
		t.Errorf("the freed open's next read: %v, want BadState", err)
	}
}

// A marked call's access event names the client it is judged by, the holder
// of the open it presents, where its Call names none.
func TestAMarkedCallIsAuditedAsTheHolder(t *testing.T) {
	rec := &recorder{}
	s := newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditAll })
	s.user(t, "alice", "1000", s.share, entity.AccessReadWrite)
	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o666))
	v40 := s.nfs41(t, "v40", 1000, 0)
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	rec.mu.Lock()
	rec.got = nil
	rec.mu.Unlock()
	if _, err := s.SetAttr(t.Context(), byHolder(s.as(t, 1000, inLab)), vfs.Target{H: h, Open: &ref}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(0)}); err != nil {
		t.Fatalf("the opener's marked truncate: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	audited := false
	for _, e := range rec.got {
		if e.Op != vfs.OpSetAttr {
			continue
		}
		audited = true
		if e.Client != v40.Client {
			t.Errorf("the marked truncate's access event names client %d, want the holder %d", e.Client, v40.Client)
		}
	}
	if !audited {
		t.Error("the marked truncate was not audited")
	}
}

// A Record with no session counts as the activity of the client the call
// names, so a client whose open is then refused before open state's step
// keeps its lease.
func TestASessionlessRecordRenewsItsClientsLease(t *testing.T) {
	s, _ := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	s.clock.Advance(80 * time.Second)
	if _, err := s.Record(ctx, v40, v40.Client); err != nil {
		t.Fatalf("Record: %v", err)
	}
	r := byName(s.fs.Root, "missing", vfs.OpenExisting, entity.ReadData)
	r.Owner, r.Seqs = vfs.LockOwner{Client: v40.Client, Name: []byte("oo")}, seqAt(1)
	if _, err := s.Open(ctx, v40, r); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("an open of a missing name: %v, want ErrNotFound", err)
	}
	s.clock.Advance(20 * time.Second)
	if _, err := s.Renew(ctx, v40, v40.Client); err != nil {
		t.Errorf("the client a lease after its Record: %v, want live", err)
	}
}

// A change through a lock state is judged as the open it was taken under: its
// opener's size set is made, and another principal of its client, which may
// write the file on its own, is refused NotYours, the size kept. One through
// a delegation is authorised afresh, as a change through no open: another
// principal of the holder's client whose entry grants write data and write
// attributes sets the size and a time on its own rights, the delegation,
// which lends no access, neither judging the time nor recalled; another
// client naming it is NotYours (RFC 17 §3.1).
func TestAChangeThroughALockStateOrADelegation(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	alice := s.nfs41(t, "c", 1000, 1)
	bob := s.as(t, 1001, inLab)
	bob.Caps, bob.Client, bob.Session = alice.Caps, alice.Client, alice.Session
	notYours := &vfs.StateError{Kind: vfs.StateNotYours}
	size := func(n int64) vfs.AttrChange { return vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(n)} }
	sizeOf := func(h vfs.Handle) int64 {
		f, err := s.GetAttr(ctx, alice, h)
		s.must(t, err)
		return f.Size
	}

	r, err := s.Open(ctx, alice, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData | entity.WriteData,
		Owner: vfs.LockOwner{Client: alice.Client, Name: []byte("oo")}})
	s.must(t, err)
	locked, err := s.Lock(ctx, alice, r.Ref, vfs.LockReq{Owner: vfs.LockOwner{Client: alice.Client, Name: []byte("lo")}, Ranges: span(0, 1, true)})
	s.must(t, err)
	byLock := &vfs.OpenRef{Kind: openstate.RefLocked, State: locked, Handle: h}
	if _, err := s.SetAttr(ctx, alice, vfs.Target{H: h, Open: byLock}, size(3)); err != nil || sizeOf(h) != 3 {
		t.Errorf("the opener's size set through its lock state: %v, size %d; want 3", err, sizeOf(h))
	}
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: h, Open: byLock}, size(1)); !errors.Is(err, notYours) || sizeOf(h) != 3 {
		t.Errorf("another principal's size set through the lock state: %v, size %d; want NotYours and 3", err, sizeOf(h))
	}

	g, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "g", metadata.Regular(0o600))
	rights := entity.ReadData | entity.WriteData | entity.ReadAttributes
	_, err = s.SetACL(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Target{H: g}, entity.ACL{Entries: []entity.ACE{
		{Type: entity.ACEAllow, Mask: rights, Who: alice.Identity.Evidence.Principal},
		{Type: entity.ACEAllow, Mask: rights | entity.WriteAttributes, Who: bob.Identity.Evidence.Principal},
		{Type: entity.ACEAllow, Mask: entity.EntryRights, Who: entity.Owner},
	}})
	s.must(t, err)
	d, err := s.Open(ctx, alice, vfs.OpenRequest{H: g, Disposition: vfs.OpenExisting, Access: entity.ReadData | entity.WriteData,
		Want: vfs.GrantRead | vfs.GrantWrite, Owner: vfs.LockOwner{Client: alice.Client, Name: []byte("oo")}})
	if err != nil || d.Grant == nil {
		t.Fatalf("an open asking a write delegation: %+v, %v", d.Grant, err)
	}
	deleg := vfs.Delegated(d.Grant.ID, g)
	at := time.Unix(1_900_000_000, 0)
	if _, err := s.SetAttr(ctx, bob, vfs.Target{H: g, Open: &deleg}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(2).WithModify(at)}); err != nil || sizeOf(g) != 2 {
		t.Errorf("another principal's size and time set through the delegation, on its own rights: %v, size %d; want 2", err, sizeOf(g))
	}
	other := s.nfs41(t, "other", 1001, 2)
	if _, err := s.SetAttr(ctx, other, vfs.Target{H: g, Open: &deleg}, size(1)); !errors.Is(err, notYours) || sizeOf(g) != 2 {
		t.Errorf("another client's size set through the delegation: %v, size %d; want NotYours and 2", err, sizeOf(g))
	}
}
