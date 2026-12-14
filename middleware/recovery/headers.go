package recovery

import (
	"maps"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"
)

// maxKept is how many response headers present when a request enters the middleware are remembered without an
// allocation. More than that are copied once (a rare, one-off cost): the usual outer middleware sets a handful.
const maxKept = 8

const (
	headerCacheControl       = "Cache-Control"
	headerContentTypeOptions = "X-Content-Type-Options"
	headerContentEncoding    = "Content-Encoding"
	headerContentLength      = "Content-Length"
	cacheNoStore             = "no-store"
	nosniff                  = "nosniff"
	encodingIdentity         = "identity"
)

// entryHeaders remembers the response headers present when a request enters the middleware: what the middleware
// outside it set (request ID, CORS, security headers, Vary of a compressor). It costs no allocation for up to
// [maxKept] headers holding up to [maxKept] values in all: the keys and the values are copied (a handler that changes
// a value of the response header in place, or appends to its slice, cannot change what is given back). More are
// copied once (a rare, one-off cost). It lives in the guard (huma, allocated for each request and never reused) or on
// the stack (net/http form) of one request.
type entryHeaders struct {
	h      http.Header // the live header map of the response, nil when it cannot be reached
	over   http.Header // a copy, when more than maxKept headers or values were present
	keys   [maxKept]string
	vals   [maxKept]string
	counts [maxKept]int // the number of values of each key, noValues for a nil slice
	nkeys  int
	nvals  int
}

// noValues marks a header that was present with a nil slice, which is not the same as an empty one.
const noValues = -1

// take notes the headers of h, the live header map of the response (nil: unreachable, nothing is noted).
func (e *entryHeaders) take(h http.Header) {
	e.h = h
	if len(h) > maxKept {
		e.over = h.Clone()

		return
	}
	for k, v := range h {
		if e.nvals+len(v) > maxKept {
			e.over = h.Clone()

			return
		}
		e.keys[e.nkeys] = k
		e.counts[e.nkeys] = noValues
		if v != nil {
			e.counts[e.nkeys] = len(v)
		}
		e.nkeys++
		e.nvals += copy(e.vals[e.nvals:], v)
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
		// one allocation for all the values; each slice is cut to its own length, so that an append goes to a new array
		all := slices.Clone(e.vals[:e.nvals])
		for i, k := range e.keys[:e.nkeys] {
			c := e.counts[i]
			if c == noValues {
				e.h[k] = nil

				continue
			}
			n := c
			e.h[k], all = all[:n:n], all[n:]
		}
	}
	// The length of the answer is the one of its own body: the server frames it; a length that an outer middleware set
	// was the length of a body that never comes.
	e.h.Del(headerContentLength)
	e.h.Set(headerCacheControl, cacheNoStore)
	e.h.Set(headerContentTypeOptions, nosniff)
}

func (e *entryHeaders) has(key string) bool {
	return slices.Contains(e.keys[:e.nkeys], key)
}

// headerMap returns the live response header map behind a huma context, found without importing an adapter: the
// contexts that wrap another one (the guard of this package, the compressor, the loggers) offer Unwrap, and the
// context of an adapter hands out its [http.ResponseWriter] as the body writer. nil when the chain ends in a context
// that hides the writer (the validator context of the etag middleware, an adapter that is not built on a
// [http.ResponseWriter]).
func headerMap(ctx huma.Context) http.Header {
	var h http.Header
	func() {
		// A context of another library can panic in BodyWriter; this runs before the request is guarded, and must not
		// turn a request that the handler might answer into a failed one: no map is reached, and the fallback applies.
		defer func() { _ = recover() }()
		h = writerHeader(ctx)
	}()

	return h
}

func writerHeader(ctx huma.Context) http.Header {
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

// maxDepth bounds the walk through the wrapped contexts: a chain is a handful of middleware deep, and a context whose
// Unwrap returns itself, or a loop of two, must not hang every request.
const maxDepth = 256

// walk calls fn for ctx and for every context that it wraps, from the outermost to the one of the adapter, at most
// [maxDepth] of them.
func walk(ctx huma.Context, fn func(huma.Context)) {
	for range maxDepth {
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
// the answer under them). Content-Encoding is set to identity because it must say something that is true of the plain
// body of the 500: the value the handler set (gzip) would make a client fail to decode it, and an empty value goes out
// as an empty header line (huma.Context cannot remove one). RFC 9110 section 8.4.1 says a sender SHOULD NOT send
// identity there, but clients accept it and it is the lesser harm; this is only the fallback for a context that hides
// its writer.
func overwrite(ctx huma.Context) {
	ctx.SetHeader(headerCacheControl, cacheNoStore)
	ctx.SetHeader(headerContentEncoding, encodingIdentity)
	ctx.SetHeader(headerContentTypeOptions, nosniff)
}
