package metadatatest

import (
	"context"
	"github.com/google/uuid"
	"slices"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// holding runs a hook once, inside the next Update, after its function has
// done all its reads and writes and before it commits. A hook that runs a
// second operation to completion makes that one commit between the first's
// snapshot and its commit: the order in which the first must conflict.
type holding struct {
	kv.KV
	mu       sync.Mutex
	hook     func()
	viewHook func()
}

// View runs viewHook once, inside the next View, after its first Get: a
// write the hook commits lands between that read and the View's next.
func (h *holding) View(ctx context.Context, fn func(kv.Reader) error) error {
	h.mu.Lock()
	hook := h.viewHook
	h.viewHook = nil
	h.mu.Unlock()
	if hook == nil {
		return h.KV.View(ctx, fn)
	}
	p := &pausing{hook: hook}
	return h.KV.View(ctx, func(r kv.Reader) error {
		p.Reader = r
		return fn(p)
	})
}

// pausing is a Reader that runs hook once, after its first Get.
type pausing struct {
	kv.Reader
	hook func()
}

func (p *pausing) Get(key []byte) ([]byte, error) {
	b, err := p.Reader.Get(key)
	if p.hook != nil {
		p.hook()
		p.hook = nil
	}
	return b, err
}

func (h *holding) Update(ctx context.Context, fn func(kv.Txn) error) error {
	h.mu.Lock()
	hook := h.hook
	h.hook = nil
	h.mu.Unlock()
	return h.KV.Update(ctx, func(tx kv.Txn) error {
		err := fn(tx)
		if hook != nil {
			hook()
			hook = nil
		}
		return err
	})
}

// backend is the KV a race case runs on, named for its subtest.
type backend struct {
	name string
	open Opener
}

func heldStore(t *testing.T, b backend) (*metadata.Store, *holding) {
	t.Helper()
	h := &holding{KV: b.open(t)}
	must(t, metadata.Init(ctx, h, uuid.New()))
	s, err := metadata.Open(ctx, h)
	must(t, err)
	return s, h
}

// race runs outer with inner committing inside outer's first attempt, and
// returns both results.
func race(h *holding, outer, inner func() error) (outerErr, innerErr error) {
	h.mu.Lock()
	h.hook = func() { innerErr = inner() }
	h.mu.Unlock()
	return outer(), innerErr
}

// Two writers claim one unique row: whichever commits second is refused,
// in both orders.
func testUniqueClaimsRace(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			for _, c := range []struct {
				name string
				a, b func(cp metadata.ControlPlane) error
			}{
				{"user name",
					func(cp metadata.ControlPlane) error { return errOf(cp.PutUser(ctx, user("alice"), 0, entity.Alloc{})) },
					func(cp metadata.ControlPlane) error { return errOf(cp.PutUser(ctx, user("alice"), 0, entity.Alloc{})) }},
				{"uid",
					func(cp metadata.ControlPlane) error {
						return errOf(cp.PutUser(ctx, user("a", uid("7")), 0, entity.Alloc{}))
					},
					func(cp metadata.ControlPlane) error {
						return errOf(cp.PutUser(ctx, user("b", uid("7")), 0, entity.Alloc{}))
					}},
				{"share name under the fold",
					func(cp metadata.ControlPlane) error { return errOf(CreateShare(ctx, cp, share("Photos", "/a"))) },
					func(cp metadata.ControlPlane) error { return errOf(CreateShare(ctx, cp, share("PHOTOS", "/b"))) }},
				{"nested share paths",
					func(cp metadata.ControlPlane) error { return errOf(CreateShare(ctx, cp, share("home", "/home"))) },
					func(cp metadata.ControlPlane) error {
						return errOf(CreateShare(ctx, cp, share("alice", "/home/alice")))
					}},
			} {
				for _, order := range []string{"a held", "b held"} {
					t.Run(c.name+"/"+order, func(t *testing.T) {
						s, h := heldStore(t, b)
						cp := s.ControlPlane()
						first, second := c.a, c.b
						if order == "b held" {
							first, second = c.b, c.a
						}
						outer, inner := race(h, func() error { return first(cp) }, func() error { return second(cp) })
						if inner != nil {
							t.Fatalf("the operation committing first failed: %v", inner)
						}
						if !merrs.IsAlreadyExistsError(outer) {
							t.Fatalf("the operation committing second: %v, want already exists", outer)
						}
					})
				}
			}
		})
	}
}

