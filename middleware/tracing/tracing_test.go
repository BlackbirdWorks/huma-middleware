package tracing_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	spanUser   = "GET /users/{id}"
	pathHealth = "/healthz"
)

type out struct {
	Body struct {
		TraceID string `json:"traceId"`
	}
}

type idIn struct {
	ID string `path:"id"`
}

type fixture struct {
	handler http.Handler
	spans   *tracetest.InMemoryExporter
	reader  *sdkmetric.ManualReader
}

type builder func(t *testing.T, mw func(huma.Context, func(huma.Context))) (http.Handler, huma.API)

func builders() map[string]builder {
	return map[string]builder{
		"humatest": func(t *testing.T, _ func(huma.Context, func(huma.Context))) (http.Handler, huma.API) {
			t.Helper()
			h, api := humatest.New(t)

			return h, api
		},
		"humago": func(_ *testing.T, _ func(huma.Context, func(huma.Context))) (http.Handler, huma.API) {
			mux := http.NewServeMux()

			return mux, humago.New(mux, huma.DefaultConfig("t", "1"))
		},
		"humachi": func(_ *testing.T, _ func(huma.Context, func(huma.Context))) (http.Handler, huma.API) {
			r := chi.NewRouter()

			return r, humachi.New(r, huma.DefaultConfig("t", "1"))
		},
	}
}

func newFixture(t *testing.T, b builder, opts ...tracing.Option) fixture {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	reader := sdkmetric.NewManualReader()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		assert.NoError(t, tp.Shutdown(context.Background()))
		assert.NoError(t, mp.Shutdown(context.Background()))
	})

	base := make([]tracing.Option, 0, 3+len(opts))
	base = append(base,
		tracing.WithTracerProvider(tp),
		tracing.WithMeterProvider(mp),
		tracing.WithPropagators(propagation.TraceContext{}),
	)
	h, api := b(t, nil)
	api.UseMiddleware(tracing.New(append(base, opts...)...))

	huma.Get(api, "/users/{id}", func(ctx context.Context, in *idIn) (*out, error) {
		switch in.ID {
		case "boom":
			return nil, huma.Error500InternalServerError("boom")
		case "missing":
			return nil, huma.Error404NotFound("missing")
		}
		o := &out{}
		o.Body.TraceID = trace.SpanContextFromContext(ctx).TraceID().String()

		return o, nil
	})
	huma.Get(api, pathHealth, func(context.Context, *struct{}) (*out, error) { return &out{}, nil })

	return fixture{handler: h, spans: exp, reader: reader}
}

func (f fixture) do(path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)

	return rec
}

func attr(kvs []attribute.KeyValue, key string) (attribute.Value, bool) {
	for _, kv := range kvs {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}

	return attribute.Value{}, false
}

// durationRoutes returns the http.route label of every request duration data point.
func durationRoutes(t *testing.T, reader *sdkmetric.ManualReader) []string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var routes []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || m.Name != "http.server.request.duration" {
				continue
			}
			for _, dp := range h.DataPoints {
				if v, found := dp.Attributes.Value("http.route"); found {
					routes = append(routes, v.AsString())
				}
			}
		}
	}

	return routes
}

func panicIf(b bool) {
	if b {
		panic("again")
	}
}

// TestNew covers the middleware: spans, parents, filters, names, options, panics and the views.
func TestNew(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "spans", run: runSpans},
		{name: "parent and handler context", run: runParentAndHandlerContext},
		{name: "default propagator", run: runDefaultPropagatorAndNoOperation},
		{name: "unshared views", run: runViewsAreNeverShared},
		{name: "panic", run: runPanicIsRecordedAndRaisedAgain},
		{name: "abort", run: runAbortMarksTheSpan},
		{name: "clean views after a panic", run: runViewsAreCleanAfterAPanic},
		{name: "recovery outside", run: runRecoveryOutsideTracing},
		{name: "trust of the incoming trace", run: runTrustOfTheIncomingTrace},
		{name: "client cannot force sampling", run: runClientCannotForceSampling},
		{name: "client address from forwarded for", run: runClientAddressFromForwardedFor},
		{name: "sampler sees the connection", run: runSamplerSeesTheClientAddressOfTheConnection},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runSpans(t *testing.T) {
	t.Helper()

	tests := []struct {
		name       string
		path       string
		wantName   string
		wantStatus codes.Code
		wantCode   int64
		wantHTTP   int
	}{
		{"ok", "/users/42", spanUser, codes.Unset, 200, http.StatusOK},
		{"server error", "/users/boom", spanUser, codes.Error, 500, http.StatusInternalServerError},
		{"client error unset", "/users/missing", spanUser, codes.Unset, 404, http.StatusNotFound},
	}
	for an, b := range builders() {
		for _, tt := range tests {
			t.Run(an+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t, b)
				rec := f.do(tt.path)
				require.Equal(t, tt.wantHTTP, rec.Code)

				spans := f.spans.GetSpans()
				require.Len(t, spans, 1)
				s := spans[0]
				assert.Equal(t, tt.wantName, s.Name)
				assert.Equal(t, trace.SpanKindServer, s.SpanKind)
				assert.Equal(t, tt.wantStatus, s.Status.Code)
				route, ok := attr(s.Attributes, "http.route")
				require.True(t, ok)
				assert.Equal(t, "/users/{id}", route.AsString())
				code, ok := attr(s.Attributes, "http.response.status_code")
				require.True(t, ok)
				assert.Equal(t, tt.wantCode, code.AsInt64())
				method, _ := attr(s.Attributes, "http.request.method")
				assert.Equal(t, "GET", method.AsString())
			})
		}
	}
}

