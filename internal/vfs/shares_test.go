package vfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	identitysrv "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/identitymem"
	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/pseudofs"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

var (
	inLab   = netip.MustParseAddr("10.0.0.5")
	outside = netip.MustParseAddr("192.168.1.7")
)

// shares is a serving filesystem over the fixture's share "data" at /data, its
// control plane, and the users it is given.
type shares struct {
	*fixture
	cp    metadata.ControlPlane
	share entity.ShareID
}

func newShares(t *testing.T, events vfs.Events, audit func(vfs.ShareID) authz.Policy) *shares {
	t.Helper()
	return startShares(t, newFixture(t, events), audit)
}

// startShares starts f's filesystem, serving it until the test ends.
func startShares(t testing.TB, f *fixture, audit func(vfs.ShareID) authz.Policy) *shares {
	t.Helper()
	f.authz.Policy = audit
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Drain(context.Background())
		_ = f.Stop()
	})
	return &shares{fixture: f, cp: f.fs.Store.ControlPlane(), share: f.fs.Share.ID}
}

func (s *shares) must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// nextUID counts the uids user has handed out.
var nextUID atomic.Uint64

// user makes a user holding uid, or a fresh one no other call names when uid
// is empty, with access to share, and answers it.
func (s *shares) user(t testing.TB, name, uid string, share entity.ShareID, a entity.ShareAccess) entity.User {
	t.Helper()
	if uid == "" {
		uid = vfstest.UnclaimedUID(nextUID.Add(1))
	}
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: uid}, {Scheme: entity.SchemeSID, Value: "sid-" + uid}}}
	s.must(t, errOf(s.cp.PutUser(t.Context(), u, 0, entity.Alloc{})))
	s.must(t, errOf(s.cp.SetGrant(t.Context(), entity.ShareGrant{Share: share, Principal: u.Principal, Access: a}, 0)))
	return u
}

// userGeneration is the generation a write replacing or deleting user p
// expects.
func userGeneration(t testing.TB, st *metadata.Store, p entity.Principal) uint64 {
	t.Helper()
	u, err := st.Principals().User(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return u.Generation
}

// grantVersion, policyVersion and quotaVersion are the version a write
// replacing that record expects, zero when there is none.
func grantVersion(t *testing.T, cp metadata.ControlPlane, share entity.ShareID, p entity.Principal) uint64 {
	t.Helper()
	g, _, err := cp.ShareGrant(t.Context(), share, p)
	if err != nil {
		t.Fatal(err)
	}
	return g.Version
}

func policyVersion(t *testing.T, cp metadata.ControlPlane, share entity.ShareID) uint64 {
	t.Helper()
	p, err := cp.ExportPolicy(t.Context(), share)
	if err != nil {
		t.Fatal(err)
	}
	return p.Version
}

func quotaVersion(t *testing.T, cp metadata.ControlPlane, share entity.ShareID, target metadata.QuotaTarget) uint64 {
	t.Helper()
	for q, err := range cp.Quotas(t.Context(), share) {
		if err != nil {
			t.Fatal(err)
		}
		if q.Principal == target.Principal && q.Project == target.Project {
			return q.Version
		}
	}
	return 0
}

// addShare makes a share at path, bound in the engine, answering its ID.
func (s *shares) addShare(t testing.TB, name, path string) entity.ShareID {
	t.Helper()
	sh := entity.Share{ID: entity.NewShareID(), Name: name, Path: path, Root: entity.NewFileID()}
	s.must(t, errOf(metadatatest.CreateShare(t.Context(), s.cp, sh)))
	s.content.Bind(sh.ID)
	return sh.ID
}

// proven is a call proven by a ticket as p, from at, under NFSv4's profile,
// so its privilege counts on every call.
func proven(p entity.Principal, at netip.Addr) vfs.Call {
	return vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofTicket, Protection: vfs.ProtectionPrivacy, Evidence: vfs.Evidence{Principal: p}, Client: at}, Caps: vfs.NFSv4Caps}
}

// as is a call proven by a ticket as the user holding uid, from at. A
// proven caller is authenticated and holds its store groups, which a claimed
// one does not (see claimed), so a test of what a user may do as itself
// signs it in.
func (s *shares) as(t *testing.T, uid uint32, at netip.Addr) vfs.Call {
	t.Helper()
	p, err := s.fs.Store.Principals().ByProtocolID(t.Context(), entity.ProtocolID{Scheme: entity.SchemeUID, Value: strconv.FormatUint(uint64(uid), 10)})
	s.must(t, err)
	return proven(p, at)
}

// claimed is an AUTH_SYS call from at claiming uid, gid and gids, proving
// nothing, under NFSv3's profile, so a privileged claim counts on every call.
func claimed(at netip.Addr, uid, gid uint32, gids ...uint32) vfs.Call {
	return vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: uid, GID: gid, GIDs: gids}, Client: at}, Caps: vfs.NFSv3Caps}
}

// Root finds a share by path or by name, folded, answers its root, its path
// and the caller's maximal access there, and the zero ShareRef the pseudo-root.
func TestRootFindsAShareByPathOrName(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	for _, ref := range []vfs.ShareRef{{Path: "/data"}, {Name: "DATA"}} {
		h, info, err := s.Root(t.Context(), admin, ref)
		if err != nil || !bytes.Equal(h, s.fs.Root) || info.Name != "data" || info.Path != "/data" || info.MaximalAccess&entity.WriteData == 0 {
			t.Errorf("Root(%+v): %v, %+v, %v", ref, h, info, err)
		}
	}
	if _, _, err := s.Root(t.Context(), admin, vfs.ShareRef{Path: "/nope"}); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("Root of no share: %v", err)
	}
	if _, _, err := s.Root(t.Context(), admin, vfs.ShareRef{Path: "/data", Name: "data"}); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("Root naming a path and a name: %v", err)
	}
	h, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	if err != nil || !pseudofs.IsHandle(h) {
		t.Fatalf("the pseudo-root: %x, %v", h, err)
	}
	if f, err := s.GetAttr(t.Context(), admin, h); err != nil || f.Type != entity.Directory || f.Number == 0 {
		t.Errorf("GetAttr of the pseudo-root: %+v, %v", f, err)
	}
}

// A renamed share keeps serving the handles its clients hold, and a new
// Root needs the new name and path.
func TestARenamedShareKeepsItsHandles(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	h, _, err := s.Root(t.Context(), admin, vfs.ShareRef{Name: "data"})
	s.must(t, err)
	sh := s.fs.Share
	sh.Name, sh.Path = "media", "/media"
	s.must(t, errOf(s.cp.PutShare(t.Context(), sh, 1)))
	if _, err := s.StatFS(t.Context(), admin, h); err != nil {
		t.Errorf("a held handle after the rename: %v", err)
	}
	for _, ref := range []vfs.ShareRef{{Name: "data"}, {Path: "/data"}} {
		if _, _, err := s.Root(t.Context(), admin, ref); !errors.Is(err, vfs.ErrNotFound) {
			t.Errorf("Root(%+v) after the rename: %v", ref, err)
		}
	}
	for _, ref := range []vfs.ShareRef{{Name: "media"}, {Path: "/media"}} {
		if got, _, err := s.Root(t.Context(), admin, ref); err != nil || !bytes.Equal(got, h) {
			t.Errorf("Root(%+v) after the rename: %v, %v", ref, got, err)
		}
	}
}

// Every path a handle arrives by meets the same admission and the same
// grant: a held handle, Quota, Root by path, Root by name, and a walk from
// the pseudo-root.
func TestAdmissionOnEveryEntryPath(t *testing.T) {
	s := newShares(t, nil, nil)
	bob := s.user(t, "bob", "1000", s.share, entity.AccessReadWrite)
	stranger := s.user(t, "stranger", "", s.share, entity.AccessNone)
	s.must(t, errOf(s.cp.PutNetgroup(t.Context(), entity.Netgroup{Name: "lab", Members: []string{"10.0.0.0/24"}}, 0)))
	ctx := t.Context()
	paths := map[string]func(id vfs.Call) error{
		"held handle": func(id vfs.Call) error { _, err := s.StatFS(ctx, id, s.fs.Root); return err },
		"Quota": func(id vfs.Call) error {
			_, _, err := s.Quota(ctx, id, s.fs.Root, bob.Principal)
			return err
		},
		"Root by path": func(id vfs.Call) error {
			_, _, err := s.Root(ctx, id, vfs.ShareRef{Path: "/data"})
			return err
		},
		"Root by name": func(id vfs.Call) error {
			_, _, err := s.Root(ctx, id, vfs.ShareRef{Name: "data"})
			return err
		},
		"walk": func(id vfs.Call) error {
			root, _, err := s.Root(ctx, id, vfs.ShareRef{})
			if err != nil {
				return err
			}
			_, _, err = s.Lookup(ctx, id, root, []byte("data"))
			return err
		},
	}
	for _, c := range []struct {
		name   string
		policy entity.ExportPolicy
		state  entity.ShareState
		id     vfs.Call
		want   error
	}{
		{"admitted", entity.ExportPolicy{}, entity.ShareEnabled, proven(bob.Principal, inLab), nil},
		{"no grant", entity.ExportPolicy{}, entity.ShareEnabled, proven(stranger.Principal, inLab), vfs.ErrAccess},
		{"quiesced", entity.ExportPolicy{}, entity.ShareQuiesced, proven(bob.Principal, inLab), vfs.ErrDelay},
		{"proof", entity.ExportPolicy{MinProof: entity.ProofSecret}, entity.ShareEnabled, vfs.Call{Identity: vfs.Identity{Client: inLab}}, vfs.ErrWrongSecurity},
		{"kerberos only, NTLM", entity.ExportPolicy{MinProof: entity.ProofTicket}, entity.ShareEnabled,
			vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret, Protection: vfs.ProtectionPrivacy, Evidence: vfs.Evidence{Principal: bob.Principal}, Client: inLab}}, vfs.ErrWrongSecurity},
		{"krb5p", entity.ExportPolicy{MinProof: entity.ProofTicket, MinProtection: entity.ProtectionPrivacy}, entity.ShareEnabled,
			vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofTicket, Protection: vfs.ProtectionIntegrity, Evidence: vfs.Evidence{Principal: bob.Principal}, Client: inLab}}, vfs.ErrWrongSecurity},
		{"client rules", entity.ExportPolicy{Clients: []entity.ClientRule{{Match: entity.ClientMatch{Netgroup: "lab"}, Access: entity.AccessReadWrite}}},
			entity.ShareEnabled, proven(bob.Principal, outside), vfs.ErrAccess},
	} {
		c.policy.Share = s.share
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, c.policy, policyVersion(t, s.cp, c.policy.Share))))
		s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareEnabled, c.state))
		for name, call := range paths {
			if err := call(c.id); c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", c.name, name, err, c.want)
			}
		}
		s.must(t, s.cp.SetShareState(ctx, s.share, c.state, entity.ShareEnabled))
	}
}

