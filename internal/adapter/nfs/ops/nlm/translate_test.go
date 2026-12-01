package nlm

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"math/bits"
	"math/rand/v2"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// golden is the bytes of wire's golden file name, its comments and spacing
// dropped.
func golden(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../../wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	return b
}

// callArgs is the arguments of the call in wire's golden file name.
func callArgs(t testing.TB, name string) []byte {
	t.Helper()
	c, err := wire.ParseCall(golden(t, name))
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	return c.Args()
}

// unhex is s in hex, "-" for no bytes.
func unhex(t *testing.T, s string) []byte {
	t.Helper()
	if s == "-" {
		return []byte{}
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return b
}

// Each row of testdata/owners.golden goes svid and oh -> Name -> svid and oh,
// giving its golden Name one way and its golden svid and oh the other, and
// the owner merges and splits: a field mapped differently, a little-endian
// svid, an oh padded into the Name, or an owner that stacks fails here.
func TestOwnersGolden(t *testing.T) {
	data, err := os.ReadFile("testdata/owners.golden")
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			t.Fatalf("owners.golden: %q is not svid, oh, Name", line)
		}
		rows++
		sv, oh, name := unhex(t, f[0]), unhex(t, f[1]), unhex(t, f[2])
		svid := binary.BigEndian.Uint32(sv)

		o, err := owner(svid, oh)
		if err != nil {
			t.Errorf("owner(%#x, %x): %v, want Name %x", svid, oh, err, name)
			continue
		}
		if !bytes.Equal(o.Name, name) || o.Stack || o.Client != 0 {
			t.Errorf("owner(%#x, %x) = Name %x, Stack %v, Client %d; want Name %x, Stack false, Client 0", svid, oh, o.Name, o.Stack, o.Client, name)
		}
		gotSvid, gotOH := holder(vfs.LockOwner{Name: name})
		if gotSvid != svid || !bytes.Equal(gotOH, oh) {
			t.Errorf("holder(Name %x) = svid %#x, oh %x; want svid %#x, oh %x", name, gotSvid, gotOH, svid, oh)
		}
	}
	if rows == 0 {
		t.Fatal("owners.golden holds no row")
	}
}

// An oh of 1,020 bytes makes a Name of 1,024, the most RFC 14 holds; one of
// 1,021 is refused, never truncated.
func TestOwnerRefusesAnOHPast1020(t *testing.T) {
	o, err := owner(7, bytes.Repeat([]byte{'a'}, 1020))
	if err != nil || len(o.Name) != 1024 {
		t.Errorf("an oh of 1,020 bytes: Name of %d bytes, %v; want 1,024 bytes, no error", len(o.Name), err)
	}
	if o, err := owner(7, bytes.Repeat([]byte{'a'}, 1021)); !errors.Is(err, errOwnerTooLong) {
		t.Errorf("an oh of 1,021 bytes: Name of %d bytes, %v; want errOwnerTooLong", len(o.Name), err)
	}
}

