package fixture

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"

	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

const (
	// lowestPort is the lowest port freePort names, above the ones services
	// on a host commonly hold.
	lowestPort = 10000
	// ianaEphemeral is where IANA's dynamic ports start, the ephemeral
	// range's default where the system names none.
	ianaEphemeral = 49152
	// portsEnd is one past the last port.
	portsEnd = 1 << 16
	// ephemeralRange is where Linux names its ephemeral range, as "low high".
	ephemeralRange = "/proc/sys/net/ipv4/ip_local_port_range"
)

// freePort is a port no socket held for TCP or UDP when asked. It lies below
// the ephemeral range, which outgoing connections and binds to port 0 draw
// from, so neither takes it before the KDC or an adapter binds it.
//
// ponytail: a process that names the same port can still take it first,
// another fixture that drew it included, which fails this fixture's start.
// Start again on another port if that shows up.
func freePort() (int, error) {
	contents, _ := os.ReadFile(ephemeralRange) // absent outside Linux
	return freePortIn(lowestPort, belowEphemeral(string(contents)))
}

// belowEphemeral is the end of the ports freePort draws from: the first
// ephemeral port that contents, ephemeralRange's, name, or IANA's.
//
// decision: a host whose ephemeral range starts at lowestPort or below leaves
// no port outside it, so freePort draws from every port above and an outgoing
// connection may take the one it names. Overturned by such a host in CI.
func belowEphemeral(contents string) int {
	var low int
	if _, err := fmt.Sscan(contents, &low); err != nil {
		return ianaEphemeral
	}
	if low <= lowestPort {
		return portsEnd
	}
	return low
}

// defaultPorts are the ports the adapters have until a fixture enables them.
// The node refuses each to the other adapter even while its own is disabled.
var defaultPorts = []int{int(settings.DefaultNFS().Port), int(settings.DefaultSMB().Port)}

// freePortIn is a port in [low, high) that no socket holds and that is none of
// defaultPorts, the first from one drawn at random, so fixtures that start
// together rarely ask for the same.
func freePortIn(low, high int) (int, error) {
	n := high - low
	first := rand.IntN(n)
	var err error
	for i := range n {
		port := low + (first+i)%n
		if slices.Contains(defaultPorts, port) {
			err = fmt.Errorf("port %d is an adapter's default", port)
			continue
		}
		if err = bindable(port); err == nil {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free port in [%d, %d): %w", low, high, err)
}

// bindable binds port for TCP and UDP, on loopback and then on every address,
// as the KDC does, and lets it go. Loopback is asked on its own because a
// system that takes SO_REUSEADDR the BSD way binds every address beside a
// listener on loopback, which would then get the clients' connections.
func bindable(port int) error {
	for _, host := range []string{"127.0.0.1", ""} {
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		p, err := net.ListenPacket("udp", addr)
		_ = l.Close()
		if err != nil {
			return err
		}
		_ = p.Close()
	}
	return nil
}
