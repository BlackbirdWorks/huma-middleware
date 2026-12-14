package recovery_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

// panicRecord serves the panicking route behind the middleware and returns the one record it logged.
func panicRecord(t *testing.T, opts ...recovery.Option) (int, map[string]any) {
	t.Helper()

	h, api := humatest.New(t)
	logger, buf := newLogger()
	api.UseMiddleware(recovery.New(api, append([]recovery.Option{recovery.WithLogger(logger)}, opts...)...))
	registerRoutes(api)
	rec, p := get(h, pathBoom)
	require.Nil(t, p)
	records := buf.records(t)
	require.Len(t, records, 1)

	return rec.Code, records[0]
}

// TestWithLogger covers the logger that gets the recovered panics.
func TestWithLogger(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "given logger", run: func(t *testing.T) {
			t.Helper()
			code, r := panicRecord(t)
			assert.Equal(t, http.StatusInternalServerError, code)
			assert.Equal(t, msgPanic, r["msg"])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// TestWithStack covers the stack in the log record.
func TestWithStack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		opts      []recovery.Option
		wantStack bool
	}{
		{name: "no stack", opts: []recovery.Option{recovery.WithStack(false)}},
		{name: "default stack", wantStack: true},
		{name: "stack on", opts: []recovery.Option{recovery.WithStack(true)}, wantStack: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, r := panicRecord(t, tt.opts...)
			assert.Equal(t, tt.wantStack, r["stack"] != nil)
			assert.Equal(t, "domain failure", r["panic"])
		})
	}
}

// TestWithStackSize covers the size of the stack buffer.
func TestWithStackSize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		size    int
		wantLen int
	}{
		{name: "stack size", size: 64, wantLen: 64},
		{name: "at least one", size: -5, wantLen: 1},
		{name: "zero is one", size: 0, wantLen: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, r := panicRecord(t, recovery.WithStackSize(tt.size))
			assert.Len(t, r["stack"], tt.wantLen)
		})
	}
}

// TestWithHandler covers the handler that writes the response of a recovered panic.
func TestWithHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		status     int
		wantStatus int
	}{
		{name: "teapot", status: http.StatusTeapot, wantStatus: http.StatusTeapot},
		{name: "bad gateway", status: http.StatusBadGateway, wantStatus: http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, _ := panicRecord(t, recovery.WithHandler(func(ctx huma.Context, recovered any) {
				assert.Equal(t, errDomain, recovered)
				ctx.SetStatus(tt.status)
			}))
			assert.Equal(t, tt.wantStatus, code)
		})
	}
}

// TestWithSkip covers the requests whose panics pass through.
func TestWithSkip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       string
		skip       bool
		wantPanic  bool
		wantStatus int
	}{
		{name: "skipped requests keep their panic", path: pathBoom, skip: true, wantPanic: true},
		{name: "skipped requests without a panic", path: pathOK, skip: true, wantStatus: http.StatusNoContent},
		{name: "other requests are recovered", path: pathBoom, wantStatus: http.StatusInternalServerError},
		{name: "requests without a panic", path: pathOK, wantStatus: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, api := humatest.New(t)
			logger, buf := newLogger()
			api.UseMiddleware(recovery.New(api, recovery.WithLogger(logger),
				recovery.WithSkip(func(huma.Context) bool { return tt.skip })))
			registerRoutes(api)
			rec, p := get(h, tt.path)
			assert.Equal(t, tt.wantPanic, p != nil)
			if !tt.wantPanic {
				assert.Equal(t, tt.wantStatus, rec.Code)
			}
			assert.Equal(t, tt.wantStatus == http.StatusInternalServerError, len(buf.records(t)) == 1)
		})
	}
}

// requestPanic serves a request that panics through Handler with the options given.
func requestPanic(t *testing.T, opts ...recovery.Option) (int, any) {
	t.Helper()

	logger, _ := newLogger()
	h := recovery.Handler(append([]recovery.Option{recovery.WithLogger(logger)}, opts...)...)(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(valBoom) }))
	rec, p := get(h, pathBoom)

	return rec.Code, p
}

