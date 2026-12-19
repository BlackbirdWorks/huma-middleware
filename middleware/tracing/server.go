package tracing

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/semconv/v1.45.0/httpconv"
	"go.opentelemetry.io/otel/trace"
)

// Capacities of the slices that carry options and attributes: the most that one request adds.
const (
	extraStartOptions = 2 // WithNewRoot and WithLinks, on top of the attributes and the configured options.
	endAttrCap        = 3 // request body size, response body size, status code.
	startAttrCap      = 14
	metricAttrCap     = 8
)

// scopeName is the instrumentation scope of the spans and of the metrics: the import path of this package.
const scopeName = "github.com/blackbirdworks/huma-middleware/middleware/tracing"

// server is the HTTP server instrumentation: it starts the server span, wraps the response writer only when something
// reads the status (a recording span, or the metrics), and records the request duration metric.
type server struct {
	tracer     trace.Tracer
	propagator propagation.TextMapPropagator
	duration   httpconv.ServerRequestDuration
	filter     func(*http.Request) bool
	formatter  func(method, route string) string
	serverName string
	spanOpts   []trace.SpanStartOption
	public     bool
	metrics    bool
}

// newServer builds the instrumentation of cfg. handlerForm is true for [Handler], where the filters see the request.
func newServer(cfg *config, handlerForm bool) *server {
	s := &server{
		propagator: cfg.propagator,
		formatter:  cfg.nameFormatter,
		serverName: cfg.serverName,
		public:     !cfg.trusted,
		spanOpts:   append([]trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}, cfg.spanOptions...),
		metrics:    !cfg.metricsOff(),
	}
	if !cfg.trusted {
		s.propagator = untrusted{cfg.propagator}
	}
	if cfg.tracerProvider != nil {
		s.tracer = cfg.tracerProvider.Tracer(scopeName)
	}
	// In the huma form the filters ran before this, on the route template; the request filter here sees the concrete
	// URL path and only belongs to the net/http form.
	if handlerForm && (cfg.requestFilter != nil || len(cfg.skipPaths) > 0) {
		f, paths := cfg.requestFilter, cfg.skipPaths
		s.filter = func(r *http.Request) bool {
			if slices.Contains(paths, r.URL.Path) {
				return false
			}

			return f == nil || f(r)
		}
	}
	if s.metrics {
		mp := cfg.meterProvider
		if mp == nil {
			mp = otel.GetMeterProvider()
		}
		var err error
		s.duration, err = httpconv.NewServerRequestDuration(
			mp.Meter(scopeName),
			metric.WithExplicitBucketBoundaries(durationBuckets()...),
		)
		if err != nil {
			otel.Handle(err)
		}
	}

	return s
}

// serve runs next inside a server span. hold, when not nil, is put in the context of the request that next gets. client
// is the address of the client when the caller knows a better one than the peer (the trusted X-Forwarded-For entry).
// A panic of next ends the span and goes on; neither status nor metrics are recorded for it.
func (s *server) serve(w http.ResponseWriter, r *http.Request, next http.Handler, hold *routeHolder, client string) {
	if s.filter != nil && !s.filter(r) {
		s.passThrough(w, r, next, hold)

		return
	}

	var started time.Time
	if s.metrics {
		started = time.Now()
	}

	ctx := s.propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := s.tracerOf(r).Start(ctx, s.spanName(r), s.startOptions(ctx, r, client)...)
	defer span.End()
	if hold != nil {
		ctx = context.WithValue(ctx, routeKey{}, hold)
	}
	rc := r.WithContext(ctx)
	defer giveBack(r, rc)

	recording := span.IsRecording()
	if !recording && !s.metrics {
		next.ServeHTTP(w, rc)

		return
	}

	rw, ww := wrapWriter(w)
	var body *bodyCounter
	if recording {
		body = countBody(rc)
	}
	next.ServeHTTP(ww, rc)

	if recording {
		s.finishSpan(span, rc, rw, body)
	}
	if s.metrics {
		s.record(ctx, rc, rw.status, time.Since(started))
	}
}

// passThrough runs next for a request that the filter left out: no span, no metrics.
func (s *server) passThrough(w http.ResponseWriter, r *http.Request, next http.Handler, hold *routeHolder) {
	rc := r
	if hold != nil {
		rc = r.WithContext(context.WithValue(r.Context(), routeKey{}, hold))
	}
	defer giveBack(r, rc)
	next.ServeHTTP(w, rc)
}

