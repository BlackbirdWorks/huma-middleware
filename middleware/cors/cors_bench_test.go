package cors_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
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
	// the policy that allows all the names of the long list, so that the check reaches the end of it
	long := []cors.Option{
		cors.WithOrigins(app, "https://other.example.com"),
		cors.WithHeaders(strings.Split(names(cors.MaxRequestHeaders), ",")...),
	}
	hundred := make([]string, 100)
	for i := range hundred {
		hundred[i] = "X-Field-" + strconv.Itoa(i)
	}

	rows := []struct {
		headers map[string]string
		opts    []cors.Option
		name    string
		method  string
		vary    []string
	}{
		{name: "no origin", method: http.MethodGet},
		{name: "allowed origin", method: http.MethodGet, headers: map[string]string{hOriginIn: app}},
		{
			name:    "origin not allowed",
			method:  http.MethodGet,
			headers: map[string]string{hOriginIn: evil},
		},
		{
			name:    "64 KiB origin",
			method:  http.MethodGet,
			headers: map[string]string{hOriginIn: hostileOrigins()[24].origin},
		},
		{name: "100 vary lines", method: http.MethodGet, headers: map[string]string{hOriginIn: app}, vary: hundred},
		{name: "preflight 64 names", opts: long, method: http.MethodOptions, headers: map[string]string{
			hOriginIn: app, hReqM: postText, hReqH: names(cors.MaxRequestHeaders),
		}},
		{name: "preflight", method: http.MethodOptions, headers: map[string]string{
			hOriginIn: app, hReqM: postText, hReqH: typeName,
		}},
	}

	for _, tt := range rows {
		req := newRequest(tt.method, tt.headers)
		policy := opts
		if tt.opts != nil {
			policy = tt.opts
		}

		b.Run("http/"+tt.name, func(b *testing.B) {
			mw, err := cors.Handler(policy...)
			require.NoError(b, err)

			hdr := http.Header{}
			w := &discard{h: hdr}
			h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

			b.ReportAllocs()

			for b.Loop() {
				clear(hdr)

				if tt.vary != nil {
					hdr[hVary] = tt.vary
				}

				h.ServeHTTP(w, req)
			}
		})
		b.Run("huma/"+tt.name, func(b *testing.B) {
			mw, err := cors.New(policy...)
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

				if tt.vary != nil {
					hdr[hVary] = tt.vary
				}

				mw(ctx, next)
			}
		})
	}
}
