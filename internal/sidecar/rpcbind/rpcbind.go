// Package rpcbind is the system rpcbind registration (RFC 20 section 3.5):
// while the NFS adapter serves, it registers MOUNT, NLM and NSM, the NFS
// auxiliary services, with the host's own rpcbind over its local socket, and
// unregisters them before the adapter drains. It speaks rpcbind version 4
// (RFC 1833) through the NFS wire package's RPC header and record mark.
package rpcbind

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
)

// rpcbind's program, the version spoken and the procedures called (RFC 1833
// section 2.2).
const (
	rpcbProg  = 100000 // RPCBPROG
	rpcbVers  = 4      // RPCBVERS4
	procSet   = 1      // RPCBPROC_SET
	procUnset = 2      // RPCBPROC_UNSET
	procDump  = 4      // RPCBPROC_DUMP
	accepted  = 1      // a SET's or UNSET's bool result when rpcbind made the change
)

// XDR's widths, as the rpcb structure and the DUMP reply's list use them.
const (
	xdrUnit = 4 // XDR pads every field to four bytes
	xdrWord = 4 // an unsigned int, a bool, a string's length, a list's follows flag
)

// A universal address ends in its port's two octets, the high one first
// (RFC 1833 section 2.1).
const (
	octetBits  = 8
	octetMax   = 1<<octetBits - 1
	portFields = 2
)

// ioBound bounds one Sync's exchange with rpcbind, a local daemon that
// answers at once or not at all.
const ioBound = 5 * time.Second

// program is one auxiliary service as rpcbind keys it: the service's name in
// a Serving's Listeners, its RPC program and the version registered.
type program struct {
	service    string
	prog, vers uint32
}

// defaultPrograms are MOUNT version 3, NLM version 4 and NSM version 1.
var defaultPrograms = []program{
	{service: "mount", prog: 100005, vers: 3},
	{service: "nlm", prog: 100021, vers: 4},
	{service: "nsm", prog: 100024, vers: 1},
}

// The address families a mapping is registered for, as indexes of a netids
// entry.
const (
	famIPv4  = iota // a netid of IPv4 addresses
	famIPv6         // a netid of IPv6 addresses
	families        // how many families a network is registered on
)

// netids are the networks a mapping is registered on, by a Socket's network
// and the address family bound.
var netids = map[string][families]string{"tcp": {famIPv4: "tcp", famIPv6: "tcp6"}, "udp": {famIPv4: "udp", famIPv6: "udp6"}}

// registrable is every netid a mapping is registered on, from netids.
var registrable = func() []string {
	var all []string
	for _, ids := range netids {
		all = append(all, ids[:]...)
	}
	return all
}()

// Sidecar registers the NFS auxiliary services with the host's rpcbind
// through the local socket at socket.
type Sidecar struct {
	socket   string
	programs []program
	owner    string
	// owned is each program's ports at the last Syncs, so one with no
	// adapter serving still knows which mappings are this node's. The
	// runner holds a mutex across each Sync, so nothing else guards it.
	owned ports
}

// ports are the ports a program's service is served at, by program.
type ports map[uint32]map[uint16]bool

// New is the sidecar that registers through the rpcbind socket at socket.
// An empty socket is a host with no rpcbind.
func New(socket string) *Sidecar {
	return &Sidecar{socket: socket, programs: defaultPrograms, owner: strconv.Itoa(os.Geteuid()), owned: ports{}}
}

// Name is the sidecar's name in logs and health.
func (*Sidecar) Name() string { return "rpcbind" }

// Adapters is the adapter it serves.
func (*Sidecar) Adapters() []string { return []string{"nfs"} }

