package entity_test

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Two prefixes overlap when one is the other or begins with it, compared as
// bytes, so a sibling sharing a leading string does not.
func TestPrefixesOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"a/", "a/", true},
		{"a/", "a/b/", true},
		{"a/b/", "a/", true},
		{"a/", "a//", true},
		{"/", "/x/", true},
		{"a/", "a2/", false},
		{"a/", "b/", false},
		{"a/", "A/", false},
		{"/", "a/", false},
		{"café/", "café/", false},
	} {
		if got := entity.PrefixesOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("entity.PrefixesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
