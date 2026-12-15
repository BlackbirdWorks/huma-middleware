package middleware_test

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/cors"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	auGo       = "humago"
	auChi      = "humachi"
	auTrace    = "tracing"
	auCompress = "compression"
	auCookie   = "Set-Cookie"
	auDisp     = "Content-Disposition"
	auPoison   = "poison"
)

// idOf is the number in the id query of a request, 0 when it is none.
func idOf(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}

	return n
}

// auditForm builds a huma API of one adapter.
func auditForm(form string) (huma.API, http.Handler) {
	cfg := huma.DefaultConfig("t", "1")
	if form == auChi {
		r := chi.NewRouter()

		return humachi.New(r, cfg), r
	}
	mux := http.NewServeMux()

	return humago.New(mux, cfg), mux
}

// TestAuditRecoveryWrappers puts each context wrapper of the library between recovery and a handler that sets headers
// of the answer it meant to send and then panics: the 500 carries none of them, on both adapters.
func TestAuditRecoveryWrappers(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	validator, err := etag.Validator()
	require.NoError(t, err)
	gz, err := compression.New()
	require.NoError(t, err)
	corsMW, err := cors.New(cors.WithOrigins(corsApp))
	require.NoError(t, err)

	wrappers := []struct {
		make func() func(huma.Context, func(huma.Context))
		name string
	}{
		{name: nameNone, make: func() func(huma.Context, func(huma.Context)) {
			return func(c huma.Context, n func(huma.Context)) { n(c) }
		}},
		{name: "etag validator", make: func() func(huma.Context, func(huma.Context)) { return validator }},
		{name: auCompress, make: func() func(huma.Context, func(huma.Context)) { return gz }},
		{name: auTrace, make: func() func(huma.Context, func(huma.Context)) { return tracing.New() }},
		{name: nameCORS, make: func() func(huma.Context, func(huma.Context)) { return corsMW }},
		{name: nosniffText, make: nosniff.New},
		{
			name: nameAccess,
			make: func() func(huma.Context, func(huma.Context)) { return accesslog.New(accesslog.WithLogger(quiet)) },
		},
		{
			name: nameLogging,
			make: func() func(huma.Context, func(huma.Context)) { return logging.New(logging.WithLogger(quiet)) },
		},
	}
	for _, form := range []string{auGo, auChi} {
		for _, wr := range wrappers {
			for _, outer := range []bool{false, true} {
				name := form + " " + wr.name + " inside recovery"
				if outer {
					name = form + " " + wr.name + " outside recovery"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					header := auditPanicked(t, form, wr.make(), outer, quiet)
					assertGrant(t, wr.name, outer, header)
				})
			}
		}
	}
}

// assertGrant checks the CORS grant on the 500 of a recovered panic: the recovery gives the 500 the headers it saw, so
// the grant is there only when the CORS middleware is outside the recovery.
func assertGrant(t *testing.T, name string, corsOutside bool, header http.Header) {
	t.Helper()

	if name != nameCORS {
		return
	}

	want := []string(nil)
	if corsOutside {
		want = []string{corsApp}
	}

	assert.Equal(t, want, header.Values(headerACAO))
}

// TestAuditStarted sends nothing (a failed hijack, an empty copy) and then panics: recovery answers 500, as the
// response never started, on HTTP/1.1 and HTTP/2.
func TestAuditStarted(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	uses := []struct {
		use  func(w http.ResponseWriter)
		name string
	}{
		{name: "failed hijack", use: func(w http.ResponseWriter) { _, _, _ = http.NewResponseController(w).Hijack() }},
		{
			name: "empty copy",
			use:  func(w http.ResponseWriter) { _, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader("")}) },
		},
	}
	for _, h2 := range []bool{false, true} {
		for _, u := range uses {
			name := u.name + " h1"
			if h2 {
				name = u.name + " h2"
			}
			if !h2 && u.name == "failed hijack" {
				continue // on HTTP/1.1 the hijack works: the abort is right
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				h := recovery.Handler(
					recovery.WithLogger(quiet),
				)(
					http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						u.use(w)
						panic("boom")
					}),
				)
				srv := httpserver.StartWith(t, h, httpserver.Options{HTTP2: h2})
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
				require.NoError(t, err)
				res, err := srv.Client().Do(req)
				require.NoError(t, err)
				defer func() { _ = res.Body.Close() }()
				assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
			})
		}
	}
	_ = httptest.NewRecorder
}

// poison rewrites in place every header value of the response, as a handler that owns the map may: a value the
// middleware shares between requests would carry the rewrite to the next response.
func poison(h http.Header) {
	for _, vals := range h {
		for i := range vals {
			vals[i] = auPoison
		}
	}
}

// TestAuditSharedState serves 1000 requests, a handler that rewrites the header values in place after the headers
// were committed, through every middleware of one instance each: no response carries what an earlier one rewrote, and
// each body is its own.
func TestAuditSharedState(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	corsMW, err := cors.Handler(cors.WithAnyOrigin())
	require.NoError(t, err)
	count, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(t, err)

	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, vals := range w.Header() {
			for _, v := range vals {
				if v == auPoison {
					w.Header().Set("X-Dirty", "1")
				}
			}
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, strings.Repeat(strconv.Itoa(idOf(r.URL.Query().Get("id")))+";", 200))
		poison(w.Header())
	})
	for _, wrap := range []func(http.Handler) http.Handler{
		recovery.Handler(recovery.WithLogger(quiet)), count, accesslog.Handler(accesslog.WithLogger(quiet)),
		func(n http.Handler) http.Handler { return logging.Handler(n, logging.WithLogger(quiet)) },
		func(n http.Handler) http.Handler { return tracing.Handler(n) },
		corsMW, nosniff.Handler(),
	} {
		h = wrap(h)
	}
	for _, tt := range []struct{ name string }{{name: "net/http stack"}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hammer(t, h, "")
		})
	}
}