func runParentAndHandlerContext(t *testing.T) {
	t.Helper()

	const (
		wantTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
		wantSpan  = "00f067aa0ba902b7"
	)
	for an, b := range builders() {
		t.Run(an, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, b, tracing.WithTrustedCaller())
			rec := f.do("/users/42", "Traceparent", "00-"+wantTrace+"-"+wantSpan+"-01")
			require.Equal(t, http.StatusOK, rec.Code)

			spans := f.spans.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, wantTrace, spans[0].SpanContext.TraceID().String())
			assert.Equal(t, wantTrace, spans[0].Parent.TraceID().String())
			assert.Equal(t, wantSpan, spans[0].Parent.SpanID().String())
			assert.True(t, spans[0].Parent.IsRemote())
			assert.Contains(t, rec.Body.String(), wantTrace, "handler sees the span context")
		})
	}
}

func runDefaultPropagatorAndNoOperation(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	mw := tracing.New(tracing.WithTracerProvider(tp), tracing.WithSpanNameFormatter(func(m, r string) string {
		return m + "|" + r
	}))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	hctx := humatest.NewContext(nil, req, httptest.NewRecorder())
	called := false
	mw(hctx, func(huma.Context) { called = true })
	assert.True(t, called)
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET|", spans[0].Name, "no operation, no route")
}

// runHumaFormFiltersByTemplate checks that the path and request filters of the huma form see the route
// template only: the concrete URL path "/users/42" must not match a skip for "/users/42".
// runViewsAreNeverShared serves requests from many goroutines through one middleware, some of which panic:
// a view must never be used by two requests at once. Run it with -race.
func runViewsAreNeverShared(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	mw := tracing.New(
		tracing.WithTracerProvider(tp),
		tracing.WithTrustedCaller(),
		tracing.WithPropagators(propagation.TraceContext{}),
	)
	var wg sync.WaitGroup
	const goroutines, perGoroutine = 8, 25
	for g := range goroutines {
		wg.Go(func() {
			for i := range perGoroutine {
				route := "/r" + strconv.Itoa(g)
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, route, http.NoBody)
				req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
				req.Header.Add("X-Multi", "a")
				hctx := humatest.NewContext(&huma.Operation{OperationID: "r", Path: route}, req, httptest.NewRecorder())
				run := func() { mw(hctx, func(huma.Context) { panicIf(i%5 == 0) }) }
				if i%5 == 0 {
					assert.Panics(t, run)
				} else {
					run()
				}
			}
		})
	}
	wg.Wait()
	spans := exp.GetSpans()
	assert.Len(t, spans, goroutines*perGoroutine)
	for _, s := range spans {
		assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", s.SpanContext.TraceID().String())
		route, ok := attr(s.Attributes, "http.route")
		assert.True(t, ok)
		assert.Equal(t, "GET "+route.AsString(), s.Name)
	}
}

// runViewsAreCleanAfterAPanic panics through tracing, recovery being outside it so that the panic crosses tracing,
// with a request that carries a user agent and a parent trace, then serves more requests: none shows anything of the
// panicked one.
func runViewsAreCleanAfterAPanic(t *testing.T) {
	t.Helper()

	const leakyAgent, parent = "leaky-agent", "4bf92f3577b34da6a3ce929d0e0e4736"
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(
		recovery.New(api, recovery.WithLogger(slog.New(slog.DiscardHandler))),
		tracing.New(
			tracing.WithTracerProvider(tp),
			tracing.WithTrustedCaller(),
			tracing.WithPropagators(propagation.TraceContext{}),
		),
	)
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*struct{}, error) { panic(panicMsg) })
	huma.Get(api, "/ok", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	serve := func(path string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		return rec
	}
	rec := serve("/boom", "User-Agent", leakyAgent, "Traceparent", "00-"+parent+"-00f067aa0ba902b7-01")
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "recovery answers, the panic crossed tracing")
	for range 20 {
		assert.Equal(t, http.StatusNoContent, serve("/ok").Code)
	}

	spans := exp.GetSpans()
	require.Len(t, spans, 21)
	assert.Equal(t, parent, spans[0].SpanContext.TraceID().String())
	assert.Equal(t, codes.Error, spans[0].Status.Code)
	for _, sp := range spans[1:] {
		assert.NotEqual(t, parent, sp.SpanContext.TraceID().String(), "no parent from the panicked request")
		assert.False(t, sp.Parent.IsValid())
		assert.Equal(t, codes.Unset, sp.Status.Code)
		for _, kv := range sp.Attributes {
			assert.NotContains(t, kv.Value.String(), leakyAgent, "attribute %s", kv.Key)
		}
		assert.Empty(t, sp.Events, "no exception of the panicked request")
	}
}