// Sync registers with the host's rpcbind the mappings serving's Listeners
// give and unsets this node's others. It reads rpcbind's whole table first,
// with one DUMP, and changes only mappings that are this node's: none yet,
// or one at a port this node serves or served the program at. A mapping at
// any other port is another owner's, whoever rpcbind names its owner: Sync
// never sets over it or unsets it, registers every other mapping it may, and
// then fails naming each one held.
//
// ponytail: the table is read once and the calls follow, two requests.
// rpcbind refuses a SET over a mapping at another address, so the window is
// an UNSET's: a mapping read at this node's port, then unset and set again by
// another process at its own port, which the node's UNSET then removes.
// rpcbind offers no compare-and-set; the window is one round trip on a local
// socket. Read the table again before each UNSET if such a clash is seen.
func (s *Sidecar) Sync(ctx context.Context, serving []adapter.Serving) error {
	// decision: an empty socket path, or a host with no rpcbind socket, is
	// synced as matched, with nothing registered. Such a host is the port
	// mapper sidecar's to answer, and a sidecar failing there for good would
	// hold sidecar_failed on every such host. Withdraw it once the port
	// mapper lands.
	if s.socket == "" {
		return nil
	}
	want, now := wanted(s.programs, serving)
	// Until a Sync succeeds, the ports of every earlier one stay the node's.
	own := union(now, s.owned)
	s.owned = own
	var d net.Dialer
	nc, err := d.DialContext(ctx, "unix", s.socket)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("rpcbind: %w", err)
	}
	defer func() { _ = nc.Close() }()
	stop := bound(ctx, nc)
	defer stop()
	c := &conn{nc: nc}

	table, err := c.dump()
	if err != nil {
		return err
	}
	unset, set, held := plan(s.programs, table, want, own)
	var errs []error
	for _, m := range unset {
		errs = append(errs, c.change(procUnset, rpcb{prog: m.prog, vers: m.vers, netid: m.netid, owner: s.owner}))
	}
	for _, m := range set {
		m.owner = s.owner
		errs = append(errs, c.change(procSet, m))
	}
	for _, h := range held {
		// decision: NSM held by the host's own rpc.statd fails here like any
		// other holder, MOUNT and NLM registered beside it. A client's
		// SM_NOTIFY after its reboot then reaches the host's rpc.statd, not
		// the node, so the node never learns of the reboot and keeps the NLM
		// locks that client held. A host serving NFSv3 locks runs no
		// rpc.statd of its own; the failure stays visible until it does.
		errs = append(errs, fmt.Errorf("rpcbind: %s, program %d version %d on %s, is held by %q at %s",
			s.service(h.prog), h.prog, h.vers, h.netid, h.owner, h.addr))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.owned = now
	return nil
}

// service is the name of the service registered under prog.
func (s *Sidecar) service(prog uint32) string {
	for _, p := range s.programs {
		if p.prog == prog {
			return p.service
		}
	}
	return "unknown"
}

// rpcb is one rpcbind mapping (RFC 1833 section 2.2): a program, its version,
// the network, the universal address and the owner rpcbind names.
type rpcb struct {
	prog, vers         uint32
	netid, addr, owner string
}

// key is what rpcbind keys a mapping by: program, version and network.
type key struct {
	prog, vers uint32
	netid      string
}

func (m rpcb) key() key { return key{m.prog, m.vers, m.netid} }

// wanted is the mappings serving gives for programs, and the ports each
// program's service is served at. A program is registered on each network
// and address family its service is bound on, at the port bound, with the
// family's unspecified address as the universal address.
//
// decision: a listener on :: registers only the IPv6 netid, since the
// adapter binds each address on its family's network, tcp6 or udp6, which
// sets IPV6_V6ONLY: an IPv4 client cannot reach it. Register the IPv4 netid
// too if the adapter ever binds :: as one dual-stack socket.
//
// ponytail: one universal address per netid, whatever Addrs holds, since
// rpcbind keys a mapping by program, version and network and a client asks
// for a port. Register per address if a client is seen to need it.
func wanted(programs []program, serving []adapter.Serving) ([]rpcb, ports) {
	var want []rpcb
	at := ports{}
	for _, sv := range serving {
		for _, p := range programs {
			for _, network := range slices.Sorted(maps.Keys(netids)) {
				addrs := slices.Clone(sv.Listeners[adapter.Socket{Service: p.service, Network: network}])
				slices.SortFunc(addrs, netip.AddrPort.Compare)
				var done [families]bool
				for _, ap := range addrs {
					if at[p.prog] == nil {
						at[p.prog] = map[uint16]bool{}
					}
					at[p.prog][ap.Port()] = true
					fam, unspec := famIPv4, netip.IPv4Unspecified()
					if !ap.Addr().Unmap().Is4() {
						fam, unspec = famIPv6, netip.IPv6Unspecified()
					}
					if done[fam] {
						continue
					}
					done[fam] = true
					want = append(want, rpcb{prog: p.prog, vers: p.vers, netid: netids[network][fam],
						addr: universal(netip.AddrPortFrom(unspec, ap.Port()))})
				}
			}
		}
	}
	return want, at
}

