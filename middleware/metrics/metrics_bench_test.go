package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// BenchmarkHandler is a routed request through the middleware, series cached.
func BenchmarkHandler(b *testing.B) {
	mw, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(b, err)

	h := mw(routed("GET /items/{id}", http.StatusOK, "ok"))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items/42", http.NoBody)
	w := &nullWriter{h: http.Header{}}

	b.ReportAllocs()

	for b.Loop() {
		h.ServeHTTP(w, req)
	}
}

// BenchmarkHandlerParallel is the same request from many goroutines at once (8 for each CPU): the hot path reads
// copy-on-write snapshots and updates atomic counters, so the cost for a request must not grow with the goroutines.
func BenchmarkHandlerParallel(b *testing.B) {
	mw, err := metrics.Handler(prometheus.NewRegistry())
	require.NoError(b, err)

	h := mw(routed("GET /items/{id}", http.StatusOK, "ok"))

	b.ReportAllocs()
	b.SetParallelism(8)
	b.RunParallel(func(pb *testing.PB) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items/42", http.NoBody)
		w := &nullWriter{h: http.Header{}}

		for pb.Next() {
			h.ServeHTTP(w, req)
		}
	})
}
