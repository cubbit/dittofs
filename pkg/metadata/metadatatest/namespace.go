package metadatatest

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// shareNamespace is the namespace at the share's write generation, the one
// its new blocks are put in.
func shareNamespace(t testing.TB, s *metadata.Store, share entity.ShareID) entity.NamespaceID {
	t.Helper()
	sh, _, err := s.ControlPlane().Share(ctx, share)
	must(t, err)
	for _, g := range sh.Namespaces {
		if g.Generation == sh.Write {
			return g.Namespace
		}
	}
	t.Fatalf("share %v has no namespace at its write generation", share)
	return entity.NamespaceID{}
}

// fs is one share in a fresh store, with an administrator who may do
// anything and a handle on the share's root.
type fs struct {
	t     testing.TB
	s     *metadata.Store
	c     *kv.Counting
	share entity.Share
	admin entity.Identity
	root  entity.Handle
}

func newFS(t testing.TB, kvo Opener, fold entity.FoldRule) *fs {
	s, c := newStore(t, kvo)
	return setupFS(t, s, c, fold)
}

// newHeldFS is newFS over a store whose next Update can be held between its
// snapshot and its commit, on the given backend.
func newHeldFS(t *testing.T, b backend, fold entity.FoldRule) (*fs, *holding) {
	s, h := heldStore(t, b)
	return setupFS(t, s, nil, fold), h
}

func setupFS(t testing.TB, s *metadata.Store, c *kv.Counting, fold entity.FoldRule) *fs {
	sh := share("data", "/data")
	sh.Fold = fold
	return setupShareFS(t, s, c, sh)
}

// setupShareFS is setupFS creating sh, its bound settings as sh gives them.
func setupShareFS(t testing.TB, s *metadata.Store, c *kv.Counting, sh entity.Share) *fs {
	cp := s.ControlPlane()
	must(t, errOf(CreateShare(ctx, cp, sh)))
	admin := user("admin")
	must(t, errOf(cp.PutUser(ctx, admin, 0, entity.Alloc{})))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: admin.Principal, Access: entity.AccessAdmin}, 0)))
	id := entity.Identity{Principal: admin.Principal, Privileged: true}
	root, _, err := s.Files().Root(ctx, id, sh.ID)
	must(t, err)
	f := &fs{t: t, s: s, c: c, share: sh, admin: id, root: root}
	// Every case ends with the store's cross-record invariants holding. The
	// cleanup lets go of the store once it has checked it: the testing package
	// keeps a cleanup that has run reachable until the test ends, so a test
	// measuring its live heap would otherwise count the whole store.
	t.Cleanup(func() {
		checked := s
		s = nil
		if err := checked.Check(ctx); err != nil {
			t.Error(err)
		}
	})
	return f
}

// member makes a user with a grant on the share, in the given groups.
func (f *fs) member(name string, primary entity.Principal, groups ...entity.Principal) entity.Identity {
	f.t.Helper()
	cp := f.s.ControlPlane()
	u := user(name)
	u.Primary = primary
	must(f.t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(f.t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: u.Principal, Access: entity.AccessReadWrite}, 0)))
	for _, g := range groups {
		must(f.t, cp.AddMember(ctx, entity.Membership{Group: g, Member: u.Principal}))
	}
	return entity.Identity{Principal: u.Principal, Groups: groups}
}

func (f *fs) group(name string) entity.Principal {
	f.t.Helper()
	g := group(name)
	must(f.t, errOf(f.s.ControlPlane().PutGroup(ctx, g, 0, entity.Alloc{})))
	return g.Principal
}

func (f *fs) create(id entity.Identity, dir entity.Handle, name string, nf metadata.NewFile) (entity.Handle, entity.File) {
	f.t.Helper()
	h, file, err := f.s.Namespace().Create(ctx, id, dir, []byte(name), nf)
	must(f.t, err)
	return h, file
}

// wrote commits a write of n bytes at the start of h, as a flush does.
func (f *fs) wrote(h entity.Handle, n int64) {
	f.t.Helper()
	_, id, err := h.Parse()
	must(f.t, err)
	file, err := f.s.Files().Get(ctx, f.admin, h)
	must(f.t, err)
	failed, err := f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: f.share.ID, File: id,
		Ops: []metadata.PendingOp{{Version: entity.VersionOf(file.Version.Counter() + 1), Kind: metadata.OpWrite,
			Extent: entity.Extent{Length: n}, Mtime: time.Now(), Ctime: time.Now()}}}}, nil)
	must(f.t, err)
	must(f.t, failed[id])
}

