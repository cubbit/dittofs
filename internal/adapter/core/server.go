package core

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
)

// Server is one adapter: its listeners, connections, drain and health, for
// every protocol.
type Server struct {
	ls []Listener
	// accepted, where a test sets it, sees each accepted socket, so a test
	// can read the socket options the kernel holds on it. nil in production.
	accepted func(nc net.Conn)
	// onDatagram and onDrop, where a test sets them, see each datagram a
	// datagram loop's worker takes from its queue, before it serves it, and
	// each one a datagram loop drops. nil in production.
	onDatagram func()
	onDrop     func()
	// listen opens the socket a bind names. It is a field because no real
	// bind can be made to answer with what a test needs on demand: an
	// in-use refusal, to hold a family's port out from under a port-0
	// listener's pick or to fault a configured one, or a listener that
	// reports an address no TCP one is. A test's server injects its answer
	// through SetListen, or Deps.Listen from outside the package; NewServer
	// sets the real opener when Deps names none.
	listen func(context.Context, string, string) (net.Listener, error)
	// decision: the pointer is atomic because Reconfigure swaps the snapshot
	// while connections read it; the one other store is NewServer's, before
	// the server is shared.
	settings atomic.Pointer[settings.Settings] // the protocol's whole shape, as New or the last Reconfigure gave it
	addrs    []netip.Addr                      // the settings' addresses, the server's own copy: the caller's settings may change under it
	d        adapter.Deps
	recv     *resources.BufPool // the receive pool every record is charged to
	reply    *resources.BufPool // the reply pool every reply is taken from
	sh       *shared            // the pools, metrics, clock and logger every connection shares

	mu       sync.RWMutex
	state    adapter.State
	bound    []*bound           // every socket open now, by listener, then by address in the settings' order
	conns    map[*Conn]struct{} // every connection open now, a datagram's included
	stopDone chan struct{}      // the running Stop closes it once the server is stopped; nil before
}

// bound is one listener's socket on one address, with the state its accept
// loop and the server's health share.
type bound struct {
	l            *Listener
	addr         netip.AddrPort // the address as the settings name it, at the port the socket bound
	ln           net.Listener   // the stream socket itself; its close ends the accept loop; nil on udp
	pc           *net.UDPConn   // the datagram socket itself; its close ends the datagram loop; nil on tcp
	pktinfo      bool           // pc is bound to the unspecified address: each datagram's destination is read from its packet information
	stopped      chan struct{}  // closed with the socket, so a backoff's sleep ends too
	loopDone     chan struct{}  // closed once the accept loop ended
	firstFailure atomic.Int64   // the streak's first Accept failure, 0 while the listener is accepting
	lastFailure  atomic.Int64   // the streak's last one, from which Health derives the lost listener
}

var _ adapter.Adapter = (*Server)(nil)

// Listener is one protocol on one port, bound on each of the settings' Addrs.
// Addrs reports it under one Socket per service it names, on its network,
// each address at the port bound there. A listener on "udp" reads datagrams
// (datagram.go): each one queued is a Conn of one record, answered by one
// datagram from the address it reached.
//
// decision: a listener names its services rather than holding a Socket,
// because one port carries several: NFS's carries NFS, MOUNT, NLM and NSM,
// told apart by RPC program. So Network repeats Socket's field, and a field
// added to Socket must be added here too, or Addrs builds incomplete keys.
// Withdraw it, and give Listener a Socket, if each port comes to carry one
// service, as it would were NFS's auxiliary programs given ports of their own.
type Listener struct {
	Services []string // the names Addrs and a sidecar know it by: "nfs", "mount", "nlm", "nsm", "smb"
	Network  string   // "tcp" or "udp"
	Port     uint16   // 0: one the system picks, which Addrs reports
	Protocol Protocol
	// Report hands the protocol what counts an Event of its own; nil: it has
	// none. NewServer calls it once, before any listener accepts, and resolves
	// every event's series then, so each is exported at 0 before its first
	// event. count is one atomic add, safe from any goroutine and under any
	// lock.
	Report func(count func(Event))
	// label is the protocol label of its nil-Conn stages, which NewServer
	// reads once and a connection closed at accept counts under (§10.1).
	// Unexported, since the caller builds a Listener from its fields alone:
	// the server's own clone carries it from NewServer, and a listener a
	// test hands to serveConn itself names none unless told.
	label string
}

