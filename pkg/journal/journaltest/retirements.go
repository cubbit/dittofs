package journaltest

import (
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// HoldRetirements returns the option that keeps the journal's retirement
// worker from starting, so a check drives every retirement itself through
// Repack. Without it the worker starts as usual.
//
// decision: the worker's tick and its claims race a check that means to
// retire a segment in its own pass. The hook lives in the test component,
// not in the journal's public option set, because a caller outside the tree
// that set it would get a journal that never retires a segment: it fills to
// its maximum and raises no condition.
func HoldRetirements() journal.Option {
	return journal.NewOption(func(cfg *core.Config) { cfg.NoRetireStart = true })
}
