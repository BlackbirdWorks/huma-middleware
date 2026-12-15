package middleware_test

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/cors"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// copyRecorder is the response writer under the middleware under test: the real writer of the server, which records
// which way a body reached it. It has ReadFrom like the writer of net/http, and forwards what it does not know through
// Unwrap and Hijack.
type copyRecorder struct {
	http.ResponseWriter

	readFroms atomic.Int64
	writes    atomic.Int64
}

func (r *copyRecorder) Write(p []byte) (int, error) {
	r.writes.Add(1)

	return r.ResponseWriter.Write(p) //nolint:wrapcheck // test double
}

func (r *copyRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.readFroms.Add(1)
	rf, _ := r.ResponseWriter.(io.ReaderFrom)

	return rf.ReadFrom(src) //nolint:wrapcheck // test double
}

func (r *copyRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(r.ResponseWriter).Hijack() //nolint:wrapcheck // test double
}

func (r *copyRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// interfaceWrappers lists the net/http wrappers of the library, alone and stacked.
func interfaceWrappers() []interfaceWrapper {
	quiet := slog.New(slog.DiscardHandler)
	count, err := metrics.Handler(prometheus.NewRegistry())
	if err != nil {
		panic(err)
	}

	corsMW, err := cors.Handler(cors.WithAnyOrigin())
	if err != nil {
		panic(err)
	}

	return []interfaceWrapper{
		{name: nameNone, wrap: func(h http.Handler) http.Handler { return h }},
		{name: nameCORS, wrap: corsMW},
		{name: nosniffText, wrap: nosniff.Handler()},
		{name: "cors and nosniff", wrap: func(h http.Handler) http.Handler { return nosniff.Handler()(corsMW(h)) }},
		{name: "trace", wrap: func(h http.Handler) http.Handler { return tracing.Handler(h) }},
		{
			name: "logging",
			wrap: func(h http.Handler) http.Handler { return logging.Handler(h, logging.WithLogger(quiet)) },
		},
		{name: "accesslog", wrap: accesslog.Handler(accesslog.WithLogger(quiet))},
		{name: nameMetrics, wrap: count},
		{name: "recover", wrap: recovery.Handler(recovery.WithLogger(quiet))},
		{name: "all", wrap: func(h http.Handler) http.Handler {
			return tracing.Handler(logging.Handler(accesslog.Handler(accesslog.WithLogger(quiet))(
				count(recovery.Handler(recovery.WithLogger(quiet))(h))), logging.WithLogger(quiet)))
		}},
		{name: "metrics outside", wrap: func(h http.Handler) http.Handler {
			return count(
				accesslog.Handler(accesslog.WithLogger(quiet))(recovery.Handler(recovery.WithLogger(quiet))(h)),
			)
		}},
		{name: "twice", wrap: func(h http.Handler) http.Handler {
			once := func(h http.Handler) http.Handler {
				return tracing.Handler(logging.Handler(accesslog.Handler(accesslog.WithLogger(quiet))(
					count(recovery.Handler(recovery.WithLogger(quiet))(h))), logging.WithLogger(quiet)))
			}

			return once(once(h))
		}},
	}
}

// interfaceWrapper is one way of wrapping a handler.
type interfaceWrapper struct {
	wrap func(http.Handler) http.Handler
	name string
}

// TestInterfaces serves each net/http wrapper, and all of them stacked, from a real server and uses what streams
// and websockets need from the response writer: Flush, a write deadline, Hijack and ReadFrom, all through
// [http.ResponseController] as the handler would.
func TestInterfaces(t *testing.T) {
	t.Parallel()

	wrappers := interfaceWrappers()
	const body = "first;second"
	// Above the prefix of 512 bytes that net/http and otelhttp copy through Write before they use ReadFrom.
	big := strings.Repeat("0123456789abcdef", 4<<10)
	file := filepath.Join(t.TempDir(), "body.txt")
	require.NoError(t, os.WriteFile(file, []byte(big), 0o600))
	uses := []struct {
		use  func(w http.ResponseWriter) error
		name string
		// body is what the response must carry; the short default when empty.
		body string
		// copied is set for the uses that copy from a reader without WriterTo: the body must reach the underlying
		// writer through its ReadFrom, once, and not through Write.
		copied bool
	}{
		{name: "flush", use: func(w http.ResponseWriter) error {
			_, _ = io.WriteString(w, "first;")
			err := http.NewResponseController(w).Flush()
			_, _ = io.WriteString(w, "second")

			return err
		}},
		{name: "write deadline", use: func(w http.ResponseWriter) error {
			err := http.NewResponseController(w).SetWriteDeadline(time.Time{})
			_, _ = io.WriteString(w, body)

			return err
		}},
		{name: "read from", copied: true, body: big, use: func(w http.ResponseWriter) error {
			// No WriterTo on the source: io.Copy goes to the ReadFrom of the writer.
			_, err := io.Copy(w, struct{ io.Reader }{bytes.NewReader([]byte(big))})

			return err
		}},
		{name: "read from file", copied: true, body: big, use: func(w http.ResponseWriter) error {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			_, err = io.Copy(w, f)

			return err
		}},
		{name: "hijack", use: func(w http.ResponseWriter) error {
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 12\r\nConnection: close\r\n\r\n" + body)

			return rw.Flush()
		}},
	}
	for _, wr := range wrappers {
		for _, u := range uses {
			t.Run(wr.name+" "+u.name, func(t *testing.T) {
				t.Parallel()
				failed := make(chan error, 1)
				rec := make(chan *copyRecorder, 1)
				inner := wr.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					failed <- u.use(w)
				}))
				srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					cr := &copyRecorder{ResponseWriter: w}
					rec <- cr
					inner.ServeHTTP(cr, r)
				}))
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
				require.NoError(t, err)
				res, err := srv.Client().Do(req)
				require.NoError(t, err)
				defer func() { _ = res.Body.Close() }()
				got, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				want := cmp.Or(u.body, body)
				assert.Equal(t, want, string(got))
				require.NoError(t, <-failed)
				if u.copied {
					cr := <-rec
					assert.Equal(t, int64(1), cr.readFroms.Load(), "the body reached the writer through ReadFrom")
					// otelhttp copies the prefix through Write, as net/http does: at most one.
					assert.LessOrEqual(t, cr.writes.Load(), int64(1), "and not through Write, but for the prefix")
				}
			})
		}
	}
}
