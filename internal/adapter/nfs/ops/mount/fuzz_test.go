package mount

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among every struct the generator wrote a codec for: what decodes
// takes no more than the bytes, and re-encodes to bytes that decode, whole,
// to the same value, but for mountres3, whose arm only its status selects and
// which no decoder reads (RFC 20 section 5.4). Seeded with every golden file,
// and each past its RPC header, for every struct. A round trip alone passes
// where encoder and decoder share a bug: the generator's runtime, its lists
// among it, is held to a second decoder by wire's own FuzzCodec, and these
// structs' bytes by the golden replies the handler tests compare.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	files, err := filepath.Glob("../../wire/testdata/golden/*.hex")
	if err != nil || len(files) == 0 {
		f.Fatalf("no golden file found: %v", err)
	}
	for _, name := range files {
		b := golden(f, strings.TrimSuffix(filepath.Base(name), ".hex"))
		for i := range kinds {
			f.Add(append([]byte{byte(i)}, b...))
			if len(b) > replyHead {
				f.Add(append([]byte{byte(i)}, b[replyHead:]...))
			}
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := int(in[0])%kinds, in[1:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, 3)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(3, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(out.B, 3); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
