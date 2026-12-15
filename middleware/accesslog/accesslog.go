// Package accesslog writes one access log record per request. It only uses the huma.Context
// interface and [log/slog].
//
// After the response one record is written at the level of the status class ([Levels], Error for 5xx) with the
// method, path (never the query string, which can hold secrets), route, operation ID, status actually sent, duration,
// response size, remote address, user agent and request ID. Selected request headers can be added with
// [WithHeaders]; Authorization, cookies and API key headers are redacted by default. [WithRecordFunc] replaces the
// record entirely, for applications with an established log format.
//
// A request that ends by a panic (an aborted response, or a handler with no recovery in the chain) gets its record
// too, written while the panic goes on: the status is the one that was sent, or 0 when nothing was (the record is then
// at the level of [Levels].ServerError: the client got nothing), and the size is what was written.
//
// The response size is the bytes of the body that were sent to the client: those the next writer took (when compression
// runs inside this middleware that is the compressed size), none for a HEAD request (net/http drops what the handler
// writes to it; the method is the one the request came in with, so a middleware outside this one that rewrites it
// makes the size wrong), a 204 or a 304 (also when a middleware outside this one, the etag validator, chooses the 304
// while the body is written, and drops the bytes it reports as written). The status is the final one: an informational
// status (100, 102, 103) is never recorded, and a status that a middleware outside this one decides later is the one
// logged.
//
// # Cost
//
// Nothing is pooled: the wrapper handed to the handler and the state of the request are allocated for each request,
// because the handler or the framework can still hold them when it ends. A disabled level is checked first, and then
// no record is built. What the log handler allocates to format the record is the handler's: [slog.JSONHandler] and
// [slog.TextHandler] do. Opting in to [WithHeaders], [WithAttrs], [WithRecordFunc] or [WithRequestIDGenerator] adds
// the allocations of that feature.
//
// The record is made of attributes that are groups with an empty key (every handler inlines them) over one array
// that is allocated for each record that is written and never reused, so a log handler that keeps the record after
// Handle returns (an asynchronous one) can do so.
//
// # With the logging middleware
//
// When the logging middleware is installed outside this one the record is written to its root logger with the
// additions of its enrichers, carries the attributes added with logging.AddAttrs and the trace and span IDs, and the
// request ID this middleware resolves is the one the request logger shows. Installed inside the logging middleware
// or alone, it writes to [WithLogger] (or [slog.Default]) with its own attributes only. Neither package imports the
// other.
//
// [Handler] is the same for a plain [http.Handler].
package accesslog

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/blackbirdworks/huma-middleware/internal/bodywriter"
	"github.com/blackbirdworks/huma-middleware/internal/reqlog"
	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// Middleware is the huma middleware signature.
type Middleware = func(ctx huma.Context, next func(huma.Context))

const redacted = "[REDACTED]"

// Record is what the access log knows about a finished request. A function that receives it
// ([WithRecordFunc], [WithAttrs]) must not keep it, copy the fields instead. The methods
// [Record.Header] and [Record.RequestURI] read the request and are valid only during that call too.
type Record struct {
	hctx        huma.Context
	req         *http.Request
	UserAgent   string
	OperationID string
	Host        string
	RemoteAddr  string
	Method      string
	RequestID   string
	Route       string
	Path        string
	Duration    time.Duration
	// Size is the number of response body bytes written.
	Size int64
	// Status is the status the handler set. A handler that took the connection over (a hijack, an upgrade) answered
	// on its own: the status is the one set through the writer before, else 200 as for a handler that set none (the
	// metrics and the tracing say 200 too), and 0 when it then panicked before any byte went through the writer. The
	// log cannot know a status written on the raw connection.
	Status int
}

// Header returns a request header value; a record made by hand, which has no request, returns "".
func (r *Record) Header(name string) string {
	if r.req != nil {
		return r.req.Header.Get(name)
	}
	if r.hctx == nil {
		return ""
	}

	return r.hctx.Header(name)
}