// A caller squashed on one share and not on another is privileged on the
// second only, each share resolving it afresh.
func TestSquashIsEachSharesOwn(t *testing.T) {
	s := newShares(t, nil, nil)
	other := s.addShare(t, "other", "/other")
	s.must(t, errOf(s.cp.SetGrant(t.Context(), entity.ShareGrant{Share: other, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	nobody := s.user(t, "nobody", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.PutExportPolicy(t.Context(), entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll, Anonymous: nobody.Principal}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(t.Context(), entity.ExportPolicy{Share: other, Squash: entity.SquashNone}, 0)))
	admin := proven(s.fs.Admin.Principal, inLab)
	_, data, err := s.Root(t.Context(), admin, vfs.ShareRef{Path: "/data"})
	s.must(t, err)
	_, oth, err := s.Root(t.Context(), admin, vfs.ShareRef{Path: "/other"})
	s.must(t, err)
	if data.MaximalAccess&entity.WriteData != 0 {
		t.Errorf("the admin squashed on /data may write its 0755 root: %#x", data.MaximalAccess)
	}
	if oth.MaximalAccess&entity.WriteData == 0 {
		t.Errorf("the admin unsquashed on /other may not write its root: %#x", oth.MaximalAccess)
	}
}

// Admission resolves afresh on every call: a client removed from the share
// grant, or a user disabled, is refused on its next call with the handle it
// already holds.
func TestEveryCallResolvesAfresh(t *testing.T) {
	s := newShares(t, nil, nil)
	for _, c := range []struct {
		name   string
		revoke func(u entity.User)
	}{
		{"grant removed", func(u entity.User) {
			s.must(t, errOf(s.cp.SetGrant(t.Context(), entity.ShareGrant{Share: s.share, Principal: u.Principal, Access: entity.AccessNone}, grantVersion(t, s.cp, s.share, u.Principal))))
		}},
		{"disabled", func(u entity.User) {
			u.Disabled = true
			s.must(t, errOf(s.cp.PutUser(t.Context(), u, userGeneration(t, s.fs.Store, u.Principal), entity.Alloc{})))
		}},
	} {
		u := s.user(t, c.name, "", s.share, entity.AccessReadWrite)
		id := proven(u.Principal, inLab)
		h, _, err := s.Root(t.Context(), id, vfs.ShareRef{Path: "/data"})
		s.must(t, err)
		if _, err := s.StatFS(t.Context(), id, h); err != nil {
			t.Fatalf("%s: before: %v", c.name, err)
		}
		c.revoke(u)
		if _, err := s.StatFS(t.Context(), id, h); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s: the next call with the held handle answered %v", c.name, err)
		}
	}
}

// Admission runs before the handle is resolved: a client outside the
// share's netgroup is refused for a live handle and a dead one alike.
func TestAdmissionRunsBeforeTheHandleIsResolved(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.must(t, errOf(s.cp.PutNetgroup(ctx, entity.Netgroup{Name: "lab", Members: []string{"10.0.0.5"}}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share,
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{Netgroup: "lab"}, Access: entity.AccessReadWrite}}}, 0)))
	// An unlinked file is kept until its release, so the removed file's
	// handle is one whose file the store no longer holds.
	gone := entity.NewHandle(s.share, entity.NewFileID())
	for _, h := range []vfs.Handle{s.fs.Root, gone} {
		if _, err := s.StatFS(ctx, proven(s.fs.Admin.Principal, outside), h); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("outside the netgroup, StatFS(%v): %v", h, err)
		}
	}
	if _, err := s.StatFS(ctx, proven(s.fs.Admin.Principal, inLab), gone); !errors.Is(err, vfs.ErrStale) {
		t.Errorf("inside the netgroup, the removed file's handle: %v", err)
	}
}

// After a share-list change, concurrent calls rebuild the pseudo-filesystem
// once, not once each.
func TestOneCallRebuildsThePseudoFilesystem(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	_, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	s.must(t, err)
	s.addShare(t, "other", "/other")
	var builds atomic.Int32
	s.beforeBuild = func() {
		builds.Add(1)
		time.Sleep(20 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, _, err := s.Root(t.Context(), admin, vfs.ShareRef{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := builds.Load(); n != 1 {
		t.Errorf("8 calls after a share was added built the pseudo-filesystem %d times", n)
	}
}

// A call that finds the pseudo-filesystem built at the share list's version
// answers it at once, not behind another call's rebuild.
func TestTheBuiltPseudoFilesystemIsAnsweredWithoutARebuildsToken(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	_, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	s.must(t, err)

	built := s.pseudo.Load()

	s.build <- struct{}{} // a rebuild holds the token

	defer func() {
		<-s.build
	}()

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a call that waited for the token would answer this

	if got, err := s.treeAt(ctx, built.Version()); err != nil || got != built {
		t.Errorf("the tree at its own version, a rebuild holding the token: %p, %v; want %p",
			got, err, built)
	}
}

// A call waiting on another's rebuild of the pseudo-filesystem leaves when
// its context ends, though the rebuild is stuck.
func TestAWaitOnAStuckRebuildEndsWithTheContext(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	_, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	s.must(t, err)
	s.addShare(t, "other", "/other")
	entered, stuck := make(chan struct{}), make(chan struct{})
	s.beforeBuild = sync.OnceFunc(func() {
		close(entered)
		<-stuck
	})
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
		done <- err
	}()
	<-entered
	unstick := sync.OnceFunc(func() { close(stuck) })
	time.AfterFunc(2*time.Second, unstick) // so that a wait the context cannot end still ends
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.StatFS(ctx, admin, s.fs.Root); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Errorf("StatFS behind a stuck rebuild: %v after %v", err, time.Since(start))
	}
	unstick()
	s.must(t, <-done)
}

// A pseudo directory lists only what leads to a share the caller would be
// admitted to; a lookup reaches a refusing share's mount, and is refused
// there.
func TestThePseudoFilesystemListsWhatTheCallerReaches(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	secret := s.addShare(t, "secret", "/vault/secret")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: secret, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: secret,
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}}, 0)))
	names := func(at netip.Addr) []string {
		root, _, err := s.Root(ctx, proven(s.fs.Admin.Principal, at), vfs.ShareRef{})
		s.must(t, err)
		p, err := s.ReadDir(ctx, proven(s.fs.Admin.Principal, at), root, 0, 0, vfs.EntryHandle|vfs.EntryFile)
		s.must(t, err)
		var out []string
		for _, e := range p.Entries {
			out = append(out, string(e.Name))
		}
		slices.Sort(out)
		return out
	}
	if got := names(inLab); !slices.Equal(got, []string{"data", "vault"}) {
		t.Errorf("inside the rule: %v", got)
	}
	if got := names(outside); !slices.Equal(got, []string{"data"}) {
		t.Errorf("outside the rule: %v", got)
	}
	out := proven(s.fs.Admin.Principal, outside)
	root, _, _ := s.Root(ctx, out, vfs.ShareRef{})
	vault, _, err := s.Lookup(ctx, out, root, []byte("vault"))
	s.must(t, err)
	if _, _, err := s.Lookup(ctx, out, vault, []byte("secret")); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a lookup into the refusing share: %v", err)
	}
	p, err := s.ReadDir(ctx, proven(s.fs.Admin.Principal, inLab), root, 0, 1, vfs.EntryHandle)
	s.must(t, err)
	q, err := s.ReadDir(ctx, proven(s.fs.Admin.Principal, inLab), root, p.Next, 1, vfs.EntryHandle)
	s.must(t, err)
	if len(p.Entries) != 1 || p.EOF || len(q.Entries) != 1 || !q.EOF || bytes.Equal(p.Entries[0].Name, q.Entries[0].Name) {
		t.Errorf("two pages of one: %+v then %+v", p, q)
	}
}

// SecInfo answers the share's flavours for a caller its minimums refuse,
// and in a pseudo directory every flavour of the shares below.
func TestSecInfoAnswersTheRemedy(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share,
		Flavors: []entity.AuthFlavor{entity.FlavorKerberos}, MinProof: entity.ProofTicket, MinProtection: entity.ProtectionIntegrity}, 0)))
	other := s.addShare(t, "other", "/other")
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: other, Flavors: []entity.AuthFlavor{entity.FlavorSys}}, 0)))
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: other, Principal: bob.Principal, Access: entity.AccessReadWrite}, 0)))
	weak := vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofSecret, Evidence: vfs.Evidence{Principal: bob.Principal}, Client: inLab}}
	got, err := s.SecInfo(ctx, weak, s.fs.Root, []byte("x"))
	if want := []vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i}; err != nil || !slices.Equal(got, want) {
		t.Errorf("SecInfo in the share: %v, %v, want %v", got, err, want)
	}
	root, _, _ := s.Root(ctx, weak, vfs.ShareRef{})
	if got, err := s.SecInfo(ctx, weak, root, []byte("data")); err != nil || !slices.Equal(got, []vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i}) {
		t.Errorf("SecInfo of the mount: %v, %v", got, err)
	}
	if got, err := s.SecInfo(ctx, weak, root, []byte("..")); err != nil || len(got) != 3 {
		t.Errorf("SecInfo of the pseudo-root, above both: %v, %v", got, err)
	}
	s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareEnabled, entity.ShareQuiesced))
	if _, err := s.SecInfo(ctx, weak, s.fs.Root, []byte("x")); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("SecInfo in a quiesced share: %v", err)
	}
}

// ListShares lists every share the caller would be admitted to, by its name
// and path, a quiesced one included, and no hidden one nor one
// it holds no grant on; a quiesced share its client rules refuse
// is not listed, by ListShares or by the pseudo-filesystem. Asked for one
// share by name, in any case, it answers that share alone, or none for one it
// would not list.
func TestListSharesListsWhatTheCallerReaches(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	private := s.addShare(t, "admin$", "/admin")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: private, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	quiet := s.addShare(t, "quiet", "/quiet")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: quiet, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, s.cp.SetShareState(ctx, quiet, entity.ShareEnabled, entity.ShareQuiesced))
	hidden := s.addShare(t, "hidden", "/hidden")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: hidden, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: hidden, SMB: entity.SMBHidden}, 0)))
	s.addShare(t, "ungranted", "/ungranted")
	closed := s.addShare(t, "closed", "/closed")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: closed, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: closed,
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessNone}}}, 0)))
	admin := proven(s.fs.Admin.Principal, inLab)
	for _, paused := range []bool{false, true} {
		if paused {
			s.must(t, s.cp.SetShareState(ctx, closed, entity.ShareEnabled, entity.ShareQuiesced))
		}
		list, err := s.ListShares(ctx, admin, "")
		s.must(t, err)
		var got []string
		for _, i := range list {
			got = append(got, i.Name+" at "+i.Path)
		}
		slices.Sort(got)
		if !slices.Equal(got, []string{"data at /data", "quiet at /quiet"}) {
			t.Errorf("ListShares, the refusing share paused %v: %v", paused, got)
		}
		for name, want := range map[string]string{"data": "data", "DaTa": "data", "quiet": "quiet",
			"admin$": "", "hidden": "", "ungranted": "", "closed": "", "absent": "", "/data": ""} {
			reads := 0
			s.beforeShareRead = func() { reads++ }
			list, err := s.ListShares(ctx, admin, name)
			s.beforeShareRead = nil
			s.must(t, err)
			var got string
			for _, i := range list {
				got += i.Name
			}
			if got != want {
				t.Errorf("ListShares of %q, the refusing share paused %v: %q, want %q", name, paused, got, want)
			}
			if reads > 1 {
				t.Errorf("ListShares of %q admitted the call to %d shares, want the named one alone", name, reads)
			}
		}
		root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
		s.must(t, err)
		p, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle)
		s.must(t, err)
		for _, e := range p.Entries {
			if string(e.Name) == "closed" {
				t.Errorf("the pseudo-root lists the refusing share, paused %v, with handle %x", paused, e.Handle)
			}
		}
	}
}

