package codectest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// sound is a struct with the codec the generator would write for it.
type sound struct {
	N uint64
	S string `xdr:"max=8"`
}

func (s *sound) IsZero() bool { return *s == sound{} }

func (s *sound) MaxWire(uint32) int { return xdrHyper + xdrWord + 8 }

func (s *sound) EncodeWire(_ uint32, out *resources.Buf) error {
	if s == nil {
		s = &sound{}
	}
	pad := (xdrWord - len(s.S)%xdrWord) % xdrWord
	out.B = append(out.B, make([]byte, xdrHyper+xdrWord)...)
	out.B = append(out.B, s.S...)
	out.B = append(out.B, make([]byte, pad)...)
	return nil
}

// The others are sound with one method broken.
type (
	blind struct { // IsZero does not look at S
		N uint64
		S string `xdr:"max=8"`
	}
	loose struct { // MaxWire counts a word too many
		N uint64
		S string `xdr:"max=8"`
	}
	silent struct { // nil encodes to nothing
		N uint64
		S string `xdr:"max=8"`
	}
)

func (b *blind) IsZero() bool                                  { return b.N == 0 }
func (b *blind) MaxWire(v uint32) int                          { return (*sound)(b).MaxWire(v) }
func (b *blind) EncodeWire(v uint32, out *resources.Buf) error { return (*sound)(b).EncodeWire(v, out) }

func (l *loose) IsZero() bool                                  { return (*sound)(l).IsZero() }
func (l *loose) MaxWire(v uint32) int                          { return (*sound)(l).MaxWire(v) + xdrWord }
func (l *loose) EncodeWire(v uint32, out *resources.Buf) error { return (*sound)(l).EncodeWire(v, out) }

func (s *silent) IsZero() bool         { return (*sound)(s).IsZero() }
func (s *silent) MaxWire(v uint32) int { return (*sound)(s).MaxWire(v) }
func (s *silent) EncodeWire(v uint32, out *resources.Buf) error {
	if s == nil {
		return nil
	}
	return (*sound)(s).EncodeWire(v, out)
}

// failures keeps the failures Codecs reports, in place of failing the test.
type failures struct {
	testing.TB
	got []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.got = append(f.got, fmt.Sprintf(format, args...))
}

func TestCodecsReportsEachBrokenMethod(t *testing.T) {
	for _, c := range []struct {
		typ  any
		want string // a part of every failure; none for a sound codec
		n    int
	}{
		{typ: &sound{}},
		{&blind{}, "codectest.blind with S set is zero", 1},
		{&loose{}, "its largest value encodes to 20 bytes, MaxWire is 24", versions},
		{&silent{}, "nil encodes to , <nil>; want the zero value's 000000000000000000000000, <nil>", versions},
	} {
		got := failures{TB: t}
		Codecs(&got, []any{c.typ})
		if len(got.got) != c.n {
			t.Errorf("Codecs(%T) reported %q, want %d failures", c.typ, got.got, c.n)
		}
		for _, msg := range got.got {
			if !strings.Contains(msg, c.want) {
				t.Errorf("Codecs(%T) reported %q, want %q in it", c.typ, msg, c.want)
			}
		}
	}
}
