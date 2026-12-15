package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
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
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
)

const (
	redactedValue = "[REDACTED]"
	msgRequest    = "request"
	routeUser     = "/users/{id}"
	wantTrace     = "4bf92f3577b34da6a3ce929d0e0e4736"
	wantSpan      = "00f067aa0ba902b7"
	wantAgent     = "test-agent"
	wantReqID     = "req-1"
	remoteAddr    = "192.0.2.7:1234"
)

type out struct {
	Body struct {
		Name string `json:"name"`
	}
}

type idIn struct {
	ID string `path:"id"`
}

// syncBuffer lets the JSON handler write from the request goroutine while the
// test reads afterwards.
type syncBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var res []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		res = append(res, m)
	}

	return res
}

func newLogger(level slog.Level) (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	h := slog.NewJSONHandler(buf, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}

			return a
		},
	})

	return slog.New(h), buf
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

func register(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "get-user", Method: http.MethodGet, Path: routeUser,
	}, func(ctx context.Context, in *idIn) (*out, error) {
		logging.FromContext(ctx).InfoContext(ctx, msgHandler, slog.String("id", in.ID))
		switch in.ID {
		case "boom":
			return nil, huma.Error500InternalServerError("boom")
		case "missing":
			return nil, huma.Error404NotFound("missing")
		}
		logging.AddAttrs(ctx, slog.String("user", "u-"+in.ID))
		logging.FromContext(ctx).InfoContext(ctx, "after auth")
		o := &out{}
		o.Body.Name = "n"

		return o, nil
	})
}

func serve(h http.Handler, path string, hdr ...string) {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody)
	req.RemoteAddr = remoteAddr
	req.Header.Set("User-Agent", wantAgent)
	req.Header.Set("X-Request-ID", wantReqID)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
}

func setup(t *testing.T, b builder, opts ...logging.Option) (http.Handler, *syncBuffer) {
	t.Helper()
	l, buf := newLogger(slog.LevelDebug)
	h, api := b(t)
	api.UseMiddleware(logging.New(append([]logging.Option{logging.WithLogger(l)}, opts...)...))
	register(api)

	return h, buf
}

func find(lines []map[string]any, msg string) map[string]any {
	for _, l := range lines {
		if l["msg"] == msg {
			return l
		}
	}

	return nil
}

// TestNew covers the middleware: the request logger, the access log, streaming and the request state.
func TestNew(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "context logger", run: runContextLogger},
		{name: "parent values", run: runParentValues},
		{name: "request source", run: runSource},
		{name: "stream body hook", run: runStreamBodyHook},
		{name: "quiet handler", run: runQuietHandler},
		{name: "request id disabled", run: runRequestIDDisabled},
		{name: "hostile request id", run: runHostileRequestID},
		{name: "trace ids", run: runTraceIDs},
		{name: "adapter unwrap", run: runAdapterUnwrapSeesThroughTheWrapper},
		{name: "state race", run: runRequestStateIsSafeForConcurrentUse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

type ctxKey struct{}

// runParentValues checks that the request state still answers for the values of the incoming context.
func runParentValues(t *testing.T) {
	t.Helper()

	l, _ := newLogger(slog.LevelDebug)
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("t", "1"))
	api.UseMiddleware(logging.New(logging.WithLogger(l)))
	var got any
	huma.Get(api, "/p", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		got = ctx.Value(ctxKey{})

		return &struct{}{}, nil
	})
	req := httptest.NewRequestWithContext(context.WithValue(context.Background(), ctxKey{}, "kept"),
		http.MethodGet, "/p", http.NoBody)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, "kept", got)
}

func runContextLogger(t *testing.T) {
	t.Helper()

	for an, b := range builders() {
		t.Run(an, func(t *testing.T) {
			t.Parallel()
			h, buf := setup(t, b)
			serve(h, "/users/9")
			lines := buf.lines(t)

			hl := find(lines, msgHandler)
			require.NotNil(t, hl)
			assert.Equal(t, "9", hl["id"])
			assert.Equal(t, "GET", hl[attrMethod])
			assert.Equal(t, routeUser, hl["route"])
			assert.Equal(t, "get-user", hl["operation_id"])
			assert.Equal(t, wantReqID, hl["request_id"])
			assert.NotContains(t, hl, "user", "late attribute not yet added")

			after := find(lines, "after auth")
			require.NotNil(t, after)
			assert.Equal(t, "u-9", after["user"])
		})
	}
}

