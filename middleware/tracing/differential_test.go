package tracing_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// The differential test runs one corpus of requests through [tracing.Handler] and through the handler it replaced,
// the otelhttp handler configured the way the package configured it, and compares what each exports: the span (name,
// kind, status, every attribute, events, parent, links, trace flags) and the HTTP server metrics. otelhttp is a
// dependency of the tests only.

const (
	helloWorld        = "hello world"
	pathUsersOne      = "/users/1"
	headerXFF         = "X-Forwarded-For"
	headerTraceparent = "Traceparent"
	remoteTrace       = "4bf92f3577b34da6a3ce929d0e0e4736"
	remoteSpan        = "00f067aa0ba902b7"
	sampled           = "00-" + remoteTrace + "-" + remoteSpan + "-01"
	unsampled         = "00-" + remoteTrace + "-" + remoteSpan + "-00"
)

// legacyUntrusted is the propagator wrapper the package used: no baggage of the caller.
type legacyUntrusted struct{ propagation.TextMapPropagator }

func (u legacyUntrusted) Extract(ctx context.Context, c propagation.TextMapCarrier) context.Context {
	return baggage.ContextWithBaggage(u.TextMapPropagator.Extract(ctx, c), baggage.FromContext(ctx))
}

// legacyHandler is the otelhttp based Handler of the package before it started the span itself.
func legacyHandler(
	next http.Handler,
	tp *sdktrace.TracerProvider,
	mp *sdkmetric.MeterProvider,
	trusted bool,
) http.Handler {
	var prop propagation.TextMapPropagator = propagation.TraceContext{}
	opts := []otelhttp.Option{otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp)}
	if !trusted {
		prop = legacyUntrusted{prop}
		opts = append(opts, otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }))
	}
	opts = append(opts, otelhttp.WithPropagators(prop))
	inner := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the route of the pattern the mux matched goes on the span, and a panic is recorded, as the package did
		defer func() {
			if r.Pattern != "" {
				trace.SpanFromContext(r.Context()).
					SetAttributes(attribute.String("http.route", r.Pattern[strings.IndexByte(r.Pattern, '/'):]))
			}
		}()
		defer func() {
			if v := recover(); v != nil {
				span := trace.SpanFromContext(r.Context())
				if r.Pattern != "" {
					span.SetName(r.Method + " " + r.Pattern[strings.IndexByte(r.Pattern, '/'):])
				}
				err := &tracing.PanicError{Value: v}
				span.RecordError(err, trace.WithStackTrace(true))
				span.SetStatus(codes.Error, err.Error())
				span.SetAttributes(attribute.Int("http.response.status_code", http.StatusInternalServerError))
				panic(v)
			}
		}()
		next.ServeHTTP(w, r)
	}), "huma", opts...)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.WithContext(r.Context())
		r2.Header = r.Header.Clone()
		r2.Header.Del(headerXFF)
		if lines := r.Header[headerXFF]; trusted && len(lines) > 0 {
			if ip := legacyForwardedClient(lines[len(lines)-1]); ip != "" {
				r2.Header.Set(headerXFF, ip)
			}
		}
		defer func() {
			if r2.Pattern != "" {
				r.Pattern = r2.Pattern
			}
		}()
		inner.ServeHTTP(w, r2)
	})
}

// legacyCall is the response writer and the request view of the huma middleware that [tracing.New] replaced.
type legacyCall struct {
	hctx       huma.Context
	next       func(huma.Context)
	panicValue any
	header     http.Header
	status     int
	panicked   bool
}

type legacyCallKey struct{}

func (c *legacyCall) Header() http.Header         { return c.header }
func (c *legacyCall) Write(p []byte) (int, error) { return len(p), nil }
func (c *legacyCall) WriteHeader(code int)        { c.status = code }