// A length of 0 reaches the last byte, 2^64-1, whatever the offset; any other
// range ends at offset + length - 1, and one ending past 2^64-1 is NLM4_FBIG,
// never wrapped to a range at the file's start.
func TestLockRange(t *testing.T) {
	const top = math.MaxUint64
	for _, tc := range []struct {
		off, n uint64
		want   vfs.ByteRange
		fbig   bool
	}{
		{0, 0, vfs.ByteRange{Offset: 0, Length: top}, false},
		{5, 0, vfs.ByteRange{Offset: 5, Length: top}, false},
		{top, 0, vfs.ByteRange{Offset: top, Length: top}, false},
		{0, 1, vfs.ByteRange{Offset: 0, Length: 1}, false},
		{100, 20, vfs.ByteRange{Offset: 100, Length: 20}, false},
		{top, 1, vfs.ByteRange{Offset: top, Length: 1}, false},
		{0, top, vfs.ByteRange{Offset: 0, Length: top}, false},
		{2, top - 1, vfs.ByteRange{Offset: 2, Length: top - 1}, false},
		{top, 2, vfs.ByteRange{}, true},
		{1, top, vfs.ByteRange{Offset: 1, Length: top}, false},
		{2, top, vfs.ByteRange{}, true},
		{3, top - 1, vfs.ByteRange{}, true},
	} {
		got, err := lockRange(tc.off, tc.n)
		if tc.fbig {
			if !errors.Is(err, errFBig) {
				t.Errorf("lockRange(%d, %d) = %+v, %v; want errFBig", tc.off, tc.n, got, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("lockRange(%d, %d) = %+v, %v; want %+v", tc.off, tc.n, got, err, tc.want)
		}
	}
}

// checkLockReq holds lockReq's answer for a and wait to the rules, worked out
// here apart from the code: a request with an oh past 1,020 bytes is
// errOwnerTooLong; else one whose last byte passes 2^64-1 is errFBig; else
// one range, exclusive as asked, from the offset, a length of 0 reaching the
// last byte; the owner svid big-endian then oh, merging; a reclaim as asked;
// and a callback wait only where block and wait are both set.
func checkLockReq(t *testing.T, a *nlm4LockArgs, wait bool, got vfs.LockReq, err error) {
	t.Helper()
	l := a.Lock
	_, carry := bits.Add64(l.Offset, l.Length-1, 0)
	switch {
	case len(l.OH) > 1020:
		if !errors.Is(err, errOwnerTooLong) {
			t.Fatalf("lockReq of an oh of %d bytes: %+v, %v; want errOwnerTooLong", len(l.OH), got, err)
		}
		return
	case l.Length != 0 && carry != 0:
		if !errors.Is(err, errFBig) {
			t.Fatalf("lockReq of offset %d, length %d: %+v, %v; want errFBig", l.Offset, l.Length, got, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("lockReq of %+v: %v, want a request", l, err)
	}
	wantLen := l.Length
	if wantLen == 0 {
		wantLen = math.MaxUint64
	}
	want := vfs.LockRange{ByteRange: vfs.ByteRange{Offset: l.Offset, Length: wantLen}, Exclusive: a.Exclusive}
	if len(got.Ranges) != 1 || got.Ranges[0] != want {
		t.Fatalf("lockReq of offset %d, length %d, exclusive %v: ranges %+v, want [%+v]", l.Offset, l.Length, a.Exclusive, got.Ranges, want)
	}
	name := append(binary.BigEndian.AppendUint32(nil, l.Svid), l.OH...)
	if !bytes.Equal(got.Owner.Name, name) || got.Owner.Stack {
		t.Fatalf("lockReq of svid %#x, oh %x: owner %x, stack %v; want %x, false", l.Svid, l.OH, got.Owner.Name, got.Owner.Stack, name)
	}
	wantWait := vfs.WaitNone
	if a.Block && wait {
		wantWait = vfs.WaitCallback
	}
	if got.Wait != wantWait || got.Reclaim != a.Reclaim || got.Replay != nil {
		t.Fatalf("lockReq of block %v, reclaim %v, wait %v: Wait %v, Reclaim %v, Replay %v; want %v, %v, nil",
			a.Block, a.Reclaim, wait, got.Wait, got.Reclaim, got.Replay, wantWait, a.Reclaim)
	}
}

// Every generated nlm4_lockargs maps to a LockReq or a named refusal, never a
// default: offsets and lengths drawn about 0 and 2^64-1, owner handles about
// 1,020 bytes, every flag both ways.
func TestEveryLockArgsMapsToARequestOrARefusal(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	edge := func() uint64 {
		switch r.IntN(4) {
		case 0:
			return uint64(r.IntN(3))
		case 1:
			return math.MaxUint64 - uint64(r.IntN(3))
		case 2:
			return 1<<63 + uint64(r.IntN(3)) - 1
		}
		return r.Uint64()
	}
	for range 20000 {
		ohLen := r.IntN(1025)
		if r.IntN(2) == 0 {
			ohLen = 1018 + r.IntN(5)
		}
		oh := make([]byte, ohLen)
		for i := range oh {
			oh[i] = byte(r.Uint32())
		}
		a := &nlm4LockArgs{
			Block: r.IntN(2) == 0, Exclusive: r.IntN(2) == 0, Reclaim: r.IntN(2) == 0, State: r.Uint32(),
			Lock: nlm4Lock{OH: oh, Svid: r.Uint32(), Offset: edge(), Length: edge()},
		}
		wait := r.IntN(2) == 0
		got, err := lockReq(a, wait)
		checkLockReq(t, a, wait, got, err)
	}
}

// knfsd's captured blocking exclusive LOCK, decoded by the generated codec,
// is svid 1's owner over the whole file, waiting for a callback, at NSM state
// 3, from host ditto0926: the request a Linux client sends for fcntl(F_SETLKW)
// over a whole file.
func TestCapturedLockCall(t *testing.T) {
	var a nlm4LockArgs
	args := callArgs(t, "knfsd-nfs3-nlm-lock-call")
	if n, err := a.DecodeWire(args, wire.VersNLM4); err != nil || n != len(args) {
		t.Fatalf("decode: %d of %d bytes, %v", n, len(args), err)
	}
	if string(a.Lock.CallerName) != "ditto0926" || a.State != 3 || !a.Block || !a.Exclusive || a.Reclaim {
		t.Fatalf("decoded caller %q, state %d, block %v, exclusive %v, reclaim %v; want ditto0926, 3, true, true, false",
			a.Lock.CallerName, a.State, a.Block, a.Exclusive, a.Reclaim)
	}
	got, err := lockReq(&a, true)
	if err != nil {
		t.Fatal(err)
	}
	want := vfs.LockRange{ByteRange: vfs.ByteRange{Offset: 0, Length: math.MaxUint64}, Exclusive: true}
	if len(got.Ranges) != 1 || got.Ranges[0] != want || got.Wait != vfs.WaitCallback {
		t.Errorf("ranges %+v, wait %v; want [%+v], WaitCallback", got.Ranges, got.Wait, want)
	}
	if name := unhex(t, "000000013140646974746f30393236"); !bytes.Equal(got.Owner.Name, name) {
		t.Errorf("owner %x, want %x", got.Owner.Name, name)
	}
}

// Each fsh4_access and fsh4_mode is Access and Deny of read data and write
// data, delete never; a value past either set is refused.
func TestShareMode(t *testing.T) {
	const r, w = vfs.Access(0x1), vfs.Access(0x2) // ReadData, WriteData
	for _, tc := range []struct {
		mode, access uint32
		acc, deny    vfs.Access
		refused      bool
	}{
		{fsmDN, fsaNone, 0, 0, false},
		{fsmDW, fsaNone, 0, w, false},
		{fsmDN, fsaR, r, 0, false},
		{fsmDR, fsaW, w, r, false},
		{fsmDW, fsaRW, r | w, w, false},
		{fsmDRW, fsaR, r, r | w, false},
		{4, fsaR, 0, 0, true},
		{fsmDN, 4, 0, 0, true},
		{math.MaxUint32, math.MaxUint32, 0, 0, true},
	} {
		acc, deny, err := shareMode(tc.mode, tc.access)
		if tc.refused {
			if !errors.Is(err, errShareMode) {
				t.Errorf("shareMode(%d, %d) = %#x, %#x, %v; want errShareMode", tc.mode, tc.access, acc, deny, err)
			}
			continue
		}
		if err != nil || acc != tc.acc || deny != tc.deny {
			t.Errorf("shareMode(%d, %d) = %#x, %#x, %v; want %#x, %#x", tc.mode, tc.access, acc, deny, err, tc.acc, tc.deny)
		}
	}
}

// A host's NSM state is its Boot big-endian in the low four bytes, so state 5
// is 0,0,0,0,0,0,0,5 and a later state's bytes sort after an earlier one's.
func TestBoot(t *testing.T) {
	if got, want := boot(5), [8]byte{0, 0, 0, 0, 0, 0, 0, 5}; got != want {
		t.Errorf("boot(5) = %v, want %v", got, want)
	}
	for _, p := range [][2]uint32{{1, 2}, {255, 256}, {0x7fffffff, 0x80000000}, {0, math.MaxUint32}} {
		a, b := boot(p[0]), boot(p[1])
		if bytes.Compare(a[:], b[:]) >= 0 {
			t.Errorf("boot(%d) = %v does not sort before boot(%d) = %v", p[0], a, p[1], b)
		}
	}
}

// A caller_name of 1,008 bytes gives a Name of 1,024 bytes, which the service
// takes as an NLM host's record; one of 1,009 is refused before it.
func TestTheServiceTakesTheLongestHostName(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	src := netip.MustParseAddr("192.0.2.7")
	name, err := wire.NLMHostName(bytes.Repeat([]byte{'h'}, 1008), src)
	if err != nil || len(name) != 1024 {
		t.Fatalf("NLMHostName of 1,008 bytes: %d bytes, %v; want 1,024, no error", len(name), err)
	}
	c := rn.Mem.Admin()
	c.Caps = vfs.NLMCaps
	info := vfs.ClientInfo{Protocol: vfs.ProtocolNLM, Name: name, Boot: boot(5), Recovery: 4} // RecoverNotice
	if _, _, err := rn.Mem.Connect(t.Context(), c, info, &vfstest.Callbacks{}); err != nil {
		t.Errorf("Connect of a 1,024-byte Name: %v, want a client", err)
	}
	if _, err := wire.NLMHostName(bytes.Repeat([]byte{'h'}, 1009), src); !errors.Is(err, wire.ErrNLMNameTooLong) {
		t.Errorf("NLMHostName of 1,009 bytes: %v, want ErrNLMNameTooLong", err)
	}
}
