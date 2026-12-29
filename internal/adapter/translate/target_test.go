package translate

import (
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A target is shown with a backslash for each slash and each component as a
// name is, or not at all where one of them is hidden.
func TestTargetToSMB(t *testing.T) {
	const hidden = "hidden"
	long := strings.Repeat("a", 16380)         // the most a 16-bit length holds twice
	wide := strings.Repeat("\U0001F600", 8190) // as many code units, in twice the bytes
	most := strings.Repeat("\u20ac", 16380)    // as many again, in the most bytes they take
	for _, c := range []struct {
		stored, posix, windows string
		relative               bool
	}{
		{"../a/b", `..\a\b`, `..\a\b`, true},
		{"/srv/x", `\srv\x`, `\srv\x`, false},
		{"/", `\`, `\`, false},
		{".", ".", ".", true},
		{"./a//b/", `.\a\\b\`, `.\a\\b\`, true},
		{"x/a:b", "x\\a\uf022b", hidden, true},
		{`a\b`, "a\uf026b", hidden, true},
		{"x./a\uf022b", hidden, "x.\\a\uf022b", true},
		{"x./a", "x\uf029\\a", `x.\a`, true},
		{"x/\xff/y", hidden, hidden, true},
		{"x/a\x00", hidden, hidden, true},
		{long, long, long, true},
		{long + "a", hidden, hidden, true},
		{wide, wide, wide, true},
		{wide + "a", hidden, hidden, true},
		{most, most, most, true},
		{most + "a", hidden, hidden, true},
	} {
		for rule, want := range map[vfs.NameRule]string{vfs.NamesPOSIX: c.posix, vfs.NamesWindows: c.windows} {
			got, relative, err := TargetToSMB([]byte(c.stored), rule)
			if want == hidden {
				if !errors.Is(err, ErrTarget) {
					t.Errorf("%v: the target %.40q is shown as %.40q, %v; want ErrTarget", rule, c.stored, got, err)
				}
				continue
			}
			if err != nil || got != want || relative != c.relative {
				t.Errorf("%v: the target %.40q is shown as %.40q, relative %t, %v; want %.40q, %t", rule, c.stored, got, relative, err, want, c.relative)
			}
		}
	}
}

// A target too long for SMB is refused by its length, before any of it is
// split or copied.
func TestATargetTooLongAllocatesNothing(t *testing.T) {
	stored := []byte(strings.Repeat("/", 1<<20))
	if n := testing.AllocsPerRun(100, func() { _, _, _ = TargetToSMB(stored, vfs.NamesPOSIX) }); n != 0 {
		t.Errorf("refusing a target of %d bytes allocates %v times, want 0", len(stored), n)
	}
}
