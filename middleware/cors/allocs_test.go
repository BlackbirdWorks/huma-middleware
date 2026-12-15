package cors_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/racedetect"
	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// TestAllocs pins what each request allocates on top of the handler, in both forms.
func TestAllocs(t *testing.T) { //nolint:paralleltest // AllocsPerRun panics in parallel tests
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}

	opts := []cors.Option{cors.WithOrigins(app), cors.WithHeaders(typeName)}
	plainMW, err := cors.Handler(opts...)
	require.NoError(t, err)

	humaMW, err := cors.New(opts...)
	require.NoError(t, err)

	empty, err := cors.Handler()
	require.NoError(t, err)

	reqs := map[string]*http.Request{
		"none":      newRequest(get, nil),
		"allowed":   newRequest(get, map[string]string{hOriginIn: app}),
		"refused":   newRequest(get, map[string]string{hOriginIn: evil}),
		"preflight": newRequest(options, preflight(map[string]string{hReqH: typeName})),
		"hostile":   newRequest(get, map[string]string{hOriginIn: hostileOrigins()[len(hostileOrigins())-2].origin}),
	}

	nop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	plain := plainMW(nop)
	nothing := empty(nop)
	hdr := http.Header{}
	w := &discard{h: hdr}

	humaRun := func(req *http.Request) func() {
		ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req.WithContext(context.Background()),
			&discard{h: hdr})

		return func() { clear(hdr); humaMW(ctx, func(huma.Context) {}) }
	}

	tests := []struct {
		run  func()
		name string
		want float64
	}{
		{name: "http no origin", run: func() { clear(hdr); plain.ServeHTTP(w, reqs["none"]) }, want: 1},
		{name: "http allowed", run: func() { clear(hdr); plain.ServeHTTP(w, reqs["allowed"]) }, want: 1},
		{name: "http refused", run: func() { clear(hdr); plain.ServeHTTP(w, reqs["refused"]) }, want: 1},
		{name: "http preflight", run: func() { clear(hdr); plain.ServeHTTP(w, reqs["preflight"]) }, want: 8},
		{name: "http hostile", run: func() { clear(hdr); plain.ServeHTTP(w, reqs["hostile"]) }, want: 1},
		{name: "http grants nothing", run: func() { clear(hdr); nothing.ServeHTTP(w, reqs["allowed"]) }, want: 0},
		{name: "huma no origin", run: humaRun(reqs["none"]), want: 2},
		{name: "huma allowed", run: humaRun(reqs["allowed"]), want: 5},
		{name: "huma preflight", run: humaRun(reqs["preflight"]), want: 9},
	}
	for _, tt := range tests { //nolint:paralleltest // AllocsPerRun panics in parallel tests
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, testing.AllocsPerRun(100, tt.run), 0)
		})
	}
}
