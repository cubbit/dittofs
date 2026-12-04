// Package nfs is the NFS adapter: New composes its protocol, its tables and
// core's server, which serves NFS, MOUNT, NLM and NSM on one TCP port, and NLM
// and NSM on the same UDP port (RFC 20 sections 2.5 and 4.8, RFC 21 section
// 2.2).
package nfs

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/mount"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nlm"
	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/nsm"
	v3 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v3"
	v4 "github.com/cubbit/dittofs/internal/adapter/nfs/ops/v4"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/rpcclient"
	"github.com/cubbit/dittofs/internal/tlsconfig"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// New builds the NFS adapter, configured: it validates s, which needs a
// certificate and key for each live TLS mode; refuses Deps missing VFS or
// Budgets, naming each missing, core refusing a nil Budgets.Conns itself;
// loads the certificate and key s's TLS names, refusing the adapter when the
// pair does not load, so a broken pair never reaches a live handshake (RFC 20
// sections 3.4 and 3.6); builds every table whatever s's range, since each
// connection's router serves its own (RFC 20 section 4.8); and opens nothing.
// Start binds two listeners on s.Port: TCP, for every program, and UDP, for
// NLM and NSM alone, over the same tables, whose NFS and MOUNT are answered
// nothing (RFC 21 section 2.2). NLM and NSM over UDP are served under TLS modes
// off and opportunistic, and under require no datagram is served, since a
// datagram never upgrades: an AUTH_TLS call off NULL to either is denied and
// every other datagram answered nothing. At port 0 each picks its own.
func New(d adapter.Deps, s settings.NFS) (*Server, error) {
	return build(d, s, wiring{clock: hostClock{}, ticks: hostClock{}})
}

// Server is the NFS adapter: core's server, with the TLS configurations its
// connections load, whose Start, once it serves,
// registers NLM's callbacks value with the service as the node's notice
// Callbacks, so a lost shard's report to an NLM host that has no callbacks
// value here, as every host after a node's restart, reaches the notice table
// and is sent.
//
// decision: Stop leaves the registration, so a report raised while no
// adapter runs goes to the stopped one, whose notice table still sends it,
// rather than being held; the next adapter's Start replaces it. A second
// Stop, which core allows, could otherwise undo a later adapter's. Clear it
// at Stop, the later adapter's kept, if a stopped adapter is seen failing to
// send a notice the next one would have. An adapter disabled in its settings
// is stopped the same way, so its notices still go out while it is disabled,
// and the hosts' reclaims meet no listener until it is enabled again.
type Server struct {
	*core.Server
	vfs     vfs.Service
	notices vfs.Callbacks
	owners  *protocol.Owners // NFSv4.0's owners' last replies, closed at Stop
	// sessions is NFSv4's held proposals and sessions, closed at Stop.
	sessions *protocol.Sessions
	tls      *tlsConfigs
	// reconf holds Reconfigure's three steps together, so a second
	// Reconfigure cannot prune what the first is still applying.
	reconf sync.Mutex
	// afterLoad is a test's hook between Reconfigure's load and the move that
	// prunes, set before the first Reconfigure; nil in production.
	afterLoad func()
}

// The adapter's own face is core's plus its notices and TLS loads.
var _ adapter.Adapter = (*Server)(nil)

// Start starts core's server, then registers the notice Callbacks, which
// delivers the reports the service held for want of them.
func (s *Server) Start(ctx context.Context) error {
	if err := s.Server.Start(ctx); err != nil {
		return err
	}
	if err := s.vfs.NoticeCallbacks(ctx, s.notices); err != nil {
		// A Start that fails leaves nothing serving.
		return errors.Join(err, s.Stop(ctx))
	}
	return nil
}

