package recovery_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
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
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/writers"
)

const (
	pathBoom    = "/boom"
	pathLate    = "/late"
	pathAbort   = "/abort"
	pathOK      = "/ok"
	msgPanic    = "panic recovered"
	problemCT   = "application/problem+json"
	plainCT     = "text/plain; charset=utf-8"
	teapotBody  = "short and stout"
	bodyPartial = "partial"
)

var errDomain = errors.New("domain failure")

type empty struct{}

// syncBuffer is a log sink safe for the request goroutine and the test.
type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) records(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		out = append(out, m)
	}

	return out
}

func newLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}

	return slog.New(slog.NewJSONHandler(buf, nil)), buf
}

type builder func(t *testing.T) (http.Handler, huma.API)

func builders() map[string]builder {
	return map[string]builder{
		"humatest": func(t *testing.T) (http.Handler, huma.API) {
			t.Helper()
			h, api := humatest.New(t)

			return h, api
		},
		"humago": func(*testing.T) (http.Handler, huma.API) {
			mux := http.NewServeMux()

			return mux, humago.New(mux, huma.DefaultConfig("t", "1"))
		},
		"humachi": func(*testing.T) (http.Handler, huma.API) {
			r := chi.NewRouter()

			return r, humachi.New(r, huma.DefaultConfig("t", "1"))
		},
	}
}

func registerRoutes(api huma.API) {
	huma.Get(api, pathOK, func(context.Context, *empty) (*empty, error) { return &empty{}, nil })
	huma.Get(api, pathBoom, func(context.Context, *empty) (*empty, error) { panic(errDomain) })
	huma.Get(api, pathAbort, func(context.Context, *empty) (*empty, error) { panic(http.ErrAbortHandler) })
	huma.Register(api, huma.Operation{OperationID: "late", Method: http.MethodGet, Path: pathLate},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "text/plain")
				ctx.SetStatus(http.StatusAccepted)
				_, _ = ctx.BodyWriter().Write([]byte(bodyPartial))
				panic("after the response started")
			}}, nil
		})
}

func get(h http.Handler, path string) (*httptest.ResponseRecorder, any) {
	rec := httptest.NewRecorder()
	var panicValue any
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody)
	func() {
		defer func() { panicValue = recover() }()
		h.ServeHTTP(rec, req)
	}()

	return rec, panicValue
}

// exceptionTypes returns the exception.type of the exception events of a span.
func exceptionTypes(s tracetest.SpanStub) []string {
	var types []string
	for _, ev := range s.Events {
		for _, kv := range ev.Attributes {
			if kv.Key == "exception.type" {
				types = append(types, kv.Value.String())
			}
		}
	}

	return types
}

func hasStatusMetric(t *testing.T, reader sdkmetric.Reader, status int64) bool {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				continue
			}
			for _, dp := range hist.DataPoints {
				if v, found := dp.Attributes.Value("http.response.status_code"); found && v.AsInt64() == status {
					return true
				}
			}
		}
	}

	return false
}

// statusRecorder keeps the last status written, informational ones included.
type statusRecorder struct {
	*httptest.ResponseRecorder

	last int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.last = code
	s.ResponseRecorder.WriteHeader(code)
}

// statusHijacker is a hijackable writer that keeps the last status written to it, so that a status written after a
// hijack is seen.
type statusHijacker struct {
	*writers.Hijacker

	last int
}

func (s *statusHijacker) WriteHeader(code int) {
	s.last = code
	s.Hijacker.WriteHeader(code)
}

func get2(h http.Handler, w http.ResponseWriter) (http.ResponseWriter, any) {
	var panicValue any
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	func() {
		defer func() { panicValue = recover() }()
		h.ServeHTTP(w, req)
	}()

	return w, panicValue
}

// TestNew covers the middleware: recovered responses, options, skips, tracing, streams and the guards.
func TestNew(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "recovered responses", run: runRecoveredResponses},
		{name: "recovered headers", run: runRecoveredHeaders},
		{name: "entry headers exact", run: runEntryHeadersExact},
		{name: "entry headers single valued", run: runEntryHeadersSingleValued},
		{name: "unreachable wrapped contexts", run: runOddContextChains},
		{name: "headers of concurrent requests", run: runHeadersOfConcurrentRequests},
		{name: "framing of the recovered answer", run: runRecoveredFraming},
		{name: "compressed recovered answers", run: runCompressedRecoveredAnswers},
		{name: "failed write then panic", run: runFailedWriteThenPanic},
		{name: "abort handler", run: runAbortHandlerIsRaisedAgain},
		{name: "request logger", run: runRequestLogger},
		{name: "tracing", run: runWithTracing},
		{name: "started streams", run: runStartedStreamsAreLeftAlone},
		{name: "early hints", run: runEarlyHintsDoNotStartTheResponse},
		{name: "adapter unwrap", run: runAdapterUnwrapSeesThroughTheGuard},
		{name: "stream body hook", run: runStreamBodyHook},
		{name: "unshared guards", run: runGuardsAreNeverShared},
		{name: "refused status", run: runRefusedStatusIsAnswered},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// answer is what a client got: the problem that huma writes for a recovered panic.
