//go:build portmap_system

package rpcbind_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/sidecar/rpcbind"
	"github.com/cubbit/dittofs/pkg/adapter"
)

// hostSocket is the host rpcbind's local socket.
const hostSocket = "/run/rpcbind.sock"

// stallBound bounds each exchange the test has with rpcbind, a call over a
// socket or one rpcinfo run, so a stalled rpcbind fails the step that waited
// on it rather than the whole test's timeout.
const stallBound = 10 * time.Second

// Program numbers from RFC 5531's transient range, which no host service
// registers, under which the test registers MOUNT, NLM and NSM.
const (
	mountProg = 0x40d1f005
	nlmProg   = 0x40d1f021
	nsmProg   = 0x40d1f024
)

// The versions registered, the ports the serving set carries, and a port no
// node in the test serves at, held by another owner.
const (
	mountVers, nlmVers, nsmVers = 3, 4, 1
	tcpPort, udpPort, otherPort = 12049, 40001, 1000
)

// rpcbind's programs, versions and procedures the test calls itself (RFC
// 1833): portmap version 2's GETPORT, rpcbind version 4's SET, UNSET and
// GETADDR, and the IP protocol numbers GETPORT takes.
const (
	rpcbProg     = 100000
	pmapVers     = 2
	rpcbVers     = 4
	procSet      = 1
	procUnset    = 2
	procGetport  = 3
	procGetaddr  = 3
	ipprotoTCP   = 6
	ipprotoUDP   = 17
	xdrUnit      = 4
	rpcbindPort  = "111"
	maxDatagram  = 64 << 10
	unspecified4 = "0.0.0.0"
	unspecified6 = "::"
	loopback4    = "127.0.0.1"
	loopback6    = "::1"
	octetBits    = 8
	octetMask    = 1<<octetBits - 1
	accepted     = 1 // a SET's or UNSET's bool result
)

// registered is each program the test registers, with its version.
var registered = []struct {
	name       string
	prog, vers uint32
}{{"mount", mountProg, mountVers}, {"nlm", nlmProg, nlmVers}, {"nsm", nsmProg, nsmVers}}

var netids = []string{"tcp", "udp", "tcp6", "udp6"}

// serving is one NFS adapter whose MOUNT, NLM and NSM are bound over TCP and
// UDP on an IPv4 and an IPv6 loopback address.
func serving() []adapter.Serving {
	l := map[adapter.Socket][]netip.AddrPort{}
	for _, svc := range []string{"mount", "nlm", "nsm"} {
		for network, port := range map[string]uint16{"tcp": tcpPort, "udp": udpPort} {
			l[adapter.Socket{Service: svc, Network: network}] = []netip.AddrPort{
				netip.AddrPortFrom(netip.MustParseAddr(loopback4), port),
				netip.AddrPortFrom(netip.MustParseAddr(loopback6), port),
			}
		}
	}
	return []adapter.Serving{{Adapter: "nfs", Listeners: l}}
}

// portOf is the port a netid's mapping is registered at in serving.
func portOf(netid string) uint16 {
	if strings.HasPrefix(netid, "tcp") {
		return tcpPort
	}
	return udpPort
}

// universal is a universal address (RFC 1833 section 2.1).
func universal(host string, port uint16) string {
	return fmt.Sprintf("%s.%d.%d", host, port>>octetBits, port&octetMask)
}

// appendString appends s as an XDR string.
func appendString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	dst = append(dst, s...)
	return append(dst, make([]byte, (xdrUnit-len(s)%xdrUnit)%xdrUnit)...)
}

// rpcbArgs is RFC 1833's rpcb.
func rpcbArgs(prog, vers uint32, netid, addr string) []byte {
	b := binary.BigEndian.AppendUint32(nil, prog)
	b = binary.BigEndian.AppendUint32(b, vers)
	return appendString(appendString(appendString(b, netid), addr), "")
}

// call sends one call to rpcbind over network at addr, a stream's with its
// record mark, and returns an accepted success's results.
func call(t *testing.T, network, addr string, vers, proc uint32, args []byte) ([]byte, error) {
	t.Helper()
	nc, err := net.Dial(network, addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = nc.Close() }()
	if err := nc.SetDeadline(time.Now().Add(stallBound)); err != nil {
		return nil, err
	}
	stream := network != "udp"
	msg := wire.AppendCall(nil, 1, rpcbProg, vers, proc, wire.Auth{Flavour: wire.AuthNone}, wire.Auth{Flavour: wire.AuthNone})
	msg = append(msg, args...)
	if stream {
		msg = append(wire.AppendRecordMark(nil, len(msg)), msg...)
	}
	if _, err := nc.Write(msg); err != nil {
		return nil, err
	}
	var rec []byte
	if stream {
		var mark [wire.RecordMarkLen]byte
		if _, err := io.ReadFull(nc, mark[:]); err != nil {
			return nil, err
		}
		n, _, err := wire.Fragment(mark[:])
		if err != nil {
			return nil, err
		}
		rec = make([]byte, n)
		if _, err := io.ReadFull(nc, rec); err != nil {
			return nil, err
		}
	} else {
		rec = make([]byte, maxDatagram)
		n, err := nc.Read(rec)
		if err != nil {
			return nil, err
		}
		rec = rec[:n]
	}
	rep, err := wire.ParseReply(rec)
	if err != nil {
		return nil, err
	}
	if rep.Denied || rep.Stat != wire.AcceptSuccess {
		return nil, fmt.Errorf("refused: denied %t, state %d", rep.Denied, rep.Stat)
	}
	return rep.Body, nil
}

