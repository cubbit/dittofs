package nsm

import (
	"encoding/hex"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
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

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among every struct the generator wrote NSM's codec for: what decodes
// takes no more than the bytes, and re-encodes to bytes that decode, whole,
// to the same value (RFC 20 section 5.4). Seeded with knfsd's captured
// SM_NOTIFY for every struct; TestCapturedNotify holds the decode to the
// capture, and wire's own FuzzCodec the generator's runtime.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	c, err := wire.ParseCall(golden(f, "knfsd-nfs3-nlm-nsm-notify-call"))
	if err != nil {
		f.Fatal(err)
	}
	for i := range kinds {
		f.Add(append([]byte{byte(i)}, c.Args()...))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := int(in[0])%kinds, in[1:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, wire.VersNSM1)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(wire.VersNSM1, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(out.B, wire.VersNSM1); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