// TestWithRequestHandler covers the handler that writes the response in the net/http form.
func TestWithRequestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		status     int
		wantStatus int
	}{
		{name: "teapot", status: http.StatusTeapot, wantStatus: http.StatusTeapot},
		{name: "bad gateway", status: http.StatusBadGateway, wantStatus: http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, p := requestPanic(
				t,
				recovery.WithRequestHandler(func(w http.ResponseWriter, _ *http.Request, recovered any) {
					assert.Equal(t, valBoom, recovered)
					w.WriteHeader(tt.status)
				}),
			)
			assert.Nil(t, p)
			assert.Equal(t, tt.wantStatus, code)
		})
	}
}

// TestWithRequestSkip covers the requests whose panics pass through in the net/http form.
func TestWithRequestSkip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		skip       bool
		wantPanic  bool
		wantStatus int
	}{
		{name: "skipped", skip: true, wantPanic: true},
		{name: "not skipped", wantStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, p := requestPanic(t, recovery.WithRequestSkip(func(*http.Request) bool { return tt.skip }))
			assert.Equal(t, tt.wantPanic, p != nil)
			if !tt.wantPanic {
				assert.Equal(t, tt.wantStatus, code)
			}
		})
	}
}

const (
	valBoom     = "boom"
	valAbcde    = "abcde"
	formHandler = "handler"
	attrStatus  = "http.response.status_code"
	// panicErrType is the type of the error that recovery records for a panic.
	panicErrType = "*recovery.PanicError"
)

// hookCall is one call of the hook, with what was visible when it was made.
type hookCall struct {
	recovered  any
	statusAttr any
	// ctxErr is the error of the context the hook got; reqValue the request value it still carried.
	ctxErr      error
	reqValue    any
	logRecords  int
	recorderSet int
	started     bool
	spanValid   bool
}

// reqKey is the key of the request value that the hook must still see.
type reqKey struct{}

// scenario is a request served behind tracing and recovery in one form of the middleware.
type scenario struct {
	value any
	hook  func(context.Context, any, bool)
	opts  []recovery.Option
	late  bool
	// gone cancels the request context (the client went away) before the handler panics.
	gone bool
}

// outcome is what a scenario produced.
type outcome struct {
	rec     *httptest.ResponseRecorder
	span    tracetest.SpanStub
	panics  any
	records []map[string]any
	calls   []hookCall
	spans   int
}

// statusAttrOf returns the status code attribute of a span that is still recording, or nil.
func statusAttrOf(ctx context.Context) any {
	ro, ok := trace.SpanFromContext(ctx).(sdktrace.ReadOnlySpan)
	if !ok {
		return nil
	}
	for _, kv := range ro.Attributes() {
		if string(kv.Key) == attrStatus {
			return kv.Value.AsInt64()
		}
	}

	return nil
}

// fire is the body of the panicking handler: it starts the response when the scenario is late (start), cancels the
// request context when the client is gone, then panics.
func (sc scenario) fire(cancel context.CancelFunc, start func()) {
	if sc.late {
		start()
	}
	if sc.gone {
		cancel()
	}
	panic(sc.value)
}

// run serves the scenario in the form given: a huma adapter or the net/http form.
func (sc scenario) run(t *testing.T, form string) outcome {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	logger, buf := newLogger()
	var out outcome
	var rec *httptest.ResponseRecorder
	reqCtx, cancel := context.WithCancel(context.WithValue(context.Background(), reqKey{}, "req"))
	t.Cleanup(cancel)
	opts := append(
		[]recovery.Option{
			recovery.WithLogger(logger),
			recovery.WithOnPanic(func(ctx context.Context, v any, started bool) {
				out.calls = append(out.calls, hookCall{
					recovered: v, started: started, statusAttr: statusAttrOf(ctx),
					spanValid:  trace.SpanFromContext(ctx).SpanContext().IsValid(),
					logRecords: len(buf.records(t)), recorderSet: rec.Code,
					ctxErr: ctx.Err(), reqValue: ctx.Value(reqKey{}),
				})
				if sc.hook != nil {
					sc.hook(ctx, v, started)
				}
			}),
		},
		sc.opts...)
	tracingOpts := []tracing.Option{tracing.WithTracerProvider(tp), tracing.WithPropagators(propagation.TraceContext{})}
	var h http.Handler
	if form == formHandler {
		h = tracing.Handler(recovery.Handler(opts...)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			sc.fire(cancel, func() {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(bodyPartial))
			})
		})), tracingOpts...)
	} else {
		var api huma.API
		h, api = builders()[form](t)
		api.UseMiddleware(tracing.New(tracingOpts...), recovery.New(api, opts...))
		huma.Register(api, huma.Operation{OperationID: "p", Method: http.MethodGet, Path: "/p"},
			func(context.Context, *empty) (*huma.StreamResponse, error) {
				return &huma.StreamResponse{Body: func(ctx huma.Context) {
					sc.fire(cancel, func() {
						ctx.SetStatus(http.StatusAccepted)
						_, _ = ctx.BodyWriter().Write([]byte(bodyPartial))
					})
				}}, nil
			})
	}
	rec = httptest.NewRecorder()
	func() {
		defer func() { out.panics = recover() }()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/p", http.NoBody))
	}()
	out.rec = rec
	out.records = buf.records(t)
	spans := exp.GetSpans()
	out.spans = len(spans)
	if len(spans) > 0 {
		out.span = spans[0]
	}

	return out
}