// legacyForwardedClient is the client address that a trusted caller wrote: the right-most entry of the last
// X-Forwarded-For line when it is an IP address (with or without a port), else empty.
func legacyForwardedClient(value string) string {
	entry := value
	if _, after, found := strings.CutLast(value, ","); found {
		entry = after
	}
	entry = strings.TrimSpace(entry)
	if ap, err := netip.ParseAddrPort(entry); err == nil {
		return ap.Addr().String()
	}
	if a, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil {
		return a.String()
	}

	return ""
}

// legacyServe runs the rest of the huma chain inside the otelhttp handler and reports the status to it, and a panic as
// the middleware did: recorded on the span, the status written, the panic raised again by the caller.
func legacyServe(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Context().Value(legacyCallKey{}).(*legacyCall)
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		c.panicked, c.panicValue = true, v
		status := c.hctx.Status()
		started := status >= http.StatusContinue && status <= maxLegacyStatus && !startwriter.Interim(status)
		if !started {
			status = http.StatusInternalServerError
		}
		span := trace.SpanFromContext(r.Context())
		err := &tracing.PanicError{Value: v}
		span.RecordError(err, trace.WithStackTrace(true))
		span.SetStatus(codes.Error, err.Error())
		if !started {
			span.SetAttributes(attribute.Int("http.response.status_code", status))
		}
		w.WriteHeader(status)
	}()
	c.next(huma.WithContext(c.hctx, r.Context()))
	if s := c.hctx.Status(); s > 0 {
		w.WriteHeader(s)
	}
}

// legacyRequest is the request view of a huma context: the headers that the propagator names and the user agent, and
// the X-Forwarded-For entry that can be believed.
func legacyRequest(hctx huma.Context, c *legacyCall, fields []string, trusted bool) *http.Request {
	u := hctx.URL()
	v := hctx.Version()
	hdr := http.Header{}
	keys := make([]string, 1, 1+len(fields))
	keys[0] = "User-Agent"
	for _, f := range fields {
		keys = append(keys, http.CanonicalHeaderKey(f))
	}
	for _, k := range keys {
		if val := hctx.Header(k); val != "" {
			hdr[k] = []string{val}
		}
	}
	if trusted {
		var last string
		hctx.EachHeader(func(name, value string) {
			if strings.EqualFold(name, headerXFF) {
				last = value
			}
		})
		if ip := legacyForwardedClient(last); ip != "" {
			hdr[headerXFF] = []string{ip}
		}
	}
	req := http.Request{
		Method: hctx.Method(), URL: &u, Proto: v.Proto, ProtoMajor: v.ProtoMajor, ProtoMinor: v.ProtoMinor,
		Header: hdr, Host: hctx.Host(), RemoteAddr: hctx.RemoteAddr(), TLS: hctx.TLS(),
		Pattern: hctx.Operation().Path,
	}

	return req.WithContext(context.WithValue(hctx.Context(), legacyCallKey{}, c))
}

// legacyNew is the huma middleware of the package before it started the span itself: a view of the huma context given
// to the otelhttp handler.
func legacyNew(tp *sdktrace.TracerProvider, mp *sdkmetric.MeterProvider, trusted bool) tracing.Middleware {
	var prop propagation.TextMapPropagator = propagation.TraceContext{}
	opts := []otelhttp.Option{otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp)}
	if !trusted {
		prop = legacyUntrusted{prop}
		opts = append(opts, otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }))
	}
	opts = append(opts, otelhttp.WithPropagators(prop))
	inner := otelhttp.NewHandler(http.HandlerFunc(legacyServe), "huma", opts...)

	return func(hctx huma.Context, next func(huma.Context)) {
		c := &legacyCall{hctx: hctx, next: next, header: http.Header{}}
		inner.ServeHTTP(c, legacyRequest(hctx, c, prop.Fields(), trusted))
		if c.panicked {
			panic(c.panicValue)
		}
	}
}

// maxLegacyStatus is the highest status code net/http takes.
const maxLegacyStatus = 999

