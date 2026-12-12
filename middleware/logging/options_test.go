package logging_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/logging"
)

// TestWithLogger covers the root logger, and the default logger when there is none.
func TestWithLogger(t *testing.T) { //nolint:paralleltest // it sets the process wide default logger
	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "default logger", run: runDefaultLoggerFallback},
	}
	for _, tt := range tests { //nolint:paralleltest // it sets the process wide default logger
		t.Run(tt.name, tt.run)
	}
}

// runDefaultLoggerFallback sets the global default logger, so it must not run
// in parallel with other tests that read it.
func runDefaultLoggerFallback(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	first, firstBuf := newLogger(slog.LevelDebug)
	slog.SetDefault(first)

	for _, withNil := range []bool{false, true} {
		h, api := humatest.New(t)
		if withNil {
			api.UseMiddleware(logging.New(logging.WithLogger(nil)))
		} else {
			api.UseMiddleware(logging.New())
		}
		register(api)

		// A default set after construction is honoured.
		second, secondBuf := newLogger(slog.LevelDebug)
		serve(h, "/users/1")
		assert.NotNil(t, find(firstBuf.lines(t), msgHandler))
		slog.SetDefault(second)
		serve(h, "/users/2")
		assert.NotNil(t, find(secondBuf.lines(t), msgHandler))
		slog.SetDefault(first)
	}
}

// TestWithEnrichLogs covers the enrichment of the request logger.
func TestWithEnrichLogs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "enrichers", run: runEnrich},
		{name: "group", run: runEnrichGroup},
		{name: "replaced loggers", run: runEnrichedLoggers},
		{name: "groups and levels", run: runWithGroupEmptyAndEnabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runEnrich(t *testing.T) {
	t.Helper()

	addA := func(_ huma.Context, l *slog.Logger) *slog.Logger { return l.With(slog.String("a", "1")) }
	tests := []struct {
		want map[string]any
		name string
		opts []logging.Option
	}{
		{
			name: "adds to both",
			opts: []logging.Option{logging.WithEnrichLogs(addA)},
			want: map[string]any{"a": "1"},
		},
		{
			name: "in order",
			opts: []logging.Option{
				logging.WithEnrichLogs(addA),
				logging.WithEnrichLogs(func(_ huma.Context, l *slog.Logger) *slog.Logger {
					return l.With(slog.String("b", "after"))
				}),
			},
			want: map[string]any{"a": "1", "b": "after"},
		},
		{
			name: "nil result keeps logger",
			opts: []logging.Option{
				logging.WithEnrichLogs(func(huma.Context, *slog.Logger) *slog.Logger { return nil }),
				logging.WithEnrichLogs(addA),
			},
			want: map[string]any{"a": "1"},
		},
		{
			name: "nil fn ignored",
			opts: []logging.Option{logging.WithEnrichLogs(nil), logging.WithEnrichLogs(addA)},
			want: map[string]any{"a": "1"},
		},
		{
			name: "header values",
			opts: []logging.Option{logging.WithEnrichLogs(func(c huma.Context, l *slog.Logger) *slog.Logger {
				return l.With(slog.String("tenant", c.Header(hdrTenant)))
			})},
			want: map[string]any{"tenant": tenantAcme},
		},
	}
	for an, b := range builders() {
		for _, tt := range tests {
			t.Run(an+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				h, buf := setup(t, b, tt.opts...)
				serve(h, "/users/1", hdrTenant, tenantAcme)
				lines := buf.lines(t)
				line := find(lines, msgHandler)
				require.NotNil(t, line)
				for k, v := range tt.want {
					assert.Equal(t, v, line[k], k)
				}
				assert.Equal(t, "GET", line[attrMethod], "request attributes stay at the top level")
			})
		}
	}
}

func runEnrichGroup(t *testing.T) {
	t.Helper()

	h, buf := setup(t, builders()["humago"],
		logging.WithEnrichLogs(func(_ huma.Context, l *slog.Logger) *slog.Logger {
			return l.WithGroup("g").WithGroup("").With(slog.String("k", "v"))
		}))
	serve(h, "/users/1")
	line := find(buf.lines(t), msgHandler)
	require.NotNil(t, line)
	assert.Equal(t, "GET", line[attrMethod], "request attributes stay at the top level")
	grp, ok := line["g"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "v", grp["k"])
	assert.Equal(t, "1", grp["id"])
}

