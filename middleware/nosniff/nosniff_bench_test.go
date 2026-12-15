package nosniff_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
)

// BenchmarkHandler is the cost of the header on a response that has no header yet.
func BenchmarkHandler(b *testing.B) {
	h := nosniff.Handler()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	hdr := http.Header{}
	w := &discard{h: hdr}

	b.ReportAllocs()

	for b.Loop() {
		clear(hdr)
		h.ServeHTTP(w, req)
	}
}

type discard struct{ h http.Header }

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(p []byte) (int, error) { return len(p), nil }
func (d *discard) WriteHeader(int)             {}
