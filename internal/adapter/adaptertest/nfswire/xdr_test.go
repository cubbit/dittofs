package nfswire

import (
	"bytes"
	"math"
	"testing"
)

// TestWriterEncodesRFC4506Example builds the file example of RFC 4506 section 7,
// the "sillyprog" of user "john", its kind EXEC, its interpretor "lisp" and
// its data "(quit)", and wants the bytes the RFC prints for it, byte for
// byte: a specification's example, so an encoder that pads or lengths a field
// differently does not produce XDR. What encodes also reads back, field by
// field, to the values it was built from.
func TestWriterEncodesRFC4506Example(t *testing.T) {
	// RFC 4506 section 7, its OFFSET/HEX BYTES table, written from its rows.
	want := []byte{
		0x00, 0x00, 0x00, 0x09, // length of filename = 9
		's', 'i', 'l', 'l',
		'y', 'p', 'r', 'o',
		'g', 0x00, 0x00, 0x00, // filename characters, then 3 zero-bytes of fill
		0x00, 0x00, 0x00, 0x02, // filekind is EXEC = 2
		0x00, 0x00, 0x00, 0x04, // length of interpretor = 4
		'l', 'i', 's', 'p',
		0x00, 0x00, 0x00, 0x04, // length of owner = 4
		'j', 'o', 'h', 'n',
		0x00, 0x00, 0x00, 0x06, // length of file data = 6
		'(', 'q', 'u', 'i',
		't', ')', 0x00, 0x00, // file data bytes, then 2 zero-bytes of fill
	}

	var w Writer
	w.String("sillyprog")
	w.Uint32(2) // EXEC
	w.String("lisp")
	w.String("john")
	w.Opaque([]byte("(quit)"))

	if got := w.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("the example encodes to\n%x,\nwant\n%x", got, want)
	}

	r := NewReader(w.Bytes())
	if got, err := r.Opaque(); err != nil || string(got) != "sillyprog" {
		t.Fatalf("filename reads back as %q (%v), want \"sillyprog\"", got, err)
	}
	if got, err := r.Uint32(); err != nil || got != 2 {
		t.Fatalf("filekind reads back as %d (%v), want 2", got, err)
	}
	if got, err := r.Opaque(); err != nil || string(got) != "lisp" {
		t.Fatalf("interpretor reads back as %q (%v), want \"lisp\"", got, err)
	}
	if got, err := r.Opaque(); err != nil || string(got) != "john" {
		t.Fatalf("owner reads back as %q (%v), want \"john\"", got, err)
	}
	if got, err := r.Opaque(); err != nil || string(got) != "(quit)" {
		t.Fatalf("data reads back as %q (%v), want \"(quit)\"", got, err)
	}
	if n := r.Len(); n != 0 {
		t.Fatalf("%d bytes left after the example, want 0", n)
	}
}

// TestWriterPadsFixedAndVariableOpaques covers every length mod 4: a variable
// opaque of n bytes takes 4 + pad to the unit, and a fixed one n rounded up
// (RFC 4506 sections 4.9 and 4.10), with zero fill bytes. A pad of 4 on an
// aligned length, beside being wrong, would put every following field four
// bytes off.
func TestWriterPadsFixedAndVariableOpaques(t *testing.T) {
	for _, c := range []struct {
		n        int
		variable int
		fixed    int
	}{
		{0, 4, 0},
		{1, 8, 4},
		{2, 8, 4},
		{3, 8, 4},
		{4, 8, 4},
		{5, 12, 8},
	} {
		p := make([]byte, c.n)
		for i := range p {
			p[i] = 'a' + byte(i)
		}

		var wv Writer
		wv.Opaque(p)
		if got := len(wv.Bytes()); got != c.variable {
			t.Fatalf("an opaque of %d bytes took %d, want %d", c.n, got, c.variable)
		}
		for _, b := range wv.Bytes()[c.n+4:] {
			if b != 0 {
				t.Fatalf("an opaque of %d bytes pads with %#x, want a zero", c.n, b)
			}
		}

		var wf Writer
		wf.Fixed(p)
		if got := len(wf.Bytes()); got != c.fixed {
			t.Fatalf("a fixed opaque of %d bytes took %d, want %d", c.n, got, c.fixed)
		}

		rv := NewReader(wv.Bytes())
		if got, err := rv.Opaque(); err != nil || !bytes.Equal(got, p) {
			t.Fatalf("an opaque of %d bytes reads back as %x (%v), want %x", c.n, got, err, p)
		}

		rf := NewReader(wf.Bytes())
		if got, err := rf.Fixed(c.n); err != nil || !bytes.Equal(got, p) {
			t.Fatalf("a fixed opaque of %d bytes reads back as %x (%v), want %x", c.n, got, err, p)
		}
	}
}

// TestReaderRefusesALengthPastTheBuffer sends the reader the truncations a
// peer sends it: a length with too few bytes behind it, an opaque with no
// padding behind it, a cut word and a word holding 0xffffffff. Every one is
// an error, and the reader never reads past the buffer: a peer's length is
// data, never a promise about the bytes behind it.
func TestReaderRefusesALengthPastTheBuffer(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []byte
	}{
		{"a length with only its first bytes behind it", []byte{0, 0, 0, 5, 'a', 'b'}},
		{"an opaque with no padding behind it", []byte{0, 0, 0, 3, 'a', 'b', 'c'}},
		{"a uint32 cut short", []byte{0, 0, 0}},
		{"a length of 0xffffffff", []byte{0xff, 0xff, 0xff, 0xff, 1, 2, 3, 4}},
	} {
		r := NewReader(c.in)
		got, err := r.Opaque()
		if err == nil {
			t.Fatalf("%s reads as %x, want an error", c.name, got)
		}
	}

	// A negative fixed length, which a length word of 2^31 or more becomes
	// on a 32-bit int, pads to no bytes, so only its own check refuses it.
	for _, n := range []int{-1, -lenWord, math.MinInt32} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("a fixed opaque of %d bytes panics (%v), want an error", n, p)
				}
			}()
			r := NewReader([]byte{1, 2, 3, 4})
			if got, err := r.Fixed(n); err == nil {
				t.Fatalf("a fixed opaque of %d bytes reads as %x, want an error", n, got)
			}
		}()
	}
}