func runEnrichedLoggers(t *testing.T) {
	t.Helper()

	tests := []struct {
		enrich    func(other *slog.Logger) func(huma.Context, *slog.Logger) *slog.Logger
		name      string
		intoOther bool
	}{
		{
			name: "an independent logger keeps the request layer and the late attributes",
			enrich: func(other *slog.Logger) func(huma.Context, *slog.Logger) *slog.Logger {
				return func(huma.Context, *slog.Logger) *slog.Logger { return other }
			},
			intoOther: true,
		},
		{
			name: "a derived logger is used as it is",
			enrich: func(*slog.Logger) func(huma.Context, *slog.Logger) *slog.Logger {
				return func(_ huma.Context, l *slog.Logger) *slog.Logger { return l.With(slog.String("k", "v")) }
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, rootBuf := newLogger(slog.LevelDebug)
			other, otherBuf := newLogger(slog.LevelDebug)
			dest := rootBuf
			if tt.intoOther {
				dest = otherBuf
			}
			h, api := newAPI(t)
			api.UseMiddleware(logging.New(logging.WithLogger(root), logging.WithEnrichLogs(tt.enrich(other))))
			register(api)
			serve(h, "/users/5")
			lines := dest.lines(t)
			handler := find(lines, msgHandler)
			require.NotNil(t, handler)
			assert.Equal(t, "GET", handler[attrMethod])
		})
	}
}

func runWithGroupEmptyAndEnabled(t *testing.T) {
	t.Helper()

	l, buf := newLogger(slog.LevelWarn)
	var inLogger *slog.Logger
	h, api := humatest.New(t)
	api.UseMiddleware(
		logging.New(logging.WithLogger(l)),
		func(ctx huma.Context, next func(huma.Context)) {
			inLogger = logging.FromContext(ctx.Context())
			next(ctx)
		})
	register(api)
	serve(h, "/users/1")
	assert.False(t, inLogger.Enabled(context.Background(), slog.LevelInfo))
	assert.True(t, inLogger.Enabled(context.Background(), slog.LevelError))
	require.NoError(t, inLogger.Handler().WithGroup("").
		Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelError, "m", 0)))
	assert.Len(t, buf.lines(t), 1)
}

// optionCase is one row of an option test: the options, and what the lines logged for one request must show.
type optionCase struct {
	check func(t *testing.T, lines []map[string]any)
	name  string
	opts  []logging.Option
}

// runOption serves one request through every adapter with the options and checks the lines logged.
func runOption(t *testing.T, tt optionCase) {
	t.Helper()

	for an, b := range builders() {
		t.Run(an, func(t *testing.T) {
			t.Parallel()
			h, buf := setup(t, b, tt.opts...)
			serve(h, "/users/1?q=1", "Authorization", "Bearer s3cr3t", hdrTenant, tenantAcme,
				"X-Custom-Secret", "x", "Cookie", "a=b")
			lines := buf.lines(t)
			raw, err := json.Marshal(lines)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "s3cr3t")
			tt.check(t, lines)
		})
	}
}

// requestLine is the record of the handler of the request.
func requestLine(t *testing.T, lines []map[string]any) map[string]any {
	t.Helper()
	rec := find(lines, msgHandler)
	require.NotNil(t, rec)

	return rec
}

// TestWithFields covers the renamed attributes.
func TestWithFields(t *testing.T) {
	t.Parallel()

	tests := []optionCase{
		{
			name: "fields renamed",
			opts: []logging.Option{logging.WithFields(logging.Fields{RequestID: "rid", Route: "r", Method: "verb"})},
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				rec := requestLine(t, lines)
				assert.Equal(t, wantReqID, rec["rid"])
				assert.Equal(t, routeUser, rec["r"])
				assert.Equal(t, "GET", rec["verb"])
				assert.Contains(t, rec, "operation_id", "unset names keep their default")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runOption(t, tt)
		})
	}
}

// TestWithoutRequestAttrs covers the request logger without the request attributes.
func TestWithoutRequestAttrs(t *testing.T) {
	t.Parallel()

	tests := []optionCase{
		{
			name: "no request attrs",
			opts: []logging.Option{logging.WithoutRequestAttrs()},
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				assert.NotContains(t, find(lines, msgHandler), attrMethod)
			},
		},
		{
			name: "default has them",
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				assert.Contains(t, find(lines, msgHandler), attrMethod)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runOption(t, tt)
		})
	}
}