// humaHandler runs the corpus through a huma middleware: the operation path is the pattern the mux matched, and the
// application sets the status of the row on the huma context.
func humaHandler(mw tracing.Middleware) http.Handler {
	mux := corpusMux()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		op := &huma.Operation{Method: r.Method, Path: pattern}
		mw(humago.NewContext(op, r, w), func(c huma.Context) {
			switch path := r.URL.Path; {
			case path == "/panic":
				panic("boom")
			case strings.HasPrefix(path, "/status/"):
				code, _ := strconv.Atoi(strings.TrimPrefix(path, "/status/"))
				c.SetStatus(code)
			case strings.HasPrefix(path, "/users/"):
				c.SetStatus(http.StatusOK)
			}
		})
	})
}

// corpusMux is the application of the corpus: the answers of the rows.
// statusReader is a source without WriterTo: it gives its chunks, one per Read, and asks for code on the Read that
// ends it, as a source that fails late does.
type statusReader struct {
	w      http.ResponseWriter
	chunks []string
	code   int
}

func (r *statusReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		if r.code != 0 {
			r.w.WriteHeader(r.code)
		}

		return 0, io.EOF
	}
	n := copy(p, r.chunks[0])
	r.chunks = r.chunks[1:]

	return n, nil
}

func corpusMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "user "+r.PathValue("id"))
	})
	mux.HandleFunc("/status/{code}", func(w http.ResponseWriter, r *http.Request) {
		var code int
		_, _ = fmt.Sscan(r.PathValue("code"), &code)
		if code == 301 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(code)
	})
	mux.HandleFunc("/silent", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/nohdr", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "no header") })
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		for i := range 3 {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	mux.HandleFunc("/early", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("/copy-late-status", func(w http.ResponseWriter, _ *http.Request) {
		// the source asks for a 500 while the copy runs, after the first byte committed the 200
		src := &statusReader{w: w, chunks: []string{"first", "second"}, code: http.StatusInternalServerError}
		_, _ = io.Copy(w, src)
	})
	mux.HandleFunc("/copy-then-status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, &statusReader{w: w, chunks: []string{"body"}})
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/copy-empty", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, &statusReader{w: w})
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/flush-then-status", func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush()
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/hijack", func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\nhello")
		_ = rw.Flush()
		_ = conn.Close()
	})

	return mux
}

type snapshot struct {
	Name, Kind, Status string
	Attrs, Events      []string
	Parent, Flags      string
	Links              []string
	Metrics            []string
}

func attrStrings(kvs []attribute.KeyValue, mask map[string]bool) []string {
	out := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		v := kv.Value.String()
		if mask[string(kv.Key)] {
			v = "*"
		}
		out = append(out, string(kv.Key)+"="+v)
	}
	slices.Sort(out)

	return out
}

func relation(sc trace.SpanContext) string {
	return fmt.Sprintf("trace=%t span=%t remote=%t valid=%t", sc.TraceID().String() == remoteTrace,
		sc.SpanID().String() == remoteSpan, sc.IsRemote(), sc.IsValid())
}

func spanSnapshot(s tracetest.SpanStub, mask map[string]bool) snapshot {
	out := snapshot{
		Name:   s.Name,
		Kind:   s.SpanKind.String(),
		Status: fmt.Sprintf("%v %q", s.Status.Code, s.Status.Description),
		Attrs:  attrStrings(s.Attributes, mask),
		Parent: relation(s.Parent),
		Flags:  s.SpanContext.TraceFlags().String(),
	}
	for _, e := range s.Events {
		attrs := slices.DeleteFunc(slices.Clone(e.Attributes), func(kv attribute.KeyValue) bool {
			return kv.Key == "exception.stacktrace"
		})
		out.Events = append(out.Events, e.Name+" "+strings.Join(attrStrings(attrs, nil), ","))
	}
	for _, l := range s.Links {
		out.Links = append(out.Links, relation(l.SpanContext))
	}

	return out
}

