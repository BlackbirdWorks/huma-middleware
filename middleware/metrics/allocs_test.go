package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/racedetect"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// nullWriter is a response writer that keeps nothing.
type nullWriter struct{ h http.Header }

func (w *nullWriter) Header() http.Header       { return w.h }
func (*nullWriter) Write(p []byte) (int, error) { return len(p), nil }
func (*nullWriter) WriteHeader(int)             {}

// TestAllocs pins what the middleware allocates on top of the handler: once the series of a request are cached, the
// wrapper of the writer and nothing else; labels are resolved without an allocation.
func TestAllocs(t *testing.T) { //nolint:paralleltest // AllocsPerRun panics in parallel tests
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items/42", http.NoBody)
	tests := []struct {
		handler http.Handler
		name    string
		added   float64
	}{
		{name: "write", handler: routed("GET /items/{id}", http.StatusOK, "ok"), added: 1},
		{name: "refusal text", handler: routed("GET /items/{id}", http.StatusUnauthorized, "no"), added: 1},
		{name: "unrouted path", handler: routed("/", http.StatusOK, "ok"), added: 1},
	}

	for _, tt := range tests { //nolint:paralleltest // AllocsPerRun panics in parallel tests
		t.Run(tt.name, func(t *testing.T) {
			mw, err := metrics.Handler(prometheus.NewRegistry(), metrics.WithClock(stepClock()))
			require.NoError(t, err)

			w := &nullWriter{h: http.Header{}}
			bare := testing.AllocsPerRun(50, func() { tt.handler.ServeHTTP(w, req) })
			h := mw(tt.handler)
			h.ServeHTTP(w, req) // the first request resolves the series

			assert.InDelta(t, bare+tt.added, testing.AllocsPerRun(50, func() { h.ServeHTTP(w, req) }), 0)
		})
	}
}
