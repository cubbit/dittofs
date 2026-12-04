package vfs

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var badSeqID = &vfs.StateError{Kind: vfs.StateBadSeqID}

// A numbered open the service refuses before open state's step, by the
// lookup or by the open-time grant, still moves its owner's sequence: the
// owner's next request at the refused number is BadSeqID, and at the number
// after it served. One out of sequence is BadSeqID, as the step answers it,
// and one open state's step refuses moves the owner once. A refused first
// open of a new owner gives it no sequence.
func TestAnOpenRefusedEarlyMovesItsOwner(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	s.fs.Create(t, s.fs.Admin, s.fs.Root, "private", metadata.Regular(0o600))
	v40 := s.nfs41(t, "v40", 1000, 0)
	oo := vfs.LockOwner{Client: v40.Client, Name: []byte("oo")}
	s.confirmed(t, v40, h, entity.ReadData)
	open := func(name string, n uint32, o vfs.LockOwner) error {
		r := byName(s.fs.Root, name, vfs.OpenExisting, entity.ReadData)
		r.Owner, r.Seqs = o, seqAt(n)
		_, err := s.Open(ctx, v40, r)
		return err
	}
	for i, c := range []struct {
		name string
		want error
	}{{"missing", vfs.ErrNotFound}, {"private", vfs.ErrAccess}} {
		n := uint32(3 + 2*i)
		if err := open(c.name, n, oo); !errors.Is(err, c.want) {
			t.Fatalf("an open of %s at %d: %v, want %v", c.name, n, err, c.want)
		}
		if err := open("f", n, oo); !errors.Is(err, badSeqID) {
			t.Errorf("the owner's next open at %d, the number its refused open of %s took: %v, want BadSeqID", n, c.name, err)
		}
		if err := open("f", n+1, oo); err != nil {
			t.Errorf("the owner's next open at %d, after its open of %s refused at %d: %v, want served", n+1, c.name, n, err)
		}
	}

	if err := open("missing", 99, oo); !errors.Is(err, badSeqID) {
		t.Errorf("an open of a missing file at a number out of sequence: %v, want BadSeqID", err)
	}
	other := s.nfs41(t, "other40", 1001, 0)
	s.fs.Create(t, s.fs.Admin, s.fs.Root, "denied", metadata.Regular(0o666))
	deny := byName(s.fs.Root, "denied", vfs.OpenExisting, entity.ReadData)
	deny.Deny = entity.ReadData
	if _, err := s.Open(ctx, other, deny); err != nil {
		t.Fatal(err)
	}
	if err := open("denied", 7, oo); !errors.Is(err, vfs.ErrShareViolation) {
		t.Fatalf("an open against another client's deny mode: %v, want ErrShareViolation", err)
	}
	if err := open("f", 8, oo); err != nil {
		t.Errorf("the owner's next open at 8, after open state refused its open at 7: %v, want served", err)
	}

	fresh := vfs.LockOwner{Client: v40.Client, Name: []byte("fresh")}
	if err := open("missing", 40, fresh); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("a new owner's first open of a missing file: %v", err)
	}
	if err := open("f", 7, fresh); err != nil {
		t.Errorf("the new owner's open at any number after its refused first: %v, want served", err)
	}
}

