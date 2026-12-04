package journal

import "github.com/cubbit/dittofs/pkg/journal/internal/core"

// The journal's tracer and the operations it traces, declared in internal/core
// because core.Config holds the tracer. Each one's contract is
// documented at its declaration.
type (
	Tracer = core.Tracer
	SpanOp = core.SpanOp
)

// SpanSync is the span a tracer wanting only the journal's syncs selects on:
// it covers one sync the journal issues, whether a caller asked for it or
// the sync bound's timer called for it.
const SpanSync SpanOp = core.SpanSync