// RequestURI returns the request target (path and raw query); a record made by hand returns "".
func (r *Record) RequestURI() string {
	if r.req != nil {
		return r.req.RequestURI
	}
	if r.hctx == nil {
		return ""
	}
	u := r.hctx.URL()

	return u.RequestURI()
}

// accessLog is the middleware: its configuration.
type accessLog struct {
	cfg *config
}

func newAccessLog(opts []Option) *accessLog { return &accessLog{cfg: newConfig(opts)} }

// New returns the access log middleware for huma.
func New(opts ...Option) Middleware { return newAccessLog(opts).serve }

// base lets wrapper embed the context while overriding some of its methods.
type base huma.Context

// call is the state of one request of the huma form: the wrapper handed to the rest of the chain, the counter of the
// response bytes and the record. It is allocated for each request and never reused.
type call struct {
	wrap     wrapper
	a        *accessLog
	counter  counter
	idHeader string
	respID   string
	record   Record
	// status is the last status that the context behind took; refused is true while one is being given, and stays true
	// when the writer behind refused it
	status  int
	refused bool
	// head is whether the request was a HEAD request when it came in: net/http drops the body of its answer, whatever
	// method a handler gives the request later
	head bool
}

// output is the log record that is written, and the attributes it is made of. A [slog.Record] holds five attributes
// without allocating, so the record is made of a few attributes that are groups with an empty key, which every
// handler inlines, over slices of one array. It is allocated for each record and never reused.
type output struct {
	attrs [maxAttrs]slog.Attr
	rec   slog.Record
}

const (
	maxAttrs = 16
	coreEnd  = 7  // method, path, status, duration, size, remote address, user agent
	optEnd   = 10 // route, operation ID, request ID
	idsEnd   = 12 // trace and span ID
)

// counter counts the bytes written to the response body. Adapters that stream through a callback write from another
// goroutine, so the count is atomic.
type counter struct {
	bodywriter.Passthrough

	n atomic.Int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.W.Write(p)
	c.n.Add(int64(n))

	return n, err //nolint:wrapcheck // transparent pass-through of the response writer error
}

// wrapper is the huma.Context given to the rest of the chain: it counts the response bytes and watches the header
// that carries the request ID.
type wrapper struct {
	base

	c *call
}

// Unwrap returns the context this one wraps, which adapters' Unwrap helpers (humago.Unwrap, humachi.Unwrap) follow
// to reach the request and the writer.
func (w *wrapper) Unwrap() huma.Context { return w.base }

// SetStatus sets the status, noting it only once the next context took it: a status that the writer behind refuses
// (by a panic) was not sent, whatever the adapter's context keeps.
func (w *wrapper) SetStatus(code int) {
	w.c.refused = true
	w.base.SetStatus(code)
	w.c.refused = false
	w.c.status = code
}

// SetHeader sets a response header, watching the one that carries the request ID.
func (w *wrapper) SetHeader(name, value string) {
	w.c.watch(name, value)
	w.base.SetHeader(name, value)
}

// AppendHeader appends to a response header, watching the one that carries the request ID.
func (w *wrapper) AppendHeader(name, value string) {
	w.c.watch(name, value)
	w.base.AppendHeader(name, value)
}

func (w *wrapper) BodyWriter() io.Writer { return &w.c.counter }

// bodyStreamer is implemented by the contexts of adapters that stream the body through a callback (Fiber), which
// huma's SSE support looks for.
type bodyStreamer interface {
	StreamBody(func(io.Writer))
}

// StreamBody keeps streaming through a callback working on the adapters that need it, counting what is streamed. The
// record is written when the handler returns, so on those adapters it does not wait for the stream to end.
func (w *wrapper) StreamBody(fn func(io.Writer)) {
	bs, ok := w.base.(bodyStreamer)
	if !ok {
		fn(w.BodyWriter())

		return
	}
	bs.StreamBody(func(sink io.Writer) {
		w.c.counter.W = sink
		fn(&w.c.counter)
	})
}

