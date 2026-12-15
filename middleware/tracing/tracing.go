// Package tracing is OpenTelemetry server instrumentation for huma v2 built on
// [go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp].
//
// # How otelhttp is reused
//
// otelhttp only offers an [http.Handler]; huma middleware sees a [huma.Context].
// New therefore builds one otelhttp handler at construction time and, per
// request, drives it through a thin [http.Request] and
// [http.ResponseWriter] view of the huma context: method, URL, host, remote
// address, protocol, TLS state and the few request headers otelhttp reads (the
// propagator fields, User-Agent and X-Forwarded-For) go in; the status code
// comes back out. The inner handler calls next with the span context attached
// via [huma.WithContext] and reports [huma.Context.Status] to otelhttp, so
// span naming, attributes, status mapping (5xx is an error), propagation and
// the HTTP server metrics are otelhttp's own code, not a copy of it.
//
// The route template is handed to otelhttp as the request Pattern, which is
// how otelhttp learns http.route for net/http routers. The span is therefore
// named "METHOD /path/{template}" from the start (low cardinality) and the
// metrics carry the same http.route label.
//
// # Limits
//
// With [Handler], a panicking request is recorded on its span but is missing
// from the HTTP server metrics: reporting the 500 to otelhttp would mean writing
// it to the client before a recovery middleware decides on the response. [New]
// reports it, because its response view is not the client's.
//
// A huma middleware sees neither the raw request body nor the raw response
// writer, so compared with otelhttp on a real [http.Handler]:
//
//   - http.server.request.body.size and http.server.response.body.size
//     (and the matching span attributes) are reported as 0: the bytes are
//     read and written by huma, not through the view.
//   - With [Handler], the response body size of a HEAD request is the bytes that the handler wrote (otelhttp counts
//     what the handler hands to the writer), though net/http sends none of them: the access log and the metrics say 0.
//   - WithMessageEvents ("read"/"write" span events) is not offered.
//   - Requests that never reach huma (unmatched routes: 404/405, raw
//     net/http handlers) are not seen; wrap those with [Handler].
//   - Only the request headers listed above are visible to the view, so a
//     custom propagator that reads other headers than the ones it declares in
//     Fields will not find them.
//   - A panic in a handler is not recorded as an error status by otelhttp.
//   - A panic is recorded with status code 500 on the span only when the response had not started. In [New] a response
//     counts as started when a final status was set on the huma context; a body written without a status is not seen
//     (the span gets the 500 although the client got a 200).
//
// # Cost
//
// The view is allocated for each request (nothing in it is pooled: otelhttp and the handlers can still hold it
// when the request ends), and a filtered request never enters otelhttp. See the benchmarks in this package.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/internal/panictext"
	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// operationName is the otelhttp "operation" argument. It is unused because the
// span name always comes from the span name formatter.
const operationName = "huma"

type callKey struct{}

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

// call is the request/response view handed to otelhttp.
type call struct {
	req        http.Request
	hctx       huma.Context
	panicValue any
	hdr        http.Header
	rhdr       http.Header
	next       func(huma.Context)
	// each is addHeader as a value, created once so that copying headers does not allocate.
	each func(name, value string)
	url  url.URL
	vals [][1]string
	// used counts the entries of vals taken by addHeader.
	used     int
	status   int
	panicked bool
}

// Header implements [http.ResponseWriter].
func (c *call) Header() http.Header { return c.rhdr }

// Write implements [http.ResponseWriter]; the body is not observable.
func (c *call) Write(p []byte) (int, error) { return len(p), nil }

// WriteHeader implements [http.ResponseWriter].
func (c *call) WriteHeader(code int) { c.status = code }

// New returns the tracing middleware for huma.
//
// When tracing and metrics are both disabled (see [WithEnabled]) it returns a
// pass-through that adds no allocation. When the rest of the chain panics, the
// panic is recorded on the span (exception event with a stack trace, error
// status), the span is ended, and the panic then continues with its original
// value for a recovery middleware to handle. Status code 500 is set on the
// span, and reported to otelhttp for its metrics, only when the response had
// not started; otherwise the real status stays. Here "started" means that a
// final status was set on the huma context: a body written without setting a
// status is not seen (use [Handler] around the router when that matters). An [http.ErrAbortHandler] is not a panic of
// the handler: the span is an error with the abort as its one exception, and has the status that was sent (500 when
// none was), and the abort is raised again as it is.
func New(opts ...Option) Middleware {
	cfg := newConfig(opts)
	if cfg.disabled() {
		return passthrough
	}
	var keys []string
	if cfg.explicitPropagator {
		keys = headerKeys(cfg.propagator)
	}

	return newMiddleware(cfg, keys)
}