func metricSnapshot(t *testing.T, reader *sdkmetric.ManualReader, mask map[string]bool) []string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			h, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, m.Name)
			for _, dp := range h.DataPoints {
				out = append(
					out,
					fmt.Sprintf("%s unit=%s desc=%q count=%d bounds=%v attrs=%v", m.Name, m.Unit, m.Description,
						dp.Count, dp.Bounds, attrStrings(dp.Attributes.ToSlice(), mask)),
				)
			}
		}
	}
	slices.Sort(out)

	return out
}

// signalExporter tells when a span was exported, so a test of a real connection waits on a channel.
type signalExporter struct {
	*tracetest.InMemoryExporter

	done chan struct{}
}

func (e signalExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.InMemoryExporter.ExportSpans(ctx, spans)
	e.done <- struct{}{}

	return err
}

// diffRow is one request of the corpus. wantCode is the status that the span must carry and wantClient the one a real
// client must read (both empty when the row only compares the two implementations); plain hides what the connection
// can do (flush, hijack, read from) from the handler: the writer has the three methods of [http.ResponseWriter].
type diffRow struct {
	proto       [3]string
	name        string
	method      string
	target      string
	host        string
	remote      string
	body        string
	wantCode    string
	wantClient  string
	headers     [][2]string
	wantSpans   int
	https       bool
	trusted     bool
	parentBased bool
	chunked     bool
	handlerOnly bool
	viaHuma     bool
	real        bool
	plain       bool
}

func (row diffRow) request(ctx context.Context) *http.Request {
	method := row.method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader = http.NoBody
	if row.body != "" {
		body = strings.NewReader(row.body)
	}
	req := httptest.NewRequestWithContext(ctx, method, row.target, body)
	if row.chunked {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	for _, h := range row.headers {
		req.Header.Add(h[0], h[1])
	}
	if row.host != "" {
		req.Host = row.host
	}
	if row.remote != "" {
		req.RemoteAddr = row.remote
	}
	if row.proto[0] != "" {
		req.Proto = row.proto[0]
		_, _ = fmt.Sscan(row.proto[1], &req.ProtoMajor)
		_, _ = fmt.Sscan(row.proto[2], &req.ProtoMinor)
	}
	if row.https {
		req.TLS = &tls.ConnectionState{}
	}

	return req
}

// observed is what one implementation exported for a row.
type observed struct {
	client  string
	spans   []snapshot
	metrics []string
}

// handler is the implementation under test around the application of the corpus.
func (row diffRow) handler(
	tp *sdktrace.TracerProvider,
	mp *sdkmetric.MeterProvider,
	legacy, viaHuma bool,
) http.Handler {
	h := row.instrumented(tp, mp, legacy, viaHuma)
	if !row.plain {
		return h
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
	})
}

// instrumented is the implementation under test around the application of the corpus.
func (row diffRow) instrumented(
	tp *sdktrace.TracerProvider,
	mp *sdkmetric.MeterProvider,
	legacy, viaHuma bool,
) http.Handler {
	if legacy && viaHuma {
		return humaHandler(legacyNew(tp, mp, row.trusted))
	}
	if legacy {
		return legacyHandler(corpusMux(), tp, mp, row.trusted)
	}
	opts := []tracing.Option{
		tracing.WithTracerProvider(tp),
		tracing.WithMeterProvider(mp),
		tracing.WithPropagators(propagation.TraceContext{}),
	}
	if row.trusted {
		opts = append(opts, tracing.WithTrustedCaller())
	}
	if viaHuma {
		return humaHandler(tracing.New(opts...))
	}

	return tracing.Handler(corpusMux(), opts...)
}