// A share renamed between the name index's read and its own is not answered
// for the name it no longer has.
func TestListSharesOfAShareBeingRenamed(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	sh, _, err := s.cp.Share(ctx, s.share)
	s.must(t, err)
	sh.Name = "media"
	s.beforeShareRead = func() {
		s.beforeShareRead = nil
		s.must(t, errOf(s.cp.PutShare(ctx, sh, sh.Generation)))
	}
	admin := proven(s.fs.Admin.Principal, inLab)
	list, err := s.ListShares(ctx, admin, "data")
	if err != nil || len(list) != 0 {
		t.Errorf("ListShares of data, renamed media meanwhile: %+v, %v, want none", list, err)
	}
	if list, err = s.ListShares(ctx, admin, "media"); err != nil || len(list) != 1 {
		t.Errorf("ListShares of media, once renamed: %+v, %v, want it", list, err)
	}
}

// StatFS and Quota report the share's usage and quotas.
func TestStatFSAndQuotaReportTheShares(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.SetQuota(ctx, s.share, entity.Quota{Hard: entity.Limit{Bytes: 1 << 30}}, 0)))
	s.must(t, errOf(s.cp.SetQuota(ctx, s.share, entity.Quota{Principal: bob.Principal, Hard: entity.Limit{Files: 7}}, 0)))
	admin := proven(s.fs.Admin.Principal, inLab)
	s.fs.Create(t, s.fs.Admin, s.fs.Root, "f", metadata.Regular(0o644))
	info, err := s.StatFS(ctx, admin, s.fs.Root)
	if err != nil || info.Quota.Hard.Bytes != 1<<30 || info.Share != s.share || !info.Capabilities.CaseSensitive {
		t.Errorf("StatFS: %+v, %v", info, err)
	}
	if _, q, err := s.Quota(ctx, admin, s.fs.Root, bob.Principal); err != nil || q.Hard.Files != 7 {
		t.Errorf("bob's quota: %+v, %v", q, err)
	}
	if _, q, err := s.Quota(ctx, admin, s.fs.Root, s.fs.Admin.Principal); err != nil || !q.Unlimited() {
		t.Errorf("a principal with no quota: %+v, %v", q, err)
	}
}

// A Quota of the zero principal is the caller's own, as the share maps them:
// on a share that squashes every caller, its anonymous principal's, not that
// of the user who signed in. The installation's anonymous principal can be
// given none, and has none.
func TestTheZeroPrincipalsQuotaIsTheMappedCallers(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	nobody := s.user(t, "nobody", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.SetQuota(ctx, s.share, entity.Quota{Principal: bob.Principal, Hard: entity.Limit{Files: 7}}, 0)))
	s.must(t, errOf(s.cp.SetQuota(ctx, s.share, entity.Quota{Principal: nobody.Principal, Hard: entity.Limit{Files: 8}}, 0)))
	for _, c := range []struct {
		squash entity.Squash
		files  int64
	}{{entity.SquashNone, 7}, {entity.SquashAll, 8}} {
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: c.squash, Anonymous: nobody.Principal}, policyVersion(t, s.cp, s.share))))
		if _, q, err := s.Quota(ctx, proven(bob.Principal, inLab), s.fs.Root, vfs.Principal{}); err != nil || q.Hard.Files != c.files {
			t.Errorf("bob's own quota, squash %v: %+v, %v; want %d files", c.squash, q, err, c.files)
		}
	}
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll}, policyVersion(t, s.cp, s.share))))
	if u, q, err := s.Quota(ctx, proven(bob.Principal, inLab), s.fs.Root, vfs.Principal{}); err != nil || !q.Unlimited() || u != (vfs.Usage{}) {
		t.Errorf("the anonymous principal's quota: %+v, %+v, %v; want none", u, q, err)
	}
}

// Snapshots and MoveTarget answer none, after admission; without Deps.Auth
// and Deps.Names the Principals area refuses every call ErrUnavailable.
func TestTheStubsAnswerTheirPlaceholders(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	if got, err := s.Snapshots(ctx, proven(s.fs.Admin.Principal, inLab), s.fs.Root); err != nil || len(got) != 0 {
		t.Errorf("Snapshots: %v, %v", got, err)
	}
	if to, err := s.MoveTarget(ctx, proven(s.fs.Admin.Principal, inLab), s.fs.Root); err != nil || to.IsValid() {
		t.Errorf("MoveTarget: %v, %v", to, err)
	}
	s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareEnabled, entity.ShareQuiesced))
	if _, err := s.Snapshots(ctx, proven(s.fs.Admin.Principal, inLab), s.fs.Root); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("Snapshots in a quiesced share: %v", err)
	}
	if _, err := s.MoveTarget(ctx, proven(s.fs.Admin.Principal, inLab), s.fs.Root); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("MoveTarget in a quiesced share: %v", err)
	}
	_, e1 := s.SignIn(ctx, vfs.SignInStep{})
	_, e2 := s.Spell(ctx, s.fs.Admin.Principal, vfs.SchemeUID)
	_, e3 := s.Find(ctx, proven(s.fs.Admin.Principal, inLab), vfs.Spelling{})
	_, e4 := s.ServerNames(ctx)
	for i, err := range []error{e1, e2, e3, e4} {
		if !errors.Is(err, vfs.ErrUnavailable) {
			t.Errorf("Principals call %d (SignIn, Spell, Find, ServerNames) answered %v, want ErrUnavailable", i, err)
		}
	}
}

// findOpts passes every call through to the identity server and records the
// FindOpts each Find reached it with.
type findOpts struct {
	identity.Identities
	mu  sync.Mutex
	got []identity.FindOpts
}

func (n *findOpts) Find(ctx context.Context, sp identity.Spelling, o identity.FindOpts) (entity.Principal, error) {
	n.mu.Lock()
	n.got = append(n.got, o)
	n.mu.Unlock()
	return n.Identities.Find(ctx, sp, o)
}

// Spell and Find reach Deps.Names and answer what it answers; Find lets the
// directory mint only for a call proved by a secret or a ticket.
func TestSpellAndFindPassThroughToNames(t *testing.T) {
	store := metadatatest.NewFS(t, memKV)
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	names := &findOpts{Identities: srv}
	s := startShares(t, newFixtureOver(t, Deps{Names: names}, store), nil)
	ctx := t.Context()

	// Each answer is the identity server's own for the same call.
	wantSp, wantErr := srv.Spell(ctx, s.fs.Admin.Principal, vfs.SchemeUserName)
	if sp, got := s.Spell(ctx, s.fs.Admin.Principal, vfs.SchemeUserName); sp.Text != wantSp.Text || !errors.Is(got, wantErr) || errors.Is(got, errNoIdentity) {
		t.Errorf("Spell answered %+v, %v; want the identity server's %+v, %v", sp, got, wantSp, wantErr)
	}
	want, err := srv.Find(ctx, vfs.Spelling{Scheme: vfs.SchemeUID, Num: 100}, identity.FindOpts{})
	for _, tc := range []struct {
		proof vfs.ProofKind
		mint  bool
	}{
		{vfs.ProofNone, false},
		{vfs.ProofClaimed, false},
		{vfs.ProofSecret, true},
		{vfs.ProofTicket, true},
	} {
		names.got = nil
		c := vfs.Call{Identity: vfs.Identity{Proof: tc.proof, Evidence: vfs.Evidence{Principal: s.fs.Admin.Principal}, Client: inLab}}
		if p, got := s.Find(ctx, c, vfs.Spelling{Scheme: vfs.SchemeUID, Num: 100}); p != want || !errors.Is(got, err) || errors.Is(got, errNoIdentity) {
			t.Errorf("Find at proof %d answered %v, %v; want the identity server's %v, %v", tc.proof, p, got, want, err)
		}
		if len(names.got) != 1 || names.got[0].Mint != tc.mint {
			t.Errorf("Find at proof %d reached identity with %+v, want one call with Mint %v", tc.proof, names.got, tc.mint)
		}
	}
}

// SignIn reaches Deps.Auth and answers what it answers: a step naming no
// user is the identity server's own ErrInvalid, not errNoIdentity.
func TestSignInPassesThroughToAuth(t *testing.T) {
	store := metadatatest.NewFS(t, memKV)
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	s := startShares(t, newFixtureOver(t, Deps{Auth: srv}, store), nil)
	ctx := t.Context()
	step := vfs.SignInStep{NTLM: &identity.NTLMAuthenticate{}, Client: inLab}
	_, want := srv.SignIn(ctx, step)
	if _, got := s.SignIn(ctx, step); got == nil || want == nil || got.Error() != want.Error() || !errors.Is(got, vfs.ErrInvalid) {
		t.Errorf("SignIn of a step naming no user = %v, want the identity server's %v", got, want)
	}
}

// ServerNames reaches Deps.Auth and answers what it answers, the names of the
// State in force at each call. Catches names the filesystem kept, or passed on
// in part.
func TestServerNamesPassThroughToAuth(t *testing.T) {
	store := metadatatest.NewFS(t, memKV)
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0)),
		Hostname: func() (string, error) { return "nas01.lab.example", nil }})
	if err != nil {
		t.Fatal(err)
	}
	s := startShares(t, newFixtureOver(t, Deps{Auth: srv}, store), nil)
	for _, c := range []struct {
		joined bool
		want   identity.ServerNames
	}{
		{false, identity.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{true, identity.ServerNames{Computer: "FILER-2", Domain: "CORP", DNSComputer: "nas01.lab.example", DNSDomain: "corp.example", Joined: true}},
	} {
		if err := srv.Apply(identitysrv.State{
			Settings:  identitysrv.Settings{NetBIOSName: c.want.Computer, IDSource: identity.DefaultIDSource()},
			Directory: &directory.Record{Address: "ldaps://dc1.corp.example", Realm: "CORP.EXAMPLE", NetBIOSDomain: "CORP"},
			Join:      entity.MachineJoin{Joined: c.joined},
		}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ServerNames(t.Context()); err != nil || got != c.want {
			t.Errorf("ServerNames, joined %v = %+v, %v; want %+v", c.joined, got, err, c.want)
		}
	}
}

// Keyless reaches Deps.Auth, which records it, while the filesystem serves; a
// filesystem with no Deps.Auth drops it. Catches a setup never recorded.
func TestKeylessPassesThroughToAuth(t *testing.T) {
	store := metadatatest.NewFS(t, memKV)
	var log bytes.Buffer
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0)),
		Logons: identitysrv.LogLines(slog.New(slog.NewTextHandler(&log, nil)))})
	if err != nil {
		t.Fatal(err)
	}
	s := startShares(t, newFixtureOver(t, Deps{Auth: srv}, store), nil)
	s.Keyless(t.Context(), vfs.KeylessSetup{Outcome: vfs.KeylessGuest, Client: inLab})
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "outcome=guest") {
		t.Errorf("a guest session's setup is logged as %q, want one event of outcome guest", got)
	}
	startShares(t, newFixture(t, nil), nil).Keyless(t.Context(), vfs.KeylessSetup{})
}

