// Package nosniff sets `X-Content-Type-Options: nosniff` on every response, so that a browser trusts the media type
// that the server declared and does not guess another one from the bytes (a text file served as a script, an upload
// served as HTML). It is a huma middleware ([New]) and has a plain [net/http] form ([Handler]).
//
// The header is written when the headers are sent (a final status, the first body byte, a flush, a copy through
// [io.ReaderFrom], a hijack), or when the handler returns without having written anything, and it replaces any value
// of that header (in any case of its name) that the handler or a later middleware set: the handler can not turn it off
// by setting it to another value or deleting it. So it is on every response that goes through: the answers of the
// handlers, the errors that huma writes, a 304, a HEAD, a response that starts its headers early or streams, and the
// 500 of a recovered panic whatever the order. The 404 and 405 of a router are covered only by the [net/http] form
// placed around the router, because a huma middleware runs after the route matched. In the huma form, a write of the
// handler to this header is dropped.
//
// The cost is one allocation per request, the state of the wrapper of the response: the headers are committed by it.
// Only this header: security headers are not bundled here.
package nosniff

import (
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/internal/commitwriter"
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
		var req request

		defer req.slot.Finish()

		next(req.slot.Wrap(ctx, &req))
	}
}

// Handler returns the [net/http] middleware.
func Handler() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := &httpRequest{}

			defer req.slot.Finish()

			next.ServeHTTP(req.slot.Wrap(w, req), r)
		})
	}
}

// request is the state of one request of the huma form.
type request struct {
	slot commitwriter.CtxSlot
}

// Filter drops the writes to the header: it is written when the headers are sent.
func (*request) Filter(name, _ string, _ bool) bool { return !strings.EqualFold(name, headerName) }

// CommitCtx writes the header.
func (*request) CommitCtx(ctx huma.Context) { ctx.SetHeader(headerName, headerVal) }

// httpRequest is the state of one request of the net/http form.
type httpRequest struct {
	slot commitwriter.Slot
	// val is the value of the header of this response: memory of the request, so that no slice is shared with another.
	val [1]string
}

// Commit writes the header, and removes the same header under any other case of its name.
func (r *httpRequest) Commit(h http.Header) {
	for name := range h {
		if strings.EqualFold(name, headerName) {
			delete(h, name)
		}
	}

	r.val[0] = headerVal
	h[headerName] = r.val[:1:1]
}
