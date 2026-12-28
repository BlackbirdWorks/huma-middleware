# huma-middleware

Router-agnostic middleware for [Huma v2](https://github.com/danielgtaylor/huma). Each middleware lives in its own package so you only pull in the dependencies you actually use.

[![Go Reference](https://pkg.go.dev/badge/github.com/blackbirdworks/huma-middleware.svg)](https://pkg.go.dev/github.com/blackbirdworks/huma-middleware)

## Packages

| Package | Kind | Summary |
| --- | --- | --- |
| `middleware/cleanpath` | `net/http` | Normalizes request paths (`//a/../b` to `/b`) before routing |
| `middleware/tracing` | Huma & `net/http` | OpenTelemetry server spans and HTTP duration metrics without `otelhttp` overhead |
| `middleware/logging` | Huma & `net/http` | Request-scoped `log/slog` logger stored in context with attribute enrichment |
| `middleware/accesslog` | Huma & `net/http` | One structured access log record per request |
| `middleware/recovery` | Huma & `net/http` | Recovers panics, logs stack traces, marks spans as error, and answers `500` |
| `middleware/compression` | Huma | Response compression supporting `zstd`, `brotli`, and `gzip` |
| `middleware/metrics` | `net/http` | Prometheus request count, duration, and payload size metrics by route |
| `middleware/etag` | Helpers & Huma | Strong body ETags, RFC 9110 `If-None-Match` matching, and `304` validation |
| `middleware/cors` | Huma & `net/http` | Explicit-origin CORS (deny by default) with safe preflight responses |
| `middleware/nosniff` | Huma & `net/http` | Adds `X-Content-Type-Options: nosniff` to every response |

## Install

```shell
go get github.com/blackbirdworks/huma-middleware
```

## Quick Start

Install middleware in this order so panics are logged with status `500`, access logs see compressed response sizes, and paths are normalized before the router matches:

```go
mux := http.NewServeMux()
api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

compress, err := compression.New()
if err != nil {
    log.Fatal(err)
}

api.UseMiddleware(
    tracing.New(tracing.WithSkipPaths("/healthz")),
    logging.New(),
    accesslog.New(),
    recovery.New(api),
    compress,
    nosniff.New(),
)

handler := cleanpath.Handler()(mux)
```

For plain `net/http` routes outside Huma, wrap the router with the matching `Handler` helpers (`tracing.Handler`, `logging.Handler`, `accesslog.Handler`, `recovery.Handler`, `metrics.Handler`, `cors.Handler`, `nosniff.Handler`).

## Usage Examples

### tracing

Creates OpenTelemetry server spans (`METHOD /route/{template}`) and records `http.server.request.duration` without wrapping requests in `otelhttp`. Pass `WithTrustedCaller()` only behind a trusted reverse proxy.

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

### logging

Puts a request-scoped `log/slog` logger carrying `method`, `route`, `operation_id`, `request_id`, and trace IDs into context. Retrieve it in handlers with `logging.FromContext(ctx)` or enrich later with `logging.AddAttrs(ctx, ...)`.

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

### accesslog

Emits one structured access log line per request. Install it inside `logging` so the record inherits enriched attributes, request IDs, and trace correlation.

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

### recovery

Catches handler panics, logs stack traces, marks the active span as error, and replies with HTTP `500` when headers have not yet been sent.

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

### compression

Negotiates `zstd`, `brotli`, or `gzip` encoding based on `Accept-Encoding`, skips responses below `MinSize` (default `1024` bytes), and leaves `text/event-stream` and pre-compressed media untouched.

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

### cleanpath

Plain `net/http` middleware placed in front of the router so duplicate slashes and dot segments are normalized before route matching runs.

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

### metrics

Registers Prometheus `requests_total`, `request_duration_seconds`, `request_size_bytes`, and `response_size_bytes` on the registerer you pass, labeling `url` by route pattern with internet-safe cardinality bounds.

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

### etag

Builds strong body ETags and handles RFC 9110 weak `If-None-Match` validation for `GET` and `HEAD` operations.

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

### cors

Denies cross-origin access by default until you specify allowed origins explicitly.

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

### nosniff

Sets `X-Content-Type-Options: nosniff` on every response.

<!-- example: nosniff ExampleNew -->
```go
func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(nosniff.New())
	huma.Get(api, "/hello", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody))
	fmt.Println(rec.Code, rec.Header().Get("X-Content-Type-Options"))
	// Output: 204 nosniff
}
```

## Deep Dive & Migration

See [ARCHITECTURE.md](ARCHITECTURE.md) for:

- Why `tracing` avoids `otelhttp` (with `benchstat` comparisons and differential tests)
- Security and trust defaults (`WithTrustedCaller`, cardinality bounds, `GET`/`HEAD` ETag preconditions, CORS)
- Panic handling and encoder pooling invariants
- Allocation budgets and benchmark tables
- Upgrading from `v0.1.0`

## Development

Tasks use [Task](https://taskfile.dev): `task lint`, `task test`, `task coverage` (100% statement coverage required), `task allocs`, `task bench`, `task fuzz`, and `task vulncheck`.

Contributor rules live in [AGENTS.md](AGENTS.md). Releases are documented in [docs/releasing.md](docs/releasing.md).

## License

MIT — see [LICENSE](LICENSE).
