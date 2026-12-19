package tracing_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

type discardWriter struct{ h http.Header }

func (w discardWriter) Header() http.Header       { return w.h }
func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriter) WriteHeader(int)             {}

type benchOut struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func benchHandler(mw ...func(huma.Context, func(huma.Context))) http.Handler {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("b", "1"))
	api.UseMiddleware(mw...)
	huma.Get(api, "/users/{id}", func(context.Context, *idIn) (*benchOut, error) {
		o := &benchOut{}
		o.Body.OK = true

		return o, nil
	})

	return mux
}

func runBench(b *testing.B, h http.Handler) {
	b.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users/42", http.NoBody)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	w := discardWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		h.ServeHTTP(w, req)
	}
}

func BenchmarkBare(b *testing.B) { runBench(b, benchHandler()) }

func BenchmarkTracingNoop(b *testing.B) {
	runBench(b, benchHandler(tracing.New(tracing.WithTracerProvider(noop.NewTracerProvider()))))
}

func BenchmarkTracingRecording(b *testing.B) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	b.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	runBench(b, benchHandler(tracing.New(tracing.WithTracerProvider(tp))))
}

func BenchmarkTracingFiltered(b *testing.B) {
	runBench(b, benchHandler(tracing.New(tracing.WithSkipPaths("/users/{id}"))))
}

func BenchmarkOtelhttpDirectNoop(b *testing.B) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(http.ResponseWriter, *http.Request) {})
	runBench(b, otelhttp.NewHandler(mux, "x", otelhttp.WithTracerProvider(noop.NewTracerProvider())))
}

func BenchmarkTracingDisabled(b *testing.B) {
	runBench(
		b,
		benchHandler(tracing.New(tracing.WithEnabled(false), tracing.WithLogger(slog.New(slog.DiscardHandler)))),
	)
}

func BenchmarkTracingNoopProviders(b *testing.B) {
	runBench(b, benchHandler(tracing.New(
		tracing.WithTracerProvider(noop.NewTracerProvider()),
		tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
		tracing.WithLogger(slog.New(slog.DiscardHandler)),
	)))
}

func BenchmarkTracingPanicPath(b *testing.B) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	b.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	mw := tracing.New(tracing.WithTracerProvider(tp))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
	b.ReportAllocs()
	for b.Loop() {
		func() {
			defer func() { _ = recover() }()
			mw(hctx, func(huma.Context) { panic("boom") })
		}()
	}
}

// BenchmarkHandler is the cost of [tracing.Handler] around a mux, for the four ways a request meets the sampler.
func BenchmarkHandler(b *testing.B) {
	remoteUnsampled := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
	tests := []struct {
		sampler     sdktrace.Sampler
		name        string
		traceparent string
		opts        []tracing.Option
	}{
		{name: "bare"},
		{
			name:    "never metrics off",
			sampler: sdktrace.NeverSample(),
			opts:    []tracing.Option{tracing.WithMeterProvider(metricnoop.NewMeterProvider())},
		},
		{
			name:    "never metrics on",
			sampler: sdktrace.NeverSample(),
			opts:    []tracing.Option{tracing.WithMeterProvider(sdkmetric.NewMeterProvider())},
		},
		{
			name:    "always metrics off",
			sampler: sdktrace.AlwaysSample(),
			opts:    []tracing.Option{tracing.WithMeterProvider(metricnoop.NewMeterProvider())},
		},
		{
			name:    "parent unsampled trusted",
			sampler: sdktrace.ParentBased(sdktrace.AlwaysSample()),
			opts: []tracing.Option{
				tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
				tracing.WithPropagators(propagation.TraceContext{}),
				tracing.WithTrustedCaller(),
			},
			traceparent: remoteUnsampled,
		},
	}
	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /users/{id}", func(http.ResponseWriter, *http.Request) {})
			var h http.Handler = mux
			if tt.sampler != nil {
				tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(tt.sampler))
				b.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
				h = tracing.Handler(mux, append(tt.opts, tracing.WithTracerProvider(tp))...)
			}
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users/42?a=b", http.NoBody)
			req.Header.Set("User-Agent", "bench")
			if tt.traceparent != "" {
				req.Header.Set("Traceparent", tt.traceparent)
			}
			w := discardWriter{h: http.Header{}}
			b.ReportAllocs()
			for b.Loop() {
				clear(w.h)
				req.Pattern = ""
				h.ServeHTTP(w, req)
			}
		})
	}
}
