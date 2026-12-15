package cors_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

type discard struct{ h http.Header }

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(p []byte) (int, error) { return len(p), nil }
func (d *discard) WriteHeader(int)             {}

// BenchmarkCORS measures a request with no Origin, one from an allowed origin and a preflight, in both forms.
func BenchmarkCORS(b *testing.B) {
	opts := []cors.Option{cors.WithOrigins(app, "https://other.example.com"), cors.WithHeaders("Content-Type")}
	rows := []struct {
		headers map[string]string
		name    string
		method  string
	}{
		{name: "no origin", method: http.MethodGet},
		{name: "allowed origin", method: http.MethodGet, headers: map[string]string{hOriginIn: app}},
		{
			name:    "origin not allowed",
			method:  http.MethodGet,
			headers: map[string]string{hOriginIn: evil},
		},
		{name: "preflight", method: http.MethodOptions, headers: map[string]string{
			hOriginIn: app, hReqM: postText, hReqH: "content-type",
		}},
	}

	for _, tt := range rows {
		req := newRequest(tt.method, tt.headers)

		b.Run("http/"+tt.name, func(b *testing.B) {
			mw, err := cors.Handler(opts...)
			require.NoError(b, err)

			hdr := http.Header{}
			w := &discard{h: hdr}
			h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

			b.ReportAllocs()

			for b.Loop() {
				clear(hdr)
				h.ServeHTTP(w, req)
			}
		})
		b.Run("huma/"+tt.name, func(b *testing.B) {
			mw, err := cors.New(opts...)
			require.NoError(b, err)

			hdr := http.Header{}
			ctx := humatest.NewContext(
				&huma.Operation{OperationID: "x", Path: "/x"},
				req.WithContext(context.Background()),
				&discard{h: hdr},
			)
			next := func(huma.Context) {}

			b.ReportAllocs()

			for b.Loop() {
				clear(hdr)
				mw(ctx, next)
			}
		})
	}
}
