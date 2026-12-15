package middleware_test

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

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
	"github.com/blackbirdworks/huma-middleware/testhelpers/logcapture"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

const (
	nameNone    = "none"
	nameCORS    = "cors"
	headerCE    = "Content-Encoding"
	access200x5 = "200/5"
	span200x5   = "200/5/Unset"

	metrics200x5 = "200:1 size 5"
)

// controlled is what a handler learns about its response writer through [http.ResponseController].
type controlled struct {
	flushed   error
	readDL    error
	writeDL   error
	duplex    error
	lateWrite error
	caps      capsOf
}

// TestWrapperProtocols serves every net/http wrapper of the library, alone and stacked, from a real server over
// HTTP/1.1 and HTTP/2: what the handler can assert on its writer equals what it can on the bare writer of the server
// (a wrapper neither claims nor hides Hijacker and ReaderFrom), a flush delivers the bytes to the client before the
// handler returns, and the deadlines are accepted and take effect.
func TestWrapperProtocols(t *testing.T) {
	t.Parallel()

	for _, h2 := range []bool{false, true} {
		proto := "http1"
		if h2 {
			proto = "http2"
		}

		t.Run(proto, func(t *testing.T) {
			t.Parallel()

			var bare capsOf

			bareSrv := httpserver.StartWith(t, probeCaps(&bare), httpserver.Options{HTTP2: h2})
			_, err := getFrom(t, bareSrv, http.MethodGet)
			require.NoError(t, err)
			assert.Equal(t, !h2, bare.hijacker)
			assert.Equal(t, !h2, bare.readerFrom)

			for _, wr := range interfaceWrappers() {
				t.Run(wr.name, func(t *testing.T) {
					t.Parallel()

					got := streamThrough(t, wr.wrap, h2)

					assert.Equal(t, bare.hijacker, got.caps.hijacker)
					assert.Equal(t, bare.readerFrom, got.caps.readerFrom)
					assert.True(t, got.caps.flusher)
					require.NoError(t, got.flushed)
					require.NoError(t, got.readDL)
					require.NoError(t, got.writeDL)
					require.Error(t, got.lateWrite, "a write past the write deadline fails")

					if !h2 {
						require.NoError(t, got.duplex)
					}
				})
			}
		})
	}
}

// streamThrough serves a handler behind wrap that writes, flushes and waits; the client reads the first chunk before
// the handler is let go, which then sets a deadline in the past and writes again.
func streamThrough(t *testing.T, wrap func(http.Handler) http.Handler, h2 bool) controlled {
	t.Helper()

	var got controlled

	release := make(chan struct{})
	firstSent := make(chan struct{})
	done := make(chan struct{})
	srv := httpserver.StartWith(t, wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer close(done)

		_, got.caps.hijacker = w.(http.Hijacker)
		_, got.caps.flusher = w.(http.Flusher)
		_, got.caps.readerFrom = w.(io.ReaderFrom)

		rc := http.NewResponseController(w)
		got.readDL = rc.SetReadDeadline(time.Time{})
		got.duplex = rc.EnableFullDuplex()

		_, _ = io.WriteString(w, "first;")
		got.flushed = rc.Flush()
		close(firstSent)
		<-release

		// a deadline in the past makes the next large write fail
		got.writeDL = rc.SetWriteDeadline(time.Now().Add(-time.Hour))
		// an HTTP/2 server fires the expired deadline from a timer: a bounded run of writes, not one
		chunk := []byte(strings.Repeat("x", 64<<10))
		for range 256 {
			if _, got.lateWrite = w.Write(chunk); got.lateWrite != nil {
				break
			}
		}
	})), httpserver.Options{HTTP2: h2})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)

	first := make([]byte, len("first;"))
	_, err = io.ReadFull(res.Body, first)
	require.NoError(t, err)
	assert.Equal(t, "first;", string(first), "the flushed bytes arrive before the handler returns")
	<-firstSent
	close(release)
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	<-done
	srv.Close()

	return got
}

// truth is what a request left behind: the status the client got, the access record (status/size), the counted codes
// and response size of the metrics, and the span (status attribute/size attribute/error).
type truth struct {
	access  string
	metrics string
	span    string
	client  int
}