// change sets or unsets one mapping over network at addr and reports
// whether rpcbind accepted it.
func change(t *testing.T, network, addr string, proc, prog, vers uint32, netid, uaddr string) bool {
	t.Helper()
	body, err := call(t, network, addr, rpcbVers, proc, rpcbArgs(prog, vers, netid, uaddr))
	if err != nil {
		t.Fatalf("rpcbind procedure %d of %d/%d on %s: %v", proc, prog, vers, netid, err)
	}
	return len(body) >= xdrUnit && binary.BigEndian.Uint32(body) == accepted
}

// local sets or unsets a mapping over the local socket, as this test's user.
func local(t *testing.T, proc, prog, vers uint32, netid, uaddr string) bool {
	t.Helper()
	return change(t, "unix", hostSocket, proc, prog, vers, netid, uaddr)
}

// lookup is the port rpcbind gives for prog and vers on netid, 0 for none: by
// portmap's GETPORT for tcp and udp, and by GETADDR over the netid's own
// loopback transport for tcp6 and udp6, since rpcbind answers GETADDR for
// the netid the query came on.
func lookup(t *testing.T, prog, vers uint32, netid string) uint16 {
	t.Helper()
	network := strings.TrimSuffix(netid, "6")
	if !strings.HasSuffix(netid, "6") {
		proto := uint32(ipprotoTCP)
		if network == "udp" {
			proto = ipprotoUDP
		}
		args := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, prog), vers)
		args = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(args, proto), 0)
		body, err := call(t, network, net.JoinHostPort(loopback4, rpcbindPort), pmapVers, procGetport, args)
		if err != nil || len(body) < xdrUnit {
			t.Fatalf("GETPORT %d/%d on %s: %x, %v", prog, vers, netid, body, err)
		}
		return uint16(binary.BigEndian.Uint32(body))
	}
	body, err := call(t, network, net.JoinHostPort(loopback6, rpcbindPort), rpcbVers, procGetaddr, rpcbArgs(prog, vers, netid, ""))
	if err != nil || len(body) < xdrUnit {
		t.Fatalf("GETADDR %d/%d on %s: %x, %v", prog, vers, netid, body, err)
	}
	n := binary.BigEndian.Uint32(body)
	if n == 0 {
		return 0
	}
	if int(n) > len(body)-xdrUnit {
		t.Fatalf("GETADDR %d/%d on %s: an address of %d bytes in %d", prog, vers, netid, n, len(body))
	}
	uaddr := string(body[xdrUnit : xdrUnit+n])
	f := strings.Split(uaddr, ".")
	var hi, lo uint16
	if _, err := fmt.Sscanf(f[len(f)-2]+" "+f[len(f)-1], "%d %d", &hi, &lo); err != nil {
		t.Fatalf("GETADDR %d/%d on %s: address %q: %v", prog, vers, netid, uaddr, err)
	}
	return hi<<octetBits | lo
}

// checkRegistered fails unless every program is at its port on every netid.
func checkRegistered(t *testing.T) {
	t.Helper()
	for _, r := range registered {
		for _, netid := range netids {
			if got := lookup(t, r.prog, r.vers, netid); got != portOf(netid) {
				t.Errorf("%s (%d version %d) on %s: port %d, want %d", r.name, r.prog, r.vers, netid, got, portOf(netid))
			}
		}
	}
}