// exceptionMessages returns the exception.message of the exception events of a span.
func exceptionMessages(s tracetest.SpanStub) []string {
	var msgs []string
	for _, ev := range s.Events {
		for _, kv := range ev.Attributes {
			if kv.Key == "exception.message" {
				msgs = append(msgs, kv.Value.AsString())
			}
		}
	}

	return msgs
}

// everyForm runs fn once per form, in parallel.
func everyForm(t *testing.T, fn func(t *testing.T, form string)) {
	t.Helper()
	forms := make([]string, 0, 1+len(builders()))
	forms = append(forms, formHandler)
	for name := range builders() {
		forms = append(forms, name)
	}
	for _, form := range forms {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			fn(t, form)
		})
	}
}

// TestWithOnPanic covers the hook called for every recovered panic.
func TestWithOnPanic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T, form string)
		name string
	}{
		{name: "before the response", run: func(t *testing.T, form string) {
			t.Helper()
			out := scenario{value: valBoom}.run(t, form)
			require.Nil(t, out.panics)
			assert.Equal(t, http.StatusInternalServerError, out.rec.Code)
			require.Len(t, out.calls, 1)
			c := out.calls[0]
			assert.Equal(t, valBoom, c.recovered)
			assert.False(t, c.started)
			assert.True(t, c.spanValid, "the hook gets the request context")
			assert.Equal(t, 1, c.logRecords, "the hook runs after the panic was logged")
			assert.Equal(
				t,
				http.StatusInternalServerError,
				c.recorderSet,
				"the hook runs after the response was written",
			)
			assert.Equal(t, int64(http.StatusInternalServerError), c.statusAttr)
			require.Len(t, out.records, 1)
			assert.Equal(t, valBoom, out.records[0]["panic"])
			assert.Equal(t, codes.Error, out.span.Status.Code)
		}},
		{name: "after the response started", run: func(t *testing.T, form string) {
			t.Helper()
			out := scenario{value: "late", late: true}.run(t, form)
			assert.Equal(t, http.ErrAbortHandler, out.panics, "the started response is aborted after the hook")
			assert.Equal(t, http.StatusAccepted, out.rec.Code, "the client keeps the status that was sent")
			assert.Equal(t, bodyPartial, out.rec.Body.String())
			require.Len(t, out.calls, 1)
			c := out.calls[0]
			assert.Equal(t, "late", c.recovered)
			assert.True(t, c.started)
			assert.Nil(t, c.statusAttr, "no status code 500 on the span for a response that was started")
			assert.Equal(t, 1, c.logRecords)
			assert.Equal(t, http.StatusAccepted, c.recorderSet)
			require.Len(t, out.records, 1)
			assert.Equal(t, codes.Error, out.span.Status.Code, "the span is still an error")
			if form == formHandler {
				// the SDK adds the event of the abort that crosses the span when it ends (stock SDK behaviour of otelhttp)
				assert.Equal(t, []string{panicErrType, "*errors.errorString"}, exceptionTypes(out.span))

				return
			}

			// the abort is not an error of its own: the one event is the panic, and the span has the status that was sent
			assert.Equal(t, []string{panicErrType}, exceptionTypes(out.span))
			assert.Contains(t, out.span.Attributes, attribute.Int(attrStatus, http.StatusAccepted))
		}},
		{name: "client gone", run: runHookContextOfAGoneClient},
		{name: "client gone after the response started", run: runHookContextAfterAStartedResponse},
		{name: "handler function panics", run: runHookAfterAPanickingHandler},
		{name: "two panics two calls", run: func(t *testing.T, form string) {
			t.Helper()
			first := scenario{value: "one"}.run(t, form)
			second := scenario{value: errDomain, late: true}.run(t, form)
			require.Len(t, first.calls, 1)
			require.Len(t, second.calls, 1)
			assert.Equal(t, errDomain, second.calls[0].recovered)
		}},
		{name: "abort is not reported", run: func(t *testing.T, form string) {
			t.Helper()
			out := scenario{value: http.ErrAbortHandler}.run(t, form)
			assert.Equal(t, http.ErrAbortHandler, out.panics, "the abort is raised again")
			assert.Empty(t, out.calls)
			assert.Empty(t, out.records)
		}},
		{name: "panic in the hook", run: func(t *testing.T, form string) {
			t.Helper()
			out := scenario{value: valBoom, hook: func(context.Context, any, bool) { panic("hook broke") }}.run(t, form)
			require.Nil(t, out.panics, "a panic in the hook does not leave the middleware")
			assert.Equal(t, http.StatusInternalServerError, out.rec.Code)
			require.Len(t, out.records, 2)
			assert.Equal(t, msgPanic, out.records[0]["msg"])
			assert.Equal(t, "panic hook panicked", out.records[1]["msg"])
			assert.Equal(t, "hook broke", out.records[1]["panic"])
		}},
		{name: "nil hook", run: func(t *testing.T, form string) {
			t.Helper()
			out := scenario{value: valBoom, opts: []recovery.Option{recovery.WithOnPanic(nil)}}.run(t, form)
			require.Nil(t, out.panics)
			assert.Equal(t, http.StatusInternalServerError, out.rec.Code)
			assert.Empty(t, out.calls)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			everyForm(t, tt.run)
		})
	}
}

