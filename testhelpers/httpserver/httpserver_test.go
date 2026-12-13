package httpserver_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

func TestStart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "serves the handler", path: "/a", want: "A"},
		{name: "serves another route", path: "/b/c", want: "BC"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mux := http.NewServeMux()
			mux.HandleFunc("/a", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "A") })
			mux.HandleFunc("/b/c", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "BC") })
			srv := httpserver.Start(t, mux)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+tt.path, http.NoBody)
			require.NoError(t, err)

			res, err := srv.Client().Do(req)
			require.NoError(t, err)

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())

			assert.Equal(t, tt.want, string(body))
		})
	}
}

func TestRaw(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request string
		want    string
	}{
		{
			name:    "target kept as sent",
			request: "GET /a/../b HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n",
			want:    "/a/../b",
		},
		{
			name:    "double slash kept as sent",
			request: "GET //x HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n",
			want:    "//x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			targets := make(chan string, 1)
			srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targets <- r.RequestURI

				w.WriteHeader(http.StatusNoContent)
			}))

			_, err := io.ReadAll(httpserver.Raw(t, srv, tt.request))
			require.NoError(t, err)

			assert.Equal(t, tt.want, <-targets)
		})
	}
}

func TestStartWith(t *testing.T) {
	t.Parallel()

	type result struct {
		scheme string
		proto  string
		logged bool
	}

	tests := []struct {
		name string
		opts httpserver.Options
		want result
	}{
		{name: "plain http1", want: result{scheme: "http", proto: "HTTP/1.1"}},
		{name: "http2 over tls", opts: httpserver.Options{HTTP2: true}, want: result{scheme: "https", proto: "HTTP/2.0"}},
		{
			name: "errors go to the handler", opts: httpserver.Options{ErrorHandler: slog.DiscardHandler},
			want: result{scheme: "http", proto: "HTTP/1.1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httpserver.StartWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.Proto)
			}), tt.opts)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
			require.NoError(t, err)

			res, err := srv.Client().Do(req)
			require.NoError(t, err)

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())

			scheme, _, _ := strings.Cut(srv.URL, "://")
			assert.Equal(t, tt.want, result{scheme: scheme, proto: string(body)})
		})
	}
}

func TestDial(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		send string
		want string
	}{
		{name: "request line as sent", send: "GET /a//b HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n", want: "/a//b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			targets := make(chan string, 1)
			srv := httpserver.Start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targets <- r.RequestURI

				w.WriteHeader(http.StatusNoContent)
			}))

			conn := httpserver.Dial(t, srv)
			_, err := io.WriteString(conn, tt.send)
			require.NoError(t, err)

			_, err = io.ReadAll(conn)
			require.NoError(t, err)

			assert.Equal(t, tt.want, <-targets)
		})
	}
}
