package fixture

import (
	"net"
	"runtime"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// {server} is the first IPv4 address of an interface that is up and not
// loopback, leaving out link-local addresses.
func TestAddress(t *testing.T) {
	ip := func(s string) net.Addr { return &net.IPNet{IP: net.ParseIP(s), Mask: net.CIDRMask(24, 32)} }
	up := net.FlagUp
	for _, tc := range []struct {
		name   string
		ifaces []iface
		want   string
	}{
		{"loopback only", []iface{{up | net.FlagLoopback, []net.Addr{ip("127.0.0.1")}}}, ""},
		{"down", []iface{{0, []net.Addr{ip("10.0.0.2")}}}, ""},
		{"link-local and IPv6 skipped", []iface{{up, []net.Addr{ip("169.254.1.1"), ip("fe80::1"), ip("2001:db8::1")}}}, ""},
		{"first that qualifies", []iface{
			{up | net.FlagLoopback, []net.Addr{ip("127.0.0.1")}},
			{0, []net.Addr{ip("10.0.0.2")}},
			{up, []net.Addr{ip("fe80::1"), ip("192.168.1.20")}},
			{up, []net.Addr{ip("10.1.0.4")}},
		}, "192.168.1.20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pickAddress(tc.ifaces)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The network is the one the fixture's server is on: the host's, or, for dt
// in a dtc container on a bridge network, that container's.
func TestNetwork(t *testing.T) {
	for _, c := range []struct{ in, hostnet, want string }{
		{"", "", "host"},
		{"1", "1", "host"},
		{"1", "", "container:dtc-1"},
	} {
		t.Setenv("DT_IN_CONTAINER", c.in)
		t.Setenv("DT_HOSTNET", c.hostnet)
		t.Setenv("DT_CONTAINER_NAME", "dtc-1")
		if got := Network(); got != c.want {
			t.Errorf("in %q, hostnet %q: %s, want %s", c.in, c.hostnet, got, c.want)
		}
	}
}

// What dt itself sets up in fixtures, and what it doesn't yet.
func TestUnsupported(t *testing.T) {
	mountsHere, kerberosHere, kerberosMount, lowPortHere := "only on Linux", "Kerberos only for SMB or NFS on Linux", "only on Linux", "a port below 1024 only on Linux"
	if runtime.GOOS == "linux" {
		mountsHere, kerberosHere, kerberosMount, lowPortHere = "", "", "no share over Kerberos", ""
	}
	for _, tc := range []struct {
		f    registry.Fixture
		want string
	}{
		{registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "export"}, Squash: "none", Users: []string{"1"}, Lease: "30s"}, ""},
		{registry.Fixture{Profile: "{profile}", NFS: registry.NFS{Version: "{nfs}"}}, ""},
		{registry.Fixture{Profile: "badger-s3"}, ""},
		{registry.Fixture{Profile: "badger-gcs"}, `the "badger-gcs" profile`},
		{registry.Fixture{Server: "knfsd", NFS: registry.NFS{Version: "export"}, Squash: "none", Lease: "30s"}, ""},
		{registry.Fixture{Profile: "memory", Server: "ganesha"}, "ganesha fixture"},
		{registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "4.1"}}, mountsHere},
		{registry.Fixture{Profile: "memory", NFS: registry.NFS{Version: "4.2"}}, "mount NFS 4.2"},
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Port: 445}, Shares: "s.yaml", Reset: "each"}, lowPortHere},
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Port: 1024}, Reset: "{reset}"}, ""},
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Mount: true}}, ""},
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Mount: true}, NFS: registry.NFS{Version: "4.1"}}, "both NFS and SMB"},
		{registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true}, Kerberos: true}, kerberosHere},
		{registry.Fixture{Profile: "memory", Kerberos: true}, "Kerberos only for SMB or NFS"},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Kerberos: true}, kerberosHere},
		{registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "3"}, Kerberos: true}, kerberosMount},
		{registry.Fixture{Profile: "memory", Reset: "once"}, `reset shares "once"`},
	} {
		if got := NotSetUp(&tc.f, runtime.GOOS); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%+v: %q, want %q", tc.f, got, tc.want)
		}
	}
	low := registry.Fixture{Profile: "memory", SMB: registry.SMB{Enabled: true, Port: 445}}
	if got := NotSetUp(&low, "darwin"); !strings.Contains(got, "a port below 1024 only on Linux") {
		t.Errorf("SMB on 445 on macOS: %q, want it refused, since no setpriv is there", got)
	}
}
