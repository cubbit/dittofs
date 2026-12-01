package v3

import (
	"errors"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A directory's nlink is never below 2, even while a recount repairs a
// negative Subdirs (RFC 21 Appendix B).
func TestNlinkOfANegativeSubdirs(t *testing.T) {
	f := vfs.File{Type: vfs.TypeDirectory, Subdirs: -3, Nlink: 1}
	if got := newFattr3(f, 0, 0).Nlink; got != 2 {
		t.Errorf("nlink of a directory whose Subdirs is -3 is %d, want 2", got)
	}
}

// Every sattr3 maps to a change naming exactly the arms it sets, each with
// its value, or to a named refusal: errFBig for a size past 2^63 - 1, and
// ErrInvalid for a client time of a second or more of nanoseconds. No arm is
// dropped or answered a default.
func TestEverySattr3MapsToAChangeOrARefusal(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	u32 := func() *setUint32 {
		if rng.IntN(2) == 0 {
			return nil
		}
		return &setUint32{Value: rng.Uint32()}
	}
	setTimeOf := func() setTime {
		ns := rng.Uint32N(1_000_000_000)
		if rng.IntN(8) == 0 {
			ns = 1_000_000_000 + rng.Uint32N(math.MaxUint32-1_000_000_000)
		}
		return setTime{How: rng.Uint32N(3), Time: nfstime3{Seconds: rng.Uint32(), Nseconds: ns}}
	}
	for range 10_000 {
		s := sattr3{Mode: u32(), UID: u32(), GID: u32(), Atime: setTimeOf(), Mtime: setTimeOf()}
		if rng.IntN(2) == 0 {
			s.Size = &setUint64{Value: rng.Uint64()}
		}
		a, err := attrsOf(s)
		badTime := func(st setTime) bool { return st.How == setToClientTime && st.Time.Nseconds >= 1_000_000_000 }
		switch {
		case s.Size != nil && s.Size.Value > math.MaxInt64:
			if !errors.Is(err, errFBig) {
				t.Fatalf("%+v: %v, want errFBig", s, err)
			}
			continue
		case badTime(s.Atime) || badTime(s.Mtime):
			if !errors.Is(err, vfs.ErrInvalid) {
				t.Fatalf("%+v: %v, want ErrInvalid", s, err)
			}
			continue
		case err != nil:
			t.Fatalf("%+v: refused %v, want a change", s, err)
		}
		want := vfs.Attrs{}
		if s.Mode != nil {
			want = want.WithMode(s.Mode.Value)
		}
		if s.Size != nil {
			want = want.WithSize(int64(s.Size.Value))
		}
		for _, c := range []struct {
			set    setTime
			now    func(vfs.Attrs) vfs.Attrs
			client func(vfs.Attrs, time.Time) vfs.Attrs
		}{
			{s.Atime, vfs.Attrs.WithAccessNow, vfs.Attrs.WithAccess},
			{s.Mtime, vfs.Attrs.WithModifyNow, vfs.Attrs.WithModify},
		} {
			switch c.set.How {
			case 1:
				want = c.now(want)
			case 2:
				want = c.client(want, time.Unix(int64(c.set.Time.Seconds), int64(c.set.Time.Nseconds)))
			}
		}
		if !reflect.DeepEqual(a, want) {
			t.Fatalf("%+v: attrsOf is %+v, want %+v", s, a, want)
		}
	}
}
