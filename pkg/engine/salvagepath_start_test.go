package engine_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
)

// TestStartKeepsSalvagePathRefusal starts the engine with salvage.path inside
// its journal's directory: Start succeeds, the share binds and its shard
// serves (NewUnit fails the test otherwise), and the refusal kept for the
// exports names the journal. One device: that every device is checked is
// TestCheckSalvagePath's, since two temporary directories share one.
func TestStartKeepsSalvagePathRefusal(t *testing.T) {
	dir := t.TempDir()
	salvage := filepath.Join(dir, "salvage")
	if err := os.Mkdir(salvage, 0o700); err != nil {
		t.Fatal(err)
	}
	u := enginetest.NewUnit(t, enginetest.UnitOptions{OpenState: true, Deps: []func(*engine.Deps){func(d *engine.Deps) {
		d.Devices = []string{dir}
		d.SalvagePath = salvage
	}}})
	// Where the temporary directory cannot be checked (tmpfs, overlay or a loop
	// device), the path is refused before any journal.
	err := u.E.SalvageRefused()
	if err == nil || !strings.Contains(err.Error(), "salvage.path "+salvage+" refused") ||
		!strings.Contains(err.Error(), "with journal "+dir) && !strings.Contains(err.Error(), "cannot be checked") {
		t.Fatalf("salvage.path %s in journal %s: kept refusal %v, want one naming the journal or the unchecked device", salvage, dir, err)
	}
}

// TestStartKeepsSalvagePathUnset starts the engine with no salvage.path: Start
// succeeds and the refusal kept is the unset path's.
func TestStartKeepsSalvagePathUnset(t *testing.T) {
	u := enginetest.NewUnit(t, enginetest.UnitOptions{OpenState: true})
	if err := u.E.SalvageRefused(); !errors.Is(err, engine.ErrSalvageUnset) {
		t.Fatalf("no salvage.path: kept refusal %v, want ErrSalvageUnset", err)
	}
}
