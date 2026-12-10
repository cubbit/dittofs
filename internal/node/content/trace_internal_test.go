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
	if got, want := nested.Parent().SpanID(), outer.SpanContext().SpanID(); got != want {
		t.Errorf("journal.open parent = %s, want the outer journal span %s", got, want)
	}
	if got, want := nested.SpanContext().TraceID(), outer.SpanContext().TraceID(); got != want {
		t.Errorf("journal.open trace = %s, want the outer journal trace %s", got, want)
	}
	if got, want := outer.SpanContext().TraceID(), parent.SpanContext().TraceID(); got != want {
		t.Errorf("journal.sync trace = %s, want the request trace %s", got, want)
	}
}

func TestJournalTracerMarksADifferentJournalsSpanAsItsOwnRoot(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	first, second := journal.JournalID{1}, journal.JournalID{2}
	firstTracer := journalTracer(tracer, first)
	secondTracer := journalTracer(tracer, second)

	ctx, endFirst := firstTracer(context.Background(), journal.SpanSync)
	_, endSecond := secondTracer(ctx, journal.SpanSync)
	endSecond(nil)
	endFirst(nil)

	var outer, other sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		switch spanAttr(s, "journal") {
		case hex.EncodeToString(first[:]):
			outer = s
		case hex.EncodeToString(second[:]):
			other = s
		}
	}
	if outer == nil || other == nil {
		t.Fatalf("spans = %v, want one span for each journal", sr.Ended())
	}
	if got := spanAttr(other, "journal.root"); got != true {
		t.Errorf("the second journal's span journal.root = %v, want true", got)
	}
	if got, want := other.Parent().SpanID(), outer.SpanContext().SpanID(); got != want {
		t.Errorf("the second journal's parent = %s, want the first journal span %s", got, want)
	}
	if got, want := other.SpanContext().TraceID(), outer.SpanContext().TraceID(); got != want {
		t.Errorf("the second journal's trace = %s, want the first journal trace %s", got, want)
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
