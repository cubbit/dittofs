package dcerpc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf16"

	"github.com/cubbit/dittofs/pkg/resources"
)

// The widths of NDR's primitives, each aligned to its own (C706 14.2.2).
const (
	uint16Len = 2
	uint32Len = 4
	wcharLen  = 2 // a UTF-16 code unit, which strings are arrays of
)

// firstReferent is the referent ID of the first pointer a Writer writes, and
// referentStep what each after it adds, the values Windows and Samba write. A
// reader tells only 0 from the rest (C706 14.3.10).
const (
	firstReferent = 0x00020000
	referentStep  = 4
)

var (
	errShort      = errors.New("dcerpc: a field past its message's bytes")
	errOffset     = errors.New("dcerpc: a string that begins past its array's first element")
	errMaximum    = errors.New("dcerpc: a string longer than the maximum before it")
	errTerminator = errors.New("dcerpc: a string whose first null is not its last character")
	errSurrogate  = errors.New("dcerpc: a string that is not UTF-16")
)

// Reader reads NDR, the 32-bit little-endian transfer syntax (C706 14),
// aligning each value from the first byte it was given. Every check comes
// before the read or the allocation it guards; once one refuses, every read
// returns a zero value and Err keeps the first refusal.
//
// A structure's reads follow its IDL: the referents of its pointers come
// after it, in the order Pointer read them, so its caller reads them there.
//
// ponytail: written by hand and 32-bit only, as NDR's deferred pointers fit
// neither codec generator and every supported client offers this syntax. Add
// NDR64 when one is found that offers it alone.
type Reader struct {
	b   []byte
	n   int // the next byte to read
	err error
}

func NewReader(b []byte) *Reader { return &Reader{b: b} }

// Err is the first refusal, nil while every read has succeeded.
func (r *Reader) Err() error { return r.err }

// Len is how many bytes the reads have taken, their padding included.
func (r *Reader) Len() int { return r.n }

