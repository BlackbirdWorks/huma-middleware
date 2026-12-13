// Package httpserver starts real net/http servers on a free loopback port for tests of the middlewares that need
// a real connection (Hijack, ReadFrom, a client that goes away, the HTTP/1 request target as the client sent it).
package httpserver

import (
	"bufio"
	"context"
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

// Raw writes raw, byte for byte, to the server over a new TCP connection and returns the reader of the connection,
// for what a Go client would not send (a request target it normalises, a request cut short). The connection is
// closed when the test ends.
func Raw(tb testing.TB, srv *httptest.Server, raw string) *bufio.Reader {
	tb.Helper()

	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() })

	_, err = conn.Write([]byte(raw))
	require.NoError(tb, err)

	return bufio.NewReader(conn)
}
