package nosniff_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/internal/racedetect"
	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
)

// TestAllocs pins what each request allocates on top of the handler: the state of the wrapper, and the header value.
func TestAllocs(t *testing.T) { //nolint:paralleltest // AllocsPerRun panics in parallel tests
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}

	hdr := http.Header{}
	w := &discard{h: hdr}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	plain := nosniff.Handler()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	mw := nosniff.New()
	ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/"}, req, &discard{h: hdr})

	tests := []struct {
		run  func()
		name string
		want float64
	}{
		{name: "http", run: func() { clear(hdr); plain.ServeHTTP(w, req) }, want: 1},
		{name: "huma", run: func() { clear(hdr); mw(ctx, func(huma.Context) {}) }, want: 2},
	}
	for _, tt := range tests { //nolint:paralleltest // AllocsPerRun panics in parallel tests
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, testing.AllocsPerRun(100, tt.run), 0)
		})
	}
}