// NewServer returns the adapter New hands back: each listener bound on each
// of the settings' Addrs, all or none at Start; Reconfigure binds them on an
// added address the same way. s is the protocol's whole shape, which New was
// given; core reads its Adapter: a nil one is refused, a typed nil such as an
// unassigned *settings.NFS among them, so Start never dereferences a
// snapshot the caller never gave. It refuses an empty listener set, a
// listener naming no protocol (a typed nil among them), a listener naming no
// service, an empty one or one twice, two listeners naming the same Socket or
// the same network and nonzero port, and a listener on any network but tcp
// or udp, with an error wrapping errors.ErrUnsupported; and the tables the
// listeners' protocols list, as checkTables refuses them, whose series it
// then resolves before any listener accepts (§10.1). It keeps its own copy
// of ls, so a later change to the caller's leaves the server as checked. It
// opens nothing: the server is configured. A listener on udp reads datagrams
// (datagram.go): each one is a connection of one record.
func NewServer(d adapter.Deps, s settings.Settings, ls ...Listener) (*Server, error) {
	if isNil(s) {
		// Settings are the protocol's whole shape; a nil one is a program bug
		// that would leave the server reading a snapshot it does not have, so
		// it is refused with the prefix its sibling refusals carry.
		return nil, fmt.Errorf("core: new server: %w", errNoSettings)
	}
	ls = slices.Clone(ls)
	for i := range ls {
		ls[i].Services = slices.Clone(ls[i].Services)
	}
	if err := checkListeners(ls); err != nil {
		return nil, fmt.Errorf("core: new server: %w", err)
	}
	if d.Budgets == nil {
		return nil, fmt.Errorf("core: new server: %w", errNoBudgets)
	}
	// A Budgets without its connection count would drop the node's bound
	// silently: every accept would take no count, and connection_limit would
	// bind nothing.
	//
	// decision: NewServer refuses a nil Conns where it refuses a nil
	// Budgets, named by the field the node sets, since a missing count is the
	// same fault as a missing budget, the bound silently gone, and the check
	// belongs at configured, not at the first accept. Overturned if an
	// adapter is ever allowed to run under no connection limit.
	if d.Budgets.Conns == nil {
		return nil, fmt.Errorf("core: new server: %w", errNoConns)
	}
	// A listener whose stages accept would refuse shows its wiring fault
	// here, at configured, rather than at its first request (RFC 20 section
	// 3.1): NewConn(nil) is the one call that reads no connection, and
	// withDefaults is accept's own check, so the faults one refuses can
	// never drift from the faults the other would. Its stages' Protocol
	// stays on the server's own listener as the label a connection closed
	// at accept counts under (§10.1).
	for i := range ls {
		st, err := withDefaults(ls[i].Protocol.NewConn(nil))
		if err != nil {
			return nil, fmt.Errorf("core: new server: listener %d %q: %w", i, ls[i].Services, err)
		}
		ls[i].label = st.Protocol
	}
	tables, err := checkTables(ls)
	if err != nil {
		return nil, fmt.Errorf("core: new server: %w", err)
	}
	srv := &Server{ls: ls, d: d, conns: map[*Conn]struct{}{}, listen: listenCfg.Listen}
	if d.Listen != nil {
		srv.listen = d.Listen
	}
	srv.recv = resources.NewBufPool(d.Budgets.Receive)
	srv.reply = resources.NewBufPool(d.Budgets.Reply)
	srv.sh = newShared(d, srv.reply)
	if d.Budgets.Reply != nil {
		srv.sh.replyRoom = largestReply(srv.reply)
	}
	srv.sh.resolveTables(tables)
	for _, l := range ls {
		if l.Report != nil {
			l.Report(newCount(srv.sh.fam))
		}
	}
	// The server owns the Addrs alone: srv.addrs is its own copy, and Start
	// binds that. The rest of the settings is the snapshot as New handed it,
	// shared with the caller where the settings sit behind a pointer - the
	// DisabledOperations slice among them - and no field of it is read yet;
	// the first one that is takes a copy of its own (RFC 20 section 3.6).
	srv.addrs = slices.Clone(s.Common().Addrs)
	srv.settings.Store(&s)
	return srv, nil
}