// A membership or grant added while its principal is deleted never
// outlives the principal, in either order.
func testDeleteRacesAdd(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			for _, c := range []struct {
				name string
				add  func(cp metadata.ControlPlane, u, g entity.Principal, sh entity.ShareID) error
			}{
				{"membership", func(cp metadata.ControlPlane, u, g entity.Principal, _ entity.ShareID) error {
					return cp.AddMember(ctx, entity.Membership{Group: g, Member: u})
				}},
				{"grant", func(cp metadata.ControlPlane, u, _ entity.Principal, sh entity.ShareID) error {
					return errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh, Principal: u, Access: entity.AccessRead}, 0))
				}},
			} {
				for _, deleteHeld := range []bool{true, false} {
					name := c.name + "/add commits first"
					if !deleteHeld {
						name = c.name + "/delete commits first"
					}
					t.Run(name, func(t *testing.T) {
						s, h := heldStore(t, b)
						cp, p := s.ControlPlane(), s.Principals()
						u, g, sh := user("alice"), group("staff"), share("photos", "/photos")
						must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
						must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))
						must(t, errOf(CreateShare(ctx, cp, sh)))
						gen := userGeneration(t, s, u.Principal)
						del := func() error { return cp.DeleteUser(ctx, u.Principal, gen) }
						add := func() error { return c.add(cp, u.Principal, g.Principal, sh.ID) }
						var delErr, addErr error
						if deleteHeld {
							delErr, addErr = race(h, del, add)
						} else {
							addErr, delErr = race(h, add, del)
						}
						must(t, deleted(s, delErr, u.Principal))
						if !deleteHeld && !merrs.IsNotFoundError(addErr) {
							t.Errorf("add after the delete: %v, want not found", addErr)
						}
						if got := all(t, p.Groups(ctx, u.Principal)); len(got) != 0 {
							t.Errorf("deleted user still in %v", got)
						}
						if a, ok, err := p.Grant(ctx, sh.ID, u.Principal); err != nil || ok {
							t.Errorf("deleted user's grant: %v, %v, %v; want none, false", a, ok, err)
						}
					})
				}
			}
		})
	}
}

// Of two state changes from one state, the second to commit is refused.
func testShareStateRace(t *testing.T, kvo Opener) {
	s, h := heldStore(t, kvo.backends()[0])
	cp := s.ControlPlane()
	sh := share("photos", "/photos")
	must(t, errOf(CreateShare(ctx, cp, sh)))
	outer, inner := race(h,
		func() error { return cp.SetShareState(ctx, sh.ID, entity.ShareEnabled, entity.ShareQuiesced) },
		func() error { return cp.SetShareState(ctx, sh.ID, entity.ShareEnabled, entity.ShareQuiesced) })
	must(t, inner)
	if !merrs.IsConflictError(outer) {
		t.Fatalf("second change: %v", outer)
	}
}

// Two creates allocating at once get different uids and SIDs, both inside
// the range: the one committing second draws past the first's.
func testAllocRace(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			s, h := heldStore(t, b)
			cp := s.ControlPlane()
			a, c := user("a"), user("c")
			create := func(u entity.User) func() error {
				return func() error {
					return errOf(cp.PutUser(ctx, u, 0, entity.Alloc{UID: true, RID: true, Range: entity.IDRange{Lo: 1_000_000, Hi: 1_000_001}}))
				}
			}
			outer, inner := race(h, create(a), create(c))
			must(t, inner)
			must(t, outer)
			var uids, sids []string
			for _, u := range []entity.User{a, c} {
				got, err := s.Principals().User(ctx, u.Principal)
				must(t, err)
				uids, sids = append(uids, spelling(got.IDs, entity.SchemeUID)), append(sids, spelling(got.IDs, entity.SchemeSID))
			}
			if uids[0] == uids[1] || sids[0] == sids[1] || !slices.Contains([]string{"1000000", "1000001"}, uids[0]) || !slices.Contains([]string{"1000000", "1000001"}, uids[1]) {
				t.Errorf("racing creates: uids %v, SIDs %x; want 1000000 and 1000001 and two SIDs", uids, sids)
			}
		})
	}
}
