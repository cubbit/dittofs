// Package memory is the filesystem over memory: internal/vfs.New over the
// in-memory store, the real identity server over that store, real open state
// and the in-memory Content, each held to its own conformance suite, behind
// vfstest's recording wrapper of the calls that may change state. It is the
// Service a handler is tested against.
//
// decision: it is a package of its own below vfstest rather than part of
// vfstest, because it imports internal/vfs, whose own tests import vfstest:
// inside vfstest it would close an import cycle. Fold it into vfstest if the
// filesystem's tests ever stop importing vfstest.
package memory

import (
	"cmp"
	"context"
	"crypto/rand"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity/identitymem"
	ivfs "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// SweepEvery is how often open state sweeps lapsed leases on Clock, for a
// test that cannot import open state, an adapter's.
const SweepEvery = openstate.SweepEvery

// Service is a serving filesystem over memory. Its Service methods are the
// recording wrapper's, so Ops is each call that may change state it served.
type Service struct {
	*vfstest.Mutations
	Store   *metadatatest.FS    // the store, with one share, its administrator and its root
	Content *contenttest.Memory // the share's content, bound
	Clock   *sim.TestClock      // open state's and the filesystem's clock, which only a test advances

	creds    creds
	faults   *kvtest.FaultKV // beneath the store, passing every call until a test fails some
	unserved *sync.Map       // the shares Unserve made unbound, each an entity.ShareID
	fs       *ivfs.Filesystem
	open     *openstate.Table
	reapply  func(testing.TB) // applies the identity server the store's current principals
	stop     func()           // stops the filesystem, then open state
}

// creds is what a Service's SignIn accepts: the tickets of the realm keytab is
// for, and by NTLM the administrator's password.
type creds struct {
	keytab   []byte
	password string
	now      time.Time  // what the identity server's clock reads, time.Unix(0, 0) when zero
	domain   *Directory // the one the server is joined to
}

// New is a serving filesystem over memory, with the null event sink, drained
// and stopped when the test ends. Its open state and its filesystem read a
// test clock only the test advances, Clock, so no lease expires and no grant
// or recall is sent again unless it does; its Content stamps the wall clock, as the
// store does, so a write's times are later than the file's creation and move
// them. Its SignIn accepts nothing.
func New(t *testing.T) *Service {
	t.Helper()
	return WithKeytab(t, nil)
}

// WithKeytab is New whose SignIn holds keytab, in MIT's keytab format, such
// as identitytest.Realm's, so it accepts that realm's tickets for the
// identity server's clock, which reads time.Unix(0, 0) and nothing advances.
// A ticket's client name binds as RFC 18 maps it: "admin" to the share's
// administrator. It takes a benchmark too, with a nil keytab New's service.
func WithKeytab(t testing.TB, keytab []byte) *Service {
	t.Helper()
	return serve(t, creds{keytab: keytab}, entity.FoldIdentity)
}

// WithKeytabAt is WithKeytab whose identity server's clock reads now, for
// tickets a real KDC issued.
func WithKeytabAt(t *testing.T, keytab []byte, now time.Time) *Service {
	t.Helper()
	return serve(t, creds{keytab: keytab, now: now}, entity.FoldIdentity)
}

// WithPassword is New whose SignIn accepts password by NTLM for "admin", the
// share's administrator, on a server named DITTOFS and joined to no domain.
func WithPassword(t *testing.T, password string) *Service {
	t.Helper()
	return serve(t, creds{password: password}, entity.FoldIdentity)
}

// WithLogons is New whose SignIn accepts keytab's tickets as WithKeytab's does,
// and password as WithPassword's.
func WithLogons(t *testing.T, keytab []byte, password string) *Service {
	t.Helper()
	return serve(t, creds{keytab: keytab, password: password}, entity.FoldIdentity)
}

// NewTB is New for any testing.TB, such as a fuzz target's, which builds
// one Service before its inputs run and shares it among all of them.
func NewTB(tb testing.TB) *Service {
	tb.Helper()
	var faults *kvtest.FaultKV
	return over(tb, metadatatest.NewFoldFS(tb, faultKV(&faults), entity.FoldIdentity), creds{}, faults)
}

// NewCaseInsensitive is New whose share compares names case-insensitively,
// under the upcase fold, keeping each name's case as created.
func NewCaseInsensitive(t *testing.T) *Service {
	t.Helper()
	return serve(t, creds{}, entity.FoldUpcase)
}

// serve is the filesystem over memory whose share compares names under fold
// and whose SignIn accepts c.
func serve(t testing.TB, c creds, fold entity.FoldRule) *Service {
	t.Helper()
	var faults *kvtest.FaultKV
	return over(t, metadatatest.NewFoldFS(t, faultKV(&faults), fold), c, faults)
}

// over is the filesystem over the store fs, whose KV is faults, and whose
// SignIn accepts c.
func over(t testing.TB, fs *metadatatest.FS, c creds, faults *kvtest.FaultKV) *Service {
	t.Helper()
	clock := sim.NewTestClock(time.Unix(0, 0))
	// The administrator holds a uid, so that it signs in as itself rather
	// than as the share's anonymous principal.
	admin := entity.User{Principal: fs.Admin.Principal, Name: "admin", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "100"}, storedSID("100")}}
	stored, err := fs.Store.Principals().User(t.Context(), admin.Principal)
	must(t, err)
	var sp *secrets.Provider
	if c.password != "" {
		sp = sealPassword(t, fs.Store.ControlPlane(), &admin, c.password)
	}
	_, err = fs.Store.ControlPlane().PutUser(t.Context(), admin, stored.Generation, entity.Alloc{})
	must(t, err)
	tab, err := openstate.New(openstate.Deps{Records: fs.Store, Clients: fs.Store.Clients(), Opens: fs.Store.Opens(), Entries: fs.Store.Namespace(), Node: entity.NodeID{15: 1}, Clock: clock, Rand: rand.Reader})
	must(t, err)
	content := contenttest.NewOver(wallClock{}, fs.Store)
	content.Bind(fs.Share.ID)
	var domain *identitymem.Domain
	if c.domain != nil {
		sp, domain = c.domain.join(t, fs.Store.ControlPlane())
	}
	srv := identitymem.With(t, fs.Store, c.keytab, sp, domain, cmp.Or(c.now, time.Unix(0, 0)))
	unserved := new(sync.Map)
	running := func(share entity.ShareID) bool { _, out := unserved.Load(share); return !out }
	f, err := ivfs.New(ivfs.Deps{Meta: fs.Store, Open: tab, Engine: content, Identity: srv, Auth: srv, Names: srv, Clock: clock, Running: running})
	must(t, err)
	// Wait for the sweep's first timer, a SweepEvery on a clock at zero, so a
	// test's first Advance always releases it. Otherwise its goroutine may arm
	// it only after that Advance, too short for Armed(SweepEvery) to see it.
	armed := clock.Armed(SweepEvery)
	must(t, tab.Start(t.Context(), f, f.Admission))
	select {
	case <-armed:
	case <-time.After(time.Minute):
		t.Fatal("memory: open state armed no sweep")
	}
	stop := func() {
		_ = f.Drain(context.Background())
		_ = f.Stop()
		tab.Stop()
	}
	t.Cleanup(stop)
	must(t, f.Start(t.Context()))
	return &Service{Mutations: vfstest.RecordMutations(f), Store: fs, Content: content, Clock: clock, creds: c, faults: faults, unserved: unserved, fs: f, open: tab, reapply: func(t testing.TB) { identitymem.Reapply(t, srv, fs.Store, c.keytab, domain) }, stop: stop}
}

