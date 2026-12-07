package node

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// A port a test names before something binds it, or probes after something
// closed it, is picked from below the system's ephemeral range. Every
// listener bound to port 0 on the host, the node's own API and metrics
// listeners among them, and every outgoing connection's local port, is
// handed a port from that range; a port the test picked from it and released
// could be handed to one of them before the bind or the probe, which then
// reaches the wrong socket.
const (
	// pickLow is the lowest port picked: above the well-known ports and the
	// low registered ones that services on a host commonly hold.
	pickLow = 10000
	// pickMin is how many ports must lie between pickLow and the ephemeral
	// range for a pick from below it to be worth taking.
	pickMin = 1000
	// ianaEphemeralLow is the start of IANA's dynamic port range, the
	// ephemeral range's default where the system names none it can read.
	ianaEphemeralLow = 49152
	// localPortRange is where Linux names its ephemeral range, for IPv4
	// and IPv6 alike, as "low high".
	localPortRange = "/proc/sys/net/ipv4/ip_local_port_range"
)

// ephemeralLow is the first port of the ephemeral range that range, the
// contents of localPortRange, names. It reports false for contents that
// name none.
func ephemeralLow(contents string) (uint16, bool) {
	f := strings.Fields(contents)
	if len(f) != 2 {
		return 0, false
	}
	lo, err := strconv.ParseUint(f[0], 10, 16)
	if err != nil {
		return 0, false
	}
	hi, err := strconv.ParseUint(f[1], 10, 16)
	if err != nil || hi < lo {
		return 0, false
	}
	return uint16(lo), true
}

// pickRange is the ports a pick draws from, [low, high), below the ephemeral
// range that range names, or the IANA default's when range is empty or names
// none. It reports false when too few ports lie below the ephemeral range.
func pickRange(contents string) (low, high uint16, ok bool) {
	high = ianaEphemeralLow
	if lo, named := ephemeralLow(contents); named {
		high = lo
	}
	if high < pickLow+pickMin {
		return 0, 0, false
	}
	return pickLow, high, true
}

// picks hands each pick in this test binary the next port of its range, from
// an offset drawn at random once, so two picks in one binary name the same
// port only once the range wraps, and two binaries on one host start apart.
var picks struct {
	once sync.Once
	mu   sync.Mutex
	low  uint16
	high uint16
	ok   bool
	next uint16
}

// freeLoopbackPort is a loopback port no listener held when it returned. It
// is drawn from below the ephemeral range, so no listener bound to port 0 and
// no outgoing connection can take it before the test binds or probes it; only
// a socket that names it can.
//
// decision: where too few ports lie below the ephemeral range, the port is
// one the system picked for a listener closed at once, which a port-0 bind
// elsewhere can take before the test's bind or probe; such a host may flake
// the tests that probe a port. Overturned by a host the tests run on whose
// ephemeral range starts below pickLow plus pickMin.
func freeLoopbackPort(t testing.TB) uint16 {
	t.Helper()
	picks.once.Do(func() {
		contents, _ := os.ReadFile(localPortRange) // absent outside Linux: the IANA default then
		picks.low, picks.high, picks.ok = pickRange(string(contents))
		if picks.ok {
			picks.next = picks.low + uint16(rand.N(int(picks.high-picks.low)))
		}
	})
	if !picks.ok {
		return systemPort(t)
	}
	picks.mu.Lock()
	defer picks.mu.Unlock()
	var last error
	for range picks.high - picks.low {
		port := picks.next
		picks.next++
		if picks.next == picks.high {
			picks.next = picks.low
		}
		if err := bindsOn(port, loopback, netip.IPv4Unspecified()); err != nil {
			last = err // held, most likely: the next port then
			continue
		}
		return port
	}
	t.Fatalf("no loopback port in [%d, %d) binds; the last bind: %v", picks.low, picks.high, last)
	return 0
}

// bindsOn reports whether port binds on each of addrs in turn, each
// listener closed before the next. The wildcard address is tried as well as
// loopback because a system that sets SO_REUSEADDR the BSD way lets a
// loopback bind succeed beside another socket's wildcard listener, which a
// probe of the port would then reach.
func bindsOn(port uint16, addrs ...netip.Addr) error {
	for _, a := range addrs {
		ln, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, port)))
		if err != nil {
			return err
		}
		if err := ln.Close(); err != nil {
			return err
		}
	}
	return nil
}

// systemPort is a loopback port the system picked for a listener the test
// closed at once.
func systemPort(t testing.TB) uint16 {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

// The pick range lies below the ephemeral range the system names, and
// falls back to IANA's default, or to none, as its contents say.
func TestPickRange(t *testing.T) {
	cases := []struct {
		contents  string
		low, high uint16
		ok        bool
	}{
		{"32768\t60999\n", pickLow, 32768, true},     // Linux's default
		{"", pickLow, ianaEphemeralLow, true},        // no file: macOS's and Windows's default
		{"garbage", pickLow, ianaEphemeralLow, true}, // unreadable contents
		{"60999 32768", pickLow, ianaEphemeralLow, true},
		{"11000 60999", pickLow, pickLow + pickMin, true}, // just enough below
		{"10999 60999", 0, 0, false},                      // one port short
		{"1024 65535", 0, 0, false},                       // the whole range ephemeral
		{"10500 65535", 0, 0, false},
	}
	for _, c := range cases {
		low, high, ok := pickRange(c.contents)
		if low != c.low || high != c.high || ok != c.ok {
			t.Errorf("pickRange(%q) = [%d, %d) %v, want [%d, %d) %v", c.contents, low, high, ok, c.low, c.high, c.ok)
		}
	}
}

// A pick lies below the ephemeral range, and two picks in a row differ.
func TestFreeLoopbackPortIsBelowTheEphemeralRange(t *testing.T) {
	contents, _ := os.ReadFile(localPortRange)
	_, high, ok := pickRange(string(contents))
	if !ok {
		t.Skipf("this host's ephemeral range, %q, leaves too few ports below it", contents)
	}
	a, b := freeLoopbackPort(t), freeLoopbackPort(t)
	for _, p := range []uint16{a, b} {
		if p < pickLow || p >= high {
			t.Errorf("freeLoopbackPort = %d, want within [%d, %d)", p, pickLow, high)
		}
	}
	if a == b {
		t.Errorf("two picks in a row: both %d, want different ports", a)
	}
}
