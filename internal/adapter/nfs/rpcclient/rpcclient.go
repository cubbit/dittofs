// Package rpcclient is the calls the NFS adapter makes to a client host: NLM's
// GRANTED and *_RES replies over TCP, NSM's SM_NOTIFY by UDP, and the port
// mapper's GETPORT that finds the port of each (RFC 20 section 3.3, RFC 21
// sections 6.1 and 6.2). Every one leaves from the floating address the host
// reached, through the adapter's DialClient, and is bounded in time whether or
// not the host answers.
package rpcclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// DialFunc is adapter.Deps.DialClient's type: it opens a connection over
// network, "tcp" or "udp", from the local address from to the host's to.
type DialFunc func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error)

// Clock is the time a Client keeps its hosts' records by: the host's in
// production, a test's own.
type Clock interface{ Now() time.Time }

// ErrUnreachable is a call no host answered: its slot or its back-off
// refused it, its port mapper or its service could not be reached, or it said
// nothing by the deadline. The service reads it as a callback that failed.
var ErrUnreachable = errors.New("rpcclient: the host is unreachable")

const (
	maxConns    = 32               // outbound connections open at once, every host's together
	maxUnproven = 16               // of those, the most held by hosts not proven
	ioBound     = 2 * time.Second  // each connection's dial, and its reply wait
	backoffFor  = 30 * time.Second // a host whose call failed is not dialled for this long
	provenFor   = 10 * time.Minute // a host that answered is proven for this long
	maxBackoffs = 4096             // back-off records kept, the oldest dropped first
	sweepEvery  = time.Second      // expired records are dropped at most this often
)

// Client makes the calls to hosts over TCP. One connection per host is kept
// while calls to it are in flight, which they share, and closed when none is
// (RFC 20 section 3.3). Each connection holds one of the client's 32 slots
// and one of the node's connection_limit, taken before its GETPORT (RFC 24
// sections 5.1 and 6.1).
type Client struct {
	dial  DialFunc
	clock Clock
	conns *resources.ConnLimit
	bound time.Duration // ioBound; a test raises it from export_test.go
	xid   atomic.Uint32

	mu       sync.Mutex
	hosts    map[netip.Addr]*hostConn
	held     int                      // slots held, every host's
	unproven int                      // slots held by hosts not proven when they took them
	backoff  map[netip.Addr]time.Time // a host's last failed call
	proven   map[netip.Addr]time.Time // a host's last answered call
	swept    time.Time                // the last sweep of the two records
}

// hostConn is one host's connection, shared by its calls in flight.
type hostConn struct {
	refs     int  // calls holding it, under Client.mu
	unproven bool // which half of the slots it took from
	ready    chan struct{}
	nc       net.Conn      // set before ready closes; nil when the dial failed
	err      error         // the dial's failure, set before ready closes; later the exchange's that broke nc, under turn
	turn     chan struct{} // held by the one call exchanging on nc
}

// New is a Client dialling through dial, nil a net.Dialer bound to the
// address a call leaves from, keeping its records on clock and counting its
// connections in conns, the node's connection_limit.
func New(dial DialFunc, clock Clock, conns *resources.ConnLimit) *Client {
	if dial == nil {
		dial = dialDefault
	}
	return &Client{
		dial:    dial,
		clock:   clock,
		conns:   conns,
		bound:   ioBound,
		hosts:   map[netip.Addr]*hostConn{},
		backoff: map[netip.Addr]time.Time{},
		proven:  map[netip.Addr]time.Time{},
	}
}

// Call makes the call of prog, vers and proc with args, its XDR arguments, to
// host's service over TCP from from, and returns its results. A connection to
// host already open carries it; otherwise one is opened: GETPORT to host's
// port mapper over TCP (RFC 1833), then a dial of the port it names, each
// connection's dial and reply wait bounded at 2 s under ctx. A host whose last
// call failed less than 30 s ago, or a full set of slots, fails at once with
// ErrUnreachable, dialling nothing and recording nothing. A host's calls are
// all to one program and version, NLM version 4's: the connection is the
// host's, not the program's.
//
// ponytail: the calls sharing a host's connection take turns on it, each
// waiting for the previous reply; match replies by xid on one reader if a
// host's calls in flight are seen queueing.
func (c *Client) Call(ctx context.Context, from, host netip.Addr, prog, vers, proc uint32, args []byte) ([]byte, error) {
	hc, first, err := c.take(host)
	if err != nil {
		return nil, err
	}
	if first {
		hc.nc, hc.err = c.open(ctx, from, host, prog, vers)
		close(hc.ready)
	}
	res, err := c.send(ctx, hc, prog, vers, proc, args)
	c.release(host, hc, err)
	return res, err
}