// runHookContextOfAGoneClient checks that the hook context outlives a cancelled request and keeps its values.
func runHookContextOfAGoneClient(t *testing.T, form string) {
	t.Helper()
	out := scenario{value: valBoom, gone: true}.run(t, form)
	require.Nil(t, out.panics)
	require.Len(t, out.calls, 1)
	c := out.calls[0]
	require.NoError(t, c.ctxErr, "the hook context is not cancelled with the request")
	assert.Equal(t, "req", c.reqValue, "the hook context keeps the request values")
	assert.True(t, c.spanValid)
}

// runHookContextAfterAStartedResponse is runHookContextOfAGoneClient for a response that had started.
func runHookContextAfterAStartedResponse(t *testing.T, form string) {
	t.Helper()
	out := scenario{value: valBoom, gone: true, late: true}.run(t, form)
	require.Len(t, out.calls, 1)
	require.NoError(t, out.calls[0].ctxErr)
	assert.Equal(t, "req", out.calls[0].reqValue)
}

// runHookAfterAPanickingHandler checks that the hook runs once when a WithHandler function panics, and that the
// panic goes on.
func runHookAfterAPanickingHandler(t *testing.T, form string) {
	t.Helper()
	out := scenario{value: valBoom, opts: []recovery.Option{
		recovery.WithHandler(func(huma.Context, any) { panic("handler broke") }),
		recovery.WithRequestHandler(func(http.ResponseWriter, *http.Request, any) { panic("handler broke") }),
	}}.run(t, form)
	assert.Equal(t, "handler broke", out.panics, "the panic of the handler function goes on")
	require.Len(t, out.calls, 1, "the hook still runs, once, after the log record and the span")
	assert.Equal(t, valBoom, out.calls[0].recovered)
	assert.Equal(t, 1, out.calls[0].logRecords)
}

