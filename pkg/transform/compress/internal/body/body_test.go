package body

import (
	"bytes"
	"errors"
	"math"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform"
)

// The format versions the tests write: v1, and v2, which a compressor that
// wrote both reads alongside it.
const (
	v1 = 1
	v2 = 2
)

// A length round-trips through the header from 1 up to the largest int,
// read back at the offset after it, under any version the caller reads; one
// that is truncated, 11 bytes long, a 10-byte encoding of 2⁶⁴, not minimal,
// or 0, and a version the caller does not read, are ErrMalformed. Catches a
// length misread, and a malformed body or a version never written accepted.
func TestHeaderLengths(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, v := range []int{1, 127, 128, 1 << 30, math.MaxInt} {
		h := AppendHeader(nil, v1, v)
		n, off, err := ParseHeader(append(h, 0xaa), math.MaxInt, v1)
		if err != nil || n != v || off != len(h) {
			t.Errorf("ParseHeader of a declared %d = %d, %d, %v, want %d, %d, nil", v, n, off, err, v, len(h))
		}
	}

	if got, want := AppendHeader([]byte{7}, v1, 300), []byte{7, v1, 0xac, 0x02}; !bytes.Equal(got, want) {
		t.Errorf("AppendHeader([7], %d, 300) = %x, want %x", v1, got, want)
	}

	for _, v := range []uint8{v1, v2} {
		if _, _, err := ParseHeader(AppendHeader(nil, v, 1), 1, v1, v2); err != nil {
			t.Errorf("ParseHeader of version %d reading %d and %d: %v, want nil", v, v1, v2, err)
		}
	}

	for _, c := range []struct {
		name string
		b    []byte
	}{
		{"an empty body", nil},
		{"version 0", []byte{0, 1}},
		{"version 2, read by no caller here", []byte{v2, 1}},
		{"no length", []byte{v1}},
		{"a truncated length", []byte{v1, 0x80}},
		{"an 11-byte length", append(append([]byte{v1}, bytes.Repeat([]byte{0x80}, 10)...), 0x00)},
		{"a 10-byte encoding of 2⁶⁴", append(append([]byte{v1}, bytes.Repeat([]byte{0x80}, 9)...), 0x02)},
		{"a non-minimal 0x80 0x00", []byte{v1, 0x80, 0x00}},
		{"a non-minimal 0x81 0x00", []byte{v1, 0x81, 0x00, 0xaa}},
		{"a declared 0", []byte{v1, 0x00, 0xaa}},
	} {
		if _, _, err := ParseHeader(c.b, math.MaxInt, v1); !errors.Is(err, transform.ErrMalformed) {
			t.Errorf("ParseHeader of %s (%x): got %v, want %v", c.name, c.b, err, transform.ErrMalformed)
		}
	}
}

// appendUvarint appends v as the encoding/binary varint the header holds.
func appendUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}

	return append(b, byte(v))
}

// A declared length of max passes; max + 1, 2⁶³ and 2⁶⁴ − 1 are
// ErrTooLarge. Catches a dropped refusal.
func TestHeaderBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const max = 1 << 20

	if n, _, err := ParseHeader(AppendHeader(nil, v1, max), max, v1); err != nil || n != max {
		t.Errorf("ParseHeader of a declared max = %d, %v, want %d, nil", n, err, max)
	}

	over := AppendHeader(nil, v1, max+1)
	for _, b := range [][]byte{over, appendUvarint([]byte{v1}, 1<<63), appendUvarint([]byte{v1}, math.MaxUint64)} {
		if _, _, err := ParseHeader(b, max, v1); !errors.Is(err, transform.ErrTooLarge) {
			t.Errorf("ParseHeader of %x under max %d: got %v, want %v", b, max, err, transform.ErrTooLarge)
		}
	}

}

// TestAllocsHeaderRefusal holds the refusal of a declared max + 1 to its
// error's text, counted in bytes rather than calls, since a buffer sized by
// the claim is what it must not allocate. Catches a refusal made after
// allocating for the declared length.
func TestAllocsHeaderRefusal(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	const max = 1 << 20

	over := AppendHeader(nil, v1, max+1)

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)
	for range 100 {
		_, _, _ = ParseHeader(over, max, v1)
	}
	runtime.ReadMemStats(&after)

	if got := (after.TotalAlloc - before.TotalAlloc) / 100; got > 1<<10 {
		t.Errorf("ParseHeader's refusal of max + 1 allocated %d bytes a call, want at most 1 KiB, its error's text", got)
	}
}

// A body saving exactly 1/16 of n applies, one byte longer declines, at
// several n; a 1-byte chunk and an empty one, whose bodies hold the header's 2 bytes at least, never apply. Catches a rounding
// that applies below the threshold.
func TestApplies(t *testing.T) {
	for _, n := range []int{16, 17, 31, 32, 100, 1000, 4096, 1 << 20} {
		at := n - (n+15)/16 // the longest body saving at least n/16
		if !Applies(n, at) {
			t.Errorf("Applies(%d, %d) = false, want true: it saves %d of %d", n, at, n-at, n)
		}

		if Applies(n, at+1) {
			t.Errorf("Applies(%d, %d) = true, want false: it saves %d of %d, under 1/16", n, at+1, n-at-1, n)
		}
	}

	for _, c := range [][2]int{{1, 1}, {1, 2}, {0, 2}} {
		if Applies(c[0], c[1]) {
			t.Errorf("Applies(%d, %d) = true, want false", c[0], c[1])
		}
	}
}

// The settings take a level as an int, an int64 or an integral float64 from
// −128 to 22, and with_encryption: accept; a level of 3.5, "3", −129 or 23,
// with_encryption: true, an unknown key, and a level where none is taken
// fail. Catches a misspelt key or an out-of-range level accepted.
func TestSettings(t *testing.T) {
	for _, c := range []struct {
		s         map[string]any
		withLevel bool
		level     int
		given     bool
	}{
		{map[string]any{}, true, 0, false},
		{nil, false, 0, false},
		{map[string]any{"level": 3}, true, 3, true},
		{map[string]any{"level": int64(-128)}, true, -128, true},
		{map[string]any{"level": float64(22)}, true, 22, true},
		{map[string]any{"level": float64(0), "with_encryption": "accept"}, true, 0, true},
		{map[string]any{"with_encryption": "accept"}, false, 0, false},
	} {
		level, given, err := Settings(c.s, c.withLevel)
		if err != nil || level != c.level || given != c.given {
			t.Errorf("Settings(%v, %v) = %d, %v, %v, want %d, %v, nil", c.s, c.withLevel, level, given, err, c.level, c.given)
		}
	}

	for _, c := range []struct {
		s         map[string]any
		withLevel bool
	}{
		{map[string]any{"level": 3.5}, true},
		{map[string]any{"level": "3"}, true},
		{map[string]any{"level": -129}, true},
		{map[string]any{"level": float64(23)}, true},
		{map[string]any{"level": math.NaN()}, true},
		{map[string]any{"level": math.Inf(1)}, true},
		{map[string]any{"with_encryption": true}, true},
		{map[string]any{"with_encryption": "yes"}, false},
		{map[string]any{"levle": 3}, true},
		{map[string]any{"level": 3}, false},
	} {
		if _, _, err := Settings(c.s, c.withLevel); err == nil {
			t.Errorf("Settings(%v, %v) passed, want it refused", c.s, c.withLevel)
		}
	}
}