// take finds host's connection or takes a slot for a new one, first then
// true; or refuses the call with ErrUnreachable, recording nothing.
//
// decision: a host is proven while a call to it was answered in the last 10
// minutes, and every other host, one never seen included, takes a slot only
// while fewer than 16 are held by such hosts. Hosts that answer therefore
// always have 16 slots, and silent or forged hosts, however many and however
// new, share the other 16: at most 16 dials to silent hosts per 8 s, a call's
// longest hold. The cost is a responsive host's first call after 10 minutes of
// silence, refused while forgers fill that half.
func (c *Client) take(host netip.Addr) (_ *hostConn, first bool, _ error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	c.sweep(now)
	if t, ok := c.backoff[host]; ok && now.Sub(t) < backoffFor {
		return nil, false, fmt.Errorf("rpcclient: %w: %s failed %v ago", ErrUnreachable, host, now.Sub(t))
	}
	if hc := c.hosts[host]; hc != nil {
		hc.refs++
		return hc, false, nil
	}
	t, ok := c.proven[host]
	unproven := !ok || now.Sub(t) >= provenFor
	switch {
	case c.held >= maxConns:
		return nil, false, fmt.Errorf("rpcclient: %w: %d outbound connections open", ErrUnreachable, c.held)
	case unproven && c.unproven >= maxUnproven:
		return nil, false, fmt.Errorf("rpcclient: %w: %d connections held by hosts not proven", ErrUnreachable, c.unproven)
	}
	if err := c.conns.Take(host); err != nil {
		return nil, false, fmt.Errorf("rpcclient: %w: %w", ErrUnreachable, err)
	}
	c.held++
	if unproven {
		c.unproven++
	}
	hc := &hostConn{refs: 1, unproven: unproven, ready: make(chan struct{}), turn: make(chan struct{}, 1)}
	c.hosts[host] = hc
	return hc, true, nil
}

// open asks host's port mapper for prog's port at vers over TCP, then dials
// it, both from from.
func (c *Client) open(ctx context.Context, from, host netip.Addr, prog, vers uint32) (net.Conn, error) {
	port, err := getport(ctx, c.dial, c.bound, c.xid.Add(1), from, host, prog, vers, protoTCP)
	if err != nil {
		return nil, err
	}
	return dialBounded(ctx, c.dial, c.bound, "tcp", from, netip.AddrPortFrom(host, port))
}

// send makes one call on hc's connection once it is open and its turn comes.
// A failure that leaves the stream out of step closes it for every call
// sharing it.
func (c *Client) send(ctx context.Context, hc *hostConn, prog, vers, proc uint32, args []byte) ([]byte, error) {
	select {
	case <-hc.ready:
	case <-ctx.Done():
		return nil, silence(ctx, ctx.Err())
	}
	if hc.nc == nil {
		return nil, hc.err
	}
	select {
	case hc.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, silence(ctx, ctx.Err())
	}
	defer func() { <-hc.turn }()
	if hc.err != nil {
		return nil, hc.err
	}
	res, err := exchange(ctx, hc.nc, c.bound, c.xid.Add(1), prog, vers, proc, args)
	if errors.Is(err, ErrUnreachable) {
		hc.err = err
		_ = hc.nc.Close()
	}
	return res, err
}

// release records how host's call went and gives back its hold on hc, the
// last closing it and giving back both its slots. A call the host answered,
// whether or not it refused it, proves the host; one it did not arms its
// back-off.
func (c *Client) release(host netip.Addr, hc *hostConn, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	if err == nil || !errors.Is(err, ErrUnreachable) {
		c.proven[host] = now
		delete(c.backoff, host)
	} else {
		c.failed(host, now)
	}
	if hc.refs--; hc.refs > 0 {
		return
	}
	delete(c.hosts, host)
	if hc.nc != nil {
		_ = hc.nc.Close()
	}
	c.held--
	if hc.unproven {
		c.unproven--
	}
	c.conns.Release(host)
}