// run exports the row through one implementation: the legacy one or the package's, as [tracing.Handler] (viaHuma false)
// or as the huma middleware [tracing.New] (viaHuma true).
func (row diffRow) run(t *testing.T, legacy, viaHuma bool) observed {
	t.Helper()
	exp := signalExporter{tracetest.NewInMemoryExporter(), make(chan struct{}, 8)}
	reader := sdkmetric.NewManualReader()
	sampler := sdktrace.AlwaysSample()
	if row.parentBased {
		sampler = sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp), sdktrace.WithSampler(sampler))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		assert.NoError(t, tp.Shutdown(context.Background()))
		assert.NoError(t, mp.Shutdown(context.Background()))
	})

	h := row.handler(tp, mp, legacy, viaHuma)

	mask := map[string]bool{}
	var client string
	if row.real {
		srv := httpserver.Start(t, h)
		client = row.exchange(t, srv.Listener.Addr().String())
		<-exp.done
		for _, k := range maskedOnRealConnection() {
			mask[k] = true
		}
	} else {
		func() {
			defer func() { _ = recover() }() // the /panic rows
			h.ServeHTTP(httptest.NewRecorder(), row.request(context.Background()))
		}()
	}

	out := observed{client: client}
	for _, s := range exp.GetSpans() {
		out.spans = append(out.spans, spanSnapshot(s, mask))
	}
	out.metrics = metricSnapshot(t, reader, mask)

	return out
}

// maskedOnRealConnection are the attributes that hold the address and the port of the test server.
func maskedOnRealConnection() []string {
	return []string{"network.peer.port", "server.port", "server.address", "client.address", "network.peer.address"}
}

// exchange sends the request of the row over a real connection, reads the answer to its end and returns its status.
func (row diffRow) exchange(t *testing.T, addr string) string {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	method := row.method
	if method == "" {
		method = http.MethodGet
	}
	_, _ = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, row.target, addr)
	for _, hd := range row.headers {
		_, _ = fmt.Fprintf(conn, "%s: %s\r\n", hd[0], hd[1])
	}
	switch {
	case row.chunked:
		_, _ = fmt.Fprint(conn, "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n")
	case row.body != "":
		_, _ = fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(row.body), row.body)
	default:
		_, _ = fmt.Fprint(conn, "\r\n")
	}
	br := bufio.NewReader(conn)
	line, _ := br.ReadString('\n')
	_, _ = io.Copy(io.Discard, br)
	if f := strings.Fields(line); len(f) > 1 {
		return f[1]
	}

	return ""
}

// requestRows is the methods, queries, bodies and headers.
func requestRows() []diffRow {
	return []diffRow{
		{name: "get", target: "/users/42"},
		{name: "get with query", target: "/users/42?a=b&c=d"},
		{name: "signed query is redacted", target: "/users/42?X-Amz-Signature=abc&sig=zzz&ok=1;sig=q&%73ig=w"},
		{
			name:    "post body",
			method:  http.MethodPost,
			target:  pathUsersOne,
			body:    helloWorld,
			headers: [][2]string{{"Content-Type", "text/plain"}},
		},
		{name: "put chunked", method: http.MethodPut, target: pathUsersOne, body: "chunked body", chunked: true},
		{name: "delete", method: http.MethodDelete, target: pathUsersOne},
		{name: "head", method: http.MethodHead, target: pathUsersOne},
		{name: "options", method: http.MethodOptions, target: pathUsersOne},
		{name: "made up method", method: "BREW", target: pathUsersOne},
		{name: "lower case method", method: "get", target: pathUsersOne},
		{name: "user agent", target: pathUsersOne, headers: [][2]string{{"User-Agent", "curl/8.0"}}},
		{
			name:    "forwarded for untrusted",
			target:  pathUsersOne,
			headers: [][2]string{{headerXFF, "203.0.113.9, 198.51.100.2"}},
		},
		{
			name:    "forwarded for trusted",
			target:  pathUsersOne,
			trusted: true,
			headers: [][2]string{{headerXFF, "203.0.113.9, 198.51.100.2"}},
		},
		{
			name:    "forwarded header ignored",
			target:  pathUsersOne,
			trusted: true,
			headers: [][2]string{{"Forwarded", "for=203.0.113.9"}},
		},
	}
}

