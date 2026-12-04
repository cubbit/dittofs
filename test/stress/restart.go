package stress

import (
	"context"
	"fmt"
)

// restartChurnPrefix starts every name the restart scenario's churn makes,
// apart from the names the tree scenario makes in the same root.
const restartChurnPrefix = "churn-"

// restart builds one tree with the tree, large, small-files, overwrite and
// churn scenarios, every file synced as each of them syncs it, then
// restarts the first driver's server, so the check that follows reads every
// entry and byte back from what the server kept. Over a driver that is no
// Restarter, such as Dir, nothing restarts and the check reads the tree as
// it was left, which holds the model to the real filesystem alone.
func restart(ctx context.Context, e *env) error {
	for _, build := range []func(context.Context, *env) error{tree, large, smallFiles, overwrite} {
		if err := build(ctx, e); err != nil {
			return err
		}
	}
	if err := e.churn(ctx, restartChurnPrefix); err != nil {
		return err
	}
	if e.restart == nil {
		return nil
	}
	if err := e.restart(ctx); err != nil {
		return fmt.Errorf("restart: %w", err)
	}

	return nil
}
