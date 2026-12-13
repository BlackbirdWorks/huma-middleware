package middleware_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

// TestInterfaces serves each net/http wrapper, and all of them stacked, from a real server and uses what semaphore's
// streams and websockets need from the response writer: Flush, a write deadline, Hijack and ReadFrom, all through
// [http.ResponseController] as the handler would.
func TestInterfaces(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	wrappers := []struct {
		wrap func(http.Handler) http.Handler
		name string
	}{
		{name: "none", wrap: func(h http.Handler) http.Handler { return h }},
		{name: "trace", wrap: func(h http.Handler) http.Handler { return tracing.Handler(h) }},
		{
			name: "logging",
			wrap: func(h http.Handler) http.Handler { return logging.Handler(h, logging.WithLogger(quiet)) },
		},
		{name: "accesslog", wrap: accesslog.Handler(accesslog.WithLogger(quiet))},
		{name: "recover", wrap: recovery.Handler(recovery.WithLogger(quiet))},
		{name: "all", wrap: func(h http.Handler) http.Handler {
			return tracing.Handler(logging.Handler(accesslog.Handler(accesslog.WithLogger(quiet))(
				recovery.Handler(recovery.WithLogger(quiet))(h)), logging.WithLogger(quiet)))
		}},
		{name: "twice", wrap: func(h http.Handler) http.Handler {
			once := func(h http.Handler) http.Handler {
				return tracing.Handler(logging.Handler(accesslog.Handler(accesslog.WithLogger(quiet))(
					recovery.Handler(recovery.WithLogger(quiet))(h)), logging.WithLogger(quiet)))
			}

			return once(once(h))
		}},
	}
	const body = "first;second"
	uses := []struct {
		use  func(w http.ResponseWriter) error
		name string
	}{
		{name: "flush", use: func(w http.ResponseWriter) error {
			_, _ = io.WriteString(w, "first;")
			err := http.NewResponseController(w).Flush()
			_, _ = io.WriteString(w, "second")

			return err
		}},
		{name: "write deadline", use: func(w http.ResponseWriter) error {
			err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
			_, _ = io.WriteString(w, body)

			return err
		}},
		{name: "read from", use: func(w http.ResponseWriter) error {
			_, err := io.Copy(w, strings.NewReader(body))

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
				srv := httptest.NewServer(wr.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					failed <- u.use(w)
				})))
				defer srv.Close()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
				require.NoError(t, err)
				res, err := srv.Client().Do(req)
				require.NoError(t, err)
				defer func() { _ = res.Body.Close() }()
				got, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				assert.Equal(t, body, string(got))
				require.NoError(t, <-failed)
			})
		}
	}
}