// foldUsage folds every usage delta of the share's one shard: a fold takes
// as many as the backend's key budget allows.
func (f *fs) foldUsage() {
	f.t.Helper()
	for more := true; more; {
		var err error
		more, err = f.s.Capacity().FoldUsage(ctx, f.share.ID, 0)
		must(f.t, err)
	}
}

func regular(mode uint32) metadata.NewFile   { return metadata.Regular(mode) }
func directory(mode uint32) metadata.NewFile { return metadata.Dir(mode) }

func testCreateAndLookup(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	h, made := f.create(f.admin, f.root, "README", regular(0o644))
	if made.Nlink != 1 || made.Number < 2 || made.Owner != f.admin.Principal || made.Validate() != nil {
		t.Fatalf("created %+v", made)
	}
	gh, got, err := ns.Lookup(ctx, f.admin, f.root, []byte("README"))
	if err != nil || got.ID != made.ID || string(gh) != string(h) {
		t.Fatalf("Lookup = %+v, %v", got, err)
	}
	if _, _, err := ns.Lookup(ctx, f.admin, f.root, []byte("readme")); !merrs.IsNotFoundError(err) {
		t.Errorf("case-sensitive share found readme: %v", err)
	}
	// Named reads what Lookup reads, and a name naming nothing is no error.
	if _, named, found, err := ns.Named(ctx, f.root, []byte("README")); err != nil || !found || !reflect.DeepEqual(named, got) {
		t.Errorf("Named(README) = %+v, %v, %v; want %+v as Lookup read it", named, found, err, got)
	}
	if _, _, found, err := ns.Named(ctx, f.root, []byte("readme")); err != nil || found {
		t.Errorf("Named(readme) on a case-sensitive share found it: %v, %v", found, err)
	}
	if _, _, err := ns.Create(ctx, f.admin, f.root, []byte("README"), regular(0o644)); !merrs.IsAlreadyExistsError(err) {
		t.Errorf("second README: %v", err)
	}
	if _, _, err := ns.Create(ctx, f.admin, h, []byte("x"), regular(0o644)); err == nil {
		t.Error("created inside a regular file")
	}
	// A create takes the ID its caller drew, and refuses one in use.
	id := entity.NewFileID()
	nf := regular(0o644)
	nf.ID = id
	if _, drawn, err := ns.Create(ctx, f.admin, f.root, []byte("drawn"), nf); err != nil || drawn.ID != id {
		t.Errorf("a create naming its ID: %v, %v; want %v", drawn.ID, err, id)
	}
	nf.ID = made.ID
	if _, _, err := ns.Create(ctx, f.admin, f.root, []byte("again"), nf); !merrs.IsAlreadyExistsError(err) {
		t.Errorf("a create naming README's ID: %v, want it existing", err)
	}
	if _, _, err := ns.Create(ctx, f.admin, f.root, []byte("a/b"), regular(0o644)); !errors.Is(err, entity.ErrInvalidName) {
		t.Errorf("name with a slash: %v", err)
	}
	// The root's record is not rewritten by the create, but its version and
	// times move through the delta.
	before, _ := f.s.Files().Get(ctx, f.admin, f.root)
	f.create(f.admin, f.root, "other", regular(0o644))
	after, err := f.s.Files().Get(ctx, f.admin, f.root)
	must(t, err)
	if !before.Version.Less(after.Version) || after.Modify.Before(before.Modify) {
		t.Errorf("root version %d -> %d", before.Version.Counter(), after.Version.Counter())
	}
}

