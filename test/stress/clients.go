package stress

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
)

// clients runs one client per driver at once. Each makes a subtree of its
// own and fills it as the tree scenario does, then churns in the root, which
// every client shares, under names that start with its own prefix, so the
// tree they leave does not depend on how their calls interleave. Each client
// draws from a source seeded from the run's seed, and an error names the
// client it failed in.
func clients(ctx context.Context, e *env) error {
	seeds := make([]uint64, len(e.drivers))
	for i := range seeds {
		seeds[i] = e.rng.Uint64()
	}
	errs := make([]error, len(e.drivers))
	var wg sync.WaitGroup
	for i, d := range e.drivers {
		ce := &env{drivers: []Driver{d}, model: e.model, rng: rand.New(rand.NewPCG(seeds[i], 0)), scale: e.scale, buf: make([]byte, len(e.buf))}
		wg.Go(func() {
			if err := ce.client(ctx, fmt.Sprintf("c%d-", i)); err != nil {
				errs[i] = fmt.Errorf("client %d: %w", i, err)
			}
		})
	}
	wg.Wait()

	return errors.Join(errs...)
}

// client is one client's part of the clients scenario, every name it makes
// at the root starting with prefix.
func (e *env) client(ctx context.Context, prefix string) error {
	c := &churner{e: e, d: e.drivers[0], prefix: prefix, dirs: []string{"."}}
	if err := c.mkdir(ctx, "."); err != nil {
		return err
	}
	if err := e.fillDir(ctx, c.d, c.dirs[1], 1); err != nil {
		return err
	}

	return c.run(ctx, e.scale.ChurnOps)
}
