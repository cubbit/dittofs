package chain

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// StageOf is the stage of a registered transform, by its name. It builds the
// transform with empty settings and a provider that holds no material, as a
// decode set's build does, so it reports false for a name not registered and
// for a transform whose default build fails.
func StageOf(name string) (transform.Stage, bool) {
	return process.stageOf(name)
}

func (r *registry) stageOf(name string) (transform.Stage, bool) {
	_, fs, unknown := r.resolve([]string{name})
	if unknown != "" {
		return 0, false
	}
	t, err := fs[0](context.Background(), map[string]any{}, noMaterial{})
	if err != nil || t == nil {
		return 0, false
	}
	return t.Stage(), true
}

// noMaterial is a provider that holds no material: every call is
// keys.ErrUnknownMaterial. No transform's default build reaches material
// (registry.build's decision), so it builds every registered transform.
type noMaterial struct{}

func (noMaterial) Current(context.Context, entity.NamespaceID, string) (keys.MaterialID, error) {
	return keys.MaterialID{}, keys.ErrUnknownMaterial
}

func (noMaterial) Get(context.Context, keys.MaterialID) ([]byte, error) {
	return nil, keys.ErrUnknownMaterial
}