// addressRows is the addresses, hosts and protocols.
func addressRows() []diffRow {
	return []diffRow{
		{name: "ipv6 peer", target: pathUsersOne, remote: "[2001:db8::1]:4321"},
		{name: "ipv4 peer without port", target: pathUsersOne, remote: "192.0.2.7"},
		{name: "host with port", target: pathUsersOne, host: "example.com:8080"},
		{name: "host default port", target: pathUsersOne, host: "example.com:80"},
		{name: "host without port", target: pathUsersOne, host: "example.com"},
		{name: "ipv6 host", target: pathUsersOne, host: "[2001:db8::2]:9000"},
		{name: "bracket host without port", target: pathUsersOne, host: "[::1]"},
		{name: "host with many colons", target: pathUsersOne, host: "a:b:c"},
		{name: "host with bad port", target: pathUsersOne, host: "example.com:99999"},
		{name: "host with open bracket", target: pathUsersOne, host: "[bad"},
		{name: "host with port only", target: pathUsersOne, host: ":8080"},
		{name: "host with empty port", target: pathUsersOne, host: "example.com:"},
		{name: "spdy", target: pathUsersOne, proto: [3]string{"SPDY/3", "3", "0"}},
		{name: "quic", target: pathUsersOne, proto: [3]string{"QUIC/1", "1", "0"}},
		{name: "other protocol", target: pathUsersOne, proto: [3]string{"FOO/1", "1", "0"}},
		{name: "no protocol", target: pathUsersOne, proto: [3]string{"-", "1", "0"}},
		{name: "tls", target: pathUsersOne, https: true, host: "example.com:443"},
		{name: "http2", target: pathUsersOne, proto: [3]string{"HTTP/2.0", "2", "0"}, https: true},
		{name: "http1.0", target: pathUsersOne, proto: [3]string{"HTTP/1.0", "1", "0"}},
	}
}

// answerRows is the answers of the application.
func answerRows() []diffRow {
	return []diffRow{
		{name: "status 200 silent", target: "/silent"},
		{name: "status 204", target: "/status/204"},
		{name: "status 301", target: "/status/301"},
		{name: "status 400", target: "/status/400"},
		{name: "status 404", target: "/status/404"},
		{name: "status 500", target: "/status/500"},
		{name: "status 599", target: "/status/599"},
		{name: "write without header", handlerOnly: true, target: "/nohdr"},
		{name: "interim status", handlerOnly: true, target: "/early"},
		{name: "streamed response", handlerOnly: true, target: "/stream"},
		{name: "no route", target: "/nowhere"},
		{name: "panic", target: "/panic"},
	}
}

// parentRows is the propagated parents.
func parentRows() []diffRow {
	return []diffRow{
		{
			name:    "remote sampled parent trusted",
			target:  pathUsersOne,
			trusted: true,
			headers: [][2]string{{headerTraceparent, sampled}},
		},
		{
			name:        "remote unsampled parent trusted",
			target:      pathUsersOne,
			trusted:     true,
			parentBased: true,
			wantSpans:   -1,
			headers:     [][2]string{{headerTraceparent, unsampled}},
		},
		{
			name:        "remote sampled parent trusted parent based",
			target:      pathUsersOne,
			trusted:     true,
			parentBased: true,
			headers:     [][2]string{{headerTraceparent, sampled}},
		},
		{
			name:    "remote sampled parent untrusted",
			target:  pathUsersOne,
			headers: [][2]string{{headerTraceparent, sampled}},
		},
		{
			name:        "remote unsampled parent untrusted",
			target:      pathUsersOne,
			parentBased: true,
			headers:     [][2]string{{headerTraceparent, unsampled}},
		},
		{name: "no parent", target: pathUsersOne, trusted: true},
		{
			name:    "baggage untrusted",
			target:  pathUsersOne,
			headers: [][2]string{{"Baggage", "k=v"}, {headerTraceparent, sampled}},
		},
	}
}

