package middleware_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	nosniffText = "nosniff"
	formHTTP    = "http"
	bodyAbc     = "abc"
	headerACAO  = "Access-Control-Allow-Origin"
	headerXCTO  = "X-Content-Type-Options"
)

// commitAnswer is what a client saw of a response.
type commitAnswer struct {
	header http.Header
	trail  http.Header
	body   string
	status int
	major  int
}

// getFrom sends the request of an allowed origin through a real server and returns what the client got.
func getFrom(t *testing.T, srv *httptest.Server, method string) (commitAnswer, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", corsApp)

	res, err := srv.Client().Do(req)
	if err != nil {
		return commitAnswer{}, err //nolint:wrapcheck // the test reads the error
	}
	defer func() { _ = res.Body.Close() }()

	b, err := io.ReadAll(res.Body)
	if err != nil {
		return commitAnswer{}, err //nolint:wrapcheck // the test reads the error
	}

	return commitAnswer{
		status: res.StatusCode, header: res.Header, body: string(b), major: res.ProtoMajor, trail: res.Trailer,
	}, nil
}

// commitStack is the security middlewares around h, with nosniff outermost.
func commitStack(tb testing.TB, h http.Handler) http.Handler {
	tb.Helper()

	cm, err := cors.Handler(cors.WithOrigins(corsApp))
	require.NoError(tb, err)

	return nosniff.Handler()(cm(h))
}

// wantSecure asserts that the headers of the middlewares arrived, exactly once.
func wantSecure(t *testing.T, header http.Header) {
	t.Helper()

	assert.Equal(t, []string{corsApp}, header.Values(headerACAO))
	assert.Equal(t, []string{nosniffText}, header.Values(headerXCTO))
	assert.Contains(t, strings.Join(header.Values("Vary"), ","), "Origin")
	assert.Empty(t, header.Values("Access-Control-Allow-Credentials"))
}

// commitRow is one way of committing the headers of a response.
type commitRow struct {
	serve      func(w http.ResponseWriter, r *http.Request)
	name       string
	method     string
	wantBody   string
	wantTrail  string
	wantLink   string
	wantLength string
	wantStatus int
	wantErr    bool
}

func (tt commitRow) check(t *testing.T, got commitAnswer, h2 bool) {
	t.Helper()

	assert.Equal(t, tt.wantStatus, got.status)
	assert.Equal(t, tt.wantBody, got.body)
	assert.Equal(t, tt.wantTrail, got.trail.Get("X-T"))
	assert.Equal(t, tt.wantLink, got.header.Get("Link"))
	if tt.wantLength != "" {
		assert.Equal(t, tt.wantLength, got.header.Get("Content-Length"))
	}

	assert.Equal(t, map[bool]int{false: 1, true: 2}[h2], got.major)
	wantSecure(t, got.header)
}