// errNoSettings is a NewServer handed no settings at all.
var errNoSettings = errors.New("no settings")

// isNil reports v as nil whether it is a nil interface or holds a nil
// pointer: a Settings or a Protocol that is a typed nil, an unassigned
// *settings.NFS say, is refused where the check dereferences nothing, as the
// untyped nil is.
func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// checkListeners refuses what NewServer refuses, naming the listener by its
// position and its services.
func checkListeners(ls []Listener) error {
	type port struct {
		network string
		n       uint16
	}
	if len(ls) == 0 {
		return errors.New("no listener")
	}
	sockets, ports := map[adapter.Socket]int{}, map[port]int{}
	for i, l := range ls {
		if l.Network != "tcp" && l.Network != "udp" {
			return fmt.Errorf("listener %d %q: network %q: %w", i, l.Services, l.Network, errors.ErrUnsupported)
		}
		if isNil(l.Protocol) {
			return fmt.Errorf("listener %d %q names no protocol", i, l.Services)
		}
		if len(l.Services) == 0 {
			return fmt.Errorf("listener %d %q names no service", i, l.Services)
		}
		for _, svc := range l.Services {
			if svc == "" {
				return fmt.Errorf("listener %d %q names an empty service", i, l.Services)
			}
			k := adapter.Socket{Service: svc, Network: l.Network}
			if j, ok := sockets[k]; ok {
				if j == i {
					return fmt.Errorf("listener %d %q names %s twice", i, l.Services, svc)
				}
				return fmt.Errorf("listener %d %q names %s over %s, as listener %d does", i, l.Services, svc, l.Network, j)
			}
			sockets[k] = i
		}
		if l.Port != 0 {
			k := port{l.Network, l.Port}
			if j, ok := ports[k]; ok {
				return fmt.Errorf("listener %d %q binds %s port %d, as listener %d does", i, l.Services, l.Network, l.Port, j)
			}
			ports[k] = i
		}
	}
	return nil
}

