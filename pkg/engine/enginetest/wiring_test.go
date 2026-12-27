package enginetest

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// After RestartWithFreshKeys, Current through the wiring answers a material
// ID the first start never saw.
func TestRestartWithFreshKeysGivesNewMaterial(t *testing.T) {
	f := New(t, WithCarver(), WithChain())
	ns := f.Share.Namespace
	before, err := f.Offload.Material.Current(t.Context(), ns, keys.KindChunkIDKey)
	if err != nil {
		t.Fatalf("Current before the restart: %v", err)
	}
	f.RestartWithFreshKeys()
	after, err := f.Offload.Material.Current(t.Context(), ns, keys.KindChunkIDKey)
	if err != nil {
		t.Fatalf("Current after the restart: %v", err)
	}
	if after.ID == before.ID || after.Fingerprint == before.Fingerprint {
		t.Errorf("Current after RestartWithFreshKeys = %s, want material the first start never saw (it saw %s)", after.ID, before.ID)
	}
}

var errCurrentFault = errors.New("fault: Current fails")

// failCurrent is a fault wrapper over a real provider: Current fails, Get
// passes through.
type failCurrent struct{ keys.Provider }

func (failCurrent) Current(context.Context, entity.NamespaceID, string) (keys.MaterialID, error) {
	return keys.MaterialID{}, errCurrentFault
}

// A WrapKeys wrapper failing Current makes Current through the running
// wiring fail with it, and removing it makes Current answer again.
func TestWrapKeysReachesTheWiring(t *testing.T) {
	f := New(t, WithChain())
	ns := f.Share.Namespace
	f.WrapKeys(func(p keys.Provider) keys.Provider { return failCurrent{p} })
	if _, err := f.Offload.Material.Current(t.Context(), ns, keys.KindChunkIDKey); !errors.Is(err, errCurrentFault) {
		t.Errorf("Current under the failing wrapper = %v, want %v", err, errCurrentFault)
	}
	f.WrapKeys(nil)
	if _, err := f.Offload.Material.Current(t.Context(), ns, keys.KindChunkIDKey); err != nil {
		t.Errorf("Current with the wrapper removed = %v, want none", err)
	}
}