// connectionRows is the rows on a real connection.
func connectionRows() []diffRow {
	return []diffRow{
		{name: "real stream", target: "/stream", real: true},
		{name: "real hijack", target: "/hijack", real: true},
		{
			name: "real copy with a late status", target: "/copy-late-status", real: true,
			wantCode: "200", wantClient: "200",
		},
		{name: "real copy then status", target: "/copy-then-status", real: true, wantCode: "200", wantClient: "200"},
		{name: "real empty copy then status", target: "/copy-empty", real: true, wantCode: "503", wantClient: "503"},
		{
			name: "real flush then status", target: "/flush-then-status", real: true,
			wantCode: "200", wantClient: "200",
		},
		{
			name: "flush not supported then status", target: "/flush-then-status",
			handlerOnly: true, plain: true, wantCode: "500",
		},
		{name: "real chunked", method: http.MethodPost, target: "/users/9?x=1", chunked: true, real: true},
		{
			name:    "real forwarded for trusted",
			target:  "/users/9",
			trusted: true,
			real:    true,
			headers: [][2]string{{headerXFF, "203.0.113.9"}},
		},
	}
}

// extraRows is a sized post on a real connection, the headers that name the client, and more bodies.
func extraRows() []diffRow {
	return []diffRow{
		{name: "real sized post", method: http.MethodPost, target: "/users/9", body: helloWorld, real: true},
		{
			name:    "forwarded for ipv6 trusted",
			target:  pathUsersOne,
			trusted: true,
			remote:  "[2001:db8::1]:4321",
			headers: [][2]string{{headerXFF, "203.0.113.9, 2001:db8::77"}},
		},
		{
			name:    "forwarded for not an address trusted",
			target:  pathUsersOne,
			trusted: true,
			headers: [][2]string{{headerXFF, "unknown"}},
		},
		{
			name:    "forwarded and forwarded for",
			target:  pathUsersOne,
			trusted: true,
			headers: [][2]string{{"Forwarded", "for=203.0.113.9;proto=https"}, {headerXFF, "198.51.100.2"}},
		},
		{
			name:    "sized body header",
			method:  http.MethodPost,
			target:  pathUsersOne,
			body:    helloWorld,
			headers: [][2]string{{"Content-Length", "11"}},
		},
		{name: "made up method with body", method: "BREW", target: pathUsersOne, body: "pot"},
		{name: "status 500 with body", method: http.MethodPost, target: "/status/500", body: "abc"},
	}
}

// diffCorpus is the requests that every implementation answers.
func diffCorpus() []diffRow {
	rows := slices.Concat(requestRows(), addressRows(), answerRows(), parentRows(), connectionRows(), extraRows())
	for i := range rows {
		if !rows[i].handlerOnly && !rows[i].real {
			via := rows[i]
			via.name, via.viaHuma = "huma "+via.name, true
			rows = append(rows, via)
		}
	}

	return rows
}

func TestDifferential(t *testing.T) {
	t.Parallel()

	tests := diffCorpus()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			want := tt.run(t, true, tt.viaHuma)
			got := tt.run(t, false, tt.viaHuma)

			if tt.wantSpans >= 0 {
				assert.Len(t, want.spans, 1, "legacy span count")
			} else {
				assert.Empty(t, want.spans, "legacy span count")
			}
			assert.Equal(t, want.spans, got.spans, "spans")
			assert.Equal(t, want.client, got.client, "status the client read")
			if tt.wantClient != "" {
				assert.Equal(t, tt.wantClient, got.client, "status the client read")
			}
			if tt.wantCode != "" {
				require.Len(t, got.spans, 1)
				assert.Contains(t, got.spans[0].Attrs, "http.response.status_code="+tt.wantCode, "status on the span")
			}
			assert.Equal(t, want.metrics, got.metrics, "metrics")
		})
	}
}