// Stop has the sessions mark no back channel down for its closes, stops
// core's server, then closes the owners' last replies and the held
// proposals and sessions, so their charges leave the connection-state budget
// with the adapter and a request the drain abandoned keeps nothing after (RFC
// 24 section 2.7).
func (s *Server) Stop(ctx context.Context) error {
	s.sessions.Stopping()
	err := s.Server.Stop(ctx)
	s.owners.Close()
	s.sessions.Close()
	return err
}

// wiring is what one adapter instance's NLM grants run on: the clock
// rpcclient keeps its hosts' back-off and proven records on, the host's but
// in a test; the clock the notice table's rounds run on, the same; a hook at
// the head of an NLM host's LockWaitOver, nil but in a test (callbacks.go);
// the length of the outbound queue of *_RES results, 0 for resultsQueue; and
// a hook handed NLM's handlers once built, nil but in a test.
type wiring struct {
	clock   rpcclient.Clock
	ticks   rpcclient.Ticker
	atWait  func(*callbacks, vfs.LockWaiter)
	results int
	built   func(*nlm.Handlers)
}

// resultsQueue is the length of an adapter's outbound queue of *_RES results.
const resultsQueue = 256

// build is New over w.
func build(d adapter.Deps, s settings.NFS, w wiring) (*Server, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	var missing []string
	if d.VFS == nil {
		missing = append(missing, "Deps.VFS")
	}
	if d.Budgets == nil {
		missing = append(missing, "Deps.Budgets")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("nfs: %s required", strings.Join(missing, ", "))
	}
	tls := newTLSConfigs(d.Logger)
	cfg, err := tls.load(s.TLS)
	if err != nil {
		return nil, err
	}
	// The holder serves this setting from the start, so the first Reconfigure
	// keeps its configuration as a later one keeps the replaced one's.
	tls.cur = s.TLS
	if s.TLS.Mode != "off" && cfg == nil {
		return nil, fmt.Errorf("nfs: TLS mode %q loaded no configuration", s.TLS.Mode)
	}

	h := handlers(d)
	t, nh := tablesWith(d, h, w)
	// The GSS contexts judge their idle time and their tickets' ends on the
	// node's clock; the lease limiter's Elapsed stays the host's.
	var gssClock protocol.Clock = hostClock{}
	if d.Clock != nil {
		gssClock = nodeNow{d.Clock}
	}

	srv, err := core.NewServer(d, s, core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"},
		Network:  "tcp",
		Port:     s.Port,
		Protocol: protocol.New(t, d.Budgets, h.Sessions, gssClock,
			protocol.SignIn(d.VFS), protocol.TLSConfigs(tls.get), protocol.Logger(d.Logger)),
	}, core.Listener{
		// decision: NLM has no duplicate-request cache over UDP, as over TCP,
		// so a datagram duplicated or retransmitted runs again. TEST, UNLOCK,
		// CANCEL, a repeated LOCK of one owner over one range and a repeated
		// SHARE or UNSHARE leave what one delivery leaves, a repeated blocking
		// LOCK keeping its one waiter. Three are not idempotent: a LOCK
		// delayed past the host's own UNLOCK of its range takes it again for
		// an owner that no longer thinks it holds it, until the host's next
		// FREE_ALL, SM_NOTIFY or UNLOCK; a LOCK delayed past the host's
		// reboot carries its old state, which ends the new instance's locks
		// as a reboot; and a SHARE delayed past its UNSHARE takes the deny
		// mode again. Overturned if such a lock is seen outliving its owner,
		// or a delayed LOCK ending a host's locks, then by an NLM entry in the
		// cache.
		//
		// decision: over UDP the host binding stops no forger, since nothing
		// proves a datagram's source: a datagram forged from anywhere that
		// reaches the port can name any host's address, so a forged FREE_ALL,
		// SM_NOTIFY, UNLOCK, or LOCK under a new state frees that host's
		// locks; a forged source passes a share's client rules, which read
		// the call's address alone, and takes locks and deny modes there; a
		// forged blocking LOCK, then a forged UNLOCK of its holder, has the
		// grant sent to the named host every 10 s while its record lives; and
		// a forged blocking LOCK or *_MSG has the node connect to port 111 of
		// whatever address it names. That is wider than the host binding's
		// own ceiling over TCP, a sender on the same network. Overturned when
		// an operator reports a lock or a deny mode taken or freed that its
		// host never sent, then by an adapter setting, off by default, that
		// serves NLM and NSM over UDP.
		Services: []string{"nlm", "nsm"},
		Network:  "udp",
		Port:     s.Port,
		Protocol: protocol.New(protocol.Tables{NLM: t.NLM, NSM: t.NSM}, d.Budgets, nil, gssClock, protocol.Datagram()),
	})
	if err != nil {
		return nil, err
	}

	h.Stopped = func() bool {
		return srv.Health().State == adapter.StateStopped
	}

	return &Server{
		Server:   srv,
		vfs:      d.VFS,
		notices:  nh.Callbacks(0, vfs.ProtocolNLM, 0),
		owners:   h.Owners,
		sessions: h.Sessions,
		tls:      tls,
	}, nil
}