// checkTables returns every table ls's protocols list, each once, known by
// its pointer, in the order listed. It refuses, naming the table or the row,
// a table whose Protocol is empty, one whose Versions has First past Last,
// and two of one Protocol that both hold a row name, lower-cased as the op
// label is, unless both set Versions and the two do not overlap: a compound
// row's Members take their table's Protocol and Versions, and may share a
// name with that table alone; one Members table several of its rows name is
// one table, known by its pointer (§4.7's Protocol.Tables, §10.1's op). It
// refuses a compound row's Members whose EncodeResult fails to write a
// result head, which the runner measures once and counts beside each
// member's bound (§4.3).
func checkTables(ls []Listener) ([]*OpTable, error) {
	var tables []*OpTable
	seen := map[*OpTable]bool{}
	for _, l := range ls {
		for _, t := range l.Protocol.Tables() {
			if seen[t] {
				continue
			}
			seen[t] = true
			if t.Protocol == "" {
				return nil, fmt.Errorf("the table of %s has no Protocol", opNames(t))
			}
			if v := t.Versions; v != nil && v.First > v.Last {
				return nil, fmt.Errorf("the table of %s has Versions %d to %d, first past last", opNames(t), v.First, v.Last)
			}
			tables = append(tables, t)
		}
	}
	// Each listed table and each of its compound rows' Members, with the
	// table whose Protocol and Versions it takes and its row names,
	// lower-cased as the op label is.
	type named struct {
		of      *OpTable
		members bool
		names   map[string]bool
	}
	var all []named
	lower := func(t *OpTable) map[string]bool {
		names := make(map[string]bool, len(t.Ops))
		for _, op := range t.Ops {
			names[strings.ToLower(op.Name)] = true
		}
		return names
	}
	for _, t := range tables {
		all = append(all, named{t, false, lower(t)})
		seen := map[*OpTable]bool{}
		for _, op := range t.Ops {
			if op.Members != nil && !seen[op.Members] {
				seen[op.Members] = true
				all = append(all, named{t, true, lower(op.Members)})
				var head resources.Buf
				if err := op.Members.EncodeResult(&head, 0, 0, 0); err != nil {
					return nil, fmt.Errorf("the members' table of %s writes no result head: %w", opNames(t), err)
				}
			}
		}
	}
	for i, a := range all {
		for _, b := range all[i+1:] {
			va, vb := a.of.Versions, b.of.Versions
			apart := va != nil && vb != nil && (va.Last < vb.First || vb.Last < va.First)
			ownMembers := a.of == b.of && a.members != b.members
			if a.of.Protocol != b.of.Protocol || apart || ownMembers {
				continue
			}
			for name := range a.names {
				if b.names[name] {
					return nil, fmt.Errorf("two tables of %q both hold the row %s", a.of.Protocol, name)
				}
			}
		}
	}
	return tables, nil
}

// Start moves configured to serving once every listener is bound on each of
// the settings' Addrs. A bind that fails closes what Start opened and leaves
// the server configured; its error names the listener and the address. Start
// from any other state is refused with an error naming the state.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != adapter.StateConfigured {
		// A Stop's stopping state refuses the Start with this check alone:
		// the state moves under the lock the marker does, and a Start that
		// reached past here would bind loops Stop's snapshot never closes
		// (RFC 20 section 3.1).
		return fmt.Errorf("core: start: the server is %s", s.state)
	}
	if s.settings.Load() == nil {
		// A Server is what NewServer builds: a zero value carries no snapshot
		// and never served. Reading its absent settings would panic.
		return fmt.Errorf("core: start: the server was not built by NewServer")
	}
	for i := range s.ls {
		opened, err := s.bindEach(ctx, i)
		if err != nil {
			s.closeBound()
			return fmt.Errorf("core: start: %w", err)
		}
		for j := range opened {
			opened[j].stopped = make(chan struct{})
			opened[j].loopDone = make(chan struct{})
		}
		s.bound = append(s.bound, opened...)
	}
	// The loops run only over sockets Start opened, so the all-or-none bind
	// above is not undone by a later failure.
	s.state = adapter.StateServing
	for _, b := range s.bound {
		go s.loop(b)
	}
	return nil
}

// loop serves one bound socket until it closes: a stream socket's accept
// loop, or a datagram socket's read loop.
func (s *Server) loop(b *bound) {
	if b.pc != nil {
		s.datagramLoop(b)
		return
	}
	s.acceptLoop(b)
}

// portRepicks is how many fresh system picks a port-0 listener may take when
// a later address's family holds the port an earlier one picked.
const portRepicks = 2

