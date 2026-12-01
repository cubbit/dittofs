package nfsclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// The services a Host runs, as Received names them.
const (
	ServicePortmap = "portmap" // the port mapper, over TCP
	ServiceNLM     = "nlm"     // the NLM callback service, over TCP
	ServiceNSM     = "nsm"     // the NSM service, over UDP
)

// portmapPort is the port mapper's well-known port, which Host.Dial maps to
// the port mapper's real one (RFC 1833).
const portmapPort = 111

// Received is one call a Host received.
type Received struct {
	Service          string         // ServicePortmap, ServiceNLM or ServiceNSM
	Network          string         // "tcp" or "udp"
	From             netip.AddrPort // the address the call came from
	Prog, Vers, Proc uint32
	Args             []byte
}

// Action is what a Host does with a call: answer it, the default, or one of
// the faults its script injects.
type Action struct {
	Silent  bool   // never answer it, the connection left open
	Close   bool   // close the connection unanswered; over UDP, as Silent
	Results []byte // an accepted success's results; nil: the default results
}

// Script decides the Action for each call a Host receives; nil answers every
// call with its default results: the port mapper's GETPORT the port of the
// Host's NLM service over TCP or its NSM service over UDP, 0 for any other
// mapping, and every other call no results.
type Script func(Received) Action

// Host is a client host scripted for the calls a server makes to it: a port
// mapper and an NLM callback service over TCP, and an NSM service over UDP,
// each on a port of its own at one loopback address. It keeps every call it
// received with its source address, and answers as its script says; the
// refusals and silences a script asks for are fault injection.
type Host struct {
	Addr netip.Addr

	script Script
	pmap   net.Listener
	nlm    net.Listener
	nsm    net.PacketConn
	wg     sync.WaitGroup

	mu       sync.Mutex
	calls    []Received
	accepted map[string]int
	open     map[net.Conn]struct{}
	closed   bool
	changed  chan struct{} // closed and replaced on every call received and every connection opened or closed
}

// NewHost starts a Host at addr, each service on a port the system picks.
func NewHost(addr netip.Addr, script Script) (*Host, error) {
	h := &Host{Addr: addr, script: script, accepted: map[string]int{}, open: map[net.Conn]struct{}{}, changed: make(chan struct{})}
	at := netip.AddrPortFrom(addr, 0).String()
	var err error
	if h.pmap, err = net.Listen("tcp", at); err != nil {
		return nil, fmt.Errorf("nfsclient: the port mapper at %s: %w", at, err)
	}
	if h.nlm, err = net.Listen("tcp", at); err != nil {
		_ = h.pmap.Close()
		return nil, fmt.Errorf("nfsclient: the NLM service at %s: %w", at, err)
	}
	if h.nsm, err = net.ListenPacket("udp", at); err != nil {
		_, _ = h.pmap.Close(), h.nlm.Close()
		return nil, fmt.Errorf("nfsclient: the NSM service at %s: %w", at, err)
	}
	h.wg.Add(3)
	go h.accept(ServicePortmap, h.pmap)
	go h.accept(ServiceNLM, h.nlm)
	go h.serveUDP(h.nsm)
	return h, nil
}

// Close stops every service and closes every connection, and returns once
// the Host's goroutines have.
func (h *Host) Close() error {
	h.mu.Lock()
	nsm := h.nsm
	h.mu.Unlock()
	err := errors.Join(h.pmap.Close(), h.nlm.Close(), ignoreClosed(nsm.Close()))
	h.mu.Lock()
	h.closed = true
	for nc := range h.open {
		_ = nc.Close()
	}
	h.mu.Unlock()
	h.wg.Wait()
	return err
}

// StopNSM closes the NSM service's socket, its port left closed, so a
// datagram sent there is refused at once; the port mapper still names it.
func (h *Host) StopNSM() error {
	h.mu.Lock()
	nsm := h.nsm
	h.mu.Unlock()
	return nsm.Close()
}

// StartNSM opens the NSM service again on the port StopNSM closed.
func (h *Host) StartNSM() error {
	nsm, err := net.ListenPacket("udp", netip.AddrPortFrom(h.Addr, h.Port(ServiceNSM)).String())
	if err != nil {
		return fmt.Errorf("nfsclient: the NSM service again: %w", err)
	}
	h.mu.Lock()
	h.nsm = nsm
	h.mu.Unlock()
	h.wg.Add(1)
	go h.serveUDP(nsm)
	return nil
}

// Port is the port service listens on.
func (h *Host) Port(service string) uint16 {
	switch service {
	case ServicePortmap:
		return portOf(h.pmap.Addr())
	case ServiceNLM:
		return portOf(h.nlm.Addr())
	case ServiceNSM:
		h.mu.Lock()
		defer h.mu.Unlock()
		return portOf(h.nsm.LocalAddr())
	}
	return 0
}

// Calls is every call received so far, in the order received.
func (h *Host) Calls() []Received {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// Accepted is how many connections service has accepted.
func (h *Host) Accepted(service string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.accepted[service]
}

// Open is how many connections to the Host are open now, every service's.
func (h *Host) Open() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.open)
}