func (r *Reader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

// take returns the next n bytes past the padding that aligns them to align.
func (r *Reader) take(n, align int) []byte {
	if r.err != nil {
		return nil
	}
	at := aligned(r.n, align)
	if at > len(r.b) || n > len(r.b)-at {
		r.fail(errShort)
		return nil
	}
	r.n = at + n
	return r.b[at:r.n:r.n]
}

// Bytes returns the next n bytes, unaligned, as a slice of the message.
func (r *Reader) Bytes(n int) []byte { return r.take(n, 1) }

func (r *Reader) Uint16() uint16 {
	if b := r.take(uint16Len, uint16Len); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (r *Reader) Uint32() uint32 {
	if b := r.take(uint32Len, uint32Len); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

// Pointer reads a unique pointer's referent ID and reports whether it points
// at a value, which follows the structure the pointer is in.
func (r *Reader) Pointer() bool { return r.Uint32() != 0 }

// Count reads a conformant array's count, refused unless the bytes left hold
// that many elements of least bytes each, at least 1, so an array made to hold
// it takes no more than arrived.
func (r *Reader) Count(least int) int {
	n := uint64(r.Uint32())
	if n*uint64(least) > uint64(len(r.b)-r.n) { //nolint:gosec // least and the bytes left are lengths, never negative
		r.fail(errShort)
		return 0
	}
	return int(n) //nolint:gosec // at most the message's length, by the check above
}

// String reads a [string] of wide characters, whose terminating null it
// checks and drops.
func (r *Reader) String() string {
	units := r.varying()
	if r.err != nil {
		return ""
	}
	for i := 0; i < len(units); i += wcharLen {
		if units[i] == 0 && units[i+1] == 0 {
			if i+wcharLen == len(units) {
				return r.utf16(units[:i])
			}
			break
		}
	}
	r.fail(errTerminator)
	return ""
}

// Chars reads the characters of a counted string, RPC_UNICODE_STRING's buffer,
// which no null ends.
func (r *Reader) Chars() string { return r.utf16(r.varying()) }

// varying reads a conformant and varying array of wide characters: its
// maximum, the offset of the first one sent, their count, and they. The
// maximum sizes nothing, so any that holds the count is accepted.
func (r *Reader) varying() []byte {
	maximum, offset := r.Uint32(), r.Uint32()
	n := r.Count(wcharLen)
	switch {
	case r.err != nil:
		return nil
	case offset != 0:
		r.fail(errOffset)
		return nil
	case uint64(n) > uint64(maximum): //nolint:gosec // a count, never negative
		r.fail(errMaximum)
		return nil
	}
	return r.Bytes(n * wcharLen)
}

// utf16 is the string b holds.
//
// decision: an unpaired surrogate is refused. The names these calls carry,
// shares and principals, are valid UTF-8 and so never hold one, and replacing
// it would let two spellings name one principal. Withdraw it if a client is
// found that sends one and expects the other names of its call answered.
func (r *Reader) utf16(b []byte) string {
	s := make([]byte, 0, len(b)/wcharLen)
	for i := 0; i < len(b); i += wcharLen {
		c := rune(binary.LittleEndian.Uint16(b[i:]))
		if utf16.IsSurrogate(c) {
			i += wcharLen
			if i == len(b) {
				r.fail(errSurrogate)
				return ""
			}
			if c = utf16.DecodeRune(c, rune(binary.LittleEndian.Uint16(b[i:]))); c == '\uFFFD' {
				r.fail(errSurrogate)
				return ""
			}
		}
		s = append(s, string(c)...)
	}
	return string(s)
}

// Writer appends NDR to a buffer, aligning each value from the byte the
// buffer ended at when the Writer was made. As a Reader's caller reads them, a
// structure's pointers are written with Pointer and their referents after it.
//
// It never grows the buffer. Past its capacity it writes nothing and counts on,
// so whoever encodes with it returns Err, which says how long the whole is.
type Writer struct {
	out      *resources.Buf
	base     int
	n        int // the bytes written or counted
	referent uint32
}

// tooShort refuses a buffer with no capacity for what was encoded, whose length
// it is.
type tooShort int

func (n tooShort) Error() string {
	return fmt.Sprintf("dcerpc: a buffer with no room for the %d bytes encoded", int(n))
}

// measure is how many bytes encode writes, which it does not hold.
func measure(encode func(*resources.Buf) error) (int, error) {
	var n tooShort
	if err := encode(new(resources.Buf)); err != nil && !errors.As(err, &n) {
		return 0, err
	}
	return int(n), nil
}

func NewWriter(out *resources.Buf) *Writer {
	return &Writer{out: out, base: len(out.B), referent: firstReferent}
}

// Err is nil while the buffer held every byte.
func (w *Writer) Err() error {
	if w.n > cap(w.out.B)-w.base {
		return tooShort(w.n)
	}
	return nil
}

// Len is how many bytes were written or counted, their padding included.
func (w *Writer) Len() int { return w.n }

// put returns the next n bytes past the padding that aligns them to align, for
// its caller to fill, or nil where the buffer ends before them.
func (w *Writer) put(n, align int) []byte {
	from, at := w.n, aligned(w.n, align)
	w.n = at + n
	if w.Err() != nil {
		return nil
	}
	w.out.B = w.out.B[:w.base+w.n]
	b := w.out.B[w.base:]
	clear(b[from:at])
	return b[at:]
}

func (w *Writer) align(n int) { w.put(0, n) }

// Bytes appends b, unaligned.
func (w *Writer) Bytes(b ...byte) { copy(w.put(len(b), 1), b) }

func (w *Writer) Uint16(v uint16) {
	if b := w.put(uint16Len, uint16Len); b != nil {
		binary.LittleEndian.PutUint16(b, v)
	}
}

func (w *Writer) Uint32(v uint32) {
	if b := w.put(uint32Len, uint32Len); b != nil {
		binary.LittleEndian.PutUint32(b, v)
	}
}

// Pointer writes a unique pointer, null unless present.
func (w *Writer) Pointer(present bool) {
	if !present {
		w.Uint32(0)
		return
	}
	w.Uint32(w.referent)
	w.referent += referentStep
}

// Count writes a conformant array's count.
func (w *Writer) Count(n int) {
	if n < 0 || n > math.MaxUint32 {
		panic("dcerpc: an array of more elements than a count holds")
	}
	w.Uint32(uint32(n))
}

// String writes s as a [string] of wide characters, its null included.
func (w *Writer) String(s string) { w.varying(append(utf16.Encode([]rune(s)), 0)) }

// CharsLen is the bytes of s's characters as Chars writes them, which a counted
// string states beside them.
func CharsLen(s string) int { return len(utf16.Encode([]rune(s))) * wcharLen }

// Chars writes s as a counted string's characters, with no null.
func (w *Writer) Chars(s string) { w.varying(utf16.Encode([]rune(s))) }

func (w *Writer) varying(units []uint16) {
	w.Count(len(units))
	w.Uint32(0)
	w.Count(len(units))
	for _, u := range units {
		w.Uint16(u)
	}
}

// aligned is n rounded up to a multiple of align.
func aligned(n, align int) int { return (n + align - 1) / align * align }