// TestWithMaxValueRunes covers the bound of the panic value in the log record and on the span.
func TestWithMaxValueRunes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// value is what the handler panics with, want the text expected in the log record.
		value any
		want  string
		opts  []recovery.Option
	}{
		{name: "default bound", value: strings.Repeat("a", 2000), want: strings.Repeat("a", 1024)},
		{name: "short value", value: "short", want: "short"},
		{
			name:  "custom bound",
			value: "abcdefgh",
			want:  valAbcde,
			opts:  []recovery.Option{recovery.WithMaxValueRunes(5)},
		},
		{
			name:  "exactly the bound",
			value: valAbcde,
			want:  valAbcde,
			opts:  []recovery.Option{recovery.WithMaxValueRunes(5)},
		},
		{
			name: "two byte runes", value: "héllo wörld", want: "hé",
			opts: []recovery.Option{recovery.WithMaxValueRunes(2)},
		},
		{
			name: "three byte runes", value: strings.Repeat("日本語", 3), want: "日本語日",
			opts: []recovery.Option{recovery.WithMaxValueRunes(4)},
		},
		{
			name: "few runes many bytes", value: "日本", want: "日本",
			opts: []recovery.Option{recovery.WithMaxValueRunes(2)},
		},
		{
			name: "zero means the default", value: strings.Repeat("b", 1500), want: strings.Repeat("b", 1024),
			opts: []recovery.Option{recovery.WithMaxValueRunes(0)},
		},
		{
			name: "negative means the default", value: strings.Repeat("c", 1500), want: strings.Repeat("c", 1024),
			opts: []recovery.Option{recovery.WithMaxValueRunes(-3)},
		},
		{
			name: "later option wins", value: "abcdef", want: "abc",
			opts: []recovery.Option{recovery.WithMaxValueRunes(5), recovery.WithMaxValueRunes(3)},
		},
		{name: "error value", value: errDomain, want: "domain failure"},
		{name: "big string", value: strings.Repeat("x", 10<<20), want: strings.Repeat("x", 1024)},
		{
			name: "big bytes", value: bytes.Repeat([]byte{7}, 10<<20),
			want: ("[" + strings.Repeat("7 ", 600))[:1024],
		},
		{name: "small bytes", value: []byte{104, 105}, want: "[104 105]"},
		{name: "no bytes", value: []byte(nil), want: "[]"},
		{
			name: "bytes at the bound", value: []byte{1, 2, 3}, want: "[1 ",
			opts: []recovery.Option{recovery.WithMaxValueRunes(3)},
		},
		{
			name: "bytes over the bound", value: []byte{1, 2, 3, 4, 5, 6}, want: "[1 2 ",
			opts: []recovery.Option{recovery.WithMaxValueRunes(5)},
		},
		{
			name: "bytes cut as a whole", value: []byte{10, 20, 30, 40}, want: "[10 2",
			opts: []recovery.Option{recovery.WithMaxValueRunes(5)},
		},
		{name: "stringer", value: stringer("named"), want: "named: stringer"},
		{
			name: "stringer cut", value: stringer("named"), want: "named",
			opts: []recovery.Option{recovery.WithMaxValueRunes(5)},
		},
		{name: "struct", value: struct{ A, B int }{1, 2}, want: "{1 2}"},
		{
			name: "multi byte error cut", value: errJapanese, want: "日本語",
			opts: []recovery.Option{recovery.WithMaxValueRunes(3)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			everyForm(t, func(t *testing.T, form string) {
				t.Helper()
				out := scenario{value: tt.value, opts: tt.opts}.run(t, form)
				require.Nil(t, out.panics)
				require.Len(t, out.records, 1)
				assert.Equal(t, tt.want, out.records[0]["panic"])
				got, _ := out.records[0]["panic"].(string)
				assert.True(t, utf8.ValidString(got))
				assert.Equal(
					t,
					[]string{"panic: " + tt.want},
					exceptionMessages(out.span),
					"the span carries the same text",
				)
				require.Len(t, out.calls, 1)
				assert.Equal(t, tt.value, out.calls[0].recovered, "the hook gets the value as it was")
			})
		})
	}
}

var errJapanese = errors.New("日本語日本語")

// stringer is a value with a String method.
type stringer string

func (s stringer) String() string { return string(s) + ": stringer" }
