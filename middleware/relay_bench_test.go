package middleware_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/cleanpath"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

const (
	relaySmall = 300
	relayBulk  = 60 << 10
	traceID    = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
)

// relayTracers are the tracer providers of the relay benchmarks: a no-op one, and the SDK with a sampler that never
// records and one that always does (no span processor: the cost of the spans, not of an exporter).
func relayTracers() []relayTracer {
	return []relayTracer{
		{tracenoop.NewTracerProvider(), "noop"},
		{sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample())), "never"},
		{sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample())), "always"},
	}
}

// relayTracer is a named tracer provider.
type relayTracer struct {
	tp   trace.TracerProvider
	name string
}

// relayRequest is a request of the relay: it carries a trace context and a request ID.
func relayRequest(target, ae string) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, http.NoBody)
	req.Header.Set("User-Agent", "bench")
	req.Header.Set("Traceparent", traceID)
	req.Header.Set("X-Request-ID", "0b2a1c9e-6f1e-4a53-9a43-2f8e7a1c5d11")
	if ae != "" {
		req.Header.Set("Accept-Encoding", ae)
	}

	return req
}

func relayTracing(tp trace.TracerProvider) []tracing.Option {
	return []tracing.Option{
		tracing.WithTracerProvider(tp),
		tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
		tracing.WithPropagators(propagation.TraceContext{}),
	}
}

// relayPlain is the chain of the relay server as it assembles it from the net/http forms: tracing outermost, then the
// request logger, the access log, the path cleaning and the router, the recovery innermost.
func relayPlain(tp trace.TracerProvider, size int, access ...accesslog.Option) http.Handler {
	body := perfBody(size)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/flags", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctJSON)
		_, _ = w.Write(body)
	})
	var h http.Handler = mux
	h = recovery.Handler(recovery.WithLogger(quietLogger()))(h)
	h = cleanpath.Handler()(h)
	h = accesslog.Handler(append([]accesslog.Option{accesslog.WithLogger(quietLogger())}, access...)...)(h)
	h = logging.Handler(h, logging.WithLogger(quietLogger()))

	return tracing.Handler(h, relayTracing(tp)...)
}

// relayMetrics is [relayPlain] with the request metrics between the access log and the path cleaning, as the relay
// server runs it.
func relayMetrics(tb testing.TB, tp trace.TracerProvider, size int) http.Handler {
	tb.Helper()

	count, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(tb, err)

	body := perfBody(size)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/flags", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctJSON)
		_, _ = w.Write(body)
	})

	var h http.Handler = mux
	h = recovery.Handler(recovery.WithLogger(quietLogger()))(h)
	h = cleanpath.Handler()(h)
	h = count(h)
	h = accesslog.Handler(accesslog.WithLogger(quietLogger()))(h)
	h = logging.Handler(h, logging.WithLogger(quietLogger()))

	return tracing.Handler(h, relayTracing(tp)...)
}

// relayHuma is the same chain in the huma form, with the compression middleware inside (the relay does not compress).
func relayHuma(tb testing.TB, tp trace.TracerProvider, size int) http.Handler {
	tb.Helper()
	body := perfBody(size)
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("relay", "1"))
	api.UseMiddleware(
		tracing.New(relayTracing(tp)...),
		logging.New(logging.WithLogger(quietLogger())),
		accesslog.New(accesslog.WithLogger(quietLogger())),
		recovery.New(api, recovery.WithLogger(quietLogger())),
		newCompression(tb),
	)
	huma.Register(api, huma.Operation{OperationID: "get-flags", Method: http.MethodGet, Path: "/v1/flags"},
		func(context.Context, *struct{}) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", ctJSON)
				ctx.SetStatus(http.StatusOK)
				_, _ = ctx.BodyWriter().Write(body)
			}}, nil
		})

	return cleanpath.Handler()(mux)
}

// BenchmarkRelay measures the whole chain as the relay server runs it: a small answer (300 bytes, the size of an
// evaluation) and a bulk one (60 KB, compressed with gzip and with the default coding in the huma form), with tracing
// on a no-op provider and on the SDK with a never and an always sampler. The access log writes JSON at INFO to a
// discarding writer.
func BenchmarkRelay(b *testing.B) {
	run := func(name string, h http.Handler, ae string) {
		b.Run(name, func(b *testing.B) { runRelay(b, h, ae) })
	}
	for _, t := range relayTracers() {
		run("plain/"+t.name+"/small", relayPlain(t.tp, relaySmall), "")
		run("huma/"+t.name+"/small", relayHuma(b, t.tp, relaySmall), acceptAll)
	}
	noop := relayTracers()[0].tp
	always := relayTracers()[2].tp
	// The relay server writes its access log through a record function (and skips some paths): the same chain, in
	// the way semaphore builds it.
	recFn := accesslog.WithRecordFunc(func(ctx context.Context, l *slog.Logger, r *accesslog.Record) {
		l.LogAttrs(ctx, slog.LevelInfo, "request", slog.Int("status", r.Status), slog.String("route", r.Route))
	})
	skip := accesslog.WithRequestSkip(func(r *http.Request) bool { return r.URL.Path == "/health" })
	run("plain/noop/small-metrics", relayMetrics(b, noop, relaySmall), "")
	run("plain/never/small-record-func", relayPlain(relayTracers()[1].tp, relaySmall, recFn, skip), "")
	run("plain/noop/bulk", relayPlain(noop, relayBulk), "")
	run("huma/noop/bulk-gzip", relayHuma(b, noop, relayBulk), encGzip)
	run("huma/noop/bulk-default", relayHuma(b, noop, relayBulk), acceptAll)
	run("huma/always/bulk-gzip", relayHuma(b, always, relayBulk), encGzip)
}

func runRelay(b *testing.B, h http.Handler, ae string) {
	b.Helper()
	req := relayRequest("/v1/flags", ae)
	w := nullWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		req.Pattern = "" // the chain gives the routed pattern back to the request; a new request has none
		h.ServeHTTP(w, req)
	}
}
