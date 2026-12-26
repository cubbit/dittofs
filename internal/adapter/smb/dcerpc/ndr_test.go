package dcerpc

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// ndrVector is a structure of every primitive as C706 14 lays it out: a
// 16-bit integer, a pointer to a [string], a null pointer, a pointer to a
// counted string's buffer and one byte; then the pointers' referents, "Aé" and
// a character past the basic plane, and an array of three 16-bit integers.
var ndrVector = slices.Concat(
	[]byte{0x34, 0x12, 0, 0}, // the integer, and padding before the pointer
	[]byte{0, 0, 2, 0},       // the first referent ID
	[]byte{0, 0, 0, 0},       // the null pointer
	[]byte{4, 0, 2, 0},       // the second referent ID
	[]byte{7, 0, 0, 0},       // the byte, and padding before the string
	[]byte{3, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0},
	[]byte{0x41, 0, 0xE9, 0, 0, 0, 0, 0}, // "Aé", its null, and padding
	[]byte{2, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0},
	[]byte{0x3D, 0xD8, 0x00, 0xDE}, // U+1F600
	[]byte{3, 0, 0, 0, 1, 0, 2, 0, 3, 0},
)

func TestNDRReadsItsLayout(t *testing.T) {
	r := NewReader(ndrVector)
	n, first, null, second, b := r.Uint16(), r.Pointer(), r.Pointer(), r.Pointer(), r.Bytes(1)
	s, c := r.String(), r.Chars()
	array := make([]uint16, r.Count(2))
	for i := range array {
		array[i] = r.Uint16()
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 0x1234 || !first || null || !second || !bytes.Equal(b, []byte{7}) {
		t.Errorf("the structure reads %#x, %v, %v, %v, %x; want 0x1234, a pointer, null, a pointer, 07", n, first, null, second, b)
	}
	if s != "Aé" || c != "\U0001F600" || !slices.Equal(array, []uint16{1, 2, 3}) {
		t.Errorf("the referents read %q, %q and %v; want %q, %q and [1 2 3]", s, c, array, "Aé", "\U0001F600")
	}
	if r.Len() != len(ndrVector) {
		t.Errorf("%d bytes read, want all %d", r.Len(), len(ndrVector))
	}
}

// A Writer aligns from where its buffer ended, not from the buffer's start.
func TestNDRWritesItsLayout(t *testing.T) {
	out := resources.Buf{B: []byte{0xFF}}
	w := NewWriter(&out)
	w.Uint16(0x1234)
	w.Pointer(true)
	w.Pointer(false)
	w.Pointer(true)
	w.Bytes(7)
	w.String("Aé")
	w.Chars("\U0001F600")
	w.Count(3)
	for i := range uint16(3) {
		w.Uint16(i + 1)
	}
	want(t, "the structure", out.B[1:], ndrVector)
}

// What NDR does not allow is refused, and every read after it is empty.
func TestNDRRefusals(t *testing.T) {
	str := func(maximum, offset, count byte, units ...byte) []byte {
		return append([]byte{maximum, 0, 0, 0, offset, 0, 0, 0, count, 0, 0, 0}, units...)
	}
	text := func(r *Reader) { _ = r.String() }
	chars := func(r *Reader) { r.Chars() }
	for _, c := range []struct {
		name string
		b    []byte
		read func(*Reader)
		err  error
	}{
		{"an integer cut short", []byte{1, 0, 0}, func(r *Reader) { r.Uint32() }, errShort},
		{"an integer whose padding is cut", []byte{1, 0, 0}, func(r *Reader) { r.Uint16(); r.Uint32() }, errShort},
		{"an array a byte short", []byte{2, 0, 0, 0, 1, 2, 3}, func(r *Reader) { r.Count(2) }, errShort},
		{"a string of more characters than bytes", str(9, 0, 9, 'a', 0, 0, 0), text, errShort},
		{"a string past its maximum", str(1, 0, 2, 'a', 0, 0, 0), text, errMaximum},
		{"a string not from its start", str(3, 1, 2, 'a', 0, 0, 0), text, errOffset},
		{"a string with no null", str(1, 0, 1, 'a', 0), text, errTerminator},
		{"a string of no characters", str(0, 0, 0), text, errTerminator},
		{"a null inside a string", str(3, 0, 3, 'a', 0, 0, 0, 0, 0), text, errTerminator},
		{"a surrogate that ends a string", str(1, 0, 1, 0x3D, 0xD8), chars, errSurrogate},
		{"a surrogate before no other", str(2, 0, 2, 0x3D, 0xD8, 'a', 0), chars, errSurrogate},
		{"a low surrogate first", str(2, 0, 2, 0x00, 0xDE, 0x3D, 0xD8), chars, errSurrogate},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewReader(append(c.b, 0)[:len(c.b)])
			c.read(r)
			if !errors.Is(r.Err(), c.err) {
				t.Fatalf("refused %v, want %v", r.Err(), c.err)
			}
			if n, b := r.Uint16(), r.Bytes(0); n != 0 || b != nil || !errors.Is(r.Err(), c.err) {
				t.Errorf("a read after it: %d, %v and %v, want nothing and the first refusal", n, b, r.Err())
			}
		})
	}
	// A null pointer's string, and a replaced character a client sent, are
	// both what they say.
	r := NewReader(str(5, 0, 1, 0xFD, 0xFF))
	if s := r.Chars(); s != "\uFFFD" || r.Err() != nil {
		t.Errorf("U+FFFD reads %q, %v", s, r.Err())
	}
}