// recorder is an event sink recording the access events it receives.
type recorder struct {
	mu  sync.Mutex
	got []vfs.AccessEvent
}

func (r *recorder) Quota(context.Context, vfs.QuotaEvent) {}
func (r *recorder) Access(_ context.Context, e vfs.AccessEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, e)
}

// A decision the share's audit policy selects reaches the node's sink before
// the call that made it answers, naming the client and the protocol label
// the call's context carries, and no label for a context without one: the
// filesystem keeps no queue in front of the sink. With no sink supplied, the
// null sink takes it.
func TestAnAuditedDecisionReachesTheSink(t *testing.T) {
	rec := &recorder{}
	audit := func(vfs.ShareID) authz.Policy { return authz.AuditDenials }
	s := newShares(t, rec, audit)
	runs := 0
	chmod := func(s *shares, ctx context.Context) error {
		runs++
		alice := s.user(t, fmt.Sprint("alice", runs), "", s.share, entity.AccessReadWrite)
		bob := s.user(t, fmt.Sprint("bob", runs), "", s.share, entity.AccessReadWrite)
		h := (&attrs{shares: s}).file(t, fmt.Sprint("f", runs), alice.Principal, 0o644)
		call := proven(bob.Principal, inLab)
		call = smbCall(call)
		call.Client = 7
		_, err := s.SetAttr(ctx, call, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)})
		return err
	}
	for _, err := range []error{chmod(s, vfs.WithProtocol(t.Context(), entity.ProtocolSMB)), chmod(s, t.Context())} {
		if !errors.Is(err, vfs.ErrPerm) {
			t.Fatalf("a chmod of another's file: %v, want ErrPerm", err)
		}
	}
	rec.mu.Lock()
	got := rec.got
	rec.mu.Unlock()
	if len(got) != 2 || got[0].Op != vfs.OpSetAttr || got[0].Allowed || got[0].Addr != inLab ||
		got[0].Client != 7 || got[0].Protocol.Label() != "smb" || got[1].Protocol.Label() != "none" {
		t.Errorf("the sink received %+v by the time SetAttr answered, want an smb event, then one labelled none", got)
	}

	if err := chmod(newShares(t, nil, audit), t.Context()); !errors.Is(err, vfs.ErrPerm) {
		t.Errorf("an audited refusal with no sink supplied: %v, want ErrPerm", err)
	}
}

// A squashed proven caller gains nothing from its own admin grant: only an
// unsquashed proven caller is admin, and privileged with it.
func TestOnlyAnUnsquashedProvenCallerIsAdmin(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	ops := s.user(t, "ops", "1500", s.share, entity.AccessAdmin)
	caller := func(id vfs.Call) authz.Caller {
		t.Helper()
		a, release, err := s.admit(ctx, id, s.share, 0)
		s.must(t, err)
		release()
		return a.caller
	}
	if c := caller(proven(ops.Principal, inLab)); !c.Admin || !c.Privileged || !c.Authenticated {
		t.Errorf("a proven admin: %+v", c.Identity)
	}
	rw := s.user(t, "rw", "1600", s.share, entity.AccessReadWrite)
	if c := caller(proven(rw.Principal, inLab)); c.Admin || c.Privileged || !c.Authenticated {
		t.Errorf("a proven read-write caller: %+v", c.Identity)
	}
	nobody := s.user(t, "nobody", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll, Anonymous: nobody.Principal}, 0)))
	c := caller(proven(ops.Principal, inLab))
	if c.Admin || c.Privileged || c.Authenticated || c.Principal != nobody.Principal || c.Mapped != ops.Principal {
		t.Errorf("a squashed proven admin: %+v, mapped %v", c.Identity, c.Mapped)
	}
}

// A proven caller's share grant is read for whom it signed in as, before
// the squash: on an all-squash share its own grant of none refuses it,
// whatever the anonymous principal's, and its own read-write admits it
// where the anonymous principal's is none. A grant to everyone admits a
// caller of either proof that no other grant names, and neither one whose
// grant is none.
func TestAProvenCallersGrantIsReadBeforeTheSquash(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	nobody := s.user(t, "nobody", "", s.share, entity.AccessReadWrite)
	eve := s.user(t, "eve", "", s.share, entity.AccessNone)
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll, Anonymous: nobody.Principal}, 0)))
	if _, _, err := s.Root(ctx, proven(eve.Principal, inLab), vfs.ShareRef{Path: "/data"}); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a proven caller granted none, through anonymous's read-write: %v", err)
	}
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: nobody.Principal, Access: entity.AccessNone}, grantVersion(t, s.cp, s.share, nobody.Principal))))
	if _, err := s.StatFS(ctx, proven(bob.Principal, inLab), s.fs.Root); err != nil {
		t.Errorf("a proven caller granted read-write, anonymous granted none: %v", err)
	}
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: entity.Everyone, Access: entity.AccessRead}, 0)))
	calls := map[string]vfs.Call{"proven": proven(eve.Principal, inLab), "anonymous": {Identity: vfs.Identity{Client: inLab}}}
	for name, c := range calls {
		if _, err := s.StatFS(ctx, c, s.fs.Root); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a %s caller granted none, everyone granted read: %v", name, err)
		}
	}
	s.must(t, s.cp.DeleteGrant(ctx, s.share, eve.Principal, grantVersion(t, s.cp, s.share, eve.Principal)))
	s.must(t, s.cp.DeleteGrant(ctx, s.share, nobody.Principal, grantVersion(t, s.cp, s.share, nobody.Principal)))
	for name, c := range calls {
		if _, err := s.StatFS(ctx, c, s.fs.Root); err != nil {
			t.Errorf("a %s caller with no grant, everyone granted read: %v", name, err)
		}
	}
}

// On a squashed share, a proven caller with no grant of its own is held to
// the widest of its groups' grants, read before the squash, though the
// anonymous principal it then acts as is granted none.
func TestAProvenCallersGroupGrantIsReadBeforeTheSquash(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	nobody := s.user(t, "nobody", "", s.share, entity.AccessNone)
	dan := s.user(t, "dan", "", s.share, entity.AccessNone)
	s.must(t, s.cp.DeleteGrant(ctx, s.share, dan.Principal, grantVersion(t, s.cp, s.share, dan.Principal)))
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff"}
	// A group holds a gid and a SID, so the store allocates both.
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{GID: true, RID: true, Range: entity.IDRange{Lo: 1_000_000, Hi: 1_999_999_999}})))
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: dan.Principal}))
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: staff.Principal, Access: entity.AccessReadWrite}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll, Anonymous: nobody.Principal}, 0)))
	if _, err := s.StatFS(ctx, proven(dan.Principal, inLab), s.fs.Root); err != nil {
		t.Errorf("a proven caller through its group's read-write, anonymous granted none: %v", err)
	}
}

// An anonymous caller is not authenticated: a share whose only grant names
// authenticated users refuses it, and admits a proven one.
func TestAnAnonymousCallerIsNotAuthenticated(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	carol := s.user(t, "carol", "4242", s.share, entity.AccessNone)
	s.must(t, s.cp.DeleteGrant(ctx, s.share, carol.Principal, grantVersion(t, s.cp, s.share, carol.Principal)))
	nobody := s.user(t, "nobody", "", s.share, entity.AccessNone)
	s.must(t, s.cp.DeleteGrant(ctx, s.share, nobody.Principal, grantVersion(t, s.cp, s.share, nobody.Principal)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Anonymous: nobody.Principal}, 0)))
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: entity.AuthenticatedUsers, Access: entity.AccessRead}, 0)))
	if _, err := s.StatFS(ctx, vfs.Call{Identity: vfs.Identity{Client: inLab}}, s.fs.Root); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("an anonymous caller took authenticated users' grant: %v", err)
	}
	if _, err := s.StatFS(ctx, proven(carol.Principal, inLab), s.fs.Root); err != nil {
		t.Errorf("a proven caller under authenticated users' grant: %v", err)
	}
}

// A proven principal holding no uid, such as a machine principal, acts as
// the share's anonymous principal with every flag false, whatever grants
// would reach it as itself, and keeps its own principal as the one it
// mapped to.
func TestAProvenPrincipalWithNoUIDIsAnonymous(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	nobody := s.user(t, "nobody", "", s.share, entity.AccessRead)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashNone, Anonymous: nobody.Principal}, 0)))
	host := entity.User{Principal: entity.NewUser(), Name: "host/build01.corp.example"}
	s.must(t, errOf(s.cp.PutUser(ctx, host, 0, entity.Alloc{})))
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: host.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: entity.AuthenticatedUsers, Access: entity.AccessReadWrite}, 0)))
	a, release, err := s.admit(ctx, proven(host.Principal, inLab), s.share, 0)
	s.must(t, err)
	release()
	if c := a.caller; c.Principal != nobody.Principal || c.Authenticated || c.Admin || c.Privileged || c.Mapped != host.Principal {
		t.Errorf("a proven principal with no uid: %+v, mapped %v", c.Identity, c.Mapped)
	}
}