// bindEach binds listener i on each of the settings' Addrs: all of its
// sockets, or none. At its own configured port each address is bound once,
// since a taken one is a real refusal; at port 0 the system picks on the
// first address and the rest reuse that port.
//
// decision: a system-picked port that a later address's family still holds
// is repicked, the whole group at a time, at most portRepicks times, since
// IPv4 and IPv6 ports are allocated apart and Start cannot plan for a port
// freedom this process does not own. A port the node configured that is
// taken is a real refusal, never repicked. Withdraw the repicks when a Start
// can ask for one port on every family at once.
func (s *Server) bindEach(ctx context.Context, i int) ([]*bound, error) {
	for repick := 0; ; repick++ {
		opened := make([]*bound, 0, len(s.addrs))
		port := s.ls[i].Port
		for j, a := range s.addrs {
			// One listener is one port: a port the system picked is resolved
			// on the first address it binds and used on the rest, so a service
			// never reports a port of its own per address.
			if j > 0 && port == 0 {
				port = opened[len(opened)-1].addr.Port()
			}
			b, err := bind(ctx, s.listen, &s.ls[i], a, port)
			if err == nil {
				opened = append(opened, b)
				continue
			}
			for _, ob := range opened {
				ob.close()
			}
			// Only a system pick is repicked, and only on the runtime's
			// in-use refusal, whichever family answered it: the group binds
			// again, from its first address, with a fresh one.
			if s.ls[i].Port == 0 && repick < portRepicks && errors.Is(err, syscall.EADDRINUSE) {
				break
			}
			return nil, err
		}
		if len(opened) == len(s.addrs) {
			return opened, nil
		}
	}
}

// bind opens l's socket on a, at port (l's own, or the one the first address's
// socket resolved). An IPv4-mapped address binds the IPv4 address it maps, as
// the settings read it.
//
// decision: each address is bound on its family's network, tcp4 or tcp6,
// never tcp, and is reported as the settings name it with the port its socket
// bound. On tcp, Go binds a wildcard as one dual-stack IPv6 socket, which
// reports [::] and collides with a second listener on :: at the same port; on
// tcp6 it sets IPV6_V6ONLY. Withdraw it if a deployment needs one dual-stack
// socket per wildcard.
func bind(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), l *Listener, a netip.Addr, port uint16) (*bound, error) {
	if l.Network == "udp" {
		return bindDatagram(ctx, l, a, port)
	}
	ip, network := a.Unmap(), "tcp6"
	if ip.Is4() {
		network = "tcp4"
	}
	ln, err := listen(ctx, network, netip.AddrPortFrom(ip, port).String())
	if err != nil {
		return nil, fmt.Errorf("listener %q on %s: %w", l.Services, netip.AddrPortFrom(a, port), err)
	}
	ta, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		// A listener that reports no TCP address cannot be named at the
		// address the settings gave, so it is closed and refused, not read
		// for a port that is not there.
		_ = ln.Close()
		return nil, fmt.Errorf("listener %q on %s: the opener answered a %T, not a TCP listener", l.Services, netip.AddrPortFrom(a, port), ln.Addr())
	}
	b := &bound{l: l, ln: ln}
	b.addr = netip.AddrPortFrom(a, ta.AddrPort().Port())
	return b, nil
}

// closeBound closes every socket open now, ending its accept loop, in its
// Accept or in its backoff's sleep. The caller holds s.mu.
func (s *Server) closeBound() {
	for _, b := range s.bound {
		close(b.stopped)
		b.close()
	}
	s.bound = nil
}

// close closes b's socket, whichever network it is on.
func (b *bound) close() {
	if b.pc != nil {
		_ = b.pc.Close()
		return
	}
	_ = b.ln.Close()
}

