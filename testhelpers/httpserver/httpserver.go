// Package httpserver starts real net/http servers on a free loopback port for tests of the middlewares that need
// a real connection (Hijack, ReadFrom, a client that goes away, the HTTP/1 request target as the client sent it).
package httpserver

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// Start serves h on a free loopback port. The server is closed when the test ends (a test can close it earlier).
func Start(tb testing.TB, h http.Handler) *httptest.Server {
	tb.Helper()

	srv := httptest.NewServer(h)
	tb.Cleanup(srv.Close)

	return srv
}

// Options are the settings of [StartWith].
type Options struct {
	// ErrorHandler gets what the server logs about a connection (nil: the standard library's default).
	ErrorHandler slog.Handler
	// HTTP2 serves TLS with HTTP/2; the client of the server speaks it.
	HTTP2 bool
}

// StartWith serves h on a free loopback port as o says. The server is closed when the test ends (a test can close it
// earlier).
func StartWith(tb testing.TB, h http.Handler, o Options) *httptest.Server {
	tb.Helper()

	srv := httptest.NewUnstartedServer(h)
	if o.ErrorHandler != nil {
		srv.Config.ErrorLog = slog.NewLogLogger(o.ErrorHandler, slog.LevelError)
	}

	srv.EnableHTTP2 = o.HTTP2
	if o.HTTP2 {
		srv.StartTLS()
	} else {
		srv.Start()
	}

	tb.Cleanup(srv.Close)

	return srv
}

// Dial opens a TCP connection to the server, for what a Go client would not send or read as it is. The connection is
// closed when the test ends.
func Dial(tb testing.TB, srv *httptest.Server) net.Conn {
	tb.Helper()

	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() })

	return conn
}

// Raw writes raw, byte for byte, to the server over a new TCP connection and returns the reader of the connection,
// for what a Go client would not send (a request target it normalises, a request cut short). The connection is
// closed when the test ends.
func Raw(tb testing.TB, srv *httptest.Server, raw string) *bufio.Reader {
	tb.Helper()

	conn := Dial(tb, srv)

	_, err := conn.Write([]byte(raw))
	require.NoError(tb, err)

	return bufio.NewReader(conn)
}