// A machine principal deleted or disabled is refused as a user is: admission
// does not admit it as the share's anonymous principal, and Mapped, which a
// call naming no share acts through, refuses it too.
func TestADeletedOrDisabledMachineIsRefused(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	nobody := s.user(t, "nobody", "", s.share, entity.AccessRead)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashNone, Anonymous: nobody.Principal}, 0)))
	for i, c := range []struct {
		name   string
		revoke func(m entity.User)
	}{
		{"deleted", func(m entity.User) {
			s.must(t, s.cp.DeleteUser(ctx, m.Principal, userGeneration(t, s.fs.Store, m.Principal)))
		}},
		{"disabled", func(m entity.User) {
			m.Disabled = true
			s.must(t, errOf(s.cp.PutUser(ctx, m, userGeneration(t, s.fs.Store, m.Principal), entity.Alloc{})))
		}},
	} {
		m := entity.User{Principal: entity.Principal{Kind: entity.PrincipalMachine, ID: entity.NewPrincipalID()},
			IDs: entity.ProtocolIDs{{Scheme: entity.SchemeKerberos, Value: "host/build0" + strconv.Itoa(i) + ".corp.example@CORP.EXAMPLE"}}}
		s.must(t, errOf(s.cp.PutUser(ctx, m, 0, entity.Alloc{})))
		id := proven(m.Principal, inLab)
		a, release, err := s.admit(ctx, id, s.share, 0)
		if err != nil {
			t.Fatalf("%s: a live machine before: %v", c.name, err)
		}
		release()
		if a.caller.Principal != nobody.Principal {
			t.Fatalf("%s: a live machine acts as %v, want the anonymous %v", c.name, a.caller.Principal, nobody.Principal)
		}
		c.revoke(m)
		if _, _, err := s.admit(ctx, id, s.share, 0); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s machine: admission on a share with an anonymous principal answered %v, want ErrAccess", c.name, err)
		}
		if who, err := s.who(ctx, id, 0); !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s machine: the caller naming no share = %v, %v; want ErrAccess", c.name, who.Principal, err)
		}
	}
}

// A share lists only the flavours its minimums admit.
func TestFlavorsListWhatTheMinimumsAdmit(t *testing.T) {
	both := []entity.AuthFlavor{entity.FlavorSys, entity.FlavorKerberos}
	for _, c := range []struct {
		p    entity.ExportPolicy
		list []vfs.AuthFlavor
	}{
		{entity.ExportPolicy{},
			[]vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5, vfs.FlavorNone}},
		{entity.ExportPolicy{Flavors: both},
			[]vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}},
		{entity.ExportPolicy{MinProof: entity.ProofClaimed},
			[]vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}},
		{entity.ExportPolicy{MinProof: entity.ProofSecret},
			[]vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}},
		{entity.ExportPolicy{Flavors: both, MinProof: entity.ProofTicket, MinProtection: entity.ProtectionIntegrity},
			[]vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i}},
		{entity.ExportPolicy{MinProof: entity.ProofTicket, MinProtection: entity.ProtectionPrivacy},
			[]vfs.AuthFlavor{vfs.FlavorKrb5p}},
	} {
		if got := flavors(c.p); !slices.Equal(got, c.list) {
			t.Errorf("flavors(%+v): %v; want %v", c.p, got, c.list)
		}
	}
}

// A client rule, or the share's policy, narrowing a caller to read-only
// takes every write right from it at the filesystem, whatever its grant, and
// names itself as the cause, so the store answers a write read-only.
func TestAReadOnlyClientRuleNarrowsWrites(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	lab := []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessRead}}
	for _, c := range []struct {
		name string
		p    entity.ExportPolicy
		want entity.ReadOnlyCause
	}{
		{"client rule", entity.ExportPolicy{Clients: lab}, entity.NarrowedByClient},
		{"share", entity.ExportPolicy{ReadOnly: true}, entity.NarrowedByShare},
		{"both", entity.ExportPolicy{ReadOnly: true, Clients: lab}, entity.NarrowedByShare},
		{"neither", entity.ExportPolicy{}, entity.NotNarrowed},
	} {
		c.p.Share = s.share
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, c.p, policyVersion(t, s.cp, c.p.Share))))
		_, info, err := s.Root(ctx, proven(s.fs.Admin.Principal, inLab), vfs.ShareRef{Path: "/data"})
		s.must(t, err)
		if writes := info.MaximalAccess&entity.WriteData != 0; writes != (c.want == entity.NotNarrowed) || info.MaximalAccess&entity.ReadData == 0 {
			t.Errorf("%s: an admin's maximal access %#x", c.name, info.MaximalAccess)
		}
		a, release, err := s.admit(ctx, proven(s.fs.Admin.Principal, inLab), s.share, 0)
		s.must(t, err)
		release()
		if a.caller.ReadOnly != c.want {
			t.Errorf("%s: narrowed by %v, want %v", c.name, a.caller.ReadOnly, c.want)
		}
	}
}

// A join with no call counted answers at once; a call counted before the
// share's state is read holds a removal's join, though its read comes after
// the mark and refuses it.
func TestAJoinWaitsForACallCountedBeforeItsShareRead(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	if err := s.JoinShare(ctx, s.share); err != nil {
		t.Errorf("a join with no call counted: %v", err)
	}
	counted, proceed := make(chan struct{}), make(chan struct{})
	s.beforeShareRead = func() {
		close(counted)
		<-proceed
	}
	answered := make(chan error)
	go func() {
		_, err := s.StatFS(context.Background(), admin, s.fs.Root)
		answered <- err
	}()
	<-counted
	s.beforeShareRead = nil
	s.must(t, s.cp.DeleteShare(ctx, s.share, entity.SnapshotsRefuse, 1))
	joined := make(chan error)
	go func() { joined <- s.JoinShare(context.Background(), s.share) }()
	select {
	case err := <-joined:
		t.Errorf("the join returned with a call counted and not answered: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(proceed)
	if err := <-answered; !errors.Is(err, vfs.ErrStale) {
		t.Errorf("the call reading the share after the mark: %v", err)
	}
	select {
	case err := <-joined:
		if err != nil {
			t.Errorf("the join: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("the join never returned")
	}
}

// SecInfo at a share's mount refuses a client the share's rules refuse, as
// SecInfo inside it does, and a pseudo directory above lists no flavour of
// that share.
func TestSecInfoAtAMountRunsTheClientRules(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Flavors: []entity.AuthFlavor{entity.FlavorKerberos},
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}}, 0)))
	vault := s.addShare(t, "secret", "/vault/secret")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: vault, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: vault, Flavors: []entity.AuthFlavor{entity.FlavorKerberos},
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}}, 0)))
	out := proven(s.fs.Admin.Principal, outside)
	root, _, _ := s.Root(ctx, out, vfs.ShareRef{})
	if got, err := s.SecInfo(ctx, out, root, []byte("data")); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("SecInfo at the mount of a share refusing the client: %v, %v", got, err)
	}
	if got, err := s.SecInfo(ctx, out, root, []byte("vault")); err != nil || len(got) != 0 {
		t.Errorf("SecInfo above only a share refusing the client: %v, %v", got, err)
	}
	if got, err := s.SecInfo(ctx, proven(s.fs.Admin.Principal, inLab), root, []byte("vault")); err != nil || len(got) != 3 {
		t.Errorf("SecInfo above a share admitting the client: %v, %v", got, err)
	}
}

// SecInfo on a pseudo directory above two shares leaves out the flavours of
// the one whose client rules refuse the caller and still lists the other's;
// a caller both admit gets both shares' flavours (RFC 21 §7.4).
func TestSecInfoAboveTwoSharesLeavesOutTheOneRefusingTheClient(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.mountShare(t, entity.Share{Name: "open", Path: "/lab/open"}, entity.ExportPolicy{Flavors: []entity.AuthFlavor{entity.FlavorKerberos}})
	s.mountShare(t, entity.Share{Name: "closed", Path: "/lab/closed"}, entity.ExportPolicy{Flavors: []entity.AuthFlavor{entity.FlavorSys},
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}})
	krb := []vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}
	for _, c := range []struct {
		what string
		at   netip.Addr
		want []vfs.AuthFlavor
	}{
		{"a client the closed share's rules refuse", outside, krb},
		{"a client both shares admit", inLab, append([]vfs.AuthFlavor{vfs.FlavorSys}, krb...)},
	} {
		call := proven(s.fs.Admin.Principal, c.at)
		root, _, err := s.Root(ctx, call, vfs.ShareRef{})
		s.must(t, err)
		if got, err := s.SecInfo(ctx, call, root, []byte("lab")); err != nil || !sameSet(got, c.want) {
			t.Errorf(`SecInfo of "lab" for %s: %v, %v; want %v in any order`, c.what, got, err, c.want)
		}
	}
}

// A cursor past every entry of a pseudo directory lists nothing, the last
// cursor a uint64 holds included.
func TestAPseudoCursorPastTheEndListsNothing(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	root, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	s.must(t, err)
	p, err := s.ReadDir(t.Context(), admin, root, vfs.Cursor(^uint64(0)), 0, vfs.EntryHandle)
	if err != nil || len(p.Entries) != 0 || !p.EOF {
		t.Errorf("a listing from the last cursor: %+v, %v", p, err)
	}
}

// A paused share's mount is listed whatever the listing asks of its
// entries, as its pseudo directory, handle and attributes both, and only to
// a caller its grants admit; Lookup of the name answers ErrDelay, and once
// the share resumes the listing's handle is Lookup's, the share's root.
func TestAPausedSharesMountIsListedWhateverIsAsked(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareEnabled, entity.ShareQuiesced))
	h, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle)
	s.must(t, err)
	f, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle|vfs.EntryFile)
	s.must(t, err)
	if len(h.Entries) != 1 || len(f.Entries) != 1 || f.Entries[0].File == nil || f.Entries[0].File.Type != entity.Directory {
		t.Fatalf("the paused share's mount: %+v by handle, %+v with attributes", h.Entries, f.Entries)
	}
	e := f.Entries[0]
	if !bytes.Equal(h.Entries[0].Handle, e.Handle) {
		t.Errorf("the paused mount's handle: %x by handle, %x with attributes, want one", h.Entries[0].Handle, e.Handle)
	}
	got, err := s.GetAttr(ctx, admin, e.Handle)
	if err != nil || got.ID != e.File.ID || got.Number != e.File.Number || got.Number != e.Number {
		t.Errorf("GetAttr of the paused mount's listed handle: id %x number %d, %v; want the listed id %x and number %d (entry number %d)",
			got.ID, got.Number, err, e.File.ID, e.File.Number, e.Number)
	}
	if _, _, err := s.Lookup(ctx, admin, root, e.Name); !errors.Is(err, vfs.ErrDelay) {
		t.Errorf("Lookup of the paused mount: %v, want ErrDelay", err)
	}
	stranger := s.user(t, "stranger", "", s.share, entity.AccessNone)
	if p, err := s.ReadDir(ctx, proven(stranger.Principal, inLab), root, 0, 0, vfs.EntryHandle); err != nil || len(p.Entries) != 0 {
		t.Errorf("the paused share's mount, to a caller with no grant on it: %+v, %v", p.Entries, err)
	}
	s.must(t, s.cp.SetShareState(ctx, s.share, entity.ShareQuiesced, entity.ShareEnabled))
	looked, _, err := s.Lookup(ctx, admin, root, e.Name)
	s.must(t, err)
	if p, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle); err != nil || len(p.Entries) != 1 || !bytes.Equal(p.Entries[0].Handle, looked) {
		t.Errorf("the resumed mount's listed handle: %+v, %v; want Lookup's %x", p.Entries, err, looked)
	}
}

