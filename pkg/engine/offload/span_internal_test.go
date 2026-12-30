package offload

import (
	"context"
	"log/slog"
	"testing"
)

func unsampledSpan(ctx context.Context, _ string, _ ...slog.Attr) (context.Context, func(error)) {
	return ctx, endNoSpan
}

func endNoSpan(error) {}

// RFC 8 §14, RFC 25 §6.3: an unsampled pass's span allocates nothing. An
// attribute passed through the tracer, a function value, escapes to the heap
// whether or not the span is sampled.
func TestAllocsUnsampledPassSpan(t *testing.T) {
	d := Deps{Tracer: unsampledSpan}
	ctx := t.Context()
	if n := testing.AllocsPerRun(100, func() {
		_, end := span(ctx, d)
		end(nil)
	}); n != 0 {
		t.Errorf("an unsampled pass span allocates %v times, want 0", n)
	}
}