// union is every port of a and of b.
func union(a, b ports) ports {
	u := ports{}
	for _, p := range []ports{a, b} {
		for prog, at := range p {
			if u[prog] == nil {
				u[prog] = map[uint16]bool{}
			}
			maps.Copy(u[prog], at)
		}
	}
	return u
}

// plan is what Sync changes in table to register want: the mappings to
// unset, those to set, and those another owner holds where want has one. A
// mapping of a program, version and network want could register is this
// node's when its port is one own holds for its program; any other is
// another owner's, never unset and never set over. A mapping of any other
// program, version or network is left alone.
func plan(programs []program, table, want []rpcb, own ports) (unset, set, held []rpcb) {
	wants := map[key]rpcb{}
	for _, w := range want {
		wants[w.key()] = w
	}
	managed := func(k key) bool {
		return slices.ContainsFunc(programs, func(p program) bool { return p.prog == k.prog && p.vers == k.vers })
	}
	matched, blocked := map[key]bool{}, map[key]bool{}
	for _, m := range table {
		k := m.key()
		if !slices.Contains(registrable, k.netid) || !managed(k) {
			continue
		}
		w, ok := wants[k]
		switch ap, parsed := parseUniversal(m.addr); {
		case ok && m.addr == w.addr:
			matched[k] = true
		case parsed && own[k.prog][ap.Port()]:
			unset = append(unset, m)
		case ok:
			blocked[k] = true
			held = append(held, m)
		}
	}
	for _, w := range want {
		if !matched[w.key()] && !blocked[w.key()] {
			set = append(set, w)
		}
	}
	return unset, set, held
}

// universal is ap's universal address: its address, then its port's two
// octets, each as a decimal, joined by dots (RFC 1833 section 2.1).
func universal(ap netip.AddrPort) string {
	return fmt.Sprintf("%s.%d.%d", ap.Addr(), ap.Port()>>octetBits, ap.Port()&octetMax)
}

// parseUniversal reads a universal address, as rpcbind's table gives one, as
// an address and port; ok is false for one that is not an IP address and its
// port's two octets.
func parseUniversal(s string) (netip.AddrPort, bool) {
	f := strings.Split(s, ".")
	if len(f) <= portFields {
		return netip.AddrPort{}, false
	}
	hi, err1 := strconv.ParseUint(f[len(f)-2], 10, octetBits)
	lo, err2 := strconv.ParseUint(f[len(f)-1], 10, octetBits)
	a, err3 := netip.ParseAddr(strings.Join(f[:len(f)-portFields], "."))
	if err1 != nil || err2 != nil || err3 != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(a, uint16(hi<<octetBits|lo)), true
}

// appendRpcb appends m as RFC 1833's rpcb: r_prog, r_vers, then r_netid,
// r_addr and r_owner as XDR strings.
func appendRpcb(dst []byte, m rpcb) []byte {
	dst = binary.BigEndian.AppendUint32(dst, m.prog)
	dst = binary.BigEndian.AppendUint32(dst, m.vers)
	for _, s := range []string{m.netid, m.addr, m.owner} {
		dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
		dst = append(dst, s...)
		dst = append(dst, make([]byte, pad(len(s)))...)
	}
	return dst
}

// pad is the zero bytes that follow n bytes of an XDR string.
func pad(n int) int { return (xdrUnit - n%xdrUnit) % xdrUnit }

// appendCall appends rpcbind procedure proc's call for xid, with AUTH_NONE,
// args after its header, as one record.
func appendCall(dst []byte, xid, proc uint32, args []byte) []byte {
	at := len(dst)
	dst = wire.AppendCall(append(dst, make([]byte, wire.RecordMarkLen)...), xid, rpcbProg, rpcbVers, proc,
		wire.Auth{Flavour: wire.AuthNone}, wire.Auth{Flavour: wire.AuthNone})
	dst = append(dst, args...)
	wire.AppendRecordMark(dst[at:at], len(dst)-at-wire.RecordMarkLen)
	return dst
}

// errList is a DUMP reply that is not RFC 1833's rpcblist.
var errList = errors.New("rpcbind: the DUMP reply is not a list of mappings")