// Reconfigure moves the server to what n names, loading what n's TLS names
// first: a pair that does not load is refused with the load's own error
// before anything is applied, so a broken certificate never reaches a live
// handshake and a failing load never drops a serving server (RFC 20
// sections 3.4 and 3.6). The move that replaces a setting keeps its
// configuration one move longer, since a connection accepted on that
// snapshot reads it while the move runs, and the three steps hold one lock,
// so overlapping moves prune nothing the other is still applying.
func (s *Server) Reconfigure(ctx context.Context, next settings.Settings) error {
	n, ok := next.(settings.NFS)
	if !ok {
		// core answers a nil value and every other shape itself, with its
		// own causes: what it was not built with, and the other protocol's
		// settings.
		return s.Server.Reconfigure(ctx, next)
	}
	if err := n.Validate(); err != nil {
		return fmt.Errorf("nfs: reconfigure: %w", err)
	}
	s.reconf.Lock()
	defer s.reconf.Unlock()
	if _, err := s.tls.load(n.TLS); err != nil {
		return err
	}
	if s.afterLoad != nil {
		s.afterLoad()
	}
	// decision: the next pair is loaded before anything is applied, since
	// core's Reconfigure has no step that runs before the snapshot changes:
	// a load that failed after a move would leave the server on listeners
	// no handshake can use. Overturned by a core hook that loads before it
	// applies.
	if err := s.Server.Reconfigure(ctx, next); err != nil {
		return err
	}
	s.tls.prune(n.TLS)
	return nil
}

// tlsConfigs is the holder of one configuration per TLS setting the adapter
// loaded: New and Reconfigure load through it, and each connection's stage
// reads the configuration its own snapshot names, so a stage never loads a
// file, and the snapshot a connection was accepted on names an entry for at
// least one move (RFC 20 sections 3.6 and 5.5). A setting under the off mode
// holds a nil configuration, and the setting itself keys the map, so a
// rotated client CA or floor cannot ride a key the settings do not name.
type tlsConfigs struct {
	mu   sync.Mutex
	cfgs map[settings.TLS]*tls.Config
	// cur is the setting the holder serves: the one New loaded, or the one
	// the last Reconfigure moved to.
	cur settings.TLS
	log *slog.Logger
}

// newTLSConfigs is the holder logging to log.
func newTLSConfigs(log *slog.Logger) *tlsConfigs {
	return &tlsConfigs{cfgs: map[settings.TLS]*tls.Config{}, log: log}
}