// failed arms host's back-off at now, dropping the oldest record first when
// 4,096 are kept: losing one only lets that host dial inside the 16 slots of
// hosts not proven.
//
// ponytail: the oldest is found by a scan of every record, under the lock, and
// so is each sweep's expiry; keep the records in time order if a profile shows
// either.
func (c *Client) failed(host netip.Addr, now time.Time) {
	if _, ok := c.backoff[host]; !ok && len(c.backoff) >= maxBackoffs {
		var oldest netip.Addr
		var at time.Time
		for h, t := range c.backoff {
			if !oldest.IsValid() || t.Before(at) {
				oldest, at = h, t
			}
		}
		delete(c.backoff, oldest)
	}
	c.backoff[host] = now
}

// sweep drops the back-off records older than 30 s and the proven ones older
// than 10 minutes, at most once a second on the clock, under c.mu.
func (c *Client) sweep(now time.Time) {
	if now.Sub(c.swept) < sweepEvery {
		return
	}
	c.swept = now
	for h, t := range c.backoff {
		if now.Sub(t) >= backoffFor {
			delete(c.backoff, h)
		}
	}
	for h, t := range c.proven {
		if now.Sub(t) >= provenFor {
			delete(c.proven, h)
		}
	}
}

// notifyXIDs numbers the calls Notify makes, which no Client owns.
var notifyXIDs atomic.Uint32

// Notify sends one SM_NOTIFY with args, its encoded stat_chge, to host's NSM
// service by UDP from from, at port, or with port 0 at the port host's port
// mapper names for NSM version 1 over UDP, asked over TCP, and waits for its
// reply; the whole, GETPORT included, under one 2 s deadline within ctx. It
// returns the port it sent to, 0 when GETPORT failed, so a caller resending
// asks the port mapper once. No connection is kept, and no slot is taken
// (RFC 20 section 3.3). dial nil is a net.Dialer bound to from. A host that
// says nothing in time is ErrUnreachable.
func Notify(ctx context.Context, dial DialFunc, from, host netip.Addr, port uint16, args []byte) (uint16, error) {
	if dial == nil {
		dial = dialDefault
	}
	ctx, cancel := context.WithTimeout(ctx, ioBound)
	defer cancel()
	if port == 0 {
		var err error
		if port, err = getport(ctx, dial, ioBound, notifyXIDs.Add(1), from, host, wire.ProgNSM, wire.VersNSM1, protoUDP); err != nil {
			return 0, err
		}
	}
	return port, notify(ctx, dial, from, netip.AddrPortFrom(host, port), args)
}

// notify sends SM_NOTIFY with args to to by UDP from from and waits for its
// reply, under ctx.
func notify(ctx context.Context, dial DialFunc, from netip.Addr, to netip.AddrPort, args []byte) error {
	nc, err := dialBounded(ctx, dial, ioBound, "udp", from, to)
	if err != nil {
		return err
	}
	defer func() { _ = nc.Close() }()
	stop := deadline(ctx, nc, ioBound)
	defer stop()

	xid := notifyXIDs.Add(1)
	call := wire.AppendCall(nil, xid, wire.ProgNSM, wire.VersNSM1, wire.ProcNSMNotify, wire.Auth{Flavour: wire.AuthNone}, wire.Auth{Flavour: wire.AuthNone})
	if _, err := nc.Write(append(call, args...)); err != nil {
		return silence(ctx, err)
	}
	buf := make([]byte, 1<<10)
	for {
		n, err := nc.Read(buf)
		if err != nil {
			return silence(ctx, err)
		}
		// A datagram that is not this call's reply, a late one among them,
		// is passed over: the deadline still bounds the wait.
		if rep, perr := wire.ParseReply(buf[:n]); perr == nil && rep.XID == xid {
			_, err := result(buf[:n], xid)
			return err
		}
	}
}

// dialDefault is DialClient's nil: a net.Dialer bound to from, dialling
// network.
func dialDefault(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
	var d net.Dialer
	switch local := netip.AddrPortFrom(from, 0); network {
	case "tcp":
		d.LocalAddr = net.TCPAddrFromAddrPort(local)
	case "udp":
		d.LocalAddr = net.UDPAddrFromAddrPort(local)
	default:
		return nil, fmt.Errorf("rpcclient: network %q, not tcp or udp", network)
	}
	return d.DialContext(ctx, network, to.String())
}