// Stop moves a serving server through draining to stopped, and a configured
// one passes draining through. It moves under the first lock to draining,
// one of the four states (RFC 20 section 3.1), before it waits its loops, so
// while the loops are waited a socket handed over closes before it reads and
// Health reports the state. The listeners close first, so no connection is
// accepted while draining; every registered connection's pipeline is told
// the drain under that same lock, so a request meeting the published state
// meets the refusal, and a socket a loop hands over as it ends is refused by
// its registration and never serves. Draining ends when nothing runs on any
// connection, or at the drain deadline, the earlier of this context's
// deadline and drain_timeout from the snapshot, on the server's clock; what
// still runs at it is abandoned, its context cancelled and its reply not
// sent (RFC 20 sections 3.1 and 3.4). Every connection is then closed and
// torn down, and Stop returns once every OnClose has: nothing a protocol's
// registry handed to Deps.Retry is waited for (RFC 20 sections 3.2 and 3.4).
// A concurrent or later Stop returns once the server is stopped.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.state == adapter.StateStopped {
		s.mu.Unlock()
		return nil
	}
	if s.stopDone != nil {
		// A Stop is already running: this one returns once it has stopped
		// the server.
		done := s.stopDone
		s.mu.Unlock()
		<-done
		return nil
	}
	s.stopDone = make(chan struct{})
	// decision: the three waits under Stop (a second Stop on the running
	// one, the accept loops' ends, and each connection's teardown) are not
	// bounded by Stop's ctx: the loops end at their sockets' close and each
	// teardown at its reader's loop and OnClose's own context, which the
	// protocol supplies (section 4.7). A NewConn that never returns, or an
	// OnClose that ignores its context, parks Stop and every Stop behind it
	// until the protocol gives their mounts their end.
	wasServing := s.state == adapter.StateServing
	var at time.Time
	if wasServing {
		// The pipelines are told and the deadline is taken under the lock
		// that publishes draining, before any reader can see the state, so
		// a request the drain should refuse meets the refusal when Health
		// names it, and a clock a reader of the state advances then cannot
		// move the take past the deadline the drain holds. The set is final
		// here: register refuses once the state is draining, and a conn the
		// loops hand over fails its registration and never serves.
		for c := range s.conns {
			c.p.drain()
		}
		at = s.sh.clock.Now().Add((*s.settings.Load()).Common().DrainTimeout)
	}
	s.state = adapter.StateDraining
	looped := slices.Clone(s.bound)
	s.closeBound()
	s.mu.Unlock()
	s.stopOnLoops(looped)
	// The loops have ended, so not one more socket can be accepted: every
	// connection the registry will ever hold while this server stops is in
	// this snapshot, and a socket its loop was handing to serveConn as it
	// ended finds draining at its registration, is refused, never serves,
	// and is torn down on that loop, OnClose included, before the loop ended.
	s.mu.Lock()
	conns := make([]*Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	if wasServing {
		s.mu.Unlock()
		s.drainConns(ctx, conns, at)
	} else {
		s.mu.Unlock()
	}
	s.sh.endDrain()
	for _, c := range conns {
		// A connection still running at the drain's end is closed as one the
		// drain abandoned (§10.1); the quiet ones as the adapter stops. The
		// quiet it reads now is the evidence at the close: a request that ends
		// in the same instant was running at the deadline all the same.
		if c.p.quiet() {
			c.Close(errStop)
			continue
		}
		c.Close(errDrain)
	}
	for _, c := range conns {
		<-c.done
	}
	s.mu.Lock()
	s.state = adapter.StateStopped
	s.mu.Unlock()
	close(s.stopDone)
	return nil
}

// drainConns waits until nothing runs on any connection and no writer holds a
// reply, since a request ends once its reply is queued and the close releases
// what a writer still holds unsent, or until the drain deadline, the earlier
// of ctx's deadline and drain_timeout from the snapshot, on the server's
// clock, taken with the pipelines' drain where draining is published, under
// Stop's first lock, so a clock a reader of the state advances cannot move
// the take past it. Both run from there, the drain's start, which is how
// section 3.1 words it; the wait below only parks while the accept loops
// end. What still runs at it is left for the close that follows (RFC 20
// sections 3.1 and 3.4).
func (s *Server) drainConns(ctx context.Context, conns []*Conn, at time.Time) {
	if len(conns) == 0 {
		return
	}
	wait, cancel := withClockDeadline(ctx, s.sh.clock, at)
	defer cancel()
	// decision: the sweep repeats, never one wait per connection, since a
	// request the drain serves, a release say, starts while it waits, so a
	// connection that fell quiet earlier is waited again. It ends when one
	// full pass reads every connection quiet, and the moment that decides
	// races a request admitted in the same instant, which the close then
	// abandons as at the deadline. Overturned if the pipeline grows a place
	// to latch the drain on each request's arrival.
	for {
		waited := false
		for _, c := range conns {
			if !c.p.quiet() {
				waited = true
				if err := c.p.wait(wait); err != nil {
					return // the drain deadline: the close abandons what runs
				}
			}
			if sent := c.w.flushed(); sent != nil {
				waited = true
				select {
				case <-sent:
				case <-wait.Done():
					return // the drain deadline: the close drops what is unsent
				}
			}
		}
		if !waited {
			return
		}
	}
}