// RFC 7 §12.1's case row.
func testCaseInsensitiveShare(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	ns := f.s.Namespace()
	_, made := f.create(f.admin, f.root, "README", regular(0o644))
	if _, _, err := ns.Create(ctx, f.admin, f.root, []byte("readme"), regular(0o644)); !merrs.IsAlreadyExistsError(err) {
		t.Errorf("readme beside README: %v", err)
	}
	f.c.Take()
	_, got, err := ns.Lookup(ctx, f.admin, f.root, []byte("ReadMe"))
	if err != nil || got.ID != made.ID {
		t.Fatalf("Lookup(ReadMe) = %v, %v", got.ID, err)
	}
	// The directory, the share grant, the entry and the file: one entry key.
	// A privileged caller reads no ACL; any other reads the directory's.
	if n := f.c.Take(); n.Gets != 4 || n.Scanned != 0 {
		t.Errorf("Lookup read %+v", n)
	}
	if e, named, found, err := ns.Named(ctx, f.root, []byte("readme")); err != nil || !found || named.ID != made.ID || string(e.Name) != "README" {
		t.Errorf("Named(readme) = %q, %v, found %v, %v; want README's entry under its stored name", e.Name, named.ID, found, err)
	}
	// A windows share refuses names Windows clients cannot open.
	for _, name := range []string{"CON", "aux.txt", "a?b", "dir."} {
		if _, _, err := ns.Create(ctx, f.admin, f.root, []byte(name), regular(0o644)); !errors.Is(err, entity.ErrInvalidName) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// RFC 7 §12.1's owner and group at create, setgid for a non-member, and no
// group at all.
func testOwnerAndGroupAtCreate(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	primary, other, finance := f.group("users"), f.group("eng"), f.group("finance")
	alice := f.member("alice", primary, primary, other)
	carol := f.member("carol", entity.Principal{}) // no primary group, no groups
	accountant := f.member("acct", primary, finance)
	open := directory(0o777)
	pub, _ := f.create(f.admin, f.root, "pub", open)

	// NFS: the credential's group. SMB: none on the credential, so the
	// primary group.
	nfs := alice
	nfs.Group = other
	if _, file := f.create(nfs, pub, "nfs", regular(0o644)); file.Owner != alice.Principal || file.Group != other {
		t.Errorf("NFS create: owner %v group %v", file.Owner, file.Group)
	}
	if _, file := f.create(alice, pub, "smb", regular(0o644)); file.Group != primary {
		t.Errorf("SMB create: group %v, want the primary group", file.Group)
	}
	if _, file := f.create(carol, pub, "lone", regular(0o644)); file.Group != carol.Principal {
		t.Errorf("no group at all: group %v, want the creator's own principal", file.Group)
	}
	// Root and anonymous have a group of their own number, so a file one of them
	// makes holding no group shows gid 0 or 65534.
	for _, c := range []struct{ who, group entity.Principal }{{entity.RootPrincipal, entity.RootGroupPrincipal}, {entity.AnonymousPrincipal, entity.AnonymousGroupPrincipal}} {
		who := entity.Identity{Principal: c.who, Access: entity.AccessReadWrite}
		if _, file := f.create(who, pub, "by "+c.who.String(), regular(0o644)); file.Owner != c.who || file.Group != c.group {
			t.Errorf("a create by %v holding no group: owner %v, group %v, want itself and %v", c.who, file.Owner, file.Group, c.group)
		}
	}
	// A primary group marked deleted counts as none.
	gone := f.group("gone")
	dave := f.member("dave", gone)
	cp := f.s.ControlPlane()
	must(t, cp.DeleteGroup(ctx, gone, groupGeneration(t, cp, gone)))
	if _, file := f.create(dave, pub, "orphan", regular(0o644)); file.Group != dave.Principal {
		t.Errorf("create by a user whose primary group is marked: group %v, want the creator's own principal", file.Group)
	}

	// A setgid directory of group finance, mode 3777.
	drop, _ := f.create(f.admin, f.root, "drop", metadata.NewFile{Type: entity.Directory, Mode: 0o3777,
		Attrs: entity.Attrs{}.WithGroup(finance)})
	if _, file := f.create(alice, drop, "f", regular(0o2755)); file.Group != finance || file.Mode&entity.ModeSetgid != 0 {
		t.Errorf("non-member in a setgid dir: group %v mode %o", file.Group, file.Mode)
	}
	if _, file := f.create(accountant, drop, "g", regular(0o2755)); file.Group != finance || file.Mode&entity.ModeSetgid == 0 {
		t.Errorf("member in a setgid dir: group %v mode %o", file.Group, file.Mode)
	}
	if _, file := f.create(alice, drop, "sub", directory(0o755)); file.Group != finance || file.Mode&entity.ModeSetgid == 0 {
		t.Errorf("directory in a setgid dir: group %v mode %o", file.Group, file.Mode)
	}
	// A requested owner other than the caller needs privilege.
	if _, _, err := f.s.Namespace().Create(ctx, alice, pub, []byte("given"), metadata.NewFile{Type: entity.Regular,
		Attrs: entity.Attrs{}.WithOwner(carol.Principal)}); err == nil {
		t.Error("an unprivileged create gave its file away")
	}
	// The root is owned by nobody: only a privileged caller creates there.
	if _, _, err := f.s.Namespace().Create(ctx, alice, f.root, []byte("top"), regular(0o644)); !isDenied(err) {
		t.Errorf("create in the unowned root: %v", err)
	}
}

// RFC 7 §12.1's exclusive create row.
func testExclusiveCreate(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	ns := f.s.Namespace()
	excl := func(v string) metadata.NewFile {
		return metadata.NewFile{Type: entity.Regular, Mode: 0o644, Verifier: []byte(v)}
	}
	_, first := f.create(f.admin, f.root, "lock", excl("v1"))
	_, again, err := ns.Create(ctx, f.admin, f.root, []byte("lock"), excl("v1"))
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry with the same verifier: %v, %v", again.ID, err)
	}
	if _, _, err := ns.Create(ctx, f.admin, f.root, []byte("lock"), excl("v2")); !merrs.IsAlreadyExistsError(err) {
		t.Errorf("another verifier: %v", err)
	}
	if first.Modify.IsZero() || string(first.CreateVerifier) != "v1" {
		t.Errorf("verifier stored as %q, times %v", first.CreateVerifier, first.Modify)
	}
}

// RFC 7 §12.2: records written per create are constant in the directory's
// size, and none of them is the directory's record.
func testCreateCost(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldUpcase)
	f.create(f.admin, f.root, "warm", regular(0o644))
	for i := range 300 {
		f.c.Take()
		f.c.TakeReads()
		f.create(f.admin, f.root, "f"+string(rune('a'+i%26))+string(rune('a'+i/26)), regular(0o644))
		// The file, its entry, the directory's delta, the version-index
		// entries of the file and the delta, and the usage delta.
		if n := f.c.Take(); n.Sets != 6 || n.Deletes != 0 || n.Scanned != 0 {
			t.Fatalf("create %d wrote %+v", i, n)
		}
		if n := f.c.TakeReads(); n != 5 {
			t.Fatalf("create %d made %d reads, want 5", i, n)
		}
	}
}

