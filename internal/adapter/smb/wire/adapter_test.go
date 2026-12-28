package wire_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// adapterV1 is version 1's bytes, which a node of any later version must still
// read: a changed layout takes another version, never these bytes.
var adapterV1 = []byte{1}

func TestAdapterBytes(t *testing.T) {
	if got := wire.AppendAdapter([]byte("before")); !bytes.Equal(got, append([]byte("before"), adapterV1...)) {
		t.Errorf("AppendAdapter wrote %x after what it was given, want %x", got, adapterV1)
	}
	for _, c := range []struct {
		name string
		b    []byte
		want error
	}{
		{"no bytes, as every record holds today", nil, nil},
		{"an empty value", []byte{}, nil},
		{"version 1", adapterV1, nil},
		{"version 0", []byte{0}, wire.ErrAdapterVersion},
		{"a later version", []byte{2}, wire.ErrAdapterVersion},
		{"a later version with fields", []byte{2, 1}, wire.ErrAdapterVersion},
		{"version 1 with a byte past it", []byte{1, 0}, wire.ErrAdapterCorrupt},
	} {
		if err := wire.DecodeAdapter(c.b); !errors.Is(err, c.want) {
			t.Errorf("%s: DecodeAdapter(%x) = %v, want %v", c.name, c.b, err, c.want)
		}
	}
}

// Whatever a record holds, the bytes accepted are none or those a node writes,
// so nothing this version cannot read is taken for the empty state.
func FuzzAdapter(f *testing.F) {
	for _, b := range [][]byte{nil, adapterV1, {0}, {2}, {1, 0}} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		known := len(b) == 0 || bytes.Equal(b, wire.AppendAdapter(nil))
		if err := wire.DecodeAdapter(b); (err == nil) != known {
			t.Errorf("DecodeAdapter(%x) = %v, want it accepted: %v", b, err, known)
		}
	})
}