// TestWrapperTruth serves the access log, the metrics and the tracing together, over HTTP/1.1 and HTTP/2, with the
// recovery inside them and outside them, for the responses whose status and size are easy to get wrong: informational
// statuses are never the recorded one, a second WriteHeader is ignored, a hijacked connection that ends normally is a
// 200 for all three, a recovered panic is the 500 the client got when the recovery is inside, and an abort
// (http.ErrAbortHandler) is recorded as no status: not a 200, and not counted by the metrics.
func TestWrapperTruth(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "body.txt")
	require.NoError(t, os.WriteFile(file, []byte(strings.Repeat("0123456789abcdef", 4<<10)), 0o600))

	tests := truthRows(file)

	for _, h2 := range []bool{false, true} {
		for _, recoveryOutside := range []bool{false, true} {
			for _, tt := range tests {
				if h2 && tt.h1Only {
					continue
				}

				want := tt.want
				if recoveryOutside && tt.outside != nil {
					want = *tt.outside
				}

				t.Run(fmt.Sprintf("h2=%t/outside=%t/%s", h2, recoveryOutside, tt.name), func(t *testing.T) {
					t.Parallel()
					assert.Equal(t, want, observeTruth(t, tt.handler, h2, recoveryOutside))
				})
			}
		}
	}
}

// truthRow is one response of TestWrapperTruth.
type truthRow struct {
	handler http.HandlerFunc
	// outside is what differs when the recovery is outside the three: they see the panic, not the 500 after it.
	outside *truth
	name    string
	want    truth
	h1Only  bool
}

// truthRows are the responses of TestWrapperTruth; file is a file of 64 KiB for the copy.
func truthRows(file string) []truthRow {
	hijack := func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 X\r\nConnection: close\r\n\r\n")
		_ = rw.Flush()
	}

	return []truthRow{
		{
			name: "early hints then body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("Link", "</a>; rel=preload")
				w.WriteHeader(http.StatusEarlyHints)
				_, _ = io.WriteString(w, "hello")
			},
			want: truth{client: 200, access: access200x5, metrics: metrics200x5, span: span200x5},
		},
		{
			name: "continue then body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusContinue)
				_, _ = io.WriteString(w, "hello")
			},
			want: truth{client: 200, access: access200x5, metrics: metrics200x5, span: span200x5},
		},
		{
			name:    "nothing written",
			handler: func(http.ResponseWriter, *http.Request) {},
			want:    truth{client: 200, access: "200/0", metrics: "200:1 size 0", span: "200/-/Unset"},
		},
		{
			name:    "body without status",
			handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") },
			want:    truth{client: 200, access: access200x5, metrics: metrics200x5, span: span200x5},
		},
		{
			name: "status twice",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "x")
			},
			want: truth{client: 201, access: "201/1", metrics: "201:1 size 1", span: "201/1/Unset"},
		},
		{
			name: "file copy",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				f, err := os.Open(file)
				if err != nil {
					return
				}
				defer func() { _ = f.Close() }()
				_, _ = io.Copy(w, f)
			},
			want: truth{client: 200, access: "200/65536", metrics: "200:1 size 65536", span: "200/65536/Unset"},
		},
		{
			name: "hijacked and ended", handler: hijack, h1Only: true,
			want: truth{client: 101, access: "200/0", metrics: "200:1 size 0", span: "200/-/Unset"},
		},
		{
			name:    "panic before the response",
			handler: func(http.ResponseWriter, *http.Request) { panic("boom") },
			want:    truth{client: 500, access: "500/22", metrics: "500:1 size 22", span: "500/22/Error"},
			outside: &truth{client: 500, access: "0/0", metrics: nameNone, span: "500/-/Error"},
		},
		{
			name:    "abort before the response",
			handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			want:    truth{client: 0, access: "0/0", metrics: nameNone, span: "-/-/Error"},
		},
		{
			name: "abort after a flush",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "part")
				_ = http.NewResponseController(w).Flush()

				panic(http.ErrAbortHandler)
			},
			want: truth{client: 200, access: "200/4", metrics: "200:1 size 4", span: "-/-/Error"},
		},
	}
}

