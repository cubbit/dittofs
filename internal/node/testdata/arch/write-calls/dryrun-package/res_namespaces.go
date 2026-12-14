package api

import (
	"cmp"
	"context"
	"errors"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Deps holds the store's Write, as the api's does.
type Deps struct {
	Store interface {
		Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error
	}
}

var errDryRun = errors.New("a dry run's refusals passed")

// prepareNamespace is a well-formed dry run, in the named file, of a package
// dryRuns does not name.
func prepareNamespace(ctx context.Context, d Deps, check func() error) error {
	return d.Store.Write(ctx, entity.WriteMeta{}, func(entity.ControlPlaneTx) error {
		return cmp.Or(check(), errDryRun)
	})
}