func commitRows(file, big string) []commitRow {
	rc := http.NewResponseController
	text := func(s string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) }
	}
	status := func(code int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}

	return []commitRow{
		{name: "write header", wantStatus: 201, serve: status(http.StatusCreated)},
		{name: "write", wantStatus: 200, wantBody: "x", serve: text("x")},
		{name: "nothing written", wantStatus: 200, serve: func(http.ResponseWriter, *http.Request) {}},
		{name: "not modified", wantStatus: 304, serve: status(http.StatusNotModified)},
		{name: "no content", wantStatus: 204, serve: status(http.StatusNoContent)},
		{name: "flush", wantStatus: 200, wantBody: "ab", serve: func(w http.ResponseWriter, _ *http.Request) {
			f, ok := w.(http.Flusher)
			if ok {
				f.Flush()
			}

			_, _ = io.WriteString(w, "ab")
		}},
		{
			name:       "controller flush",
			wantStatus: 200,
			wantBody:   "ab",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				_ = rc(w).Flush()
				_, _ = io.WriteString(w, "ab")
			},
		},
		{
			name: "controller deadlines and duplex", wantStatus: 200, wantBody: "ab",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				c := rc(w)
				_ = c.SetWriteDeadline(time.Time{})
				_ = c.SetReadDeadline(time.Time{})
				_ = c.EnableFullDuplex()
				_ = c.Flush()
				_, _ = io.WriteString(w, "ab")
			},
		},
		{name: "copy of a file", wantStatus: 200, wantBody: big, serve: func(w http.ResponseWriter, _ *http.Request) {
			f, err := os.Open(file)
			if err != nil {
				panic(err)
			}
			defer func() { _ = f.Close() }()
			_, _ = io.Copy(w, f)
		}},
		{
			name: "early hints then final", wantStatus: 202, wantBody: "z", wantLink: "</s.css>; rel=preload",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("Link", "</s.css>; rel=preload")
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, "z")
			},
		},
		{
			name:       "continue then body",
			wantStatus: 200,
			wantBody:   "z",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusContinue)
				_, _ = io.WriteString(w, "z")
			},
		},
		{name: "write header twice", wantStatus: 201, serve: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.WriteHeader(http.StatusInternalServerError)
		}},
	}
}

// lateOwn is what a handler does after an operation that sent nothing: it takes the names of the middlewares.
func lateOwn(w http.ResponseWriter) {
	w.Header().Set(headerACAO, "*")
	w.Header().Del(headerXCTO)
	_, _ = io.WriteString(w, "x")
}

func moreCommitRows(big, file string) []commitRow {
	rc := http.NewResponseController
	text := func(s string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) }
	}

	return []commitRow{
		{
			name: "empty copy then own names", wantStatus: 200, wantBody: "x",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				if rf, ok := w.(io.ReaderFrom); ok {
					_, _ = rf.ReadFrom(strings.NewReader(""))
				}

				lateOwn(w)
			},
		},
		{
			name: "failed hijack then own names", wantStatus: 200, wantBody: "x",
			serve: func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor == 2 {
					_, _, _ = http.NewResponseController(w).Hijack()
				}

				lateOwn(w)
			},
		},
		{
			name:       "handler owns the names",
			wantStatus: 200,
			wantBody:   "x",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				h := w.Header()
				h.Set(headerACAO, "*")
				h["access-control-allow-credentials"] = []string{"true"}
				h.Set(headerXCTO, "other")
				h.Set("Vary", "Cookie")
				_, _ = io.WriteString(w, "x")
			},
		},
		{
			name: "content length stays", wantStatus: 200, wantBody: bodyAbc, wantLength: "3",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "3")
				_, _ = io.WriteString(w, bodyAbc)
			},
		},
		{
			name: "head", method: http.MethodHead, wantStatus: 200, wantLength: "3",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "3")
				_, _ = io.WriteString(w, bodyAbc)
			},
		},
		{
			name:       "trailers",
			wantStatus: 200,
			wantBody:   bodyAbc,
			wantTrail:  "t1",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Trailer", "X-T")
				_, _ = io.WriteString(w, bodyAbc)
				w.Header().Set("X-T", "t1")
			},
		},
		{
			name: "prefixed trailers", wantStatus: 200, wantBody: bodyAbc, wantTrail: "t1",
			serve: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, bodyAbc)
				_ = rc(w).Flush()
				w.Header().Set(http.TrailerPrefix+"X-T", "t1")
			},
		},
		{
			name:       "range request",
			wantStatus: 200,
			wantBody:   "0123456789",
			serve: func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "a.txt", time.Time{}, strings.NewReader("0123456789"))
			},
		},
		{name: "file server", wantStatus: 200, wantBody: big, serve: func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, os.DirFS(filepath.Dir(file)), filepath.Base(file))
		}},
		{name: "timeout handler", wantStatus: 200, wantBody: "x", serve: func(w http.ResponseWriter, r *http.Request) {
			http.TimeoutHandler(http.HandlerFunc(text("x")), time.Minute, "late").ServeHTTP(w, r)
		}},
		{
			name:       "max bytes handler",
			wantStatus: 200,
			wantBody:   "x",
			serve: func(w http.ResponseWriter, r *http.Request) {
				http.MaxBytesHandler(http.HandlerFunc(text("x")), 10).ServeHTTP(w, r)
			},
		},
		{name: "abort handler", wantErr: true, serve: func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}},
	}
}

