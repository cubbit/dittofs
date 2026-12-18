package offload

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Run takes one pass's files through the pipeline and answers one result per
// file of p.Files, in its order. A file is Done when nothing of it is left
// unreported, and Retry when anything is, its content left Dirty for a later
// pass: the pipeline retries nothing across passes itself.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	c, err := capture(ctx, d, p)
	if err != nil {
		return each(len(p.Files), workqueue.Result{Outcome: workqueue.Retry, Err: err})
	}
	out := make([]workqueue.Result, len(p.Files))
	for i, f := range p.Files {
		if !c.removed && c.dirty[journal.NewFileID(f)] {
			// Nothing is carved yet, so what was offered stays unreported.
			out[i] = workqueue.Result{Outcome: workqueue.Retry}
			continue
		}
		out[i] = workqueue.Result{Outcome: workqueue.Done}
	}
	return out
}

// each is n copies of r.
func each(n int, r workqueue.Result) []workqueue.Result {
	out := make([]workqueue.Result, n)
	for i := range out {
		out[i] = r
	}
	return out
}