type answer struct {
	Detail string `json:"detail"`
	Proto  string `json:"-"`
	Status int    `json:"-"`
}

// readAnswer reads a whole response and closes it.
func readAnswer(t *testing.T, res *http.Response) answer {
	t.Helper()

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	a := answer{Proto: res.Proto, Status: res.StatusCode}
	require.NoError(t, json.Unmarshal(body, &a))

	return a
}

// runRefusedStatusIsAnswered checks that a status the server refuses (net/http panics for 99 and 1000) is answered with
// one 500 and that the connection stays usable: nothing was sent, so the answer is well formed and the next request on
// the same connection (HTTP/1.1) or the same client (HTTP/2) gets its own.
func runRefusedStatusIsAnswered(t *testing.T) {
	t.Helper()

	tests := []struct {
		name   string
		status int
		http2  bool
	}{
		{name: "1000 over HTTP/1.1", status: 1000},
		{name: "99 over HTTP/1.1", status: 99},
		{name: "1000 over HTTP/2", status: 1000, http2: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("t", "1"))
			api.UseMiddleware(
				recovery.New(api, recovery.WithLogger(slog.New(slog.DiscardHandler))),
				func(c huma.Context, _ func(huma.Context)) { c.SetStatus(tt.status) },
			)
			huma.Get(api, "/x", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
			srv := httpserver.StartWith(t, mux, httpserver.Options{HTTP2: tt.http2})

			want := answer{
				Status: http.StatusInternalServerError,
				Detail: http.StatusText(http.StatusInternalServerError),
			}
			var got []answer
			if tt.http2 {
				want.Proto = "HTTP/2.0"
				for range 2 {
					req, err := http.NewRequestWithContext(
						context.Background(),
						http.MethodGet,
						srv.URL+"/x",
						http.NoBody,
					)
					require.NoError(t, err)
					res, err := srv.Client().Do(req)
					require.NoError(t, err)
					got = append(got, readAnswer(t, res))
				}
			} else {
				want.Proto = "HTTP/1.1"
				rd := httpserver.Raw(t, srv, strings.Repeat("GET /x HTTP/1.1\r\nHost: a\r\n\r\n", 2))
				for range 2 {
					res, err := http.ReadResponse(rd, nil)
					require.NoError(t, err)
					got = append(got, readAnswer(t, res))
				}
			}
			assert.Equal(t, []answer{want, want}, got)
		})
	}
}

func runRecoveredResponses(t *testing.T) {
	t.Helper()

	tests := []struct {
		opts       func(logger *slog.Logger) []recovery.Option
		name       string
		path       string
		wantType   string
		wantInBody string
		wantStatus int
		nilAPI     bool
		wantAbort  bool
	}{
		{
			name: "default huma error body", path: pathBoom, wantStatus: 500, wantType: problemCT,
			wantInBody: "Internal Server Error",
		},
		{
			name: "plain text without an api", path: pathBoom, nilAPI: true, wantStatus: 500, wantType: plainCT,
			wantInBody: "Internal Server Error",
		},
		{
			name:       "custom handler",
			path:       pathBoom,
			wantStatus: http.StatusTeapot,
			wantType:   "text/teapot",
			wantInBody: teapotBody,
			opts: func(*slog.Logger) []recovery.Option {
				return []recovery.Option{recovery.WithHandler(func(ctx huma.Context, recovered any) {
					ctx.SetHeader("Content-Type", "text/teapot")
					ctx.SetStatus(http.StatusTeapot)
					_, _ = ctx.BodyWriter().Write([]byte(teapotBody))
					assert.Equal(t, errDomain, recovered)
				})}
			},
		},
		{
			name: "response already started is aborted", path: pathLate, wantStatus: http.StatusAccepted,
			wantType: "text/plain", wantInBody: bodyPartial, wantAbort: true,
		},
	}
	for an, mk := range builders() {
		for _, tt := range tests {
			t.Run(an+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				h, api := mk(t)
				logger, buf := newLogger()
				opts := []recovery.Option{recovery.WithLogger(logger)}
				if tt.opts != nil {
					opts = append(opts, tt.opts(logger)...)
				}
				ra := api
				if tt.nilAPI {
					ra = nil
				}
				api.UseMiddleware(recovery.New(ra, opts...))
				registerRoutes(api)

				rec, p := get(h, tt.path)
				if tt.wantAbort {
					assert.Equal(
						t,
						http.ErrAbortHandler,
						p,
						"a started response is aborted, so that the client sees the cut",
					)
				} else {
					require.Nil(t, p, "the panic is recovered")
				}
				assert.Equal(t, tt.wantStatus, rec.Code)
				assert.Equal(t, tt.wantType, rec.Header().Get("Content-Type"))
				assert.Contains(t, rec.Body.String(), tt.wantInBody)
				if tt.wantStatus == http.StatusAccepted {
					assert.NotContains(t, rec.Body.String(), "Internal Server Error")
				}

				records := buf.records(t)
				require.Len(t, records, 1)
				assert.Equal(t, "ERROR", records[0]["level"])
				assert.Equal(t, msgPanic, records[0]["msg"])
				assert.NotEmpty(t, records[0]["panic"])
				assert.Contains(t, records[0]["stack"], "recovery_test.go")
			})
		}
	}
}

