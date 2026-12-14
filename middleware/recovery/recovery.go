// Package recovery turns a panic in a handler into a logged error and a 500
// response, and keeps the process serving. It is a huma middleware ([New]) and
// has a plain [net/http] form ([Handler]) sharing the same core.
//
// When a panic is recovered:
//
//   - it is logged at error level with the panic value and the stack, through
//     the request logger of the logging package ([logging.FromContext], which
//     falls back to [slog.Default]) or the logger given with [WithLogger];
//   - the active span, if there is one that is still recording, gets the
//     exception (with the stack), the error status and status code 500 (the
//     OpenTelemetry API only; no SDK is imported); the status code is set only when
//     the response had not started, because then it is the one this middleware
//     writes;
//   - if nothing was written yet, a 500 response is written: through huma's
//     error model by default (huma.WriteErr), or by the function given with
//     [WithHandler] / [WithRequestHandler];
//   - the function given with [WithOnPanic], if any, is called last;
//   - if the response had already started, the middleware raises [http.ErrAbortHandler] when it is done, which is
//     what net/http does for a handler that panics: the server closes the connection without a second log line, so
//     the client sees a truncated response (an unexpected EOF, or a reset stream) instead of a body that looks
//     complete. The middleware outside this one sees that abort pass through.
//
// The panic value is written to the log record and to the span as text of at
// most [WithMaxValueRunes] runes (1024 by default).
//
// [http.ErrAbortHandler] is not recovered or logged: it is the standard way for a handler
// to abort a response, and it is raised again as the net/http contract says.
//
// # What the 500 carries
//
// The 500 is the answer of this middleware, not the one the handler meant to send, so it carries only the headers that
// were on the response when the request entered the middleware (what the middleware outside it set: a request ID, CORS,
// security headers, the Vary of a compressor) and the ones of the answer itself: its Content-Type, its own
// Content-Length (or none, and the server frames it), Cache-Control: no-store (it replaces the policy an outer
// middleware set: an error is never cached) and X-Content-Type-Options: nosniff. Every header that the handler, or a
// middleware inside this one, set before it panicked is dropped: the Content-Length, Content-Encoding, Content-Range,
// ETag, Last-Modified and Cache-Control of a representation that never came (a shared cache would store the error
// under the policy of the success), Set-Cookie, Location, declared trailers, and the rest. A header of the outer
// middleware that the handler changed is given back as it was at entry. This is exact and needs no list of header
// names: the entry set is recorded without an allocation for up to eight headers with one value each, and copied once
// for more, or for a header with no value or with several. The function given with [WithHandler] or
// [WithRequestHandler] runs after this cleaning, so what it sets stays. A response that had already started is not
// touched.
//
// [New] reaches the header map of the response through the contexts it wraps (they offer Unwrap, as the adapters'
// Unwrap helpers need) and the body writer of the adapter's context, which is its [net/http.ResponseWriter] for humago,
// humachi and humatest. A compressor outside it is told to forget the Content-Length and ETag it held back. When a
// context in the chain hides the writer, huma gives no way to remove a header, and the fallback overwrites
// Cache-Control with no-store and Content-Encoding with identity; a Set-Cookie, an ETag or a Content-Length that the
// handler set then stays on the 500 (no-store keeps a cache from storing it). Content-Encoding is set to identity in
// that case, though RFC 9110 section 8.4.1 says a sender should not send that value: the plain body must not be
// labelled with the encoding the handler chose, and no header can be removed. None of the adapters this library is
// tested under (humatest, humago, humachi) takes the fallback. The walk through the wrapped contexts stops after 256
// of them, so that a context whose Unwrap returns itself cannot hang a request.
//
// A middleware inside recovery that sets headers of its own (CORS, security headers, a request ID) loses them on the
// 500, as every header that was not on the response when the request entered recovery. A browser application then
// cannot read the status or the body of that error (the missing Access-Control-Allow-Origin makes it a network error):
// no header is safer than a stale or widened one. Put the middleware whose headers the 500 must carry (request ID,
// CORS, security headers) outside recovery; the 500 itself always carries X-Content-Type-Options: nosniff.
//
// # Order
//
// Put recovery inside tracing and logging, outside the handlers and the other
// middleware that can panic: api.UseMiddleware(tracing, logging, recovery, ...).
// The span is still recording when recovery runs, so recovery marks it, and the
// 500 it writes is the status that tracing, logging (its access log record) and
// the HTTP server metrics report.
//
// With recovery outside tracing, tracing records the panic on the span itself
// and reports a 500 to its metrics, then raises the panic again; recovery sees
// no span in the context and only logs and writes the 500. With recovery
// outside the access log, the panic crosses it, and it still writes its one record, with the status
// that was sent (none when nothing was) and no 500 that this middleware wrote.
package recovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"

	"github.com/danielgtaylor/huma/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/internal/bodywriter"
	"github.com/blackbirdworks/huma-middleware/internal/panictext"
	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
)

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

