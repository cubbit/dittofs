package fixture

import (
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

// freePort names no adapter's default port, which the node would refuse the
// other adapter. Catches a range that reaches one again.
func TestFreePortIsNoAdaptersDefault(t *testing.T) {
	for name, port := range map[string]uint16{"NFS": settings.DefaultNFS().Port, "SMB": settings.DefaultSMB().Port} {
		if port >= lowestPort {
			t.Errorf("freePort can name %s's default, %d: it draws from %d up", name, port, lowestPort)
		}
	}
}

// freePort draws from below the ephemeral range the system names, IANA's
// where it names none, and from every port above lowestPort where nothing is
// left below. Catches a port the kernel may hand to an outgoing connection.
func TestBelowEphemeral(t *testing.T) {
	for _, tc := range []struct {
		contents string
		want     int
	}{
		{"32768\t60999\n", 32768}, // Linux's default
		{"", ianaEphemeral},       // no file: macOS's and Windows's default
		{"garbage", ianaEphemeral},
		{"1024 65535", portsEnd},
	} {
		if got := belowEphemeral(tc.contents); got != tc.want {
			t.Errorf("belowEphemeral(%q) = %d, want %d", tc.contents, got, tc.want)
		}
	}
}

// Catches freePort naming a port of the range the kernel draws from, as a
// bind to port 0 does.
func TestFreePortIsBelowTheEphemeralRange(t *testing.T) {
	contents, _ := os.ReadFile(ephemeralRange)
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	if high := belowEphemeral(string(contents)); port < lowestPort || port >= high {
		t.Errorf("freePort = %d, want within [%d, %d)", port, lowestPort, high)
	}
}

// A port that a TCP listener, an outgoing TCP connection or a UDP socket holds
// is not free, whichever address holds it, since the KDC binds every address
// for both. Catches a check of TCP alone, or of 127.0.0.1 alone.
func TestFreePortInSkipsAHeldPort(t *testing.T) {
	held := func(t *testing.T, port int) {
		t.Helper()
		if got, err := freePortIn(port, port+1); err == nil {
			t.Errorf("freePortIn names %d, which is held", got)
		}
	}
	listen := func(t *testing.T, addr string) (net.Listener, error) {
		l, err := net.Listen("tcp", addr)
		if err == nil {
			t.Cleanup(func() { _ = l.Close() })
		}
		return l, err
	}
	t.Run("a TCP listener", func(t *testing.T) {
		l, err := listen(t, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		held(t, l.Addr().(*net.TCPAddr).Port)
	})
	t.Run("a TCP listener on another address", func(t *testing.T) {
		if runtime.GOOS == "darwin" {
			t.Skip("macOS lets a listener bind every address beside one on another address")
		}
		l, err := listen(t, "127.0.0.2:0")
		if err != nil {
			t.Fatal(err)
		}
		held(t, l.Addr().(*net.TCPAddr).Port)
	})
	t.Run("a TCP connection", func(t *testing.T) {
		if runtime.GOOS == "darwin" {
			t.Skip("macOS lets a listener bind a connected socket's local port")
		}
		l, err := listen(t, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		held(t, conn.LocalAddr().(*net.TCPAddr).Port)
	})
	t.Run("a UDP socket", func(t *testing.T) {
		p, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		held(t, p.LocalAddr().(*net.UDPAddr).Port)
	})
}