// A share's mount lists as a directory with its pseudo directory's number, the
// file id it is mounted on, whether or not the listing asks for the share root's
// File.
func TestAMountListsWithItsPseudoNumber(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	h, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle)
	s.must(t, err)
	f, err := s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle|vfs.EntryFile)
	s.must(t, err)
	if len(h.Entries) != 1 || len(f.Entries) != 1 {
		t.Fatalf("the share's mount: %+v by handle, %+v with attributes", h.Entries, f.Entries)
	}
	if a, b := h.Entries[0].Number, f.Entries[0].Number; a == 0 || a != b {
		t.Errorf("the mount numbered %d by handle and %d with attributes, want one non-zero number", a, b)
	}
	if a, b := h.Entries[0].Type, f.Entries[0].Type; a != entity.Directory || b != entity.Directory {
		t.Errorf("the mount's type is %v by handle and %v with attributes, want a directory's", a, b)
	}
}

// A share with no stored policy makes a caller proving nothing the anonymous
// principal, and a policy naming no anonymous principal names it too:
// neither an anonymous nor a squashed caller acts as the zero principal,
// which owns every share's root.
func TestANewShareSquashesToAnonymous(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	fresh := s.addShare(t, "fresh", "/fresh")
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: fresh, Principal: entity.Everyone, Access: entity.AccessRead}, 0)))
	a, release, err := s.admit(ctx, vfs.Call{Identity: vfs.Identity{Client: inLab}}, fresh, 0)
	s.must(t, err)
	release()
	if a.caller.Privileged || a.caller.Principal != entity.AnonymousPrincipal {
		t.Errorf("an anonymous caller on a share with no policy: privileged %v, acting as %v", a.caller.Privileged, a.caller.Principal)
	}
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll}, 0)))
	_, info, err := s.Root(ctx, proven(bob.Principal, inLab), vfs.ShareRef{Path: "/data"})
	if err != nil || info.MaximalAccess&(entity.WriteData|entity.WriteACL) != 0 {
		t.Errorf("bob squashed under a policy naming no anonymous principal: maximal access %#x, %v", info.MaximalAccess, err)
	}
}

// A squashed caller carries no group of the principal it replaced, and its
// anonymous principal deleted refuses every call it would serve, even one
// whose own grant would admit it.
func TestASquashedCallerIsTheAnonymousPrincipalOnly(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: "1000"}, {Scheme: entity.SchemeSID, Value: "sid-staff"}}}
	s.must(t, errOf(s.cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: s.share, Principal: staff.Principal, Access: entity.AccessReadWrite}, 0)))
	bob := s.user(t, "bob", "1000", s.share, entity.AccessReadWrite)
	s.must(t, s.cp.AddMember(ctx, entity.Membership{Group: staff.Principal, Member: bob.Principal}))
	nobody := s.user(t, "nobody", "", s.share, entity.AccessRead)
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, Squash: entity.SquashAll, Anonymous: nobody.Principal}, 0)))
	a, release, err := s.admit(ctx, proven(bob.Principal, inLab), s.share, 0)
	s.must(t, err)
	release()
	if a.caller.Principal != nobody.Principal || a.caller.InGroup(staff.Principal) {
		t.Errorf("a squashed caller: acting as %v, group %v, groups %v", a.caller.Principal, a.caller.Group, a.caller.Groups)
	}
	s.must(t, s.cp.DeleteUser(ctx, nobody.Principal, userGeneration(t, s.fs.Store, nobody.Principal)))
	if _, err := s.StatFS(ctx, proven(bob.Principal, inLab), s.fs.Root); !errors.Is(err, vfs.ErrAccess) {
		t.Errorf("a proven caller, granted read-write, squashed to a deleted anonymous principal: %v", err)
	}
}

// A share's root reports no right beyond the fourteen entry rights as an
// admin's maximal access.
func TestMaximalAccessIsEntryRightsOnly(t *testing.T) {
	s := newShares(t, nil, nil)
	_, info, err := s.Root(t.Context(), proven(s.fs.Admin.Principal, inLab), vfs.ShareRef{Path: "/data"})
	if err != nil || info.MaximalAccess != entity.EntryRights {
		t.Errorf("an admin's maximal access: %#x, %v; want %#x", info.MaximalAccess, err, entity.EntryRights)
	}
}

// A write a read-only share refuses reaches the caller as ErrReadOnly, and
// one a read grant refuses as ErrAccess, as a write call decides it.
func TestANarrowedWriteIsErrReadOnly(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	reader := s.user(t, "reader", "", s.share, entity.AccessRead)
	for _, c := range []struct {
		readOnly bool
		who      entity.Principal
		want     error
	}{{true, s.fs.Admin.Principal, vfs.ErrReadOnly}, {false, reader.Principal, vfs.ErrAccess}} {
		s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: s.share, ReadOnly: c.readOnly}, policyVersion(t, s.cp, s.share))))
		a, release, err := s.admit(ctx, proven(c.who, inLab), s.share, 0)
		s.must(t, err)
		err = storeErr(s.authz.Decide(ctx, a.caller, vfs.OpWrite, a.root(), nil, nil, entity.WriteData))
		release()
		if !errors.Is(err, c.want) || c.want == vfs.ErrReadOnly && errors.Is(err, vfs.ErrAccess) {
			t.Errorf("a write by %v: %v, want %v", c.who, err, c.want)
		}
	}
}

// The pseudo-filesystem lists the same shares whatever a listing asks of
// its entries: a mount whose crossing the caller is refused is left out
// either way.
func TestAPseudoListingIsTheSameWhateverIsAsked(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	eve := proven(s.user(t, "eve", "", s.share, entity.AccessNone).Principal, inLab)
	root, _, err := s.Root(ctx, eve, vfs.ShareRef{})
	s.must(t, err)
	for _, want := range []vfs.EntryFields{vfs.EntryHandle, vfs.EntryHandle | vfs.EntryFile, 0} {
		if p, err := s.ReadDir(ctx, eve, root, 0, 0, want); err != nil || len(p.Entries) != 0 {
			t.Errorf("listing asking %v for a caller the share grant refuses: %+v, %v", want, p.Entries, err)
		}
	}
}

// Crossing from the pseudo-filesystem into a share is decided through the
// audited chokepoint, by a lookup and by either listing alike.
func TestCrossingIntoAShareIsAudited(t *testing.T) {
	rec := &recorder{}
	s := newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditAll })
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	_, _, err = s.Lookup(ctx, admin, root, []byte("data"))
	s.must(t, err)
	_, err = s.ReadDir(ctx, admin, root, 0, 0, vfs.EntryHandle)
	s.must(t, err)
	_, err = s.LookupEntry(ctx, admin, root, []byte("data"), vfs.EntryHandle)
	s.must(t, err)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var ops []vfs.Op
	for _, e := range rec.got {
		if e.Share == s.share && string(e.Name) == "data" && e.Allowed {
			ops = append(ops, e.Op)
		}
	}
	if !slices.Equal(ops, []vfs.Op{vfs.OpLookup, vfs.OpReadDir, vfs.OpLookupEntry}) {
		t.Errorf("the crossings audited: %v, want a lookup, a listing and a listing of one name", ops)
	}
}

// Listing a share's directory is decided through the audited chokepoint, a
// page and one name alike.
func TestListingAShareIsAudited(t *testing.T) {
	rec := &recorder{}
	s := newShares(t, rec, func(vfs.ShareID) authz.Policy { return authz.AuditAll })
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	s.must(t, errOf(s.ReadDir(ctx, admin, s.fs.Root, 0, 0, 0)))
	if _, err := s.LookupEntry(ctx, admin, s.fs.Root, []byte("missing"), 0); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatal(err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var ops []vfs.Op
	var names []string
	for _, e := range rec.got {
		if e.Want == entity.ListDirectory && e.Allowed {
			ops, names = append(ops, e.Op), append(names, string(e.Name))
		}
	}
	if want := []vfs.Op{vfs.OpReadDir, vfs.OpLookupEntry}; !slices.Equal(ops, want) {
		t.Errorf("the listings audited: %v, want %v", ops, want)
	}
	if want := []string{"", "missing"}; !slices.Equal(names, want) {
		t.Errorf("the names audited: %q, want %q", names, want)
	}
}

// failKV fails the next View once armed: a store failing a read. With fails
// set, a View or an Update fails with what fails answers for it, update set
// for an Update.
type failKV struct {
	kv.KV
	mu    sync.Mutex
	err   error
	fails func(update bool) error
}

func (f *failKV) arm(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }

// failing sets fails.
func (f *failKV) failing(fails func(update bool) error) { f.mu.Lock(); f.fails = fails; f.mu.Unlock() }

func (f *failKV) View(ctx context.Context, fn func(kv.Reader) error) error {
	f.mu.Lock()
	err := f.err
	f.err = nil
	if f.fails != nil && err == nil {
		err = f.fails(false)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.KV.View(ctx, fn)
}

func (f *failKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	f.mu.Lock()
	var err error
	if f.fails != nil {
		err = f.fails(true)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.KV.Update(ctx, fn)
}

// A listing fails when a share's read fails, a store failure, an inconsistency
// or a conflict that outlasted the call alike, rather than leaving the share out
// or listing it as a paused one is listed.
func TestAListingFailsWithTheStore(t *testing.T) {
	db := &failKV{}
	fx := metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db.KV = memKV(tb); return db })
	clock := sim.NewTestClock(time.Unix(0, 0))
	tab, err := openstate.New(openstate.Deps{Records: fx.Store, Clients: fx.Store.Clients(), Opens: fx.Store.Opens(), Entries: fx.Store.Namespace(), Node: entity.NodeID{15: 1}, Clock: clock, Rand: rand.Reader})
	s, err2 := New(Deps{Meta: fx.Store, Open: tab, Engine: contentOver(clock, fx.Store, fx.Share.ID), Identity: identitymem.New(t, fx.Store)})
	if err = errors.Join(err, err2); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tab.Start(t.Context(), s, s.Admission), s.Start(t.Context())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Drain(context.Background()); _ = s.Stop(); tab.Stop() })
	admin := proven(fx.Admin.Principal, inLab)
	root, _, err := s.Root(t.Context(), admin, vfs.ShareRef{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		inject error
		want   error
	}{
		{errors.New("disk gone"), vfs.ErrUnavailable},
		{metadata.ErrInconsistent, vfs.ErrInconsistent},
		{errors.Join(kv.ErrConflict, context.DeadlineExceeded), &vfs.Delay{Cause: vfs.DelayConflict}},
	} {
		s.beforeShareRead = func() { db.arm(c.inject) }
		got, err := s.ListShares(t.Context(), admin, "")
		if !errors.Is(err, c.want) || len(got) != 0 {
			t.Errorf("ListShares with a share's read failing %v: %d shares, %v", c.inject, len(got), err)
		}
		if got, err = s.ListShares(t.Context(), admin, "data"); !errors.Is(err, c.want) || len(got) != 0 {
			t.Errorf("ListShares of one share with its read failing %v: %d shares, %v, want %v", c.inject, len(got), err, c.want)
		}
		s.beforeShareRead = nil
		db.arm(c.inject)
		if _, err = s.ListShares(t.Context(), admin, "data"); !errors.Is(err, c.want) {
			t.Errorf("ListShares of one share with the name index failing %v: %v, want %v", c.inject, err, c.want)
		}
		db.arm(c.inject)
		if list, err := s.ListShares(t.Context(), admin, strings.Repeat("a", entity.MaxShareName+1)); err != nil || len(list) != 0 {
			t.Errorf("ListShares of a name too long for a share: %v, %v, want none and the store not read", list, err)
		}
		db.arm(nil)
		s.beforeShareRead = func() { db.arm(c.inject) }
		page, err := s.ReadDir(t.Context(), admin, root, 0, 0, vfs.EntryHandle)
		if !errors.Is(err, c.want) || len(page.Entries) != 0 {
			t.Errorf("ReadDir with a share's read failing %v: %d entries, %v", c.inject, len(page.Entries), err)
		}
	}
}