const (
	defaultStackSize = 4096
	defaultMaxRunes  = 1024
)

// Option configures [New] and [Handler].
type Option func(*config)

type config struct {
	logger     *slog.Logger
	handler    func(huma.Context, any)
	reqHandler func(http.ResponseWriter, *http.Request, any)
	skip       func(huma.Context) bool
	reqSkip    func(*http.Request) bool
	onPanic    func(context.Context, any, bool)
	stackSize  int
	maxRunes   int
	noStack    bool
}

func newConfig(opts []Option) *config {
	c := &config{stackSize: defaultStackSize, maxRunes: defaultMaxRunes}
	for _, o := range opts {
		o(c)
	}

	return c
}

// WithLogger sets the logger for the recovered panics, instead of the request
// logger from [logging.FromContext].
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.logger = l } }

// WithStack turns the stack in the log record and on the span on or off (default on).
func WithStack(enabled bool) Option { return func(c *config) { c.noStack = !enabled } }

// WithStackSize sets the size in bytes of the buffer the stack is captured in
// (default 4096). Longer stacks are cut.
func WithStackSize(n int) Option { return func(c *config) { c.stackSize = max(n, 1) } }

// WithMaxValueRunes bounds the panic value written to the log record, to the span status and to the exception
// recorded on the span: the text of the value is cut after n runes, on a rune boundary (a multi-byte character is never
// split). The default is 1024; n <= 0 means the default. The value given to [WithOnPanic] and [WithHandler] is
// never cut.
//
// The bound also limits the work for the common big values: a string is cut before anything is copied, and a []byte
// is formatted from its first n bytes only. A value of another type is formatted in full first, and then cut (an error
// or a [fmt.Stringer] builds its text itself, so it cannot be bounded earlier).
func WithMaxValueRunes(n int) Option {
	return func(c *config) {
		c.maxRunes = defaultMaxRunes
		if n > 0 {
			c.maxRunes = n
		}
	}
}

// WithOnPanic calls fn once for every recovered panic, on the request goroutine, after the middleware has logged it,
// marked the span and written the response, so that an application can count it or raise an alert. recovered is the
// value passed to panic, not cut; responseStarted tells whether the response had already started when the panic
// happened (the 500 is then not written, and the connection is aborted after fn returns). It is not called for
// [http.ErrAbortHandler]. A panic in fn is recovered and logged, and does not leave the middleware. A nil fn is
// ignored.
//
// It is also called when the function given with [WithHandler] or [WithRequestHandler] panics: the order is the log
// record, the span, the handler function, then fn (also after a handler function that failed to write).
//
// ctx carries the values of the request context (the span, the logger), is not cancelled when the client goes away
// and has no deadline: work bound to it keeps running after a dropped connection. fn runs synchronously, after the
// response was written to the response writer: a slow fn holds the connection and the server's objects. Count
// the panic or push a metric in fn, and hand long work (an alert call, a retry) to a goroutine of its own.
func WithOnPanic(fn func(ctx context.Context, recovered any, responseStarted bool)) Option {
	return func(c *config) { c.onPanic = fn }
}

// WithHandler sets the function that writes the response for a recovered panic
// in [New], instead of the default 500 in huma's error model. It is only called
// when nothing was written yet. recovered is the value passed to panic.
func WithHandler(fn func(ctx huma.Context, recovered any)) Option {
	return func(c *config) { c.handler = fn }
}

// WithRequestHandler is [WithHandler] for [Handler].
func WithRequestHandler(fn func(w http.ResponseWriter, r *http.Request, recovered any)) Option {
	return func(c *config) { c.reqHandler = fn }
}

// WithSkip lets the panics of the requests for which fn returns true through
// unrecovered. Only used by [New].
func WithSkip(fn func(huma.Context) bool) Option { return func(c *config) { c.skip = fn } }

// WithRequestSkip is [WithSkip] for [Handler].
func WithRequestSkip(fn func(*http.Request) bool) Option { return func(c *config) { c.reqSkip = fn } }

// PanicError is the error recorded on a span for a recovered panic.
type PanicError struct {
	// Value is what was passed to panic, always the original value whatever its length.
	Value any

	// text is the text of Value cut by [WithMaxValueRunes], used by Error when cut is true.
	text string
	cut  bool
}

// Error implements error. The text of a value longer than the bound of [WithMaxValueRunes] is cut; Value is not
// changed.
func (e *PanicError) Error() string {
	if e.cut {
		return "panic: " + e.text
	}

	return fmt.Sprintf("panic: %v", e.Value)
}

// isAbort reports whether v is [http.ErrAbortHandler].
func isAbort(v any) bool {
	err, ok := v.(error)

	return ok && errors.Is(err, http.ErrAbortHandler)
}

