package metadata

import (
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

const (
	lengthWire  = 8                                    // a carried chunk's length, a uint64
	carriedWire = len(entity.ChunkHash{}) + lengthWire // one carried chunk: its hash and its length
	byteWire    = 1                                    // a uint8 or a bool
	// encodingWire is one encoding's fixed fields: its transform ID, version
	// and applied flag.
	encodingWire = transformIDLen + byteWire + byteWire
	// notBeforeAt is where a block record's NotBefore starts: after its
	// version and its state.
	notBeforeAt = byteWire + byteWire
	secondsWire = 8 // a time's seconds, an int64
)

// wrapsToZero is a block record whose NotBefore is the largest seconds and
// a nanosecond count of a whole second, which carries into the seconds and
// wraps them to the zero time's marker.
func wrapsToZero() []byte {
	b := encodeBlock(entity.Block{Size: 1})
	binary.BigEndian.PutUint64(b[notBeforeAt:], math.MaxInt64)
	binary.BigEndian.PutUint32(b[notBeforeAt+secondsWire:], uint32(time.Second))
	return b
}

// FuzzBlockRecord decodes any value as a block record. Nothing panics; a
// refusal is a named error; what it accepts fits in the value's bytes,
// records encodings only at version 2 and at least one there, and encodes
// back to a value that decodes to the same block.
func FuzzBlockRecord(f *testing.F) {
	seeds := 0
	for _, c := range contentCodecCases() {
		if strings.HasPrefix(c.name, "block") {
			f.Add(mustHex(c.golden)) // "block" is a record as written before encodings
			seeds++
		}
	}
	if seeds < 2 {
		f.Fatalf("%d block record seeds, want the records with and without encodings", seeds)
	}
	f.Add([]byte{blockV2})
	f.Add([]byte{v1})
	f.Add(wrapsToZero())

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

		held := len(b.Carried)*carriedWire + len(b.Encodings)*encodingWire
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
