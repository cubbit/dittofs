package metadata

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// FuzzKeyRecordRow decodes any key suffix and value as a key record of one
// namespace. Nothing panics; a refusal is a named error; and a row it accepts
// is checked against the bytes on its own terms, not through the encoder
// alone: its kind and state are the names of the key's kind byte and the
// value's state byte, its record is the value after those two bytes and owns
// its memory, its ID escapes back to the key's string field, and the encoder
// writes the row back to the same key and value.
func FuzzKeyRecordRow(f *testing.F) {
	ns := entity.NamespaceID{9}
	prefix := keyRecordPrefix(ns)
	for _, row := range []keyRow{
		{Kind: "data-key", ID: "d1", State: "current", Record: []byte("record")},
		{Kind: "chunk-id-key", ID: "c\x00\x01", State: "destroyed"},
		{Kind: "export-key", ID: "", State: "retiring", Record: bytes.Repeat([]byte{0}, 64)},
		{Kind: "chunking-key", ID: "\x00", State: "retired", Record: []byte{1}},
	} {
		k, v, err := encodeKeyRecord(ns, row)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(k[len(prefix):], v)
	}
	f.Add([]byte{}, []byte{v1, keyCurrent})
	f.Add([]byte{keys.KeyData, 'd', 0x00}, []byte{v1, keyCurrent})
	f.Add([]byte{keys.KeyData, 'd', 0x00, 0x01, 'x'}, []byte{v1, keyCurrent})
	f.Add([]byte{0xee, 'd', 0x00, 0x01}, []byte{v1, keyCurrent})
	f.Add([]byte{keys.KeyData, 'd', 0x00, 0x01}, []byte{v1, 0xee})
	f.Add([]byte{keys.KeyData, 'd', 0x00, 0x01}, []byte{v1})
	f.Add([]byte{keys.KeyData, 'd', 0x00, 0x01}, []byte{})
	f.Add([]byte{keys.KeyData, 'd', 0x00, 0x01}, []byte{v1 + 1, keyCurrent})

	f.Fuzz(func(t *testing.T, suffix, value []byte) {
		key := append(bytes.Clone(prefix), suffix...)
		in := bytes.Clone(value)
		row, err := decodeKeyRecord(prefix, kv.KeyValue{Key: key, Value: in})
		if err != nil {
			for _, named := range []error{keys.ErrMalformed, errMalformed, codec.ErrVersion, codec.ErrTruncated, codec.ErrTrailing} {
				if errors.Is(err, named) {
					return
				}
			}
			t.Fatalf("key %x value %x: unnamed error %v", suffix, value, err)
		}

		if len(suffix) == 0 {
			t.Fatalf("value %x: decoded as kind %q from a key with no suffix", value, row.Kind)
		}
		if b, ok := keyRecordKinds[row.Kind]; !ok || b != suffix[0] {
			t.Fatalf("key %x: kind %q, want the name of kind byte %#x", suffix, row.Kind, suffix[0])
		}
		if len(value) < 2 || value[0] != v1 {
			t.Fatalf("value %x accepted, want a version byte %d and a state byte", value, v1)
		}
		if b, ok := keyRecordStates[row.State]; !ok || b != value[1] {
			t.Fatalf("value %x: state %q, want the name of state byte %#x", value, row.State, value[1])
		}
		if !bytes.Equal(row.Record, value[2:]) {
			t.Fatalf("value %x: record %x, want the bytes after the state", value, row.Record)
		}
		clear(in)
		if !bytes.Equal(row.Record, value[2:]) {
			t.Fatalf("value %x: record %x changed with the value's memory, want a copy", value, row.Record)
		}
		escaped := bytes.ReplaceAll([]byte(row.ID), []byte{0x00}, []byte{0x00, 0xff})
		if want := append(escaped, 0x00, 0x01); !bytes.Equal(suffix[1:], want) {
			t.Fatalf("key %x: ID %q, which escapes to %x, not the key's %x", suffix, row.ID, want, suffix[1:])
		}

		k, v, err := encodeKeyRecord(ns, row)
		if err != nil || !bytes.Equal(k, key) || !bytes.Equal(v, value) {
			t.Fatalf("row %+v written back as key %x value %x (%v), want key %x value %x", row, k, v, err, key, value)
		}
	})
}
