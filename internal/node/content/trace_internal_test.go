package content

import (
	"context"
	"encoding/hex"
	"log/slog"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestJournalTracerMarksTheOutermostJournalSpan(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	id := journal.JournalID{1}
	tr := journalTracer(tracer, id)

	parentCtx, parent := tracer.Start(context.Background(), "request")
	ctx, end := tr(parentCtx, journal.SpanSync, slog.Uint64("stream", 1))
	_, endNested := tr(ctx, journal.SpanOp("open"))
	endNested(nil)
	end(nil)
	parent.End()

	spans := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range sr.Ended() {
		spans[s.Name()] = s
	}
	outer, nested := spans["journal.sync"], spans["journal.open"]
	if outer == nil || nested == nil {
		t.Fatalf("spans = %v, want journal.sync and journal.open", spans)
	}
	if got := spanAttr(outer, "journal.root"); got != true {
		t.Errorf("journal.sync journal.root = %v, want true", got)
	}
	if got := spanAttr(nested, "journal.root"); got != false {
		t.Errorf("journal.open journal.root = %v, want false", got)
	}
	if got, want := spanAttr(outer, "journal"), hex.EncodeToString(id[:]); got != want {
		t.Errorf("journal.sync journal = %v, want %s", got, want)
	}
	if got, want := outer.Parent().SpanID(), parent.SpanContext().SpanID(); got != want {
		t.Errorf("journal.sync parent = %s, want the request span %s", got, want)
	}
}

func spanAttr(s sdktrace.ReadOnlySpan, key attribute.Key) any {
	for _, a := range s.Attributes() {
		if a.Key == key {
			return a.Value.AsInterface()
		}
	}
	return nil
}