func runTraceIDs(t *testing.T) {
	t.Helper()

	tid, err := trace.TraceIDFromHex(wantTrace)
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex(wantSpan)
	require.NoError(t, err)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})

	l, buf := newLogger(slog.LevelDebug)
	h, api := humatest.New(t)
	api.UseMiddleware(
		func(ctx huma.Context, next func(huma.Context)) {
			next(huma.WithContext(ctx, trace.ContextWithSpanContext(ctx.Context(), sc)))
		},
		logging.New(logging.WithLogger(l)),
	)
	register(api)
	serve(h, "/users/1")

	line := find(buf.lines(t), msgHandler)
	require.NotNil(t, line)
	assert.Equal(t, wantTrace, line["trace_id"])
	assert.Equal(t, wantSpan, line["span_id"])
}

func runAdapterUnwrapSeesThroughTheWrapper(t *testing.T) {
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
			unwrap: unwrapGo,
		},
		{
			name: "humachi",
			build: func() (http.Handler, huma.API) {
				r := chi.NewRouter()

				return r, humachi.New(r, huma.DefaultConfig("t", "1"))
			},
			unwrap: unwrapChi,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, api := tt.build()
			logger, _ := newLogger(slog.LevelDebug)
			var got *http.Request
			api.UseMiddleware(logging.New(logging.WithLogger(logger)), func(ctx huma.Context, next func(huma.Context)) {
				got = tt.unwrap(ctx)
				next(ctx)
			})
			register(api)
			serve(h, "/users/1")
			require.NotNil(t, got)
			assert.Equal(t, "/users/1", got.URL.Path)
		})
	}
}

// runRequestStateIsSafeForConcurrentUse uses the request logger and AddAttrs from many goroutines of one request,
// some of which outlive the handler, while other requests run: the request logger is built lazily, and its state
// is read when the access log is written. Run it with -race.
func runRequestStateIsSafeForConcurrentUse(t *testing.T) {
	t.Helper()

	logger, buf := newLogger(slog.LevelDebug)
	mw := logging.New(logging.WithLogger(logger))
	op := &huma.Operation{OperationID: "x", Path: "/x"}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 20 {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
				var late sync.WaitGroup
				mw(humatest.NewContext(op, req, httptest.NewRecorder()), func(ctx huma.Context) {
					for j := range 4 {
						late.Go(func() {
							logging.AddAttrs(ctx.Context(), slog.Int("k"+strconv.Itoa(j), g))
							logging.FromContext(ctx.Context()).
								InfoContext(ctx.Context(), "from a goroutine", slog.Int("i", i))
						})
					}
				})
				late.Wait()
			}
		})
	}
	wg.Wait()
	assert.NotEmpty(t, buf.lines(t))
}

// TestHandler covers the net/http form: records, flushing, status, hijacking and what the copy gives back.
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "records", run: runHandler},
		{name: "multipart and pattern", run: runHandlerGivesBackWhatItsCopyLearned},
		{name: "state outlives the handler", run: runHandlerStateOutlivesHandler},
		{name: "slots handed out once", run: runHandlerSlotsOnce},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runHandler(t *testing.T) {
	t.Helper()

	l, buf := newLogger(slog.LevelDebug)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /raw/{id}", func(_ http.ResponseWriter, r *http.Request) {
		logging.FromContext(r.Context()).InfoContext(r.Context(), "inside")
		logging.AddAttrs(r.Context(), slog.String("user", "u-1"))
		logging.FromContext(r.Context()).InfoContext(r.Context(), "after")
	})
	h := logging.Handler(mux,
		logging.WithLogger(l),
		logging.WithRequestEnrichLogs(func(r *http.Request, lg *slog.Logger) *slog.Logger {
			return lg.With(slog.String("tenant", r.Header.Get("X-Tenant")))
		}),
		logging.WithRequestEnrichLogs(nil),
		logging.WithRequestEnrichLogs(func(*http.Request, *slog.Logger) *slog.Logger { return nil }),
	)
	serve(h, "/raw/7", "X-Tenant", "acme")
	lines := buf.lines(t)
	inside := find(lines, "inside")
	require.NotNil(t, inside)
	assert.Equal(t, "acme", inside["tenant"])
	assert.Equal(t, "GET", inside[attrMethod])
	assert.Equal(t, wantReqID, inside["request_id"])
	assert.NotContains(t, inside, "user")
	after := find(lines, "after")
	require.NotNil(t, after)
	assert.Equal(t, "u-1", after["user"])
}