// A lock introducing an owner of locks, refused by admission before open
// state's step, moves the open's owner, so its next request takes the next
// number. Refuse moves an owner for RefusedInvalid and not for
// RefusedBadState, and a marked close another principal makes, refused
// NotYours, moves none. Refuse for an open of a new owner, through its
// directory, gives the owner no sequence.
func TestARefusalBeforeTheStepMovesTheOwner(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	downgrade := func(n uint32) error {
		_, err := s.Downgrade(ctx, v40, ref, seqAt(n), entity.ReadData|entity.WriteData, 0)
		return err
	}

	allow := entity.ExportPolicy{Share: s.share}
	refuse := entity.ExportPolicy{Share: s.share, Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("192.168.0.0/16")}, Access: entity.AccessReadWrite}}}
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, refuse, policyVersion(t, s.cp, s.share))))
	lo := vfs.LockOwner{Client: v40.Client, Name: []byte("lo")}
	if _, err := s.Lock(ctx, v40, ref, vfs.LockReq{Owner: lo, Ranges: span(0, 10, true), Seqs: vfs.Seqs{Owner: new(uint32(3)), NewOwner: 1}}); err == nil {
		t.Fatal("a lock from an address the share's client rules refuse was granted")
	}
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, allow, policyVersion(t, s.cp, s.share))))
	if err := downgrade(3); !errors.Is(err, badSeqID) {
		t.Errorf("the owner's next request at 3, the number its lock refused at admission took: %v, want BadSeqID", err)
	}
	if err := downgrade(4); err != nil {
		t.Errorf("the owner's next request at 4: %v, want served", err)
	}

	if err := s.Refuse(ctx, v40, ref, vfs.LockOwner{}, seqAt(5), vfs.RefusedInvalid); err != nil {
		t.Fatalf("Refuse, RefusedInvalid: %v", err)
	}
	if err := downgrade(5); !errors.Is(err, badSeqID) {
		t.Errorf("the owner's request at 5 after Refuse at 5, RefusedInvalid: %v, want BadSeqID", err)
	}
	if err := s.Refuse(ctx, v40, ref, vfs.LockOwner{}, seqAt(6), vfs.RefusedBadState); err != nil {
		t.Fatalf("Refuse, RefusedBadState: %v", err)
	}
	if _, err := s.Close(ctx, byHolder(s.as(t, 1001, inLab)), ref, seqAt(6)); !notYours(err) {
		t.Fatalf("another principal's marked close: %v, want NotYours", err)
	}
	if err := downgrade(6); err != nil {
		t.Errorf("the owner's request at 6 after Refuse, RefusedBadState, and another's close at 6: %v, want served", err)
	}

	fresh := vfs.LockOwner{Client: v40.Client, Name: []byte("fresh")}
	if err := s.Refuse(ctx, v40, vfs.Anonymous(s.fs.Root), fresh, seqAt(40), vfs.RefusedInvalid); err != nil {
		t.Fatalf("Refuse for a new owner's open: %v", err)
	}
	r := byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
	r.Owner, r.Seqs = fresh, seqAt(7)
	if _, err := s.Open(ctx, v40, r); err != nil {
		t.Errorf("the new owner's open at any number after Refuse: %v, want served", err)
	}
}

// Owners refused early and served in turn, all at once, each in either
// order, are each answered at their own numbers: every advance is taken in
// its owner's order.
func TestEarlyRefusalsKeepEachOwnersOrder(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	const owners, rounds = 8, 6
	var wg sync.WaitGroup
	errs := make(chan error, owners)
	for i := range owners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o := vfs.LockOwner{Client: v40.Client, Name: fmt.Appendf(nil, "oo%d", i)}
			r, err := s.Open(ctx, v40, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: entity.ReadData, Owner: o, Seqs: seqAt(1)})
			if err == nil {
				_, err = s.ConfirmOpen(ctx, v40, r.Ref, seqAt(2))
			}
			for n := uint32(3); err == nil && n < 3+rounds; n++ {
				req := byName(s.fs.Root, "f", vfs.OpenExisting, entity.ReadData)
				req.Owner, req.Seqs = o, seqAt(n)
				refused := (n+uint32(i))%2 == 0
				if refused {
					req.Name = []byte("missing")
				}
				_, err = s.Open(ctx, v40, req)
				if refused && errors.Is(err, vfs.ErrNotFound) {
					err = nil
				}
				if err != nil {
					err = fmt.Errorf("owner %d's open at %d, refused early %v: %w", i, n, refused, err)
				}
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// A Refuse its own admission refuses answers admission's refusal, and that
// answer moves the owner, whatever cause the adapter gave: from an address
// the share's client rules refuse, the owner's next request at the refused
// number is BadSeqID. Through a pseudo directory's handle the answer is
// BadState, which moves nothing (RFC 14 §2.8), so after an open's Refuse
// there, which names its owner, the owner's next request at the same number
// is served.
func TestARefuseItsAdmissionRefusesMovesTheOwnerAsThatAnswerDoes(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	downgrade := func(n uint32) error {
		_, err := s.Downgrade(ctx, v40, ref, seqAt(n), entity.ReadData|entity.WriteData, 0)
		return err
	}

	refuse := entity.ExportPolicy{Share: s.share, Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("192.168.0.0/16")}, Access: entity.AccessReadWrite}}}
	n := uint32(3)
	for _, cause := range []vfs.Refusal{vfs.RefusedInvalid, vfs.RefusedBadState} {
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, refuse, policyVersion(t, s.cp, s.share))))
		if err := s.Refuse(ctx, v40, ref, vfs.LockOwner{}, seqAt(n), cause); !errors.Is(err, vfs.ErrAccess) {
			t.Fatalf("a Refuse, cause %d, from an address the client rules refuse: %v, want ErrAccess", cause, err)
		}
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share}, policyVersion(t, s.cp, s.share))))
		if err := downgrade(n); !errors.Is(err, badSeqID) {
			t.Errorf("the owner's request at %d, after a Refuse at %d, cause %d, admission refused: %v, want BadSeqID", n, n, cause, err)
		}
		if err := downgrade(n + 1); err != nil {
			t.Errorf("the owner's request at %d: %v, want served", n+1, err)
		}
		n += 2
	}

	root, _, err := s.Root(ctx, v40, vfs.ShareRef{})
	s.must(t, err)
	oo := vfs.LockOwner{Client: v40.Client, Name: []byte("oo")}
	if err := s.Refuse(ctx, v40, vfs.Anonymous(root), oo, seqAt(n), vfs.RefusedInvalid); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState}) {
		t.Fatalf("a Refuse for an open through the pseudo root: %v, want BadState", err)
	}
	if err := downgrade(n); err != nil {
		t.Errorf("the owner's request at %d, after a Refuse at %d through the pseudo root: %v, want served", n, n, err)
	}
}