// Restart stops s and answers a new serving filesystem over s's store, as a
// node's restart does: the store keeps what is durable, and the new open
// state begins every shard again, raising its reports of the state lost,
// before any adapter has started. Its Content and Clock are new ones. s is
// not used after.
func (s *Service) Restart(t *testing.T) *Service {
	t.Helper()
	s.stop()
	return over(t, s.Store, s.creds, s.faults)
}

// Revoke revokes client cl as an administrator does: every open, lock and
// grant it holds is released, each reference kept in its revoked set and
// answered revoked until freed, and its record kept.
func (s *Service) Revoke(t *testing.T, cl vfs.ClientID) {
	t.Helper()
	must(t, s.open.Clients().Revoke(t.Context(), cl))
}

// Admin is a call by the share's administrator, proven by a ticket under
// privacy, from 127.0.0.1, under NFSv4's profile, so its privilege counts on
// every call: one the share admits for anything.
func (s *Service) Admin() vfs.Call {
	return vfs.Call{Identity: vfs.Identity{
		Proof: vfs.ProofTicket, Protection: vfs.ProtectionPrivacy,
		Evidence: vfs.Evidence{Principal: s.Store.Admin.Principal}, Client: netip.AddrFrom4([4]byte{127, 0, 0, 1}),
	}, Caps: vfs.NFSv4Caps}
}

// wallClock is the time the store stamps its records with.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// faultKV opens memKV beneath a fault wrapper, which it stores in f.
func faultKV(f **kvtest.FaultKV) func(testing.TB) kv.KV {
	return func(tb testing.TB) kv.KV {
		*f = kvtest.NewFaultKV(memKV(tb))
		return *f
	}
}

func memKV(tb testing.TB) kv.KV {
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
