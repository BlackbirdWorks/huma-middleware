package startwriter_test

import (
	"context"
	"io"
	"net/http"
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
