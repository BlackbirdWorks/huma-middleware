package startwriter_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// runHTTP2HijackIsRefusedAndTheResponseHasNotStarted serves over a real HTTP/2 connection, which has no hijack: the
// wrapper does not claim a Hijacker, the hijack through the controller fails with ErrNotSupported, and the response is
// not marked as started, so that the 500 a middleware writes then reaches the client instead of an aborted stream.
func runHTTP2HijackIsRefusedAndTheResponseHasNotStarted(t *testing.T) {
	t.Helper()

	type seen struct {
		hijackErr error
		isHijack  bool
		started   bool
	}
	got := make(chan seen, 1)
	srv := httpserver.StartWith(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		wrapped, started := startwriter.Wrap(w)
		_, isHijack := wrapped.(http.Hijacker)
		_, _, hijackErr := http.NewResponseController(wrapped).Hijack()
		afterHijack := started()
		got <- seen{hijackErr: hijackErr, isHijack: isHijack, started: afterHijack}
		if !afterHijack {
			http.Error(wrapped, "hijack refused", http.StatusInternalServerError)
		}
	}), httpserver.Options{HTTP2: true})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	s := <-got
	assert.False(t, s.isHijack)
	require.ErrorIs(t, s.hijackErr, http.ErrNotSupported)
	assert.False(t, s.started, "a refused hijack sent nothing")
	assert.Equal(t, "HTTP/2.0", resp.Proto)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "the 500 reaches the client")
	assert.Equal(t, "hijack refused\n", string(body))
}

// runPanicMidwayCountsAsStarted checks that a flush or a hijack that panics midway counts as started: the writer may
// have sent the headers or taken the connection.
func runPanicMidwayCountsAsStarted(t *testing.T) {
	t.Helper()

	tests := []struct {
		use  func(w http.ResponseWriter)
		name string
	}{
		{name: "flush", use: func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }},
		{name: "hijack", use: func(w http.ResponseWriter) { _, _, _ = http.NewResponseController(w).Hijack() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w, started := startwriter.Wrap(panicking{ResponseRecorder: httptest.NewRecorder()})
			assert.Panics(t, func() { tt.use(w) })
			assert.True(t, started())
		})
	}
}

// panicking is a writer that panics when it is flushed or hijacked.
type panicking struct{ *httptest.ResponseRecorder }

func (panicking) FlushError() error { panic("flush") }

func (panicking) Hijack() (net.Conn, *bufio.ReadWriter, error) { panic("hijack") }