// runHandlerSlotsOnce checks that the storage of the response writers of the other middleware is handed out once.
func runHandlerSlotsOnce(t *testing.T) {
	t.Helper()

	l, _ := newLogger(slog.LevelDebug)
	h := logging.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		slots, ok := r.Context().Value(reqlog.Key{}).(reqlog.Slots)
		if !assert.True(t, ok) {
			return
		}
		assert.NotNil(t, slots.WriterSlot())
		assert.Nil(t, slots.WriterSlot())
		assert.NotNil(t, slots.StartSlot())
		assert.Nil(t, slots.StartSlot())
	}), logging.WithLogger(l))
	serve(h, "/a")
}

// runHandlerStateOutlivesHandler checks that the state of a request stays valid for a goroutine that keeps the context
// after the handler returned: nothing of it is reset or reused, so another request that runs meanwhile does not show.
func runHandlerStateOutlivesHandler(t *testing.T) {
	t.Helper()

	l, buf := newLogger(slog.LevelDebug)
	release := make(chan struct{})
	var wg sync.WaitGroup
	msgLate := map[string]string{"first": "late first", "second": "late second"}
	h := logging.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		logging.AddAttrs(ctx, slog.String("user", "u-"+r.Header.Get("X-Request-ID")))
		id := r.Header.Get("X-Request-ID")
		wg.Go(func() {
			<-release
			logging.FromContext(ctx).InfoContext(ctx, msgLate[id])
		})
		w.WriteHeader(http.StatusNoContent)
	}), logging.WithLogger(l))
	serve(h, "/a", "X-Request-ID", "first")
	serve(h, "/b", "X-Request-ID", "second")
	close(release)
	wg.Wait()

	lines := buf.lines(t)
	for _, id := range []string{"first", "second"} {
		line := find(lines, "late "+id)
		require.NotNil(t, line, id)
		assert.Equal(t, id, line["request_id"])
		assert.Equal(t, "u-"+id, line["user"])
	}
}

// runHandlerGivesBackWhatItsCopyLearned checks the multipart form (whose temporary files net/http removes through
// the original request) and the routing pattern (read by the wrappers around).
func runHandlerGivesBackWhatItsCopyLearned(t *testing.T) {
	t.Helper()

	logger, _ := newLogger(slog.LevelDebug)
	var seen *http.Request
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/{id}", func(w http.ResponseWriter, r *http.Request) {
		seen = r
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		assert.NoError(t, r.ParseMultipartForm(1)) //nolint:gosec // G120: the test body is a few bytes
	})
	h := logging.Handler(mux, logging.WithLogger(logger))
	req := multipartRequest(t, "/upload/7")
	h.ServeHTTP(httptest.NewRecorder(), req)
	t.Cleanup(func() { // the handler is called directly, so the server that removes the upload files is not there
		if req.MultipartForm != nil {
			assert.NoError(t, req.MultipartForm.RemoveAll())
		}
	})
	require.NotNil(t, seen)
	require.NotNil(t, req.MultipartForm, "the original request holds the form, so the server removes its files")
	assert.Same(t, seen.MultipartForm, req.MultipartForm)
	assert.Equal(t, "POST /upload/{id}", req.Pattern)
}