// panicRow is a panic served through one form of the middleware.
type panicRow struct {
	value        any
	name         string
	wantMessage  string
	wantRecorded bool
	// late means the handler started the response (202 and a body) before it panicked.
	late bool
	// refused means the handler set a status that the writer refuses (and recovered that panic) before it panicked.
	refused bool
}

// serve runs the row through the form and returns the value the panic was raised again with.
func (tt panicRow) serve(form string, opts []tracing.Option) any {
	var raised any
	func() {
		defer func() { raised = recover() }()
		tt.run(form, opts)
	}()

	return raised
}

// run serves the row through the form.
func (tt panicRow) run(form string, opts []tracing.Option) {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom", http.NoBody)
	if form == formHandler {
		tracing.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tt.late {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte("partial"))
			}
			panic(tt.value)
		}), opts...).ServeHTTP(httptest.NewRecorder(), req)

		return
	}
	op := &huma.Operation{OperationID: panicMsg, Path: "/boom"}
	hctx := humatest.NewContext(op, req, httptest.NewRecorder())
	tracing.New(opts...)(hctx, func(c huma.Context) {
		if tt.late {
			c.SetStatus(http.StatusAccepted)
		}
		if tt.refused {
			func() {
				defer func() { _ = recover() }()
				c.SetStatus(1000)
			}()
		}
		panic(tt.value)
	})
}

// check asserts what the span of the row holds: the exception, and status code 500 only before the response started.
func (tt panicRow) check(t *testing.T, s tracetest.SpanStub) {
	t.Helper()
	assert.Equal(t, codes.Error, s.Status.Code)
	recorded := panicEvents(s)
	require.Len(t, recorded, 1)
	assert.Equal(t, tt.wantMessage, recorded[0]["exception.message"])
	assert.Contains(t, recorded[0]["exception.stacktrace"], "tracing_test.go")
	code, ok := attr(s.Attributes, "http.response.status_code")
	if tt.late {
		assert.False(t, ok && code.AsInt64() == http.StatusInternalServerError, "no 500 after a started response")

		return
	}
	require.True(t, ok)
	assert.EqualValues(t, http.StatusInternalServerError, code.AsInt64())
}

func runPanicIsRecordedAndRaisedAgain(t *testing.T) {
	t.Helper()

	tests := []panicRow{
		{name: "string", value: panicMsg, wantMessage: wantPanicBoom, wantRecorded: true},
		{name: "after a started response", value: panicMsg, wantMessage: wantPanicBoom, wantRecorded: true, late: true},
		{
			name: "big string", value: strings.Repeat("x", 5000), wantMessage: "panic: " + strings.Repeat("x", 1024),
			wantRecorded: true,
		},
		{
			name: "big bytes", value: bytes.Repeat([]byte{7}, 5000),
			wantMessage: "panic: " + ("[" + strings.Repeat("7 ", 600))[:1024], wantRecorded: true, late: true,
		},
		{name: "error", value: errDomain, wantMessage: "panic: domain failure", wantRecorded: true},
		{name: "abort handler is not an error", value: http.ErrAbortHandler, wantRecorded: false},
	}
	for _, form := range []string{formHuma, formHandler} {
		for _, tt := range tests {
			t.Run(form+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				exp := tracetest.NewInMemoryExporter()
				reader := sdkmetric.NewManualReader()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
				mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				raised := tt.serve(form, []tracing.Option{
					tracing.WithTracerProvider(tp), tracing.WithMeterProvider(mp),
					tracing.WithPropagators(propagation.TraceContext{}),
				})
				assert.Equal(t, tt.value, raised, "the original value is raised again")

				spans := exp.GetSpans()
				require.Len(t, spans, 1, "the span is ended")
				if !tt.wantRecorded {
					assert.Empty(t, panicEvents(spans[0]))

					return
				}
				tt.check(t, spans[0])
				if form == formHuma && !tt.late {
					assert.Equal(
						t,
						[]string{"/boom"},
						durationRoutes(t, reader),
						"otelhttp recorded the 500 in its metrics",
					)
				}
			})
		}
	}
}

