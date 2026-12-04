package settings

import (
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// ErrNoHoldsForTest is errNoHolds for the tests outside this package, so they
// can assert that a bound change with no holds is refused by the missing
// check's own error, never as a bound refusal.
var ErrNoHoldsForTest = errNoHolds

// WithDecodeHookForTest returns a copy of t whose sections call hook with
// their prefix and the scope instance of each level of rows Read or Advance
// decodes, as WithMetrics copies a table. The receiver is not changed.
func WithDecodeHookForTest(t Table, hook func(prefix string, scope entity.SettingScope)) Table {
	out := slices.Clone(t)
	for i := range out {
		out[i].decoded = hook
	}

	return out
}

// ScopesForTest is each scope instance s's walk read, with its row count, in
// the order the snapshot keeps them.
func ScopesForTest(s *Snapshot) string {
	return fmt.Sprint(s.scopes)
}

// SectionsForTest is each section's entry in s, as a pointer a test compares
// with ==.
func SectionsForTest(s *Snapshot) map[string]any {
	out := make(map[string]any, len(s.sections))
	for prefix, e := range s.sections {
		out[prefix] = e
	}

	return out
}