// log returns the logger of the recovered panics.
func (c *config) log(ctx context.Context) *slog.Logger {
	if c.logger != nil {
		return c.logger
	}

	return logging.FromContext(ctx)
}

// report logs the panic and marks the active span; started tells whether the response had started.
func (c *config) report(ctx context.Context, v any, started bool) {
	text, wasCut := panictext.Of(v, c.maxRunes)
	attrs := make([]slog.Attr, 0, 2) //nolint:mnd // the panic value and the stack
	attrs = append(attrs, slog.String("panic", text))
	if !c.noStack {
		attrs = append(attrs, slog.String("stack", c.stack()))
	}
	c.log(ctx).LogAttrs(ctx, slog.LevelError, "panic recovered", attrs...)

	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		err := &PanicError{Value: v}
		if wasCut {
			err.text, err.cut = text, true
		}
		span.RecordError(err, trace.WithStackTrace(!c.noStack))
		span.SetStatus(codes.Error, err.Error())
		if !started {
			// The 500 is the status written by this middleware; after a started response the status is not ours.
			span.SetAttributes(attribute.Int("http.response.status_code", http.StatusInternalServerError))
		}
	}
}

// notify calls the hook of [WithOnPanic]; a panic in it is logged and goes no further.
func (c *config) notify(ctx context.Context, v any, started bool) {
	if c.onPanic == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			text, _ := panictext.Of(p, c.maxRunes)
			c.log(ctx).LogAttrs(ctx, slog.LevelError, "panic hook panicked", slog.String("panic", text))
		}
	}()
	c.onPanic(context.WithoutCancel(ctx), v, started)
}

func (c *config) stack() string {
	buf := make([]byte, c.stackSize)

	return string(buf[:runtime.Stack(buf, false)])
}

// New returns the recovery middleware for huma. api is used to write the
// default 500 response in huma's error model; it may be nil when [WithHandler]
// writes the response, and then a plain text 500 is written otherwise.
func New(api huma.API, opts ...Option) Middleware {
	cfg := newConfig(opts)

	return func(ctx huma.Context, next func(huma.Context)) {
		if cfg.skip != nil && cfg.skip(ctx) {
			next(ctx)

			return
		}
		// The guard is allocated for each request and never reused: the handler, a stream callback or a goroutine
		// of the handler can keep it after the request ends.
		g := &guard{ctxBase: ctx}
		g.body.g = g
		g.body.W = ctx.BodyWriter()
		g.entry.take(headerMap(ctx))
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if isAbort(v) {
				g.closeHijacked() // an abort ends the connection, also one that net/http no longer owns
				panic(v)
			}
			started := g.wrote.Load()
			cfg.report(ctx.Context(), v, started)
			if started {
				g.closeHijacked()
				// The response is on its way and cannot be changed: abort the connection, as net/http does for a
				// panic, so that the client sees the truncation. The panic was logged above.
				cfg.notify(ctx.Context(), v, started)
				panic(http.ErrAbortHandler)
			}
			defer cfg.notify(ctx.Context(), v, started)
			forgetHeaders(ctx)
			if g.entry.reachable() {
				g.entry.reset()
			} else {
				overwrite(ctx)
			}
			switch {
			case cfg.handler != nil:
				cfg.handler(ctx, v)
			case api != nil:
				_ = huma.WriteErr(
					api,
					ctx,
					http.StatusInternalServerError,
					http.StatusText(http.StatusInternalServerError),
				)
			default:
				ctx.SetHeader("Content-Type", "text/plain; charset=utf-8")
				ctx.SetStatus(http.StatusInternalServerError)
				_, _ = ctx.BodyWriter().Write([]byte(http.StatusText(http.StatusInternalServerError) + "\n"))
			}
		}()
		next(g)
	}
}

// ctxBase lets guard embed the context and still define its own methods.
type ctxBase huma.Context

// guard is the context given to the rest of the chain: it notes when the
// response was started, by a final status, a body write or a flush. Looking at
// the status alone is not enough, as writing a body without setting a status
// starts a 200 response on most adapters.
type guard struct {
	ctxBase

	body  tracker
	conn  atomic.Pointer[net.Conn] // the connection given to [Hijacked]
	entry entryHeaders             // the response headers when the request entered
	wrote atomic.Bool
}

// closeHijacked closes the connection the handler took over and gave to [Hijacked]: nobody else is left to end it.
func (g *guard) closeHijacked() {
	if c := g.conn.Load(); c != nil {
		closeConn(*c)
	}
}

// hijackedMarker is implemented by the guard: it is told that the connection was taken over.
type hijackedMarker interface{ markHijacked(conn net.Conn) }

func (g *guard) markHijacked(conn net.Conn) {
	g.conn.Store(&conn)
	g.wrote.Store(true)
}