// typeAbort is the type of the exception that an abort leaves on a span.
const typeAbort = "*errors.errorString"

// runAbortMarksTheSpan checks that an abort ([http.ErrAbortHandler]) is raised again as it is, and leaves a span that
// is an error with one exception: the client got a cut-short answer or none, which must not look like a clean 200.
func runAbortMarksTheSpan(t *testing.T) {
	t.Helper()

	type want struct {
		types  []string
		status int64
		code   codes.Code
	}
	tests := []struct {
		name    string
		form    string
		want    want
		late    bool
		refused bool
	}{
		{
			name: "huma after a refused status", form: formHuma, refused: true,
			want: want{code: codes.Error, types: []string{typeAbort}, status: http.StatusInternalServerError},
		},
		{
			name: "huma before the response", form: formHuma,
			want: want{code: codes.Error, types: []string{typeAbort}, status: http.StatusInternalServerError},
		},
		{
			name: "huma after the response started", form: formHuma, late: true,
			want: want{code: codes.Error, types: []string{typeAbort}, status: http.StatusAccepted},
		},
		{
			name: "handler before the response", form: formHandler,
			want: want{code: codes.Error, types: []string{typeAbort}},
		},
		{
			name: "handler after the response started", form: formHandler, late: true,
			want: want{code: codes.Error, types: []string{typeAbort}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			row := panicRow{name: tt.name, value: http.ErrAbortHandler, late: tt.late, refused: tt.refused}
			raised := row.serve(tt.form, []tracing.Option{tracing.WithTracerProvider(tp)})
			assert.Equal(t, http.ErrAbortHandler, raised, "the abort is raised again as it is")

			spans := exp.GetSpans()
			require.Len(t, spans, 1, "the span is ended")
			var types []string
			for _, ev := range spans[0].Events {
				for _, kv := range ev.Attributes {
					if kv.Key == "exception.type" {
						types = append(types, kv.Value.AsString())
					}
				}
			}
			var status int64
			if v, ok := attr(spans[0].Attributes, "http.response.status_code"); ok {
				status = v.AsInt64()
			}
			assert.Equal(t, tt.want, want{code: spans[0].Status.Code, types: types, status: status})
		})
	}
}

// TestHandler covers the net/http form.
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "wrapper", run: runHandlerWrapper},
		{name: "writer", run: runHandlerWriter},
		{name: "no pattern", run: runHandlerNameFormatterWithoutPattern},
		{name: "route on the span", run: runHandlerPutsTheRouteOnTheSpan},
		{name: "multipart and pattern", run: runHandlerGivesBackWhatItsCopyLearned},
		{name: "read from", run: runHandlerKeepsReadFrom},
		{name: "panic value", run: runHandlerKeepsThePanicValue},
		{name: "bare request", run: runHandlerBareRequest},
		{name: "tracer of the parent span", run: runHandlerTracerOfTheParent},
		{name: "server name with port", run: runHandlerServerPortOnTheMetric},
		{name: "instrument refused", run: runHandlerInstrumentRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runHandlerWrapper(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /raw/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := tracing.Handler(mux,
		tracing.WithTracerProvider(tp),
		tracing.WithPropagators(propagation.TraceContext{}),
		tracing.WithSkipPaths("/skip"),
		tracing.WithRequestFilter(func(r *http.Request) bool { return r.URL.Path != "/nofilter" }),
	)

	for _, p := range []string{"/raw/1", "/skip", "/nofilter"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, p, http.NoBody))
	}
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /raw/{id}", spans[0].Name)
}

func runHandlerNameFormatterWithoutPattern(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	h := tracing.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		tracing.WithTracerProvider(tp),
		tracing.WithSpanNameFormatter(func(m, r string) string { return m + "|" + r }))
	h.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody),
	)
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET|", spans[0].Name)
}