// A refusal the service makes before open state's step, of a kind RFC 14
// §2.8 exempts, moves no owner, though it carries the service's error and
// not open state's: the owner's next request at the same number is served,
// for an open naming its owner and for a request naming its state. One of a
// kind outside them moves the owner once.
func TestAnExemptRefusalOfTheServicesOwnMovesNoOwner(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	downgrade := func(n uint32) error {
		_, err := s.Downgrade(ctx, v40, ref, seqAt(n), entity.ReadData|entity.WriteData, 0)
		return err
	}
	oo := vfs.LockOwner{Client: v40.Client, Name: []byte("oo")}
	owed := func(n uint32, named bool, cause error) {
		t.Helper()
		r, o := ref, vfs.LockOwner{}
		if named {
			r, o = vfs.Anonymous(h), oo
		}
		if err := s.owed(ctx, v40, nil, r, o, seqAt(n), cause); err != cause {
			t.Fatalf("a refusal %v at %d, owner named %v: answered %v, want the refusal", cause, n, named, err)
		}
	}

	n := uint32(3)
	for _, cause := range []*vfs.StateError{
		{Kind: vfs.StateStaleClient}, {Kind: vfs.StateStaleState}, {Kind: vfs.StateBadState},
		{Kind: vfs.StateBadSeqID}, {Kind: vfs.StateNotYours}, {Kind: vfs.StateNotYours, Sessioned: true},
	} {
		for _, named := range []bool{true, false} {
			owed(n, named, cause)
			if err := downgrade(n); err != nil {
				t.Errorf("the owner's request at %d, after a refusal %v at %d, owner named %v: %v, want served", n, cause, n, named, err)
			}
			n++
		}
	}
	for _, named := range []bool{true, false} {
		owed(n, named, &vfs.StateError{Kind: vfs.StateOldState})
		if err := downgrade(n); !errors.Is(err, badSeqID) {
			t.Errorf("the owner's request at %d, after an OldState refusal at %d, owner named %v: %v, want BadSeqID", n, n, named, err)
		}
		if err := downgrade(n + 1); err != nil {
			t.Errorf("the owner's request at %d: %v, want served", n+1, err)
		}
		n += 2
	}
}

// A numbered close presenting an open an administrator revoked moves the
// owner of opens its revoked entry keeps, whether open state's step refuses
// it Revoked or the adapter refuses it before any call (Refuse): the owner,
// opening again after the revoke, is BadSeqID at each refused number and
// served at the one after it (RFC 14 §2.8 and §5.3).
func TestARevokedCloseMovesItsOwner(t *testing.T) {
	s, h := newHolders(t)
	ctx := t.Context()
	v40 := s.nfs41(t, "v40", 1000, 0)
	revoked := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData)
	if err := s.tab.Clients().Revoke(ctx, v40.Client); err != nil {
		t.Fatal(err)
	}
	ref := s.confirmed(t, v40, h, entity.ReadData|entity.WriteData) // at 1 and 2 again: the owner's sequence ended with the revoke
	downgrade := func(n uint32) error {
		_, err := s.Downgrade(ctx, v40, ref, seqAt(n), entity.ReadData|entity.WriteData, 0)
		return err
	}
	alice := byHolder(s.as(t, 1000, inLab))

	if _, err := s.Close(ctx, alice, revoked, seqAt(3)); !errors.Is(err, &vfs.StateError{Kind: vfs.StateRevoked, Admin: true}) {
		t.Fatalf("a marked close of the revoked open at 3: %v, want Revoked", err)
	}
	if err := downgrade(3); !errors.Is(err, badSeqID) {
		t.Errorf("the owner's request at 3, the number its close of the revoked open took: %v, want BadSeqID", err)
	}
	if err := downgrade(4); err != nil {
		t.Errorf("the owner's request at 4: %v, want served", err)
	}

	if err := s.Refuse(ctx, alice, revoked, vfs.LockOwner{}, seqAt(5), vfs.RefusedInvalid); err != nil {
		t.Fatalf("Refuse at 5 for a marked close of the revoked open: %v", err)
	}
	if err := downgrade(5); !errors.Is(err, badSeqID) {
		t.Errorf("the owner's request at 5, the number Refuse took: %v, want BadSeqID", err)
	}
	if err := downgrade(6); err != nil {
		t.Errorf("the owner's request at 6: %v, want served", err)
	}
}