// startOptions are the options of the server span: the request attributes given at start, so that a sampler sees
// them, the configured options and, for a public endpoint, a new root linked to the propagated remote span.
func (s *server) startOptions(ctx context.Context, r *http.Request, client string) []trace.SpanStartOption {
	opts := make([]trace.SpanStartOption, 0, len(s.spanOpts)+extraStartOptions)
	opts = append(opts, trace.WithAttributes(s.startAttrs(r, client)...))
	opts = append(opts, s.spanOpts...)
	if s.public {
		opts = append(opts, trace.WithNewRoot())
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && sc.IsRemote() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
		}
	}

	return opts
}

// tracerOf is the tracer of the configured provider; without one, the provider of the span already in the request, or
// the global provider.
func (s *server) tracerOf(r *http.Request) trace.Tracer {
	if s.tracer != nil {
		return s.tracer
	}
	tp := otel.GetTracerProvider()
	if span := trace.SpanFromContext(r.Context()); span.SpanContext().IsValid() {
		tp = span.TracerProvider()
	}

	return tp.Tracer(scopeName)
}

// countBody puts a counter on the request body, when there is one to count.
func countBody(rc *http.Request) *bodyCounter {
	if rc.Body == nil || rc.Body == http.NoBody {
		return nil
	}
	body := &bodyCounter{ReadCloser: rc.Body}
	rc.Body = body

	return body
}

// finishSpan names the span after the route the handler matched, and records the status and the sizes.
func (s *server) finishSpan(span trace.Span, rc *http.Request, rw *respWriter, body *bodyCounter) {
	if rc.Pattern != "" {
		span.SetName(s.spanName(rc))
	}
	span.SetStatus(spanStatus(rw.status))
	var read int64
	if body != nil {
		read = body.read
	}
	span.SetAttributes(responseAttrs(rw.status, read, rw.written)...)
}

// durationBuckets are the bucket bounds, in seconds, of the request duration histogram (the ones of otelhttp).
func durationBuckets() []float64 {
	return []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}
}

// giveBack hands what the handler learned on its copy of the request to the request the caller holds: otelhttp-style
// wrappers around it (and net/http, for the files of a multipart form) look there.
func giveBack(r, rc *http.Request) {
	if rc.MultipartForm != nil {
		r.MultipartForm = rc.MultipartForm
	}
	if rc.Pattern != "" {
		r.Pattern = rc.Pattern
	}
}

// spanName is the name of the span: the formatter's, or "METHOD /route" with the method "HTTP" when it is not a
// standard one.
func (s *server) spanName(r *http.Request) string {
	route := routePart(r.Pattern)
	if s.formatter != nil {
		return s.formatter(r.Method, route)
	}
	method := strings.ToUpper(r.Method)
	if !standardMethod(method) {
		method = "HTTP"
	}
	if route != "" {
		return method + " " + route
	}

	return method
}

// spanStatus is the status of a server span: 5xx is an error, 4xx is not, a code outside 100 to 599 is invalid.
func spanStatus(code int) (codes.Code, string) {
	if code < 100 || code >= 600 {
		return codes.Error, "Invalid HTTP status code " + strconv.Itoa(code)
	}
	if code >= http.StatusInternalServerError {
		return codes.Error, ""
	}

	return codes.Unset, ""
}

func responseAttrs(status int, read, written int64) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, endAttrCap)
	if read > 0 {
		attrs = append(attrs, semconv.HTTPRequestBodySize(int(read)))
	}
	if written > 0 {
		attrs = append(attrs, semconv.HTTPResponseBodySize(int(written)))
	}
	if status > 0 {
		attrs = append(attrs, semconv.HTTPResponseStatusCode(status))
	}

	return attrs
}

// startAttrs are the attributes that the sampler sees: the ones of the request, known before the handler runs.
func (s *server) startAttrs(r *http.Request, client string) []attribute.KeyValue {
	method, original := requestMethod(r.Method)
	attrs := make([]attribute.KeyValue, 0, startAttrCap)
	attrs = s.appendEndpoint(attrs, r)
	attrs = append(attrs, method)
	if original != (attribute.KeyValue{}) {
		attrs = append(attrs, original)
	}
	attrs = appendPeer(attrs, r, client)
	attrs = appendTarget(attrs, r)
	attrs = appendProtocol(attrs, r.Proto)
	if route := routePart(r.Pattern); route != "" {
		attrs = append(attrs, semconv.HTTPRoute(route))
	}

	return attrs
}