func runHandlerPutsTheRouteOnTheSpan(t *testing.T) {
	t.Helper()

	tests := []struct {
		name      string
		target    string
		host      string
		wantName  string
		wantRoute string
		panics    bool
	}{
		{name: "matched pattern", target: "/raw/7", wantName: "GET /raw/{id}", wantRoute: "/raw/{id}"},
		{
			name:      "method and host are stripped",
			target:    "/h/7",
			host:      "example.com",
			wantName:  "GET /h/{id}",
			wantRoute: "/h/{id}",
		},
		{name: "unmatched has no route and a low cardinality name", target: "/nothing/1234", wantName: "GET"},
		{
			name:      "a panic keeps the route",
			target:    "/boom/7",
			wantName:  "GET /boom/{id}",
			wantRoute: "/boom/{id}",
			panics:    true,
		},
		{
			name:      "an abort keeps the route",
			target:    "/abort/7",
			wantName:  "GET /abort/{id}",
			wantRoute: "/abort/{id}",
			panics:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			mux := http.NewServeMux()
			mux.HandleFunc("GET /raw/{id}", func(http.ResponseWriter, *http.Request) {})
			mux.HandleFunc("GET example.com/h/{id}", func(http.ResponseWriter, *http.Request) {})
			mux.HandleFunc("GET /boom/{id}", func(http.ResponseWriter, *http.Request) { panic("boom") })
			mux.HandleFunc("GET /abort/{id}", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
			h := tracing.Handler(mux, tracing.WithTracerProvider(tp))
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tt.target, http.NoBody)
			if tt.host != "" {
				req.Host = tt.host
			}
			run := func() { h.ServeHTTP(httptest.NewRecorder(), req) }
			if tt.panics {
				assert.Panics(t, run)
			} else {
				run()
			}
			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantName, spans[0].Name)
			route, ok := attr(spans[0].Attributes, "http.route")
			assert.Equal(t, tt.wantRoute != "", ok)
			assert.Equal(t, tt.wantRoute, route.AsString())
		})
	}
}

// longError is an error with a long message.
type longError string

func (e longError) Error() string { return string(e) }

// capturedSpan keeps the errors recorded on a span.
type capturedSpan struct {
	trace.Span

	errs *[]error
}

func (s capturedSpan) RecordError(err error, opts ...trace.EventOption) {
	*s.errs = append(*s.errs, err)
	s.Span.RecordError(err, opts...)
}

// capturingTracer starts spans that keep their recorded errors.
type capturingTracer struct {
	trace.Tracer

	errs *[]error
}

func (c capturingTracer) Start(
	ctx context.Context, name string, opts ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	ctx, span := c.Tracer.Start(ctx, name, opts...) //nolint:spancheck // the caller ends the span
	wrapped := capturedSpan{Span: span, errs: c.errs}

	return trace.ContextWithSpan(ctx, wrapped), wrapped //nolint:spancheck // see above
}

// capturingProvider hands out capturingTracers.
type capturingProvider struct {
	trace.TracerProvider

	errs *[]error
}

func (c capturingProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return capturingTracer{Tracer: c.TracerProvider.Tracer(name, opts...), errs: c.errs}
}

// runHandlerKeepsThePanicValue checks that PanicError.Value is the original value, a string or not, long or short,
// while its message is bounded.
func runHandlerKeepsThePanicValue(t *testing.T) {
	t.Helper()

	long := strings.Repeat("x", 10<<20)
	tests := []struct {
		value   any
		name    string
		wantLen int
	}{
		{name: "short string", value: panicMsg, wantLen: len("panic: boom")},
		{name: "long string", value: long, wantLen: len("panic: ") + 1024},
		{name: "long error", value: longError(long), wantLen: len("panic: ") + 1024},
		{name: "other type", value: 42, wantLen: len("panic: 42")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var errs []error
			tp := capturingProvider{TracerProvider: sdktrace.NewTracerProvider(), errs: &errs}
			h := tracing.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(tt.value) }),
				tracing.WithTracerProvider(tp))
			assert.PanicsWithValue(t, tt.value, func() {
				h.ServeHTTP(
					httptest.NewRecorder(),
					httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody),
				)
			})
			require.Len(t, errs, 1)
			var pe *tracing.PanicError
			require.ErrorAs(t, errs[0], &pe)
			assert.Equal(t, tt.value, pe.Value, "the original value, whatever its length")
			assert.Len(t, pe.Error(), tt.wantLen)
		})
	}
}

// The ways readFromHandler serves the file.
const (
	modeCopy  = "copy"
	modePanic = "panic after copy"
	modeRange = "range"
)

// readFromStack builds one nesting of tracing.Handler and recovery.Handler around next.
type readFromStack func(next http.Handler, tp *sdktrace.TracerProvider, started chan<- bool) http.Handler