func runAbortHandlerIsRaisedAgain(t *testing.T) {
	t.Helper()

	for an, mk := range builders() {
		t.Run(an, func(t *testing.T) {
			t.Parallel()
			h, api := mk(t)
			logger, buf := newLogger()
			api.UseMiddleware(recovery.New(api, recovery.WithLogger(logger)))
			registerRoutes(api)
			_, p := get(h, pathAbort)
			assert.Equal(t, http.ErrAbortHandler, p)
			assert.Empty(t, buf.records(t), "an abort is not an error to log")
		})
	}
}

// runRequestLogger checks that without WithLogger the request logger of the logging middleware is used.
func runRequestLogger(t *testing.T) {
	t.Helper()

	h, api := humatest.New(t)
	logger, buf := newLogger()
	api.UseMiddleware(logging.New(logging.WithLogger(logger)), recovery.New(api))
	registerRoutes(api)
	rec, p := get(h, pathBoom)
	require.Nil(t, p)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	records := buf.records(t)
	require.Len(t, records, 1)
	assert.Equal(t, msgPanic, records[0]["msg"])
	assert.Equal(t, pathBoom, records[0]["route"], "the record carries the request attributes")
}

// runWithTracing checks what each order records.
func runWithTracing(t *testing.T) {
	t.Helper()

	tests := []struct {
		name             string
		recoveryInside   bool
		wantRecoveryType bool
		wantMetric500    bool
	}{
		{
			name:             "recovery inside tracing marks the span and the metrics see the 500",
			recoveryInside:   true,
			wantRecoveryType: true,
			wantMetric500:    true,
		},
		{name: "recovery outside tracing: tracing records and reports the 500 too", wantMetric500: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			trace := tracing.New(tracing.WithTracerProvider(tp), tracing.WithMeterProvider(mp),
				tracing.WithPropagators(propagation.TraceContext{}))
			h, api := humatest.New(t)
			logger, _ := newLogger()
			rec := recovery.New(api, recovery.WithLogger(logger))
			if tt.recoveryInside {
				api.UseMiddleware(trace, rec)
			} else {
				api.UseMiddleware(rec, trace)
			}
			registerRoutes(api)

			resp, p := get(h, pathBoom)
			require.Nil(t, p)
			assert.Equal(t, http.StatusInternalServerError, resp.Code)

			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, codes.Error, spans[0].Status.Code)
			types := exceptionTypes(spans[0])
			if tt.wantRecoveryType {
				assert.Equal(t, []string{panicErrType}, types)
			} else {
				assert.Contains(t, types, "*tracing.PanicError")
				assert.NotContains(t, types, panicErrType)
			}
			assert.Equal(t, tt.wantMetric500, hasStatusMetric(t, reader, 500))
		})
	}
}

// runStartedStreamsAreLeftAlone checks that a body written without a status, or a flush, counts as a started response.
func runStartedStreamsAreLeftAlone(t *testing.T) {
	t.Helper()

	tests := []struct {
		name     string
		path     string
		wantBody string
	}{
		{name: "a write without a status", path: "/nostatus", wantBody: bodyPartial},
		{name: "a flush", path: "/flushed"},
	}
	for an, mk := range builders() {
		for _, tt := range tests {
			t.Run(an+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				h, api := mk(t)
				logger, buf := newLogger()
				api.UseMiddleware(recovery.New(api, recovery.WithLogger(logger)))
				registerStreams(api)
				rec, p := get(h, tt.path)
				assert.Equal(t, http.ErrAbortHandler, p, "the stream is aborted")
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, tt.wantBody, rec.Body.String(), "no error body is appended to the stream")
				assert.Len(t, buf.records(t), 1, "the panic is still logged")
			})
		}
	}
}

func runEarlyHintsDoNotStartTheResponse(t *testing.T) {
	t.Helper()

	logger, _ := newLogger()
	rec := &statusRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, rec)
	var codes []int
	recovery.New(nil, recovery.WithLogger(logger))(hctx, func(c huma.Context) {
		c.SetStatus(http.StatusEarlyHints)
		codes = append(codes, rec.last)
		panic(valBoom)
	})
	assert.Equal(t, []int{http.StatusEarlyHints}, codes)
	assert.Equal(t, http.StatusInternalServerError, rec.last, "the 500 follows the early hints")
}

func runAdapterUnwrapSeesThroughTheGuard(t *testing.T) {
	t.Helper()

	tests := []struct {
		build  func() (http.Handler, huma.API)
		unwrap func(huma.Context) *http.Request
		name   string
	}{
		{
			name: "humago",
			build: func() (http.Handler, huma.API) {
				mux := http.NewServeMux()

				return mux, humago.New(mux, huma.DefaultConfig("t", "1"))
			},
			unwrap: func(c huma.Context) *http.Request {
				r, _ := humago.Unwrap(c)

				return r
			},
		},
		{
			name: "humachi",
			build: func() (http.Handler, huma.API) {
				r := chi.NewRouter()

				return r, humachi.New(r, huma.DefaultConfig("t", "1"))
			},
			unwrap: func(c huma.Context) *http.Request {
				r, _ := humachi.Unwrap(c)

				return r
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, api := tt.build()
			logger, _ := newLogger()
			var got *http.Request
			api.UseMiddleware(
				recovery.New(api, recovery.WithLogger(logger)),
				func(ctx huma.Context, next func(huma.Context)) {
					got = tt.unwrap(ctx)
					next(ctx)
				},
			)
			registerRoutes(api)
			rec, p := get(h, pathOK)
			require.Nil(t, p)
			assert.Equal(t, http.StatusNoContent, rec.Code)
			require.NotNil(t, got)
			assert.Equal(t, pathOK, got.URL.Path)
		})
	}
}

