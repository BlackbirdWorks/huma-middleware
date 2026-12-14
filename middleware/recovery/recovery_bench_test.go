package recovery_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"

	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
)

// outerHeaders is a response header map as the middleware outside recovery leave it (request ID, security headers,
// CORS, Vary): n headers of one value each.
func outerHeaders(n int) http.Header {
	h := make(http.Header, n)
	for i := range n {
		h.Set("X-Outer-"+strconv.Itoa(i), "value-"+strconv.Itoa(i))
	}

	return h
}

// BenchmarkRecovery measures the request that does not panic, by the number of response headers present when the
// request enters the middleware, in the huma form and in the net/http form.
func BenchmarkRecovery(b *testing.B) {
	logger := recovery.WithLogger(slog.New(slog.DiscardHandler))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
	payload := []byte("ok")
	for _, n := range []int{0, 1, 4, 8, 9} {
		name := strconv.Itoa(n)
		b.Run("huma/"+name, func(b *testing.B) {
			op := &huma.Operation{OperationID: "x", Path: "/x"}
			ctx := humatest.NewContext(op, req, &nullWriter{h: outerHeaders(n)})
			mw := recovery.New(nil, logger)
			next := func(c huma.Context) {
				c.SetStatus(http.StatusOK)
				_, _ = c.BodyWriter().Write(payload)
			}
			b.ReportAllocs()
			for b.Loop() {
				mw(ctx, next)
			}
		})
		b.Run("http/"+name, func(b *testing.B) {
			w := &nullWriter{h: outerHeaders(n)}
			h := recovery.Handler(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(payload)
			}))
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(w, req)
			}
		})
	}
}
