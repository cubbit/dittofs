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
	err := u.E.SalvageRefused()
	// A developer's temporary directory may lie on tmpfs or overlay, which the
	// check refuses as unknown before any journal; CI's lies on a disk.
	if os.Getenv("CI") == "" && err != nil && strings.Contains(err.Error(), "cannot be checked") {
		t.Skipf("the temporary directory cannot be checked on this host: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "with journal "+dir) {
		t.Fatalf("salvage.path %s in journal %s: kept refusal %v, want one naming the journal", salvage, dir, err)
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