func runStreamBodyHook(t *testing.T) {
	t.Helper()

	deadline := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name      string
		streaming bool
	}{
		{name: "an adapter with a stream callback", streaming: true},
		{name: "an adapter without one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, _ := newLogger()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			rec := httptest.NewRecorder()
			sink := &deadlineSink{}
			hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, rec)
			if tt.streaming {
				hctx = streamerCtx{ctxBase: hctx, sink: sink}
			}
			var deadlineErr error
			recovery.New(nil, recovery.WithLogger(logger))(hctx, func(c huma.Context) {
				bs, ok := c.(interface{ StreamBody(func(io.Writer)) })
				require.True(t, ok, "the hook is forwarded")
				bs.StreamBody(func(w io.Writer) {
					_, _ = w.Write([]byte("data"))
					dl, isDL := w.(interface{ SetWriteDeadline(time.Time) error })
					require.True(t, isDL)
					deadlineErr = dl.SetWriteDeadline(deadline)
				})
			})
			if tt.streaming {
				assert.Equal(t, "data", sink.body.String())
				require.NoError(t, deadlineErr)
				assert.Equal(t, deadline, sink.deadline)
			} else {
				assert.Equal(t, "data", rec.Body.String(), "the stream goes to the body writer; no error body follows")
				require.ErrorIs(t, deadlineErr, http.ErrNotSupported)
			}
		})
	}
}

// runGuardsAreNeverShared runs, through one middleware and from many goroutines, requests that finish
// normally, that panic and that stream from a goroutine outliving the handler: a guard must never be used
// by two requests at once, nor by a stream after it was given back. Run it with -race.
func runGuardsAreNeverShared(t *testing.T) {
	t.Helper()

	logger, _ := newLogger()
	mw := recovery.New(nil, recovery.WithLogger(logger))
	scenarios := []struct {
		run  func(t *testing.T, i int)
		name string
	}{
		{name: "normal", run: func(t *testing.T, i int) {
			t.Helper()
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			mw(humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, rec), func(ctx huma.Context) {
				ctx.SetStatus(http.StatusOK)
				_, _ = io.WriteString(ctx.BodyWriter(), strconv.Itoa(i))
			})
			assert.Equal(t, strconv.Itoa(i), rec.Body.String())
		}},
		{name: "panic", run: func(t *testing.T, i int) {
			t.Helper()
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			mw(
				humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, rec),
				func(huma.Context) { panic(i) },
			)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
		}},
		{name: "stream outliving the handler", run: func(t *testing.T, i int) {
			t.Helper()
			rec := httptest.NewRecorder()
			var done sync.WaitGroup
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			base := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, rec)
			mw(&asyncStreamerCtx{ctxBase: base, sink: rec, done: &done}, func(ctx huma.Context) {
				ctx.SetStatus(http.StatusOK)
				bs, ok := ctx.(interface{ StreamBody(func(io.Writer)) })
				assert.True(t, ok, "the hook is forwarded")
				bs.StreamBody(func(w io.Writer) { _, _ = io.WriteString(w, strconv.Itoa(i)) })
			})
			// Other requests run, and are given back, while the stream is still being written.
			other := httptest.NewRecorder()
			mw(humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, other), func(ctx huma.Context) {
				ctx.SetStatus(http.StatusOK)
			})
			done.Wait()
			assert.Equal(t, strconv.Itoa(i), rec.Body.String())
		}},
	}
	for _, sc := range scenarios {
		for g := range 4 {
			t.Run(sc.name+"/"+strconv.Itoa(g), func(t *testing.T) {
				t.Parallel()
				for i := range 40 {
					sc.run(t, g*100+i)
				}
			})
		}
	}
}