// accepted is the status the writer behind took: a status that it refused (net/http panics for a code outside 100 to
// 999) is none that the client saw, though an adapter's context keeps the code it was given. A request that set no
// status through this middleware's context, or only an informational one, gets the one the context outside reports (a
// status set before this middleware, or one that a middleware outside chose later, as the etag validator does for a 304
// when the body starts).
func (c *call) accepted(hctx huma.Context) int {
	if (c.status == 0 || startwriter.Interim(c.status)) && !c.refused {
		return hctx.Status()
	}

	return c.status
}

func (c *call) watch(name, value string) {
	if c.idHeader != "" && strings.EqualFold(name, c.idHeader) {
		c.respID = value
	}
}

func (a *accessLog) acquire(hctx huma.Context) *call {
	c := &call{a: a}
	c.wrap = wrapper{base: hctx, c: c}
	c.counter.W = hctx.BodyWriter()
	c.idHeader, c.respID = a.cfg.idKey, ""
	if a.cfg.requestID == "" {
		c.idHeader = ""
	}

	return c
}

func (a *accessLog) serve(hctx huma.Context, next func(huma.Context)) {
	cfg := a.cfg
	var reqID string
	if cfg.requestID != "" {
		reqID = reqlog.ClientID(hctx.Header(cfg.idKey))
	}
	ctx := hctx.Context()
	src, _ := ctx.Value(reqlog.Key{}).(reqlog.Source)
	c := a.acquire(hctx)
	c.head = hctx.Method() == http.MethodHead
	start := cfg.clock()
	if reqID == "" && cfg.requestID != "" && cfg.idGen != nil {
		// A generated ID lives on the response: what the handlers leave there is what is logged.
		id := cfg.idGen()
		hctx.SetHeader(cfg.requestID, id)
		c.respID = id
		if src != nil {
			src.SetRequestID(id)
		}
	}

	// The record is written when the chain ends by a panic too (an aborted response, [http.ErrAbortHandler], a
	// handler without recovery): the request happened and the log tells how far it went. The panic is not recovered
	// here, so it keeps its stack and goes on.
	ended := false
	defer func() {
		if !ended {
			a.finish(hctx, c, src, reqID, start, true)
		}
	}()
	next(&c.wrap)
	ended = true
	a.finish(hctx, c, src, reqID, start, false)
}

// finish writes the record of a request of the huma form, unless the skip function says no. aborted is true when the
// chain ended by a panic.
func (a *accessLog) finish(hctx huma.Context, c *call, src reqlog.Source, reqID string, start time.Time, aborted bool) {
	cfg := a.cfg
	if cfg.skip != nil && cfg.skip(hctx) {
		return
	}
	if reqID == "" {
		reqID = c.respID
	}
	u := hctx.URL()
	r := &c.record
	written := c.counter.n.Load()
	size := written
	status := c.accepted(hctx)
	if c.head || status == http.StatusNoContent || status == http.StatusNotModified {
		// net/http takes the bytes that a handler writes to a HEAD request and sends none of them; a 204 and a 304 have no
		// body, and a middleware outside this one (the etag validator) drops them while it reports them written
		size = 0
	}
	if startwriter.Interim(status) {
		status = 0 // an early hint is not the final status: the response is a 200 unless a final status follows
	}
	*r = Record{
		hctx:       hctx,
		Method:     hctx.Method(),
		Path:       u.Path,
		Host:       hctx.Host(),
		RemoteAddr: hctx.RemoteAddr(),
		UserAgent:  hctx.Header("User-Agent"),
		RequestID:  reqID,
		Duration:   max(0, cfg.clock().Sub(start)), // a clock that went backwards gives zero, not a negative time
		Size:       size,
		Status:     statusOf(status, aborted && written == 0), // a HEAD answer that was written to was begun
	}
	if op := hctx.Operation(); op != nil {
		r.Route, r.OperationID = op.Path, op.OperationID
	}
	a.write(hctx.Context(), src, r, nil)
}

