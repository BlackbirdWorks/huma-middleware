package startwriter_test

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// hijackRecorder is a response writer that can be hijacked.
type hijackRecorder struct {
	*httptest.ResponseRecorder
}

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, nil }

// TestInterim checks which statuses start the final response.
func TestInterim(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code int
		want bool
	}{
		{name: "continue", code: http.StatusContinue, want: true},
		{name: "early hints", code: http.StatusEarlyHints, want: true},
		{name: "switching protocols", code: http.StatusSwitchingProtocols},
		{name: "ok", code: http.StatusOK},
		{name: "server error", code: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, startwriter.Interim(tt.code))
		})
	}
}

// TestWrap checks when the response counts as started and that the capabilities of the writer stay reachable.
func TestWrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		use         func(w http.ResponseWriter)
		name        string
		wantStarted bool
	}{
		{name: "nothing", use: func(http.ResponseWriter) {}},
		{name: "early hints", use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) }},
		{name: "status", use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }, wantStarted: true},
		{name: "body", use: func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, wantStarted: true},
		{name: "flush", use: func(w http.ResponseWriter) { f, _ := w.(http.Flusher); f.Flush() }, wantStarted: true},
		{
			name:        "controller flush",
			use:         func(w http.ResponseWriter) { require.NoError(t, http.NewResponseController(w).Flush()) },
			wantStarted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			w, started := startwriter.Wrap(rec)
			_, isHijacker := w.(http.Hijacker)
			assert.False(t, isHijacker, "not a hijacker when the writer is not")
			assert.False(t, started())
			tt.use(w)
			assert.Equal(t, tt.wantStarted, started())
		})
	}

	t.Run("hijack", func(t *testing.T) {
		t.Parallel()
		w, started := startwriter.Wrap(hijackRecorder{httptest.NewRecorder()})
		h, ok := w.(http.Hijacker)
		require.True(t, ok, "a hijacker when the writer is")
		assert.False(t, started())
		_, _, err := h.Hijack()
		require.NoError(t, err)
		assert.True(t, started())
	})
}