// Until returns once cond holds, checked now and again after every call the
// Host receives and every connection it opens or closes, or ctx's error once
// ctx ends.
func (h *Host) Until(ctx context.Context, cond func() bool) error {
	for {
		h.mu.Lock()
		ch := h.changed
		h.mu.Unlock()
		if cond() {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// DialHosts is a DialClient reaching hosts: a dial to a Host's address at port 111
// reaches that Host's port mapper, and every other dial is made as it is, from
// from over network.
func DialHosts(hosts ...*Host) func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
	return func(ctx context.Context, network string, from netip.Addr, to netip.AddrPort) (net.Conn, error) {
		for _, h := range hosts {
			if h.Addr == to.Addr() && to.Port() == portmapPort {
				to = netip.AddrPortFrom(to.Addr(), h.Port(ServicePortmap))
			}
		}
		var d net.Dialer
		switch local := netip.AddrPortFrom(from, 0); network {
		case "tcp":
			d.LocalAddr = net.TCPAddrFromAddrPort(local)
		case "udp":
			d.LocalAddr = net.UDPAddrFromAddrPort(local)
		}
		return d.DialContext(ctx, network, to.String())
	}
}

// event wakes every Until, under h.mu.
func (h *Host) event() {
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Host) accept(service string, l net.Listener) {
	defer h.wg.Done()
	for {
		nc, err := l.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = nc.Close()
			return
		}
		h.accepted[service]++
		h.open[nc] = struct{}{}
		h.event()
		h.mu.Unlock()
		h.wg.Add(1)
		go h.serveTCP(service, nc)
	}
}

// serveTCP answers the calls on nc until it closes or the script closes it.
func (h *Host) serveTCP(service string, nc net.Conn) {
	defer h.wg.Done()
	defer func() {
		_ = nc.Close()
		h.mu.Lock()
		delete(h.open, nc)
		h.event()
		h.mu.Unlock()
	}()
	c := &Client{conn: nc}
	from := addrPort(nc.RemoteAddr())
	for {
		rec, err := c.readRecord()
		if err != nil {
			return
		}
		reply, act, ok := h.answer(service, "tcp", from, rec)
		switch {
		case !ok || act.Close:
			return
		case act.Silent:
			continue
		}
		if err := c.Send(reply); err != nil {
			return
		}
	}
}

// serveUDP answers the NSM service's datagrams on nsm until it closes.
func (h *Host) serveUDP(nsm net.PacketConn) {
	defer h.wg.Done()
	buf := make([]byte, 64<<10)
	for {
		n, src, err := nsm.ReadFrom(buf)
		if err != nil {
			return
		}
		reply, act, ok := h.answer(ServiceNSM, "udp", addrPort(src), slices.Clone(buf[:n]))
		if !ok || act.Close || act.Silent {
			continue
		}
		_, _ = nsm.WriteTo(reply, src)
	}
}

// answer records the call rec holds and builds its reply as the script says;
// ok false for a record that is no call, which no reply answers.
func (h *Host) answer(service, network string, from netip.AddrPort, rec []byte) (reply []byte, act Action, ok bool) {
	call, err := wire.ParseCall(rec)
	if err != nil {
		return nil, Action{}, false
	}
	got := Received{
		Service: service, Network: network, From: from,
		Prog: call.Program(), Vers: call.Version(), Proc: call.Procedure(),
		Args: slices.Clone(call.Args()),
	}
	h.mu.Lock()
	h.calls = append(h.calls, got)
	h.event()
	h.mu.Unlock()
	if h.script != nil {
		act = h.script(got)
	}
	results := act.Results
	if results == nil && service == ServicePortmap {
		results = h.getport(got)
	}
	return append(wire.AppendAccepted(nil, call.XID(), wire.AcceptSuccess), results...), act, true
}

// getport is the port mapper's default results: for GETPORT, the port of the
// NLM service over TCP or of the NSM service over UDP, 0 for any other
// mapping (RFC 1833 section 3.2); for any other procedure, none.
func (h *Host) getport(c Received) []byte {
	const procGetport, protoTCP, protoUDP = 3, 6, 17
	if c.Proc != procGetport {
		return nil
	}
	var port uint16
	if len(c.Args) >= 12 {
		prog, vers, prot := binary.BigEndian.Uint32(c.Args), binary.BigEndian.Uint32(c.Args[4:]), binary.BigEndian.Uint32(c.Args[8:])
		switch {
		case prog == wire.ProgNLM && vers == wire.VersNLM4 && prot == protoTCP:
			port = h.Port(ServiceNLM)
		case prog == wire.ProgNSM && vers == wire.VersNSM1 && prot == protoUDP:
			port = h.Port(ServiceNSM)
		}
	}
	return binary.BigEndian.AppendUint32(nil, uint32(port))
}

// ignoreClosed is err but for a socket StopNSM already closed.
func ignoreClosed(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func portOf(a net.Addr) uint16 { return addrPort(a).Port() }

func addrPort(a net.Addr) netip.AddrPort {
	switch a := a.(type) {
	case *net.TCPAddr:
		ap := a.AddrPort()
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	case *net.UDPAddr:
		ap := a.AddrPort()
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	return netip.AddrPort{}
}