// errOf is a write's error alone, its returned generation dropped.
func errOf[T any](_ T, err error) error { return err }

// mountShare creates sh with a fresh ID and root, bound in the engine, the
// fixture's administrator holding every right on it and p, its Share set, as
// its export policy, and answers its ID and its root's handle. A share that
// names no namespace gets one of its own.
func (s *shares) mountShare(t *testing.T, sh entity.Share, p entity.ExportPolicy) (entity.ShareID, vfs.Handle) {
	t.Helper()
	ctx := t.Context()
	sh.ID, sh.Root = entity.NewShareID(), entity.NewFileID()
	if len(sh.Namespaces) > 0 {
		s.must(t, errOf(s.cp.PutShare(ctx, sh, 0)))
	} else {
		s.must(t, errOf(metadatatest.CreateShare(ctx, s.cp, sh)))
	}
	s.content.Bind(sh.ID)
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: s.fs.Admin.Principal, Access: entity.AccessAdmin}, 0)))
	p.Share = sh.ID
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, p, 0)))
	return sh.ID, entity.NewHandle(sh.ID, sh.Root)
}

// walk is the handle and File Lookup answers for each name in turn from the
// pseudo-root, for c.
func (s *shares) walk(t *testing.T, c vfs.Call, names ...string) (vfs.Handle, vfs.File) {
	t.Helper()
	h, _, err := s.Root(t.Context(), c, vfs.ShareRef{})
	s.must(t, err)
	var f vfs.File
	for _, name := range names {
		h, f, err = s.Lookup(t.Context(), c, h, []byte(name))
		s.must(t, err)
	}
	return h, f
}

// StatFS of a share reports as MountedOn the number of the pseudo-filesystem
// node at the share's path, from any handle in it: never the number of the
// pseudo directory it is in, so two shares side by side report two numbers.
// StatFS of a pseudo directory answers the installation's fixed
// capabilities, and is mounted on nothing (RFC 17 §3.0 and §4.9).
func TestStatFSReportsWhereAShareIsMounted(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	b, broot := s.mountShare(t, entity.Share{Name: "b", Path: "/a/b"}, entity.ExportPolicy{})
	c, croot := s.mountShare(t, entity.Share{Name: "c", Path: "/a/c"}, entity.ExportPolicy{})
	inB, err := s.Create(ctx, admin, broot, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	s.must(t, err)
	a, af := s.walk(t, admin, "a")
	tree, err := s.tree(ctx)
	s.must(t, err)
	got := map[string]uint64{}
	for name, h := range map[string]vfs.Handle{"b's root": broot, "a file in b": inB.Handle, "c's root": croot} {
		info, err := s.StatFS(ctx, admin, h)
		s.must(t, err)
		got[name] = info.MountedOn
	}
	if want := tree.Mount(b).Number(); got["b's root"] != want || got["a file in b"] != want {
		t.Errorf("MountedOn in b: %d at its root, %d in it; want /a/b's number %d", got["b's root"], got["a file in b"], want)
	}
	if want := tree.Mount(c).Number(); got["c's root"] != want {
		t.Errorf("MountedOn of c: %d, want /a/c's number %d", got["c's root"], want)
	}
	if got["b's root"] == got["c's root"] || got["b's root"] == af.Number {
		t.Errorf("MountedOn of b %d, of c %d, /a's number %d: want three numbers", got["b's root"], got["c's root"], af.Number)
	}
	info, err := s.StatFS(ctx, admin, a)
	want := vfs.FilesystemInfo{Capabilities: vfs.Capabilities{
		CaseSensitive: true, CasePreserving: true, Fold: entity.FoldIdentity, MaxNameBytes: 255, UTF8Only: true, TimeGranularity: time.Nanosecond,
	}}
	if err != nil || info != want {
		t.Errorf("StatFS of /a: %+v, %v; want %+v", info, err, want)
	}
}

// UTF8Only is false on a case-sensitive share under the posix name rule
// alone, the one share that stores a name that is not UTF-8: the windows
// rule refuses such a name, and so does a case-insensitive share under
// either rule (RFC 17 §3.0, RFC 7 §3.8, RFC 21 §7.3). Names is the share's
// name rule itself.
func TestUTF8OnlyFollowsTheNameAndCaseRules(t *testing.T) {
	s := newShares(t, nil, nil)
	admin := proven(s.fs.Admin.Principal, inLab)
	for i, c := range []struct {
		fold  entity.FoldRule
		names entity.NameRule
		want  bool
	}{
		{entity.FoldIdentity, entity.NamesPOSIX, false},
		{entity.FoldIdentity, entity.NamesWindows, true},
		{entity.FoldUpcase, entity.NamesPOSIX, true},
		{entity.FoldUpcase, entity.NamesWindows, true},
	} {
		name := "s" + strconv.Itoa(i)
		_, root := s.mountShare(t, entity.Share{Name: name, Path: "/" + name, Fold: c.fold, Names: c.names}, entity.ExportPolicy{})
		info, err := s.StatFS(t.Context(), admin, root)
		if err != nil || info.Capabilities.UTF8Only != c.want {
			t.Errorf("fold %v, names %v: UTF8Only %v, %v; want %v", c.fold, c.names, info.Capabilities.UTF8Only, err, c.want)
		}
		if info.Capabilities.Names != c.names {
			t.Errorf("fold %v, names %v: Names %v, want the share's", c.fold, c.names, info.Capabilities.Names)
		}
		_, err = s.Create(t.Context(), admin, root, []byte("not\xffutf-8"), vfs.CreateArgs{Kind: vfs.CreateRegular})
		if stored := err == nil; stored == c.want {
			t.Errorf("fold %v, names %v: a name that is not UTF-8 stored %v (%v), where UTF8Only is %v", c.fold, c.names, stored, err, c.want)
		}
	}
}

// StatFS answers the rule the share finds names by: two names fold alike under
// Capabilities.Fold exactly when a lookup of one finds the other. The table
// folds é, which an ASCII fold does not, and keeps the Kelvin sign and long s
// apart from k and s, which Go's case folding does not.
func TestStatFSAnswersTheFoldLookupUses(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	for i, fold := range entity.FoldRules {
		name := "s" + strconv.Itoa(i)
		_, root := s.mountShare(t, entity.Share{Name: name, Path: "/" + name, Fold: fold, Names: entity.NamesPOSIX}, entity.ExportPolicy{})
		info, err := s.StatFS(ctx, admin, root)
		s.must(t, err)
		got := info.Capabilities.Fold
		for _, c := range []struct {
			made, asked string
			upcase      bool // the same name under FoldUpcase
		}{
			{"a.txt", "A.TXT", true},
			{"é", "É", true},
			{"ß", "SS", false},
			{"\u212A", "k", false}, // the Kelvin sign
			{"\u017F", "s", false}, // long s
		} {
			_, err := s.Create(ctx, admin, root, []byte(c.made), vfs.CreateArgs{Kind: vfs.CreateRegular})
			s.must(t, err)
			want := c.upcase && fold == vfs.FoldUpcase
			if same := bytes.Equal(got.Fold([]byte(c.made)), got.Fold([]byte(c.asked))); same != want {
				t.Errorf("fold %v, answered as %v: %q and %q fold alike %v, want %v", fold, got, c.made, c.asked, same, want)
			}
			if _, _, err := s.Lookup(ctx, admin, root, []byte(c.asked)); (err == nil) != want {
				t.Errorf("fold %v: lookup of %q where %q is: %v, want found %v", fold, c.asked, c.made, err, want)
			}
		}
	}
}

// A name that is not valid UTF-8 is refused ErrInvalid on a case-insensitive
// share under the posix rule by every call that takes a name, Create, Link,
// Rename, Lookup and Unlink, as the windows rule refuses it, and accepted by
// each on a case-sensitive one (RFC 7 §3.8).
func TestANameThatIsNotUTF8OnlyOnACaseSensitiveShare(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	bad, moved := []byte("not\xffutf-8"), []byte("moved\xff")
	for _, c := range []struct {
		name  string
		fold  entity.FoldRule
		taken bool
	}{{"sensitive", entity.FoldIdentity, true}, {"insensitive", entity.FoldUpcase, false}} {
		_, root := s.mountShare(t, entity.Share{Name: c.name, Path: "/" + c.name, Fold: c.fold, Names: entity.NamesPOSIX}, entity.ExportPolicy{})
		f, err := s.Create(ctx, admin, root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})
		s.must(t, err)
		_, created := s.Create(ctx, admin, root, bad, vfs.CreateArgs{Kind: vfs.CreateRegular})
		_, linked := s.Link(ctx, admin, root, []byte("link\xff"), f.Handle)
		_, _, looked := s.Lookup(ctx, admin, root, bad)
		_, renamed := s.Rename(ctx, admin, vfs.Target{H: root}, []byte("f"), root, moved, false)
		_, unlinked := s.Unlink(ctx, admin, vfs.Target{H: root}, bad)
		for call, err := range map[string]error{"Create": created, "Link": linked, "Lookup": looked, "Rename": renamed, "Unlink": unlinked} {
			if c.taken && err != nil || !c.taken && !errors.Is(err, vfs.ErrInvalid) {
				t.Errorf("%s on a case-%s posix share: %v, want taken %v", call, c.name, err, c.taken)
			}
		}
	}
}

// A pseudo directory's Subdirs, and its link count with them, count only
// the children a listing of it shows the caller: /a above two shares reports
// two to a caller both admit and one to the same principal calling from
// where one of them refuses it by its client rules, by GetAttr, by Lookup
// and in a listing of the pseudo-root alike (RFC 17 §4.9).
func TestAPseudoDirectoryCountsWhatTheCallerSees(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	s.mountShare(t, entity.Share{Name: "b", Path: "/a/b"}, entity.ExportPolicy{})
	s.mountShare(t, entity.Share{Name: "c", Path: "/a/c"}, entity.ExportPolicy{
		Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}})
	for _, c := range []struct {
		at   netip.Addr
		want int64
	}{{inLab, 2}, {outside, 1}} {
		caller := proven(s.fs.Admin.Principal, c.at)
		a, looked := s.walk(t, caller, "a")
		got, err := s.GetAttr(ctx, caller, a)
		s.must(t, err)
		root, _, err := s.Root(ctx, caller, vfs.ShareRef{})
		s.must(t, err)
		p, err := s.ReadDir(ctx, caller, root, 0, 0, vfs.EntryHandle|vfs.EntryFile)
		s.must(t, err)
		var listed *vfs.File
		for _, e := range p.Entries {
			if string(e.Name) == "a" {
				listed = e.File
			}
		}
		for how, f := range map[string]*vfs.File{"GetAttr": &got, "Lookup": &looked, "the listing": listed} {
			if f == nil || f.Subdirs != c.want || f.LinkCount() != uint64(2+c.want) || f.Nlink != uint32(2+c.want) {
				t.Errorf("from %v, /a by %s: %+v; want Subdirs %d", c.at, how, f, c.want)
			}
		}
	}
}