// load answers the configuration t names, loading the pair the first time it
// is asked for and keeping it after: the pair is read once, its rotations
// watched by the reloader it holds (RFC 20 section 5.5).
//
// decision: the files are read outside the lock, which get takes for every
// connection accepted, and the map is not looked up again before the store:
// New loads before the adapter serves and Reconfigure holds s.reconf for its
// load, so no two loads meet. Overturned if load gains a caller outside New and
// Reconfigure.
func (h *tlsConfigs) load(t settings.TLS) (*tls.Config, error) {
	h.mu.Lock()
	cfg, ok := h.cfgs[t]
	h.mu.Unlock()

	if ok {
		return cfg, nil
	}

	cfg, err := tlsconfig.ServerConfig(tlsconfig.Config{
		CertFile:   t.CertFile,
		KeyFile:    t.KeyFile,
		ClientCA:   t.ClientCA,
		MinVersion: "1.3",
	}, h.log, nil)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		// decision: NFS's own ask is TLS 1.3 with the sunrpc ALPN protocol
		// (RFC 9289 section 5), while the shared configuration's floor stays
		// 1.2 with no protocol; set here, on the one load a setting has, the
		// clones a client CA's reload hands each handshake keep them.
		cfg.NextProtos = []string{"sunrpc"}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfgs[t] = cfg

	return cfg, nil
}

// get answers the configuration t names, and nothing else: the supplier the
// stages read, which never loads a file (RFC 20 section 3.6).
func (h *tlsConfigs) get(t settings.TLS) *tls.Config {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfgs[t]
}

// prune drops the configurations no live setting names and marks keep as the
// one the holder serves: the configuration of the setting the move replaced
// stays one move longer, because a connection accepted on that snapshot reads
// it after the move, between core's snapshot read at accept and this prune
// (RFC 20 section 3.6).
//
// decision: the replaced setting's configuration is kept one move and
// dropped by the move after it, not by the move that replaced it: a
// connection the replaced setting still accepted would otherwise read no
// configuration past the move, and under require that connection closes
// every call on it, the probe included, with no configuration named to
// answer it. A connection whose accept spans two moves, between core's
// snapshot read and its NewConn, still reads none: NewConn reads the
// configuration once, so a long-lived connection is not exposed.
func (h *tlsConfigs) prune(keep settings.TLS) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for t := range h.cfgs {
		if t != keep && t != h.cur {
			delete(h.cfgs, t)
		}
	}
	h.cur = keep
}

// tables is the five tables RFC 20 section 4.8 names: NFSv4's and NFSv3's
// from their ops packages, labelled nfs4 and nfs3, and the auxiliary
// programs' under nfs3, the label of NFSv3 and its auxiliary programs (RFC 20
// section 10.1).
//
// The tables are built over the handlers h, whose sessions the protocol's slots
// share: a caller holds h and gives the same value to protocol.New. MOUNT's
// handlers call d's service and log to d's logger; NLM's call it too, and
// register each host they connect with a callbacks value that reaches them,
// over h's sessions, and send its grants and *_RES results through d's
// DialClient.
func tables(d adapter.Deps, h *v4.Handlers) protocol.Tables {
	t, _ := tablesWith(d, h, wiring{clock: hostClock{}, ticks: hostClock{}})
	return t
}

// tablesWith is tables over w, and NLM's handlers, which its NLM table holds.
func tablesWith(d adapter.Deps, h *v4.Handlers, w wiring) (protocol.Tables, *nlm.Handlers) {
	var conns *resources.ConnLimit
	if d.Budgets != nil {
		conns = d.Budgets.Conns
	}
	if w.results == 0 {
		w.results = resultsQueue
	}
	rpc := rpcclient.New(d.DialClient, w.clock, conns)
	nh := &nlm.Handlers{VFS: d.VFS, RPC: rpc, Results: rpcclient.NewQueue(rpc, w.results), Notices: rpcclient.NewNotices(d.DialClient, w.ticks)}

	nh.Callbacks = func(cl vfs.ClientID, p vfs.Protocol, _ uint32) vfs.Callbacks {
		return &callbacks{client: cl, protocol: p, sessions: h.Sessions, nlm: nh, atWait: w.atWait}
	}
	if w.built != nil {
		w.built(nh)
	}
	return protocol.Tables{
		V3:    v3.Table(&v3.Handlers{VFS: h.VFS, Reads: h.Reads}),
		V4:    v4.Table(h),
		Mount: mount.Table(&mount.Handlers{VFS: d.VFS, Log: d.Logger}),
		NLM:   nlm.Table(nh),
		NSM:   nsm.Table(&nsm.Handlers{VFS: d.VFS}),
	}, nh
}