// errStop is a connection's close, the server stopping.
var errStop = errors.New("core: the server stopped")

// errDrain is a connection's close at the drain's end, a request of it still
// running, which the drain abandoned (§10.1).
var errDrain = errors.New("core: the drain abandoned a request still running")

// errNoBudgets is a server built without the budgets its pools need.
var errNoBudgets = errors.New("no budgets")

// errNoConns is a server built without the node's connection count, whose
// limit every accept would silently not take.
var errNoConns = errors.New("no Budgets.Conns, the node's connection count")

// register adds a connection to the registry, and reports false when the
// server is not serving: such a connection is closed at once, before it reads,
// so Stop's snapshot is never missed.
func (s *Server) register(c *Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != adapter.StateServing {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

// unregister drops a connection from the registry once its teardown ended.
func (s *Server) unregister(c *Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

// Addrs is every address each listener is bound on now, by service and
// network, in a fresh map the caller owns, slices included: each address
// as the settings name it, its port the one bound, so a port of 0 is
// resolved and a wildcard such as 0.0.0.0 is reported as itself, never as
// the [::] its socket reports; an address Reconfigure added included and
// one it removed gone. It is empty before Start, after Stop, and while
// serving on an empty Addrs. The node builds each Serving from it.
func (s *Server) Addrs() map[adapter.Socket][]netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[adapter.Socket][]netip.AddrPort)
	for _, b := range s.bound {
		for _, svc := range b.l.Services {
			k := adapter.Socket{Service: svc, Network: b.l.Network}
			m[k] = append(m[k], b.addr)
		}
	}
	return m
}

// Health is the server's state with the conditions its sockets' own evidence
// derives: a lost listener raises adapter_listener_lost until its next
// accepted connection. The server reports no other condition.
//
// decision: no self-probe. Orchestrators probe the HTTP endpoints, never the
// protocol ports: a TCP probe on 445 or 2049 opens a connection the adapter
// charges and logs (RFC 20 section 3.7).
func (s *Server) Health() adapter.Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := adapter.Health{State: s.state}
	now := s.sh.clock.Now()
	for _, b := range s.bound {
		if b.lost(now) {
			h.Conditions = []string{conditionListenerLost}
			break
		}
	}
	return h
}

// Connections lists the connections open now, as the API's client list reads
// them: each with its Protocol, the first service its listener names, its
// remote address, the sessions it carries, which its protocol is asked for as the
// list is read, and its accept time (RFC 20 section 3.4).
func (s *Server) Connections() iter.Seq[adapter.ConnInfo] {
	s.mu.RLock()
	conns := make([]*Conn, 0, len(s.conns))
	for c := range s.conns {
		if c.datagram {
			// A datagram is a connection of one record to core alone: the
			// client list names the clients connected, and a host sending
			// datagrams holds no connection.
			continue
		}
		conns = append(conns, c)
	}
	s.mu.RUnlock()
	return func(yield func(adapter.ConnInfo) bool) {
		for _, c := range conns {
			info := adapter.ConnInfo{Protocol: c.service, Remote: c.remoteAddr, Since: c.since}
			if c.session != nil {
				info.Session = c.session()
			}
			if !yield(info) {
				return
			}
		}
	}
}
