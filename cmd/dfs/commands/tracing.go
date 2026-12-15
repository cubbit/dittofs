package commands

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

// shutdownBound is the bound dfs start passes to devTracing: how long the
// provider's shutdown waits to flush, so a collector that will not answer
// cannot hold the unwinding start longer.
const shutdownBound = 5 * time.Second

// devTracing is the start's tracing wiring: while DITTOFS_OTLP_ENDPOINT is
// set to an http or https URL, a real SDK tracer provider over an OTLP/HTTP
// exporter pointing at it — every span it records leaves as service dittofs
// — and that provider's shutdown, for when the start unwinds, bounded at
// the bound it is given so an unreachable collector cannot hold the exit. An
// endpoint that is no http(s) URL is refused rather than let the exporter
// fall back to its own default silently. Unset, the tracer is nil and the
// shutdown a no-op, and the node runs untraced: Config's nil tracer opens
// every journal without one.
//
// ponytail: the endpoint is an environment gate for development, read outside
// the bootstrap and outside its own tracing settings, with the SDK's own
// defaults for sampling and flushing. Move to the configuration's tracing
// settings, with the sampler they name and a drain-bounded shutdown, once
// configuration reaches tracing.
func devTracing(bound time.Duration) (trace.Tracer, func(context.Context) error, error) {
	endpoint := os.Getenv("DITTOFS_OTLP_ENDPOINT")
	if endpoint == "" {
		return nil, func(context.Context) error { return nil }, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// The value is never printed: a URL can hold a user and a password.
		return nil, nil, errors.New("DITTOFS_OTLP_ENDPOINT: not an http(s) URL with a host")
	}
	// The exporter posts to the URL's path as given, so a collector's base URL
	// gets the OTLP/HTTP traces path.
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	exp, err := otlptracehttp.New(context.Background(),
		otlptracehttp.WithEndpointURL(u.String()))
	if err != nil {
		return nil, nil, fmt.Errorf("an OTLP trace exporter for DITTOFS_OTLP_ENDPOINT: %w", err)
	}
	res, err := tracingResource()
	if err != nil {
		return nil, nil, fmt.Errorf("the tracing resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	return tp.Tracer("dittofs"), func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, bound)
		defer cancel()
		return tp.Shutdown(ctx)
	}, nil
}

// tracingResource is the resource every span carries: service "dittofs" and the
// host name as service.instance.id. The metrics scrape labels each instance
// with its host name too, so a dashboard selects a trace and its series by the
// same value.
func tracingResource() (*sdkresource.Resource, error) {
	attrs := []attribute.KeyValue{semconv.ServiceName("dittofs")}
	if host, err := os.Hostname(); err == nil && host != "" {
		attrs = append(attrs, semconv.ServiceInstanceID(host))
	}
	return sdkresource.Merge(sdkresource.Default(), sdkresource.NewSchemaless(attrs...))
}