// appendEndpoint adds the server address, the scheme and the port, in that order.
func (s *server) appendEndpoint(attrs []attribute.KeyValue, r *http.Request) []attribute.KeyValue {
	tls := r.TLS != nil
	var host string
	var port int
	if s.serverName == "" {
		host, port = splitHostPort(r.Host)
	} else {
		host, port = splitHostPort(s.serverName)
		if port < 0 {
			_, port = splitHostPort(r.Host)
		}
	}
	attrs = append(attrs, semconv.ServerAddress(host), schemeAttr(tls))
	if port = requiredPort(tls, port); port > 0 {
		attrs = append(attrs, semconv.ServerPort(port))
	}

	return attrs
}

func schemeAttr(tls bool) attribute.KeyValue {
	if tls {
		return semconv.URLScheme("https")
	}

	return semconv.URLScheme("http")
}

// appendPeer adds the peer, the user agent and the client address (client, or the peer when client is empty).
func appendPeer(attrs []attribute.KeyValue, r *http.Request, client string) []attribute.KeyValue {
	peer, peerPort := splitHostPort(r.RemoteAddr)
	if peer != "" {
		attrs = append(attrs, semconv.NetworkPeerAddress(peer))
		if peerPort > 0 {
			attrs = append(attrs, semconv.NetworkPeerPort(peerPort))
		}
	}
	if agent := r.UserAgent(); agent != "" {
		attrs = append(attrs, semconv.UserAgentOriginal(agent))
	}
	if client == "" {
		client = peer
	}
	if client != "" {
		attrs = append(attrs, semconv.ClientAddress(client))
	}

	return attrs
}

// appendTarget adds the path and the redacted query.
func appendTarget(attrs []attribute.KeyValue, r *http.Request) []attribute.KeyValue {
	if r.URL == nil {
		return attrs
	}
	if r.URL.Path != "" {
		attrs = append(attrs, semconv.URLPath(r.URL.Path))
	}
	if r.URL.RawQuery != "" {
		attrs = append(attrs, semconv.URLQuery(redactQuery(r.URL.RawQuery)))
	}

	return attrs
}

// appendProtocol adds the protocol name (not the default "http") and the version.
func appendProtocol(attrs []attribute.KeyValue, proto string) []attribute.KeyValue {
	name, version := netProtocol(proto)
	if name != "" && name != "http" {
		attrs = append(attrs, semconv.NetworkProtocolName(name))
	}
	if version != "" {
		attrs = append(attrs, semconv.NetworkProtocolVersion(version))
	}

	return attrs
}

// record records the request duration with the attributes of the HTTP server metrics.
func (s *server) record(ctx context.Context, r *http.Request, status int, d time.Duration) {
	attrs := make([]attribute.KeyValue, 0, metricAttrCap)
	attrs = append(attrs, semconv.HTTPRequestMethodKey.String(standardMethodOf(r.Method)))
	if r.TLS != nil {
		attrs = append(attrs, semconv.URLScheme("https"))
	} else {
		attrs = append(attrs, semconv.URLScheme("http"))
	}
	// server.address and server.port are only the configured name: the Host of a request is the client's, and would let
	// any client grow the cardinality of the metric.
	if host, port := splitHostPort(s.serverName); host != "" {
		attrs = append(attrs, semconv.ServerAddress(host))
		if port = requiredPort(r.TLS != nil, port); port > 0 {
			attrs = append(attrs, semconv.ServerPort(port))
		}
	}
	name, version := netProtocol(r.Proto)
	if name != "" {
		attrs = append(attrs, semconv.NetworkProtocolName(name))
	}
	if version != "" {
		attrs = append(attrs, semconv.NetworkProtocolVersion(version))
	}
	if status > 0 {
		attrs = append(attrs, semconv.HTTPResponseStatusCode(status))
	}
	if route := routePart(r.Pattern); route != "" {
		attrs = append(attrs, semconv.HTTPRoute(route))
	}
	s.duration.Inst().Record(ctx, float64(d)/float64(time.Second), metric.WithAttributeSet(attribute.NewSet(attrs...)))
}