// closeConn closes a connection a handler took over, if there is one.
func closeConn(c net.Conn) {
	if c != nil {
		_ = c.Close()
	}
}

// Hijacked tells the middleware of [New] that the handler took the connection over (an upgrade, after
// [http.ResponseController.Hijack] on the writer that an adapter's Unwrap helper returns), and passes the connection.
// The huma context offers no hijack of its own, so this is the only way the middleware can learn of it: ctx is the
// context the handler was given (or a context that wraps it), and conn may be nil.
//
// From then on the response counts as started: a panic writes no 500 onto the connection (net/http would log
// "response.WriteHeader on hijacked connection", and the connection does not carry HTTP any more), it is logged
// once, the hook of [WithOnPanic] gets responseStarted true, and the request ends as [http.ErrAbortHandler] ends a
// started one. net/http no longer owns a hijacked connection and will not close it, so the middleware closes conn:
// the client sees the connection end, and does not wait for a handler that is gone. A handler that closes the
// connection itself is not hurt by the second close. The request without this middleware, or a ctx that does not
// carry it, is left as it is. [Handler] needs no such call: it sees the hijack on its own writer.
//
// The connection is closed for a recovered panic and also for an [http.ErrAbortHandler] that the handler raises after
// the hijack. Whoever else holds the connection (a hub that took it from the handler) sees its next read or write fail.
// A TLS connection sends its close notification first, which crypto/tls bounds to 5 seconds.
func Hijacked(ctx huma.Context, conn net.Conn) {
	for ctx != nil {
		if m, ok := ctx.(hijackedMarker); ok {
			m.markHijacked(conn)

			return
		}
		u, ok := ctx.(interface{ Unwrap() huma.Context })
		if !ok {
			return
		}
		ctx = u.Unwrap()
	}
}

// tracker is the body writer of a guard.
type tracker struct {
	bodywriter.Passthrough

	g *guard
}

func (t *tracker) Write(p []byte) (int, error) {
	t.g.wrote.Store(true)

	return t.W.Write(p) //nolint:wrapcheck // transparent pass-through of the response writer error
}

// Flush flushes the response and notes that it started.
func (t *tracker) Flush() { _ = t.FlushError() }

// FlushError flushes the response and notes that it started.
func (t *tracker) FlushError() error {
	t.g.wrote.Store(true)

	return t.Passthrough.FlushError()
}

// SetStatus notes the status; an informational one (103 Early Hints) does not start the final response.
func (g *guard) SetStatus(code int) {
	// the writer behind takes the status first: net/http panics for a code outside 100 to 999, and a status that was
	// refused started nothing, so the panic can still be answered with a 500
	g.ctxBase.SetStatus(code)

	if !startwriter.Interim(code) {
		g.wrote.Store(true)
	}
}

// BodyWriter returns the tracking body writer.
func (g *guard) BodyWriter() io.Writer { return &g.body }

// Unwrap returns the context this one wraps, which adapters' Unwrap helpers follow.
func (g *guard) Unwrap() huma.Context { return g.ctxBase }

// bodyStreamer is implemented by the contexts of adapters that stream the body through a callback.
type bodyStreamer interface {
	StreamBody(func(io.Writer))
}

// StreamBody keeps streaming through a callback working on the adapters that need it.
func (g *guard) StreamBody(fn func(io.Writer)) {
	bs, ok := g.ctxBase.(bodyStreamer)
	if !ok {
		fn(&g.body)

		return
	}
	bs.StreamBody(func(sink io.Writer) {
		g.body.W = sink
		fn(&g.body)
	})
}

// Handler is the [net/http] form of the middleware, for routes that bypass
// huma. The default response is a plain text 500.
func Handler(opts ...Option) func(http.Handler) http.Handler {
	cfg := newConfig(opts)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.reqSkip != nil && cfg.reqSkip(r) {
				next.ServeHTTP(w, r)

				return
			}
			out, slot := reqlog.WrapStart(r.Context(), w)
			var entry entryHeaders
			entry.take(w.Header())
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if isAbort(v) {
					closeConn(slot.Hijacked()) // an abort ends the connection, also one that net/http no longer owns
					panic(v)
				}
				started := slot.Started()
				cfg.report(r.Context(), v, started)
				if started {
					// See [New]: abort the connection so that the client sees the truncation. A hijacked connection
					// is no longer net/http's: nobody else ends it.
					closeConn(slot.Hijacked())
					cfg.notify(r.Context(), v, started)
					panic(http.ErrAbortHandler)
				}
				defer cfg.notify(r.Context(), v, started)
				entry.reset()
				switch {
				case cfg.reqHandler != nil:
					cfg.reqHandler(out, r, v)
				default:
					http.Error(out, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(out, r)
		})
	}
}