// decodeDump reads a DUMP reply's results, RFC 1833's rpcblist: each mapping
// after a follows flag of 1, the list ended by a flag of 0, which is the
// reply's last word. Every length lies inside b.
func decodeDump(b []byte) ([]rpcb, error) {
	var out []rpcb
	word := func() (uint32, bool) {
		if len(b) < xdrWord {
			return 0, false
		}
		v := binary.BigEndian.Uint32(b)
		b = b[xdrWord:]
		return v, true
	}
	str := func() (string, bool) {
		n, ok := word()
		end := uint64(n) + uint64(pad(int(n%xdrUnit)))
		if !ok || end > uint64(len(b)) {
			return "", false
		}
		s := string(b[:n])
		b = b[end:]
		return s, true
	}
	for {
		follows, ok := word()
		switch {
		case !ok || follows > 1:
			return nil, errList
		case follows == 0 && len(b) != 0:
			return nil, fmt.Errorf("%w: %d bytes past its end", errList, len(b))
		case follows == 0:
			return out, nil
		}
		var m rpcb
		var ok1, ok2, ok3, ok4, ok5 bool
		m.prog, ok1 = word()
		m.vers, ok2 = word()
		m.netid, ok3 = str()
		m.addr, ok4 = str()
		m.owner, ok5 = str()
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return nil, fmt.Errorf("%w: mapping %d is cut short", errList, len(out))
		}
		out = append(out, m)
	}
}

// conn is one exchange with rpcbind over its local socket.
type conn struct {
	nc  net.Conn
	xid uint32
}

// bound ends nc's I/O at ioBound or when ctx ends, the earlier; stop clears
// the ctx watch.
func bound(ctx context.Context, nc net.Conn) (stop func() bool) {
	_ = nc.SetDeadline(time.Now().Add(ioBound))
	return context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Unix(1, 0)) })
}

// call sends procedure proc with args and returns an accepted success's
// results.
func (c *conn) call(proc uint32, args []byte) ([]byte, error) {
	c.xid++
	if _, err := c.nc.Write(appendCall(nil, c.xid, proc, args)); err != nil {
		return nil, fmt.Errorf("rpcbind: %w", err)
	}
	rec, err := readRecord(c.nc)
	if err != nil {
		return nil, fmt.Errorf("rpcbind: %w", err)
	}
	rep, err := wire.ParseReply(rec)
	switch {
	case err != nil:
		return nil, fmt.Errorf("rpcbind: %w", err)
	case rep.XID != c.xid:
		return nil, fmt.Errorf("rpcbind: a reply to xid %d, want %d", rep.XID, c.xid)
	case rep.Denied || rep.Stat != wire.AcceptSuccess:
		return nil, fmt.Errorf("rpcbind: procedure %d refused: denied %t, state %d", proc, rep.Denied, rep.Stat)
	}
	return rep.Body, nil
}

// dump reads rpcbind's whole table.
func (c *conn) dump() ([]rpcb, error) {
	body, err := c.call(procDump, nil)
	if err != nil {
		return nil, err
	}
	return decodeDump(body)
}

// change sets or unsets m, proc saying which, and fails when rpcbind answers
// false.
func (c *conn) change(proc uint32, m rpcb) error {
	body, err := c.call(proc, appendRpcb(nil, m))
	if err != nil {
		return err
	}
	if len(body) < xdrWord || binary.BigEndian.Uint32(body) != accepted {
		verb := "set"
		if proc == procUnset {
			verb = "unset"
		}
		return fmt.Errorf("rpcbind: refused to %s program %d version %d on %s", verb, m.prog, m.vers, m.netid)
	}
	return nil
}

// readRecord reads one record off r, its fragments joined, at most
// wire.MaxFragments of them and wire.MaxRecord bytes in all (RFC 5531
// section 11).
func readRecord(r io.Reader) ([]byte, error) {
	var rec []byte
	for range wire.MaxFragments {
		var mark [wire.RecordMarkLen]byte
		if _, err := io.ReadFull(r, mark[:]); err != nil {
			return nil, err
		}
		n, last, err := wire.Fragment(mark[:])
		if err != nil {
			return nil, err
		}
		if len(rec)+n > wire.MaxRecord {
			return nil, fmt.Errorf("a record past %d bytes", wire.MaxRecord)
		}
		at := len(rec)
		rec = append(rec, make([]byte, n)...)
		if _, err := io.ReadFull(r, rec[at:]); err != nil {
			return nil, err
		}
		if last {
			return rec, nil
		}
	}
	return nil, fmt.Errorf("a record past %d fragments", wire.MaxFragments)
}