// TestHandler covers the net/http form.
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "form", run: runHandlerForm},
		{name: "interim status and hijack", run: runHandlerInterimStatusAndHijack},
		{name: "abort on a real server", run: runHandlerAbortOnARealServer},
		{name: "hijack on a real server", run: runHandlerHijackOnARealServer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runHandlerForm(t *testing.T) {
	t.Helper()

	tests := []struct {
		next       http.HandlerFunc
		name       string
		wantBody   string
		opts       []recovery.Option
		wantStatus int
		wantPanic  bool
		wantAbort  bool
	}{
		{
			name: "default plain 500", next: func(http.ResponseWriter, *http.Request) { panic(valBoom) },
			wantStatus: 500, wantBody: "Internal Server Error\n",
		},
		{
			name: "response already started", wantAbort: true, wantStatus: http.StatusAccepted, wantBody: bodyPartial,
			next: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(bodyPartial))
				panic("late")
			},
		},
		{
			name: "started by a write only", wantAbort: true, wantStatus: http.StatusOK, wantBody: "x",
			next: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("x"))
				panic("late")
			},
		},
		{
			name: "started by a flush only", wantAbort: true, wantStatus: http.StatusOK,
			next: func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, http.NewResponseController(w).Flush())
				panic("late")
			},
		},
		{
			name:       "custom handler",
			wantStatus: http.StatusTeapot,
			wantBody:   teapotBody,
			opts: []recovery.Option{
				recovery.WithRequestHandler(func(w http.ResponseWriter, _ *http.Request, recovered any) {
					assert.Equal(t, valBoom, recovered)
					w.WriteHeader(http.StatusTeapot)
					_, _ = w.Write([]byte(teapotBody))
				}),
			},
			next: func(http.ResponseWriter, *http.Request) { panic(valBoom) },
		},
		{
			name: "skipped", wantPanic: true,
			opts: []recovery.Option{recovery.WithRequestSkip(func(*http.Request) bool { return true })},
			next: func(http.ResponseWriter, *http.Request) { panic(valBoom) },
		},
		{
			name: "abort is raised again", wantPanic: true,
			next: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		},
		{
			name: "skipped without a panic", wantStatus: http.StatusOK, wantBody: "fine",
			opts: []recovery.Option{recovery.WithRequestSkip(func(*http.Request) bool { return true })},
			next: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fine")) },
		},
		{
			name: "unwrap reaches the underlying writer", wantStatus: http.StatusOK,
			next: func(w http.ResponseWriter, _ *http.Request) {
				assert.ErrorIs(t, http.NewResponseController(w).SetReadDeadline(time.Time{}), http.ErrNotSupported)
			},
		},
		{
			name: "no panic", wantStatus: http.StatusOK, wantBody: "fine",
			next: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fine")) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := newLogger()
			h := recovery.Handler(append([]recovery.Option{recovery.WithLogger(logger)}, tt.opts...)...)(tt.next)
			rec, p := get(h, "/x")
			assert.Equal(t, tt.wantPanic || tt.wantAbort, p != nil)
			if tt.wantPanic {
				return
			}
			if tt.wantAbort {
				assert.Equal(t, http.ErrAbortHandler, p)
			} else {
				assert.Nil(t, p)
			}
			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantBody, rec.Body.String())
			if tt.name == "no panic" || strings.HasPrefix(tt.name, "skipped") || strings.HasPrefix(tt.name, "unwrap") {
				assert.Empty(t, buf.records(t))
			} else {
				assert.Len(t, buf.records(t), 1)
			}
		})
	}
}

func runHandlerInterimStatusAndHijack(t *testing.T) {
	t.Helper()

	tests := []struct {
		next       http.HandlerFunc
		name       string
		wantStatus int
		hijackable bool
		wantAbort  bool
	}{
		{
			name: "an early hint does not count as a started response", wantStatus: http.StatusInternalServerError,
			next: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				panic(valBoom)
			},
		},
		{
			name: "101 does", wantAbort: true, wantStatus: http.StatusSwitchingProtocols,
			next: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusSwitchingProtocols)
				panic(valBoom)
			},
		},
		{
			name:       "an unsupported hijack leaves the response unstarted and is not advertised",
			wantStatus: http.StatusInternalServerError,
			next: func(w http.ResponseWriter, _ *http.Request) {
				_, ok := w.(http.Hijacker)
				assert.False(t, ok, "the capability is not advertised when the writer lacks it")
				_, _, err := http.NewResponseController(w).Hijack()
				assert.ErrorIs(t, err, http.ErrNotSupported)
				panic(valBoom)
			},
		},
		{
			name:       "a hijack starts the response: no 500 is written over it",
			wantStatus: 0,
			hijackable: true,
			wantAbort:  true,
			next: func(w http.ResponseWriter, _ *http.Request) {
				h, ok := w.(http.Hijacker)
				if assert.True(t, ok, "a direct assertion works when the writer is a hijacker") {
					_, _, err := h.Hijack()
					assert.NoError(t, err)
				}
				panic(valBoom)
			},
		},
		{
			name: "a flush starts the response", wantStatus: 0, wantAbort: true,
			next: func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, http.NewResponseController(w).Flush())
				panic(valBoom)
			},
		},
		{
			name: "a plain flusher assertion works too", wantStatus: 0, wantAbort: true,
			next: func(w http.ResponseWriter, _ *http.Request) {
				if f, ok := w.(http.Flusher); assert.True(t, ok) {
					f.Flush()
				}
				panic(valBoom)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, _ := newLogger()
			h := recovery.Handler(recovery.WithLogger(logger))(tt.next)
			rec := &statusRecorder{ResponseRecorder: httptest.NewRecorder()}
			hj := &statusHijacker{Hijacker: &writers.Hijacker{ResponseRecorder: rec.ResponseRecorder}}
			var w http.ResponseWriter = rec
			last := func() int { return rec.last }
			if tt.hijackable {
				w = hj
				last = func() int { return hj.last }
			}
			_, p := get2(h, w)
			if tt.wantAbort {
				assert.Equal(t, http.ErrAbortHandler, p)
			} else {
				require.Nil(t, p)
			}
			assert.Equal(t, tt.wantStatus, last())
		})
	}
}

