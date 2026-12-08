package metadatatest

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

func testRootAndResolve(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp, files := s.ControlPlane(), s.Files()
	sh, other := share("photos", "/photos"), share("docs", "/docs")
	must(t, errOf(CreateShare(ctx, cp, sh)))
	must(t, errOf(CreateShare(ctx, cp, other)))
	u, g := user("alice"), group("staff")
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))

	alice := entity.Identity{Principal: u.Principal, Groups: []entity.Principal{g.Principal}}
	if _, _, err := files.Root(ctx, alice, sh.ID); !isDenied(err) {
		t.Fatalf("Root with no grant: %v", err)
	}
	// A grant to a group the identity carries admits it.
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: g.Principal, Access: entity.AccessRead}, 0)))
	h, root, err := files.Root(ctx, alice, sh.ID)
	must(t, err)
	if !root.IsRoot() || root.ID != sh.Root || root.Number != 1 || root.Nlink != 0 || root.Validate() != nil {
		t.Fatalf("root %+v", root)
	}
	if id, err := files.Resolve(ctx, sh.ID, h); err != nil || id != sh.Root {
		t.Errorf("Resolve(root) = %v, %v", id, err)
	}
	if _, err := files.Resolve(ctx, other.ID, h); !errors.Is(err, entity.ErrWrongShare) {
		t.Errorf("Resolve in another share: %v", err)
	}
	for name, bad := range map[string]entity.Handle{
		"unknown file": entity.NewHandle(sh.ID, entity.NewFileID()),
		"truncated":    h[:len(h)-1],
		"empty":        nil,
	} {
		if _, err := files.Resolve(ctx, sh.ID, bad); !errors.Is(err, entity.ErrStale) {
			t.Errorf("%s: %v, want stale", name, err)
		}
	}
	if _, _, err := files.Root(ctx, alice, entity.NewShareID()); !merrs.IsNotFoundError(err) {
		t.Errorf("Root of a missing share: %v", err)
	}
}

// A share's create writes the owner, group and mode it names into its root,
// nobody's and DefaultRootMode when it names none; a mode beyond the
// permission bits is refused, and a later put of the share leaves the root
// as it is.
func testRootTakesCreateAttrs(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp, files := s.ControlPlane(), s.Files()
	u, g := user("alice"), group("staff")
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))
	const setgidMode, beyond = 0o2775, 0o10000
	bad := share("bad", "/bad")
	bad.RootMode = new(uint32(beyond))
	if _, err := CreateShare(ctx, cp, bad); !isCode(err, merrs.ErrInvalidArgument) {
		t.Errorf("create with root mode %o: %v, want %v", beyond, err, merrs.ErrInvalidArgument)
	}
	owned, plain := share("owned", "/owned"), share("plain", "/plain")
	owned.RootOwner, owned.RootGroup, owned.RootMode = u.Principal, g.Principal, new(uint32(setgidMode))
	gen, err := CreateShare(ctx, cp, owned)
	must(t, err)
	must(t, errOf(CreateShare(ctx, cp, plain)))
	owned.Name, owned.RootOwner, owned.RootMode = "renamed", entity.Principal{}, new(entity.DefaultRootMode)
	must(t, errOf(cp.PutShare(ctx, owned, gen)))
	for _, c := range []struct {
		sh           entity.Share
		owner, group entity.Principal
		mode         uint32
	}{{owned, u.Principal, g.Principal, setgidMode}, {plain, entity.Principal{}, entity.Principal{}, entity.DefaultRootMode}} {
		must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: c.sh.ID, Principal: entity.Everyone, Access: entity.AccessRead}, 0)))
		_, root, err := files.Root(ctx, entity.Identity{Principal: u.Principal}, c.sh.ID)
		must(t, err)
		if root.Owner != c.owner || root.Group != c.group || root.Mode != c.mode {
			t.Errorf("share %s's root: owner %v, group %v, mode %o; want %v, %v, %o", c.sh.Name, root.Owner, root.Group, root.Mode, c.owner, c.group, c.mode)
		}
	}
}

func isDenied(err error) bool {
	var se *merrs.StoreError
	return errors.As(err, &se) && se.Code == merrs.ErrAccessDenied
}
