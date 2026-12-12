package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCall checks that a call is a response writer.
func TestCall(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "response writer", run: runCallIsAResponseWriter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runCallIsAResponseWriter(t *testing.T) {
	t.Helper()

	c := &call{rhdr: http.Header{}}
	c.Header().Set("X", "y")
	assert.Equal(t, "y", c.rhdr.Get("X"))
	n, err := c.Write([]byte("abc"))
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	c.WriteHeader(http.StatusTeapot)
	assert.Equal(t, http.StatusTeapot, c.status)
}

// TestServeCall checks that it leaves foreign requests alone.
func TestServeCall(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "foreign requests", run: runServeCallIgnoresForeignRequests},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runServeCallIgnoresForeignRequests(t *testing.T) {
	t.Helper()

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	serveCall(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Body.String())
}