// newCall returns the view of one request. It is allocated for each request and never reused: otelhttp, the span
// processors and the next handler (through the request context) can still hold it when the request ends.
func newCall(keys []string) *call {
	c := &call{hdr: make(http.Header, len(keys)), vals: make([][1]string, len(keys)), rhdr: http.Header{}}
	c.each = c.addHeader

	return c
}

// newMiddleware builds the huma middleware.
func newMiddleware(cfg *config, keys []string) Middleware {
	inner := otelhttp.NewHandler(http.HandlerFunc(serveCall), operationName, cfg.otelOptions(false)...)

	return func(hctx huma.Context, next func(huma.Context)) {
		route := routeOf(hctx)
		if !cfg.admit(hctx, route) {
			next(hctx)

			return
		}

		c := newCall(keys)
		c.fill(hctx, next, route, keys, cfg.trusted)

		r := c.req.WithContext(context.WithValue(hctx.Context(), callKey{}, c))
		inner.ServeHTTP(c, r)
		if c.panicked {
			panic(c.panicValue)
		}
	}
}

// passthrough is the middleware when tracing is disabled.
func passthrough(ctx huma.Context, next func(huma.Context)) { next(ctx) }

// serveCall runs the rest of the huma chain from inside the otelhttp handler
// and reports the status to otelhttp. A request that does not carry a call is
// not one of ours and is ignored.
func serveCall(w http.ResponseWriter, r *http.Request) {
	c, ok := r.Context().Value(callKey{}).(*call)
	if !ok {
		return
	}
	defer func() {
		// Recover so otelhttp finishes the span and records the metrics; the
		// panic is raised again by New once otelhttp returned.
		if v := recover(); v != nil {
			c.panicked, c.panicValue = true, v
			c.report(w, r, v)
		}
	}()
	c.next(huma.WithContext(c.hctx, r.Context()))
	if s := c.hctx.Status(); s > 0 {
		w.WriteHeader(s)
	}
}

// report tells otelhttp the status of a request that ended by the panic v, and records the panic on the span unless it
// is an abort.
func (c *call) report(w http.ResponseWriter, r *http.Request, v any) {
	status := c.hctx.Status()
	// a status outside 100 to 999 was refused by the writer (a handler that recovered that panic and then aborted): the
	// context keeps it, but it was never sent
	started := status >= http.StatusContinue && status <= maxStatus && !startwriter.Interim(status)

	if isAbort(v) {
		// The client got a cut-short answer, or none: the span is an error with the abort as its exception, and has
		// the status that was sent (a 500 when nothing was, as for any panic). otelhttp reads the status only when the
		// handler returns, so the abort is raised again by New, as every panic is.
		abortErr, _ := v.(error)
		span := trace.SpanFromContext(r.Context())
		span.RecordError(abortErr, trace.WithStackTrace(true))
		span.SetStatus(codes.Error, abortErr.Error())
		if !started {
			status = http.StatusInternalServerError
		}
		w.WriteHeader(status)

		return
	}

	if !started {
		status = http.StatusInternalServerError
	}

	recordPanic(trace.SpanFromContext(r.Context()), v, started)
	w.WriteHeader(status)
}

// maxStatus is the highest status code net/http takes.
const maxStatus = 999

// PanicError is the error recorded on a span for a panic.
type PanicError struct {
	// Value is what was passed to panic, always the original value whatever its length.
	Value any

	// text is the bounded text of Value, used by Error when Value is longer than [maxPanicRunes] runes.
	text string
	// cut is true when text replaces the text of Value.
	cut bool
}

// maxPanicRunes bounds the text of a panic value on the span, like the default of recovery.WithMaxValueRunes.
const maxPanicRunes = 1024

// Error implements error. The text of a value longer than [maxPanicRunes] runes is cut to that bound; Value is
// not changed.
func (e *PanicError) Error() string {
	if e.cut {
		return "panic: " + e.text
	}

	return fmt.Sprintf("panic: %v", e.Value)
}