// SecInfo with an empty name answers the directory's own flavours, a pseudo
// directory's as SecInfo of its name in its parent does, and with ".." at a
// share's root the flavours of the pseudo directory the share is mounted
// in, for a call that sees the pseudo-filesystem; for one that does not,
// ".." at the root is the root, as Lookup has it. ".." at the pseudo-root
// names nothing for a call that sees it (RFC 17 §5.10, RFC 21 §7.4).
func TestSecInfoOfADirectoryAndItsParent(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	_, broot := s.mountShare(t, entity.Share{Name: "b", Path: "/a/b"}, entity.ExportPolicy{Flavors: []entity.AuthFlavor{entity.FlavorSys}})
	s.mountShare(t, entity.Share{Name: "c", Path: "/a/c"}, entity.ExportPolicy{Flavors: []entity.AuthFlavor{entity.FlavorKerberos}})
	admin := proven(s.fs.Admin.Principal, inLab)
	nfs3 := admin
	nfs3.Caps = vfs.NFSv3Caps
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	a, _ := s.walk(t, admin, "a")
	ofA, err := s.SecInfo(ctx, admin, root, []byte("a"))
	s.must(t, err)
	if want := []vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}; !sameSet(ofA, want) {
		t.Fatalf(`SecInfo of "a" in the pseudo-root: %v, want %v in any order`, ofA, want)
	}
	all := []vfs.AuthFlavor{vfs.FlavorSys, vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5, vfs.FlavorNone} // /data's policy names none, so it admits all
	for _, c := range []struct {
		what string
		call vfs.Call
		dir  vfs.Handle
		name string
		want []vfs.AuthFlavor
	}{
		{"/a, an empty name", admin, a, "", ofA},
		{"the pseudo-root, an empty name", admin, root, "", all},
		{`b's root, ".."`, admin, broot, "..", ofA},
		{"b's root, an empty name", admin, broot, "", []vfs.AuthFlavor{vfs.FlavorSys}},
		{`b's root, "..", from a call that sees no pseudo-filesystem`, nfs3, broot, "..", []vfs.AuthFlavor{vfs.FlavorSys}},
	} {
		if got, err := s.SecInfo(ctx, c.call, c.dir, []byte(c.name)); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("SecInfo of %s: %v, %v; want %v", c.what, got, err, c.want)
		}
	}
	if got, err := s.SecInfo(ctx, admin, root, []byte("..")); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf(`SecInfo of ".." in the pseudo-root: %v, %v; want ErrNotFound`, got, err)
	}
}

// sameSet reports whether a and b hold the same flavours, each once.
func sameSet(a, b []vfs.AuthFlavor) bool {
	return len(a) == len(b) && !slices.ContainsFunc(b, func(f vfs.AuthFlavor) bool { return !slices.Contains(a, f) })
}

// The way up from a share's root is admitted to the share: Lookup and
// SecInfo of ".." there are refused ErrDelay in a quiesced share and
// ErrAccess in one whose client rules leave the caller out, each the same
// call a share admitting the caller answers. Both styles of SecInfo are
// admitted without the share's minimums, as SecInfo of a name is: on a
// Kerberos-only share an AUTH_SYS caller, whose Lookup of ".." there the
// minimums refuse, is answered the share's flavours and those of the pseudo
// directory above it (RFC 17 §4.9 and §5.10).
func TestTheWayUpFromAShareIsAdmitted(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	bob := s.user(t, "bob", "", s.share, entity.AccessReadWrite)
	caller := proven(bob.Principal, outside)
	up := func(root vfs.Handle) map[string]error {
		_, _, lerr := s.Lookup(ctx, caller, root, []byte(".."))
		_, serr := s.SecInfo(ctx, caller, root, []byte(".."))
		return map[string]error{"Lookup": lerr, "SecInfo": serr}
	}
	for _, c := range []struct {
		name, path string
		refuse     func(share entity.ShareID)
		want       error
	}{
		{"quiesced", "/up/quiet", func(share entity.ShareID) {
			s.must(t, s.cp.SetShareState(ctx, share, entity.ShareEnabled, entity.ShareQuiesced))
		}, vfs.ErrDelay},
		{"outside its client rules", "/up/lab", func(share entity.ShareID) {
			s.must(t, errOf(s.cp.PutExportPolicy(ctx, entity.ExportPolicy{Share: share,
				Clients: []entity.ClientRule{{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessReadWrite}}},
				policyVersion(t, s.cp, share))))
		}, vfs.ErrAccess},
	} {
		share, root := s.mountShare(t, entity.Share{Name: c.path[4:], Path: c.path}, entity.ExportPolicy{})
		s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: share, Principal: bob.Principal, Access: entity.AccessReadWrite}, 0)))
		for call, err := range up(root) {
			if err != nil {
				t.Errorf("%s, admitted: %s of \"..\" at the root: %v", c.name, call, err)
			}
		}
		c.refuse(share)
		for call, err := range up(root) {
			if !errors.Is(err, c.want) {
				t.Errorf("%s: %s of \"..\" at the root: %v, want %v", c.name, call, err, c.want)
			}
		}
	}

	krb, kroot := s.mountShare(t, entity.Share{Name: "krb", Path: "/k/krb"}, entity.ExportPolicy{
		Flavors: []entity.AuthFlavor{entity.FlavorKerberos}, MinProof: entity.ProofTicket})
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: krb, Principal: bob.Principal, Access: entity.AccessReadWrite}, 0)))
	uid, err := strconv.ParseUint(bob.IDs[0].Value, 10, 32)
	s.must(t, err)
	sys := claimed(inLab, uint32(uid), uint32(uid))
	sys.Caps = vfs.NFSv4Caps
	if _, _, err := s.Lookup(ctx, sys, kroot, []byte("..")); !errors.Is(err, vfs.ErrWrongSecurity) {
		t.Errorf(`Lookup of ".." at the Kerberos-only share's root over AUTH_SYS: %v, want ErrWrongSecurity`, err)
	}
	krb5 := []vfs.AuthFlavor{vfs.FlavorKrb5p, vfs.FlavorKrb5i, vfs.FlavorKrb5}
	for _, name := range []string{"", ".."} {
		if got, err := s.SecInfo(ctx, sys, kroot, []byte(name)); err != nil || !slices.Equal(got, krb5) {
			t.Errorf("SecInfo of %q at the Kerberos-only share's root over AUTH_SYS: %v, %v; want %v", name, got, err, krb5)
		}
	}
}

// A sibling share whose admission fails, as against refusing, is left out of
// a pseudo directory's Subdirs and link count, and fails none of the calls
// that answer its File: GetAttr of it, Lookup of it in its parent, and
// Lookup of ".." out of a healthy share below it.
func TestAFailingShareFailsNoPseudoDirectory(t *testing.T) {
	db := &failKV{}
	s := startShares(t, newFixtureOver(t, Deps{}, metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db.KV = memKV(tb); return db })), nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	_, broot := s.mountShare(t, entity.Share{Name: "b", Path: "/a/b"}, entity.ExportPolicy{})
	s.mountShare(t, entity.Share{Name: "c", Path: "/a/c"}, entity.ExportPolicy{})
	a, _ := s.walk(t, admin, "a")
	root, _, err := s.Root(ctx, admin, vfs.ShareRef{})
	s.must(t, err)
	for _, c := range []struct {
		what string
		nth  int // the share read that fails: one of /a's children's
		call func() (vfs.File, error)
	}{
		{"GetAttr of /a", 1, func() (vfs.File, error) { return s.GetAttr(ctx, admin, a) }},
		{`Lookup of "a" in the pseudo-root`, 1, func() (vfs.File, error) {
			_, f, err := s.Lookup(ctx, admin, root, []byte("a"))
			return f, err
		}},
		{`Lookup of ".." at b's root`, 2, func() (vfs.File, error) { // the first read admits the call to b
			_, f, err := s.Lookup(ctx, admin, broot, []byte(".."))
			return f, err
		}},
	} {
		reads := 0
		s.beforeShareRead = func() {
			if reads++; reads == c.nth {
				db.arm(errors.New("disk gone"))
			}
		}
		f, err := c.call()
		s.beforeShareRead = nil
		if err != nil || f.Subdirs != 1 || f.Nlink != 3 {
			t.Errorf("%s with a child share's read failing: Subdirs %d, Nlink %d, %v; want 1, 3 and no error", c.what, f.Subdirs, f.Nlink, err)
		}
	}
}

// StatFS answers one file ID digest from any handle of a share, the same
// after a restart, and another for a share holding the same digest key; a
// pseudo directory's is zero (RFC 17 §3.0, RFC 7 §6.5).
func TestStatFSReportsTheFileIDDigest(t *testing.T) {
	s := newShares(t, nil, nil)
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)
	key := [entity.DigestKeyLen]byte{1}
	_, broot := s.mountShare(t, entity.Share{Name: "b", Path: "/a/b", DigestKey: key}, entity.ExportPolicy{})
	_, croot := s.mountShare(t, entity.Share{Name: "c", Path: "/a/c", DigestKey: key}, entity.ExportPolicy{})
	inB, err := s.Create(ctx, admin, broot, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular})
	s.must(t, err)
	pseudo, _ := s.walk(t, admin, "a")
	digest := func(f *fixture, h vfs.Handle) uint64 {
		t.Helper()
		info, err := f.StatFS(ctx, admin, h)
		s.must(t, err)
		return info.FileIDHigh
	}
	b, c := digest(s.fixture, broot), digest(s.fixture, croot)
	if b == 0 || b == c {
		t.Errorf("FileIDHigh of two shares under one key: %#x and %#x, want two values, none zero", b, c)
	}
	if got := digest(s.fixture, inB.Handle); got != b {
		t.Errorf("FileIDHigh from a file in the share: %#x, want its root's %#x", got, b)
	}
	if got := digest(s.fixture, pseudo); got != 0 {
		t.Errorf("FileIDHigh of a pseudo directory: %#x, want 0", got)
	}
	again := s.restart(t)
	s.must(t, again.Start(ctx))
	if got := digest(again, broot); got != b {
		t.Errorf("FileIDHigh after a restart: %#x, want %#x", got, b)
	}
}
