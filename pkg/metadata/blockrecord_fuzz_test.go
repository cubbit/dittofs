package metadata

import (
	"errors"
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

const (
	lengthWire  = 8                                    // a carried chunk's length, a uint64
	carriedWire = len(entity.ChunkHash{}) + lengthWire // one carried chunk: its hash and its length
)

// FuzzBlockRecord decodes any value as a block record. Nothing panics; a
// refusal is a named error; what it accepts fits in the value's bytes,
// records encodings only at version 2 and at least one there, and encodes
// back to a value that decodes to the same block.
func FuzzBlockRecord(f *testing.F) {
	for _, c := range contentCodecCases() {
		if c.name == "block" || c.name == "block with encodings" {
			f.Add(mustHex(c.golden)) // "block" is a record as written before encodings
		}
	}
	f.Add([]byte{blockV2})
	f.Add([]byte{v1})

	f.Fuzz(func(t *testing.T, value []byte) {
		b, err := decodeBlock(bname, value)
		if err != nil {
			for _, named := range []error{errMalformed, codec.ErrVersion, codec.ErrTruncated, codec.ErrTrailing} {
				if errors.Is(err, named) {
					return
				}
			}
			t.Fatalf("value %x: unnamed error %v", value, err)
		}

		held := len(b.Carried) * carriedWire
		for _, e := range b.Encodings {
			for _, m := range e.Material {
				held += len(m.Kind) + len(m.ID) + len(m.Fingerprint)
			}
		}
		if held > len(value) {
			t.Fatalf("value %x of %d bytes: decoded %d bytes of carried chunks and materials", value, len(value), held)
		}
		switch {
		case value[0] == v1 && len(b.Encodings) > 0:
			t.Fatalf("value %x: version 1 decoded %d encodings, want none", value, len(b.Encodings))
		case value[0] == blockV2 && len(b.Encodings) == 0:
			t.Fatalf("value %x: version 2 decoded no encodings", value)
		}

		again, err := decodeBlock(bname, encodeBlock(b))
		if err != nil || !reflect.DeepEqual(again, b) {
			t.Fatalf("value %x: re-encoded decodes to\n%+v, %v\nwant %+v", value, again, err, b)
		}
	})
}
