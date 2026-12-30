package protocol

import (
	"context"
	"crypto/tls"
	"log/slog"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// framer is RFC 5531 section 11's record marking: a record comes in fragments,
// each after a mark giving its length and whether it ends the record, at most
// RFC 21 section 2.3's 1 MiB and 4 KiB together, in as many fragments as that
// cap has XDR units.
type framer struct{}

func (framer) HeaderLen() int                         { return wire.RecordMarkLen }
func (framer) BodyLen(mark []byte) (int, bool, error) { return wire.Fragment(mark) }
func (framer) MaxRecord() (bytes, fragments int)      { return wire.MaxRecord, wire.MaxFragments }
func (framer) Frame(dst []byte, body int) []byte      { return wire.AppendRecordMark(dst, body) }

// Protocol is ONC RPC over TCP for NFS and its auxiliary programs: the framer,
// each connection's header stage and router, and the tables they route to
// (RFC 20 sections 4.7 and 4.8).
type Protocol struct {
	tables  Tables
	errs    *core.ErrorTable               // the stages' error table, which every connection shares
	cache   *replayCache                   // the one duplicate-request cache every connection shares
	limit   int64                          // the cache's byte bound
	reg     *Sessions                      // the node's sessions, which the slots of a SEQUENCE belong to
	gss     *gssTable                      // the RPCSEC_GSS contexts every connection shares
	maxGSS  int                            // the context table's cap
	control *core.OpTable                  // RPCSEC_GSS's control procedures
	svc     vfs.Service                    // what an INIT signs in through
	dgram   bool                           // a UDP listener's: no cache, no RPCSEC_GSS, a program not served answered nothing
	tls     func(settings.TLS) *tls.Config // the configuration a snapshot's TLS names, nil where none is loaded
	log     *slog.Logger                   // where a connection's drops are written; discards unless Logger set one
}

// Option changes how New builds the protocol.
type Option func(*Protocol)

// ReplayBytes sets the duplicate-request cache's byte bound, which is 64 MiB
// when New is given no such option. A test sets a small one to see eviction
// with few calls.
func ReplayBytes(n int64) Option {
	return func(p *Protocol) { p.limit = n }
}

// GSSContexts sets the RPCSEC_GSS context table's cap, which is 10 000 when
// New is given no such option. A test sets a small one to see eviction with
// few contexts.
func GSSContexts(n int) Option {
	return func(p *Protocol) { p.maxGSS = n }
}

// TLSConfigs sets the supplier of the configuration a snapshot's TLS names:
// it answers nil where none is loaded, so a connection under the off mode, or
// one whose configuration never loaded, has no probe to serve.
func TLSConfigs(get func(settings.TLS) *tls.Config) Option {
	return func(p *Protocol) { p.tls = get }
}

// SignIn sets the service an RPCSEC_GSS INIT signs a client in through.
// Without it every INIT is answered GSS_S_FAILURE.
func SignIn(svc vfs.Service) Option {
	return func(p *Protocol) { p.svc = svc }
}

// Logger sets where the protocol writes its log, which discards when log is
// nil: a back channel reply it drops is reported at Debug with the session and
// the XID, never the connection's address.
func Logger(log *slog.Logger) Option {
	return func(p *Protocol) {
		if log != nil {
			p.log = log
		}
	}
}

// Datagram makes the protocol a UDP listener's (RFC 21 section 2.2): no
// duplicate-request cache, which holds NFSv3's and NFSv4.0's replies alone; no
// RPCSEC_GSS stage, contexts or control procedures, so an RPCSEC_GSS call is
// refused AUTH_BADCRED; and a call to a program its connection does not serve
// answered nothing, whatever else it holds (see Route).
//
// decision: RPCSEC_GSS is not served over UDP, since the calls hosts send
// there, NLM's and NSM's, carry AUTH_SYS, and a context established over TCP
// is not one a datagram could name without sharing the table. Overturned if a
// host is seen sending NLM over UDP under RPCSEC_GSS.
func Datagram() Option {
	return func(p *Protocol) { p.dgram = true }
}

// New is the protocol over t, which holds every table its router may return;
// a connection serves each pair its settings' range names whose table t holds.
// Its duplicate-request cache answers from the reply budget b hands, pooled
// for the fresh copies a retransmission reads; with none the cache is not
// built and no reply is ever answered from another call's bytes. reg is the
// node's sessions, whose slots answer a SEQUENCE's retries; nil: none. Its
// RPCSEC_GSS contexts are charged to b's connection-state budget, and read
// c for their idle time and their tickets' ends; with no such budget every
// context's charge is refused.
func New(t Tables, b *resources.Budgets, reg *Sessions, c Clock, opts ...Option) *Protocol {
	p := &Protocol{
		tables: t, errs: newErrors(), reg: reg, limit: replayBytes, maxGSS: gssMaxContexts,
		log: slog.New(slog.DiscardHandler),
	}
	for _, o := range opts {
		o(p)
	}

	refuseAfterUncached(t.V4)

	if p.dgram {
		return p
	}
	if b != nil && b.Reply != nil {
		p.cache = newReplayCache(resources.NewBufPool(b.Reply), p.limit)
	}
	// ponytail: nothing releases the contexts a stopped adapter still holds,
	// since core gives a protocol no hook at Stop, so their charges never
	// come back to the connection-state budget. Release the table at Stop
	// when core has that hook.
	conn := resources.NewBudget("connection", 0)
	if b != nil && b.Connection != nil {
		conn = b.Connection
	}
	p.gss = newGSSTable(conn, c, p.maxGSS)
	p.control = newControl(p.gss, p.svc)

	return p
}

// ReportTo has the sessions' back channels report what they handle on their own
// to count. A protocol with no sessions reports nothing.
func (p *Protocol) ReportTo(count func(core.Event)) {
	if p.reg != nil {
		p.reg.count = count
	}
}

// Framer is the record marking every connection reads and writes.
func (p *Protocol) Framer() core.Framer { return framer{} }

// NewConn builds one connection's stages: its served set from the protocol's
// tables and the range of the settings it was accepted with (RFC 20 section
// 4.8), which are a settings.NFS, since nfs.New hands core one and Reconfigure
// refuses any other type. With a nil c, NewServer's check at configure, it
// reads no setting and serves nothing. The stages it does not build take
// core's defaults; the replay stage is built over the connection's own
// address and the shared cache, so one cache answers every connection.
func (p *Protocol) NewConn(c *core.Conn) core.Stages {
	s := &stage{errs: p.errs, conn: c, sessions: p.reg, control: p.control, dgram: p.dgram, log: p.log}
	if c != nil {
		snap := c.Settings().(settings.NFS)
		s.served = newServed(snap.Versions, p.tables)
		s.bound = &Bound{keep: c.Keep}
		// decision: a datagram takes the TLS mode like any connection, so under
		// require no NLM or NSM datagram is served, and only an AUTH_TLS call
		// off NULL is answered, with its denial (RFC 9289 section 4.1): a UDP
		// connection never upgrades, and nothing proves a datagram's origin
		// (RFC 21 section 6.1), so serving it in plaintext would void require.
		// The denial is 20 bytes, smaller than any call (40 bytes at least),
		// so a spoofed datagram is reflected and never amplified; a larger
		// reply must not be added here without revisiting that.
		// Overturned if RFC 20 section 11 question 3, NLM and NSM over UDP,
		// settles how a datagram is protected, or exempts them.
		s.mode = tlsModeOf(snap.TLS.Mode)
		s.readFirst = true
		if p.tls != nil {
			s.cfg = p.tls(snap.TLS)
		}
	}

	// decision: the GSS stage is set on every connection, and passes a call of
	// any other flavour unchanged at one flavour compare, since stages are
	// fixed per connection at accept and one connection carries both: a
	// client's NULL pings and an nconnect peer's calls may be AUTH_SYS while
	// its user's calls are RPCSEC_GSS, as knfsd chooses its authenticator per
	// request. Overturned if core ever lets a stage be chosen per message.
	flow := NewFlow(p.reg)
	flow.conn = c

	st := core.Stages{
		Header: s, Router: s, Errors: p.errs,
		Protocol: "nfs3", Flow: flow,
	}
	if !p.dgram {
		st.Security = &gssStage{table: p.gss}
	}
	if p.cache != nil {
		st.Replay = &replayStage{stage: s, cache: p.cache}
	}

	if s.bound != nil && p.reg != nil {
		st.OnClose = func(ctx context.Context) {
			// The close unbinds the back channels after the list is closed,
			// each keeping its outstanding calls held for its next bind
			// (RFC 8881 section 2.10.6.2), so a bind racing the close either fails
			// on the closed list or lands before the channels are unbound.
			// Each unbinding holds its client's back-channel lock, as a bind
			// does, so the client's next bind waits for it to complete, the
			// mark of a client left with no back channel included.
			//
			// decision: the adapter's own stop marks no back channel down,
			// though its closes leave every client with none: the clients
			// bind again on the node's return, and a mark per client would
			// hold the stop on the service. Overturned if a stopped node's
			// clients are seen offered delegations by another node before
			// they bind again.
			p.reg.Unbound(s.bound)

			for _, ch := range s.bound.unboundBacks() {
				p.reg.UnbindBack(ctx, ch, s.conn)
			}
		}
	}

	return st
}

// Tables is every non-nil table New was given, and RPCSEC_GSS's control
// procedures but on a datagram protocol.
func (p *Protocol) Tables() []*core.OpTable {
	var ts []*core.OpTable
	for _, t := range []*core.OpTable{p.control, p.tables.V3, p.tables.V4, p.tables.Mount, p.tables.NLM, p.tables.NSM} {
		if t != nil {
			ts = append(ts, t)
		}
	}
	return ts
}
