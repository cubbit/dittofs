//go:build !linux

package platform

import (
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// TestNoWritebackHint checks that a platform file with no measurement behind
// the writeback hint does not take it, so the journal's worker does nothing
// over it.
func TestNoWritebackHint(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f, err := NewOS(t.TempDir()).Create("seg")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, ok := f.(storage.WritebackStarter); ok {
		t.Fatalf(
			"the file is a storage.WritebackStarter, want it without the hint on this platform",
		)
	}
}