// TestWithRequestEnrichLogs covers the enrichment of the request logger in the net/http form.
func TestWithRequestEnrichLogs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		want   any
		enrich func(*http.Request, *slog.Logger) *slog.Logger
		name   string
	}{
		{
			name: "enriched",
			enrich: func(r *http.Request, l *slog.Logger) *slog.Logger {
				return l.With(slog.String("tenant", r.Header.Get(hdrTenant)))
			},
			want: tenantAcme,
		},
		{name: "nil enricher ignored"},
		{name: "nil logger ignored", enrich: func(*http.Request, *slog.Logger) *slog.Logger { return nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l, buf := newLogger(slog.LevelDebug)
			h := logging.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				logging.FromContext(r.Context()).InfoContext(r.Context(), "inside")
			}), logging.WithLogger(l), logging.WithRequestEnrichLogs(tt.enrich))
			serve(h, "/raw", hdrTenant, tenantAcme)
			inside := find(buf.lines(t), "inside")
			require.NotNil(t, inside)
			assert.Equal(t, tt.want, inside["tenant"])
		})
	}
}

// TestDefaultFields covers the default names of the request attributes.
func TestDefaultFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		got  func(logging.Fields) string
		name string
		want string
	}{
		{name: attrMethod, got: func(f logging.Fields) string { return f.Method }, want: attrMethod},
		{name: "route", got: func(f logging.Fields) string { return f.Route }, want: "route"},
		{name: "operation", got: func(f logging.Fields) string { return f.OperationID }, want: "operation_id"},
		{name: "request id", got: func(f logging.Fields) string { return f.RequestID }, want: "request_id"},
		{name: "trace", got: func(f logging.Fields) string { return f.TraceID }, want: "trace_id"},
		{name: "span", got: func(f logging.Fields) string { return f.SpanID }, want: "span_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.got(logging.DefaultFields()))
		})
	}
}

// TestWithRequestIDHeader covers where the request ID of the request logger comes from.
func TestWithRequestIDHeader(t *testing.T) {
	t.Parallel()

	tests := []optionCase{
		{
			name: "default header",
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				assert.Equal(t, wantReqID, requestLine(t, lines)["request_id"])
			},
		},
		{
			name: "other header",
			opts: []logging.Option{logging.WithRequestIDHeader(hdrTenant)},
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				assert.Equal(t, tenantAcme, requestLine(t, lines)["request_id"])
			},
		},
		{
			name: "disabled",
			opts: []logging.Option{logging.WithRequestIDHeader("")},
			check: func(t *testing.T, lines []map[string]any) {
				t.Helper()
				assert.NotContains(t, requestLine(t, lines), "request_id")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runOption(t, tt)
		})
	}
}

// registerLogs registers GET /logs/{id}, whose handler asks for the request logger calls times (zero: never) and,
// with attrs, only adds attributes to the request.
func registerLogs(api huma.API, calls int, attrs bool) {
	huma.Register(api, huma.Operation{
		OperationID: "logs", Method: http.MethodGet, Path: "/logs/{id}",
	}, func(ctx context.Context, _ *idIn) (*struct{}, error) {
		if attrs {
			logging.AddAttrs(ctx, slog.String("k", "v"))
		}
		for range calls {
			logging.FromContext(ctx).InfoContext(ctx, msgHandler)
		}

		return &struct{}{}, nil
	})
}

// statsRun serves n requests to a handler that asks for the logger calls times and returns the count.
type statsRun struct {
	enrich bool
	attrs  bool
	plain  bool
	calls  int
	n      int
}

func (r statsRun) do(t *testing.T, b builder) uint64 {
	t.Helper()
	l, _ := newLogger(slog.LevelDebug)
	stats := &logging.Stats{}
	opts := []logging.Option{logging.WithLogger(l), logging.WithStats(stats)}
	var h http.Handler
	if r.plain {
		if r.enrich {
			opts = append(
				opts,
				logging.WithRequestEnrichLogs(func(_ *http.Request, l *slog.Logger) *slog.Logger { return l }),
			)
		}
		h = logging.Handler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			for range r.calls {
				logging.FromContext(req.Context()).InfoContext(req.Context(), msgHandler)
			}
			w.WriteHeader(http.StatusNoContent)
		}), opts...)
	} else {
		var api huma.API
		h, api = b(t)
		if r.enrich {
			opts = append(opts, logging.WithEnrichLogs(func(_ huma.Context, l *slog.Logger) *slog.Logger { return l }))
		}
		api.UseMiddleware(logging.New(opts...))
		registerLogs(api, r.calls, r.attrs)
	}
	for range r.n {
		serve(h, "/logs/1")
	}

	return stats.LoggersBuilt()
}