// TestPanicError_Error covers the message of a recovered panic.
func TestPanicError_Error(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "message", run: runPanicErrorMessage},
		{name: "raw value", run: runPanicErrorKeepsTheValue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runPanicErrorMessage(t *testing.T) {
	t.Helper()

	tests := []struct {
		value any
		want  string
	}{
		{value: valBoom, want: "panic: boom"},
		{value: errDomain, want: "panic: domain failure"},
		{value: 42, want: "panic: 42"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, (&recovery.PanicError{Value: tt.value}).Error())
		})
	}
}

// capturingSpan keeps the errors recorded on a span.
type capturingSpan struct {
	trace.Span

	errs *[]error
}

func (s capturingSpan) RecordError(err error, opts ...trace.EventOption) {
	*s.errs = append(*s.errs, err)
	s.Span.RecordError(err, opts...)
}

// runPanicErrorKeepsTheValue checks that Value is the original value, cut or not, and that the message is bounded.
func runPanicErrorKeepsTheValue(t *testing.T) {
	t.Helper()

	long := strings.Repeat("x", 10<<20)
	tests := []struct {
		value   any
		name    string
		wantLen int
	}{
		{name: "short string", value: valBoom, wantLen: len("panic: boom")},
		{name: "long string", value: long, wantLen: len("panic: ") + 1024},
		{name: "other type", value: 42, wantLen: len("panic: 42")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var errs []error
			tp := sdktrace.NewTracerProvider()
			inner := recovery.Handler(recovery.WithLogger(slog.New(slog.DiscardHandler)))(
				http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(tt.value) }))
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			ctx, span := tp.Tracer("t").Start(r.Context(), "s")
			defer span.End()
			ctx = trace.ContextWithSpan(ctx, capturingSpan{Span: span, errs: &errs})
			inner.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
			require.Len(t, errs, 1)
			var pe *recovery.PanicError
			require.ErrorAs(t, errs[0], &pe)
			assert.Equal(t, tt.value, pe.Value, "the original value, whatever its length")
			assert.Len(t, pe.Error(), tt.wantLen)
		})
	}
}

func registerStreams(api huma.API) {
	huma.Register(api, huma.Operation{OperationID: "nostatus", Method: http.MethodGet, Path: "/nostatus"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "text/plain")
				_, _ = ctx.BodyWriter().Write([]byte(bodyPartial))
				panic("after an implicit 200")
			}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "flushed", Method: http.MethodGet, Path: "/flushed"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				if f, ok := ctx.BodyWriter().(http.Flusher); ok {
					f.Flush()
				}
				panic("after a flush")
			}}, nil
		})
}

// deadlineSink is a stream writer with write deadlines, like the one of Fiber's callback.
type deadlineSink struct {
	deadline time.Time
	body     bytes.Buffer
}

func (d *deadlineSink) Write(p []byte) (int, error) { return d.body.Write(p) }

func (d *deadlineSink) SetWriteDeadline(t time.Time) error {
	d.deadline = t

	return nil
}

// ctxBase lets the test contexts embed a context.
type ctxBase huma.Context

// streamerCtx is the context of an adapter that streams through a callback.
type streamerCtx struct {
	ctxBase

	sink io.Writer
}

func (s streamerCtx) StreamBody(fn func(io.Writer)) { fn(s.sink) }

// asyncStreamerCtx runs the stream callback on another goroutine after the handler returned, as fasthttp does.
type asyncStreamerCtx struct {
	ctxBase

	sink io.Writer
	done *sync.WaitGroup
}

func (a *asyncStreamerCtx) StreamBody(fn func(io.Writer)) {
	a.done.Go(func() { fn(a.sink) })
}

// abortChain is the access log (emit) outside recovery around a handler that panics: after it flushed the start of a
// response, or before anything was written when early is true.
func abortChain(t *testing.T, viaHuma, early bool, logger *slog.Logger, emit accesslog.Option) http.Handler {
	t.Helper()

	if !viaHuma {
		return accesslog.Handler(emit)(recovery.Handler(recovery.WithLogger(logger))(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if early {
					panic(valBoom)
				}
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(bodyPartial))
				assert.NoError(t, http.NewResponseController(w).Flush())
				panic(valBoom)
			})))
	}
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(accesslog.New(emit), recovery.New(api, recovery.WithLogger(logger)))
	huma.Register(api, huma.Operation{OperationID: "x", Method: http.MethodGet, Path: "/x"},
		func(context.Context, *empty) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(ctx huma.Context) {
				ctx.SetHeader("Content-Type", "text/plain")
				ctx.SetStatus(http.StatusAccepted)
				_, _ = ctx.BodyWriter().Write([]byte(bodyPartial))
				if f, ok := ctx.BodyWriter().(http.Flusher); assert.True(t, ok) {
					f.Flush()
				}
				panic(valBoom)
			}}, nil
		})

	return mux
}

