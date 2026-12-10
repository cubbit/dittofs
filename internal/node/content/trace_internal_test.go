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

func TestJournalTracerKeepsAnOuterJournalAcrossAnotherJournal(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	first, second := journal.JournalID{1}, journal.JournalID{2}
	firstTracer := journalTracer(tracer, first)
	secondTracer := journalTracer(tracer, second)

	ctxFirst, endFirst := firstTracer(context.Background(), journal.SpanSync)
	ctxSecond, endSecond := secondTracer(ctxFirst, journal.SpanSync)
	_, endInner := firstTracer(ctxSecond, journal.SpanSync)
	endInner(nil)
	endSecond(nil)
	endFirst(nil)

	var firstSpans, secondSpans []sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		switch spanAttr(s, "journal") {
		case hex.EncodeToString(first[:]):
			firstSpans = append(firstSpans, s)
		case hex.EncodeToString(second[:]):
			secondSpans = append(secondSpans, s)
		}
	}
	if len(firstSpans) != 2 || len(secondSpans) != 1 {
		t.Fatalf("spans = %v, want two of the first journal and one of the second", sr.Ended())
	}
	middle := secondSpans[0]
	var outer, inner sdktrace.ReadOnlySpan
	for _, s := range firstSpans {
		if s.Parent().SpanID() == middle.SpanContext().SpanID() {
			inner = s
		} else {
			outer = s
		}
	}
	if outer == nil || inner == nil {
		t.Fatalf("the first journal's spans = %v, want one outer and one inner", firstSpans)
	}
	if got := spanAttr(outer, "journal.root"); got != true {
		t.Errorf("outer span journal.root = %v, want true", got)
	}
	if got := spanAttr(middle, "journal.root"); got != true {
		t.Errorf("the other journal's span journal.root = %v, want true", got)
	}
	if got := spanAttr(inner, "journal.root"); got != false {
		t.Errorf("inner span journal.root = %v, want false", got)
	}
	if got, want := middle.Parent().SpanID(), outer.SpanContext().SpanID(); got != want {
		t.Errorf("the other journal's parent = %s, want the outer span %s", got, want)
	}
	if got, want := inner.Parent().SpanID(), middle.SpanContext().SpanID(); got != want {
		t.Errorf("inner parent = %s, want the other journal's span %s", got, want)
	}
	if got, want := inner.SpanContext().TraceID(), outer.SpanContext().TraceID(); got != want {
		t.Errorf("inner trace = %s, want the outer trace %s", got, want)
	}
}

func TestJournalTracerMarksOverlappingSameJournalSpansAsRoots(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	id := journal.JournalID{1}
	tr := journalTracer(tracer, id)

	parentCtx, parent := tracer.Start(context.Background(), "request")
	_, endFirst := tr(parentCtx, journal.SpanSync)
	_, endSecond := tr(parentCtx, journal.SpanSync)
	endFirst(nil)
	endSecond(nil)
	parent.End()

	spans := sr.Ended()
	if len(spans) != 3 {
		t.Fatalf("spans = %v, want two journal spans and the request", spans)
	}
	for _, s := range spans[:2] {
		if got := spanAttr(s, "journal.root"); got != true {
			t.Errorf("%s journal.root = %v, want true", s.Name(), got)
		}
		if got, want := s.Parent().SpanID(), parent.SpanContext().SpanID(); got != want {
			t.Errorf("%s parent = %s, want the request span %s", s.Name(), got, want)
		}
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