// The sidecar registers MOUNT, NLM and NSM with the host's rpcbind under
// three unused program numbers, replaces a mapping at its own port, leaves
// one at any other port in place and names it, and unregisters its own and
// nothing else once nothing serves.
func TestSyncAgainstTheHostRPCBind(t *testing.T) {
	if _, err := os.Stat(hostSocket); err != nil {
		t.Skipf("no host rpcbind: %v; install and start rpcbind", err)
	}
	t.Cleanup(func() {
		for _, r := range registered {
			for _, netid := range netids {
				local(t, procUnset, r.prog, r.vers, netid, "")
			}
		}
	})
	ctx := t.Context()
	s := rpcbind.New(hostSocket)
	rpcbind.SetPrograms(s, mountProg, nlmProg, nsmProg)

	if err := s.Sync(ctx, serving()); err != nil {
		t.Fatalf("Sync over an empty table: %v", err)
	}
	checkRegistered(t)
	checkRPCInfo(t)

	if err := s.Sync(ctx, serving()); err != nil {
		t.Fatalf("Sync with the same set again: %v", err)
	}
	checkRegistered(t)

	// A mapping a killed node left at its port, at another address.
	local(t, procUnset, nlmProg, nlmVers, "tcp", "")
	if !local(t, procSet, nlmProg, nlmVers, "tcp", universal(loopback4, tcpPort)) {
		t.Fatal("setting a stale NLM mapping at the node's port was refused")
	}
	if err := s.Sync(ctx, serving()); err != nil {
		t.Fatalf("Sync over a stale mapping at the node's port: %v", err)
	}
	checkRegistered(t)

	// Another owner's mapping, at a port the node never served, set by
	// this same user: its owner is the node's, its address is not.
	local(t, procUnset, nsmProg, nsmVers, "udp", "")
	if !local(t, procSet, nsmProg, nsmVers, "udp", universal(unspecified4, otherPort)) {
		t.Fatal("setting another owner's NSM mapping was refused")
	}
	err := s.Sync(ctx, serving())
	if err == nil || !strings.Contains(err.Error(), universal(unspecified4, otherPort)) {
		t.Errorf("Sync over another owner's NSM mapping: got %v, want an error naming %s", err, universal(unspecified4, otherPort))
	}
	if got := lookup(t, nsmProg, nsmVers, "udp"); got != otherPort {
		t.Errorf("another owner's NSM mapping on udp: port %d, want %d left in place", got, otherPort)
	}

	t.Run("a mapping set over its own loopback transport", func(t *testing.T) {
		// rpcbind records a mapping set over IP from an unprivileged port as
		// owned by "unknown", and unsets one only for its owner or the
		// superuser. So the mapping is unset over the same loopback
		// transport, as its owner; an UNSET over the local socket comes from
		// this test's uid and is refused unless it runs as root.
		over := net.JoinHostPort(loopback6, rpcbindPort)
		local(t, procUnset, nlmProg, nlmVers, "tcp6", "")
		t.Cleanup(func() {
			if err := s.Sync(ctx, serving()); err != nil && !strings.Contains(err.Error(), universal(unspecified4, otherPort)) {
				t.Errorf("Sync after the loopback case: %v", err)
			}
		})
		if !change(t, "tcp", over, procSet, nlmProg, nlmVers, "tcp6", universal(unspecified6, otherPort)) {
			t.Skip("rpcbind refused a SET over loopback TCP: it was started without accepting loopback callers")
		}
		// Registered after the SET's, so it runs before the Sync above.
		t.Cleanup(func() {
			if !change(t, "tcp", over, procUnset, nlmProg, nlmVers, "tcp6", "") {
				t.Errorf("rpcbind refused to unset, over loopback TCP, the NLM tcp6 mapping set there")
			}
		})
		err := s.Sync(ctx, serving())
		if err == nil || !strings.Contains(err.Error(), universal(unspecified6, otherPort)) {
			t.Errorf("Sync over a mapping set over tcp6: got %v, want an error naming %s", err, universal(unspecified6, otherPort))
		}
		if got := lookup(t, nlmProg, nlmVers, "tcp6"); got != otherPort {
			t.Errorf("the mapping set over loopback on tcp6: port %d, want %d left in place", got, otherPort)
		}
	})

	err = s.Sync(ctx, nil)
	if err != nil {
		t.Fatalf("Sync with nothing serving: %v", err)
	}
	for _, r := range registered {
		for _, netid := range netids {
			want := uint16(0)
			if r.prog == nsmProg && netid == "udp" {
				want = otherPort
			}
			if got := lookup(t, r.prog, r.vers, netid); got != want {
				t.Errorf("after the stop, %s on %s: port %d, want %d", r.name, netid, got, want)
			}
		}
	}
}

// checkRPCInfo fails unless rpcinfo -s lists each program at its version on
// the four netids. -s asks rpcbind version 3 or 4; -p asks portmap version
// 2, which shows no tcp6 or udp6.
func checkRPCInfo(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), stallBound)
	defer cancel()
	out, err := exec.CommandContext(ctx, "rpcinfo", "-s").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (%v)", err, ctx.Err())
		}
		t.Errorf("rpcinfo -s: %v", err)
		return
	}
	for _, r := range registered {
		found := false
		for line := range strings.SplitSeq(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) < 3 || f[0] != fmt.Sprint(r.prog) {
				continue
			}
			found = true
			if !strings.Contains(","+f[1]+",", fmt.Sprintf(",%d,", r.vers)) {
				t.Errorf("rpcinfo -s: %s's versions %s, want %d among them", r.name, f[1], r.vers)
			}
			for _, netid := range netids {
				if !strings.Contains(","+f[2]+",", ","+netid+",") {
					t.Errorf("rpcinfo -s: %s's netids %s, want %s among them", r.name, f[2], netid)
				}
			}
		}
		if !found {
			t.Errorf("rpcinfo -s lists no program %d (%s):\n%s", r.prog, r.name, out)
		}
	}
}
