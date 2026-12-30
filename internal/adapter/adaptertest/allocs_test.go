package adaptertest

import (
	"strings"
	"testing"
)

// A gate holds each case to its number both ways and names every one that differs, in
// one failure. Catches a count that rose or fell unseen, a case that nobody gave a
// number, and a number left behind by a case that is gone, which would gate nothing.
func TestACountMustBeTheOneCheckedIn(t *testing.T) {
	const text = "# what the numbers are\nread 3\nwrite 5\n"
	for _, c := range []struct {
		name    string
		text    string
		counted map[string]float64
		want    []string // what the failure names; none: no failure
	}{
		{"the same", text, map[string]float64{"read": 3, "write": 5}, nil},
		{"one more, one fewer", text, map[string]float64{"read": 4, "write": 4}, []string{"read allocates 4 times per record, past the 3", "write allocates 4 times per record, below the 5"}},
		{"a case with no number", text, map[string]float64{"read": 3, "write": 5, "close": 1}, []string{"close allocates 1 times per record, and has no number"}},
		{"a number with no case", text, map[string]float64{"read": 3}, []string{"write has a number and is no case"}},
		{"a line with no number", text + "close\n", map[string]float64{"read": 3, "write": 5}, []string{`"close\n" is no case and its number`}},
	} {
		err := differ(c.text, c.counted)
		if len(c.want) == 0 {
			if err != nil {
				t.Errorf("%s: %v, want no failure", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: no failure, want %q", c.name, c.want)
			continue
		}
		lines := strings.Split(err.Error(), "\n")
		if len(lines) != len(c.want) {
			t.Errorf("%s: %q, want one line for each of %q", c.name, lines, c.want)
			continue
		}
		for i, want := range c.want {
			if !strings.Contains(lines[i], want) {
				t.Errorf("%s: %q, want it to say %q", c.name, lines[i], want)
			}
		}
	}
}