// statusOf is the status of a record: 200 when the handler set none, as net/http sends. A request that ended by a
// panic before anything was sent (unsent) has status 0: nothing was answered.
func statusOf(s int, unsent bool) int {
	if s == 0 && !unsent {
		return http.StatusOK
	}

	return s
}

// handlerOf is the handler the record of a request goes to: the one of the logging middleware when it is there, else
// the root logger's.
func (a *accessLog) handlerOf(src reqlog.Source) slog.Handler {
	if src != nil {
		return src.Handler()
	}

	return a.cfg.root().Handler()
}

// wanted reports whether the record of a request that ended with the status is written at all: a record function takes
// every one, else the handler must have the level of that status on.
func (a *accessLog) wanted(ctx context.Context, src reqlog.Source, status int) bool {
	return a.cfg.emit != nil || a.handlerOf(src).Enabled(ctx, a.cfg.levels.of(status))
}

// write writes the record of a finished request: to the handler of the logging middleware when it is there, else to
// the root logger. o is the storage of the log record when the caller made it together with r, else nil.
func (a *accessLog) write(ctx context.Context, src reqlog.Source, r *Record, o *output) {
	cfg := a.cfg
	h := a.handlerOf(src)
	if cfg.emit != nil {
		cfg.emit(ctx, slog.New(h), r)

		return
	}
	level := cfg.levels.of(r.Status)
	if !h.Enabled(ctx, level) {
		return
	}
	f := &cfg.fields
	if o == nil {
		o = &output{}
	}
	o.rec = slog.NewRecord(cfg.clock().UTC(), level, cfg.message, 0)
	attrs := o.attrs[:]
	core := attrs[:0:coreEnd]
	core = append(core,
		slog.String(f.Method, r.Method),
		slog.String(f.Path, r.Path),
		slog.Int(f.Status, r.Status),
		slog.Duration(f.Duration, r.Duration),
		slog.Int64(f.Size, r.Size),
		slog.String(f.RemoteAddr, r.RemoteAddr),
		slog.String(f.UserAgent, r.UserAgent),
	)
	o.rec.AddAttrs(slog.Attr{Value: slog.GroupValue(core...)}) // an empty key inlines the group
	opt := attrs[coreEnd:coreEnd:optEnd]
	opt = addNonEmpty(opt, f.Route, r.Route)
	opt = addNonEmpty(opt, f.OperationID, r.OperationID)
	opt = addNonEmpty(opt, f.RequestID, r.RequestID)
	if len(opt) > 0 {
		o.rec.AddAttrs(slog.Attr{Value: slog.GroupValue(opt...)})
	}
	if len(cfg.headers) > 0 {
		o.rec.AddAttrs(cfg.headerGroup(r))
	}
	if cfg.attrs != nil {
		o.rec.AddAttrs(cfg.attrs(r)...)
	}
	if src != nil {
		src.AddIDs(&o.rec, attrs[optEnd:optEnd:idsEnd])
	}
	_ = h.Handle(ctx, o.rec) // the handler's own error has nobody to go to, as with Logger.LogAttrs
}

func (c *config) headerGroup(r *Record) slog.Attr {
	hs := make([]any, 0, len(c.headers))
	for _, name := range c.headers {
		v := r.Header(name)
		if v == "" {
			continue
		}
		if slices.Contains(c.redacted, name) {
			v = redacted
		}
		hs = append(hs, slog.String(name, v))
	}

	return slog.Group(c.fields.Headers, hs...)
}

// addNonEmpty appends a string attribute to dst unless the value is empty.
func addNonEmpty(dst []slog.Attr, key, value string) []slog.Attr {
	if value != "" {
		dst = append(dst, slog.String(key, value))
	}

	return dst
}