// TestCommit sends every way of committing the headers of a response through a real server over HTTP/1.1 and
// HTTP/2, and checks that the headers of the middlewares are on what the client received.
func TestCommit(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("0123456789abcdef", 4<<10)
	file := filepath.Join(t.TempDir(), "body.txt")
	require.NoError(t, os.WriteFile(file, []byte(big), 0o600))

	for _, h2 := range []bool{false, true} {
		for _, tt := range slices.Concat(commitRows(file, big), moreCommitRows(big, file)) {
			t.Run(fmt.Sprintf("h2=%t %s", h2, tt.name), func(t *testing.T) {
				t.Parallel()

				srv := httpserver.StartWith(t, commitStack(t, http.HandlerFunc(tt.serve)),
					httpserver.Options{HTTP2: h2, ErrorHandler: slog.DiscardHandler})

				got, err := getFrom(t, srv, cmpMethod(tt.method))
				if tt.wantErr {
					require.Error(t, err)

					return
				}

				require.NoError(t, err)
				tt.check(t, got, h2)
			})
		}
	}
}

func cmpMethod(m string) string {
	if m == "" {
		return http.MethodGet
	}

	return m
}

// TestCommitEarly checks that the client sees the 103 and that the headers of the middlewares are on the final
// response, over both protocols.
func TestCommitEarly(t *testing.T) {
	t.Parallel()

	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%t", h2), func(t *testing.T) {
			t.Parallel()

			srv := httpserver.StartWith(
				t,
				commitStack(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Link", "</s.css>; rel=preload")
					w.WriteHeader(http.StatusEarlyHints)
					_, _ = io.WriteString(w, "z")
				})),
				httpserver.Options{HTTP2: h2},
			)

			var seen []int

			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
				seen = append(seen, code)

				return nil
			}}
			ctx := httptrace.WithClientTrace(context.Background(), trace)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, http.NoBody)
			require.NoError(t, err)
			req.Header.Set("Origin", corsApp)

			res, err := srv.Client().Do(req)
			require.NoError(t, err)

			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()

			assert.Equal(t, []int{http.StatusEarlyHints}, seen)
			assert.Equal(t, http.StatusOK, res.StatusCode)
			wantSecure(t, res.Header)
		})
	}
}

// TestCommitHijack upgrades through the wrappers on HTTP/1.1 (nothing is written after the hijack), and finds no
// hijack on HTTP/2.
func TestCommitHijack(t *testing.T) {
	t.Parallel()

	const raw = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\nraw"

	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%t", h2), func(t *testing.T) {
			t.Parallel()

			var (
				direct         bool
				viaController  error
				afterHijackErr error
			)

			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, direct = w.(http.Hijacker)

				conn, rw, err := http.NewResponseController(w).Hijack()
				viaController = err
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				_, _ = rw.WriteString(raw)
				_ = rw.Flush()
				_, afterHijackErr = io.WriteString(w, "late")
				w.WriteHeader(http.StatusInternalServerError)
			})
			srv := httpserver.StartWith(t, commitStack(t, handler), httpserver.Options{HTTP2: h2})

			if h2 {
				_, err := getFrom(t, srv, http.MethodGet)
				require.NoError(t, err)
				assert.False(t, direct)
				require.ErrorIs(t, viaController, http.ErrNotSupported)

				return
			}

			conn := httpserver.Dial(t, srv)
			_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nOrigin: "+corsApp+
				"\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
			require.NoError(t, err)

			all, _ := io.ReadAll(bufio.NewReader(conn))
			assert.Equal(t, raw, string(all))
			assert.True(t, direct)
			require.NoError(t, viaController)
			require.ErrorIs(t, afterHijackErr, http.ErrHijacked)
		})
	}
}

