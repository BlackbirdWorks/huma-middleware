package recovery

import (
	"maps"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"
)

// maxKept is how many response headers present when a request enters the middleware are remembered one by one. More
// are copied once with [http.Header.Clone] (a rare, one-off cost): the usual outer middleware sets a handful.
const maxKept = 8

// maxInline is how many of them live inside the guard of the request: the guard is allocated for each request, so
// every inline slot is zeroed and scanned by the collector on every request, also when nothing panics. Five to
// [maxKept] headers cost one allocation of their own, exactly as large as they need.
const maxInline = 4

const (
	headerCacheControl       = "Cache-Control"
	headerContentTypeOptions = "X-Content-Type-Options"
	headerContentEncoding    = "Content-Encoding"
	headerContentLength      = "Content-Length"
	cacheNoStore             = "no-store"
	nosniff                  = "nosniff"
	encodingIdentity         = "identity"
)

// slot is a response header with its one value, as it was when the request entered. A string header is an exact copy
// of the text (strings are immutable), so a handler that changes the value of the response header in place, or appends
// to its slice, cannot change what is given back.
type slot struct{ key, val string }

// entryHeaders remembers the response headers present when a request enters the middleware: what the middleware
// outside it set (request ID, CORS, security headers, Vary of a compressor). No headers cost nothing, and up to
// [maxInline] headers with one value each cost no allocation. More headers than that, up to [maxKept], cost one
// allocation. A header with no value, a nil or an empty slice, or with several values, and more than [maxKept]
// headers, are copied once with [http.Header.Clone] (a rare, one-off cost). It lives in the guard (huma, allocated for
// each request and never reused) or on the stack (net/http form) of one request.
type entryHeaders struct {
	h      http.Header // the live header map of the response, nil when it cannot be reached
	over   http.Header // a copy, for the headers that do not fit the slots
	inline [maxInline]slot
	more   []slot // the headers, when there are more than maxInline of them
	n      int    // the number of slots of inline in use
}

// take notes the headers of h, the live header map of the response (nil: unreachable, nothing is noted).
func (e *entryHeaders) take(h http.Header) {
	e.h = h
	if len(h) == 0 {
		return
	}
	if len(h) > maxKept {
		e.over = h.Clone()

		return
	}
	if len(h) > maxInline {
		e.takeMore(h)

		return
	}
	// The slots are written by index: slicing the array of the entry would make the entry escape to the heap in the
	// net/http form.
	i := 0
	for k, v := range h {
		if len(v) != 1 {
			e.over = h.Clone()

			return
		}
		e.inline[i] = slot{key: k, val: v[0]}
		i++
	}
	e.n = i
}

// takeMore notes the headers of h when there are more than [maxInline] of them.
func (e *entryHeaders) takeMore(h http.Header) {
	more := make([]slot, 0, len(h))
	for k, v := range h {
		if len(v) != 1 {
			e.over = h.Clone()

			return
		}
		more = append(more, slot{key: k, val: v[0]})
	}
	e.more = more
}

// slots returns the headers noted by take.
func (e *entryHeaders) slots() []slot {
	if e.more != nil {
		return e.more
	}

	return e.inline[:e.n]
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
		s := e.slots()
		for k := range e.h {
			if !slices.ContainsFunc(s, func(sl slot) bool { return sl.key == k }) {
				delete(e.h, k)
			}
		}
		// one allocation for all the values; each slice is cut to its own length, so that an append goes to a new array
		all := make([]string, len(s))
		for i, sl := range s {
			all[i] = sl.val
			e.h[sl.key] = all[i : i+1 : i+1]
		}
	}
	// The length of the answer is the one of its own body: the server frames it; a length that an outer middleware set
	// was the length of a body that never comes.
	e.h.Del(headerContentLength)
	e.h.Set(headerCacheControl, cacheNoStore)
	e.h.Set(headerContentTypeOptions, nosniff)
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