// runSource checks the request state as the access log reads it: its handler leaves out the request attributes and
// keeps what the enrichers and AddAttrs added, it knows the trace IDs and takes a request ID the request had none of.
func runSource(t *testing.T) {
	t.Helper()

	tid, err := trace.TraceIDFromHex(wantTrace)
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex(wantSpan)
	require.NoError(t, err)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})

	tests := []struct {
		name    string
		enrich  bool
		traced  bool
		asked   bool
		foreign bool
	}{
		{name: "plain"},
		{name: "traced", traced: true},
		{name: "logger asked for", asked: true},
		{name: "enriched", enrich: true},
		{name: "foreign logger", enrich: true, foreign: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l, buf := newLogger(slog.LevelDebug)
			other, otherBuf := newLogger(slog.LevelDebug)
			opts := []logging.Option{logging.WithLogger(l), logging.WithRequestIDHeader("X-Missing")}
			if tt.enrich {
				opts = append(opts, logging.WithEnrichLogs(func(_ huma.Context, lg *slog.Logger) *slog.Logger {
					if tt.foreign {
						return other
					}

					return lg.With(slog.String("svc", "x"))
				}))
			}
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			ctx := req.Context()
			if tt.traced {
				ctx = trace.ContextWithSpanContext(ctx, sc)
			}
			hctx := humatest.NewContext(
				&huma.Operation{OperationID: "x", Path: "/x"},
				req.WithContext(ctx),
				httptest.NewRecorder(),
			)
			logging.New(opts...)(hctx, func(c huma.Context) {
				src, ok := c.Context().Value(reqlog.Key{}).(reqlog.Source)
				require.True(t, ok)
				if tt.asked {
					_ = logging.FromContext(c.Context())
				}
				logging.AddAttrs(c.Context(), slog.String("user", "u-1"))
				src.SetRequestID("gen")
				src.SetRequestID("ignored")
				h := src.Handler()
				rec := slog.NewRecord(time.Time{}, slog.LevelInfo, "access", 0)
				src.AddIDs(&rec, make([]slog.Attr, 0, 2))
				require.NoError(t, h.Handle(context.Background(), rec))
				logging.FromContext(c.Context()).InfoContext(c.Context(), "after")
			})
			dest := buf
			if tt.foreign {
				dest = otherBuf
			}
			access := find(dest.lines(t), "access")
			require.NotNil(t, access)
			assert.Equal(t, "u-1", access["user"])
			assert.NotContains(t, access, attrMethod, "the access log writes its own request attributes")
			assert.Equal(t, tt.enrich && !tt.foreign, access["svc"] == "x")
			assert.Equal(t, tt.traced, access["trace_id"] == wantTrace)
			after := find(dest.lines(t), "after")
			require.NotNil(t, after)
			assert.Equal(t, "gen", after["request_id"])
		})
	}
}

// ctxBase lets the test contexts embed a context and override its methods.
type ctxBase huma.Context

// bodyContext is a context with its own body writer, and the stream callback of adapters like Fiber's when streamed
// is set.
type bodyContext struct {
	ctxBase

	body     io.Writer
	streamed io.Writer
}

func (c *bodyContext) BodyWriter() io.Writer { return c.body }

// streamingContext adds the StreamBody hook of adapters that stream through a callback.
type streamingContext struct {
	*bodyContext
}

func (c streamingContext) StreamBody(fn func(io.Writer)) { fn(c.streamed) }

// runStreamBodyHook checks that the callback of adapters that stream through one reaches the adapter, and that the
// others get their body writer.
func runStreamBodyHook(t *testing.T) {
	t.Helper()

	tests := []struct {
		name      string
		streaming bool
	}{
		{name: "callback adapter", streaming: true},
		{name: "body writer adapter"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			base := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
			body, streamed := &bytes.Buffer{}, &bytes.Buffer{}
			var hctx huma.Context = &bodyContext{ctxBase: base, body: body}
			if tt.streaming {
				hctx = streamingContext{&bodyContext{ctxBase: base, body: body, streamed: streamed}}
			}
			logging.New()(hctx, func(c huma.Context) {
				bs, ok := c.(interface{ StreamBody(func(io.Writer)) })
				require.True(t, ok, "the wrapper keeps the hook")
				bs.StreamBody(func(w io.Writer) { _, _ = io.WriteString(w, "chunk") })
			})
			if tt.streaming {
				assert.Equal(t, "chunk", streamed.String())
				assert.Empty(t, body.String())
			} else {
				assert.Equal(t, "chunk", body.String())
			}
		})
	}
}