// readFromStacks returns the nestings by name; withRecovery tells which have a recovery layer.
func readFromStacks() (map[string]readFromStack, map[string]bool) {
	rec := func(started chan<- bool) func(http.Handler) http.Handler {
		return recovery.Handler(
			recovery.WithLogger(slog.New(slog.DiscardHandler)),
			recovery.WithOnPanic(func(_ context.Context, _ any, responseStarted bool) { started <- responseStarted }),
		)
	}
	stacks := map[string]readFromStack{
		"tracing": func(next http.Handler, tp *sdktrace.TracerProvider, _ chan<- bool) http.Handler {
			return tracing.Handler(next, tracing.WithTracerProvider(tp))
		},
		"recovery": func(next http.Handler, _ *sdktrace.TracerProvider, started chan<- bool) http.Handler {
			return rec(started)(next)
		},
		"recovery outside tracing": func(next http.Handler, tp *sdktrace.TracerProvider, started chan<- bool) http.Handler {
			return rec(started)(tracing.Handler(next, tracing.WithTracerProvider(tp)))
		},
		"tracing outside recovery": func(next http.Handler, tp *sdktrace.TracerProvider, started chan<- bool) http.Handler {
			return tracing.Handler(rec(started)(next), tracing.WithTracerProvider(tp))
		},
	}

	return stacks, map[string]bool{"recovery": true, "recovery outside tracing": true, "tracing outside recovery": true}
}

// readFromHandler serves file in the given way and reports what it saw on problems (it runs on the server goroutine).
func readFromHandler(mode, file string, problems chan<- string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(file)
		if err != nil {
			problems <- err.Error()

			return
		}
		defer func() { _ = f.Close() }()
		rf, isReaderFrom := w.(io.ReaderFrom)
		if !isReaderFrom {
			problems <- "not an io.ReaderFrom"
		}
		switch {
		case mode == modeRange:
			http.ServeContent(w, r, "data.bin", time.Time{}, f)
		case isReaderFrom && mode == modePanic:
			if _, err = rf.ReadFrom(f); err != nil {
				problems <- err.Error()
			}
			panic("after the copy")
		default:
			if _, err = io.Copy(w, f); err != nil {
				problems <- err.Error()
			}
		}
	})
}

// getAll serves one request on a real server and returns the status, the body and the error of reading it, once the
// handler has returned.
func getAll(t *testing.T, h http.Handler, rangeHeader string) (int, []byte, error) {
	t.Helper()

	done := make(chan struct{}, 1)
	srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		h.ServeHTTP(w, r)
	}))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/data", http.NoBody)
	require.NoError(t, err)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	<-done

	return resp.StatusCode, body, readErr
}

// assertReadError checks the error of reading a body: the response was cut when a panic ended it after it started.
func assertReadError(t *testing.T, err error, cut bool) {
	t.Helper()

	if cut {
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the client sees that the response was cut")

		return
	}
	require.NoError(t, err)
}

// assertNo500 checks that no span got status code 500.
func assertNo500(t *testing.T, exp *tracetest.InMemoryExporter) {
	t.Helper()

	for _, sp := range exp.GetSpans() {
		for _, kv := range sp.Attributes {
			if kv.Key == "http.response.status_code" {
				assert.NotEqual(
					t,
					int64(http.StatusInternalServerError),
					kv.Value.AsInt64(),
					"no 500 on a started response",
				)
			}
		}
	}
}

// runHandlerKeepsReadFrom checks, on a real server, that the wrappers keep [io.ReaderFrom] (the sendfile path of
// [io.Copy] and [http.ServeContent]) in every order, that the bytes arrive, that a panic after ReadFrom sees a
// started response, and that a range request still answers 206.
func runHandlerKeepsReadFrom(t *testing.T) {
	t.Helper()

	content := make([]byte, 1<<20)
	for i := range content {
		content[i] = byte(i * 7)
	}
	file := filepath.Join(t.TempDir(), "data.bin")
	require.NoError(t, os.WriteFile(file, content, 0o600))

	tests := []struct {
		name       string
		mode       string
		header     string
		wantBody   []byte
		wantStatus int
	}{
		{name: "copy", mode: modeCopy, wantStatus: http.StatusOK, wantBody: content},
		{name: "panic after copy", mode: modePanic, wantStatus: http.StatusOK, wantBody: content},
		{
			name:       "range",
			mode:       "range",
			header:     "bytes=100-199",
			wantStatus: http.StatusPartialContent,
			wantBody:   content[100:200],
		},
	}
	stacks, withRecovery := readFromStacks()
	for name, build := range stacks {
		for _, tt := range tests {
			if tt.mode == modePanic && !withRecovery[name] {
				continue
			}
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				exp := tracetest.NewInMemoryExporter()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
				started := make(chan bool, 1)
				problems := make(chan string, 8)
				status, body, readErr := getAll(
					t,
					build(readFromHandler(tt.mode, file, problems), tp, started),
					tt.header,
				)

				close(problems)
				for p := range problems {
					assert.Fail(t, "handler", p)
				}
				assert.Equal(t, tt.wantStatus, status)
				assert.Equal(t, tt.wantBody, body)
				assertReadError(t, readErr, tt.mode == modePanic)
				if tt.mode == modePanic {
					assert.True(t, <-started, "the hook sees a started response")
					assertNo500(t, exp)
				}
			})
		}
	}
}