// isAbort reports whether the panic value is [http.ErrAbortHandler], a deliberate
// abort of the response rather than a failure: it is not recorded as a panic and goes
// straight through.
func isAbort(v any) bool {
	err, ok := v.(error)

	return ok && errors.Is(err, http.ErrAbortHandler)
}

// recordPanic records a panic on the span: an exception event with the stack and the error status, with the value
// as text of at most [maxPanicRunes] runes. Status code 500 is set only when the response had not started
// (started is false): after a started response the status is not a 500 of ours, which is the rule of the recovery
// middleware too.
func recordPanic(span trace.Span, v any, started bool) {
	err := &PanicError{Value: v}
	if text, wasCut := panictext.Of(v, maxPanicRunes); wasCut {
		err.text, err.cut = text, true
	}
	span.RecordError(err, trace.WithStackTrace(true))
	span.SetStatus(codes.Error, err.Error())
	if !started {
		span.SetAttributes(attribute.Int("http.response.status_code", http.StatusInternalServerError))
	}
}

// Handler wraps a plain [http.Handler] with the same instrumentation and
// options, for routes that bypass huma and for requests huma never routes.
// The route comes from the request Pattern set by [http.ServeMux]; without it
// spans are named after the method only. Options that take a [huma.Context]
// have no effect here; use [WithRequestFilter] instead of [WithFilter].
//
// A panic in next is recorded on the span like in [New] and raised again. Unlike
// [New], the response status is not reported to otelhttp (writing a 500 would
// pre-empt the recovery middleware), so the panicking request is missing from
// the HTTP server metrics, and an SDK that records panics when a span ends
// adds its own exception event next to this one.
func Handler(next http.Handler, opts ...Option) http.Handler {
	cfg := newConfig(opts)
	if cfg.disabled() {
		return next
	}

	inner := otelhttp.NewHandler(
		recordingHandler(next, cfg.nameFormatter),
		operationName,
		cfg.otelOptions(true)...)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// otelhttp serves a copy of the request, on which the router sets the pattern and a handler
		// parses the multipart form: give both back to the request this handler received, so the
		// wrappers around it (and net/http, for the upload files) see them.
		h := &routeHolder{}
		r2 := r.WithContext(context.WithValue(r.Context(), routeKey{}, h))
		if len(r.Header[forwardedFor]) > 0 {
			// otelhttp reads the client from the first entry, before the sampler runs: it is given a request whose header
			// holds the entry that can be believed (none: the peer), and recordingHandler gives the application the
			// original header
			h.header = r.Header
			r2.Header = r.Header.Clone()
			r2.Header.Del(forwardedFor)
			if cfg.trusted {
				if client := forwardedClient(lastValue(r.Header[forwardedFor])); client != "" {
					r2.Header.Set(forwardedFor, client)
				}
			}
		}
		defer func() {
			if r2.MultipartForm != nil {
				r.MultipartForm = r2.MultipartForm
			}
			if h.pattern != "" {
				r.Pattern = h.pattern
			}
		}()
		inner.ServeHTTP(w, r2)
	})
}

type routeKey struct{}

// routeHolder carries the routing pattern out of the request copy of otelhttp.
type routeHolder struct {
	pattern string
	// header is the header of the request as the client sent it, when the one of the request that otelhttp got differs.
	header http.Header
	// slot is the storage of the writer that notes whether the response started, held here so that it costs no
	// allocation of its own when the logging middleware is not outside this one.
	slot startwriter.Slot
}

// setRoute sets http.route on the span from the pattern the router matched: the method and
// the host are removed, "GET example.com/x/{id}" is "/x/{id}". Unmatched requests get none, and a span that is not
// recording (not sampled) takes nothing, so nothing is built for it.
func setRoute(span trace.Span, r *http.Request) {
	route := routePart(r.Pattern)
	if route == "" || !span.IsRecording() {
		return
	}
	span.SetAttributes(attribute.String("http.route", route))
}

// nameSpan names the span after the route the router matched. otelhttp does it after the handler returns, but not
// when the handler panicked, so the panic path does it here.
func nameSpan(span trace.Span, r *http.Request, formatter func(method, route string) string) {
	route := routePart(r.Pattern)
	if route == "" {
		return
	}
	if formatter == nil {
		formatter = func(method, route string) string { return method + " " + route }
	}
	span.SetName(formatter(r.Method, route))
}

