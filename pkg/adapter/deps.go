package adapter

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Deps is what an adapter is handed by the node's composition root; it builds
// no other component. A field is an interface where it has two
// implementations, a concrete type where it has one. It carries the budgets
// an adapter charges and no other: never the open-state budget or a share's
// cap. Only VFS and Budgets are required; New refuses Deps missing
// either, naming every one missing, and every other field may be nil.
type Deps struct {
	// VFS is the adapter's only path to the filesystem: files, clients,
	// sign-in and principal spellings. It is the filesystem or the gateway,
	// and the adapter cannot tell which.
	VFS vfs.Service
	// Budgets are the four on the request path, receive, reply, connection
	// state and hold, and the node's connection count, Conns: the limit and
	// each address's quarter of it span every adapter of the node, each accept
	// taking from the one count.
	Budgets *resources.Budgets
	Metrics *metrics.Registry // nil: registers nothing
	Tracer  trace.Tracer      // spans; nil: the no-op tracer
	// SampleRatio is RFC 25 §6.3's tracing.sample_ratio, which the root
	// passes beside Tracer: the adapter samples a request on the trace ID it
	// draws and opens spans only for one it sampled. 0 samples none.
	SampleRatio float64
	// TraceIDs draws each request's trace ID (RFC 20 §10.2). nil draws from
	// math/rand/v2's global source; a test passes its own (RFC 29 §4.11).
	// No caller passes a source fed by a request's bytes. Every request
	// calls it, concurrently, so it is safe for concurrent use: a test's
	// source over a *rand.Rand, which takes no lock, holds a mutex.
	TraceIDs func() trace.TraceID
	Logger   *slog.Logger // nil: discards
	// Watch registers a loop with the node's liveness watchdog, which the
	// loop reports to until it closes the Loop at unbind. nil watches
	// nothing, as in a test.
	Watch func(loop string) Loop
	// DialClient opens a connection back to a client, for a callback (NLM's
	// GRANTED over "tcp", NSM's SM_NOTIFY over "udp"), from the local address
	// the client reached, so a floating address keeps working after a
	// takeover. network is "tcp" or "udp". nil is a net.Dialer bound to that
	// address, dialing network; a test supplies one dialing its own peer.
	DialClient func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error)
	// Listen opens the socket each bind names, network "tcp4" or "tcp6" at
	// addr. nil opens it with RFC 20 §6.7's keepalive; one a caller supplies
	// replaces that opener whole. No caller in production supplies one; a
	// test hands back a listener it already holds, so no other socket takes
	// the port between its pick and the bind.
	Listen func(ctx context.Context, network, addr string) (net.Listener, error)
	// Retry is the node's retrier, which outlives the adapter: it repeats
	// call after a backoff from 1 s doubling to 30 s until call returns nil.
	// An adapter hands it a Disconnect that keeps failing, whose call returns
	// nil once it succeeds, once the client record is released, once a newer
	// one for the same client replaces it, or, after the adapter has stopped,
	// once it returns a newer Gen. The node stops it after its adapters. nil
	// drops the call.
	Retry func(call func(ctx context.Context) error)
	// Server is what the node is called to an NFSv4.1 client: the
	// installation's ID, the same on every node, and this node's ID,
	// constant for the adapter's life.
	Server Server
	// NodeEpoch returns the node's current epoch (RFC 11 §3.1). SMB names a
	// session by node, node epoch and session ID (RFC 22 §4.3), and NFSv4.1
	// puts the same epoch in a forwarded request's ID (RFC 21 §11.2): each
	// reads it as it creates a session and keeps that value for the session's
	// life, and reads it again to list a node at a new epoch (RFC 14 §2.1).
	// It is a function, since a cluster node's epoch can rise without a
	// restart. nil reads as zero, which only a test leaves: sessions of two
	// processes would then share names. An adapter whose sessions name no node
	// epoch ignores it.
	NodeEpoch func() uint64
	// Clock is the node's time, which a credential's end is judged on: an
	// RPCSEC_GSS context's ticket and idle time, and each request's expired
	// credential. nil: the host's. An adapter's timers and deadlines run on
	// the host's whatever Clock is.
	Clock Clock
}

// Clock is a source of the current time: the node's.
type Clock interface{ Now() time.Time }

// Server names a node to a client (RFC 21 section 3.3).
type Server struct {
	Installation [16]byte
	Node         [16]byte
}

// Loop is one watched loop: Turn reports a pass, Idle a wait with nothing to
// do (an accept loop at its accept deadline), Close unregisters it. The
// node's health loop satisfies it.
type Loop interface {
	Turn()
	Idle()
	Close()
}