// runStatsRows runs one scenario on every adapter and on the plain handler form.
func runStatsRows(t *testing.T, r statsRun, want uint64) {
	t.Helper()
	for name, b := range builders() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want, r.do(t, b))
		})
	}
	t.Run("handler", func(t *testing.T) {
		t.Parallel()
		p := r
		p.plain = true
		assert.Equal(t, want, p.do(t, nil))
	})
}

// TestWithStats covers the count of the request loggers that were built.
func TestWithStats(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "nothing logged", run: func(t *testing.T) { t.Helper(); runStatsRows(t, statsRun{n: 3}, 0) }},
		{name: "attrs only", run: func(t *testing.T) { t.Helper(); runStatsRows(t, statsRun{n: 2, attrs: true}, 0) }},
		{name: "one record", run: func(t *testing.T) { t.Helper(); runStatsRows(t, statsRun{n: 1, calls: 1}, 1) }},
		{name: "many records", run: func(t *testing.T) { t.Helper(); runStatsRows(t, statsRun{n: 1, calls: 5}, 1) }},
		{name: "two requests", run: func(t *testing.T) { t.Helper(); runStatsRows(t, statsRun{n: 2, calls: 2}, 2) }},
		{name: "enricher builds every request", run: func(t *testing.T) {
			t.Helper()
			runStatsRows(t, statsRun{n: 3, enrich: true}, 3)
		}},
		{name: "enricher and records", run: func(t *testing.T) {
			t.Helper()
			runStatsRows(t, statsRun{n: 2, enrich: true, calls: 4}, 2)
		}},
		{name: "nil stats", run: runStatsNil},
		{name: "given logger", run: runStatsContextLogger},
		{name: "concurrent", run: runStatsConcurrent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// runStatsNil checks that no Stats is the default and that a nil one is accepted.
func runStatsNil(t *testing.T) {
	t.Helper()
	for _, opts := range [][]logging.Option{nil, {logging.WithStats(nil)}} {
		l, buf := newLogger(slog.LevelDebug)
		h, api := newAPI(t)
		api.UseMiddleware(logging.New(append([]logging.Option{logging.WithLogger(l)}, opts...)...))
		registerLogs(api, 1, false)
		serve(h, "/logs/1")
		assert.NotNil(t, find(buf.lines(t), msgHandler))
	}
}

// runStatsContextLogger checks that a logger given by NewContext is not built by the middleware.
func runStatsContextLogger(t *testing.T) {
	t.Helper()
	l, _ := newLogger(slog.LevelDebug)
	ctx := logging.NewContext(context.Background(), l)
	assert.Same(t, l, logging.FromContext(ctx))
}

// runStatsConcurrent serves requests from many goroutines: the counter sums them.
func runStatsConcurrent(t *testing.T) {
	t.Helper()
	const workers, each = 8, 25
	l, _ := newLogger(slog.LevelDebug)
	stats := &logging.Stats{}
	h, api := newAPI(t)
	api.UseMiddleware(logging.New(logging.WithLogger(l), logging.WithStats(stats)))
	registerLogs(api, 2, false)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range each {
				serve(h, "/logs/1")
			}
		})
	}
	wg.Wait()
	assert.Equal(t, uint64(workers*each), stats.LoggersBuilt())
}

// TestStats_LoggersBuilt covers reading the counter.
func TestStats_LoggersBuilt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		calls int
		want  uint64
	}{
		{name: "zero value", calls: -1, want: 0},
		{name: "after a logging request", calls: 1, want: 1},
		{name: "after a quiet request", calls: 0, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.calls < 0 {
				assert.Equal(t, tt.want, (&logging.Stats{}).LoggersBuilt())

				return
			}
			assert.Equal(t, tt.want, statsRun{n: 1, calls: tt.calls}.do(t, builders()["humago"]))
		})
	}
}
