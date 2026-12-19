# huma-middleware

Useful, router-agnostic middleware for [huma v2](https://github.com/danielgtaylor/huma). Each middleware lives in its
own package, so an application links only the dependencies of the ones it uses.

| Package | What | Kind |
| --- | --- | --- |
| `middleware/cleanpath` | Cleans the request path (`//a/../b` to `/b`) before routing | `net/http` middleware, in front of the router |
| `middleware/tracing` | OpenTelemetry server spans and the HTTP server duration metric | huma middleware |
| `middleware/logging` | Request-scoped `log/slog` logger in the context, with enrichment | huma middleware |
| `middleware/accesslog` | One access log record per request | huma middleware |
| `middleware/recovery` | Recovers panics: logs them, marks the span, answers 500 | huma middleware |
| `middleware/compression` | zstd, brotli and gzip response compression | huma middleware |
| `middleware/metrics` | Prometheus request metrics: count, duration, request and response size, by route | `net/http` middleware |
| `middleware/cors` | CORS: no access unless an origin is named, exact origins, safe preflight answers | `net/http` and huma middleware |
| `middleware/nosniff` | `X-Content-Type-Options: nosniff` on every response | `net/http` and huma middleware |
| `middleware/etag` | Entity tags and `If-None-Match` (weak comparison), and a validator for huma operations | helpers and huma middleware |

The huma middlewares are written against the `huma.Context` interface only. They import no router adapter and behave
the same under `humago`, `humachi`, `humagin` and the others (the tests run them under `humatest`, `humago` and
`humachi`). `cleanpath` is not a huma middleware on purpose: huma middleware runs after the router matched a route,
which is too late to change which route matches. It is a plain `http.Handler` wrapper that imports only `net/http`.

Every snippet below is a compiled, runnable `Example` function of its package; a test keeps the README and the examples
identical.

## Install

```shell
go get github.com/blackbirdworks/huma-middleware
```

## tracing

OpenTelemetry server spans and the HTTP server request duration metric for a huma API (the attributes and the metric are the ones `otelhttp` exports; the package no longer calls it). Spans are named
`METHOD /route/{template}`, continue the incoming `traceparent`, and are visible to handlers through the context; 5xx
sets the span status to error. The server span carries `http.route` in both forms (for `Handler` it is taken from the
`ServeMux` pattern after routing, without the method and host); an unmatched request has none and a low-cardinality
name.

<!-- example: tracing ExampleNew -->
```go
func ExampleNew() {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// tracing.New() alone uses the global providers; pass them explicitly when you can.
	api.UseMiddleware(tracing.New(
		tracing.WithTracerProvider(tp),
		tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
		tracing.WithSkipPaths("/healthz"),
	))
	huma.Get(api, "/users/{id}", func(context.Context, *struct {
		ID string `path:"id"`
	}) (*struct{}, error) {
		return &struct{}{}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users/42", http.NoBody)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	fmt.Println(exporter.GetSpans()[0].Name)
	// Output: GET /users/{id}
}
```

Options: `WithTracerProvider`, `WithMeterProvider`, `WithPropagators`, `WithSpanNameFormatter(func(method, route string) string)`,
`WithFilter(func(huma.Context) bool)`, `WithRequestFilter` (for `Handler`), `WithSkipOperations(ids...)`,
`WithSkipPaths(routes...)`, `WithTrustedCaller()`, `WithServerName`, `WithSpanOptions`, `WithEnabled`, `WithLogger`, `WithoutMetrics()`.
`tracing.Handler(next, opts...)` is the same for plain `net/http` routes.
`WithoutMetrics()` turns the duration metric off. A request that is not sampled and has the metrics off keeps the response
writer it was given and costs about 11 allocations over the bare handler (a no-op meter provider does the same); with
the metrics on, or when the request is sampled, a small writer wrapper notes the status and the sizes.

On the public internet a client chooses its `traceparent` and `X-Forwarded-For`. By default every request therefore starts a
new trace (the incoming one is a link) and `client.address` is the peer of the connection. `WithTrustedCaller()` continues
the incoming trace (and its `tracestate` and `baggage`) and takes the client from `X-Forwarded-For`, for a server that
only a trusted gateway can reach. By default the incoming `baggage` is not put in the request context either, so it is
not sent on by the calls a handler makes; baggage that the context already carried is kept. The sampling flag of the
client is ignored by default too (a `ParentBased` sampler samples the new root as it would any request). With
`WithTrustedCaller()` the client is the right-most entry of the last `X-Forwarded-For` line, the address the trusted
caller (the peer of the connection) appended; an entry that is not an IP address falls back to the peer. Migration: the
option `WithPublicEndpoint` is removed; the old default (continue the trace) is now `WithTrustedCaller()`, and what
`WithPublicEndpoint` asked for is the default.

**Panics.** When the rest of the chain panics, the panic is recorded on the span (exception event with the stack and
error status), the span is ended, and the panic continues with its original value for a
recovery middleware to answer. Status code 500 is set on the span, and reported to the metrics, only when
the response had not started; after a started response the real status stays. In the huma form (`tracing.New`),
"started" means a final status was set on the huma context: a handler that writes a body without setting a status, and
then panics, is not seen as started (the span gets the 500 although the client got a 200). In `tracing.Handler`, a
final status, a body write, a flush, a `ReadFrom` copy or a hijack count. `http.ErrAbortHandler` is passed through
unrecorded. `tracing.Handler` records the panic the same way but cannot report a status to the metrics without writing a
500 itself, so that request is missing from the metrics.

**Disabled.** When both providers are no-op the middleware is a pass-through: it adds no allocation, and logs one line at construction (level Info, through `WithLogger`, `slog.Default()` when nil).

<!-- example: tracing ExampleWithEnabled -->
```go
func ExampleWithEnabled() {
	// Both providers are no-op: the middleware is a pass-through, and says so once.
	mw := tracing.New(
		tracing.WithTracerProvider(tracenoop.NewTracerProvider()),
		tracing.WithMeterProvider(metricnoop.NewMeterProvider()),
		tracing.WithLogger(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropTime}))),
	)
	_ = mw
	// Or switch it off explicitly, whatever the providers are:
	_ = tracing.New(tracing.WithEnabled(false), tracing.WithLogger(slog.New(slog.DiscardHandler)))
	// Output: level=INFO msg="tracing disabled" reason="the tracer provider and the meter provider are no-op"
}
```

Detection, exactly: the middleware is disabled when `WithEnabled(false)` is given, or when **both** the tracer provider
and the meter provider were passed explicitly (`WithTracerProvider`, `WithMeterProvider`) and are the no-op types of
`go.opentelemetry.io/otel/trace/noop` and `go.opentelemetry.io/otel/metric/noop` (values or pointers). `WithEnabled(true)`
forces it on. Not detected: the global providers (the global tracer provider is a delegate that can receive a real
provider after the middleware was built, so it is never treated as disabled), types embedding a no-op provider, and
only one of the two being a no-op (it then works normally). Pass providers explicitly. With `WithPropagators` only the headers the
propagator declares are copied into the view; without it every request header is visible to the global propagator,
so one registered after the middleware was built still works.

How it works: one instrumentation core is built at construction. Per request the middleware fills an
`http.Request` view (allocated for each request, never reused) of the `huma.Context` (method, URL, host, remote address, protocol, TLS, the propagator headers,
`User-Agent`, `X-Forwarded-For`, and the route as the request `Pattern`, which is how the core learns `http.route`),
the inner handler calls the rest of the chain, and reports `ctx.Status()` back to the core.

Limits compared with the otelhttp handler on a real handler: request and response body sizes are 0 (huma reads and writes the
bodies); `WithMessageEvents` is not available; requests that do not reach huma (404, 405, raw `net/http` routes) are not
seen, wrap those with `tracing.Handler`.

### Why this package does not use otelhttp

The package starts the server span and records the metric itself, because `otelhttp` does its per-request work before
the sampler has decided, and a service that samples few requests pays for spans nobody keeps.

- `otelhttp` copies the request, wraps the response writer and builds the span attributes on every request, sampled or
  not.
- This package starts the span itself. When the span does not record and the metrics are off (`WithoutMetrics()`), it
  calls the next handler with the original writer. The writer wrapper and the attributes set at the end of the request
  exist only for a recording span or when the metrics are on.
- Measured with `BenchmarkHandler` of this repository (6 runs, one pinned CPU, `benchstat`; before is the `otelhttp`
  based handler, after is this one):

  | case | time | allocations per request |
  | --- | --- | --- |
  | never sampled, metrics off | -61% | 37 to 12 |
  | never sampled, metrics on | -38% | 37 to 16 |
  | always sampled, metrics off | -44% | 40 to 18 |

  That is about 60% less time when nothing is sampled and metrics are off, about 40% with metrics on, and about 45% when everything is sampled.
- What stays the same: span name, kind, status, the attribute keys and values and the `http.server.request.duration`
  metric are equal to what `otelhttp` produces for the pinned OpenTelemetry versions. `TestDifferential`
  (`middleware/tracing/differential_test.go`) runs the same requests through an `otelhttp` handler and through this
  package and fails on any difference in the spans, the metrics or the status the client read, so an OpenTelemetry
  upgrade that changes the conventions shows up as a test failure.
- What differs: the instrumentation scope name is the import path of this package. The `otelhttp` extras that this
  package never exposed are not there (`Labeler`, `ContextWithStartTime`, the opt-in body size metrics).
  `http.Pusher` is not passed through.
- Prefer `otelhttp` if you need those extras, or if the per-request cost does not matter to you.

## logging

A request-scoped `log/slog` logger in the context. It writes no access log: that is `accesslog`.

<!-- example: logging ExampleNew -->
```go
func ExampleNew() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropNoise}))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// logging.New() alone logs to slog.Default().
	api.UseMiddleware(logging.New(
		logging.WithLogger(logger),
		logging.WithEnrichLogs(func(ctx huma.Context, l *slog.Logger) *slog.Logger {
			return l.With(slog.String("req", ctx.Header("X-Correlation-ID")))
		}),
	))
	huma.Get(api, "/users", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		logging.FromContext(ctx).InfoContext(ctx, "loading user")

		return &struct{}{}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users", http.NoBody)
	req.Header.Set("X-Correlation-ID", "abc")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	// Output:
	// level=INFO msg="loading user" req=abc method=GET route=/users
}
```

The logger in the context carries `method`, `route`, `operation_id`, `request_id` (header `X-Request-ID`) and, when a
span is in the context, `trace_id` and `span_id`; the attributes are added when a record is handled, so a disabled
level costs nothing. `logging.FromContext(ctx)` returns the request logger (or `slog.Default()`); `logging.NewContext`
puts a logger in a context (tests, background work); `logging.AddAttrs(ctx, attrs...)` adds attributes later in the
request (for example once the user is authenticated), to the logs written afterwards and to the access log record.
`logging.Handler(next, opts...)` is the form for plain routes.

Options: `WithLogger` (nil or absent means `slog.Default()`, resolved on every request), `WithFields` (rename the
request attributes), `WithRequestIDHeader(name)`, `WithoutRequestAttrs`, `WithEnrichLogs(fn)` (called once per request,
before the handlers; the returned logger is the one in the context; several are applied in order; a panic in `fn`
propagates) and `WithRequestEnrichLogs(fn)` for `Handler`. The enrich function sees what is in the context when the
logging middleware runs; put authentication before it, or use `AddAttrs`. The cost is one allocation per request (the
request state, which is also the context handed on) and the logger when it is first asked for.

Count the loggers that were built with `logging.WithStats(&stats)` (a `logging.Stats`, safe for concurrent use):
`stats.LoggersBuilt()` is the number of requests that asked for their logger, so a request that logs nothing is
visible as no increase, and the figure can be exported as a metric. `WithEnrichLogs` and `WithRequestEnrichLogs` are
given the logger, so with one of them the middleware builds it for every request and the counter rises by one per
request.

<!-- example: logging ExampleWithStats -->
```go
func ExampleWithStats() {
	var stats logging.Stats

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(logging.New(logging.WithLogger(slog.New(slog.DiscardHandler)), logging.WithStats(&stats)))
	huma.Get(api, "/quiet", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
	huma.Get(api, "/noisy", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		logging.FromContext(ctx).InfoContext(ctx, "hello")

		return &struct{}{}, nil
	})

	for _, path := range []string{"/quiet", "/noisy", "/noisy"} {
		mux.ServeHTTP(
			httptest.NewRecorder(),
			httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody),
		)
	}
	fmt.Println("loggers built:", stats.LoggersBuilt())
	// Output:
	// loggers built: 2
}
```

## accesslog

One access log record per request, after the response: no context value, no request copy, no per-request logger or
closure. The state of a request (the response wrapper, the byte counter and the log record) is allocated for each
request and never reused, because the handler or the framework can still hold the writer when the request ends. The
level is checked first (a disabled level builds no record), and the attributes are typed.

<!-- example: accesslog ExampleNew -->
```go
func ExampleNew() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropNoise}))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// accesslog.New() alone logs to slog.Default().
	api.UseMiddleware(accesslog.New(accesslog.WithLogger(logger)))
	huma.Get(api, "/users", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users?secret=1", http.NoBody))
	// Output: level=INFO msg=request method=GET path=/users status=204 route=/users
}
```

The record has `method`, `path` (never the query string), `route`, `operation_id`, `status` actually sent, `duration`,
`response_size` (what was handed to the writer, the compressed size when compression runs inside), `remote_addr`,
`user_agent` and `request_id`, at Info, Warn for 4xx, Error for 5xx. `accesslog.Handler(opts...)(next)` is the form for
plain routes (the route is the `ServeMux` pattern).

Options: `WithLogger` (nil or absent means `slog.Default()`, resolved on every request), `WithFields`, `WithLevels`,
`WithClock` (the source of the duration and of the record's time, which is logged in UTC), `WithMessage`, `WithSkip(fn)` and `WithRequestSkip(fn)`, `WithAttrs(fn)` (extra attributes),
`WithHeaders(names...)` with `WithRedactedHeaders(names...)` (Authorization, cookies and API key headers are redacted by
default), `WithRequestIDHeader(name)` (the request's ID, else the same header of the response when the record is
written) and `WithRequestIDGenerator(fn)` (creates the ID when the request has none and sets it on the response), and
`WithRetainedRecords` (kept for compatibility, no effect: the attribute slices are allocated per record and never reused, so a log handler may keep the record after `Handle` returns), and `WithRecordFunc(fn)`, which replaces the record entirely with your own function, for applications that must keep an
existing log format:

<!-- example: accesslog ExampleWithRecordFunc -->
```go
func ExampleWithRecordFunc() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropNoise}))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(accesslog.New(
		accesslog.WithLogger(logger),
		accesslog.WithRecordFunc(func(ctx context.Context, l *slog.Logger, r *accesslog.Record) {
			l.LogAttrs(ctx, slog.LevelInfo, "Success",
				slog.String("request", r.Method+" "+r.RequestURI()),
				slog.Int("status", r.Status),
				slog.Int64("size", r.Size),
			)
		}),
	))
	huma.Get(api, "/ping", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ping?a=1", http.NoBody))
	// Output: level=INFO msg=Success request="GET /ping?a=1" status=204 size=0
}
```

The `*Record` your function receives is valid only during the call: use it during the call and copy what you keep (`Record.Header` and
`Record.RequestURI` read the request, call them before the function returns). `WithHeaders`, `WithAttrs`,
`WithRecordFunc` and `WithRequestIDGenerator` allocate what their feature needs, only when used. What the log handler
allocates to format the record is the handler's: `slog.JSONHandler` and `slog.TextHandler` allocate, a handler that does
not (as the tests use) shows the middleware adds none.

On adapters that stream through a callback (Fiber) the record is written when the handler returns, before the stream
ends.

### With `logging`

Install `logging` outside `accesslog` (before it in `UseMiddleware`). The record is then written to the root logger of
`logging` with its enrichers' additions, carries the attributes added with `logging.AddAttrs` and the `trace_id` and
`span_id`, and the request ID `accesslog` generated is the one the request logger shows. Installed the other way round,
or alone, each works as if the other were not there (the record has no late attributes and no trace IDs; the handler
logs have no generated request ID). The request logger learns an ID that `accesslog` generated when the handler runs,
so a logger an enricher grouped with `WithGroup` (its request attributes are bound at that point) does not show it, and
it does not see a response header a handler sets; the access record does. The two packages do not import each other.

## recovery

Turns a panic into a logged error, a marked span and a 500.

<!-- example: recovery ExampleNew -->
```go
func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// recovery.New(api) alone answers 500 in huma's error model and logs the panic.
	api.UseMiddleware(recovery.New(api,
		recovery.WithLogger(slog.New(slog.DiscardHandler)),
		recovery.WithHandler(func(ctx huma.Context, _ any) {
			ctx.SetStatus(http.StatusServiceUnavailable)
			_, _ = ctx.BodyWriter().Write([]byte("try again later"))
		}),
	))
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*struct{}, error) { panic("something broke") })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom", http.NoBody))
	fmt.Println(rec.Code, rec.Body.String())
	// Output: 503 try again later
}
```

It logs at error level through the request logger (`logging.FromContext`, so the record carries the request attributes)
with the panic value and the stack, marks the active span as error if one is still recording (OpenTelemetry API only; status code 500 is set on it only when the response had not started),
and, if nothing was written yet (a final status, a body write or a flush counts as written; an early hint does not), answers 500 in huma's error model (`huma.WriteErr`), or with your `WithHandler`; with a nil `api` and no handler it answers a plain text 500.
If the response had already started, nothing can be written over it: after the log record and the hook, the middleware raises
`http.ErrAbortHandler` (what net/http does for a handler panic), so the server closes the connection and the client sees a
truncated response and not a clean end. `http.ErrAbortHandler` itself is raised again, not swallowed. Options: `WithLogger`, `WithStack(bool)`, `WithStackSize(n)`,
`WithHandler`, `WithSkip`, `WithOnPanic`, `WithMaxValueRunes`; `recovery.Handler(opts...)` is the `net/http` form (`WithRequestHandler`, `WithRequestSkip`).

`recovery.WithOnPanic(fn)` calls `fn(ctx, recovered, responseStarted)` once for every recovered panic, after the panic was
logged and the response written, so an application can count it or raise an alert (`recovered` is the value as it was
passed to `panic`; `responseStarted` is true when the 500 could not be written; a panic in `fn` is recovered and logged;
`http.ErrAbortHandler` does not call it; it also runs when a `WithHandler` function panics). `ctx` keeps the request values but is
not cancelled when the client goes away and has no deadline. `fn` runs synchronously after the response was written, so a slow
`fn` holds the connection: count or push a metric there and hand long work to a goroutine. `recovery.WithMaxValueRunes(n)` bounds the panic value written to the log
record, to the span status and to the recorded exception: it is cut on a rune boundary after `n` runes (default 1024;
`n <= 0` means the default). A string is cut before it is copied and a `[]byte` is formatted from its first `n` bytes only; a value
of another type is formatted in full first, then cut. `tracing` bounds the panic text it records with the same default.

<!-- example: recovery ExampleWithOnPanic -->
```go
func ExampleWithOnPanic() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(recovery.New(api,
		recovery.WithLogger(slog.New(slog.DiscardHandler)),
		recovery.WithMaxValueRunes(16),
		recovery.WithOnPanic(func(_ context.Context, recovered any, responseStarted bool) {
			fmt.Println("panic:", recovered, "started:", responseStarted)
		}),
	))
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*struct{}, error) { panic("something broke") })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom", http.NoBody))
	fmt.Println(rec.Code)
	// Output:
	// panic: something broke started: false
	// 500
}
```

## compression

zstd, brotli and gzip, negotiated from `Accept-Encoding`. **`compression.New()` with no option is the recommended setup**;
the options are overrides on top of it, one thing at a time.

<!-- example: compression ExampleNew -->
```go
func ExampleNew() {
	// No option is the recommended setup: text and JSON are compressed, zstd first for JSON, then br, then gzip.
	mw, err := compression.New()
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(mw)
	huma.Get(api, "/items", func(context.Context, *struct{}) (*struct{ Body []string }, error) {
		return &struct{ Body []string }{Body: strings.Split(strings.Repeat("item ", 400), " ")}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip, br, zstd")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
	// Output: zstd Accept-Encoding
}
```

### Defaults

| Setting | Default | Why |
| --- | --- | --- |
| Preference | brotli, gzip, zstd | brotli compresses text best (about 20% smaller than gzip on JSON), gzip is understood everywhere, zstd is the last resort for clients that only offer it |
| Preference for JSON (`application/json`, `+json`) | zstd, brotli, gzip | zstd is as small as gzip level 9 at a fraction of the cost, which suits responses built per request; the rule follows a fallback preference that includes zstd |
| gzip level | 6 (the library default) | the same ratio as level 9 at a sixth of the time on JSON; level 5 is 4% bigger |
| brotli level | 5 | the knee of the curve: levels 6 to 8 do not compress better and cost up to twice as much, level 4 is 12% bigger, level 11 is 50 times slower |
| zstd level | 3 (zstd's default) | levels 1 and 3 are within 3% of each other; level 9 is 7% smaller for 35% more time and four times the memory |
| Minimum size | 1024 bytes | about one TCP segment: below it a response fits one packet whether compressed or not |
| Content types | text, JSON, XML, JavaScript, ... (`text/*`, `+json`, `+xml`, ...) | what shrinks well. Never images (but SVG), video, audio, archives, PDF, fonts (compressed already), and never `text/event-stream` (a stream must reach the client as it is written; no wildcard matches it, it is compressed only when named exactly) |

The levels come from `BenchmarkLevels` (`task bench`): a 19 KB JSON list of records and a 15 KB HTML text, median of 5 runs
on a 3-core machine. Ratio is compressed size over original; the times are relative (they vary between machines).

| Level | JSON ratio | JSON time | HTML ratio | HTML time |
| --- | --- | --- | --- | --- |
| gzip 1 | 0.159 | 102 us | 0.176 | 43 us |
| gzip 5 | 0.133 | 235 us | 0.156 | 81 us |
| **gzip 6** | **0.128** | 107 us | **0.157** | 93 us |
| gzip 9 | 0.128 | 760 us | 0.153 | 328 us |
| brotli 4 | 0.117 | 516 us | 0.160 | 226 us |
| **brotli 5** | **0.105** | 605 us | **0.146** | 278 us |
| brotli 8 | 0.105 | 465 us | 0.147 | 362 us |
| brotli 11 | 0.085 | 29.8 ms | 0.133 | 23.2 ms |
| zstd 1 | 0.120 | 49 us | 0.172 | 42 us |
| **zstd 3** | **0.117** | 56 us | **0.160** | 55 us |
| zstd 9 | 0.109 | 76 us | 0.158 | 74 us |

`DefaultConfig()` returns the fallback configuration with every field set (a new value on each call). To start from the
defaults and change one thing, pass the changed copy to `WithDefault`; the built-in rule for JSON stays with it:

<!-- example: compression ExampleDefaultConfig -->
```go
func ExampleDefaultConfig() {
	// Start from the defaults and change one thing: compress smaller bodies too.
	cfg := compression.DefaultConfig()
	cfg.MinSize = 16
	mw, err := compression.New(compression.WithDefault(cfg))
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(mw)
	huma.Get(api, "/items", func(context.Context, *struct{}) (*struct{ Body []string }, error) {
		return &struct{ Body []string }{Body: strings.Split(strings.Repeat("item ", 10), " ")}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip, zstd")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Header().Get("Content-Encoding")) // JSON keeps preferring zstd
	// Output: zstd
}
```

### Your own configuration

<!-- example: compression ExampleWithSkipPathPrefixes -->
```go
func ExampleWithSkipPathPrefixes() {
	mw, err := compression.New(
		compression.WithDefault(compression.Config{MinSize: 1}), // compress even tiny bodies here
		compression.WithContentType("text/html", compression.Config{
			Preference: []compression.Encoding{compression.Gzip, compression.Brotli},
			Levels:     compression.Levels{Gzip: new(9)},
		}),
		compression.WithSkipPathPrefixes("/metrics"),
	)
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(mw)
	huma.Get(api, "/items", func(context.Context, *struct{}) (*struct{ Body []string }, error) {
		return &struct{ Body []string }{Body: []string{"a"}}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items", http.NoBody)
	req.Header.Set("Accept-Encoding", "gzip, br, zstd")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
	// Output: zstd Accept-Encoding
}
```

The client's quality values come first (`q=0` excludes, `*` and `identity` are understood; a header split over several
lines is read as one list); the server preference breaks ties.

Configuration is one fallback `Config` (`WithDefault`) plus optional per-content-type configs (`WithContentType`). A
`Config` has `Preference` (order), `Levels` (`compression.Levels{Gzip, Brotli, Zstd}`, each a pointer written with `new(n)`, so that level 0 is selectable: gzip -2 to 9, brotli 0 to 11, zstd 1 to 22; nil keeps the default), `MinSize`
(1024 by default) and `Disabled`; a content type's config inherits what it leaves at the zero value. The entry for a
response is the most specific match: exact (`application/json`), then suffix (`+json`, the longest), then wildcard
(`text/*`, the longest; `*/*` last), then the default. An entry also makes its type compressible. Encoders (1 to 2 MB each) are reused
through a store keyed by encoding and level: see "Encoder reuse" below. Invalid configuration is an error from `New`.

Other options: `WithContentTypes(patterns...)` (the allow-list, replacing the default one), `WithSkipPathPrefixes`,
`WithSkipPathPatterns`, `WithOnlyPathPrefixes`, `WithSkipOperations`, `WithSkip(fn)`. Images other than SVG, video, audio,
archives, PDF and fonts are never compressed.

Headers: `Content-Encoding` is set; `Content-Length` is not sent for a compressed body; `Vary: Accept-Encoding` is
appended to the handler's `Vary` (once) on every response that could be compressed, including those that are not
because the client accepts nothing; no compression for HEAD, 204, 304, 206, an answer with `Content-Range`, an existing
`Content-Encoding` or `Cache-Control: no-transform`; `103 Early Hints` are sent at once. Only the first 1 KiB of the
`Accept-Encoding` of a request is read (a real one is a few dozen bytes; the lines after the first are joined in order
until that bound), so a client cannot make the work of a request grow with the header it sends.

**BREACH.** Compressing a response that mixes a secret (a CSRF token, a session value) with text the client chooses
lets an observer of the encrypted traffic guess the secret from the size of the answer. Skip compression for such a
route with `WithSkipPathPrefixes`, `WithSkipPathPatterns`, `WithSkipOperations` or `WithSkip(fn)`, or for one response
by setting `Cache-Control: no-transform` in the handler (it stays on the response, as the HTTP semantics say it
means).

**ETag.** A strong ETag promises identical bytes, and the compressed body has different bytes than the uncompressed one,
so the tag is marked weak (`W/"..."`). Conditional requests (`If-None-Match`) keep working, because they compare weakly.

Streaming: `text/event-stream` is not compressed by default and flushes pass straight through. A compressible response
that flushes before reaching the minimum size is compressed from that point and the encoder is flushed with it.
Adapters that stream through a callback (Fiber) are supported: the decision and the headers come before the stream.

Limits: a `huma.Context` cannot read response headers, so only headers set through the context handed down are seen,
not those set earlier by an outer middleware. HEAD responses are not compressed, so their `Content-Encoding` differs
from the GET.

**Encoder reuse.** A gzip, brotli or zstd encoder is 1 to 2 MB, so building one for each response made a compressed
response 4 to 11 times slower. Encoders are reused, only for the same encoding and level, and only where nothing can
reach one after it is given back: no handler, callback or framework object ever holds an encoder, only the response
wrapper does, and the wrapper takes a lock for every write, flush and for the end of the request. When the request
ends, the middleware closes the encoder, drops the wrapper's reference to it and only then gives it back, reset so it
holds neither the connection nor a byte of the stream; a handler that kept the writer and writes later gets
`io.ErrClosedPipe`, and a write in progress at that moment finishes first. After a panic, a write error, a hijacked
connection or a failed close the encoder is dropped, not given back. The tests inject the store, hand the same encoder to two
responses and compare the second, byte for byte, with the output of a new encoder.

## cleanpath

`cleanpath.Handler(opts...) func(http.Handler) http.Handler` cleans the path before the router sees it.

<!-- example: cleanpath ExampleHandler -->
```go
func ExampleHandler() {
	var seen string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin", func(_ http.ResponseWriter, r *http.Request) { seen = r.URL.Path })
	// Outermost: every layer behind it sees the cleaned path.
	handler := cleanpath.Handler()(mux)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(
		rec,
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/public/../admin", http.NoBody),
	)
	fmt.Println(rec.Code, seen)
	// Output: 200 /admin
}
```

Collapses repeated slashes and resolves `.` and `..` (never above the root) with the `path.Clean` rules that `net/http`
applies. It works on the escaped path: `%2F` is data and stays inside its segment, while `%2e` and `%2E` count as dots,
so `/a/%2e%2e/b` is `/b`; this is the safe behaviour, because a path-based access rule that sees the encoded dots as a
harmless name while the router resolves them is bypassed by exactly that difference. Modes: `Rewrite` (default; served
on a shallow copy whose `URL.Path`, `URL.RawPath` and `RequestURI` are all the cleaned path, query kept), `Redirect` (301
for GET and HEAD, 308 otherwise, query kept) and `Reject` (404, or `WithRejectHandler`). `WithTrailingSlash(KeepSlash |
StripSlash | AddSlash)` must match how the router registers its routes (with `StripSlash` in front of a `ServeMux` that has only
a `/docs/` subtree pattern, `/docs/` becomes `/docs`, which the mux redirects back: a loop). `WithSkip(fn)`; `CONNECT` and
`OPTIONS *` are untouched. An already clean path costs no allocation.

`cleanpath.Clean(escapedPath, trailingSlash)` is the cleaning step the middleware applies to the requests it cleans (with
the same trailing slash policy; skipped requests, `CONNECT`, `OPTIONS *` and opaque URLs are left alone), for code that has
to agree with it (a filter or an access rule that sees the path before the middleware does): it works on the escaped
path, treats `%2e` and `%2E` as dots, keeps `%2f` as data, percent-encodes a raw backslash (`%5C`, so a result is never scheme-relative), gives an empty path `/`, and returns its argument without
allocating when it is already clean.

<!-- example: cleanpath ExampleClean -->
```go
func ExampleClean() {
	fmt.Println(cleanpath.Clean("/public/%2e%2e/admin", cleanpath.KeepSlash))
	fmt.Println(cleanpath.Clean("/a//b/./c/", cleanpath.StripSlash))
	fmt.Println(cleanpath.Clean("/a%2fb/..", cleanpath.KeepSlash))
	// Output:
	// /admin
	// /a/b/c
	// /
}
```

## metrics

`metrics.Handler(reg, opts...) (func(http.Handler) http.Handler, error)` counts and times the requests for Prometheus.
It registers its collectors with the registerer you pass (never the default registry; a nil one is an error, and so is
registering twice), so share the one middleware between your servers.

<!-- example: metrics ExampleHandler -->
```go
func ExampleHandler() {
	reg := prometheus.NewRegistry()

	mw, err := metrics.Handler(reg, metrics.WithSubsystem("api"))
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	// the mux sets the pattern of the request: mw wraps it, so it sees the route that served the request
	handler := mw(mux)
	handler.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items/42", http.NoBody))

	families, _ := reg.Gather()
	for _, family := range families {
		if family.GetName() == "api_requests_total" {
			for _, l := range family.GetMetric()[0].GetLabel() {
				fmt.Printf("%s=%s ", l.GetName(), l.GetValue())
			}
		}
	}

	fmt.Println()
	// Output: code=200 host=example.com method=GET url=/items/:id
}
```

Series: `requests_total`, `request_duration_seconds`, `response_size_bytes` and `request_size_bytes`, with the labels
`code`, `method`, `host` and `url` (`WithNamespace` and `WithSubsystem` put a prefix in front of the names;
`WithHistogramOpts` changes the histograms, for the buckets or native histograms (`Handler` returns `ErrHistogramOpts` for options the client refuses); `WithClock` is for tests).

- The `url` label is the route of the mux, not the path: parameters are written `:name`, a rest-of-path parameter `*`
  (`metrics.RoutePattern` gives it for a request). A request that no route served has the one value
  `metrics.UnmatchedLabel` (`unmatched`), whatever its path.
- **Internet-facing defaults.** Everything a client chooses is bounded, and the defaults are the ones that are safe on
  the public internet; the looser behaviour is an option. `method` is one of the nine standard methods or `other`;
  `code` is the status the server sent, 100 to 999, any other number is `other`; `url` is the route pattern or
  `unmatched`; `host` is folded before it takes a slot (ASCII lower case, one trailing dot dropped, the port kept: `Example.COM`,
  `example.com` and `example.com.` are one host, `example.com:8080` another), repaired to UTF-8, at most 256 bytes
  (`other` past that), and the first 64 distinct hosts of served requests (status below 400; a refused request takes
  no slot) get a value, the rest are `other`. The series of each metric are at most codes x 10 methods x 65 hosts x
  (patterns + 1) urls (at most 1024 patterns are kept, a pattern past that is `other`). Pass `metrics.WithHosts("api.example.com", ...)` on a server on the internet: only the named hosts
  get a value, every other host is `other`, and no host a client sends takes a slot, so the 64 slots can not be filled
  before your real hosts arrive (then hosts x methods x urls with the number of named hosts plus one).
  `metrics.WithUnmatchedPaths()` labels a request that no route served by its path instead (the first 64 distinct paths of
  served requests, then `other`; the cost is hosts x paths x methods series, and the slots go to whoever comes first), to
  keep the output of a consumer that has always labelled by path.
- A panic after the connection was hijacked (a websocket upgrade) is not counted: no status was sent. A hijack that
  ends normally is counted as a 200.
- A request that ends by a panic is counted when the response had started (with the status that was sent), not when it
  had sent nothing; the panic goes on.
- The response writer is wrapped so that `Flush`, `Hijack`, `ReadFrom`, `WriteString` and the write deadline keep working
  (streams and websockets pass through it). The one allocation per request is the wrapper.
- Importing this package links the Prometheus client; importing the others does not.

## etag

`etag.BodyTag(body)` is a strong tag (the length and the SHA-1 of the body), `etag.Matches(ifNoneMatch, tag)` and
`etag.MatchesAny(lines, tag)` compare it with the `If-None-Match` lines of a request by the weak comparison of RFC 9110
(`*`, `W/`, comma separated lists, several lines).

<!-- example: etag ExampleBodyTag -->
```go
func ExampleBodyTag() {
	body := []byte("hello\n")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := etag.BodyTag(body)
		w.Header().Set("ETag", tag)

		if etag.MatchesAny(r.Header.Values("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)

			return
		}

		_, _ = w.Write(body)
	})

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))
	fmt.Println(first.Code, first.Header().Get("ETag"))

	again := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	again.Header.Set("If-None-Match", first.Header().Get("ETag"))

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, again)
	fmt.Println(second.Code, second.Body.Len())
	// Output:
	// 200 "6-f572d396fae9206628714fb2ce00f72e94f2258f"
	// 304 0
}
```

Register `etag.Validator()` in the operation, or after the compression middleware: a tag that an outer middleware sets is not
seen by compression, so it stays strong on compressed bytes.

For a huma operation whose handler knows the tag before it builds the answer, add `etag.Validator()` (it returns the
middleware and an error for invalid options) and call `etag.Revalidate(ctx, tag)` in the handler: it reports whether the
request holds the tag, and the middleware sends the `ETag` header with a 200 or a 304 only and drops any body written to
a 304. `etag.NewPolicy(opts...)` gives a `Policy` whose `Serve` method is the same for a middleware that has already
derived the context of the request.

**Internet-facing defaults.** Only a GET or a HEAD request can hold a tag (RFC 9110 section 13.1.2: for any other method
`If-None-Match` is a precondition on a change of state, not a cache validator, and a 304 could make a PUT skip its work):
for any other method `Revalidate` names the tag and reports false. A server that serves read-style POST routes with
an ETag (a query with a body) names the methods itself:
`etag.Validator(etag.WithMethods(http.MethodGet, http.MethodHead, http.MethodPost))`. The list is exactly the methods that
can take a 304; an empty list or a token that is not a standard upper case method is `etag.ErrMethods` at construction.

<!-- example: etag ExampleValidator -->
```go
func ExampleValidator() {
	// document is the output of the operation: the status the handler chooses and the body it builds.
	type document struct {
		Body struct {
			Name string `json:"name"`
		}
		Status int
	}

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

	// the validator lets GET and HEAD take a 304; etag.WithMethods names others (see the package documentation)
	validator, err := etag.Validator()
	if err != nil {
		panic(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "get-doc", Method: http.MethodGet, Path: "/doc",
		Middlewares: huma.Middlewares{validator},
	}, func(ctx context.Context, _ *struct{}) (*document, error) {
		if etag.Revalidate(ctx, `"v1"`) {
			return &document{Status: http.StatusNotModified}, nil
		}

		out := &document{Status: http.StatusOK}
		out.Body.Name = "built"

		return out, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/doc", http.NoBody)
	req.Header.Set("If-None-Match", `"v1"`)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Header().Get("ETag"))
	// Output: 304 "v1"
}
```

## cors

CORS for a server on the public internet, after the Fetch standard. With no option it grants nothing: no
`Access-Control-Allow-Origin` is sent and every request passes through untouched. Access is explicit:

- `cors.WithOrigins(...)`: the origins that may read the answers, exact matches (`scheme://host[:port]`; the scheme and
  host are lower cased and a default port is dropped). The request `Origin` must equal an entry byte for byte, and what is
  written back is the configured text, never the request's. There are no patterns and no suffix matches. An origin
  is accepted only in the form a browser sends for itself, so that it can match: `https://127.0.0.1.`, `http://127.1`,
  `https://0x7f.0.0.1` and `https://[::ffff:1.2.3.4]` are `ErrOrigin` (write `https://[::ffff:102:304]` for the last one);
  a DNS name keeps its trailing dot (`https://example.com.` is another origin than `https://example.com`).
- `cors.WithAnyOrigin()`: `Access-Control-Allow-Origin: *`, for a public API with no credentials.
- `cors.WithCredentials()`: allows cookies. It needs a list of origins: with `*`, with the origin `null` or with
  `WithAnyHeader`, `New` and `Handler` return an error (`*` never becomes a reflection of the origin).
- `cors.WithMethods`, `WithHeaders`, `WithAnyHeader`, `WithExposeHeaders`, `WithMaxAge`: the preflight answer. Defaults:
  GET, HEAD and POST, no extra request headers, `Access-Control-Max-Age` 10 minutes (at most 24 hours).

A preflight (`OPTIONS` with `Access-Control-Request-Method` and an `Origin`) is always answered by the middleware and never
reaches the handler: 204 with the grant when the origin, method and headers are allowed, else 403 with no CORS header. At
most 64 requested header names and 4096 bytes are read; more is refused, not cut, and so is a preflight with more than one
`Access-Control-Request-Headers` line. Every `Access-Control-*` header that an outer middleware set before the preflight
is removed, so the answer is the policy's alone. `Vary: Origin` is added to every
response (also when the origin is refused), and the preflight adds `Access-Control-Request-Method` and
`Access-Control-Request-Headers`. Private Network Access is never granted. Names and origins are validated at
construction (a CR, LF or any byte outside a header token is an error).

<!-- example: cors ExampleHandler -->
```go
func ExampleHandler() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })

	// Nothing is granted by default: every origin that may read the answers is named.
	mw, err := cors.Handler(
		cors.WithOrigins("https://app.example.com"),
		cors.WithHeaders("Content-Type"),
	)
	if err != nil {
		panic(err)
	}

	// Around the router, so that it answers the preflight request of every route.
	h := mw(mux)

	pre := httptest.NewRequestWithContext(context.Background(), http.MethodOptions, "/hello", http.NoBody)
	pre.Header.Set("Origin", "https://app.example.com")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	pre.Header.Set("Access-Control-Request-Headers", "content-type")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pre)
	fmt.Println(
		rec.Code,
		rec.Header().Get("Access-Control-Allow-Origin"),
		rec.Header().Get("Access-Control-Allow-Headers"),
	)

	get := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody)
	get.Header.Set("Origin", "https://evil.example")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, get)
	fmt.Println(rec.Code, rec.Header().Get("Access-Control-Allow-Origin") == "", rec.Header().Get("Vary"))
	// Output:
	// 204 https://app.example.com content-type
	// 200 true Origin
}
```

The huma form (`cors.New`) is the same policy, but a router that has no `OPTIONS` route refuses the preflight before huma
runs, so use `Handler` around the router when browsers call from other origins.

<!-- example: cors ExampleNew -->
```go
func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

	// A public API with no credentials may say that every origin can read it.
	mw, err := cors.New(cors.WithAnyOrigin())
	if err != nil {
		panic(err)
	}

	api.UseMiddleware(mw)
	huma.Get(api, "/hello", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody)
	req.Header.Set("Origin", "https://any.example")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	// Output: 204 *
}
```

The CORS headers belong to the middleware: they are written when the response headers are sent, after the handler, and
the handler can not wipe the `Vary: Origin` (a `Header().Set("Vary", ...)` keeps it), nor set an `Access-Control-*`
header of its own (the `net/http` form removes it in any case of the name, the huma form drops the write). A request with
more than one `Origin` line is never allowed, and no header value is shared between responses, so nothing a handler
writes into a header reaches another request. Ownership covers what runs inside CORS: an `Access-Control-*` header that a
middleware outside it already set is not removed by the huma form, nor from a refused preflight, so keep CORS outermost. With
no option the middleware passes requests through untouched and owns nothing: a handler can then send its own grant.

Order: put CORS (and `nosniff`) outside everything that can answer on its own, so that the 401 of an authentication layer,
a 304, a 429, a router 404 and the 500 of a recovered panic carry the headers (a browser hides the status of an answer
without them): `nosniff`, `cors`, then metrics, logging, recovery and the rest. A recovery placed outside CORS gives the 500 the headers
the response had when the request reached it, so that 500 carries `nosniff` (the recovery writes it) but no CORS grant.

## nosniff

`nosniff.Handler()` (around the router) and `nosniff.New()` (huma) set `X-Content-Type-Options: nosniff` on every
response, never twice, written when the headers are sent: a handler can not turn it off by setting another value or
deleting it (in the huma form its write is dropped). It costs one allocation per request in the `net/http` form and two in the huma form, and is the only header the
package sets.

<!-- example: nosniff ExampleHandler -->
```go
func ExampleHandler() {
	// around the router, so that the 404 and the 405 of the router carry the header too
	h := nosniff.Handler()(http.NotFoundHandler())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))
	fmt.Println(rec.Code, rec.Header().Get("X-Content-Type-Options"))
	// Output: 404 nosniff
}
```

## All together

```go
package main

import (
	"log/slog"
	"net/http"
	"os"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/cleanpath"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

	compress, err := compression.New() // returns an error for an invalid option
	if err != nil {
		panic(err)
	}
	// The first middleware is the outermost one.
	api.UseMiddleware(
		tracing.New(),
		logging.New(logging.WithLogger(logger)),
		accesslog.New(accesslog.WithLogger(logger)),
		recovery.New(api),
		compress,
	)

	// ... register operations ...

	// cleanpath goes in front of the router, outside of everything else.
	srv := &http.Server{Addr: ":8080", Handler: cleanpath.Handler()(mux)}
	_ = srv.ListenAndServe()
}
```

### Order

`cleanpath` (outermost, `net/http`) then `tracing`, `logging`, `accesslog`, `recovery`, `compression` (huma, outermost first).

- **cleanpath first**: every later layer, including path based access rules, sees the same cleaned path, so
  `/public/../admin` cannot slip past a rule that matches `/admin`. Requests that never reach huma (404, 405, raw
  `net/http` routes) are cleaned too.
- **tracing before logging**: the span exists when logging reads the trace and span IDs, and the span covers the whole
  request.
- **logging before accesslog**: the access record carries what the request logger knows (enrichment, `AddAttrs`, trace
  and span IDs). **accesslog before recovery**: the recovered panic is logged with the request attributes, and the
  access log records the 500 that recovery wrote.
- **recovery inside tracing and logging, outside the handlers**: it recovers before the panic crosses them. What each
  combination records:
  - recovery inside tracing (above): recovery marks the span (exception `*recovery.PanicError`), writes the 500, and
    tracing and its metrics see the 500 as a normal response;
  - recovery outside tracing: tracing records the panic on the span first (exception `*tracing.PanicError`, status 500
    when the response had not started, the 500 then also in the metrics of the huma form) and raises it again;
    recovery logs it and answers; the span is not marked twice;
  - recovery outside accesslog: the panic crosses it, and no access log record is written for that request.
- **compression innermost**: it wraps the handler's response, and everything outside it sees the final status and the
  bytes actually sent (`accesslog` counts the compressed size).
- **authentication**: before `logging` when the logs should carry the user, or call `logging.AddAttrs(ctx, ...)` once the
  user is known.

## Performance

What each middleware adds to a request, measured against the same API without it (`bare/*`: huma on `net/http`, 5
allocations and about 440 ns per request, which is huma's own). The numbers are from `BenchmarkPerf` in `middleware/`
(`task bench`): test binaries built once for v0.1.0 and for v0.3.0, run alternately on two pinned cores, one CPU,
10 runs each, medians below (`benchstat` on the same runs says every difference marked here is significant). The bare
rows differ by about 4% between the two binaries (the same huma code): read the ns column with that offset, the
allocation columns are exact.

The table was measured on v0.3.0, which pooled the objects that are handed to handlers. v0.3.1 pools nothing that a
handler, a callback or the framework can hold, so the rows of `accesslog`, `recovery`, `tracing` and `compression` (when
it touches the response) allocate more than shown: the per-middleware numbers below are the current ones.

| Case | v0.1.0 | v0.3.0 | ns | allocs v0.1.0 | allocs v0.3.0 | B/op v0.1.0 | B/op v0.3.0 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `bare/tiny` | 426 ns | 447 ns | +5% | 5 | 5 | 144 | 144 |
| `bare/big` | 428 ns | 443 ns | +4% | 5 | 5 | 144 | 144 |
| `bare/encoded` | 544 ns | 567 ns | +4% | 7 | 7 | 160 | 160 |
| `tracing/disabled` | 436 ns | 462 ns | +6% | 5 | 5 | 144 | 144 |
| `tracing/filtered` | 443 ns | 473 ns | +7% | 5 | 5 | 144 | 144 |
| `tracing/enabled-noop` | 4.81 µs | 4.92 µs | +2% | 37 | 37 | 3616 | 3616 |
| `tracing/recording` | 6.61 µs | 6.76 µs | +2% | 41 | 41 | 6913 | 6913 |
| `accesslog/info-nop-handler` | 1.61 µs | 994 ns | -38% | 12 | 5 | 960 | 144 |
| `accesslog/info-json` | 2.83 µs | 1.99 µs | -30% | 12 | 5 | 960 | 144 |
| `accesslog/level-off` | 957 ns | 725 ns | -24% | 9 | 5 | 512 | 144 |
| `accesslog/skipped` | 819 ns | 609 ns | -26% | 9 | 5 | 512 | 144 |
| `accesslog/net-http-info-nop-handler` | 1.92 µs | 977 ns | -49% | 16 | 5 | 1312 | 144 |
| `accesslog/net-http-info-json` | 3.12 µs | 1.98 µs | -37% | 16 | 5 | 1312 | 144 |
| `accesslog/net-http-level-off` | 1.30 µs | 742 ns | -43% | 13 | 5 | 896 | 144 |
| `logging/request-state` | 814 ns | 661 ns | -19% | 9 | 6 | 512 | 496 |
| `logging/net-http-request-state` | 1.05 µs | 759 ns | -28% | 12 | 7 | 880 | 816 |
| `logging+accesslog/info-nop-handler` | 1.61 µs | 1.24 µs | -23% | 12 | 6 | 960 | 496 |
| `logging+accesslog/info-json` | 2.84 µs | 2.45 µs | -13% | 12 | 6 | 960 | 496 |
| `recovery/no-panic` | 487 ns | 508 ns | +4% | 6 | 5 | 192 | 144 |
| `compression/not-accepted` | 860 ns | 757 ns | -12% | 7 | 6 | 384 | 160 |
| `compression/not-compressible` | 859 ns | 612 ns | -29% | 9 | 5 | 416 | 144 |
| `compression/below-min` | 1.02 µs | 754 ns | -26% | 10 | 6 | 432 | 160 |
| `compression/skipped` | 445 ns | 471 ns | +6% | 5 | 5 | 144 | 144 |
| `compression/gzip-2k` | 10.65 µs | 10.29 µs | -3% | 11 | 7 | 512 | 238 |
| `compression/gzip-20k` | 53.32 µs | 53.06 µs | -0% | 11 | 7 | 771 | 497 |
| `compression/brotli-20k` | 28.20 µs | 30.95 µs | +10% | 11 | 7 | 686 | 430 |
| `compression/zstd-20k` | 11.10 µs | 10.90 µs | -2% | 11 | 7 | 559 | 284 |
| `compression/stream-gzip` | 28.87 µs | 28.28 µs | -2% | 11 | 7 | 602 | 326 |
| `compression/stream-passthrough` | 905 ns | 757 ns | -16% | 7 | 6 | 352 | 128 |
| `bare/stream` | 456 ns | 467 ns | +2% | 5 | 5 | 112 | 112 |
| `cleanpath/clean` | 468 ns | 501 ns | +7% | 5 | 5 | 144 | 144 |
| `cleanpath/encoded-clean` | 618 ns | 621 ns | +1% | 8 | 7 | 168 | 160 |
| `cleanpath/rewrite` | 860 ns | 769 ns | -11% | 9 | 7 | 664 | 600 |
| `chain/tiny` | 9.36 µs | 8.74 µs | -7% | 50 | 39 | 4769 | 3986 |
| `chain/big-gzip` | 64.52 µs | 63.74 µs | -1% | 51 | 40 | 5137 | 4354 |
| `chain/big-zstd` | 21.74 µs | 20.97 µs | -4% | 51 | 40 | 4987 | 4196 |
| `chain-tracing-off/tiny` | 3.71 µs | 3.06 µs | -18% | 18 | 7 | 1296 | 512 |

How to read it, per middleware (allocations on top of `bare`):

- `accesslog` adds 1 allocation in both forms when its level is off or the request is skipped (the state of the
  request), and 2 when the record is written (that state and the attribute array of the record), pinned by `TestAllocs`;
  `slog.JSONHandler` and `slog.TextHandler` allocate when they format, that is theirs. v0.1.0's access log added 4 to
  11 per request.
- `logging` adds 1: the request state, which is also the context handed on (the logger is made when first asked for, +1).
- `recovery` adds 1 when nothing panics: the guard handed to the handler.
- `compression` adds 0 when the request is skipped, 2 when the response is not compressible (the response wrapper and
  its header callback), 3 when the client accepts nothing (and `Vary` is added), 5 for a body below the minimum size
  (the buffer too) and 4 for a compressed response (the wrapper and its callback, `Vary` and `Content-Encoding`; the
  encoder comes from the store of free encoders, so a compressed response costs about 27 µs and 10 kB with gzip on one CPU (`BenchmarkGzip -cpu 1`; a little more when a
  garbage collection has emptied the pool), not the 1 to 2 MB of a new encoder).
- `cleanpath` adds 0 on a clean path, including an encoded one, and 2 on a rewrite (the request copy and the new path).
- `tracing` adds 0 when disabled or filtered. An enabled `New` adds 20 on a request that is not sampled and 28 on a
  recorded one, mostly the OpenTelemetry SDK's own. `Handler` with the sampler never sampling and the metrics off
  (`WithoutMetrics()`) adds 11 over the bare handler (12 in all): the response writer is not wrapped then.

Nothing that a handler, a callback or the framework can hold is pooled: the response wrapper, the guard and the view
are made for each request. The one pool kept is the compression encoder, which no handler can reach (see "Encoder
reuse" under `compression`); `-race` tests run requests in parallel and keep writers after the request.
The allocation pins skip under the race detector and run in `task allocs`
(also in CI).

## Upgrading from v0.1.0

`logging` was split: it keeps the request logger, and the access log is the new `accesslog` package. Nothing is
deprecated, the access log options are gone from `logging`.

| v0.1.0 | Now |
| --- | --- |
| `logging.New(opts...)`: logger and access log | `logging.New(...)` and `accesslog.New(...)`, in this order |
| `logging.Handler(next, opts...)` | `logging.Handler(accesslog.Handler(accessOpts...)(next), logOpts...)` |
| `WithLogger`, `WithRequestIDHeader` | the same in both packages (`logging`: the `request_id` of its logger; `accesslog`: the record) |
| `WithEnrichLogs`, `WithRequestEnrichLogs`, `WithoutRequestAttrs`, `FromContext`, `NewContext`, `AddAttrs` | unchanged, in `logging` |
| `WithFields(Fields)` | `logging.WithFields` for `Method`, `Route`, `OperationID`, `RequestID`, `TraceID`, `SpanID`; `accesslog.WithFields` for the names of the record |
| `WithLevels`, `Levels`, `DefaultLevels`, `DefaultFields`, `WithClock`, `WithMessage`, `WithHeaders`, `WithRedactedHeaders`, `WithRequestIDGenerator` | the same names in `accesslog` |
| `WithSkip`, `WithRequestSkip` | the same names in `accesslog` (they skip the record) |
| `WithAccessAttrs(func(Record) []slog.Attr)` | `accesslog.WithAttrs(func(*Record) []slog.Attr)` |
| `WithAccessLogFunc(func(ctx, *slog.Logger, Record))` | `accesslog.WithRecordFunc(func(ctx, *slog.Logger, *Record))`: the `*Record` is valid only during the call, copy what you keep |
| `WithoutAccessLog` | do not install `accesslog` |
| `logging.Record` | `accesslog.Record` (a pointer) |

Behaviour: the access record carries the enrichers' additions, the `AddAttrs` attributes and the trace IDs only when
`logging` is installed outside `accesslog`. A request ID that `accesslog` generated is shown by the request logger only
then too, and the request logger no longer follows a response header that a handler sets (the access record does). In `compression`, a wildcard (`text/*`, `*/*`) no longer matches `text/event-stream`: only its exact name does.

## Development

Tasks use [Task](https://taskfile.dev): `task` lists them. `task lint`, `task test`, `task coverage` (fails below 100%),
`task bench`, `task fuzz`, `task tidy-check`, `task vulncheck`. The rules for contributors are in
[AGENTS.md](AGENTS.md).

## Releasing

A release is cut by running the `Release` workflow, see [docs/releasing.md](docs/releasing.md).

## License

MIT, see [LICENSE](LICENSE).