// dialBounded dials to over network with dial from from, never from an
// address the dialer picks, the dial bounded by bound under ctx. Its failure
// is ErrUnreachable.
func dialBounded(ctx context.Context, dial DialFunc, bound time.Duration, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
	if !from.IsValid() {
		return nil, fmt.Errorf("rpcclient: %w: no address to leave from for %s", ErrUnreachable, to)
	}
	dctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	nc, err := dial(dctx, network, from, to)
	if err != nil {
		return nil, fmt.Errorf("rpcclient: %w: dial %s %s from %s: %w", ErrUnreachable, network, to, from, err)
	}
	return nc, nil
}

// exchange sends one call for xid on the stream nc as one record and reads the
// next record as its reply, the whole bounded by bound under ctx. A reply
// that is not this call's, or does not decode, and a silence, are
// ErrUnreachable, the stream left unusable; a reply that refuses the call is
// an error of its own, the stream still in step. It returns an accepted
// success's results.
func exchange(ctx context.Context, nc net.Conn, bound time.Duration, xid, prog, vers, proc uint32, args []byte) ([]byte, error) {
	stop := deadline(ctx, nc, bound)
	defer stop()

	if len(args) > wire.MaxRecord-wire.NoneCallLen {
		return nil, fmt.Errorf("rpcclient: a call of %d argument bytes is past a record of %d", len(args), wire.MaxRecord)
	}
	call := wire.AppendCall(make([]byte, wire.RecordMarkLen, wire.RecordMarkLen+wire.NoneCallLen+len(args)), xid, prog, vers, proc, wire.Auth{Flavour: wire.AuthNone}, wire.Auth{Flavour: wire.AuthNone})
	call = append(call, args...)
	wire.AppendRecordMark(call[:0], len(call)-wire.RecordMarkLen)
	if _, err := nc.Write(call); err != nil {
		return nil, silence(ctx, err)
	}
	rec, err := readRecord(nc)
	if err != nil {
		return nil, silence(ctx, err)
	}
	return result(rec, xid)
}

// result is the results of rec, the reply to the call of xid, or why it holds
// none.
func result(rec []byte, xid uint32) ([]byte, error) {
	rep, err := wire.ParseReply(rec)
	if err != nil {
		return nil, fmt.Errorf("rpcclient: %w: %w", ErrUnreachable, err)
	}
	if rep.XID != xid {
		return nil, fmt.Errorf("rpcclient: %w: a reply to xid %d, want %d", ErrUnreachable, rep.XID, xid)
	}
	if rep.Denied || rep.Stat != wire.AcceptSuccess {
		return nil, fmt.Errorf("rpcclient: the call was refused: denied %t, state %d", rep.Denied, rep.Stat)
	}
	return rep.Body, nil
}

// silence is err, an exchange's I/O failure, as ErrUnreachable with ctx's own
// error once ctx has ended.
func silence(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return fmt.Errorf("rpcclient: %w: %w", ErrUnreachable, err)
}

// deadline bounds nc's I/O by bound and ctx's deadline, the earlier, and ends
// it once ctx ends; stop clears both and waits out an end already firing, so
// it cannot reach the next exchange on nc.
func deadline(ctx context.Context, nc net.Conn, bound time.Duration) (stop func()) {
	at := time.Now().Add(bound)
	if d, ok := ctx.Deadline(); ok && d.Before(at) {
		at = d
	}
	_ = nc.SetDeadline(at)
	fired := make(chan struct{})
	after := context.AfterFunc(ctx, func() {
		defer close(fired)
		_ = nc.SetDeadline(time.Unix(1, 0))
	})
	return func() {
		if !after() {
			<-fired
		}
		_ = nc.SetDeadline(time.Time{})
	}
}

// readRecord reads one record off nc, its fragments joined, at most
// wire.MaxFragments of them and wire.MaxRecord bytes in all (RFC 5531
// section 11).
func readRecord(nc net.Conn) ([]byte, error) {
	var rec []byte
	for range wire.MaxFragments {
		var mark [wire.RecordMarkLen]byte
		if _, err := io.ReadFull(nc, mark[:]); err != nil {
			return nil, err
		}
		n, last, err := wire.Fragment(mark[:])
		if err != nil {
			return nil, err
		}
		if len(rec)+n > wire.MaxRecord {
			return nil, fmt.Errorf("rpcclient: a record past %d bytes", wire.MaxRecord)
		}
		at := len(rec)
		rec = append(rec, make([]byte, n)...)
		if _, err := io.ReadFull(nc, rec[at:]); err != nil {
			return nil, err
		}
		if last {
			return rec, nil
		}
	}
	return nil, fmt.Errorf("rpcclient: a record past %d fragments", wire.MaxFragments)
}