// methodGated is a handler that only accepts records once the request attributes are bound to it: the full handler
// of the request logger has them, the handler of the access log does not.
type methodGated struct {
	slog.Handler

	bound bool
}

func (g *methodGated) Enabled(ctx context.Context, l slog.Level) bool {
	return g.bound && g.Handler.Enabled(ctx, l)
}

func (g *methodGated) WithAttrs(attrs []slog.Attr) slog.Handler {
	for _, a := range attrs {
		if a.Key == attrMethod {
			return &methodGated{Handler: g.Handler.WithAttrs(attrs), bound: true}
		}
	}

	return &methodGated{Handler: g.Handler.WithAttrs(attrs), bound: g.bound}
}

func (g *methodGated) WithGroup(name string) slog.Handler {
	return &methodGated{Handler: g.Handler.WithGroup(name), bound: g.bound}
}

// runQuietHandler checks that the level of the handler of the access log is decided by the handler it writes to:
// when an enricher opened a group the request attributes are bound on the full handler only.
func runQuietHandler(t *testing.T) {
	t.Helper()

	l, _ := newLogger(slog.LevelDebug)
	gated := slog.New(&methodGated{Handler: l.Handler()})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
	logging.New(logging.WithLogger(gated), logging.WithEnrichLogs(
		func(_ huma.Context, lg *slog.Logger) *slog.Logger { return lg.WithGroup("g") }),
	)(hctx, func(c huma.Context) {
		src, ok := c.Context().Value(reqlog.Key{}).(reqlog.Source)
		require.True(t, ok)
		assert.False(t, src.Handler().Enabled(context.Background(), slog.LevelInfo), "decided by the bare handler")
		assert.True(t, logging.FromContext(c.Context()).Enabled(context.Background(), slog.LevelInfo))
	})
}

// runRequestIDDisabled checks that an ID the access log generates does not reach a request logger that has the
// request ID attribute switched off.
func runRequestIDDisabled(t *testing.T) {
	t.Helper()

	l, buf := newLogger(slog.LevelDebug)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
	logging.New(logging.WithLogger(l), logging.WithRequestIDHeader(""))(hctx, func(c huma.Context) {
		src, ok := c.Context().Value(reqlog.Key{}).(reqlog.Source)
		require.True(t, ok)
		src.SetRequestID("gen")
		logging.FromContext(c.Context()).InfoContext(c.Context(), "after")
	})
	after := find(buf.lines(t), "after")
	require.NotNil(t, after)
	assert.NotContains(t, after, "request_id")
}

// runHostileRequestID sends a request ID of 256 bytes with line breaks and escape sequences, and checks that the
// log keeps one line for the record whatever the handler of the operator is: slog quotes the value.
func runHostileRequestID(t *testing.T) {
	t.Helper()

	id := strings.Repeat("a\r\nlevel=INFO msg=forged\x1b[31m", 10)[:256]
	tests := []struct {
		build func(w io.Writer) slog.Handler
		name  string
	}{
		{name: "text", build: func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) }},
		{name: "json", build: func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			req.Header.Set("X-Request-ID", id)
			hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
			logging.New(logging.WithLogger(slog.New(tt.build(&out))))(hctx, func(c huma.Context) {
				logging.FromContext(c.Context()).InfoContext(c.Context(), "after")
			})
			assert.Equal(t, 1, strings.Count(out.String(), "\n"), "one line: %q", out.String())
			assert.NotContains(t, out.String(), "\x1b")
			assert.NotContains(t, out.String(), "\r")
		})
	}
}
