package nlm

import (
	"bytes"
	"encoding/binary"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// xdr is a second XDR reader, written from RFC 4506 for these tests apart
// from the generator's runtime: big-endian words, an opaque's length then its
// bytes padded to four, a bool 0 or 1. ok turns false at the first field the
// bytes cannot hold, and stays false.
type xdr struct {
	b  []byte
	n  int
	ok bool
}

func (x *xdr) word() uint32 {
	if !x.ok || len(x.b)-x.n < 4 {
		x.ok = false
		return 0
	}
	v := binary.BigEndian.Uint32(x.b[x.n:])
	x.n += 4
	return v
}

func (x *xdr) hyper() uint64 {
	hi := x.word()
	return uint64(hi)<<32 | uint64(x.word())
}

func (x *xdr) flag() bool {
	v := x.word()
	if v > 1 {
		x.ok = false
	}
	return v == 1
}

// opaque reads at most max bytes; the padding must be there, its bytes any.
func (x *xdr) opaque(max int) []byte {
	n := x.word()
	padded := (uint64(n) + 3) &^ 3
	if !x.ok || uint64(n) > uint64(max) || padded > uint64(len(x.b)-x.n) {
		x.ok = false
		return nil
	}
	v := x.b[x.n : x.n+int(n)]
	x.n += int(padded)
	return v
}

// lockArgs reads nlm4_lockargs (RFC 1813 section 6.1.4 and X/Open XNFS):
// cookie, block, exclusive, nlm4_lock, reclaim, state; the netobjs and the
// caller_name at most 1,024 bytes each.
func lockArgs(b []byte) (nlm4LockArgs, int, bool) {
	x := &xdr{b: b, ok: true}
	var a nlm4LockArgs
	a.Cookie = x.opaque(1024)
	a.Block = x.flag()
	a.Exclusive = x.flag()
	a.Lock.CallerName = x.opaque(1024)
	a.Lock.FH = x.opaque(1024)
	a.Lock.OH = x.opaque(1024)
	a.Lock.Svid = x.word()
	a.Lock.Offset = x.hyper()
	a.Lock.Length = x.hyper()
	a.Reclaim = x.flag()
	a.State = x.word()
	return a, x.n, x.ok
}

// sameLockArgs compares two nlm4_lockargs by their bytes, an empty opaque
// equal to a nil one.
func sameLockArgs(a, b nlm4LockArgs) bool {
	return bytes.Equal(a.Cookie, b.Cookie) && bytes.Equal(a.Lock.CallerName, b.Lock.CallerName) &&
		bytes.Equal(a.Lock.FH, b.Lock.FH) && bytes.Equal(a.Lock.OH, b.Lock.OH) &&
		a.Block == b.Block && a.Exclusive == b.Exclusive && a.Reclaim == b.Reclaim && a.State == b.State &&
		a.Lock.Svid == b.Lock.Svid && a.Lock.Offset == b.Lock.Offset && a.Lock.Length == b.Lock.Length
}

// be is XDR's encoding of each word.
func be(ws ...uint32) []byte {
	var b []byte
	for _, w := range ws {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

// opq is an XDR opaque of b.
func opq(b []byte) []byte {
	return append(append(be(uint32(len(b))), b...), make([]byte, (4-len(b)%4)%4)...)
}

// lockArgsBytes is nlm4_lockargs with oh and the range given, the rest fixed.
func lockArgsBytes(oh []byte, off, n uint64) []byte {
	b := cat(opq([]byte("ck")), be(1, 1), opq([]byte("host")), opq(make([]byte, 20)), opq(oh), be(7))
	b = binary.BigEndian.AppendUint64(b, off)
	b = binary.BigEndian.AppendUint64(b, n)
	return append(b, be(0, 5)...)
}

// cat is parts end to end.
func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// FuzzNLMLock decodes an input as nlm4_lockargs with the generated codec and
// with the second reader above, and translates what decodes into a LockReq:
// no panic; the decoder takes no more than the bytes, and decodes exactly
// where the second reader does, to the same value and length; and the
// request is the one checkLockReq works out, or its named refusal, never a
// default (RFC 21 section 11.6). Seeded with knfsd's captured LOCK, every
// truncation of it, corrupt lengths and flags, and the boundary owners and
// ranges.
func FuzzNLMLock(f *testing.F) {
	captured := callArgs(f, "knfsd-nfs3-nlm-lock-call")
	f.Add(captured, true)
	for i := 0; i < len(captured); i += 3 {
		f.Add(captured[:i], true)
	}
	for _, at := range []int{0, 8, 12, 16} { // a length or a flag set past its bounds
		bad := bytes.Clone(captured)
		binary.BigEndian.PutUint32(bad[at:], 0xfffffff0)
		f.Add(bad, false)
	}
	f.Add(lockArgsBytes(make([]byte, 1020), 0, 0), true)
	f.Add(lockArgsBytes(make([]byte, 1021), 0, 0), true)
	f.Add(lockArgsBytes(nil, math.MaxUint64, 2), true)
	f.Add(lockArgsBytes(nil, math.MaxUint64, 1), true)
	f.Add(lockArgsBytes(make([]byte, 1025), 0, 0), true)

	f.Fuzz(func(t *testing.T, b []byte, wait bool) {
		var a nlm4LockArgs
		n, err := a.DecodeWire(b, wire.VersNLM4)
		want, wn, ok := lockArgs(b)
		if (err == nil) != ok {
			t.Fatalf("the codec decodes %x with %v; the second reader decodes it %v", b, err, ok)
		}
		if err != nil {
			return
		}
		if n < 0 || n > len(b) || n != wn {
			t.Fatalf("the codec took %d bytes of %d, the second reader %d", n, len(b), wn)
		}
		if !sameLockArgs(a, want) {
			t.Fatalf("the codec read %+v, the second reader %+v", a, want)
		}
		req, err := lockReq(&a, wait)
		checkLockReq(t, &a, wait, req, err)
	})
}

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among every struct the generator wrote NLM's codec for: what decodes
// takes no more than the bytes, and re-encodes to bytes that decode, whole,
// to the same value (RFC 20 section 5.4). A reply's arm decodes only beside
// its status, so a struct holding one never decodes. Seeded with every NLM
// golden file for every struct. A round trip alone passes where encoder and
// decoder share a bug: FuzzNLMLock holds nlm4_lockargs to a second reader,
// and wire's own FuzzCodec the generator's runtime.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	files, err := filepath.Glob("../../wire/testdata/golden/*nlm*.hex")
	if err != nil || len(files) == 0 {
		f.Fatalf("no NLM golden file found: %v", err)
	}
	for _, name := range files {
		c, err := wire.ParseCall(golden(f, strings.TrimSuffix(filepath.Base(name), ".hex")))
		if err != nil {
			continue // a reply
		}
		for i := range kinds {
			f.Add(append([]byte{byte(i)}, c.Args()...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := int(in[0])%kinds, in[1:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, wire.VersNLM4)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(wire.VersNLM4, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(out.B, wire.VersNLM4); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
