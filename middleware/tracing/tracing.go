// Package tracing is OpenTelemetry server instrumentation for huma v2: a server span and the HTTP server request
// duration metric for every request, with the attributes and the metric of the OpenTelemetry HTTP semantic conventions
// (the same ones as the otelhttp instrumentation, which this package no longer calls).
//
// # How the span is started
//
// The package starts the span itself, with the attributes of the request given at start, so that a sampler sees them. A
// request that is not sampled keeps the response writer it was given when the metrics are off (see [WithoutMetrics]),
// and costs a few allocations. A sampled request, or any request while the metrics are on, gets a small wrapper that
// notes the status and the size of the response; it keeps [http.Hijacker] only when the writer below has it, and
// Flush, FlushError, ReadFrom and Unwrap ([http.ResponseController]) always. The instrumentation scope is the import
// path of this package.
//
// A huma middleware sees a [huma.Context], not an [http.Request]. [New] therefore hands the core a thin
// [http.Request] and [http.ResponseWriter] view of the huma context: method, URL, host, remote address, protocol, TLS
// state and the few request headers it reads (the propagator fields, User-Agent and X-Forwarded-For) go in; the
// status code comes back out. The inner handler calls next with the span context attached via [huma.WithContext].
//
// The route template is handed to the instrumentation as the request Pattern, which is
// how it learns http.route for net/http routers. The span is therefore
// named "METHOD /path/{template}" from the start (low cardinality) and the
// metrics carry the same http.route label.
//
// # Limits
//
// With [Handler], a panicking request is recorded on its span but is missing
// from the HTTP server metrics: reporting the 500 would mean writing
// it to the client before a recovery middleware decides on the response. [New]
// reports it, because its response view is not the client's.
//
// A huma middleware sees neither the raw request body nor the raw response
// writer, so compared with the otelhttp handler on a real [http.Handler]:
//
//   - http.server.request.body.size and http.server.response.body.size
//     (and the matching span attributes) are reported as 0: the bytes are
//     read and written by huma, not through the view.
//   - With [Handler], the response body size of a HEAD request is the bytes that the handler wrote (the otelhttp
//     handler counted what the handler hands to the writer), though net/http sends none of them: the access log and
//     the metrics say 0.
//   - WithMessageEvents ("read"/"write" span events) is not offered.
//   - Requests that never reach huma (unmatched routes: 404/405, raw
//     net/http handlers) are not seen; wrap those with [Handler].
//   - Only the request headers listed above are visible to the view, so a
//     custom propagator that reads other headers than the ones it declares in
//     Fields will not find them.
//   - A panic in a handler is not recorded as an error status.
//   - A panic is recorded with status code 500 on the span only when the response had not started. In [New] a response
//     counts as started when a final status was set on the huma context; a body written without a status is not seen
//     (the span gets the 500 although the client got a 200).
//
// # Cost
//
// The view is allocated for each request (nothing in it is pooled: the span processors and the handlers can still hold
// it when the request ends), and a filtered request is not traced at all. See the benchmarks in this package.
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
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/internal/panictext"
	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

type callKey struct{}

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

// call is the request/response view handed to the instrumentation.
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
// span, and reported to the metrics, only when the response had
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

// newCall returns the view of one request. It is allocated for each request and never reused: the span
// processors and the next handler (through the request context) can still hold it when the request ends.
func newCall(keys []string) *call {
	c := &call{hdr: make(http.Header, len(keys)), vals: make([][1]string, len(keys)), rhdr: http.Header{}}
	c.each = c.addHeader

	return c
}

// newMiddleware builds the huma middleware.
func newMiddleware(cfg *config, keys []string) Middleware {
	srv := newServer(cfg, false)
	inner := http.HandlerFunc(serveCall)

	return func(hctx huma.Context, next func(huma.Context)) {
		route := routeOf(hctx)
		if !cfg.admit(hctx, route) {
			next(hctx)

			return
		}

		c := newCall(keys)
		c.fill(hctx, next, route, keys, cfg.trusted)

		r := c.req.WithContext(context.WithValue(hctx.Context(), callKey{}, c))
		srv.serve(c, r, inner, nil, firstEntry(c.hdr.Get(forwardedFor)))
		if c.panicked {
			panic(c.panicValue)
		}
	}
}

// passthrough is the middleware when tracing is disabled.
func passthrough(ctx huma.Context, next func(huma.Context)) { next(ctx) }

// serveCall runs the rest of the huma chain from inside the instrumentation
// and reports the status to it. A request that does not carry a call is
// not one of ours and is ignored.
func serveCall(w http.ResponseWriter, r *http.Request) {
	c, ok := r.Context().Value(callKey{}).(*call)
	if !ok {
		return
	}
	defer func() {
		// Recover so the span is finished and the metrics are recorded; the
		// panic is raised again by New once the instrumentation returned.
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

// report tells the instrumentation the status of a request that ended by the panic v, and records the panic on the span
// unless it is an abort.
func (c *call) report(w http.ResponseWriter, r *http.Request, v any) {
	status := c.hctx.Status()
	// a status outside 100 to 999 was refused by the writer (a handler that recovered that panic and then aborted): the
	// context keeps it, but it was never sent
	started := status >= http.StatusContinue && status <= maxStatus && !startwriter.Interim(status)

	if isAbort(v) {
		// The client got a cut-short answer, or none: the span is an error with the abort as its exception, and has
		// the status that was sent (a 500 when nothing was, as for any panic). the status is read only when the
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
// [New], the response status is not reported to the metrics (writing a 500 would
// pre-empt the recovery middleware), so the panicking request is missing from
// the HTTP server metrics, and an SDK that records panics when a span ends
// adds its own exception event next to this one.
func Handler(next http.Handler, opts ...Option) http.Handler {
	cfg := newConfig(opts)
	if cfg.disabled() {
		return next
	}

	srv := newServer(cfg, true)
	traced := recordingHandler(next, cfg.nameFormatter)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := ""
		if lines := r.Header[forwardedFor]; cfg.trusted && len(lines) > 0 {
			// the client is the entry that can be believed (none: the peer); without trust the header is not read
			client = forwardedClient(lines[len(lines)-1])
		}
		srv.serve(w, r, traced, &routeHolder{}, client)
	})
}

type routeKey struct{}

// routeHolder carries the routing pattern out of the request copy of the instrumentation.
type routeHolder struct {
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

// nameSpan names the span after the route the router matched. it is done after the handler returns, but not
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
		// The mux sets r.Pattern on this request while routing, after the span started: put the
		// route on the span too (the instrumentation only uses it for the span name and the metrics).
		defer setRoute(trace.SpanFromContext(r.Context()), r)
		defer func() {
			if v := recover(); v != nil {
				// the span is named after the handler returns, not after it panicked or aborted.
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

// firstEntry is the first entry of an X-Forwarded-For value: what the view of [New] holds is one address that can be
// believed, or nothing.
func firstEntry(value string) string {
	entry, _, _ := strings.Cut(value, ",")

	return entry
}
