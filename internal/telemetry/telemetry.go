// Package telemetry records one OpenTelemetry server span per HTTP call, so the response time of showback can be measured.
//
// What a span carries is fixed and small: the name "METHOD route", http.request.method, http.route (the route PATTERN, such as /v1/showback,
// never the address with its parameters), http.response.status_code, and the resource attribute service.name = "showback". Nothing else:
// no query string (it holds the tenant), no path parameter, no header, no person, no composition id. A request that matches no route gets the
// route "unmatched" (never its address) and an unknown method is recorded as _OTHER, so a caller cannot put its own text in a span.
//
// It is off unless OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set: then nothing is created and nothing is
// registered, and Middleware returns its handler untouched. The exporter reads the endpoint itself, as OTLP/HTTP does: a base address
// ("http://collector:4318") gets /v1/traces appended. It is never passed to WithEndpointURL, which takes a path literally and would post a bare
// base address to "/", losing every span without an error.
//
// /healthz, /readyz and /metrics are not traced.
package telemetry

import (
	"context"
	"net/http"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

// ServiceName is the fixed service name of every span.
const ServiceName = "showback"

const (
	envEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
)

// Enabled reports whether an endpoint is configured.
func Enabled() bool {
	return strings.TrimSpace(os.Getenv(envEndpoint)) != "" || strings.TrimSpace(os.Getenv(envTracesEndpoint)) != ""
}

// Setup starts the exporter when an endpoint is configured. It returns a shutdown that flushes the spans (always safe to call) and whether
// tracing is on. With no endpoint it does nothing at all.
func Setup(ctx context.Context) (shutdown func(context.Context) error, on bool, err error) {
	if !Enabled() {
		return func(context.Context) error { return nil }, false, nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return func(context.Context) error { return nil }, false, err
	}
	res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceName(ServiceName)))
	if err != nil {
		return func(context.Context) error { return nil }, false, err
	}
	// Every call is recorded, whatever a caller's traceparent says: these spans exist to measure response times, and a caller that sends "not
	// sampled" must not make its calls disappear from the figures (the SDK's default follows the parent's decision).
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return tp.Shutdown, true, nil
}

var knownMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

func skipped(path string) bool { return path == "/healthz" || path == "/readyz" || path == "/metrics" }

// route is the registered pattern of a request without its method ("GET /v1/showback" -> "/v1/showback"), read after the mux has served it.
func route(r *http.Request) string {
	p := r.Pattern
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[i+1:]
	}
	if p == "" {
		return "unmatched"
	}
	return p
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	if w.code == 0 {
		w.code = c
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Middleware traces every call but the health and metrics ones. Call it after Setup; when tracing is off it returns next unchanged.
// It wraps the handler that holds the mux, because the route pattern is known only once the mux has served the request.
func Middleware(next http.Handler) http.Handler {
	if !Enabled() {
		return next
	}
	tracer := otel.Tracer(ServiceName)
	prop := propagation.TraceContext{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipped(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		method := r.Method
		if !knownMethods[method] {
			method = "_OTHER"
		}
		ctx := prop.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tracer.Start(ctx, method, trace.WithSpanKind(trace.SpanKindServer))
		sw := &statusWriter{ResponseWriter: w}
		r = r.WithContext(ctx)
		defer func() {
			code := sw.code
			if code == 0 {
				code = http.StatusOK
			}
			rt := route(r)
			span.SetName(method + " " + rt)
			span.SetAttributes(
				attribute.String("http.request.method", method),
				attribute.String("http.route", rt),
				attribute.Int("http.response.status_code", code),
			)
			if code >= 500 {
				span.SetStatus(codes.Error, "")
			}
			span.End()
		}()
		next.ServeHTTP(sw, r)
	})
}
