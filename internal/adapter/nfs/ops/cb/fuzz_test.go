package cb

import (
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among every struct the generator wrote the callback program's codec
// for: what decodes takes no more than the bytes, and re-encodes to bytes that
// decode, whole, to the same value (RFC 20 section 5.4). Seeded, for every
// struct, with each golden CB_COMPOUND's arguments and results;
// TestGoldenCompounds holds the decode to those bytes, and wire's own
// FuzzCodec the generator's runtime.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	for _, tc := range goldenCB {
		c, err := wire.ParseCall(golden(f, tc.name+"-call"))
		if err != nil {
			f.Fatal(err)
		}
		rep, err := wire.ParseReply(golden(f, tc.name+"-reply"))
		if err != nil {
			f.Fatal(err)
		}
		for i := range kinds {
			f.Add(append([]byte{byte(i)}, c.Args()...))
			f.Add(append([]byte{byte(i)}, rep.Body...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := int(in[0])%kinds, in[1:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, Vers)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(Vers, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(out.B, Vers); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
