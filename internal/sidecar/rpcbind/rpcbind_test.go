package rpcbind

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/adapter"
)

// readGolden reads testdata/golden/name.hex: its bytes as hex digits, a # to
// the end of its line a comment.
func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "golden", name+".hex"))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	var digits strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	return b
}

// The SET and UNSET calls are RFC 1833's rpcb after an AUTH_NONE call header,
// as one record, byte for byte against hex written by hand from the RFC.
func TestCallsMatchGolden(t *testing.T) {
	for _, tc := range []struct {
		name      string
		xid, proc uint32
		m         rpcb
	}{
		{"set", 1, procSet, rpcb{prog: 100005, vers: 3, netid: "tcp", addr: universal(netip.MustParseAddrPort("0.0.0.0:12049")), owner: "1000"}},
		{"unset", 2, procUnset, rpcb{prog: 100021, vers: 4, netid: "udp6", owner: "1000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := appendCall(nil, tc.xid, tc.proc, appendRpcb(nil, tc.m))
			if want := readGolden(t, tc.name); !bytes.Equal(got, want) {
				t.Errorf("%s call:\ngot  %x\nwant %x", tc.name, got, want)
			}
		})
	}
}

// Universal addresses for the serving set below: TCP on 12049, the NFS
// port, which carries MOUNT, NLM and NSM, and UDP on 40001 (156*256+65),
// which carries NLM and NSM.
const (
	tcp4 = "0.0.0.0.47.17"
	tcp6 = "::.47.17"
	udp4 = "0.0.0.0.156.65"
	udp6 = "::.156.65"
)

