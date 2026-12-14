package recovery

import (
	"maps"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
)

// maxKept is how many response headers present when a request enters the middleware are remembered without an
// allocation. More than that are copied once (a rare, one-off cost): the usual outer middleware sets a handful.
const maxKept = 8

const (
	headerCacheControl    = "Cache-Control"
	headerContentEncoding = "Content-Encoding"
	headerContentLength   = "Content-Length"
	cacheNoStore          = "no-store"
	encodingIdentity      = "identity"
)

// kept is one header that was on the response when the request entered the middleware.
type kept struct {
	key    string
	values []string
}

// entryHeaders remembers the response headers present when a request enters the middleware: what the middleware
// outside it set (request ID, CORS, security headers, Vary of a compressor). It costs no allocation for up to
// [maxKept] headers. It lives in the guard (huma) or on the stack (net/http form) of one request.
type entryHeaders struct {
	h      http.Header // the live header map of the response, nil when it cannot be reached
	over   http.Header // a copy, when more than maxKept headers were present
	list   [maxKept]kept
	listed int
}

// take notes the headers of h, the live header map of the response (nil: unreachable, nothing is noted).
func (e *entryHeaders) take(h http.Header) {
	e.h = h
	if len(h) > maxKept {
		e.over = h.Clone()

		return
	}
	for k, v := range h {
		e.list[e.listed] = kept{key: k, values: v}
		e.listed++
	}
}

// reachable reports whether the live header map is known.
func (e *entryHeaders) reachable() bool { return e.h != nil }

// reset gives the response the headers it had at entry, and none of those that the handler and the middleware inside
// set, and then the headers of the answer of the middleware itself. It must only be called before the response
// started.
func (e *entryHeaders) reset() {
	if e.over != nil {
		clear(e.h)
		maps.Copy(e.h, e.over)
	} else {
		for k := range e.h {
			if !e.has(k) {
				delete(e.h, k)
			}
		}
		for _, k := range e.list[:e.listed] {
			e.h[k.key] = k.values
		}
	}
	// The length of the answer is the one of its own body: the server frames it; a length that an outer middleware set
	// was the length of a body that never comes.
	e.h.Del(headerContentLength)
	e.h.Set(headerCacheControl, cacheNoStore)
}

func (e *entryHeaders) has(key string) bool {
	for _, k := range e.list[:e.listed] {
		if k.key == key {
			return true
		}
	}

	return false
}

// headerMap returns the live response header map behind a huma context, found without importing an adapter: the
// contexts that wrap another one (the guard of this package, the compressor, the loggers) offer Unwrap, and the
// context of an adapter hands out its [http.ResponseWriter] as the body writer. nil when the chain ends in a context
// that hides the writer (the validator context of the etag middleware, an adapter that is not built on a
// [http.ResponseWriter]).
func headerMap(ctx huma.Context) http.Header {
	var base huma.Context
	walk(ctx, func(c huma.Context) { base = c })
	hw, ok := base.BodyWriter().(interface{ Header() http.Header })
	if !ok {
		return nil
	}

	return hw.Header()
}

// headerForgetter is implemented by the contexts that hold response headers back or note them to decide something later
// (the compressor holds Content-Length and ETag until the body starts): the middleware tells them, when it resets the
// headers of the response, to drop what the handler set through them.
type headerForgetter interface{ ForgetHeaders() }

// forgetHeaders tells every context of the chain that holds headers to drop what it noted.
func forgetHeaders(ctx huma.Context) {
	walk(ctx, func(c huma.Context) {
		if f, ok := c.(headerForgetter); ok {
			f.ForgetHeaders()
		}
	})
}

// walk calls fn for ctx and for every context that it wraps, from the outermost to the one of the adapter.
func walk(ctx huma.Context, fn func(huma.Context)) {
	for {
		fn(ctx)
		u, ok := ctx.(interface{ Unwrap() huma.Context })
		if !ok {
			return
		}
		next := u.Unwrap()
		if next == nil {
			return
		}
		ctx = next
	}
}

// overwrite is the fallback for a context whose header map cannot be reached: huma.Context has no way to remove a
// header, so the headers that matter for a shared cache and for the framing of the answer are set to values that are
// right for the 500. Set-Cookie, ETag, Last-Modified and the like stay (the no-store policy keeps a cache from storing
// the answer under them).
func overwrite(ctx huma.Context) {
	ctx.SetHeader(headerCacheControl, cacheNoStore)
	ctx.SetHeader(headerContentEncoding, encodingIdentity)
}
