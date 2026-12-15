// Package nosniff sets `X-Content-Type-Options: nosniff` on every response, so that a browser trusts the media type
// that the server declared and does not guess another one from the bytes (a text file served as a script, an upload
// served as HTML). It is a huma middleware ([New]) and has a plain [net/http] form ([Handler]).
//
// The header is set before the handler runs, with Set (never Add: it is never repeated), so it is on every response
// that goes through: the answers of the handlers, the errors that huma writes, a 304, a response that starts its
// headers early or streams. The 404 and 405 of a router are covered only by the [net/http] form placed around the
// router, because a huma middleware runs after the route matched. The 500 that the recovery package writes for a panic
// carries the header whatever the order. A handler that sets the header itself replaces it.
//
// The cost is one header set: the value is one slice that every response shares (net/http and huma replace the slice
// of a header and never write into it), so a request allocates nothing for it. Only this header: security headers are
// not bundled here.
package nosniff

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
)

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

const (
	headerName = "X-Content-Type-Options"
	headerVal  = "nosniff"
)

// New returns the huma middleware.
func New() Middleware {
	return func(ctx huma.Context, next func(huma.Context)) {
		ctx.SetHeader(headerName, headerVal)
		next(ctx)
	}
}

// Handler returns the [net/http] middleware.
func Handler() func(http.Handler) http.Handler {
	value := []string{headerVal}[:1:1]

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header()[headerName] = value

			next.ServeHTTP(w, r)
		})
	}
}