// nfsServing is an NFS adapter bound on an IPv4 and an IPv6 address.
func nfsServing() []adapter.Serving {
	both := func(port uint16) []netip.AddrPort {
		return []netip.AddrPort{netip.MustParseAddrPort(fmt.Sprintf("[::1]:%d", port)), netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", port))}
	}
	return []adapter.Serving{{Adapter: "nfs", Listeners: map[adapter.Socket][]netip.AddrPort{
		{Service: "nfs", Network: "tcp"}:   both(12049),
		{Service: "mount", Network: "tcp"}: both(12049),
		{Service: "nlm", Network: "tcp"}:   both(12049),
		{Service: "nsm", Network: "tcp"}:   both(12049),
		{Service: "nlm", Network: "udp"}:   both(40001),
		{Service: "nsm", Network: "udp"}:   both(40001),
	}}}
}

// m is a mapping of the table, or one the sidecar sends, by its fields.
func m(prog, vers uint32, netid, addr, owner string) rpcb {
	return rpcb{prog: prog, vers: vers, netid: netid, addr: addr, owner: owner}
}

// every is the mappings nfsServing gives, each with owner.
func every(owner string) []rpcb {
	return []rpcb{
		m(100005, 3, "tcp", tcp4, owner), m(100005, 3, "tcp6", tcp6, owner),
		m(100021, 4, "tcp", tcp4, owner), m(100021, 4, "tcp6", tcp6, owner),
		m(100021, 4, "udp", udp4, owner), m(100021, 4, "udp6", udp6, owner),
		m(100024, 1, "tcp", tcp4, owner), m(100024, 1, "tcp6", tcp6, owner),
		m(100024, 1, "udp", udp4, owner), m(100024, 1, "udp6", udp6, owner),
	}
}

// without is ms less those of program prog on the networks netids.
func without(ms []rpcb, prog uint32, netids ...string) []rpcb {
	return slices.DeleteFunc(slices.Clone(ms), func(x rpcb) bool { return x.prog == prog && slices.Contains(netids, x.netid) })
}

// sorted is ms in one order, so two plans compare as sets.
func sorted(ms []rpcb) []rpcb {
	out := slices.Clone(ms)
	slices.SortFunc(out, func(a, b rpcb) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	if out == nil {
		out = []rpcb{}
	}
	return out
}

// A mapping is the node's by its port, never its owner: one at a port the
// node serves or served the program at is unset or replaced, one at any other
// port is held, never unset or set over, whoever owns it.
func TestPlan(t *testing.T) {
	other := "0.0.0.0.3.232"                                                                                      // port 1000, a host's daemon or another node
	stale := []rpcb{m(100021, 4, "tcp", "0.0.0.0.8.1", "superuser"), m(100021, 4, "tcp6", "::.8.1", "superuser")} // port 2049
	foreign := []rpcb{
		m(100021, 1, "tcp", tcp4, "superuser"),    // NLM version 1, at this node's port
		m(100005, 3, "local", "/run/x", "1000"),   // a network not registered
		m(100003, 3, "tcp", other, "superuser"),   // a program not registered
		m(100021, 4, "tcp", other+"x", "unknown"), // no IP address
	}
	for _, tc := range []struct {
		name             string
		serving          []adapter.Serving
		before           ports // the ports of earlier Syncs
		table            []rpcb
		unset, set, held []rpcb
	}{
		{name: "an empty table gets every mapping", serving: nfsServing(), set: every("")},
		{name: "a table holding every mapping changes nothing", serving: nfsServing(), table: every("superuser")},
		{
			name: "a mapping at this node's port, at another address, is replaced", serving: nfsServing(),
			table: append(without(every("superuser"), 100021, "udp"), m(100021, 4, "udp", tcp4, "superuser")),
			unset: []rpcb{m(100021, 4, "udp", tcp4, "superuser")}, set: []rpcb{m(100021, 4, "udp", udp4, "")},
		},
		{
			name: "a mapping at a port the node served before is replaced", serving: nfsServing(),
			before: ports{100021: {2049: true}},
			table:  append(without(every("superuser"), 100021, "tcp", "tcp6"), stale...),
			unset:  stale, set: []rpcb{m(100021, 4, "tcp", tcp4, ""), m(100021, 4, "tcp6", tcp6, "")},
		},
		{
			name: "another owner's mapping is held, the rest set", serving: nfsServing(),
			table: []rpcb{m(100021, 4, "tcp", other, "superuser")},
			set:   without(every(""), 100021, "tcp"), held: []rpcb{m(100021, 4, "tcp", other, "superuser")},
		},
		{
			name: "a mapping at another port is held though its owner is the node's", serving: nfsServing(),
			table: []rpcb{m(100005, 3, "tcp6", "::.3.232", "1000")},
			set:   without(every(""), 100005, "tcp6"), held: []rpcb{m(100005, 3, "tcp6", "::.3.232", "1000")},
		},
		{
			name: "NSM held by the host's rpc.statd is held, MOUNT and NLM set", serving: nfsServing(),
			table: []rpcb{
				m(100024, 1, "tcp", "0.0.0.0.3.239", "superuser"), m(100024, 1, "tcp6", "::.3.239", "superuser"),
				m(100024, 1, "udp", "0.0.0.0.3.239", "superuser"), m(100024, 1, "udp6", "::.3.239", "superuser"),
			},
			set: without(every(""), 100024, "tcp", "tcp6", "udp", "udp6"),
			held: []rpcb{
				m(100024, 1, "tcp", "0.0.0.0.3.239", "superuser"), m(100024, 1, "tcp6", "::.3.239", "superuser"),
				m(100024, 1, "udp", "0.0.0.0.3.239", "superuser"), m(100024, 1, "udp6", "::.3.239", "superuser"),
			},
		},
		{
			name:   "with nothing serving, only the node's mappings are unset",
			before: ports{100005: {12049: true}, 100021: {12049: true, 40001: true}, 100024: {12049: true, 40001: true}},
			table:  append(without(every("superuser"), 100024, "udp"), m(100024, 1, "udp", "0.0.0.0.3.239", "superuser")),
			unset:  without(every("superuser"), 100024, "udp"),
		},
		{name: "with nothing serving and no earlier Sync, nothing is unset", table: every("superuser")},
		{name: "other programs, versions and networks are left alone", serving: nfsServing(), table: foreign, set: without(every(""), 100021, "tcp"), held: foreign[3:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, now := wanted(defaultPrograms, tc.serving)
			unset, set, held := plan(defaultPrograms, tc.table, want, union(now, tc.before))
			for _, c := range []struct {
				what      string
				got, want []rpcb
			}{{"unset", unset, tc.unset}, {"set", set, tc.set}, {"held", held, tc.held}} {
				if !reflect.DeepEqual(sorted(c.got), sorted(c.want)) {
					t.Errorf("%s:\ngot  %v\nwant %v", c.what, sorted(c.got), sorted(c.want))
				}
			}
		})
	}
}

// A host with no rpcbind socket, or an empty socket path, is synced as
// matched with nothing registered.
func TestSyncWithoutASocket(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "rpcbind.sock")} {
		for _, serving := range [][]adapter.Serving{nfsServing(), nil} {
			if err := New(path).Sync(t.Context(), serving); err != nil {
				t.Errorf("Sync(%d serving) over socket %q: got %v, want nil", len(serving), path, err)
			}
		}
	}
}