// observeTruth serves h behind the three layers and the recovery and reports what each of them recorded.
func observeTruth(t *testing.T, h http.Handler, h2, recoveryOutside bool) truth {
	t.Helper()

	quiet := slog.New(slog.DiscardHandler)
	sink := &recordSink{}
	reg := prometheus.NewRegistry()
	count, err := metrics.Handler(reg)
	require.NoError(t, err)

	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	rec := recovery.Handler(recovery.WithLogger(quiet))

	inner := h
	if !recoveryOutside {
		inner = rec(inner)
	}

	inner = tracing.Handler(
		accesslog.Handler(accesslog.WithLogger(quiet), sink.option())(count(inner)),
		tracing.WithTracerProvider(provider),
	)
	if recoveryOutside {
		inner = rec(inner)
	}

	// the handler chain ends after the client was answered, and a hijacked connection is not tracked by the server
	done := make(chan struct{})
	srv := httpserver.StartWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		inner.ServeHTTP(w, r)
	}), httpserver.Options{HTTP2: h2, ErrorHandler: slog.DiscardHandler})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)

	var got truth

	res, err := srv.Client().Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		got.client = res.StatusCode
	}

	<-done
	srv.Close()

	recs := sink.all()
	require.Len(t, recs, 1, "one access record")
	got.access = fmt.Sprintf("%d/%d", recs[0].Status, recs[0].Size)

	got.metrics = nameNone
	if codes := promtest.CountsByLabel(t, reg, "requests_total", "code"); len(codes) > 0 {
		sum, _ := promtest.Histogram(t, reg, "response_size_bytes")
		got.metrics = fmt.Sprintf("%s:%d size %g", slices.Collect(maps.Keys(codes))[0], 1, sum)
		require.Equal(t, map[string]int{slices.Collect(maps.Keys(codes))[0]: 1}, codes, "counted once")
	}

	ended := spans.Ended()
	require.Len(t, ended, 1, "one span")

	status, size := "-", "-"

	for _, a := range ended[0].Attributes() {
		switch string(a.Key) {
		case "http.response.status_code":
			status = strconv.FormatInt(a.Value.AsInt64(), 10)
		case "http.response.body.size":
			size = strconv.FormatInt(a.Value.AsInt64(), 10)
		}
	}

	got.span = fmt.Sprintf("%s/%s/%s", status, size, ended[0].Status().Code)

	return got
}

// TestWrapperHostileInput gives the access log a request ID, a path, a query, a user agent and a referer of 256
// bytes with CR, LF, ESC and NUL: one record, each value an attribute, and no second line and no raw control byte
// in the output of the text and of the JSON handler.
func TestWrapperHostileInput(t *testing.T) {
	t.Parallel()

	hostile := strings.Repeat("a\r\nlevel=INFO msg=forged\x1b[31m\x00", 10)[:256]
	handlers := []struct {
		build func(w io.Writer) slog.Handler
		name  string
	}{
		{name: "text", build: func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) }},
		{name: "json", build: func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) }},
	}

	for _, tt := range handlers {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out logcapture.Buffer

			h := accesslog.Handler(
				accesslog.WithLogger(slog.New(tt.build(&out))),
				accesslog.WithHeaders("Referer"),
			)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			req.URL.Path = "/" + hostile
			req.URL.RawQuery = hostile
			req.Header.Set("X-Request-ID", hostile)
			req.Header.Set("User-Agent", hostile)
			req.Header.Set("Referer", hostile)
			h.ServeHTTP(httptest.NewRecorder(), req)

			text := out.String()
			assert.Equal(t, 1, strings.Count(text, "\n"), "one record, one line: %q", text)
			assert.False(t, strings.ContainsAny(text[:len(text)-1], "\r\n\x1b\x00"), "no raw control byte: %q", text)
		})
	}
}

// TestWrapperPanicHeaders puts the net/http forms of the metrics, CORS and nosniff between the recovery and a handler
// that sets the headers of the answer it meant to send and panics: the 500 carries none of them, over HTTP/1.1 and
// HTTP/2. The CORS grant is on the 500 when the recovery is inside the CORS middleware, and not when it is outside.
func TestWrapperPanicHeaders(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	rec := recovery.Handler(recovery.WithLogger(quiet))
	count, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(t, err)
	corsMW, err := cors.Handler(cors.WithOrigins(corsApp))
	require.NoError(t, err)

	layers := []struct {
		wrap func(http.Handler) http.Handler
		name string
		// grant is whether the 500 has the CORS grant when the recovery is inside the layer
		grant bool
	}{
		{name: nameMetrics, wrap: count},
		{name: nameCORS, wrap: corsMW, grant: true},
		{name: nosniffText, wrap: nosniff.Handler()},
	}
	boom := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set(auCookie, "session=1")
		h.Set("ETag", `"v1"`)
		h.Set(auDisp, "attachment; filename=x")
		h.Set(headerCE, gzipName)
		h.Set("Content-Length", "10")
		h.Set("Cache-Control", "public, max-age=31536000")
		panic("boom")
	})

	for _, h2 := range []bool{false, true} {
		for _, layer := range layers {
			for _, recoveryInside := range []bool{false, true} {
				t.Run(fmt.Sprintf("h2=%t/%s/recovery inside=%t", h2, layer.name, recoveryInside), func(t *testing.T) {
					t.Parallel()

					h := rec(layer.wrap(boom))
					if recoveryInside {
						h = layer.wrap(rec(boom))
					}

					assertPanicHeader(t, panicAnswer(t, h, h2), layer.grant && recoveryInside)
				})
			}
		}
	}
}