// capsOf is what a handler can assert on its response writer.
type capsOf struct{ hijacker, flusher, readerFrom, pusher, closeNotifier bool }

func probeCaps(out *capsOf) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, out.hijacker = w.(http.Hijacker)
		_, out.flusher = w.(http.Flusher)
		_, out.readerFrom = w.(io.ReaderFrom)
		_, out.pusher = w.(http.Pusher)
		_, out.closeNotifier = w.(http.CloseNotifier) //nolint:staticcheck // reported, not used
	})
}

// TestCommitIfaces compares what a handler can assert on the writer with and without the middlewares: the
// wrapper is a Hijacker and a ReaderFrom exactly when the writer of the server is, always a Flusher, and has neither
// Pusher nor CloseNotifier (as the other wrappers of the library).
func TestCommitIfaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		bare    capsOf
		wrapped capsOf
		h2      bool
	}{
		{
			name: "http1", bare: capsOf{true, true, true, false, true},
			wrapped: capsOf{true, true, true, false, false},
		},
		{
			name: "http2", h2: true, bare: capsOf{false, true, false, true, true},
			wrapped: capsOf{false, true, false, false, false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var bare, wrapped capsOf

			for _, h := range []http.Handler{probeCaps(&bare), commitStack(t, probeCaps(&wrapped))} {
				srv := httpserver.StartWith(t, h, httpserver.Options{HTTP2: tt.h2})
				_, err := getFrom(t, srv, http.MethodGet)
				require.NoError(t, err)
			}

			assert.Equal(t, tt.bare, bare)
			assert.Equal(t, tt.wrapped, wrapped)
		})
	}
}

// TestCommitPanics checks the 500 of a recovered panic with the recovery on either side. A recovery gives the
// response the headers it had when the request reached it, so a recovery outside the CORS middleware drops the CORS
// grant (nosniff is written by the recovery itself): CORS belongs outside the recovery.
func TestCommitPanics(t *testing.T) {
	t.Parallel()

	quiet := recovery.WithLogger(slog.New(slog.DiscardHandler))
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	tests := []struct {
		build      func(http.Handler) http.Handler
		name       string
		wantOrigin []string
	}{
		{name: "recovery outside", wantOrigin: nil, build: func(h http.Handler) http.Handler {
			return recovery.Handler(quiet)(commitStack(t, h))
		}},
		{name: "recovery inside", wantOrigin: []string{corsApp}, build: func(h http.Handler) http.Handler {
			return commitStack(t, recovery.Handler(quiet)(h))
		}},
	}

	for _, h2 := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("h2=%t %s", h2, tt.name), func(t *testing.T) {
				t.Parallel()

				srv := httpserver.StartWith(t, tt.build(boom), httpserver.Options{HTTP2: h2})
				got, err := getFrom(t, srv, http.MethodGet)
				require.NoError(t, err)
				assert.Equal(t, http.StatusInternalServerError, got.status)
				assert.Equal(t, tt.wantOrigin, got.header.Values(headerACAO))
				assert.Equal(t, []string{nosniffText}, got.header.Values(headerXCTO))
			})
		}
	}
}

// stackWant is the status and the CORS grant that a form of the stack gives to a request.
type stackWant struct {
	origin string
	status int
}

// stackRow is one request of TestCommitStacks.
type stackRow struct {
	byForm map[string]stackWant
	name   string
	method string
	path   string
	body   string
	match  string
	gz     bool
	router bool
}