// readAnswer reads the body of an answer, decoding gzip, and returns what the reader reports (a bad checksum too).
func readAnswer(res *http.Response) ([]byte, error) {
	rd := io.Reader(res.Body)
	if res.Header.Get(headerCE) == gzipName {
		zr, err := gzip.NewReader(res.Body)
		if err != nil {
			return nil, fmt.Errorf("gzip header: %w", err)
		}
		rd = zr
	}

	body, err := io.ReadAll(rd)
	if err != nil {
		return nil, fmt.Errorf("body: %w", err)
	}

	return body, nil
}

// hammer sends 1000 requests with the unique ids to h, 32 at a time, and asserts that each answer is its own and clean.
func hammer(t *testing.T, h http.Handler, accept string) {
	t.Helper()

	srv := httpserver.Start(t, h)

	var wg sync.WaitGroup
	var bad atomic.Int64
	sem := make(chan struct{}, 32)
	for i := range 1000 {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			id := strconv.Itoa(i)
			req, err := http.NewRequestWithContext(
				context.Background(),
				http.MethodGet,
				srv.URL+"/?id="+id,
				http.NoBody,
			)
			if err != nil {
				bad.Add(1)

				return
			}
			req.Header.Set("Origin", "https://a.example")
			req.Header.Set("Accept-Encoding", accept)
			res, err := srv.Client().Do(req)
			if err != nil {
				bad.Add(1)

				return
			}
			defer func() { _ = res.Body.Close() }()
			body, rerr := readAnswer(res)
			if rerr != nil {
				bad.Add(1)

				return
			}
			ok := string(body) == strings.Repeat(id+";", 200) &&
				res.Header.Get("X-Dirty") == "" &&
				res.Header.Get("X-Content-Type-Options") == "nosniff" &&
				res.Header.Get("Access-Control-Allow-Origin") != auPoison &&
				!slices.Contains(res.Header.Values("Vary"), auPoison)
			if !ok {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Zero(t, bad.Load())
}

// TestAuditSharedStateHuma is the same on the huma chain, with the compressor: the pooled encoder of one response is
// never seen by another, and the answer to each request decodes to its own body.
func TestAuditSharedStateHuma(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	for _, form := range []string{auGo, auChi} {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			api, h := auditForm(form)
			corsMW, err := cors.New(cors.WithAnyOrigin())
			require.NoError(t, err)
			gz, err := compression.New()
			require.NoError(t, err)
			for _, mw := range []func(huma.Context, func(huma.Context)){
				recovery.New(api, recovery.WithLogger(quiet)), tracing.New(), accesslog.New(accesslog.WithLogger(quiet)),
				logging.New(logging.WithLogger(quiet)), nosniff.New(), corsMW, gz,
			} {
				api.UseMiddleware(mw)
			}
			api.UseMiddleware(func(ctx huma.Context, _ func(huma.Context)) {
				ctx.SetHeader("Content-Type", "text/plain")
				_, _ = io.WriteString(ctx.BodyWriter(), strings.Repeat(strconv.Itoa(idOf(ctx.Query("id")))+";", 200))
				if f, ok := ctx.BodyWriter().(http.Flusher); ok {
					f.Flush()
				}
			})
			huma.Get(api, "/", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
			hammer(t, h, gzipName)
		})
	}
}

// auditPanicked serves a handler that sets headers of the answer it meant to send and panics, behind recovery and the
// wrapper in the order given, and asserts that the 500 carries none of them.
func auditPanicked(
	t *testing.T,
	form string,
	wrap func(huma.Context, func(huma.Context)),
	outer bool,
	l *slog.Logger,
) http.Header {
	t.Helper()

	api, h := auditForm(form)
	rec := recovery.New(api, recovery.WithLogger(l))
	if outer {
		api.UseMiddleware(wrap)
		api.UseMiddleware(rec)
	} else {
		api.UseMiddleware(rec)
		api.UseMiddleware(wrap)
	}
	api.UseMiddleware(func(ctx huma.Context, _ func(huma.Context)) {
		ctx.SetHeader(auCookie, "session=1")
		ctx.SetHeader("ETag", `"v1"`)
		ctx.SetHeader(auDisp, "attachment; filename=x")
		ctx.SetHeader(headerCE, gzipName)
		ctx.SetHeader("Content-Length", "10")
		ctx.SetHeader("Cache-Control", "public, max-age=31536000")
		panic("boom")
	})
	huma.Get(api, "/x", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
	srv := httpserver.Start(t, h)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/x", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", gzipName)
	req.Header.Set("Origin", corsApp)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	for _, k := range []string{auCookie, "Etag", auDisp} {
		assert.Empty(t, res.Header.Values(k), k)
	}
	assert.NotContains(t, res.Header.Get("Cache-Control"), "public")
	assert.NotEqual(t, "10", res.Header.Get("Content-Length"))
	assert.NotEqual(t, gzipName, res.Header.Get(headerCE))

	return res.Header
}