// assertPanicHeader checks that the header of a recovered 500 has none of what the handler set and the CORS grant
// only when it is wanted.
func assertPanicHeader(t *testing.T, header http.Header, grant bool) {
	t.Helper()

	for _, k := range []string{auCookie, "Etag", auDisp, headerCE} {
		assert.Empty(t, header.Values(k), k)
	}

	assert.NotContains(t, header.Get("Cache-Control"), "public")
	assert.NotEqual(t, "10", header.Get("Content-Length"))

	want := []string(nil)
	if grant {
		want = []string{corsApp}
	}

	assert.Equal(t, want, header.Values(headerACAO))
}

// panicAnswer serves h, asks it with the origin of the application and returns the header of the 500 it answers.
func panicAnswer(t *testing.T, h http.Handler, h2 bool) http.Header {
	t.Helper()

	srv := httpserver.StartWith(t, h, httpserver.Options{HTTP2: h2})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", corsApp)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)

	defer func() { _ = res.Body.Close() }()

	_, _ = io.Copy(io.Discard, res.Body)
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)

	return res.Header
}

// TestWrapperHumaStream serves the huma forms of the compression, the etag validator, the access log, the logging and
// the recovery from a real server over HTTP/1.1 and HTTP/2: the handler writes, flushes and then waits, and the
// client decodes the first chunk before the handler returns (the compression flushed its encoder), then the stream
// ends and decodes whole.
func TestWrapperHumaStream(t *testing.T) {
	t.Parallel()

	for _, h2 := range []bool{false, true} {
		for _, form := range []string{auGo, auChi} {
			t.Run(fmt.Sprintf("h2=%t/%s", h2, form), func(t *testing.T) {
				t.Parallel()

				quiet := slog.New(slog.DiscardHandler)
				api, h := auditForm(form)
				gz, err := compression.New()
				require.NoError(t, err)
				validator, err := etag.Validator()
				require.NoError(t, err)
				api.UseMiddleware(
					recovery.New(api, recovery.WithLogger(quiet)),
					accesslog.New(accesslog.WithLogger(quiet)),
					logging.New(logging.WithLogger(quiet)),
					validator,
					gz,
				)

				release := make(chan struct{})
				flushed := make(chan error, 1)
				huma.Register(api, huma.Operation{OperationID: "s", Method: http.MethodGet, Path: "/s"},
					func(context.Context, *struct{}) (*huma.StreamResponse, error) {
						return &huma.StreamResponse{Body: func(ctx huma.Context) {
							ctx.SetHeader("Content-Type", "text/plain")
							_, _ = io.WriteString(ctx.BodyWriter(), "first;")
							f, ok := ctx.BodyWriter().(http.Flusher)
							if !ok {
								flushed <- http.ErrNotSupported

								return
							}

							f.Flush()
							flushed <- nil

							<-release
							_, _ = io.WriteString(ctx.BodyWriter(), "second")
						}}, nil
					})

				srv := httpserver.StartWith(t, h, httpserver.Options{HTTP2: h2})
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/s", http.NoBody)
				require.NoError(t, err)
				req.Header.Set("Accept-Encoding", gzipName)
				// the client must not decode for us: it reads the gzip stream as it comes
				res, err := srv.Client().Transport.RoundTrip(req)
				require.NoError(t, err)

				defer func() { _ = res.Body.Close() }()

				require.Equal(t, gzipName, res.Header.Get(headerCE))
				zr, err := gzip.NewReader(res.Body)
				require.NoError(t, err)

				first := make([]byte, len("first;"))
				_, err = io.ReadFull(zr, first)
				require.NoError(t, err)
				assert.Equal(t, "first;", string(first), "the first chunk decodes before the handler returns")
				require.NoError(t, <-flushed)
				close(release)

				rest, err := io.ReadAll(zr)
				require.NoError(t, err)
				assert.Equal(t, "second", string(rest))
			})
		}
	}
}