// runHandlerAbortOnARealServer checks, over a real connection, that a panic after the response started cuts the
// response the way net/http does for a panic: the client sees an error (an unexpected EOF on HTTP/1.1, a reset stream
// on HTTP/2) and not a body that looks complete, the panic is logged once, net/http logs nothing more, and the access
// log, outside recovery, still writes its one record with the status that was sent.
func runHandlerAbortOnARealServer(t *testing.T) {
	t.Helper()

	tests := []struct {
		name  string
		huma  bool
		http2 bool
		early bool
	}{
		{name: "http1 net/http form"},
		{name: "http1 huma form", huma: true},
		{name: "http2 net/http form", http2: true},
		{name: "http2 huma form", huma: true, http2: true},
		{name: "http1 before the response started", early: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := newLogger()
			records := make(chan accesslog.Record, 4)
			emit := accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) {
				records <- *r
			})
			var serverLog syncBuffer
			srv := httpserver.StartWith(t, abortChain(t, tt.huma, tt.early, logger, emit), httpserver.Options{
				ErrorHandler: slog.NewTextHandler(&serverLog, nil), HTTP2: tt.http2,
			})

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/x", http.NoBody)
			require.NoError(t, err)
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			if tt.early {
				assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "nothing was sent: the 500 is written")
				_, err = io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			} else {
				assert.Equal(t, http.StatusAccepted, resp.StatusCode)
				body, readErr := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.Error(t, readErr, "the client sees the cut, not a clean end")
				if !tt.http2 {
					require.ErrorIs(t, readErr, io.ErrUnexpectedEOF)
				}
				assert.Equal(t, bodyPartial, string(body))
			}
			rec := <-records
			srv.Close()

			wantStatus := http.StatusAccepted
			if tt.early {
				wantStatus = http.StatusInternalServerError
			}
			assert.Equal(t, wantStatus, rec.Status)
			assert.Empty(t, records, "one access record")
			assert.Len(t, buf.records(t), 1, "the panic is logged once")
			assert.Empty(t, serverLog.buf.String(), "net/http logs no second stack")
		})
	}
}

// upgradeReply is what a handler that took the connection over writes on it, by hand.
const upgradeReply = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\nhello"

// readDeadline bounds how long the client waits for the end of a hijacked connection.
const readDeadline = 10 * time.Second

// hijackResult is what the client read from a connection the handler took over, and what the server side recorded.
type hijackResult struct {
	read      string // everything the client read before the connection ended
	serverLog string // what net/http logged
	status    int    // the status of the access record
	panics    int    // the records of the recovery logger
	ended     bool   // the client saw the end of the connection, and not its read deadline
}

// takeOver hijacks the connection of w, writes the upgrade by hand and, when panics, panics. mark is told of the
// connection (the huma form).
func takeOver(w http.ResponseWriter, closeIt bool, panics any, mark func(net.Conn)) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(err)
	}
	if mark != nil {
		mark(conn)
	}
	if closeIt {
		defer func() { _ = conn.Close() }()
	}
	_, _ = rw.WriteString(upgradeReply)
	_ = rw.Flush()
	if panics != nil {
		panic(panics)
	}
}

// hijackRequest describes one request to a handler that takes the connection over.
type hijackRequest struct {
	panics   any  // what the handler panics with after it wrote the upgrade, nil for no panic
	compress bool // the huma chain has the compression middleware, and the client accepts gzip
	closeIt  bool // the handler closes the connection itself
	bare     bool // the handler also tells a context that does not carry the middleware
}

// bareContext is a huma context that wraps nothing: it has no Unwrap and does not carry the recovery guard.
type bareContext struct{ bareBase }

type bareBase huma.Context

// plainChain is the net/http form: the access log outside recovery.
func (q hijackRequest) plainChain(emit accesslog.Option, logger *slog.Logger) http.Handler {
	return accesslog.Handler(emit)(recovery.Handler(recovery.WithLogger(logger))(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { takeOver(w, q.closeIt, q.panics, nil) })))
}

// humaChain is the huma form: the handler takes the connection through the adapter's Unwrap and tells recovery.
func (q hijackRequest) humaChain(t *testing.T, emit accesslog.Option, logger *slog.Logger) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(accesslog.New(emit), recovery.New(api, recovery.WithLogger(logger)))
	if q.compress {
		cm, err := compression.New()
		require.NoError(t, err)
		api.UseMiddleware(cm)
	}
	api.UseMiddleware(func(ctx huma.Context, _ func(huma.Context)) {
		_, w := humago.Unwrap(ctx)
		takeOver(w, q.closeIt, q.panics, func(c net.Conn) {
			if q.bare {
				recovery.Hijacked(nil, c)
				recovery.Hijacked(bareContext{ctx}, c)
			}
			recovery.Hijacked(ctx, c)
		})
	})
	huma.Register(api, huma.Operation{OperationID: "x", Method: http.MethodGet, Path: "/x"},
		func(context.Context, *empty) (*empty, error) { return &empty{}, nil })

	return mux
}