// runHandlerGivesBackWhatItsCopyLearned checks the multipart form and the routing pattern of otelhttp's copy.
func runHandlerGivesBackWhatItsCopyLearned(t *testing.T) {
	t.Helper()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "a.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	var seen *http.Request
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/{id}", func(w http.ResponseWriter, r *http.Request) {
		seen = r
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		assert.NoError(t, r.ParseMultipartForm(1))
	})
	h := tracing.Handler(mux, tracing.WithTracerProvider(tp))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/upload/7", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	h.ServeHTTP(httptest.NewRecorder(), req)
	t.Cleanup(func() { // the handler is called directly, so the server that removes the upload files is not there
		if req.MultipartForm != nil {
			assert.NoError(t, req.MultipartForm.RemoveAll())
		}
	})

	require.NotNil(t, seen)
	require.NotNil(t, req.MultipartForm)
	assert.Same(t, seen.MultipartForm, req.MultipartForm)
	assert.Equal(t, "POST /upload/{id}", req.Pattern)
}

const (
	reasonNoop     = "the tracer provider and the meter provider are no-op"
	reasonDisabled = "WithEnabled(false)"
)

type detectionCase struct {
	build       func(exp *tracetest.InMemoryExporter) []tracing.Option
	name        string
	wantReason  string
	wantSpans   int
	wantDormant bool
}

// providers returns an SDK tracer provider exporting to exp, and a meter provider.
func providers(exp *tracetest.InMemoryExporter) (*sdktrace.TracerProvider, *sdkmetric.MeterProvider) {
	return sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)), sdkmetric.NewMeterProvider()
}

func detectionCases() []detectionCase {
	return []detectionCase{
		{
			name: "both no-op values",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				return []tracing.Option{
					tracing.WithTracerProvider(tracenoop.NewTracerProvider()),
					tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
				}
			},
			wantReason: reasonNoop, wantDormant: true,
		},
		{
			name: "both no-op pointers",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				tp, mp := tracenoop.NewTracerProvider(), metricnoop.NewMeterProvider()

				return []tracing.Option{tracing.WithTracerProvider(&tp), tracing.WithMeterProvider(&mp)}
			},
			wantReason: reasonNoop, wantDormant: true,
		},
		{
			name: "only the tracer is no-op",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				_, mp := providers(tracetest.NewInMemoryExporter())

				return []tracing.Option{
					tracing.WithTracerProvider(tracenoop.NewTracerProvider()),
					tracing.WithMeterProvider(mp),
				}
			},
		},
		{
			name: "only the meter is no-op",
			build: func(exp *tracetest.InMemoryExporter) []tracing.Option {
				tp, _ := providers(exp)

				return []tracing.Option{
					tracing.WithTracerProvider(tp),
					tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
				}
			},
			wantSpans: 1,
		},
		{
			name: "no-op tracer without an explicit meter provider",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				return []tracing.Option{tracing.WithTracerProvider(tracenoop.NewTracerProvider())}
			},
		},
		{
			name: "nothing passed: the global delegate is never taken for disabled",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				return nil
			},
		},
		{
			name: "disabled explicitly",
			build: func(exp *tracetest.InMemoryExporter) []tracing.Option {
				tp, mp := providers(exp)

				return []tracing.Option{
					tracing.WithTracerProvider(tp),
					tracing.WithMeterProvider(mp),
					tracing.WithEnabled(false),
				}
			},
			wantReason: reasonDisabled, wantDormant: true,
		},
		{
			name: "enabled explicitly despite no-op providers",
			build: func(*tracetest.InMemoryExporter) []tracing.Option {
				return []tracing.Option{
					tracing.WithTracerProvider(tracenoop.NewTracerProvider()),
					tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
					tracing.WithEnabled(true),
				}
			},
		},
		{
			name: "enabled explicitly with real providers",
			build: func(exp *tracetest.InMemoryExporter) []tracing.Option {
				tp, mp := providers(exp)

				return []tracing.Option{
					tracing.WithTracerProvider(tp),
					tracing.WithMeterProvider(mp),
					tracing.WithEnabled(true),
				}
			},
			wantSpans: 1,
		},
	}
}

const (
	formHuma      = "huma"
	formHandler   = "handler"
	panicMsg      = "boom"
	wantPanicBoom = "panic: boom"
)

var errDomain = errors.New("domain failure")