// recordingHandler records a panic of next on the active span and raises it again.
func recordingHandler(next http.Handler, formatter func(method, route string) string) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Only Handler builds this handler, and it always puts the holder in the context.
		h, _ := r.Context().Value(routeKey{}).(*routeHolder)
		w, slot := reqlog.WrapStartIn(r.Context(), rw, &h.slot)
		if h.header != nil {
			r.Header = h.header
		}
		// The mux sets r.Pattern on this request while routing, after the span started: put the
		// route on the span too (otelhttp only uses it for the span name and the metrics).
		defer setRoute(trace.SpanFromContext(r.Context()), r)
		defer func() { h.pattern = r.Pattern }()
		defer func() {
			if v := recover(); v != nil {
				// otelhttp names the span after the handler returns, not after it panicked or aborted.
				nameSpan(trace.SpanFromContext(r.Context()), r, formatter)
				if isAbort(v) {
					// the SDK adds the exception event when the span ends; the status is the error of a cut-short answer
					abortErr, _ := v.(error)
					trace.SpanFromContext(r.Context()).SetStatus(codes.Error, abortErr.Error())
				} else {
					recordPanic(trace.SpanFromContext(r.Context()), v, slot.Started())
				}
				panic(v)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func lastValue(v []string) string {
	if len(v) == 0 {
		return ""
	}

	return v[len(v)-1]
}

func routeOf(ctx huma.Context) string {
	if op := ctx.Operation(); op != nil {
		return op.Path
	}

	return ""
}

func headerKeys(p propagation.TextMapPropagator) []string {
	keys := []string{"User-Agent"}
	for _, f := range p.Fields() {
		k := http.CanonicalHeaderKey(f)
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}

	return keys
}

func (c *call) fill(hctx huma.Context, next func(huma.Context), route string, keys []string, trusted bool) {
	c.hctx, c.next = hctx, next
	c.url = hctx.URL()
	v := hctx.Version()
	c.req = http.Request{
		Method:     hctx.Method(),
		URL:        &c.url,
		Proto:      v.Proto,
		ProtoMajor: v.ProtoMajor,
		ProtoMinor: v.ProtoMinor,
		Header:     c.hdr,
		Host:       hctx.Host(),
		RemoteAddr: hctx.RemoteAddr(),
		TLS:        hctx.TLS(),
		Pattern:    route,
	}
	if keys == nil {
		hctx.EachHeader(c.each)
	} else {
		for i, k := range keys {
			if val := hctx.Header(k); val != "" {
				c.vals[i][0] = val
				c.hdr[k] = c.vals[i][:]
			}
		}
	}
	// any client can write it, and a propagator can name it in its fields: it is set below, from the one entry that can
	// be believed, or not at all
	delete(c.hdr, forwardedFor)
	if trusted {
		var last string
		hctx.EachHeader(func(name, value string) {
			if strings.EqualFold(name, forwardedFor) {
				last = value
			}
		})
		if ip := forwardedClient(last); ip != "" {
			c.hdr[forwardedFor] = []string{ip}
		}
	}
}

const forwardedFor = "X-Forwarded-For"

// forwardedClient returns the client address that a trusted caller wrote, from the value of the last X-Forwarded-For
// line: its right-most entry. The caller is the peer of the connection and appends the address it saw, so the entries
// on its left are what the client or hops before it claimed. It is empty when that entry is not an IP address (the peer
// of the connection is used then). The work is bounded by the length of the entry, not of the header.
func forwardedClient(value string) string {
	entry := value
	if _, after, found := strings.CutLast(value, ","); found {
		entry = after
	}
	entry = strings.TrimSpace(entry)
	if len(entry) > maxAddrLen {
		return ""
	}
	if ap, err := netip.ParseAddrPort(entry); err == nil {
		return ap.Addr().String()
	}
	if a, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil {
		return a.String()
	}

	return ""
}

// maxAddrLen is longer than any textual IP address with a port.
const maxAddrLen = 64

// addHeader copies one request header into the view, for propagators that are not known up front.
func (c *call) addHeader(name, value string) {
	key := http.CanonicalHeaderKey(name)
	if _, dup := c.hdr[key]; dup {
		c.hdr.Add(key, value)

		return
	}
	if c.used == len(c.vals) {
		c.vals = append(c.vals, [1]string{})
	}
	c.vals[c.used][0] = value
	c.hdr[key] = c.vals[c.used][:]
	c.used++
}