// hostClock is the pending table's clock and the notice table's, and the GSS
// contexts' where Deps carries no clock: the host's.
type hostClock struct{}

// Now is the host's time.
func (hostClock) Now() time.Time {
	return time.Now()
}

// nodeNow is the protocol tables' clock with the node's wall time: Now is
// the node's, and Elapsed the host's monotonic count, which a lease interval
// needs whatever the node's clock does.
type nodeNow struct{ now adapter.Clock }

// Now is the node's time.
func (n nodeNow) Now() time.Time { return n.now.Now() }

// Elapsed is the host's monotonic count, as hostClock's.
func (nodeNow) Elapsed() time.Duration { return hostClock{}.Elapsed() }

// hostStart is where hostClock's Elapsed counts from.
var hostStart = time.Now()

// Elapsed is how far the host's monotonic clock has run since the process
// started.
func (hostClock) Elapsed() time.Duration {
	return time.Since(hostStart)
}

// After is a channel closed once d has passed on the host's clock.
func (hostClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// ownersCeiling is the most of the connection-state budget the owners' last
// replies hold: a fixed share of it, an eighth of the 512 MiB pool the node
// builds, so a client churning opens evicts only kept replies and never
// crowds out a session.
//
// ponytail: a fixed figure, since a budget gives no reading of its ceiling
// (RFC 24 section 2.5 declares Reserve, Reclaim and Reserved alone) and the
// node's pools are fixed figures too, as the ponytail at their build in
// internal/node says; under a smaller pool, a test's, the pool alone bounds
// the table. Make it an eighth of the pool the adapter is handed when the
// node derives its pools from the memory limit (RFC 24 section 2.7) and a
// budget's ceiling can be read.
const ownersCeiling int64 = 64 << 20

// handlers builds NFSv4's handlers: the service its operations call, the
// constructor of the callbacks value Connect registers per client (RFC 20
// section 3.3), the table of proposals EXCHANGE_ID holds until their confirm
// and the node's sessions, and the NFSv4.0 owners' last replies, charged to
// the connection-state budget (RFC 21 section 4.2), which that constructor's
// value ends and drops at a lease's expiry, what the node is called to a
// client, and the node's retrier and logger, which repeat and report the
// Disconnect of a session's end, the sessions telling the service and the
// logger of a client left with no back channel.
//
// ponytail: nothing sweeps the proposals but the calls that touch the table,
// since core gives a protocol no hook at Stop to end a ticker with; an idle
// node keeps at most the 4 MiB its 4,096 proposals are charged until the next
// EXCHANGE_ID or CREATE_SESSION, or until the adapter's Stop closes the table.
// Add the ticker when core has a hook at Stop to end it with.
func handlers(d adapter.Deps) *v4.Handlers {
	sessions := protocol.NewSessions(
		d.Budgets,
		hostClock{},
		rand.Reader,
		protocol.MarkDown(d.VFS, d.Logger),
	)
	owners := protocol.NewOwners(d.Budgets.Connection, ownersCeiling)

	return &v4.Handlers{
		VFS:       d.VFS,
		Callbacks: newCallbacks(sessions, owners),
		Sessions:  sessions,
		Owners:    owners,
		Server:    v4.Server(d.Server),
		Retry:     d.Retry,
		Log:       d.Logger,
		Reads:     protocol.NewReadPool(),
	}
}
