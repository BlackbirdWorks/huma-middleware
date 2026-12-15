package middleware_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/cors"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
)

const corsApp = "https://app.example.com"

type corsDoc struct {
	Body struct {
		Items []string `json:"items"`
	}
	Status int
}

// corsStack builds the recommended chain with CORS and nosniff outermost: form "http" puts them around the router (with
// metrics), form "huma" makes them the first huma middleware.
func corsStack(t *testing.T, mk func() (http.Handler, huma.API), form string) http.Handler {
	t.Helper()

	router, api := mk()
	cm, err := cors.New(cors.WithOrigins(corsApp), cors.WithExposeHeaders("ETag"))
	require.NoError(t, err)
	compress, err := compression.New(compression.WithDefault(compression.Config{MinSize: 1}))
	require.NoError(t, err)
	validator, err := etag.Validator()
	require.NoError(t, err)

	auth := func(ctx huma.Context, _ func(huma.Context)) { ctx.SetStatus(http.StatusUnauthorized) }
	rec := recovery.New(api, recovery.WithLogger(slog.New(slog.DiscardHandler)))

	switch form {
	case formHuma:
		api.UseMiddleware(nosniff.New(), cm, rec, compress)
	case formHumaInner:
		// not the recommended order: the recovery is outside the two middlewares
		api.UseMiddleware(rec, compress, nosniff.New(), cm)
	default:
		api.UseMiddleware(rec, compress)
	}

	huma.Get(api, "/ok", func(context.Context, *struct{}) (*corsDoc, error) {
		out := &corsDoc{}
		out.Status = http.StatusOK
		out.Body.Items = []string{strings.Repeat("item", 50)}

		return out, nil
	})
	huma.Get(api, "/stream", func(context.Context, *struct{}) (*huma.StreamResponse, error) {
		return &huma.StreamResponse{Body: func(ctx huma.Context) {
			ctx.SetHeader("Content-Type", "text/plain")
			w := ctx.BodyWriter()
			_, _ = io.WriteString(w, "a")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = io.WriteString(w, "b")
		}}, nil
	})
	huma.Post(api, "/need", func(context.Context, *struct {
		Body struct {
			N int `json:"n" minimum:"1"`
		}
	}) (*corsDoc, error) {
		return &corsDoc{}, nil
	})
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*corsDoc, error) { panic("boom") })
	huma.Register(api, huma.Operation{
		OperationID: "boom-headers", Method: http.MethodGet, Path: pathBoomHeaders,
		Middlewares: huma.Middlewares{func(ctx huma.Context, _ func(huma.Context)) {
			// what a handler may have set before it panicked: none of it belongs to the 500
			for name, value := range map[string]string{
				"Content-Disposition": "attachment; filename=secret.txt",
				"Set-Cookie":          "session=abc",
				"Content-Encoding":    "gzip",
				"Content-Length":      "999",
				"ETag":                `"v9"`,
				"Cache-Control":       "public, max-age=999",
				"Vary":                "Origin",
			} {
				ctx.SetHeader(name, value)
			}

			panic("boom")
		}},
	}, func(context.Context, *struct{}) (*corsDoc, error) { return &corsDoc{}, nil })
	huma.Get(api, "/limited", func(context.Context, *struct{}) (*corsDoc, error) {
		return nil, huma.Error429TooManyRequests("slow down")
	})
	huma.Register(api, huma.Operation{
		OperationID: "secret", Method: http.MethodGet, Path: "/secret", Middlewares: huma.Middlewares{auth},
	}, func(context.Context, *struct{}) (*corsDoc, error) { return &corsDoc{}, nil })
	huma.Register(api, huma.Operation{
		OperationID: "doc", Method: http.MethodGet, Path: pathDoc, Middlewares: huma.Middlewares{validator},
	}, func(ctx context.Context, _ *struct{}) (*corsDoc, error) {
		if etag.Revalidate(ctx, `"v1"`) {
			return &corsDoc{Status: http.StatusNotModified}, nil
		}

		return &corsDoc{Status: http.StatusOK}, nil
	})

	if form != formHTTP {
		return router
	}

	hm, err := cors.Handler(cors.WithOrigins(corsApp), cors.WithExposeHeaders("ETag"))
	require.NoError(t, err)
	met, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(t, err)

	return nosniff.Handler()(hm(met(router)))
}