// onARealServer sends one request to a real server and reads until the connection ends. The client's read deadline
// bounds the wait: a connection that nobody closes shows as ended false. The access log is the outer layer and emits
// when the request is over.
func (q hijackRequest) onARealServer(t *testing.T, plain bool) hijackResult {
	t.Helper()
	logger, buf := newLogger()
	records := make(chan accesslog.Record, 4)
	emit := accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) { records <- *r })
	var h http.Handler
	if plain {
		h = q.plainChain(emit, logger)
	} else {
		h = q.humaChain(t, emit, logger)
	}
	var serverLog syncBuffer
	srv := httpserver.StartWith(t, h, httpserver.Options{ErrorHandler: slog.NewTextHandler(&serverLog, nil)})

	client := httpserver.Dial(t, srv)
	req := "GET /x HTTP/1.1\r\nHost: x\r\n"
	if q.compress {
		req += "Accept-Encoding: gzip\r\n"
	}
	_, err := client.Write([]byte(req + "\r\n"))
	require.NoError(t, err)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(readDeadline)))
	read, readErr := io.ReadAll(client)
	rec := <-records

	return hijackResult{
		read: string(read), serverLog: serverLog.buf.String(), status: rec.Status, panics: len(buf.records(t)),
		ended: readErr == nil,
	}
}

// runHandlerHijackOnARealServer: in the net/http form a panic after a hijack writes no 500, is logged once, and the
// connection that nobody closed is closed by the middleware.
func runHandlerHijackOnARealServer(t *testing.T) {
	t.Helper()

	want := hijackResult{read: upgradeReply, panics: 1, ended: true}
	aborted := hijackResult{read: upgradeReply, ended: true} // an abort is not logged as a panic
	tests := []struct {
		req  hijackRequest
		name string
		want hijackResult
	}{
		{name: "the handler closes", req: hijackRequest{closeIt: true, panics: valBoom}, want: want},
		{name: "nobody closes", req: hijackRequest{panics: valBoom}, want: want},
		{name: "an abort of the handler", req: hijackRequest{panics: http.ErrAbortHandler}, want: aborted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.req.onARealServer(t, true))
		})
	}
}

// TestHijacked covers a handler of the huma form that took the connection over.
func TestHijacked(t *testing.T) {
	t.Parallel()

	panicked := hijackResult{read: upgradeReply, panics: 1, ended: true}
	tests := []struct {
		req  hijackRequest
		name string
		want hijackResult
	}{
		{name: "the handler closes", req: hijackRequest{closeIt: true, panics: valBoom}, want: panicked},
		{name: "nobody closes", req: hijackRequest{panics: valBoom}, want: panicked},
		{
			name: "an abort of the handler", req: hijackRequest{panics: http.ErrAbortHandler},
			want: hijackResult{read: upgradeReply, ended: true}, // an abort is not logged as a panic
		},
		{
			name: "compression and no panic", req: hijackRequest{closeIt: true, compress: true},
			// A handler that set no status is a 200 in the huma form (see Record.Status): the access log cannot see
			// the hijack there, and the 101 was written by hand.
			want: hijackResult{read: upgradeReply, status: http.StatusOK, ended: true},
		},
		{name: "a bare context is skipped", req: hijackRequest{panics: valBoom, bare: true}, want: panicked},
		{name: "compression and a panic", req: hijackRequest{compress: true, panics: valBoom}, want: panicked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.req.onARealServer(t, false))
		})
	}
}

// runFailedWriteThenPanic checks that a handler whose body write fails (the client is gone) and then panics gets no
// second answer: the response counts as started, the panic is logged once, the connection is aborted the way net/http
// does, and nothing is written over the failed write.
func runFailedWriteThenPanic(t *testing.T) {
	t.Helper()

	tests := []struct {
		name     string
		huma     bool
		readFrom bool // the body is copied through ReadFrom, which fails midway
	}{
		{name: "net/http write", huma: false},
		{name: "net/http read from", readFrom: true},
		{name: "huma write", huma: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := newLogger()
			var statuses []int
			var notified []bool
			rec := httptest.NewRecorder()
			w := writers.Failing{ResponseRecorder: rec, Err: io.ErrClosedPipe, Statuses: &statuses}
			opts := []recovery.Option{
				recovery.WithLogger(logger),
				recovery.WithOnPanic(
					func(_ context.Context, _ any, started bool) { notified = append(notified, started) },
				),
			}
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)

			var recovered any
			var writeErr error
			func() {
				defer func() { recovered = recover() }()
				if tt.huma {
					op := &huma.Operation{OperationID: "x", Path: "/x"}
					recovery.New(nil, opts...)(humatest.NewContext(op, req, w), func(ctx huma.Context) {
						_, err := ctx.BodyWriter().Write([]byte("body"))
						require.ErrorIs(t, err, io.ErrClosedPipe)
						panic(valBoom)
					})

					return
				}
				recovery.Handler(opts...)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tt.readFrom {
						_, writeErr = io.Copy(w, strings.NewReader("body"))
					} else {
						_, writeErr = w.Write([]byte("body"))
					}
					panic(valBoom)
				})).ServeHTTP(w, req)
			}()
			if !tt.huma {
				require.ErrorIs(t, writeErr, io.ErrClosedPipe)
			}

			assert.Equal(t, http.ErrAbortHandler, recovered, "the connection is aborted, with no other panic")
			assert.Empty(t, statuses, "no second answer is attempted")
			assert.NotContains(t, rec.Body.String(), "Internal Server Error")
			assert.Equal(t, []bool{true}, notified)
			assert.Len(t, buf.records(t), 1, "the panic is logged once")
		})
	}
}
