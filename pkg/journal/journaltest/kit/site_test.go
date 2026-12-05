package kit

import "testing"

// TestUnderNamesThePackageAndItsSubpackagesOnly pins the walker's frame
// classification: a package's own functions and its subpackages' count, and a
// sibling whose path merely starts the same counts as neither.
func TestUnderNamesThePackageAndItsSubpackagesOnly(t *testing.T) {
	const pkg = "github.com/cubbit/dittofs/pkg/journal"
	for _, c := range []struct {
		name string
		want bool
	}{
		{pkg + ".Open", true},                                 // the package's own function
		{pkg + ".(*Journal).Append", true},                    // one of its methods
		{pkg + "/internal/segment.(*Retirer).unlink", true},   // a subpackage's
		{"github.com/cubbit/dittofs/pkg/journalFOO.f", false}, // a sibling path, not a subpackage
		{"github.com/cubbit/dittofs/pkg/journa", false},
	} {
		if got := under(c.name, pkg); got != c.want {
			t.Errorf("under(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}