// corsRow is one request of TestCORSChain.
type corsRow struct {
	headers    map[string]string
	name       string
	method     string
	target     string
	wantOrigin string
	// cache is the Cache-Control the answer must carry (empty: not checked).
	cache string
	// absent are response headers that the answer must not carry.
	absent     []string
	wantStatus int
	httpOnly   bool
}

const (
	pathOK          = "/ok"
	pathBoomHeaders = "/boom-headers"
	formHuma        = "huma"
	formHumaInner   = "huma-inner"
	headerOrig      = "Origin"
)

func corsRows() []corsRow {
	from := map[string]string{headerOrig: corsApp}

	return []corsRow{
		{name: "ok", target: pathOK, headers: from, wantStatus: 200, wantOrigin: corsApp},
		{
			name:       "compressed",
			target:     pathOK,
			headers:    map[string]string{headerOrig: corsApp, "Accept-Encoding": "gzip"},
			wantStatus: 200,
			wantOrigin: corsApp,
		},
		{name: "recovered panic", target: pathBoom, headers: from, wantStatus: 500, wantOrigin: corsApp},
		{
			name: "recovered panic after headers", target: pathBoomHeaders, headers: from, wantStatus: 500,
			wantOrigin: corsApp, cache: "no-store",
			absent: []string{"Content-Disposition", "Set-Cookie", "Content-Encoding", "Content-Length", "ETag"},
		},
		{name: "unauthorized", target: "/secret", headers: from, wantStatus: 401, wantOrigin: corsApp},
		{name: "too many requests", target: "/limited", headers: from, wantStatus: 429, wantOrigin: corsApp},
		{
			name:       "revalidated",
			target:     pathDoc,
			headers:    map[string]string{headerOrig: corsApp, "If-None-Match": `"v1"`},
			wantStatus: 304,
			wantOrigin: corsApp,
		},
		{name: "origin not allowed", target: pathOK, headers: map[string]string{headerOrig: "https://evil.example"},
			wantStatus: 200},
		{name: "no origin", target: pathOK, wantStatus: 200},
		{
			name:       "router not found",
			target:     "/missing",
			headers:    from,
			httpOnly:   true,
			wantStatus: 404,
			wantOrigin: corsApp,
		},
		{
			name:       "preflight on a get route",
			target:     pathOK,
			method:     http.MethodOptions,
			httpOnly:   true,
			wantStatus: 204,
			headers: map[string]string{
				headerOrig:                      corsApp,
				"Access-Control-Request-Method": "GET",
			},
			wantOrigin: corsApp,
		},
	}
}

// run sends the request of the row through the stack and checks the answer.
func (tt corsRow) run(t *testing.T, mk func() (http.Handler, huma.API), form string) {
	t.Helper()

	method := tt.method
	if method == "" {
		method = http.MethodGet
	}

	req := httptest.NewRequestWithContext(context.Background(), method, tt.target, http.NoBody)
	for k, v := range tt.headers {
		req.Header.Set(k, v)
	}

	rec := httptest.NewRecorder()
	corsStack(t, mk, form).ServeHTTP(rec, req)

	assert.Equal(t, tt.wantStatus, rec.Code)
	assert.Equal(t, tt.wantOrigin, rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Contains(t, strings.Join(rec.Header().Values("Vary"), ", "), headerOrig)

	for _, name := range tt.absent {
		assert.Empty(t, rec.Header().Values(name), name)
	}

	if tt.cache != "" {
		assert.Equal(t, tt.cache, rec.Header().Get("Cache-Control"))
	}

	if tt.wantStatus != http.StatusNotModified && tt.method == "" {
		assert.Equal(t, nosniffText, rec.Header().Get("X-Content-Type-Options"))
	}

	if tt.headers["Accept-Encoding"] != "" {
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		assert.Contains(t, strings.Join(rec.Header().Values("Vary"), ", "), "Accept-Encoding")
	}
}

// TestCORSChain checks that the answers that other layers write (a recovered panic, a 401, a 304, a 429, the 404 of the
// router, a compressed body) carry the CORS grant and nosniff, in both forms, under both adapters.
func TestCORSChain(t *testing.T) {
	t.Parallel()

	for name, mk := range adapterBuilders() {
		for _, form := range []string{formHTTP, formHuma} {
			for _, tt := range corsRows() {
				if tt.httpOnly && form == formHuma {
					continue
				}

				t.Run(name+"/"+form+"/"+tt.name, func(t *testing.T) {
					t.Parallel()

					tt.run(t, mk, form)
				})
			}
		}
	}
}
