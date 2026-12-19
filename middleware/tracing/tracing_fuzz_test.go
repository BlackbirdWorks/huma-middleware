package tracing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

const (
	fuzzTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	fuzzParent  = "00-" + fuzzTraceID + "-00f067aa0ba902b7-01"
)

func FuzzHandler(f *testing.F) {
	f.Add(fuzzParent, "congo=t61rcWkgMzE", "userId=alice;ttl=300", false)
	f.Add("", "", "", true)
	f.Add("00-"+strings.Repeat("0", 32)+"-"+strings.Repeat("0", 16)+"-00", "a=b,a=c", "k=v=w", false)
	f.Add("ff-"+fuzzTraceID+"-00f067aa0ba902b7-01", strings.Repeat("k=v,", 100), strings.Repeat("a=b,", 5000), true)
	f.Add("00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01-extra", "\x00\xff", "%zz=%", false)
	f.Add(fuzzParent+"\r\nX: y", "k=v\n", "\n", true)
	// The provider and both forms are built once for the target; the exporter is reset for each input. The fuzz
	// function of a worker runs one input at a time, so the shared state is never used by two.
	exp := tracetest.NewInMemoryExporter()
	// Every span is recorded: with the default sampler a valid parent whose sampled flag is off is dropped, which is
	// the sampler's decision and not what the target checks.
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	opts := []tracing.Option{tracing.WithTracerProvider(tp), tracing.WithPropagators(prop), tracing.WithTrustedCaller()}
	var seen trace.SpanContext
	mw := tracing.New(opts...)
	plain := tracing.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = trace.SpanContextFromContext(r.Context())
	}), opts...)
	op := &huma.Operation{OperationID: "op", Path: "/x"}
	f.Fuzz(func(t *testing.T, traceparent, tracestate, baggage string, viaHuma bool) {
		if len(traceparent)+len(tracestate)+len(baggage) > 1<<12 {
			t.Skip()
		}
		exp.Reset()
		seen = trace.SpanContext{}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
		h := http.Header{}
		for k, v := range map[string]string{headerTraceparent: traceparent, "Tracestate": tracestate, "Baggage": baggage} {
			if v != "" {
				h[k] = []string{v}
			}
		}
		req.Header = h
		rec := httptest.NewRecorder()
		if viaHuma {
			ctx := humatest.NewContext(op, req, rec)
			mw(ctx, func(c huma.Context) { seen = trace.SpanContextFromContext(c.Context()) })
		} else {
			plain.ServeHTTP(rec, req)
		}
		spans := exp.GetSpans()
		require.Len(t, spans, 1)
		span := spans[0]
		assert.True(t, span.SpanContext.IsValid())
		assert.Equal(t, seen.TraceID(), span.SpanContext.TraceID())
		// The reference: what the stock propagator makes of the same headers.
		ref := trace.SpanContextFromContext(prop.Extract(context.Background(), propagation.HeaderCarrier(h)))
		if ref.IsValid() {
			assert.Equal(t, ref.TraceID(), span.SpanContext.TraceID(), "a valid parent is continued")
			assert.Equal(t, ref.SpanID(), span.Parent.SpanID())
		} else {
			assert.False(t, span.Parent.IsValid(), "an invalid parent starts a new root trace")
		}
		assert.LessOrEqual(t, span.SpanContext.TraceState().Len(), 32, "tracestate has at most 32 members (W3C)")
	})
}