func testGetAndGrant(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	h, made := f.create(f.admin, f.root, "x", regular(0o600))
	got, err := f.s.Files().Get(ctx, f.admin, h)
	if err != nil || got.ID != made.ID {
		t.Fatalf("Get = %v, %v", got.ID, err)
	}
	stranger := entity.Identity{Principal: entity.NewUser()}
	if _, err := f.s.Files().Get(ctx, stranger, h); !isDenied(err) {
		t.Errorf("Get with no grant: %v", err)
	}
	reader := f.member("reader", entity.Principal{})
	must(t, errOf(f.s.ControlPlane().SetGrant(ctx, entity.ShareGrant{Share: f.share.ID, Principal: reader.Principal, Access: entity.AccessRead}, grantVersion(t, f.s.ControlPlane(), f.share.ID, reader.Principal))))
	pub, _ := f.create(f.admin, f.root, "pub", directory(0o777))
	if _, _, err := f.s.Namespace().Create(ctx, reader, pub, []byte("y"), regular(0o644)); !isDenied(err) {
		t.Errorf("create under a read-only grant: %v", err)
	}
}

// A namespace call's error names the call, the directory and the name, and
// still answers the store's error checks.
func testOpError(t *testing.T, kvo Opener) {
	f := newFS(t, kvo, entity.FoldIdentity)
	_, err := f.s.Namespace().Unlink(ctx, f.admin, f.root, []byte("missing"), nil)
	var oe *metadata.OpError
	if !errors.As(err, &oe) || oe.Op != "unlink" || string(oe.Name) != "missing" || !bytes.Equal(oe.Dir, f.root) {
		t.Fatalf("unlink of a missing name: %#v", err)
	}
	if !merrs.IsNotFoundError(err) {
		t.Errorf("the wrapped error lost its code: %v", err)
	}
	if want := "unlink " + f.root.String() + `/"missing": `; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("message %q, want it to start %q", err.Error(), want)
	}
}