// splitHostPort splits "host", "host:port", "[host]", "[host]:port" and ":port"; the host is empty when it is not
// given or not parsable, the port is negative when it is not given or not valid.
func splitHostPort(hostport string) (string, int) {
	if strings.HasPrefix(hostport, "[") {
		end := strings.LastIndexByte(hostport, ']')
		if end < 0 {
			return "", -1
		}
		if !strings.Contains(hostport[end:], ":") {
			return hostport[1:end], -1
		}
	} else if !strings.Contains(hostport, ":") {
		return hostport, -1
	}
	host, portText, err := net.SplitHostPort(hostport)
	if err != nil || portText == "" {
		return host, -1
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return host, -1
	}

	return host, int(port)
}

// requiredPort is the port that is worth an attribute: not the default one of the scheme.
func requiredPort(https bool, port int) int {
	if port <= 0 || (https && port == 443) || (!https && port == 80) {
		return -1
	}

	return port
}

// netProtocol splits "HTTP/1.1" into the lower case name and the version.
func netProtocol(proto string) (string, string) {
	name, version, _ := strings.Cut(proto, "/")
	switch name {
	case "HTTP":
		name = "http"
	case "QUIC":
		name = "quic"
	case "SPDY":
		name = "spdy"
	default:
		name = strings.ToLower(name)
	}

	return name, version
}

func standardMethod(method string) bool {
	switch method {
	case http.MethodConnect, http.MethodDelete, http.MethodGet, http.MethodHead, http.MethodOptions,
		http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodTrace:
		return true
	default:
		return false
	}
}

// standardMethodOf is the method for the metric attribute: upper case, "_OTHER" when not a standard one.
func standardMethodOf(method string) string {
	method = strings.ToUpper(method)
	if !standardMethod(method) {
		return "_OTHER"
	}

	return method
}

// requestMethod returns http.request.method and, when the method was not written as the standard form, the original.
func requestMethod(method string) (attribute.KeyValue, attribute.KeyValue) {
	if method == "" {
		return semconv.HTTPRequestMethodOther, attribute.KeyValue{}
	}
	if standardMethod(method) {
		return semconv.HTTPRequestMethodKey.String(method), attribute.KeyValue{}
	}
	original := semconv.HTTPRequestMethodOriginal(method)
	if upper := strings.ToUpper(method); standardMethod(upper) {
		return semconv.HTTPRequestMethodKey.String(upper), original
	}

	return semconv.HTTPRequestMethodOther, original
}

// redactQuery replaces the value of every query parameter that carries a signature or a credential with "REDACTED".
// Keys, order and the other values stay. Sensitive keys are found after ';' and '?' as well as '&': the separator in
// use is ambiguous, so a sensitive value is cut at the next '&' or the end, and what ';' or '?' delimited after it is
// dropped rather than leaked. The query is returned as it is, without allocation, when nothing is sensitive.
func redactQuery(rawQuery string) string {
	var b strings.Builder
	redacted := false
	for pos := 0; ; {
		end := len(rawQuery)
		if i := strings.IndexAny(rawQuery[pos:], "&;?"); i >= 0 {
			end = pos + i
		}
		param := rawQuery[pos:end]
		if key, _, hasValue := strings.Cut(param, "="); hasValue && sensitiveQueryKey(key) {
			if !redacted {
				redacted = true
				b.Grow(len(rawQuery))
				b.WriteString(rawQuery[:pos])
			}
			b.WriteString(key)
			b.WriteString("=REDACTED")
			end = len(rawQuery)
			if i := strings.IndexByte(rawQuery[pos:], '&'); i >= 0 {
				end = pos + i
			}
		} else if redacted {
			b.WriteString(param)
		}
		if end == len(rawQuery) {
			break
		}
		if redacted {
			b.WriteByte(rawQuery[end])
		}
		pos = end + 1
	}
	if !redacted {
		return rawQuery
	}

	return b.String()
}

// sensitiveQueryKey matches the key (decoded, case-sensitive) of a query parameter that carries a signature.
func sensitiveQueryKey(key string) bool {
	if strings.IndexByte(key, '%') >= 0 {
		if k, err := url.QueryUnescape(key); err == nil {
			key = k
		}
	}
	switch key {
	case "X-Amz-Signature", "X-Amz-Credential", "X-Amz-Security-Token", "sig", "X-Goog-Signature":
		return true
	default:
		return false
	}
}