// panicEvents returns the attributes of the exception events recorded by this package.
func panicEvents(s tracetest.SpanStub) []map[string]string {
	var out []map[string]string
	for _, ev := range s.Events {
		attrs := map[string]string{}
		for _, kv := range ev.Attributes {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		if ev.Name == "exception" && attrs["exception.type"] == "*tracing.PanicError" {
			out = append(out, attrs)
		}
	}

	return out
}

// runRecoveryOutsideTracing puts recovery outside tracing: tracing alone records the panic on the span, with status
// code 500 only when the response had not started, while recovery answers the client.
func runRecoveryOutsideTracing(t *testing.T) {
	t.Helper()

	tests := []struct {
		name       string
		wantStatus int
		late       bool
		want500    bool
	}{
		{name: "before the response", wantStatus: http.StatusInternalServerError, want500: true},
		{name: "after the response started", late: true, wantStatus: http.StatusAccepted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("t", "1"))
			api.UseMiddleware(
				recovery.New(api, recovery.WithLogger(slog.New(slog.DiscardHandler))),
				tracing.New(tracing.WithTracerProvider(tp), tracing.WithPropagators(propagation.TraceContext{})),
			)
			huma.Register(api, huma.Operation{OperationID: "p", Method: http.MethodGet, Path: "/p"},
				func(context.Context, *struct{}) (*huma.StreamResponse, error) {
					return &huma.StreamResponse{Body: func(ctx huma.Context) {
						if tt.late {
							ctx.SetStatus(http.StatusAccepted)
							_, _ = ctx.BodyWriter().Write([]byte("partial"))
						}
						panic(strings.Repeat("y", 3000))
					}}, nil
				})
			rec := httptest.NewRecorder()
			serve := func() {
				mux.ServeHTTP(
					rec,
					httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/p", http.NoBody),
				)
			}
			if tt.late {
				assert.PanicsWithValue(t, http.ErrAbortHandler, serve, "recovery aborts a response that started")
			} else {
				assert.NotPanics(t, serve)
			}
			assert.Equal(t, tt.wantStatus, rec.Code)

			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, codes.Error, spans[0].Status.Code)
			recorded := panicEvents(spans[0])
			require.Len(t, recorded, 1)
			assert.Equal(
				t,
				"panic: "+strings.Repeat("y", 1024),
				recorded[0]["exception.message"],
				"the text is bounded",
			)
			code, ok := attr(spans[0].Attributes, "http.response.status_code")
			require.True(t, ok)
			assert.EqualValues(t, tt.wantStatus, code.AsInt64(), "the status of the client, never a 500 it did not get")
			assert.Equal(t, tt.want500, code.AsInt64() == http.StatusInternalServerError)
		})
	}
}

// runHandlerBareRequest serves a request that has no URL and no method: the span is the one of a GET without a path.
func runHandlerBareRequest(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	h := tracing.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		tracing.WithTracerProvider(tp), tracing.WithoutMetrics())
	h.ServeHTTP(httptest.NewRecorder(), (&http.Request{}).WithContext(context.Background()))

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	method, found := attr(spans[0].Attributes, "http.request.method")
	require.True(t, found)
	assert.Equal(t, "_OTHER", method.AsString())
	_, found = attr(spans[0].Attributes, "url.path")
	assert.False(t, found)
}

// runHandlerTracerOfTheParent starts the span with the provider of the span already in the request when no provider
// was given.
func runHandlerTracerOfTheParent(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	ctx, parent := tp.Tracer("test").Start(context.Background(), "parent")
	h := tracing.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), tracing.WithoutMetrics())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/x", http.NoBody))
	parent.End()

	spans := exp.GetSpans()
	require.Len(t, spans, 2)
	assert.Equal(t, "GET", spans[0].Name)
	assert.Equal(t, "parent", spans[1].Name)
}

// runHandlerServerPortOnTheMetric gives the port of the configured server name to the duration metric.
func runHandlerServerPortOnTheMetric(t *testing.T) {
	t.Helper()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	h := tracing.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		tracing.WithTracerProvider(tracenoop.NewTracerProvider()),
		tracing.WithMeterProvider(mp),
		tracing.WithServerName("svc.example:8443"))
	h.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody),
	)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	hist, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	port, found := hist.DataPoints[0].Attributes.Value("server.port")
	require.True(t, found)
	assert.Equal(t, int64(8443), port.AsInt64())
}

// refusingMeterProvider is a meter provider whose meters refuse to make the duration histogram.
type refusingMeterProvider struct{ metricnoop.MeterProvider }

func (refusingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return refusingMeter{}
}

type refusingMeter struct{ metricnoop.Meter }

func (refusingMeter) Float64Histogram(string, ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return nil, errRefused
}

var errRefused = errors.New("instrument refused")

// runHandlerInstrumentRefused keeps serving, and tracing, when the meter provider refuses the duration instrument.
func runHandlerInstrumentRefused(t *testing.T) {
	t.Helper()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	h := tracing.Handler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		tracing.WithTracerProvider(tp),
		tracing.WithMeterProvider(refusingMeterProvider{}),
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody))

	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Len(t, exp.GetSpans(), 1)
}