// appendList appends ms as a DUMP reply's rpcblist.
func appendList(dst []byte, ms []rpcb) []byte {
	for _, x := range ms {
		dst = appendRpcb(binary.BigEndian.AppendUint32(dst, 1), x)
	}
	return binary.BigEndian.AppendUint32(dst, 0)
}

// independentUniversal reads a universal address as host and port with
// netip.ParseAddrPort, apart from parseUniversal: the port's two octets are
// the last two dot-separated decimals, each 0 to 255.
func independentUniversal(s string) (netip.AddrPort, bool) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 {
		return netip.AddrPort{}, false
	}
	j := strings.LastIndexByte(s[:i], '.')
	if j < 0 {
		return netip.AddrPort{}, false
	}
	octet := func(f string) (int, bool) {
		if f == "" || len(f) > 8 || strings.Trim(f, "0123456789") != "" {
			return 0, false
		}
		v := 0
		for _, r := range f {
			v = v*10 + int(r-'0')
		}
		return v, v <= 255
	}
	hi, ok1 := octet(s[j+1 : i])
	lo, ok2 := octet(s[i+1:])
	if !ok1 || !ok2 {
		return netip.AddrPort{}, false
	}
	host := s[:j]
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	ap, err := netip.ParseAddrPort(fmt.Sprintf("%s:%d", host, hi*256+lo))
	return ap, err == nil
}

// The DUMP reply's decoder keeps every length inside the reply and ends at
// the list's end: what it decodes re-encodes to as many bytes and decodes the
// same, and each mapping's address reads as netip.ParseAddrPort reads its
// text.
func FuzzDecodeDump(f *testing.F) {
	f.Add(appendList(nil, every("superuser")))
	f.Add(appendList(nil, nil))
	f.Add(appendList(nil, []rpcb{m(100000, 4, "local", "/run/rpcbind.sock", "superuser"), m(100021, 4, "tcp6", "fe80::1%eth0.1.2", "1000")}))
	f.Add(appendList(nil, every("1"))[:40])
	f.Fuzz(func(t *testing.T, b []byte) {
		ms, err := decodeDump(b)
		if err != nil {
			return
		}
		re := appendList(nil, ms)
		if len(re) != len(b) {
			t.Fatalf("%d mappings decoded from %d bytes re-encode to %d", len(ms), len(b), len(re))
		}
		again, err := decodeDump(re)
		if err != nil || !reflect.DeepEqual(again, ms) {
			t.Fatalf("re-encoded list decodes to %v, %v; want %v", again, err, ms)
		}
		for _, x := range ms {
			got, ok := parseUniversal(x.addr)
			want, wantOK := independentUniversal(x.addr)
			if ok != wantOK || got != want {
				t.Fatalf("address %q: parseUniversal %v %t, netip.ParseAddrPort %v %t", x.addr, got, ok, want, wantOK)
			}
		}
	})
}