func stackRows() []stackRow {
	same := func(status int) map[string]stackWant {
		w := stackWant{corsApp, status}

		return map[string]stackWant{formHTTP: w, formHuma: w, formHumaInner: w}
	}
	// the answers of the router are covered by the net/http form only, and a recovery outside drops the grant
	none := func(status int) map[string]stackWant {
		return map[string]stackWant{
			formHTTP: {corsApp, status}, formHuma: {"", status}, formHumaInner: {"", status},
		}
	}
	panicked := map[string]stackWant{formHTTP: {corsApp, 500}, formHuma: {corsApp, 500}, formHumaInner: {"", 500}}

	return []stackRow{
		{name: "ok", path: pathOK, byForm: same(http.StatusOK)},
		{name: "compressed", path: pathOK, gz: true, byForm: same(http.StatusOK)},
		{name: "streamed", path: "/stream", byForm: same(http.StatusOK)},
		{
			name: "validation", method: http.MethodPost, path: "/need", body: `{"n":0}`,
			byForm: same(http.StatusUnprocessableEntity),
		},
		{name: "revalidated", path: pathDoc, match: `"v1"`, byForm: same(http.StatusNotModified)},
		{name: "recovered panic", path: pathBoom, byForm: panicked},
		{name: "router 404", router: true, path: "/missing", byForm: none(http.StatusNotFound)},
		{
			name: "router 405", router: true, method: http.MethodDelete, path: pathOK,
			byForm: none(http.StatusMethodNotAllowed),
		},
	}
}

func (tt stackRow) request(t *testing.T, srv *httptest.Server) (int, http.Header) {
	t.Helper()

	req, err := http.NewRequestWithContext(
		context.Background(), cmpMethod(tt.method), srv.URL+tt.path, strings.NewReader(tt.body))
	require.NoError(t, err)
	req.Header.Set("Origin", corsApp)

	if tt.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	if tt.match != "" {
		req.Header.Set("If-None-Match", tt.match)
	}

	if tt.gz {
		req.Header.Set("Accept-Encoding", "gzip")
	}

	res, err := srv.Client().Do(req)
	require.NoError(t, err)

	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()

	return res.StatusCode, res.Header
}

func (tt stackRow) check(t *testing.T, status int, header http.Header, form string) {
	t.Helper()

	w := tt.byForm[form]
	assert.Equal(t, w.status, status)

	vary := strings.Join(header.Values("Vary"), ",")
	if w.origin == "" {
		assert.Empty(t, header.Values(headerACAO))
	} else {
		assert.Equal(t, []string{w.origin}, header.Values(headerACAO))
		assert.Contains(t, vary, "Origin")
	}

	if tt.gz {
		assert.Contains(t, vary, "Accept-Encoding")
	}

	// a huma middleware does not see the answers of the router: documented
	if status != http.StatusNotModified && (form == formHTTP || !tt.router) {
		assert.Equal(t, []string{nosniffText}, header.Values(headerXCTO))
	}
}

// TestCommitStacks sends the requests of the chain through a real server, over HTTP/1.1 and HTTP/2, for the
// recommended order and for the two huma orders: the headers of the middlewares arrive with the answers that other
// layers write (compressed, streamed, a 422 of huma, a 304, a recovered panic), and the router's own answers (404,
// 405) carry them in the net/http form only.
func TestCommitStacks(t *testing.T) {
	t.Parallel()

	for name, mk := range adapterBuilders() {
		for _, form := range []string{formHTTP, formHuma, formHumaInner} {
			for _, h2 := range []bool{false, true} {
				for _, tt := range stackRows() {
					t.Run(fmt.Sprintf("%s/%s/h2=%t/%s", name, form, h2, tt.name), func(t *testing.T) {
						t.Parallel()

						srv := httpserver.StartWith(t, corsStack(t, mk, form), httpserver.Options{HTTP2: h2})
						status, header := tt.request(t, srv)
						tt.check(t, status, header, form)
					})
				}
			}
		}
	}
}
