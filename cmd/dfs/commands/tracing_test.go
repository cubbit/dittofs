package commands

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/semconv/v1.37.0"
)

// With no DITTOFS_OTLP_ENDPOINT, the start's tracing wiring is off: no tracer
// and a shutdown that does nothing, so the node runs untraced.
func TestDevTracingUnsetIsOff(t *testing.T) {
	t.Setenv("DITTOFS_OTLP_ENDPOINT", "")

	tracer, stop, err := devTracing(shutdownBound)
	if err != nil {
		t.Fatalf("devTracing with the endpoint unset: %v", err)
	}
	if tracer != nil {
		t.Errorf("devTracing with the endpoint unset handed a tracer, want nil")
	}
	if stop == nil {
		t.Fatal("devTracing with the endpoint unset handed no shutdown, want a no-op the start can call unguarded")
	}
	if err := stop(context.Background()); err != nil {
		t.Errorf("the no-op shutdown of the unset wiring: got %v, want nil", err)
	}
}

// With DITTOFS_OTLP_ENDPOINT set, the wiring yields a real provider: a span
// it traces leaves through the real OTLP/HTTP exporter to the endpoint, one
// export request over the wire — asserted at a real HTTP listener the test
// binds, caught after the provider's shutdown flushed.
func TestDevTracingExportsToTheEndpoint(t *testing.T) {
	var mu sync.Mutex
	var got []*http.Request
	var bodies []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the export request's body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, r.Clone(r.Context()))
		bodies = append(bodies, len(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DITTOFS_OTLP_ENDPOINT", srv.URL)

	tracer, stop, err := devTracing(shutdownBound)
	if err != nil {
		t.Fatalf("devTracing with the endpoint set to %s: %v", srv.URL, err)
	}
	if tracer == nil {
		t.Fatal("devTracing with the endpoint set handed no tracer, want the provider's")
	}

	_, span := tracer.Start(t.Context(), "the span the test traces")
	span.End()
	if err := stop(context.Background()); err != nil {
		t.Fatalf("the provider's shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("the endpoint received no export request after the provider shut down, want the traced span flushed to it")
	}
	for i, n := range bodies {
		if n == 0 {
			t.Errorf("export request %d of %d carried an empty body, want the encoded span", i+1, len(got))
		}
	}
	for _, r := range got {
		if r.URL.Path != "/v1/traces" {
			t.Errorf("the exporter posted to %s, want the OTLP/HTTP traces path /v1/traces", r.URL.Path)
		}
	}
}

// An endpoint that is no http(s) URL is refused rather than let the exporter
// fall back to its own default and trace nowhere.
func TestDevTracingRefusesANonURL(t *testing.T) {
	for _, endpoint := range []string{"localhost:4318", "not a url", "ftp://collector:4318"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Setenv("DITTOFS_OTLP_ENDPOINT", endpoint)

			tracer, stop, err := devTracing(shutdownBound)
			if err == nil || !strings.Contains(err.Error(), "not an http(s) URL with a host") {
				t.Fatalf("devTracing over %q: err %v, want the refusal naming it no http(s) URL", endpoint, err)
			}
			if tracer != nil || stop != nil {
				t.Errorf("devTracing over %q handed a tracer (%v) and a shutdown (%v) with its refusal", endpoint, tracer != nil, stop != nil)
			}
		})
	}
}

// The refusal names the variable and never its value, which can hold a user
// and a password: not for another scheme, a URL with no host, nor one that
// does not parse.
func TestDevTracingHidesTheValue(t *testing.T) {
	for _, endpoint := range []string{"ftp://u:p@h", "http://u:p@", "http://u:p@[::1"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Setenv("DITTOFS_OTLP_ENDPOINT", endpoint)

			_, _, err := devTracing(shutdownBound)

			const want = "DITTOFS_OTLP_ENDPOINT: not an http(s) URL with a host"

			if err == nil || err.Error() != want {
				t.Fatalf("devTracing over %q: err %v, want %q", endpoint, err, want)
			}

			if strings.Contains(err.Error(), "u:p") {
				t.Errorf("devTracing over %q printed the value: %v", endpoint, err)
			}
		})
	}
}

// An exporter that cannot be built names the variable, not its value: a CA
// set for the collector beside a plain http URL refuses the exporter.
func TestDevTracingExporterErrorHidesTheValue(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	ca := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}

	if err := os.WriteFile(ca, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", ca)
	t.Setenv("DITTOFS_OTLP_ENDPOINT", "http://u:p@collector:4318")

	_, _, err := devTracing(shutdownBound)

	const want = "an OTLP trace exporter for DITTOFS_OTLP_ENDPOINT: "
	if err == nil || !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), "u:p") {
		t.Fatalf("devTracing with a CA over plain http: err %v, want %q and no value", err, want)
	}
}

// The provider's shutdown is bounded: a collector that accepts connections
// and never answers cannot hold the unwinding start, so the flush fails and
// the shutdown returns within the bound and its slack.
func TestDevTracingShutsDownWithinItsBound(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-block // a collector that takes the connection and never answers
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DITTOFS_OTLP_ENDPOINT", srv.URL)
	tracer, stop, err := devTracing(shutdownBound)
	if err != nil {
		t.Fatalf("devTracing over the silent collector: %v", err)
	}
	_, span := tracer.Start(t.Context(), "the span the test traces")
	span.End()

	started := time.Now()
	if err := stop(context.Background()); err == nil {
		t.Error("the shutdown over a collector that never answers: nil, want the flush's failure")
	}
	if took := time.Since(started); took >= 2*shutdownBound {
		t.Errorf("the shutdown waited %v over a collector that never answers, want it bounded at %v", took, shutdownBound)
	}
}

// A bad endpoint refuses the start, naming the tracing provider.
func TestStartRefusesABadOTLPEndpoint(t *testing.T) {
	code, out := runChild(t, installed(t, t.TempDir()), "DITTOFS_OTLP_ENDPOINT=localhost:4318")

	const want = "Error: building the tracing provider: DITTOFS_OTLP_ENDPOINT: not an http(s) URL"
	if code == 0 || !strings.Contains(out, want) {
		t.Fatalf("dfs start over localhost:4318 as the OTLP endpoint: exit %d, output:\n%s\nwant non-zero naming the tracing provider", code, out)
	}
}

// The resource every span carries names the service and the host as its
// instance, so a trace is selected by the same value the metrics scrape labels
// the node's series with.
func TestTracingResourceNamesTheHost(t *testing.T) {
	res, err := tracingResource()
	if err != nil {
		t.Fatalf("tracingResource: %v", err)
	}
	set := res.Set()
	if got, ok := set.Value(semconv.ServiceNameKey); !ok || got.AsString() != "dittofs" {
		t.Errorf("service.name = %q (present %v), want %q", got.AsString(), ok, "dittofs")
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname: %v", err)
	}
	if got, ok := set.Value(semconv.ServiceInstanceIDKey); !ok || got.AsString() != host {
		t.Errorf("service.instance.id = %q (present %v), want the host name %q", got.AsString(), ok, host)
	}
}
